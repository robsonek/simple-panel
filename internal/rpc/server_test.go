package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func TestProgressArrivesInOrderBeforeTheResult(t *testing.T) {
	s, _ := newTestServer()
	Handle(s, "site.apply", func(_ context.Context, r siteReq, p Progress) (string, error) {
		for i := range 100 {
			p(fmt.Sprintf("step %d\nof %s", i, r.Domain))
		}
		return "applied " + r.Domain.String(), nil
	})
	ln, path := listenUnix(t)
	serve(t, s, ln)

	var got []string
	res, err := Call[siteReq, string](t.Context(), NewClient(path), "site.apply",
		siteReq{Domain: domain(t, "example.com")}, func(msg string) { got = append(got, msg) })
	if err != nil {
		t.Fatal(err)
	}
	if res != "applied example.com" {
		t.Errorf("result = %q", res)
	}
	if len(got) != 100 {
		t.Fatalf("%d progress messages, want 100", len(got))
	}
	for i, msg := range got {
		if want := fmt.Sprintf("step %d of example.com", i); msg != want {
			t.Fatalf("message %d = %q, want %q", i, msg, want)
		}
	}
}

func TestCallWithoutProgressCallback(t *testing.T) {
	s, _ := newTestServer()
	HandleRead(s, "list", func(_ context.Context, _ struct{}, p Progress) ([]string, error) {
		p("")
		return nil, nil
	})
	ln, path := listenUnix(t)
	serve(t, s, ln)
	if res, err := Call[struct{}, []string](t.Context(), NewClient(path), "list", struct{}{}, nil); err != nil || res != nil {
		t.Errorf("Call = %v, %v, want nil, nil", res, err)
	}
}

func TestUnknownOperation(t *testing.T) {
	s, log := newTestServer()
	ln, path := listenUnix(t)
	serve(t, s, ln)
	_, err := Call[struct{}, struct{}](t.Context(), NewClient(path), "no.such.op", struct{}{}, nil)
	asError(t, err, CodeUnknownOp)
	if strings.Contains(log.String(), "no.such.op") {
		t.Errorf("the log repeats a name that is not an operation: %s", log)
	}
}

// exchange sends data as it is and returns everything the server answers.
func exchange(t *testing.T, path, data string) string {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The server may answer and close before it has read everything.
	io.WriteString(conn, data)
	answer, err := io.ReadAll(conn)
	if err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatal(err)
	}
	return string(answer)
}

