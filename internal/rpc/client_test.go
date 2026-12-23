package rpc

import (
	"bufio"
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"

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
