package agent

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

func gateAuth(user, letter string) *api.BasicAuth {
	return &api.BasicAuth{User: user, Hash: "$6$salt$" + strings.Repeat(letter, 86)}
}

func (s *server) gate(auth *api.BasicAuth) error {
	s.t.Helper()
	_, err := s.changeGate(s.t.Context(), api.PanelGate{Auth: auth, Off: auth == nil}, func(string) {})
	return err
}

func (s *server) gateNow() api.PanelAccess {
	s.t.Helper()
	access, err := s.panelAccess()
	if err != nil {
		s.t.Fatal(err)
	}
	return access
}

const asksForPassword = "\n    auth_basic_user_file /etc/simple-panel/gate.htpasswd;\n"

func (s *server) wantGate(when string, users ...string) {
	s.t.Helper()
	now := s.gateNow()
	if on := len(users) > 0; now.Gate != on || strings.Join(now.Users, " ") != strings.Join(users, " ") || now.Unclear {
		s.t.Errorf("%s: %+v, want the users %q", when, now, users)
	} else if strings.Contains(s.read(PanelVhost), asksForPassword) != on {
		s.t.Errorf("%s: the virtual host does not fit", when)
	}
}

func TestTheGateCanBeTurnedOnAndOff(t *testing.T) {
	s := installed(t)
	const setup = `{"Domain": "panel.example", "Email": "a@example.com", "AdminUser": "admin", "NoGate": true, "Finished": true}`
	s.write(SetupPath, setup)
	if !s.RenewFiles(t.Context()) {
		t.Fatalf("%+v", s.renewal)
	}
	s.wantGate("a new server")
	if err := s.gate(gateAuth("team", "a")); err != nil {
		t.Fatal(err)
	}
	s.wantGate("turned on", "team")
	if got, want := s.read(PanelPasswords), "team:"+gateAuth("team", "a").Hash+"\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if info, err := os.Stat(s.at(PanelPasswords)); err != nil || info.Mode() != 0o640 {
		t.Errorf("the passwords: %v, %v", info.Mode(), err)
	}
	if record := s.read(SetupPath); !strings.Contains(record, `"AdminUser": "admin"`) || !strings.Contains(record, `"Domain": "panel.example"`) {
		t.Errorf("something else of the record is gone: %s", record)
	}
	s.reset()
	if err := s.gate(gateAuth("anna", "b")); err != nil {
		t.Fatal(err)
	}
	s.wantGate("another password", "anna")
	if !strings.Contains(strings.Join(s.acts(), "\n"), "nginx -t") {
		t.Errorf("ran %q", s.acts())
	}
	if !s.RenewFiles(t.Context()) {
		t.Errorf("%+v", s.renewal)
	}
	s.wantGate("after a start of the agent", "anna")
	for range 2 { // a job can be sent again
		if err := s.gate(nil); err != nil {
			t.Fatal(err)
		}
		s.wantGate("turned off")
		if ok, err := s.exists(PanelPasswords); ok || err != nil {
			t.Errorf("the password is still there: %v", err)
		}
	}
}

// A record without a word about it is no reason to take a password away.
func TestAGateStaysWithoutAWordInTheRecord(t *testing.T) {
	s := installed(t)
	s.write(PanelPasswords, "panel:x\n# somebody:y\nbob:z\n")
	s.wantGate("after an update", "panel", "bob")
	if err := os.Remove(s.at(PanelPasswords)); err != nil {
		t.Fatal(err)
	}
	if now := s.gateNow(); !now.Gate || !now.Unclear {
		t.Errorf("without its passwords, which keep everybody out: %+v", now)
	}
}

