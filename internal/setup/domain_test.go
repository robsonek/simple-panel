package setup

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
)

func (h *host) setDomain(name string) error {
	h.t.Helper()
	h.start(h.root)
	return h.SetDomain(h.t.Context(), must(ident.ParseDomain(name)))
}

func TestDomainChangesEverythingThatHasIt(t *testing.T) {
	h := newHost(t)
	a := answers()
	a.Domain = ident.Domain{}
	h.mustSetup(a)
	if err := h.setDomain("one.example.com"); err != nil {
		t.Fatal(err)
	}
	conf, record, out := h.read(panelConf), h.read(agentSetupPath), h.out.String()
	for _, want := range []string{"server_name one.example.com;", "return 302 https://one.example.com:8443$request_uri;"} {
		if !strings.Contains(conf, want) || !strings.Contains(h.loaded["nginx.service"], want) {
			t.Errorf("nginx has not read %q:\n%s", want, conf)
		}
	}
	if !strings.Contains(record, `"Domain": "one.example.com"`) || !strings.Contains(record, `"Finished": true`) {
		t.Errorf("record %s", record)
	}
	// The address of the server goes on, and so does the self-signed certificate.
	for _, want := range []string{"https://one.example.com:8443/", "https://203.0.113.7:8443/", "Warning: ", "points to 192.0.2.99", "every 15 minutes", "fingerprint"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if !h.usableCertificate() {
		t.Error("the certificate is not for the new domain")
	}
	if !strings.Contains(out, "If the DNS of one.example.com is at Cloudflare, leave its proxy off") {
		t.Errorf("nothing about the proxy of Cloudflare in\n%s", out)
	}
	if last := h.audited[len(h.audited)-1]; last != "panel.domain one.example.com" {
		t.Errorf("audit log %q", h.audited)
	}

	if strings.Contains(out, "passkey") {
		t.Errorf("the panel had no domain, so there are no passkeys:\n%s", out)
	}

	// With the right DNS there is a trusted one, and the setup leaves it alone.
	h.trust = ""
	if err := h.setDomain("two.example.com"); err != nil {
		t.Fatal(err)
	}
	if out := h.out.String(); !strings.Contains(out, "those that were made at one.example.com do not work at two.example.com") {
		t.Errorf("nothing about the passkeys in\n%s", out)
	}
	if err := h.setDomain("two.example.com"); err != nil || strings.Contains(h.out.String(), "passkey") {
		t.Errorf("the same domain again: %v\n%s", err, h.out.String())
	}
	if out := h.out.String(); strings.Contains(out, "Warning") || !strings.Contains(out, "covers two.example.com") || strings.Contains(out, "self-signed") {
		t.Errorf("output:\n%s", out)
	}
	if conf := h.read(panelConf); strings.Contains(conf, "one.example.com") {
		t.Errorf("the previous domain is still there:\n%s", conf)
	}
	h.trust = "not asked"
	certificate := h.read(panelCertificate)
	again := answers()
	again.Domain = must(ident.ParseDomain("two.example.com"))
	h.mustSetup(again)
	if h.read(panelCertificate) != certificate {
		t.Error("the setup has replaced the certificate")
	}
}

func TestDomainThatCannotBeUsedChangesNothing(t *testing.T) {
	h := newHost(t)
	if err := h.setDomain("one.example.com"); err == nil || !strings.Contains(err.Error(), "not set up yet") {
		t.Errorf("before the setup: %v", err)
	}
	h.mustSetup(answers())
	before := h.snapshot()
	h.owned["shop.example.com"] = "example.com"
	if err := h.setDomain("shop.example.com"); err == nil || !strings.Contains(err.Error(), "shop.example.com belongs to the site example.com") {
		t.Errorf("the domain of a site: %v", err)
	}
	for _, failing := range []string{"nginx -t", "reload-or-restart nginx"} {
		h.fail[failing] = "no"
		if err := h.setDomain("one.example.com"); err == nil {
			t.Errorf("%s: no error", failing)
		}
		delete(h.fail, failing)
		if after := h.snapshot(); !maps.Equal(before, after) {
			t.Errorf("%s: something was changed", failing)
		}
	}
}

func TestDomainMakesSureThatThePanelAnswers(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.statuses = func(string) int { return 502 }
	err := h.setDomain("one.example.com")
	if err == nil || !strings.Contains(err.Error(), "status 502") || !strings.Contains(err.Error(), "the panel has the domain one.example.com now and keeps it") {
		t.Errorf("error %v", err)
	}
	if !strings.Contains(h.read(agentSetupPath), "one.example.com") {
		t.Error("it does not keep it")
	}
	if !slices.Contains(h.audited, "panel.domain one.example.com") {
		t.Errorf("the audit log does not have it: %q", h.audited)
	}
}

func TestSetupGetsACertificateAtItsEnd(t *testing.T) {
	h := newHost(t)
	h.trust = ""
	h.mustSetup(answers())
	out := h.out.String()
	if !strings.Contains(out, "covers panel.example.com") || strings.Contains(out, "self-signed, so the browser warns") {
		t.Errorf("output:\n%s", out)
	}
	// Without it the setup succeeds just as well and says why.
	h = newHost(t)
	h.mustSetup(answers())
	if out := h.out.String(); !strings.Contains(out, "Warning: ") || !strings.Contains(out, "points to 192.0.2.99") || !strings.Contains(out, "The server is ready") {
		t.Errorf("output:\n%s", out)
	}
	// Nobody asks for one without a domain.
	h = newHost(t)
	a := answers()
	a.Domain = ident.Domain{}
	h.mustSetup(a)
	if out := h.out.String(); strings.Contains(out, "Warning: ") {
		t.Errorf("output:\n%s", out)
	}
}

// The mails about problems have the address of the panel from root, so it follows. Nobody else learns the password.
func TestTheMailsNameTheNewDomain(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	before := notify.Settings{ID: "a", Host: must(ident.ParseDomain("mail.example.com")), Port: 465, User: "me", Password: "canary", From: must(ident.ParseEmail("a@example.com")), To: must(ident.ParseEmail("b@example.com"))}
	h.write(notify.SettingsPath, string(must(before.Encode())))
	if err := h.setDomain("two.example.com"); err != nil {
		t.Fatal(err)
	}
	want := before
	want.Panel = must(ident.ParseDomain("two.example.com"))
	if got, err := notify.ReadSettings([]byte(h.read(notify.SettingsPath))); err != nil || got != want {
		t.Errorf("%v, the panel is %s", err, got.Panel)
	}
	if info, err := os.Stat(h.at(notify.SettingsPath)); err != nil || info.Mode() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}
	// If that fails, the domain is changed all the same, and somebody is told what to do.
	h.write(notify.SettingsPath, `{"Password": "canary"`)
	if err := h.setDomain("three.example.com"); err != nil {
		t.Fatal(err)
	}
	if out := h.out.String(); !strings.Contains(out, "sudo simple-panel notify setup") || strings.Contains(out, "canary") {
		t.Errorf("output:\n%s", out)
	}
	// Without mails there is nothing to do, and no file is made.
	h.remove(notify.SettingsPath)
	if err := h.setDomain("four.example.com"); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.exists(notify.SettingsPath); ok || err != nil {
		t.Errorf("%v, %v", ok, err)
	}
}
