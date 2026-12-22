package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
)

// panicLog keeps the last log line about a panic, which is one with a stack.
type panicLog struct{ last atomic.Pointer[string] }

func (l *panicLog) Write(line []byte) (int, error) {
	if bytes.Contains(line, []byte(`"stack":`)) {
		text := string(line)
		l.last.Store(&text)
	}
	return len(line), nil
}

// FuzzServerRequest sends arbitrary bytes to the server. Whatever they are, there
// is one answer, nothing panics, and the handler only sees requests that passed
// validation.
func FuzzServerRequest(f *testing.F) {
	type request struct {
		Domain  ident.Domain                 `json:"domain"`
		Aliases []ident.Domain               `json:"aliases"`
		Proxy   *ident.ProxyTarget           `json:"proxy"`
		Ports   map[string]ident.Port        `json:"ports"`
		Cron    []struct{ E ident.CronExpr } `json:"cron"`
	}
	s, _ := newTestServer()
	var panics panicLog
	s.log = slog.New(slog.NewJSONHandler(&panics, nil))
	h := func(_ context.Context, r request, p Progress) (request, error) {
		if err := ident.RequireSet(r); err != nil {
			panic(err)
		}
		p("working")
		return r, nil
	}
	Handle(s, "write", h)
	HandleRead(s, "read", h)
	ln := newPipeListener()
	serve(f, s, ln)

	f.Add([]byte(`{"op":"write","req":{"domain":"example.com","aliases":["www.example.com"],"ports":{"a":80},"cron":[{"E":"* * * * *"}]}}`))
	f.Add([]byte(`{"op":"read","req":{"domain":"example.com","proxy":"http://127.0.0.1:3000"}}`))
	f.Add([]byte(`{"op":"read","req":{"domain":"example.com"}}` + "\n" + `{"op":"read"}`))
	f.Add([]byte(`{"op":"write","req":{"domain":"example.com"}}` + "\n"))
	f.Add([]byte(`{"op":"none","req":{}}`))
	f.Add([]byte(`{"op":"read","req":` + strings.Repeat("[", 20000)))
	f.Add([]byte("\xff\x00{}"))
	f.Add([]byte(strings.Repeat(" ", maxRequest+1)))

	f.Fuzz(func(t *testing.T, data []byte) {
		conn, err := ln.dial(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		// One write: a newline sent later would be extra data after a request that
		// already ends in one.
		go conn.Write(append(bytes.Clone(data), '\n'))
		finals := 0
		for lines := bufio.NewScanner(conn); lines.Scan(); {
			var r response
			if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
				t.Fatalf("answer %q: %v", lines.Bytes(), err)
			}
			if r.Error != nil || r.Result != nil {
				finals++
			}
		}
		if finals != 1 {
			t.Fatalf("%d final answers, want 1", finals)
		}
		if line := panics.last.Load(); line != nil {
			t.Fatalf("a panic was logged: %s", *line)
		}
	})
}