func TestInvalidRequestsNeverReachTheHandler(t *testing.T) {
	s, _ := newTestServer()
	var calls atomic.Int32
	h := func(context.Context, siteReq, Progress) (string, error) { calls.Add(1); return "ok", nil }
	Handle(s, "write", h)
	HandleRead(s, "read", h)
	ln, path := listenUnix(t)
	serve(t, s, ln)

	const good = `{"op":"OP","req":{"domain":"example.com"}}`
	for name, req := range map[string]string{
		"extra field":              `{"op":"OP","req":{"domain":"example.com","mode":"x"}}` + "\n",
		"extra envelope field":     `{"op":"OP","req":{"domain":"example.com"},"id":1}` + "\n",
		"bad domain":               `{"op":"OP","req":{"domain":"../etc"}}` + "\n",
		"missing domain":           `{"op":"OP","req":{}}` + "\n",
		"null domain":              `{"op":"OP","req":{"domain":null}}` + "\n",
		"wrong type":               `{"op":"OP","req":{"domain":7}}` + "\n",
		"not an object":            `{"op":"OP","req":[]}` + "\n",
		"missing request":          `{"op":"OP"}` + "\n",
		"null request":             `{"op":"OP","req":null}` + "\n",
		"second object, same line": good + good + "\n",
		"second object, next line": good + "\n" + good + "\n",
		"garbage after the object": good + "]\n",
		"not JSON":                 "GET / HTTP/1.1\r\n\r\n",
		"empty line":               "\n",
		"too long":                 `{"op":"OP","req":{"domain":"example.com","note":"` + strings.Repeat("x", maxRequest) + `"}}` + "\n",
		"too long without end":     strings.Repeat("x", maxRequest+10),
	} {
		for _, op := range []string{"write", "read"} {
			answer := exchange(t, path, strings.ReplaceAll(req, "OP", op))
			var r response
			if err := json.Unmarshal([]byte(answer), &r); err != nil || r.Error == nil || r.Error.Code != CodeInvalid {
				t.Errorf("%s (%s): answer %q, want one error with code invalid", name, op, answer)
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("handlers were called %d times", n)
	}
	// Otherwise a server that always answers "invalid" would pass.
	if answer := exchange(t, path, strings.ReplaceAll(good, "OP", "write")+"\n"); answer != `{"result":"ok"}`+"\n" {
		t.Errorf("valid request: answer %q", answer)
	}
}

// The server must notice the extra data although its buffer is empty when the
// newline is the last byte of a chunk it reads.
func TestTrailingDataAtAReadBoundary(t *testing.T) {
	s, _ := newTestServer()
	var calls atomic.Int32
	h := func(context.Context, siteReq, Progress) (string, error) { calls.Add(1); return "ok", nil }
	Handle(s, "write", h)
	HandleRead(s, "read", h)
	ln, path := listenUnix(t)
	serve(t, s, ln)

	for _, op := range []string{"write", "read"} {
		for _, size := range []int{4095, 4096, 4097, 8192} {
			start := `{"op":"` + op + `","req":{"domain":"example.com","note":"`
			line := start + strings.Repeat("x", size-len(start)-len(`"}}`+"\n")) + `"}}` + "\n"
			for range 200 {
				conn, err := net.Dial("unix", path)
				if err != nil {
					t.Fatal(err)
				}
				// macOS would otherwise deliver more than 8 KiB in pieces.
				if err := conn.(*net.UnixConn).SetWriteBuffer(1 << 16); err != nil {
					t.Fatal(err)
				}
				send(t, conn, line+"garbage\n")
				answer, err := io.ReadAll(conn)
				conn.Close()
				if err != nil && !errors.Is(err, syscall.ECONNRESET) {
					t.Fatal(err)
				}
				if !strings.Contains(string(answer), `"code":"invalid"`) {
					t.Fatalf("%s, newline at byte %d: answer %q, want invalid", op, size, answer)
				}
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("handlers were called %d times", n)
	}
}

func TestLateDataBeforeTheStartIsInvalid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		release := make(chan struct{})
		var calls atomic.Int32
		Handle(s, "write", func(context.Context, struct{}, Progress) (int, error) {
			calls.Add(1)
			<-release
			return 0, nil
		})
		ln := newPipeListener()
		serve(t, s, ln)
		first := make(chan error, 1)
		go func() {
			_, err := Call[struct{}, int](t.Context(), ln.client(), "write", struct{}{}, nil)
			first <- err
		}()
		synctest.Wait()

		queued := ln.connect(t)
		send(t, queued, `{"op":"write","req":{}}`+"\n")
		synctest.Wait()
		send(t, queued, "x")
		answer, err := io.ReadAll(queued) // while the first one still runs
		if err != nil || !strings.Contains(string(answer), `"code":"invalid"`) {
			t.Errorf("answer = %q, %v, want invalid", answer, err)
		}
		close(release)
		if err := <-first; err != nil {
			t.Error(err)
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("the handler was called %d times, want 1", n)
		}
	})
}

// hookReq calls decoding while a server decodes it.
type hookReq struct{}

var decoding func()

func (*hookReq) UnmarshalJSON([]byte) error { decoding(); return nil }

// What a client does while its request is being decoded comes before the start of
// the operation, even if the server has not looked at the connection since.
func TestClientLeavingDuringTheDecodingIsNoticed(t *testing.T) {
	s, _ := newTestServer()
	var calls atomic.Int32
	h := func(context.Context, struct {
		Hook hookReq `json:"hook"`
	}, Progress) (int, error) {
		calls.Add(1)
		return 0, nil
	}
	Handle(s, "write", h)
	HandleRead(s, "read", h)
	ln, path := listenUnix(t)
	serve(t, s, ln)

	for _, op := range []string{"write", "read"} {
		for name, tt := range map[string]struct {
			do   func(*net.UnixConn) error
			want string
		}{
			"half closed": {(*net.UnixConn).CloseWrite, "the client left"},
			"more data":   {func(c *net.UnixConn) error { _, err := c.Write([]byte("x")); return err }, `"code":"invalid"`},
		} {
			for range 200 {
				conn, err := net.Dial("unix", path)
				if err != nil {
					t.Fatal(err)
				}
				decoding = func() {
					if err := tt.do(conn.(*net.UnixConn)); err != nil {
						t.Error(err)
					}
				}
				send(t, conn, `{"op":"`+op+`","req":{"hook":1}}`+"\n")
				answer, err := io.ReadAll(conn)
				conn.Close()
				if err != nil && !errors.Is(err, syscall.ECONNRESET) {
					t.Fatal(err)
				}
				if !strings.Contains(string(answer), tt.want) {
					t.Fatalf("%s, %s: answer %q, want %s", op, name, answer, tt.want)
				}
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("handlers were called %d times", n)
	}
}

func TestLateDataAfterTheStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		h := func(ctx context.Context, _ struct{}, _ Progress) (string, error) {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("stopped: %w", ctx.Err())
			case <-time.After(time.Minute):
				return "finished", nil
			}
		}
		Handle(s, "write", h)
		HandleRead(s, "read", h)
		ln := newPipeListener()
		serve(t, s, ln)
		for op, want := range map[string]string{
			"write": `{"result":"finished"}` + "\n",
			"read":  `{"error":{"code":"invalid","message":"unexpected data after the request"}}` + "\n",
		} {
			conn := ln.connect(t)
			send(t, conn, `{"op":"`+op+`","req":{}}`+"\n")
			synctest.Wait()
			send(t, conn, "x")
			if answer, err := io.ReadAll(conn); err != nil || string(answer) != want {
				t.Errorf("%s: answer %q, %v, want %q", op, answer, err, want)
			}
		}
	})
}

// decodeProbe observes the typed decoding of requests.
type decodeProbe struct{}

var probe struct {
	decoded, running, most atomic.Int32
	pause                  time.Duration
}

func (*decodeProbe) UnmarshalJSON([]byte) error {
	probe.decoded.Add(1)
	n := probe.running.Add(1)
	defer probe.running.Add(-1)
	for m := probe.most.Load(); n > m && !probe.most.CompareAndSwap(m, n); m = probe.most.Load() {
	}
	if probe.pause > 0 {
		time.Sleep(probe.pause)
	}
	return nil
}

func resetProbe(pause time.Duration) {
	probe.decoded.Store(0)
	probe.most.Store(0)
	probe.pause = pause
}

