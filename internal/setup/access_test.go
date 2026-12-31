package setup

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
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

// A tunnel over SSH comes from the server itself, which the panel refuses.
func TestAllowAccessRefusesAListForNobody(t *testing.T) {
	h := ready(t)
	for _, list := range [][]string{{"127.0.0.1"}, {"::1", "127.0.0.0/8"}} {
		if err := h.AllowAccess(t.Context(), must(ParseNetworks(list))); err == nil || !strings.Contains(err.Error(), "nor a tunnel over SSH") {
			t.Errorf("%v: %v", list, err)
		}
		if there, err := h.exists(allowList); there || err != nil {
			t.Errorf("%v: the list was written: %v", list, err)
		}
	}
	if err := h.AllowAccess(t.Context(), must(ParseNetworks([]string{"127.0.0.1", "192.0.2.7"}))); err != nil {
		t.Error(err)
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
	h.withGate()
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
	for _, want := range []string{"Reload every open page of the panel", "sudo simple-panel access off"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("the output lacks %q:\n%s", want, h.out)
		}
	}
}

// withGate has nginx ask for a password, as servers did before there was a choice.
func (h *host) withGate() {
	h.t.Helper()
	h.start(h.root)
	if err := h.ResetGate(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	h.out.Reset()
}

func (h *host) gateIs(on bool) {
	h.t.Helper()
	there, err := h.exists(gatePasswords)
	if err != nil {
		h.t.Fatal(err)
	}
	asks := strings.Contains(h.loaded["nginx.service"], "auth_basic_user_file")
	if record := !strings.Contains(h.read(agentSetupPath), `"NoGate": true`); there != on || asks != on || record != on || strings.Contains(h.read(panelConf), "auth_basic_user_file") != on {
		h.t.Errorf("the gate is not %v: password %v, nginx %v, record %v", on, there, asks, record)
	}
}

// Without its record, the setup takes no server for a new one that it has set up: nothing that protects it goes.
func TestLaterSetupWithoutItsRecord(t *testing.T) {
	for _, gate := range []bool{true, false} {
		h := ready(t)
		if err := h.ConfirmSSH(t.Context(), session()); err != nil {
			t.Fatal(err)
		}
		if gate {
			h.withGate()
			next := *h.record
			next.Ungated = agent.Ungated{netip.MustParsePrefix("198.51.100.7/32")}
			if err := h.save(next); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.AllowAccess(t.Context(), must(ParseNetworks([]string{"192.0.2.0/24"}))); err != nil {
			t.Fatal(err)
		}
		h.statuses = func(string) int { return http.StatusForbidden } // this server is not in the list
		h.write(firewall.Path, `{"SSH": ["192.0.2.0/24"], "Rules": [{"Port": "8080", "Proto": "tcp", "From": "192.0.2.0/24"}]}`)
		h.mustSetup(*h.Earlier())
		h.enabled[backupTimer.unit] = "disabled"
		h.write("/etc/ssh/sshd_config.d/90-later.conf", "MaxAuthTries 3\n")
		password, list, rules, loaded := h.optional(gatePasswords), h.read(allowList), h.rules(), h.loaded[sshService]
		h.remove(agentSetupPath)
		h.mustSetup(answers())
		out := h.out.String()
		h.gateIs(gate)
		if h.optional(gatePasswords) != password || h.read(allowList) != list || h.rules() != rules || h.fw.LetsIn(stranger, 22, "tcp") || !h.fw.LetsIn(office, 8080, "tcp") || h.enabled[backupTimer.unit] != "disabled" || h.loaded[sshService] != loaded {
			t.Errorf("gate %v, something is another one: %q, units %v\n%s", gate, h.rules(), h.enabled, out)
		}
		if strings.Contains(h.read(panelConf), "198.51.100.7") || strings.Contains(out, "Emergency password") {
			t.Errorf("gate %v:\n%s\n%s", gate, h.read(panelConf), out)
		}
		if strings.Count(out, "Warning: "+agentSetupPath+" is gone") != 1 || !strings.Contains(out, "The domain of the panel was panel.example.com. ") {
			t.Errorf("gate %v, nobody says it:\n%s", gate, out)
		}
		if domain, lost := h.LostRecord(); !lost || domain.String() != "panel.example.com" {
			t.Errorf("lost %v, domain %q", lost, domain)
		}
	}
	// With the password gone as well, only the virtual host says that there was one. There is a new one then.
	h := ready(t)
	h.withGate()
	h.remove(agentSetupPath)
	h.remove(gatePasswords)
	h.mustSetup(answers())
	h.gateIs(true)
	h.field("Password:")
	// The key that the administrator gives now is there afterwards, although a later setup brings none back.
	h = ready(t)
	h.remove(agentSetupPath)
	h.remove("/home/admin/.ssh/authorized_keys")
	h.mustSetup(answers())
	if keys := h.read("/home/admin/.ssh/authorized_keys"); keys != testKey+"\n" {
		t.Errorf("keys %q", keys)
	}
	// One that cannot be read is not taken for a missing one.
	h.write(agentSetupPath, "{")
	before := h.snapshot()
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "run the setup again: sudo mv "+agentSetupPath+" "+agentSetupPath+".old; sudo simple-panel setup. It asks again") || !maps.Equal(before, h.snapshot()) {
		t.Errorf("a damaged record: %v", err)
	}
	// What the message says is a way out, for the list of the firewall as well.
	h.remove(agentSetupPath)
	h.mustSetup(answers())
	for _, content := range []string{"", "{", `{"SSH": ["0.0.0.0/33"]}`, `{"Rules": [{"Port": "80"}]}`} {
		h.write(firewall.Path, content)
		if err := h.setup(answers()); err == nil || strings.Count(err.Error(), "sudo mv "+firewall.Path+" "+firewall.Path+".old; sudo simple-panel setup. SSH stays open") != 1 {
			t.Errorf("%q: %v", content, err)
		}
		h.remove(firewall.Path)
		h.mustSetup(answers())
	}
}

func TestRootTurnsTheGateOnAndOff(t *testing.T) {
	h := ready(t)
	h.gateIs(false)
	h.withGate()
	h.gateIs(true)
	h.mustSetup(answers()) // keeps it
	h.gateIs(true)
	if !strings.Contains(h.out.String(), "For a new one: sudo simple-panel access reset") {
		t.Errorf("%s", h.out)
	}
	for _, fails := range []string{"nginx -t", "reload-or-restart nginx"} {
		h.fail[fails] = "broken"
		if err := h.RemoveGate(t.Context()); err == nil {
			t.Errorf("%s fails, and that is no error", fails)
		}
		delete(h.fail, fails)
		h.gateIs(true)
	}
	h.audited = nil
	for range 2 {
		if err := h.RemoveGate(t.Context()); err != nil {
			t.Fatal(err)
		}
		h.gateIs(false)
	}
	if out := h.out.String(); !strings.Contains(out, "asks for no password in front of the panel any more") || !strings.Contains(out, "sudo simple-panel access allow ADDRESS") {
		t.Errorf("%s", out)
	}
	if h.audited[0] != "gate.off panel" {
		t.Errorf("audit log: %q", h.audited)
	}
	for _, fails := range []string{"nginx -t", "reload-or-restart nginx"} {
		h.fail[fails] = "broken"
		if err := h.ResetGate(t.Context()); err == nil {
			t.Errorf("%s fails, and that is no error", fails)
		}
		delete(h.fail, fails)
		h.gateIs(false)
	}
	h.mustSetup(answers())
	h.gateIs(false)
}

// The addresses that the panel has left out stay with another password, and go with the password.
func TestCommandsOfRootKnowTheAddressesThatAreNotAsked(t *testing.T) {
	h := ready(t)
	h.withGate()
	next := *h.record
	next.Ungated = agent.Ungated(must(ParseNetworks([]string{"192.0.2.7", "2001:db8:1:2::/64"})))
	if err := h.save(next); err != nil {
		t.Fatal(err)
	}
	h.mustSetup(answers())
	golden(t, "panel-ungated.conf", []byte(h.read(panelConf)))
	if err := h.ResetGate(t.Context()); err != nil || !strings.Contains(h.out.String(), "These are not asked for it:\n  192.0.2.7/32\n  2001:db8:1:2::/64\n") || !strings.Contains(h.loaded["nginx.service"], "192.0.2.7/32 off;") {
		t.Errorf("%v\n%s", err, h.out)
	}
	if err := h.RemoveGate(t.Context()); err != nil || !strings.Contains(h.out.String(), "The list of addresses that were not asked for it is gone") || strings.Contains(h.read(agentSetupPath), "192.0.2.7") || strings.Contains(h.read(panelConf), "$panel_asks") {
		t.Errorf("%v\n%s", err, h.read(panelConf))
	}
}

// Root's commands lead out of every state: they write the virtual host whatever the record says.
func TestRootRepairsWhatNginxAsksFor(t *testing.T) {
	off := func(h *host) error { return h.RemoveGate(t.Context()) }
	on := func(h *host) error { return h.ResetGate(t.Context()) }
	for name, c := range map[string]struct {
		was    bool // what the record says
		byHand bool // and what nginx has is the work of somebody
		do     func(*host) error
		after  bool
	}{
		"off, and it asks, cut off":           {false, false, off, false},
		"off, and it asks, by hand":           {false, true, off, false},
		"on, and it does not ask, cut off":    {true, false, on, true},
		"on, and it does not ask, by hand":    {true, true, on, true},
		"on, and it does not ask, turned off": {true, true, off, false},
	} {
		h := ready(t)
		without := h.read(panelConf)
		h.withGate()
		other := h.read(panelConf)
		if c.was {
			other = without
		} else if err := h.RemoveGate(t.Context()); err != nil {
			t.Fatal(err)
		} else {
			h.write(gatePasswords, "panel:x\n")
		}
		if c.byHand {
			other += "# mine\n"
		}
		h.write(panelConf, other)
		h.out.Reset()
		if err := c.do(h); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		h.gateIs(c.after)
	}
}

// The password is only shown once, so it is shown even if nginx does not ask for it, and then without a promise.
func TestResetGateSaysOnlyWhatIsSo(t *testing.T) {
	h := ready(t)
	h.statuses = func(string) int { return 200 }
	err := h.ResetGate(t.Context())
	if out := h.out.String(); err == nil || !strings.Contains(err.Error(), "status 200 instead of 401") || strings.Contains(out, "The panel asks for these first") || h.read(gatePasswords) != "panel:"+sha512crypt(h.field("Password:"))+"\n" {
		t.Errorf("%v\n%s", err, out)
	}
}

// A record that is there decides, whatever became of the password. Without any record, the setup refuses a server that has
// nginx already.
func TestASetupThatNeverEndedKeepsTheGate(t *testing.T) {
	const none = "no file"
	for name, c := range map[string]struct {
		record, passwords string
		gate              bool
	}{
		"with a password":             {`"NoGate": false,`, "panel:x\n", true},
		"with an empty file":          {`"NoGate": false,`, "", true},
		"without a word about it":     {"", "panel:x\n", true},
		"without a word and a file":   {"", none, true},
		"turned on":                   {`"NoGate": false,`, none, true},
		"without one":                 {`"NoGate": true,`, none, false},
		"without one, a file is left": {`"NoGate": true,`, "panel:x\n", false},
	} {
		h := ready(t)
		h.withGate()
		if h.write(gatePasswords, c.passwords); c.passwords == none {
			h.remove(gatePasswords)
		}
		h.write(agentSetupPath, strings.NewReplacer(`"Finished": true`, `"Finished": false`, `"NoGate": false,`, c.record).Replace(h.read(agentSetupPath)))
		if record := h.read(agentSetupPath); strings.Contains(record, "NoGate") != (c.record != "") || !strings.Contains(record, `"Finished": false`) {
			t.Fatalf("the record: %s", record)
		}
		h.mustSetup(answers())
		if asks := strings.Contains(h.loaded["nginx.service"], "auth_basic_user_file"); asks != c.gate || strings.Contains(h.read(agentSetupPath), `"NoGate": true`) == c.gate {
			t.Errorf("%s: nginx asks for a password: %v\n%s", name, asks, h.read(agentSetupPath))
		}
		if c.gate && h.read(gatePasswords) != "panel:"+sha512crypt(h.field("Password:"))+"\n" {
			t.Errorf("%s: the new password was not shown:\n%s", name, h.out)
		}
	}
}

func TestASetupThatNeverEndedKeepsTheAddresses(t *testing.T) {
	h := ready(t)
	h.withGate()
	next := *h.record
	next.Ungated, next.Finished = agent.Ungated(must(ParseNetworks([]string{"192.0.2.7"}))), false
	if err := h.save(next); err != nil {
		t.Fatal(err)
	}
	h.mustSetup(answers())
	if !strings.Contains(h.read(agentSetupPath), `"192.0.2.7/32"`) || !strings.Contains(h.loaded["nginx.service"], "192.0.2.7/32 off;") {
		t.Errorf("they are gone:\n%s", h.read(agentSetupPath))
	}
}

// Somebody can have chosen another user name in the panel.
func TestTheSetupNamesTheUserOfTheGate(t *testing.T) {
	h := ready(t)
	h.withGate()
	for passwords, want := range map[string]string{"team:x\n": "team", "# mine\nteam:x\nanna:y\n": "team or anna"} {
		h.write(gatePasswords, passwords)
		h.mustSetup(answers())
		if !strings.Contains(h.out.String(), "  User name:     "+want+"\n") {
			t.Errorf("no %q in:\n%s", want, h.out)
		}
	}
	h.audited = nil
	if err := h.RemoveGate(t.Context()); err != nil || h.audited[0] != "gate.off team anna" && h.audited[0] != "gate.off team" {
		t.Errorf("%v, audit log %q", err, h.audited)
	}
}

// As in the agent: the password stays as long as nginx may still ask for it.
func TestRemoveGateWaitsForNginx(t *testing.T) {
	h := ready(t)
	h.withGate()
	password := h.read(gatePasswords)
	h.write("/var/lib/simple-panel/unfinished/another.test", "")
	sure := h.changeNginx
	h.changeNginx = func(ctx context.Context, r sysrun.Runner, change func(*sysrun.Txn) error) (bool, error) {
		_, err := sure(ctx, r, change)
		return false, err
	}
	if err := h.RemoveGate(t.Context()); err != nil || h.read(gatePasswords) != password || !strings.Contains(h.out.String(), "The present password stays until then") {
		t.Errorf("%v\n%s", err, h.out)
	}
	if marker, err := filepath.Glob(h.at("/var/lib/simple-panel/unfinished/nginx*")); err != nil || len(marker) != 1 {
		t.Errorf("the agent does not know that something is left to do: %q, %v", marker, err)
	}
	h.changeNginx = sure
	if err := h.RemoveGate(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.gateIs(false)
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
		if !strings.Contains(h.out.String(), "  https://panel.example.com/setup/RESETTOKEN\n") {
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
	if err := h.AddUser(t.Context(), "anna"); err != nil || !strings.Contains(h.out.String(), "creates the account anna") || !strings.Contains(h.out.String(), "  https://panel.example.com/setup/NEWTOKEN\n") {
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
