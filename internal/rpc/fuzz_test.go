package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
)

// FuzzServerRequest sends arbitrary bytes to the server. Whatever they are, there
// is one answer, it is never "failed" (a panic would be), and the handler only
// sees requests that passed validation.
func FuzzServerRequest(f *testing.F) {
	type request struct {
		Domain  ident.Domain                 `json:"domain"`
		Aliases []ident.Domain               `json:"aliases"`
		Proxy   *ident.ProxyTarget           `json:"proxy"`
		Ports   map[string]ident.Port        `json:"ports"`
		Cron    []struct{ E ident.CronExpr } `json:"cron"`
	}
	s, log := newTestServer()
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
		go func() {
			conn.Write(data)
			io.WriteString(conn, "\n")
		}()
		finals := 0
		for lines := bufio.NewScanner(conn); lines.Scan(); {
			var r response
			if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
				t.Fatalf("answer %q: %v", lines.Bytes(), err)
			}
			if r.Error != nil && r.Error.Code == CodeFailed {
				t.Fatalf("answer %q, log:\n%s", lines.Bytes(), log)
			}
			if r.Error != nil || r.Result != nil {
				finals++
			}
		}
		if finals != 1 {
			t.Fatalf("%d final answers, want 1", finals)
		}
	})
}