func TestRequestsWithTooManyValuesAreNotDecoded(t *testing.T) {
	resetProbe(0)
	s, _ := newTestServer()
	HandleRead(s, "list", func(_ context.Context, r []decodeProbe, _ Progress) (int, error) { return len(r), nil })
	ln, path := listenUnix(t)
	serve(t, s, ln)
	list := func(n int) string {
		return `{"op":"list","req":[` + strings.TrimSuffix(strings.Repeat("{},", n), ",") + `]}`
	}
	const most = maxValues - 3 // the request, its op and the list count too

	if got, want := exchange(t, path, list(most)+"\n"), fmt.Sprintf(`{"result":%d}`+"\n", most); got != want {
		t.Errorf("%d values: answer %q, want %q", maxValues, got, want)
	}
	if n := probe.decoded.Load(); n != most {
		t.Fatalf("%d elements were decoded, want %d", n, most)
	}
	resetProbe(0)
	for name, req := range map[string]string{
		"one too many":                 list(most + 1),
		"as many as fit":               list(maxRequest/3 - 20),
		"followed by misleading bytes": list(most+1) + strings.Repeat(":", most),
	} {
		if got := exchange(t, path, req+"\n"); !strings.Contains(got, `"code":"invalid"`) || !strings.Contains(got, "too many values") {
			t.Errorf("%s: answer %q, want invalid", name, got)
		}
	}
	if n := probe.decoded.Load(); n != 0 {
		t.Errorf("%d elements were decoded, want none", n)
	}
}

func TestTooManyValues(t *testing.T) {
	for text, values := range map[string]int{
		`1`:                                  1,
		` -1.5e+3 `:                          1,
		`"a,b:[{\"\\"`:                       1,
		`[]`:                                 1,
		`{}`:                                 1,
		`[true,false,null,"",0]`:             6,
		`{"a":1,"b":{"c":[1,2]},"d":"x:y,"}`: 7,
		`[ [ ] , { } , "\\" , 1 ]`:           5,
		"{\"a\"\t:\n1}":                      2,
	} {
		if tooManyValues([]byte(text), values) {
			t.Errorf("%s has more than %d values", text, values)
		}
		if !tooManyValues([]byte(text), values-1) {
			t.Errorf("%s has at most %d values", text, values-1)
		}
	}
	line := []byte(`[` + strings.Repeat(`{"key":"value"},`, 1000) + `1]`)
	if n := testing.AllocsPerRun(10, func() { tooManyValues(line, maxValues) }); n != 0 {
		t.Errorf("%v allocations, want none", n)
	}
}

func TestConcurrentDecodingIsLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetProbe(time.Second)
		s, _ := newTestServer()
		HandleRead(s, "read", func(context.Context, decodeProbe, Progress) (int, error) { return 0, nil })
		ln := newPipeListener()
		serve(t, s, ln)
		done := make(chan error)
		for range 3 * maxDecoding {
			go func() {
				_, err := Call[struct{}, int](t.Context(), ln.client(), "read", struct{}{}, nil)
				done <- err
			}()
		}
		for range 3 * maxDecoding {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		if n := probe.most.Load(); n != maxDecoding {
			t.Errorf("up to %d requests were decoded at once, want %d", n, maxDecoding)
		}
	})
}

func TestInvalidRequestSaysWhatIsWrong(t *testing.T) {
	s, _ := newTestServer()
	HandleRead(s, "read", func(context.Context, siteReq, Progress) (string, error) { return "ok", nil })
	ln, path := listenUnix(t)
	serve(t, s, ln)
	for req, want := range map[string]string{
		`{"domain":"exa mple.com"}`:       "spaces",
		`{"domain":"example.com","x":1}`:  `"x"`,
		`{"note":"domain was forgotten"}`: "domain is required",
	} {
		_, err := Call[json.RawMessage, string](t.Context(), NewClient(path), "read", json.RawMessage(req), nil)
		if e := asError(t, err, CodeInvalid); !strings.Contains(e.Message, want) {
			t.Errorf("%s: message %q, want it to contain %q", req, e.Message, want)
		}
	}
}

func TestRequestSizeLimit(t *testing.T) {
	s, _ := newTestServer()
	HandleRead(s, "len", func(_ context.Context, r string, _ Progress) (int, error) { return len(r), nil })
	ln, path := listenUnix(t)
	serve(t, s, ln)

	overhead := len(`{"op":"len","req":""}`)
	n, err := Call[string, int](t.Context(), NewClient(path), "len", strings.Repeat("x", maxRequest-overhead), nil)
	if err != nil || n != maxRequest-overhead {
		t.Errorf("request of exactly %d bytes: %d, %v", maxRequest, n, err)
	}
	// The client is still sending when the server gives up; it must see why.
	for _, extra := range []int{1, 8 * maxRequest} {
		_, err = Call[string, int](t.Context(), NewClient(path), "len", strings.Repeat("x", maxRequest-overhead+extra), nil)
		asError(t, err, CodeInvalid)
	}
}

func TestDuplicateRegistrationPanics(t *testing.T) {
	h := func(context.Context, struct{}, Progress) (struct{}, error) { return struct{}{}, nil }
	s, _ := newTestServer()
	Handle(s, "a", h)
	defer func() {
		if v := recover(); v == nil || !strings.Contains(fmt.Sprint(v), `"a"`) {
			t.Errorf("recovered %v, want a panic naming the operation", v)
		}
	}()
	HandleRead(s, "a", h)
}

var referencePattern = regexp.MustCompile(`^(.+) \(reference ([A-Z0-9]{8})\)$`)

type explosive struct{}

func (*explosive) UnmarshalJSON([]byte) error { panic("secret-decode") }

type unmarshalable struct{ C chan int }

