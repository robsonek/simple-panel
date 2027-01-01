package rpc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
)

// Server runs registered operations for one user.
type Server struct {
	allowedUID uint32
	log        *slog.Logger
	peerUID    func(net.Conn) (uint32, error) // replaced in tests
	ops        map[string]operation
	writing    chan struct{} // holds an element while a Handle operation runs
	conns      chan struct{} // holds an element per connection
	decoding   chan struct{} // holds an element per request being decoded
}

// NewServer returns a server that answers only processes of the user
// allowedUID, and never root.
func NewServer(allowedUID uint32, log *slog.Logger) *Server {
	return &Server{
		allowedUID: allowedUID,
		log:        log,
		peerUID:    peerUID,
		ops:        map[string]operation{},
		writing:    make(chan struct{}, 1),
		conns:      make(chan struct{}, maxConns),
		decoding:   make(chan struct{}, maxDecoding),
	}
}

type operation struct {
	kind kind
	// prepare decodes and validates a request and returns the call to make.
	prepare func(req []byte) (call, error)
}

// kind is how an operation runs.
type kind int

const (
	reading  kind = iota // see HandleRead
	changing             // see Handle
	lasting              // see HandleLong
)

type call func(context.Context, Progress) (json.RawMessage, error)

// Handle registers an operation that changes something. Such operations run one
// at a time across the whole server, and to the end even if the client leaves.
// Their context is only cancelled when the server has to stop. One that has to wait
// for something first uses Waiting.
//
// The handler gets requests that were decoded without unknown fields and passed
// ident.RequireSet. An *Error it returns goes to the client; the details of any
// other error, or of a panic, only go to the log and must not contain secrets.
// A panic in a goroutine that the handler starts would end the agent.
//
// All operations must be registered before Serve. Registering a name twice
// panics.
func Handle[Req, Resp any](s *Server, op string, h func(context.Context, Req, Progress) (Resp, error)) {
	register(s, op, changing, h)
}

// HandleRead registers an operation that changes nothing. It is like Handle,
// but such operations run in parallel with all others, and their context is
// cancelled as soon as the client leaves or the server stops.
func HandleRead[Req, Resp any](s *Server, op string, h func(context.Context, Req, Progress) (Resp, error)) {
	register(s, op, reading, h)
}

// HandleLong registers an operation that changes something and may take hours. It
// is like Handle, but such operations run next to all others. The handler has to
// see to it that they do not get into each other's way, and uses Waiting for the
// locks that this takes.
func HandleLong[Req, Resp any](s *Server, op string, h func(context.Context, Req, Progress) (Resp, error)) {
	register(s, op, lasting, h)
}

// Operations returns the names of the registered operations, sorted.
func (s *Server) Operations() []string { return slices.Sorted(maps.Keys(s.ops)) }

// Long returns the names of those that were registered with HandleLong, sorted.
func (s *Server) Long() []string {
	return slices.DeleteFunc(s.Operations(), func(op string) bool { return s.ops[op].kind != lasting })
}

func register[Req, Resp any](s *Server, op string, k kind, h func(context.Context, Req, Progress) (Resp, error)) {
	if _, ok := s.ops[op]; ok {
		panic(fmt.Sprintf("rpc: operation %q is registered twice", op))
	}
	s.ops[op] = operation{kind: k, prepare: func(data []byte) (call, error) {
		var req Req
		if len(data) == 0 || string(data) == "null" {
			return nil, Invalid("req is required")
		}
		if err := decode(data, &req); err != nil {
			return nil, err
		}
		if err := ident.RequireSet(req); err != nil {
			return nil, Invalid(err.Error())
		}
		return func(ctx context.Context, p Progress) (json.RawMessage, error) {
			resp, err := h(ctx, req, p)
			if err != nil {
				return nil, err
			}
			return json.Marshal(resp)
		}, nil
	}}
}

// decode accepts exactly one JSON value without unknown fields.
func decode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return Invalid(strings.TrimPrefix(err.Error(), "json: "))
	}
	if _, err := dec.Token(); err != io.EOF {
		return errTrailingData
	}
	return nil
}