func TestAGateThatFailsStaysAsItWas(t *testing.T) {
	for name, fails := range map[string]string{"the test": "nginx -t", "the reload": "reload-or-restart nginx"} {
		for _, on := range []bool{true, false} {
			s := installed(t)
			if on {
				s.write(PanelPasswords, "panel:x\n")
			} else {
				s.write(SetupPath, `{"NoGate": true, "Finished": true}`)
				if !s.RenewFiles(t.Context()) {
					t.Fatalf("%+v", s.renewal)
				}
			}
			before := s.snapshot()
			var next *api.BasicAuth
			if !on {
				next = gateAuth("team", "a")
			}
			s.fail[fails] = "broken"
			if err := s.gate(next); err == nil || !strings.Contains(err.Error(), "was not changed") {
				t.Errorf("%s fails, it was on: %v: %v", name, on, err)
			}
			for path, content := range before {
				if !strings.HasPrefix(path, "/run/") && !strings.HasPrefix(path, stateDir) && s.snapshot()[path] != content {
					t.Errorf("%s fails, it was on: %v: %s is not as before", name, on, path)
				}
			}
			delete(s.fail, fails)
			if err := s.gate(next); err != nil {
				t.Errorf("%s, once more: %v", name, err)
			}
			if s.gateNow().Gate == on {
				t.Errorf("%s, once more: it is still as before", name)
			}
		}
	}
}

// The server can lose its power before each file and each program. nginx must never ask for a password that is not there, and
// when the agent starts, the record and the virtual host must say the same again.
func TestAGateThatIsCutOff(t *testing.T) {
	for _, on := range []bool{true, false} {
		for cut := 1; ; cut++ {
			s := installed(t)
			next, now := gateAuth("team", "a"), "off"
			if on {
				s.write(SetupPath, `{"NoGate": true, "Finished": true}`)
			} else {
				s.write(PanelPasswords, "panel:x\n")
				next, now = nil, "on"
			}
			if !s.RenewFiles(t.Context()) {
				t.Fatalf("%+v", s.renewal)
			}
			moments, owner := 0, s.owner
			reloaded := false
			moment := func() {
				if moments++; moments == cut {
					panic("the power is gone")
				}
			}
			s.owner = func(uid, gid int) (int, int) { moment(); return owner(uid, gid) }
			s.before = func(line string) {
				if strings.Contains(line, "systemctl show") {
					return
				}
				moment()
				reloaded = reloaded || strings.Contains(line, "reload-or-restart nginx")
			}
			finished := func() (finished bool) {
				defer func() { finished = finished || recover() == nil }()
				if err := s.gate(next); err != nil {
					t.Error(err)
				}
				return true
			}()
			s.owner, s.before = owner, nil
			when := fmt.Sprintf("it was %s, cut off at moment %d", now, cut)
			password, err := s.exists(PanelPasswords)
			if err != nil {
				t.Fatal(err)
			}
			asks := strings.Contains(s.read(PanelVhost), asksForPassword)
			if !password && (asks || !on && !reloaded) {
				t.Errorf("%s: nginx asks for a password that is not there", when)
			}
			if asks == on && s.gateNow().Gate != on {
				t.Errorf("%s: the virtual host is ahead of the record, so a start would take the change back", when)
			}
			if !s.RenewFiles(t.Context()) {
				t.Errorf("%s: %+v", when, s.renewal)
			}
			if after := s.gateNow(); after.Unclear || after.Gate != strings.Contains(s.read(PanelVhost), asksForPassword) {
				t.Errorf("%s: %+v after the start", when, after)
			}
			if err := s.gate(next); err != nil { // the job once more
				t.Errorf("%s: %v", when, err)
			}
			if on {
				s.wantGate(when, "team")
			} else {
				s.wantGate(when)
			}
			if finished {
				if cut < 6 {
					t.Errorf("it was %s, and there are only %d moments", now, cut-1)
				}
				break
			}
		}
	}
}