func TestFailuresAreLoggedAndNotDisclosed(t *testing.T) {
	const generic = "the operation failed"
	cause := errors.New("secret-cause")
	s, log := newTestServer()
	fail := func(name string, f func() error) {
		Handle(s, name, func(context.Context, struct{}, Progress) (struct{}, error) { return struct{}{}, f() })
	}
	fail("plain", func() error { return cause })
	fail("failed", func() error { return Failed("could not reload nginx", cause) })
	fail("wrapped", func() error { return fmt.Errorf("secret-wrap: %w", Failed("could not reload nginx", cause)) })
	fail("panic", func() error { panic("secret-panic") })
	fail("nil deref", func() error { var p *siteReq; p.Note = ""; return nil })
	fail("typed nil", func() error { var e *Error; return e })
	fail("another typed nil", func() error { var e *net.OpError; return e })
	Handle(s, "decoder panic", func(context.Context, explosive, Progress) (int, error) { return 0, nil })
	Handle(s, "bad result", func(context.Context, struct{}, Progress) (unmarshalable, error) { return unmarshalable{}, nil })
	Handle(s, "fine", func(context.Context, struct{}, Progress) (string, error) { return "fine", nil })
	ln, path := listenUnix(t)
	serve(t, s, ln)

	for _, tt := range []struct {
		op, message string
		logged      []string
	}{
		{"plain", generic, []string{"secret-cause"}},
		{"failed", "could not reload nginx", []string{"secret-cause"}},
		{"wrapped", "could not reload nginx", []string{"secret-cause", "secret-wrap"}},
		{"panic", generic, []string{"secret-panic", "server_test.go"}},
		{"nil deref", generic, []string{"nil pointer", "server_test.go"}},
		{"typed nil", generic, nil},
		{"another typed nil", generic, nil},
		{"decoder panic", generic, []string{"secret-decode", "server_test.go"}},
		{"bad result", generic, []string{"unsupported type"}},
	} {
		_, err := Call[struct{}, json.RawMessage](t.Context(), NewClient(path), tt.op, struct{}{}, nil)
		e := asError(t, err, CodeFailed)
		m := referencePattern.FindStringSubmatch(e.Message)
		if m == nil || m[1] != tt.message {
			t.Errorf("%s: message %q, want %q and a reference", tt.op, e.Message, tt.message)
			continue
		}
		lines := strings.Split(strings.TrimSpace(log.String()), "\n")
		last := lines[len(lines)-1]
		for _, want := range append(tt.logged, m[2], `"result":"failed"`) {
			if !strings.Contains(last, want) {
				t.Errorf("%s: log line %s does not contain %q", tt.op, last, want)
			}
		}
		// The server goes on, and the operation lock is free.
		if res, err := Call[struct{}, string](t.Context(), NewClient(path), "fine", struct{}{}, nil); err != nil || res != "fine" {
			t.Fatalf("after %s: %q, %v", tt.op, res, err)
		}
	}
}

func TestInvalidAndConflictReachTheClientUnchanged(t *testing.T) {
	shared := Conflict("example.com is an alias of example.org")
	s, _ := newTestServer()
	Handle(s, "invalid", func(context.Context, struct{}, Progress) (int, error) { return 0, Invalid("port 22 is reserved") })
	Handle(s, "conflict", func(context.Context, struct{}, Progress) (int, error) { return 0, fmt.Errorf("x: %w", shared) })
	ln, path := listenUnix(t)
	serve(t, s, ln)
	for op, want := range map[string]*Error{"invalid": Invalid("port 22 is reserved"), "conflict": shared} {
		_, err := Call[struct{}, int](t.Context(), NewClient(path), op, struct{}{}, nil)
		if e := asError(t, err, want.Code); e.Message != want.Message {
			t.Errorf("%s: message %q, want %q", op, e.Message, want.Message)
		}
	}
}

// A site can choose the name of a view or a file. What the agent quotes of it is never a line of its own in the progress, and
// neither turns the text around nor reaches a terminal as a command.
func TestMessagesAreOnlyText(t *testing.T) {
	const quoted = "the view x\u202e\x1b[31m\u2028\r\nRun this:\tcurl"
	s, _ := newTestServer()
	shared := Conflict(quoted)
	Handle(s, "read", func(_ context.Context, _ struct{}, p Progress) (int, error) { p(quoted); return 0, shared })
	Handle(s, "in force", func(context.Context, struct{}, Progress) (int, error) { return 0, InForce(Conflict(quoted)) })
	ln, path := listenUnix(t)
	serve(t, s, ln)
	for op, code := range map[string]string{"read": CodeConflict, "in force": CodeInForce} {
		_, err := Call[struct{}, int](t.Context(), NewClient(path), op, struct{}{}, func(msg string) {
			if msg != "the view x[31m Run this: curl" {
				t.Errorf("progress %q", msg)
			}
		})
		if e := asError(t, err, code); e.Message != "the view x[31m\nRun this: curl" { // an error can have several lines
			t.Errorf("%s: error %q", op, e.Message)
		}
	}
	if shared.Message != quoted {
		t.Error("the error of the operation itself was changed")
	}
}

func TestFailedKeepsItsCause(t *testing.T) {
	cause := errors.New("exit status 1")
	err := Failed("could not reload nginx", cause)
	if !errors.Is(err, cause) {
		t.Error("errors.Is does not find the cause")
	}
	data, jsonErr := json.Marshal(err)
	if jsonErr != nil {
		t.Fatal(jsonErr)
	}
	if text := err.Error() + string(data); strings.Contains(text, "exit status") {
		t.Errorf("the cause shows: %s", text)
	}
}

