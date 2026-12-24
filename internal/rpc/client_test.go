package rpc

import (
	"bufio"
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// fakeAgent answers one request with the given bytes and closes.
func fakeAgent(t *testing.T, answer string) *Client {
	t.Helper()
	ln, path := listenUnix(t)
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n')
		conn.Write([]byte(answer))
	}()
	return NewClient(path)
}

func TestTransportProblemsAreOrdinaryErrors(t *testing.T) {
	for name, c := range map[string]*Client{
		"no socket":          NewClient(filepath.Join(t.TempDir(), "none")),
		"no answer":          fakeAgent(t, ""),
		"cut off":            fakeAgent(t, `{"progress":"x"}`+"\n"+`{"res`),
		"only progress":      fakeAgent(t, `{"progress":"x"}`+"\n"),
		"meaningless answer": fakeAgent(t, "{}\n"),
		"not JSON":           fakeAgent(t, "hello\n"),
		"wrong result type":  fakeAgent(t, `{"result":"text"}`+"\n"),
	} {
		_, err := Call[struct{}, int](t.Context(), c, "op", struct{}{}, nil)
		var e *Error
		if err == nil || errors.As(err, &e) {
			t.Errorf("%s: error = %v (%T), want an ordinary error", name, err, err)
		}
	}
}

func TestCallRefusesAnUnsetIdentifier(t *testing.T) {
	c := &Client{dial: func(context.Context) (net.Conn, error) {
		t.Error("connected although there is nothing to send")
		return nil, errors.New("no")
	}}
	if _, err := Call[struct{ D ident.Domain }, int](t.Context(), c, "op", struct{ D ident.Domain }{}, nil); err == nil {
		t.Error("Call succeeded")
	}
}

func TestNotConnectedMeansNothingWasSent(t *testing.T) {
	stopped, path := listenUnix(t)
	stopped.(*net.UnixListener).SetUnlinkOnClose(false)
	stopped.Close()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tt := range map[string]struct {
		ctx    context.Context
		client *Client
		want   bool
	}{
		"no socket":           {t.Context(), NewClient(filepath.Join(t.TempDir(), "none")), true},
		"nobody listens":      {t.Context(), NewClient(path), true},
		"cancelled before":    {cancelled, NewClient(path), true},
		"no answer":           {t.Context(), fakeAgent(t, ""), false},
		"an error":            {t.Context(), fakeAgent(t, `{"error":{"code":"failed","message":"x"}}`+"\n"), false},
		"cut off":             {t.Context(), fakeAgent(t, `{"progress":"x"}`+"\n"), false},
		"not a valid request": {t.Context(), fakeAgent(t, ""), false},
	} {
		var req any = struct{}{}
		if name == "not a valid request" {
			req = make(chan int) // trying again would not help
		}
		_, err := Call[any, int](tt.ctx, tt.client, "op", req, nil)
		if err == nil || errors.Is(err, ErrNotConnected) != tt.want {
			t.Errorf("%s: %v, want ErrNotConnected: %v", name, err, tt.want)
		}
		if tt.ctx.Err() != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v, want the reason too", name, err)
		}
	}
}

func TestPing(t *testing.T) {
	if err := NewClient(filepath.Join(t.TempDir(), "none")).Ping(t.Context()); !errors.Is(err, ErrNotConnected) {
		t.Errorf("no socket: %v", err)
	}
	ln, path := listenUnix(t)
	defer ln.Close()
	if err := NewClient(path).Ping(t.Context()); err != nil {
		t.Errorf("an agent that listens: %v", err)
	}
}

// A client that has waited long enough learns whether the operation has started.
func TestCallWithin(t *testing.T) {
	s, _ := newTestServer()
	running, release := make(chan struct{}, 10), make(chan struct{})
	Handle(s, "write", func(_ context.Context, name string, _ Progress) (string, error) {
		running <- struct{}{}
		<-release
		return name, nil
	})
	ln, path := listenUnix(t)
	serve(t, s, ln)
	c := NewClient(path)
	start, stop := context.WithCancel(t.Context())
	defer stop()
	type outcome struct {
		name string
		err  error
	}
	first := make(chan outcome, 1)
	go func() {
		name, err := CallWithin[string, string](t.Context(), start, c, "write", "first", nil)
		first <- outcome{name, err}
	}()
	<-running
	stop() // it has started already

	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := CallWithin[string, string](t.Context(), short, c, "write", "second", nil)
	asError(t, err, CodeNotStarted)

	close(release)
	if got := <-first; got.name != "first" || got.err != nil {
		t.Errorf("first = %q, %v", got.name, got.err)
	}
	select {
	case <-running:
		t.Error("the second operation started after the client had taken it back")
	case <-time.After(50 * time.Millisecond):
	}
}