// A reload is only a signal. As long as nobody knows that nginx has read the virtual host without the password, nginx may
// still ask for it, and without the file nobody would get in.
func TestThePasswordStaysUntilNginxHasReadItsFiles(t *testing.T) {
	quickReloads(t)
	s := installed(t)
	s.write(PanelPasswords, "panel:x\n")
	s.workers("101") // and no new ones after a reload
	var said []string
	turnOff := func() {
		t.Helper()
		if _, err := s.changeGate(t.Context(), api.PanelGate{Off: true}, func(message string) { said = append(said, message) }); err != nil {
			t.Fatal(err)
		}
	}
	stays := func(when string) {
		t.Helper()
		if s.read(PanelPasswords) != "panel:x\n" || !s.gateNow().Unclear || strings.Contains(s.read(PanelVhost), asksForPassword) {
			t.Errorf("%s: %+v", when, s.gateNow())
		}
	}
	turnOff()
	stays("turned off")
	if all := strings.Join(said, "\n"); !strings.Contains(all, "It is not known yet whether it uses that") || !strings.Contains(all, "The present password stays") || strings.Contains(all, "asks for no password") {
		t.Errorf("said %q", said)
	}
	turnOff()
	stays("the job once more")
	s.reset()
	if !s.RenewFiles(t.Context()) || !strings.Contains(strings.Join(s.acts(), "\n"), "systemctl restart nginx.service") { // which is certain
		t.Errorf("%+v, ran %q", s.renewal, s.acts())
	}
	s.wantGate("after the next look")
	if there, err := s.exists(PanelPasswords); there || err != nil {
		t.Errorf("the password is still there: %v", err)
	}
	// Turned on, it is not certain either, and somebody who relies on it has to know that.
	if err := s.gate(gateAuth("team", "a")); err != nil || !s.gateNow().Unclear {
		t.Errorf("turned on: %v, %+v", err, s.gateNow())
	}
	s.before = func(line string) {
		if strings.Contains(line, "reload-or-restart nginx") {
			s.workers("102")
		}
	}
	if err := s.gate(nil); err != nil {
		t.Fatal(err)
	}
	s.wantGate("with new workers")
}

func TestTheGateLeavesTheWorkOfSomebodyAlone(t *testing.T) {
	s := installed(t)
	s.write(PanelPasswords, "panel:x\n")
	mine := strings.Replace(s.read(PanelVhost), asksForPassword, "\n", 1) // as somebody did it before there was a switch
	s.write(PanelVhost, mine)
	for name, auth := range map[string]*api.BasicAuth{"none": nil, "another": gateAuth("team", "a")} {
		wantError(t, s.gate(auth), rpc.CodeConflict, "somebody has changed "+PanelVhost)
		if s.read(PanelVhost) != mine || s.read(PanelPasswords) != "panel:x\n" || !s.gateNow().Gate || !s.gateNow().Unclear {
			t.Errorf("%s: something was changed: %+v", name, s.gateNow())
		}
	}
}