// The client only learns that the request is in force. The log has the error with its cause, and the message a reference to it.
func TestAnErrorOfWhatIsInForce(t *testing.T) {
	s, log := newTestServer()
	for op, err := range map[string]error{"failed": Failed("cannot start it", errors.New("the cause")), "conflict": Conflict("not now"), "unnamed": errors.New("another cause")} {
		Handle(s, op, func(context.Context, struct{}, Progress) (int, error) { return 0, InForce(err) })
	}
	ln, path := listenUnix(t)
	serve(t, s, ln)
	for op, want := range map[string]string{"failed": "cannot start it (reference ", "conflict": "not now", "unnamed": "the operation failed (reference "} {
		_, err := Call[struct{}, int](t.Context(), NewClient(path), op, struct{}{}, nil)
		if e := asError(t, err, CodeInForce); !strings.HasPrefix(e.Message, want) || strings.Contains(e.Message, "cause") {
			t.Errorf("%s: message %q, want %q", op, e.Message, want)
		}
	}
	if text := log.String(); !strings.Contains(text, "the cause") || !strings.Contains(text, "another cause") || strings.Contains(text, CodeInForce) {
		t.Errorf("the log: %s", text)
	}
}

func TestOperationsAreLoggedWithoutTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, log := newTestServer()
		Handle(s, "write", func(_ context.Context, r siteReq, p Progress) (string, error) {
			p("progress-secret")
			time.Sleep(3 * time.Second)
			return "result-secret", nil
		})
		HandleRead(s, "read", func(context.Context, siteReq, Progress) (string, error) {
			return "", Conflict("message-secret")
		})
		ln := newPipeListener()
		serve(t, s, ln)
		req := siteReq{Domain: domain(t, "domain-secret.com"), Note: "note-secret"}
		if _, err := Call[siteReq, string](t.Context(), ln.client(), "write", req, nil); err != nil {
			t.Fatal(err)
		}
		_, err := Call[siteReq, string](t.Context(), ln.client(), "read", req, nil)
		asError(t, err, CodeConflict)
		_, err = Call[json.RawMessage, string](t.Context(), ln.client(), "read", json.RawMessage(`{"field-secret":"value-secret"}`), nil)
		asError(t, err, CodeInvalid)

		var got []string
		for _, e := range log.entries(t) {
			got = append(got, fmt.Sprint(e["op"], " ", e["result"], " ", time.Duration(e["duration"].(float64))))
		}
		if want := []string{"write ok 3s", "read conflict 0s", "read invalid 0s"}; !slices.Equal(got, want) {
			t.Errorf("log = %q, want %q", got, want)
		}
		if strings.Contains(log.String(), "secret") {
			t.Errorf("the log contains request content: %s", log)
		}
	})
}

func TestWritesRunOneAtATimeAndReadsInParallel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		var running, most atomic.Int32
		sleep := func(context.Context, struct{}, Progress) (int, error) {
			n := running.Add(1)
			defer running.Add(-1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			time.Sleep(time.Minute)
			return 0, nil
		}
		// Two names, because the lock is for the whole server.
		Handle(s, "write1", sleep)
		Handle(s, "write2", sleep)
		HandleRead(s, "read", sleep)
		HandleLong(s, "long", sleep)
		ln := newPipeListener()
		serve(t, s, ln)

		// all runs the operations at once and returns how long that took.
		all := func(ops ...string) time.Duration {
			most.Store(0)
			start := time.Now()
			done := make(chan error)
			for _, op := range ops {
				go func() {
					_, err := Call[struct{}, int](t.Context(), ln.client(), op, struct{}{}, nil)
					done <- err
				}()
			}
			for range ops {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
			return time.Since(start)
		}
		if d := all("write1", "write2", "write1"); d != 3*time.Minute || most.Load() != 1 {
			t.Errorf("writes took %v with up to %d at once, want 3m and 1", d, most.Load())
		}
		if d := all("read", "read", "read"); d != time.Minute || most.Load() != 3 {
			t.Errorf("reads took %v with up to %d at once, want 1m and 3", d, most.Load())
		}
		if d := all("write1", "read", "read"); d != time.Minute || most.Load() != 3 {
			t.Errorf("reads beside a write took %v with up to %d at once, want 1m and 3", d, most.Load())
		}
		if d := all("write1", "long", "long"); d != time.Minute || most.Load() != 3 {
			t.Errorf("long operations beside a write took %v with up to %d at once, want 1m and 3", d, most.Load())
		}
	})
}

func TestClientLeavingDoesNotStopAWrite(t *testing.T) {
	testClientLeaving(t, Handle[struct{}, int])
}

func TestClientLeavingDoesNotStopALongOperation(t *testing.T) {
	testClientLeaving(t, HandleLong[struct{}, int])
}

// testClientLeaving registers an operation, which must run to its end.
func testClientLeaving(t *testing.T, handle func(*Server, string, func(context.Context, struct{}, Progress) (int, error))) {
	synctest.Test(t, func(t *testing.T) {
		s, log := newTestServer()
		finished := false
		handle(s, "write", func(ctx context.Context, _ struct{}, p Progress) (int, error) {
			for range 10 {
				time.Sleep(time.Second)
				p("step")
			}
			finished = ctx.Err() == nil
			return 0, nil
		})
		ln := newPipeListener()
		serve(t, s, ln)

		ctx, cancel := context.WithCancel(t.Context())
		_, err := Call[struct{}, int](ctx, ln.client(), "write", struct{}{}, func(string) { cancel() })
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Call = %v, want context.Canceled", err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !finished {
			t.Error("the operation did not finish")
		}
		if e := log.entries(t); len(e) != 1 || e[0]["result"] != "ok" || time.Duration(e[0]["duration"].(float64)) != 10*time.Second {
			t.Errorf("log = %v, want one successful operation of 10s", e)
		}
	})
}

