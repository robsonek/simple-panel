package main

import (
	"bytes"
	"crypto/rand"
	"path/filepath"
	"regexp"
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

func TestAccountsOnTheServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	run := func(command func(...string) int, args ...string) int {
		return command(append([]string{"--db", path}, args...)...)
	}
	var stdout, stderr bytes.Buffer
	link := func(args ...string) int {
		stdout.Reset()
		stderr.Reset()
		return setupLink(t.Context(), 990, args, &stdout, &stderr)
	}
	manage := func(args ...string) int {
		stdout.Reset()
		stderr.Reset()
		return accounts(t.Context(), 990, args, &stdout, &stderr)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service := auth.NewWeak(db, time.Now, rand.Reader)
	if code := run(link, "--first"); code != 0 {
		t.Fatalf("%d %s", code, &stderr)
	}
	first := strings.TrimSpace(stdout.String()) // as the setup prints it
	for _, login := range []string{"bob", "anna"} {
		if code := run(link, "--new", "--", login); code != 0 {
			t.Fatalf("%d %s", code, &stderr)
		}
		token := strings.TrimSpace(stdout.String())
		if code := run(manage); code != 0 || !regexp.MustCompile(login+" +not yet, the link works until ").MatchString(stdout.String()) {
			t.Errorf("list with a link: %d %s", code, &stdout)
		}
		pending, err := service.PendingSetup(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := service.RedeemSetupToken(t.Context(), token, login, "correct horse battery", pending.TOTP.Code(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := service.PendingSetup(t.Context(), first); err != auth.ErrSetupToken {
		t.Errorf("the link of the setup after \"user add\": %v", err)
	}
	for login, want := range map[string]string{"root": "It cannot be root or panel", "a b": "the login must have", "bob": "already taken"} {
		if code := run(link, "--new", "--", login); code != 1 || !strings.Contains(stderr.String(), want) || stdout.Len() > 0 {
			t.Errorf("a link for %q: %d %s", login, code, &stderr)
		}
	}
	if code := run(manage, "--delete", "--", "eve"); code != 1 || !strings.Contains(stderr.String(), "no account with this login") {
		t.Errorf("delete an unknown one: %d %s", code, &stderr)
	}
	if code := run(manage, "--delete", "--", "bob"); code != 0 || !strings.Contains(stdout.String(), "The account is deleted, and its sessions have ended.") || !strings.Contains(stdout.String(), "sudo simple-panel access reset") {
		t.Errorf("delete: %d %s", code, &stderr)
	}
	if code := run(manage, "--delete", "--", "anna"); code != 1 || !strings.Contains(stderr.String(), "the last account") {
		t.Errorf("delete the last one: %d %s", code, &stderr)
	}
	if code := run(manage); code != 0 || strings.Contains(stdout.String(), "bob") || !strings.Contains(stdout.String(), "anna") {
		t.Errorf("list: %d %s", code, &stdout)
	}
	if code := accounts(t.Context(), 0, []string{"--db", path}, &stdout, &stderr); code != 1 {
		t.Errorf("as root: %d", code)
	}
	entries, err := db.ListAudit(t.Context(), 0, 1)
	if err != nil || len(entries) != 1 || entries[0].Actor != "root" || entries[0].Action != "account.delete" || entries[0].Target != "bob" {
		t.Errorf("audit log: %+v, %v", entries, err)
	}
}