func TestWhatTheGateSaysAtTheEnd(t *testing.T) {
	s := installed(t)
	said := func(auth *api.BasicAuth) string {
		var last string
		if _, err := s.changeGate(t.Context(), api.PanelGate{Auth: auth, Off: auth == nil}, func(message string) { last = message }); err != nil {
			t.Fatal(err)
		}
		return last
	}
	s.running["nginx.service"] = false
	if got := said(gateAuth("team", "a")); !strings.Contains(got, "nginx does not run now") {
		t.Errorf("nginx is stopped: %q", got)
	}
	s.running["nginx.service"] = true
	if got := said(gateAuth("team", "b")); !strings.Contains(got, "asks for the new password now") {
		t.Errorf("another password: %q", got)
	}
	if got := said(&api.BasicAuth{User: "anna"}); !strings.Contains(got, "still the one from before") {
		t.Errorf("another name: %q", got)
	}
	// Its file harms nobody any more, so that it cannot be deleted is only worth a line in the log.
	if err := errors.Join(os.Remove(s.at(PanelPasswords)), os.MkdirAll(s.at(PanelPasswords+"/x"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if got := said(nil); !strings.Contains(got, "asks for no password") || s.gateNow().Gate {
		t.Errorf("its file stays: %q", got)
	}
}

func TestWhatTheGateRefuses(t *testing.T) {
	s := installed(t)
	for name, auth := range map[string]*api.BasicAuth{
		"no name": gateAuth("", "a"), "a line": gateAuth("a\nb", "a"), "a password": {User: "team", Hash: "secret"}, "another hash": {User: "team", Hash: "$1$x$y"},
	} {
		err := s.gate(auth)
		wantError(t, err, rpc.CodeInvalid, "")
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error has what was sent: %v", name, err)
		}
	}
	for name, req := range map[string]api.PanelGate{"nothing": {}, "both": {Auth: gateAuth("team", "a"), Off: true}} {
		if _, err := s.changeGate(t.Context(), req, func(string) {}); err == nil || !strings.Contains(err.Error(), "say either") || s.gateNow().Gate != true {
			t.Errorf("%s: %v", name, err)
		}
	}
	s.write(SetupPath, `{}`)
	wantError(t, s.gate(nil), rpc.CodeConflict, "not set up yet")
}

// The name of the panel stays its own while the record and the virtual host differ, and also without the record.
func TestNoSiteGetsANameOfThePanel(t *testing.T) {
	s := installed(t)
	d, former := domain(t, "panel.example"), domain(t, "former.example")
	apply := func(name string, aliases ...string) error {
		spec := staticSite(t, name)
		for _, alias := range aliases {
			spec.Aliases = append(spec.Aliases, domain(t, alias))
		}
		_, err := s.applySite(t.Context(), spec, func(string) {})
		return err
	}
	s.write(SetupPath, `{"Domain": "panel.example", "Finished": true}`)
	s.writeAsPanel(PanelVhost, string(PanelVhostConf(PanelHost{Domain: former})))
	for name, aliases := range map[string][]string{"panel.example": nil, "former.example": nil, "a.example": {"panel.example"}, "b.example": {"former.example"}} {
		wantError(t, apply(name, aliases...), rpc.CodeConflict, "is the address of the panel")
	}
	s.writeAsPanel(PanelVhost, string(PanelVhostConf(PanelHost{Domain: d})))
	if err := os.Remove(s.at(SetupPath)); err != nil {
		t.Fatal(err)
	}
	wantError(t, apply("panel.example"), rpc.CodeConflict, "is the address of the panel")
	s.write(SetupPath, `{"Domain": "pan`)
	if err := apply("panel.example"); err == nil {
		t.Error("a site is created although nobody can tell the name of the panel")
	}
	s.write(SetupPath, `{"Domain": "panel.example", "Finished": true}`)
	if err := apply("former.example"); err != nil {
		t.Errorf("a name that the panel has no more: %v", err)
	}
}

func TestSomeAddressesAreNotAskedForThePassword(t *testing.T) {
	s := installed(t)
	s.write(SetupPath, `{"Domain": "panel.example", "NoGate": true, "Finished": true}`)
	change := func(auth *api.BasicAuth, except ...string) error {
		t.Helper()
		req := api.PanelGate{Auth: auth, Off: auth == nil}
		for _, network := range except {
			req.Except = append(req.Except, netip.MustParsePrefix(network))
		}
		_, err := s.changeGate(t.Context(), req, func(string) {})
		return err
	}
	want := func(when string, geo string, except ...string) {
		t.Helper()
		conf := s.read(PanelVhost)
		if geo == "" && (strings.Contains(conf, "$panel_asks") || !strings.Contains(conf, "auth_basic \"SimplePanel\";")) ||
			geo != "" && (!strings.Contains(conf, "geo $panel_asks {\n    default \"SimplePanel\";\n"+geo+"}\n") || !strings.Contains(conf, "auth_basic $panel_asks;")) {
			t.Errorf("%s:\n%s", when, conf)
		}
		var got []string
		for _, network := range s.gateNow().Except {
			got = append(got, network.String())
		}
		if !slices.Equal(got, except) || s.gateNow().Unclear {
			t.Errorf("%s: the page says %+v, want %q", when, s.gateNow(), except)
		}
	}
	keep := &api.BasicAuth{User: "team"}
	wantError(t, change(keep), rpc.CodeInvalid, "no password yet")
	if err := change(gateAuth("team", "a"), "192.0.2.7/32", "2001:db8:1:2::/64"); err != nil {
		t.Fatal(err)
	}
	want("turned on with a list", "    192.0.2.7/32 off;\n    2001:db8:1:2::/64 off;\n", "192.0.2.7/32", "2001:db8:1:2::/64")
	password := s.read(PanelPasswords)
	if err := change(keep, "198.51.100.0/24"); err != nil || s.read(PanelPasswords) != password {
		t.Errorf("another list with the same password: %v", err)
	}
	want("another list", "    198.51.100.0/24 off;\n", "198.51.100.0/24")
	if err := change(&api.BasicAuth{User: "anna"}); err != nil || s.read(PanelPasswords) != strings.Replace(password, "team:", "anna:", 1) {
		t.Errorf("another name with the same password: %v", err)
	}
	want("an empty list", "")
	before := s.read(PanelVhost)
	for name, except := range map[string][]string{
		"everybody": {"0.0.0.0/0"}, "two halves": {"::/1", "8000::/1"}, "all of IPv4": {"192.0.2.7/32", "0.0.0.0/1", "128.0.0.0/1"},
	} {
		if err := change(keep, except...); err == nil || !strings.Contains(err.Error(), "would be asked for the password") || s.read(PanelVhost) != before {
			t.Errorf("%s: %v", name, err)
		}
	}
	wantError(t, change(nil, "192.0.2.7/32"), rpc.CodeInvalid, "there is no password")
	s.write(PanelPasswords, "anna:x\nbob:y\n")
	wantError(t, change(&api.BasicAuth{User: "anna"}, "192.0.2.7/32"), rpc.CodeConflict, "more than one")

	// Without a password, there is nothing that somebody could be left out of.
	if err := change(gateAuth("team", "a"), "192.0.2.7/32"); err != nil {
		t.Fatal(err)
	}
	if err := change(nil); err != nil || strings.Contains(s.read(PanelVhost), "$panel_asks") || strings.Contains(s.read(SetupPath), "192.0.2.7") {
		t.Errorf("turned off: %v", err)
	}
}

// Whatever is wrong with the list, everybody is asked, and the rest of the record counts.
func TestADamagedListLeavesNobodyOut(t *testing.T) {
	for name, list := range map[string]string{
		"no list": `"192.0.2.7"`, "no address": `["192.0.2.7/32", "x"]`, "everybody": `["0.0.0.0/0"]`, "two halves": `["0.0.0.0/1", "128.0.0.0/1"]`,
		"a line of nginx": `["192.0.2.7/32; } evil {"]`, "null": `null`, "empty": `[]`, "not a network": `["192.0.2.7/24"]`,
		"the server itself": `["192.0.2.7/32", "127.0.0.1/32"]`, "Cloudflare": `["2606:4700::/32"]`,
	} {
		s := installed(t)
		s.write(PanelPasswords, "team:x\n")
		s.write(SetupPath, `{"Domain": "panel.example", "Ungated": `+list+`, "Finished": true}`)
		if !s.RenewFiles(t.Context()) {
			t.Errorf("%s: %+v", name, s.renewal)
		}
		if conf := s.read(PanelVhost); strings.Contains(conf, "$panel_asks") || !strings.Contains(conf, "auth_basic \"SimplePanel\";") || !strings.Contains(conf, "server_name panel.example;") {
			t.Errorf("%s:\n%s", name, conf)
		}
	}
}