// tooManyValues reports whether JSON text has more than limit values, counting
// containers and everything in them but not the keys of objects. The count is
// exact up to the first syntax error, which is as far as a decoder gets.
func tooManyValues(text []byte, limit int) bool {
	n := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case ' ', '\t', '\r', '\n', ',', ']', '}':
			continue
		case ':':
			n-- // the string before it was a key
			continue
		case '{', '[':
		case '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		default: // a number, true, false or null
			for i+1 < len(text) && strings.IndexByte(" \t\r\n,:[]{}\"", text[i+1]) < 0 {
				i++
			}
		}
		if n++; n > limit {
			return true
		}
	}
	return false
}

// Answer performs the request in line as if an allowed client had sent it, which stays until the
// end. It is for tests: they cannot connect where there are no peer credentials.
func (s *Server) Answer(ctx context.Context, line []byte) (json.RawMessage, error) {
	name, op, do, err := s.prepare(line)
	if err != nil {
		return nil, s.report(name, 0, err)
	}
	result, duration, err := s.run(ctx, ctx, func() error { return nil }, op, do, func(string) {})
	if reported := s.report(name, duration, err); reported != nil {
		return nil, reported
	}
	return result, nil
}

// Serve answers connections until ctx ends or ln fails, and closes ln. It then
// cancels reads at once and Handle operations after shutdownGrace, and returns
// when all of them have ended. The result is nil if ctx ended.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	serving, stop := context.WithCancel(ctx)
	defer stop()
	running, cancelRunning := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRunning()
	defer context.AfterFunc(serving, func() { ln.Close() })()

	var conns sync.WaitGroup
	err := s.accept(serving, ln, func(conn net.Conn) {
		conns.Go(func() {
			defer func() { <-s.conns }()
			s.serveConn(serving, running, conn)
		})
	})
	ln.Close()
	stop()

	force := time.AfterFunc(shutdownGrace, cancelRunning)
	defer force.Stop()
	conns.Wait()
	return err
}

