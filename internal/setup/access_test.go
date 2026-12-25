package setup

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
)

func TestParseNetworks(t *testing.T) {
	got, err := ParseNetworks([]string{"192.0.2.7", "198.51.100.9/24", "2001:db8::1", "2001:db8:1::1/48", "198.51.100.0/24"})
	if want := "[192.0.2.7/32 198.51.100.0/24 2001:db8::1/128 2001:db8:1::/48]"; err != nil || fmt.Sprint(got) != want {
		t.Errorf("%v, %v, want %s", got, err, want)
	}
	for _, arg := range []string{"", "x", "192.0.2.0/33", "192.0.2.0/24;", "192.0.2.1 192.0.2.2", "fe80::1%eth0", "0.0.0.0/0", "::/0", "::ffff:192.0.2.1", "::ffff:192.0.2.0/120", "all", "192.0.2.1\nallow all"} {
		if got, err := ParseNetworks([]string{arg}); err == nil {
			t.Errorf("%q: %v", arg, got)
		}
	}
}

func TestAllowAccess(t *testing.T) {
	h := ready(t)
	networks := must(ParseNetworks([]string{"192.0.2.0/24", "2001:db8::/32"}))
	if err := h.AllowAccess(t.Context(), networks); err != nil {
		t.Fatal(err)
	}
	const want = "# Written by \"simple-panel access allow\".\nallow 192.0.2.0/24;\nallow 2001:db8::/32;\ndeny all;\n"
	if got := h.read(allowList); got != want || !strings.Contains(h.loaded["nginx.service"], want) {
		t.Errorf("list %q", got)
	}
	// The setup keeps it.
	h.statuses = func(string) int { return 403 }
	h.mustSetup(answers())
	if h.read(allowList) != want {
		t.Error("the setup changed the list")
	}
	h.statuses = nil

	h.fail["nginx -t"] = "broken"
	if err := h.AllowAccess(t.Context(), networks[:1]); err == nil || h.read(allowList) != want {
		t.Errorf("not rolled back: %v", err)
	}
	if err := h.AllowAccess(t.Context(), nil); err == nil || h.read(allowList) != want {
		t.Errorf("not rolled back: %v", err)
	}
	delete(h.fail, "nginx -t")
	// The reload is only a signal.
	h.statuses = func(string) int { return 403 }
	if err := h.AllowAccess(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "nginx does not use the new list") {
		t.Errorf("%v", err)
	}
	h.statuses = nil
	if err := h.AllowAccess(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if ok, _ := h.exists(allowList); ok || strings.Contains(h.loaded["nginx.service"], "deny all") {
		t.Error("the list is still there")
	}
}

func TestTheAuditLogHasWhatRootDoes(t *testing.T) {
	h := ready(t)
	h.audited = nil
	for _, do := range []func() error{
		func() error {
			return h.AllowAccess(t.Context(), must(ParseNetworks([]string{"192.0.2.7", "2001:db8::/32"})))
		},
		func() error { return h.AllowAccess(t.Context(), nil) },
		func() error { return h.ResetGate(t.Context()) },
		func() error { return h.setup(answers()) },
	} {
		if err := do(); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"gate.allow 192.0.2.7/32 2001:db8::/32", "gate.allow everybody", "gate.password panel", "server.setup"}; !slices.Equal(h.audited, want) {
		t.Errorf("%q, want %q", h.audited, want)
	}
	// Commands of other packages. There is no log before the panel has run.
	h.audited = nil
	h.auditIfThere(t.Context(), "backup.restore", "a.example")
	h.write(agent.PanelDatabase, "")
	h.auditIfThere(t.Context(), "backup.restore", "b.example")
	if want := []string{"backup.restore b.example"}; !slices.Equal(h.audited, want) {
		t.Errorf("%q, want %q", h.audited, want)
	}
	// Without the log the change counts nevertheless.
	h.fail["simple-panel audit"] = "database is locked"
	if err := h.ResetGate(t.Context()); err != nil || !strings.Contains(h.out.String(), "not in the audit log of the panel") {
		t.Errorf("%v\n%s", err, h.out)
	}
}

func TestResetGate(t *testing.T) {
	h := ready(t)
	before := h.read(gatePasswords)
	h.fail["reload-or-restart nginx"] = "broken"
	if err := h.ResetGate(t.Context()); err == nil || h.read(gatePasswords) != before || strings.Contains(h.out.String(), "Password") {
		t.Errorf("not rolled back: %v\n%s", err, h.out)
	}
	delete(h.fail, "reload-or-restart nginx")
	if err := h.ResetGate(t.Context()); err != nil {
		t.Fatal(err)
	}
	password := h.field("Password:")
	if got := h.read(gatePasswords); got == before || got != "panel:"+sha512crypt(password)+"\n" {
		t.Errorf("password %q, file %q", password, got)
	}
	// Browsers go on sending the previous one, and a ban leaves SSH alone.
	for _, want := range []string{"Reload every open page of the panel", "5 wrong passwords within 10 minutes", "for an hour", "SSH stays open", "fail2ban-client unban ADDRESS"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, h.out)
		}
	}
	h.write(jailConf, strings.ReplaceAll(h.read(jailConf), "port = 8443\n", "port = 22,8443\n")) // of an earlier version
	if err := h.ResetGate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.out.String(), "cannot reach the panel and SSH for an hour, until \"sudo simple-panel setup\"") {
		t.Errorf("with the jails of an earlier version:\n%s", h.out)
	}
}

