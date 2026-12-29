package agent

import (
	"os"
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
	_, err := s.changeGate(s.t.Context(), api.PanelGate{Auth: auth}, func(string) {})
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

// A server from before there was a choice has no word about it in its record.
func TestAnEarlierServerKeepsItsGate(t *testing.T) {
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

// The server can lose its power after each file. When the agent starts, it makes the virtual host from the record, so the two
// never contradict each other for long, and nginx never asks for a password that is not there.
func TestAGateThatWasCutOff(t *testing.T) {
	record := func(noGate bool) string {
		if noGate {
			return `{"NoGate": true, "Finished": true}`
		}
		return `{"NoGate": false, "Finished": true}`
	}
	for name, c := range map[string]struct {
		cut  func(*server)
		on   bool
		want string
	}{
		"on, after the password": {func(s *server) { s.write(PanelPasswords, "team:x\n") }, true, ""},
		"on, after the record": {func(s *server) {
			s.write(PanelPasswords, "team:x\n")
			s.write(SetupPath, record(false))
		}, true, "team"},
		"off, after the record": {func(s *server) { s.write(SetupPath, record(true)) }, false, ""},
	} {
		s := installed(t)
		s.write(SetupPath, record(c.on))
		if !c.on {
			s.write(PanelPasswords, "team:x\n")
		}
		if !s.RenewFiles(t.Context()) {
			t.Fatalf("%+v", s.renewal)
		}
		if err := s.mark(nginxMarker, markApply); err != nil {
			t.Fatal(err)
		}
		c.cut(s)
		if !s.gateNow().Unclear {
			t.Errorf("%s: it counts as certain", name)
		}
		if !s.RenewFiles(t.Context()) {
			t.Errorf("%s: %+v", name, s.renewal)
		}
		s.wantGate(name, strings.Fields(c.want)...)
	}
}

func TestTheGateLeavesTheWorkOfSomebodyAlone(t *testing.T) {
	s := installed(t)
	s.write(PanelPasswords, "panel:x\n")
	mine := s.read(PanelVhost) + "# mine\n"
	s.write(PanelVhost, mine)
	wantError(t, s.gate(nil), rpc.CodeConflict, "somebody has changed "+PanelVhost)
	if s.read(PanelVhost) != mine || s.read(PanelPasswords) != "panel:x\n" || !s.gateNow().Gate || !s.gateNow().Unclear {
		t.Errorf("something was changed: %+v", s.gateNow())
	}
	// Another password needs no other virtual host.
	if err := s.gate(gateAuth("team", "a")); err != nil || s.read(PanelVhost) != mine || !strings.HasPrefix(s.read(PanelPasswords), "team:") {
		t.Errorf("another password: %v", err)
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
