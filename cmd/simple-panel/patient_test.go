package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// The question before a site is brought back can take longer than the server waits for anything else, see patient in
// package web. Neither the end of the time for reading nor that for writing may cut it off.
func TestAnAnswerCanTakeLongerThanTheServerAllowsOtherwise(t *testing.T) {
	const wait = 400 * time.Millisecond
	for name, patient := range map[string]bool{"patient": true, "not": false} {
		server := httptest.NewUnstartedServer(nil)
		server.Config = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil || r.PostForm.Get("a") != "b" {
				t.Error(err)
			}
			if patient {
				if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
					t.Error(err)
				}
			}
			select {
			case <-r.Context().Done():
				t.Errorf("%s: the request has ended: %v", name, r.Context().Err())
			case <-time.After(wait):
			}
			_, _ = io.WriteString(w, "done")
		}), slog.New(slog.DiscardHandler))
		server.Config.ReadTimeout, server.Config.WriteTimeout = wait/4, wait/2
		server.Start()
		res, err := http.PostForm(server.URL, url.Values{"a": {"b"}})
		got := ""
		if err == nil {
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			got = string(body)
		}
		if (got == "done") != patient {
			t.Errorf("%s: %q, %v", name, got, err)
		}
		server.Close()
	}
}