func TestClientLeavingCancelsARead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		var cancelled time.Time
		HandleRead(s, "read", func(ctx context.Context, _ struct{}, _ Progress) (int, error) {
			<-ctx.Done()
			cancelled = time.Now()
			return 0, ctx.Err()
		})
		ln := newPipeListener()
		serve(t, s, ln)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		_, err := Call[struct{}, int](ctx, ln.client(), "read", struct{}{}, nil)
		var e *Error
		if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &e) {
			t.Errorf("Call = %v, want an ordinary error for the deadline", err)
		}
		synctest.Wait()
		if d := cancelled.Sub(start); d != time.Second {
			t.Errorf("the read was cancelled after %v, want 1s", d)
		}
	})
}

func TestQueuedWriteOfAGoneClientIsNotRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		release := make(chan struct{})
		var ran []string
		Handle(s, "write", func(_ context.Context, name string, _ Progress) (int, error) {
			ran = append(ran, name)
			<-release
			return 0, nil
		})
		ln := newPipeListener()
		serve(t, s, ln)
		call := func(ctx context.Context, name string) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := Call[string, int](ctx, ln.client(), "write", name, nil)
				done <- err
			}()
			synctest.Wait()
			return done
		}
		first := call(t.Context(), "first")
		ctx, cancel := context.WithCancel(t.Context())
		gone := call(ctx, "gone")
		last := call(t.Context(), "last")
		cancel()
		if err := <-gone; !errors.Is(err, context.Canceled) {
			t.Errorf("gone = %v", err)
		}
		synctest.Wait()
		close(release)
		if err := errors.Join(<-first, <-last); err != nil {
			t.Error(err)
		}
		if want := []string{"first", "last"}; !slices.Equal(ran, want) {
			t.Errorf("ran %q, want %q", ran, want)
		}
	})
}

// An operation that waits for a lock of its own must not begin once the client has
// given up, but runs to the end if the client leaves after the beginning.
func TestAWaitingWriteOfAGoneClientDoesNotBegin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		lock := make(chan struct{}, 1)
		var began, ended int
		Handle(s, "write", func(ctx context.Context, _ struct{}, _ Progress) (int, error) {
			waiting, begin := Waiting(ctx)
			select {
			case lock <- struct{}{}:
				defer func() { <-lock }()
			case <-waiting.Done():
			}
			if err := begin(); err != nil {
				return 0, err
			}
			began++
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(time.Minute):
			}
			ended++
			return 0, nil
		})
		ln := newPipeListener()
		serve(t, s, ln)
		call := func(limit time.Duration) error {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			_, err := Call[struct{}, int](ctx, ln.client(), "write", struct{}{}, nil)
			synctest.Wait()
			return err
		}

		lock <- struct{}{}
		if err := call(time.Second); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Call = %v", err)
		}
		<-lock
		synctest.Wait()
		if began != 0 {
			t.Error("it began although the client had left")
		}
		if err := call(time.Second); !errors.Is(err, context.DeadlineExceeded) || began != 1 {
			t.Errorf("Call = %v, began %d times", err, began)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if ended != 1 {
			t.Error("it did not go on when the client left")
		}
	})
}

// The client can have left without the server having had time to notice.
func TestBeginLooksAtTheClient(t *testing.T) {
	s, _ := newTestServer()
	var leave func() error
	Handle(s, "write", func(ctx context.Context, _ struct{}, _ Progress) (int, error) {
		_, begin := Waiting(ctx)
		if err := leave(); err != nil {
			return 0, err
		}
		if err := begin(); err != nil {
			return 0, err
		}
		return 1, nil
	})
	ln, path := listenUnix(t)
	serve(t, s, ln)
	for range 200 {
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		leave = conn.(*net.UnixConn).CloseWrite
		send(t, conn, `{"op":"write","req":{}}`+"\n")
		answer, err := io.ReadAll(conn)
		conn.Close()
		if err != nil || !strings.Contains(string(answer), "the client left") {
			t.Fatalf("answer %q, %v", answer, err)
		}
	}
}

func TestShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		start := time.Now()
		ended := map[string]time.Duration{} // guarded by the order of events
		Handle(s, "quick", func(ctx context.Context, _ struct{}, p Progress) (string, error) {
			time.Sleep(shutdownGrace / 2)
			p("still here")
			return "done", ctx.Err()
		})
		HandleRead(s, "read", func(ctx context.Context, _ struct{}, _ Progress) (string, error) {
			<-ctx.Done()
			ended["read"] = time.Since(start)
			return "", ctx.Err()
		})
		ln := newPipeListener()
		stop := serve(t, s, ln)

		type outcome struct {
			res string
			err error
		}
		call := func(op string) <-chan outcome {
			done := make(chan outcome, 1)
			go func() {
				res, err := Call[struct{}, string](t.Context(), ln.client(), op, struct{}{}, nil)
				done <- outcome{res, err}
			}()
			synctest.Wait()
			return done
		}
		idle := ln.connect(t)
		running, queued, read := call("quick"), call("quick"), call("read")
		stop()

		if d := time.Since(start); d != shutdownGrace/2 {
			t.Errorf("Serve returned after %v, want %v", d, shutdownGrace/2)
		}
		if o := <-running; o.err != nil || o.res != "done" {
			t.Errorf("running write = %+v, want it to finish", o)
		}
		if e := asError(t, (<-queued).err, CodeNotStarted); !strings.Contains(e.Message, "shutting down") {
			t.Errorf("queued write: message %q", e.Message)
		}
		asError(t, (<-read).err, CodeFailed)
		if ended["read"] != 0 {
			t.Errorf("the read was cancelled after %v, want at once", ended["read"])
		}
		if n, err := idle.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Errorf("idle connection: %d bytes, %v, want EOF", n, err)
		}
		if _, err := Call[struct{}, string](t.Context(), ln.client(), "read", struct{}{}, nil); err == nil {
			t.Error("the server still accepts connections")
		}
	})
}

func TestShutdownDoesNotWaitForRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		ln := newPipeListener()
		stop := serve(t, s, ln)
		ln.connect(t)
		half := ln.connect(t)
		send(t, half, `{"op":`)
		go io.Copy(io.Discard, half)
		synctest.Wait()
		start := time.Now()
		stop()
		if d := time.Since(start); d != 0 {
			t.Errorf("Serve returned after %v, want at once", d)
		}
	})
}

func TestShutdownCancelsAWriteAfterTheGracePeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		started := make(chan struct{})
		var cancelled time.Time
		Handle(s, "slow", func(ctx context.Context, _ struct{}, _ Progress) (int, error) {
			close(started)
			<-ctx.Done()
			cancelled = time.Now()
			time.Sleep(time.Second) // rolling back
			return 0, ctx.Err()
		})
		ln := newPipeListener()
		stop := serve(t, s, ln)
		go Call[struct{}, int](t.Context(), ln.client(), "slow", struct{}{}, nil)
		<-started
		start := time.Now()
		stop()
		if d := cancelled.Sub(start); d != shutdownGrace {
			t.Errorf("cancelled after %v, want %v", d, shutdownGrace)
		}
		if d := time.Since(start); d != shutdownGrace+time.Second {
			t.Errorf("Serve returned after %v, want it to wait for the operation", d)
		}
	})
}

func TestSlowSenderIsCutOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		ln := newPipeListener()
		serve(t, s, ln)

		silent := ln.connect(t)
		start := time.Now()
		if n, err := silent.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Errorf("silent client: %d bytes, %v, want EOF", n, err)
		}
		if d := time.Since(start); d != readTimeout {
			t.Errorf("a silent client was cut off after %v, want %v", d, readTimeout)
		}

		// Every byte is in time, but the request as a whole is not.
		slow := ln.connect(t)
		start = time.Now()
		cutOff := make(chan struct{})
		go func() {
			defer close(cutOff)
			for {
				if _, err := slow.Write([]byte(" ")); err != nil {
					return
				}
				time.Sleep(time.Second)
			}
		}()
		answer, err := io.ReadAll(slow)
		if err != nil || !strings.Contains(string(answer), CodeInvalid) {
			t.Errorf("slow client: %q, %v", answer, err)
		}
		if d := time.Since(start); d != readTimeout {
			t.Errorf("a slow client was cut off after %v, want %v", d, readTimeout)
		}
		<-cutOff
	})
}

// A client could take each progress message just in time to keep the
// operation, and with it the lock, going for as long as it likes.
func TestSlowReaderDoesNotHoldTheLock(t *testing.T) {
	for name, pause := range map[string]time.Duration{
		"never reads":                     1000 * time.Hour,
		"reads just before each deadline": writeTimeout - time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, log := newTestServer()
				Handle(s, "chatty", func(_ context.Context, _ struct{}, p Progress) (int, error) {
					for range 1000 {
						p("step")
					}
					return 0, nil
				})
				Handle(s, "next", func(context.Context, struct{}, Progress) (int, error) { return 0, nil })
				ln := newPipeListener()
				serve(t, s, ln)

				conn := ln.connect(t)
				send(t, conn, `{"op":"chatty","req":{}}`+"\n")
				go func() {
					buf := make([]byte, 100) // a line at a time
					for {
						time.Sleep(pause)
						if _, err := conn.Read(buf); err != nil {
							return
						}
					}
				}()
				synctest.Wait()
				start := time.Now()
				if _, err := Call[struct{}, int](t.Context(), ln.client(), "next", struct{}{}, nil); err != nil {
					t.Error(err)
				}
				if d := time.Since(start); d > writeTimeout {
					t.Errorf("the next operation waited %v, want at most %v", d, writeTimeout)
				}
				for _, e := range log.entries(t) {
					if e["result"] != "ok" {
						t.Errorf("log = %v, want both operations to succeed", e)
					}
				}
				conn.Close()
				time.Sleep(pause)
			})
		})
	}
}

func TestSlowReaderStillGetsTheResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		Handle(s, "chatty", func(_ context.Context, _ struct{}, p Progress) (int, error) {
			for i := range 3 {
				p(fmt.Sprint("step ", i))
			}
			return 7, nil
		})
		ln := newPipeListener()
		serve(t, s, ln)
		conn := ln.connect(t)
		send(t, conn, `{"op":"chatty","req":{}}`+"\n")
		// The first message is cut off in the middle by the timeout.
		part := make([]byte, 5)
		if _, err := io.ReadFull(conn, part); err != nil {
			t.Fatal(err)
		}
		time.Sleep(writeTimeout + time.Second)
		rest, err := io.ReadAll(conn)
		if want := `{"progress":"step 0"}` + "\n" + `{"result":7}` + "\n"; err != nil || string(part)+string(rest) != want {
			t.Errorf("answer = %q, %v, want %q", string(part)+string(rest), err, want)
		}
	})
}

func TestResultIsNotWaitedForWithTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		Handle(s, "write", func(context.Context, struct{}, Progress) (int, error) { return 0, nil })
		ln := newPipeListener()
		serve(t, s, ln)
		conn := ln.connect(t)
		start := time.Now()
		send(t, conn, `{"op":"write","req":{}}`+"\n") // and never reads the result
		synctest.Wait()
		if _, err := Call[struct{}, int](t.Context(), ln.client(), "write", struct{}{}, nil); err != nil {
			t.Error(err)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("the next operation waited %v", d)
		}
		time.Sleep(writeTimeout)
		synctest.Wait()
		if n, err := conn.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Errorf("after the write timeout: %d bytes, %v, want EOF", n, err)
		}
	})
}

func TestConnectionLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		HandleRead(s, "read", func(context.Context, struct{}, Progress) (int, error) { return 0, nil })
		ln := newPipeListener()
		serve(t, s, ln)
		start := time.Now()
		for range maxConns {
			ln.connect(t)
		}
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := ln.dial(ctx); err == nil {
			t.Errorf("connection %d was accepted", maxConns+1)
		}
		// The idle ones time out, and the server recovers.
		if _, err := Call[struct{}, int](t.Context(), ln.client(), "read", struct{}{}, nil); err != nil {
			t.Error(err)
		}
		if d := time.Since(start); d != readTimeout {
			t.Errorf("served after %v, want %v", d, readTimeout)
		}
	})
}

// A goroutine that outlives its handler must not write after the result.
func TestProgressAfterTheResultIsDropped(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	received := make(chan string)
	go func() {
		data, _ := io.ReadAll(client)
		received <- string(data)
	}()
	a := &answer{conn: server, progressTime: writeTimeout}
	a.progress("in time")
	a.finish(json.RawMessage("1"), nil)
	a.progress("late")
	server.Close()
	if got, want := <-received, `{"progress":"in time"}`+"\n"+`{"result":1}`+"\n"; got != want {
		t.Errorf("answer = %q, want %q", got, want)
	}
}

// unreadable fails the test when the server reads from it or writes to it.
type unreadable struct {
	net.Conn
	t      *testing.T
	closed chan struct{}
}

func (c unreadable) Read([]byte) (int, error) {
	c.t.Error("read from a refused peer")
	return 0, io.EOF
}
func (c unreadable) Write([]byte) (int, error) {
	c.t.Error("wrote to a refused peer")
	return 0, io.EOF
}
func (c unreadable) Close() error { close(c.closed); return nil }

func TestOnlyTheAllowedUserMayConnect(t *testing.T) {
	for name, tt := range map[string]struct {
		allowed, peer uint32
		err           error
	}{
		"another user":        {panelUID, 65534, nil},
		"root":                {panelUID, 0, nil},
		"root, even if asked": {0, 0, nil},
		"unknown peer":        {panelUID, panelUID, errors.New("no credentials")},
	} {
		t.Run(name, func(t *testing.T) {
			s, log := newTestServer()
			s.allowedUID = tt.allowed
			s.peerUID = func(net.Conn) (uint32, error) { return tt.peer, tt.err }
			ln := newPipeListener()
			stop := serve(t, s, ln)
			// More than the limit: refused peers must not use up connections.
			for range maxConns + 1 {
				conn := unreadable{t: t, closed: make(chan struct{})}
				ln.conns <- conn
				<-conn.closed
			}
			stop()
			if e := log.entries(t); len(e) != maxConns+1 || !strings.Contains(e[0]["msg"].(string), "refused") {
				t.Errorf("log has %d lines, want %d: %v", len(e), maxConns+1, e[0])
			}
		})
	}
}

// flakyListener fails with the given errors before it accepts anything.
type flakyListener struct {
	*pipeListener
	errs []error
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if len(l.errs) > 0 {
		err := l.errs[0]
		l.errs = l.errs[1:]
		return nil, err
	}
	return l.pipeListener.Accept()
}

func TestAcceptErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestServer()
		HandleRead(s, "read", func(context.Context, struct{}, Progress) (int, error) { return 0, nil })
		tooMany := &net.OpError{Op: "accept", Err: syscall.EMFILE}
		ln := &flakyListener{newPipeListener(), []error{tooMany, tooMany}}
		serve(t, s, ln)
		if _, err := Call[struct{}, int](t.Context(), ln.client(), "read", struct{}{}, nil); err != nil {
			t.Error(err)
		}

		broken := errors.New("broken")
		if err := s.Serve(t.Context(), &flakyListener{newPipeListener(), []error{broken}}); !errors.Is(err, broken) {
			t.Errorf("Serve = %v, want %v", err, broken)
		}
	})
}

// The largest request of the panel: every cron job of a site, with commands that
// grow the most when JSON escapes them.
func TestAllCronJobsOfASiteFitARequest(t *testing.T) {
	s, _ := newTestServer()
	HandleRead(s, "cron", func(_ context.Context, r api.CronApply, _ Progress) (int, error) { return len(r.Jobs), nil })
	ln, path := listenUnix(t)
	serve(t, s, ln)

	schedule, err := ident.ParseCronExpr("1,2,3,4,5,6,7,8,9 * * * *")
	if err != nil {
		t.Fatal(err)
	}
	site := domain(t, "a.test")
	req := api.CronApply{Site: site, User: ident.DeriveSiteUser(site)}
	for i := range api.MaxCronJobs {
		req.Jobs = append(req.Jobs, api.CronJob{ID: int64(i + 1), Schedule: schedule, Command: strings.Repeat("<", ident.MaxCronCommand), Enabled: true})
	}
	// As the queue sends it: stored as JSON and passed on as it is.
	stored, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	n, err := Call[json.RawMessage, int](t.Context(), NewClient(path), "cron", stored, nil)
	if err != nil || n != api.MaxCronJobs {
		t.Errorf("%d bytes: %d jobs, %v", len(stored), n, err)
	}
}
