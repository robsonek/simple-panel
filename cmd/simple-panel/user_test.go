package main

import (
	"bytes"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
)

func TestSetupLink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	link := func(uid int, args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := setupLink(t.Context(), uid, append([]string{"--db", path}, args...), &stdout, &stderr)
		return code, strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String())
	}
	// Root's files would keep the panel out.
	if code, _, stderr := link(0, "--first"); code != 1 || !strings.Contains(stderr, "root") {
		t.Errorf("as root: %d %s", code, stderr)
	}
	if code, out, _ := link(990); code != 2 || out != "" {
		t.Errorf("no arguments: %d %s", code, out)
	}
	code, token, stderr := link(990, "--first")
	if code != 0 || token == "" {
		t.Fatalf("first link: %d %s", code, stderr)
	}

	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service := auth.NewWeak(db, time.Now, rand.Reader)
	pending, err := service.PendingSetup(t.Context(), token)
	if err != nil || pending.Login != "" {
		t.Fatalf("%+v, %v", pending, err)
	}
	if _, _, err := service.RedeemSetupToken(t.Context(), token, "bob", "correct horse battery", pending.TOTP.Code(time.Now())); err != nil {
		t.Fatal(err)
	}

	if code, token, _ := link(990, "--first"); code != 0 || token != "" {
		t.Errorf("a link for a first account that exists: %d %q", code, token)
	}
	if code, token, stderr := link(990, "--", "eve"); code != 1 || token != "" || stderr != "there is no account with this login" {
		t.Errorf("unknown account: %d %q %q", code, token, stderr)
	}
	code, token, stderr = link(990, "--", "bob")
	if code != 0 {
		t.Fatalf("%d %s", code, stderr)
	}
	if pending, err := service.PendingSetup(t.Context(), token); err != nil || pending.Login != "bob" {
		t.Errorf("%+v, %v", pending, err)
	}
}
