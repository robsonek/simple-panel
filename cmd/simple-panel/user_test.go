package main

import (
	"bytes"
	"crypto/rand"
	"path/filepath"
	"slices"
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

	var stderr2 bytes.Buffer
	if code := audit(t.Context(), 0, []string{"--db", path, "x", "y"}, &stderr2); code != 1 {
		t.Errorf("audit as root: %d", code)
	}
	if code := audit(t.Context(), 990, []string{"--db", path, "--", "gate.allow", "everybody"}, &stderr2); code != 0 {
		t.Errorf("audit: %d %s", code, stderr2.String())
	}
	entries, err := db.ListAudit(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, strings.Join([]string{e.Actor, e.Action, e.Target, e.Result}, " | "))
	}
	if want := []string{"root | gate.allow | everybody | ok", "root | account.link | bob | ok", "root | account.link | a new account | ok"}; !slices.Equal(got, want) {
		t.Errorf("audit log %q, want %q", got, want)
	}
}