// accept passes each connection of the allowed user to start, which must take
// an element from s.conns when it is done with it.
func (s *Server) accept(ctx context.Context, ln net.Listener, start func(net.Conn)) error {
	for {
		select {
		case s.conns <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		conn, err := ln.Accept()
		if err == nil && s.allowed(conn) {
			start(conn)
			continue
		}
		<-s.conns
		switch {
		case err == nil:
			conn.Close()
		case ctx.Err() != nil:
			return nil //nolint:nilerr // ln was closed because ctx has ended
		case outOfResources(err):
			s.log.Error("cannot accept connections", "error", err)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
		default:
			return err
		}
	}
}

// outOfResources reports whether accepting may work again later.
func outOfResources(err error) bool {
	for _, errno := range []syscall.Errno{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// allowed checks who opened a connection, without reading from it.
func (s *Server) allowed(conn net.Conn) bool {
	uid, err := s.peerUID(conn)
	switch {
	case err != nil:
		s.log.Warn("connection refused", "error", err)
	case uid != s.allowedUID || uid == 0:
		s.log.Warn("connection refused", "uid", uid)
	default:
		return true
	}
	return false
}

var (
	errClientLeft   = &Error{Code: CodeNotStarted, Message: "the client left before the operation started"}
	errStopping     = &Error{Code: CodeNotStarted, Message: "the agent is shutting down, the operation was not started"}
	errTrailingData = Invalid("unexpected data after the request")
)

// serveConn answers the request on conn. The context serving ends when the
// server stops, running when it cannot wait for operations any longer.
func (s *Server) serveConn(serving, running context.Context, conn net.Conn) {
	defer conn.Close()
	a := &answer{conn: conn, progressTime: writeTimeout}

	line, err := readRequest(serving, conn)
	if errors.Is(err, errNoRequest) {
		return
	}
	var name string
	var op operation
	var do call
	if err == nil {
		name, op, do, err = s.prepare(line)
	}
	if err != nil {
		a.finish(nil, s.report(name, 0, err))
		return
	}

	// attached ends when nobody waits for the answer any more, or when the
	// client breaks the protocol by sending something else.
	client := newPeer(conn)
	attached, detach := context.WithCancelCause(serving)
	go func() { detach(client.wait()) }()

	result, duration, err := s.run(attached, running, client.check, op, do, a.progress)
	a.finish(result, s.report(name, duration, err))
}

// errNoRequest means that the client sent nothing at all.
var errNoRequest = errors.New("no request")

// readRequest returns the line with the request. It gives up after readTimeout
// or when the server stops.
func readRequest(serving context.Context, conn net.Conn) ([]byte, error) {
	conn.SetReadDeadline(time.Now().Add(readTimeout))
	defer conn.SetReadDeadline(time.Time{})
	defer context.AfterFunc(serving, func() { conn.SetReadDeadline(time.Now()) })()

	const limit = maxRequest + 1 // with the newline
	r := bufio.NewReader(io.LimitReader(conn, limit))
	line, err := r.ReadBytes('\n')
	switch {
	case err == nil && (r.Buffered() > 0 || errors.Is(newPeer(conn).check(), errTrailingData)):
		return nil, errTrailingData
	case err == nil:
		return line, nil
	case len(line) == 0:
		return nil, errNoRequest
	case len(line) == limit:
		return nil, Invalid("the request is too long")
	default:
		return nil, Invalid("the request is incomplete")
	}
}

// prepare finds the operation for a request line and validates the request. The
// returned name is empty unless it is that of an operation.
func (s *Server) prepare(line []byte) (name string, op operation, do call, err error) {
	s.decoding <- struct{}{}
	defer func() { <-s.decoding }()
	defer recoverTo(&err)
	if tooManyValues(line, maxValues) {
		return "", op, nil, Invalid("the request has too many values")
	}
	var r request
	if err := decode(line, &r); err != nil {
		return "", op, nil, err
	}
	op, ok := s.ops[r.Op]
	if !ok {
		return "", op, nil, &Error{Code: CodeUnknownOp, Message: "the agent does not know this operation"}
	}
	name = r.Op
	do, err = op.prepare(r.Req)
	return name, op, do, err
}

// run makes a prepared call, for an operation of Handle once it is its turn. check
// tells why the client does not wait for it any more, if so.
func (s *Server) run(attached, running context.Context, check func() error, op operation, do call, p Progress) (result json.RawMessage, d time.Duration, err error) {
	ctx := attached
	if op.kind != reading {
		if op.kind == changing {
			select {
			case s.writing <- struct{}{}:
				defer func() { <-s.writing }()
			case <-attached.Done():
			}
		}
		ctx = context.WithValue(running, attachmentKey{}, attachment{attached, check})
	}
	// Its turn may have come at the same moment.
	if err := (attachment{attached, check}).err(); err != nil {
		return nil, 0, err
	}
	start := time.Now()
	defer func() { d = time.Since(start) }()
	defer recoverTo(&err)
	result, err = do(ctx, p)
	if err != nil && errors.Is(context.Cause(ctx), errTrailingData) && errors.Is(err, context.Canceled) {
		err = errTrailingData // the reason why a read was cancelled
	}
	return result, 0, err
}

// attachment is the client of a request, as long as it waits for the answer.
type attachment struct {
	ctx   context.Context // ends when it does not any more
	check func() error    // see peer
}

// err returns why nobody waits for the answer, or nil.
func (a attachment) err() error {
	if a.ctx.Err() != nil {
		if cause, ok := errors.AsType[*Error](context.Cause(a.ctx)); ok {
			return cause
		}
		return errStopping
	}
	// Whoever is to end ctx may not have come to it yet, although the client left
	// long ago, for example while its request was being decoded. This decides.
	return a.check()
}

type attachmentKey struct{}

// Waiting is for a Handle operation that has to wait for something, such as a lock,
// before it changes anything. The context ends when the client leaves, unlike that
// of the operation, so that it never begins later for a client that has given up.
//
// Once the wait is over, the operation has to call begin. An error means that the
// client has left, and the operation has to return it. Otherwise it has begun, and
// what the client does makes no difference any more.
func Waiting(ctx context.Context) (waiting context.Context, begin func() error) {
	client, ok := ctx.Value(attachmentKey{}).(attachment)
	if !ok { // not called by a Server
		return ctx, ctx.Err
	}
	return client.ctx, client.err
}

// Begun returns ctx for what an operation still has to do once it has called begin: whoever waits with it does not ask for the client
// any more.
func Begun(ctx context.Context) context.Context { return context.WithValue(ctx, attachmentKey{}, nil) }

// Attached returns ctx as the handler of a Handle operation gets it whose client waits for
// the answer until client ends. It is for tests of handlers that use Waiting.
func Attached(ctx, client context.Context) context.Context {
	return context.WithValue(ctx, attachmentKey{}, attachment{client, func() error { return nil }})
}

type panicError struct {
	value any
	stack []byte
}

func (e *panicError) Error() string { return fmt.Sprintf("panic: %v", e.value) }

// recoverTo turns a panic into an error. It must be deferred itself.
func recoverTo(err *error) {
	if v := recover(); v != nil {
		*err = &panicError{v, debug.Stack()}
	}
}

// report logs the outcome of an operation and returns the error for the client, or nil. Its message can quote a site, so nothing
// in it changes the order of the text or how a terminal shows it. It can have several lines: some errors say below the reason what
// helps, and some have all that a program has said.
func (s *Server) report(name string, d time.Duration, err error) *Error {
	e := s.logged(name, d, err)
	if e == nil {
		return nil
	}
	code := e.Code
	if _, ok := err.(*inForce); ok { //nolint:errorlint // InForce is the last that is said of an error, and errors.As can panic, see reported
		code = CodeInForce
	}
	return &Error{Code: code, Message: status.Plain(e.Message)}
}

// logged is report with the code that the error has. It logs no messages except those of failures, because they may repeat
// parts of the request.
func (s *Server) logged(name string, d time.Duration, err error) *Error {
	attrs := []any{"op", name, "duration", d}
	if err == nil {
		s.log.Info("operation", append(attrs, "result", "ok")...)
		return nil
	}
	e := reported(err)
	if e == nil {
		e = Failed("the operation failed", nil)
	}
	attrs = append(attrs, "result", e.Code)
	if e.Code != CodeFailed {
		s.log.Info("operation", attrs...)
		return e
	}
	ref := rand.Text()[:8]
	attrs = append(attrs, "reference", ref, "error", err)
	if e.cause != nil {
		attrs = append(attrs, "cause", e.cause)
	}
	if p, ok := err.(*panicError); ok { //nolint:errorlint // recoverTo wraps it in nothing, and errors.As can panic, see reported
		attrs = append(attrs, "stack", string(p.stack))
	}
	s.log.Error("operation", attrs...)
	return Failed(fmt.Sprintf("%s (reference %s)", e.Message, ref), nil)
}

// reported returns the *Error in err, or nil. An error may be a nil pointer in
// an interface, whose methods panic; slog copes with that, errors.As does not.
func reported(err error) (e *Error) {
	defer func() { _ = recover() }()
	errors.As(err, &e)
	return e
}

// answer writes the response lines of one request.
type answer struct {
	conn net.Conn

	mu           sync.Mutex
	progressTime time.Duration // left for writing progress messages
	noProgress   bool
	unsent       []byte // rest of a progress line that was cut off
}

// progress may make the operation wait for the client, but for no more than
// writeTimeout over all messages: the operation may hold the lock. A message is
// one line, also if it quotes a site, which could pass a line of its own off as
// one of the panel.
func (a *answer) progress(msg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.noProgress {
		return
	}
	msg = status.Line(msg)
	line := encode(response{Progress: &msg})
	start := time.Now()
	a.conn.SetWriteDeadline(start.Add(a.progressTime))
	n, err := a.conn.Write(line)
	a.progressTime -= time.Since(start)
	if err != nil {
		a.noProgress = true
		if n > 0 {
			a.unsent = line[n:]
		}
	}
}

// finish sends the result, or the error if there is one.
func (a *answer) finish(result json.RawMessage, err *Error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noProgress = true
	if err != nil {
		result = nil
	}
	a.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	// If the client has left, the log has the outcome.
	_, _ = a.conn.Write(append(a.unsent, encode(response{Result: result, Error: err})...))
}

func encode(r response) []byte {
	// This cannot fail: Result, the only raw part, comes from json.Marshal.
	line, _ := json.Marshal(r)
	return append(line, '\n')
}
