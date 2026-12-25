package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

func TestThePanelSaysThatItCannotStart(t *testing.T) {
	old := fullFor
	fullFor = 3 * time.Second
	defer func() { fullFor = old }()
	// A free port, which somebody else could only take in this moment.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	ln.Close()
	ended := make(chan error, 1)
	reason := &store.FullError{Err: errors.New("no space")}
	go func() { ended <- serveFull(t.Context(), serveOptions{listen: address, db: "/x/panel.db"}, reason) }()
	var res *http.Response
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if res, err = http.Get("http://" + address + "/sites"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "The disk of the server is full") {
		t.Errorf("%d %s", res.StatusCode, body)
	}
	// systemd starts the program again only after an error.
	if err := <-ended; !errors.Is(err, reason) || !strings.Contains(err.Error(), "/x/panel.db") {
		t.Errorf("error %v", err)
	}
}