func TestResetUser(t *testing.T) {
	h := ready(t)
	h.accounts = []string{"bob", "-x"}
	if err := h.ResetUser(t.Context(), "eve"); err == nil || err.Error() != "there is no account with this login" {
		t.Errorf("unknown account: %v", err)
	}
	for _, login := range h.accounts {
		if err := h.ResetUser(t.Context(), login); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(h.out.String(), "  https://panel.example.com:8443/setup/RESETTOKEN\n") {
			t.Errorf("output:\n%s", h.out)
		}
	}
}

func TestSetEmail(t *testing.T) {
	h := ready(t)
	email := must(ident.ParseEmail("new@example.com"))
	if err := h.SetEmail(t.Context(), email); err != nil || !slices.Contains(h.lines(), "/test/email new@example.com") || !strings.Contains(h.out.String(), "is new@example.com now") || h.audited[len(h.audited)-1] != "tls.email new@example.com" {
		t.Errorf("%v\n%s%q %q", err, h.out, h.lines(), h.audited)
	}
	h.fail["/test/email"] = "no"
	audited := len(h.audited)
	if err := h.SetEmail(t.Context(), email); err == nil || len(h.audited) != audited {
		t.Errorf("a failure: %v %q", err, h.audited)
	}
}

func TestAccounts(t *testing.T) {
	h := ready(t)
	h.accounts = []string{"bob"}
	if err := h.AddUser(t.Context(), "anna"); err != nil || !strings.Contains(h.out.String(), "creates the account anna") || !strings.Contains(h.out.String(), "  https://panel.example.com:8443/setup/NEWTOKEN\n") {
		t.Errorf("add: %v\n%s", err, h.out)
	}
	if err := h.ListUsers(t.Context()); err != nil || !strings.HasSuffix(h.out.String(), "LOGIN\nbob\n") {
		t.Errorf("list: %v\n%s", err, h.out)
	}
	if err := h.DeleteUser(t.Context(), "eve"); err == nil || err.Error() != "there is no account with this login" {
		t.Errorf("delete an unknown one: %v", err)
	}
	if err := h.DeleteUser(t.Context(), "bob"); err != nil || len(h.accounts) > 0 {
		t.Errorf("delete: %v", err)
	}
}

func TestCommandsNeedAFinishedSetup(t *testing.T) {
	h := newHost(t)
	for name, err := range map[string]error{
		"access allow": h.AllowAccess(t.Context(), nil),
		"access reset": h.ResetGate(t.Context()),
		"user reset":   h.ResetUser(t.Context(), "bob"),
		"email":        h.SetEmail(t.Context(), must(ident.ParseEmail("a@example.com"))),
		"user add":     h.AddUser(t.Context(), "bob"),
		"user delete":  h.DeleteUser(t.Context(), "bob"),
		"user list":    h.ListUsers(t.Context()),
		"ssh confirm":  h.ConfirmSSH(t.Context(), session()),
	} {
		if err == nil || !strings.Contains(err.Error(), "not set up yet") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(h.Calls()) > 0 {
		t.Errorf("ran %v", h.lines())
	}
}

func TestPasswords(t *testing.T) {
	seen := map[rune]int{}
	for range 2000 {
		p := newPassword()
		if len(p) != 28 {
			t.Fatalf("%q", p)
		}
		for _, r := range p {
			if !strings.ContainsRune(passwordLetters, r) {
				t.Fatalf("%q", p)
			}
			seen[r]++
		}
	}
	if len(seen) != 62 {
		t.Errorf("%d different characters", len(seen))
	}
}
