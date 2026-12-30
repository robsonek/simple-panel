package agent

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// systemd stops a service before it starts it again. So nothing here restarts one that runs before a
// test has accepted what it would start with: be it with old files, it is better than none.

const (
	mistake   = `nginx: [emerg] unknown directive "nonsense" in /etc/nginx/simple-panel.d/a.test/own.conf:1`
	portTaken = "2026/12/25 03:00:25 [emerg] 100#100: bind() to 0.0.0.0:8081 failed (98: Address already in use)\n" +
		"2026/12/25 03:00:25 [emerg] 100#100: still could not bind()\n"
)

// restarted returns how often a unit was stopped to start again.
func (s *server) restarted(unit string) (n int) {
	for _, line := range s.lines() {
		if strings.HasPrefix(line, systemctl+" restart ") || strings.HasPrefix(line, systemctl+" try-restart ") {
			if strings.HasSuffix(line, " "+unit) {
				n++
			}
		}
	}
	return n
}

// refusesReloads has nginx write text to its log at each reload.
func (s *server) refusesReloads(text string) {
	s.workers("101")
	s.write(nginxErrors, "")
	s.before = func(line string) {
		if strings.Contains(line, "reload-or-restart nginx") {
			s.write(nginxErrors, s.read(nginxErrors)+text)
		}
	}
}

func TestNginxIsNotRestartedWithFilesThatItRefuses(t *testing.T) {
	quickReloads(t)
	instantChecks(t)
	type how struct {
		do func(s *server) error
		// writes: it changes the unit of nginx, and has to take that back.
		writes bool
	}
	all := map[string]how{
		"the setup": {func(s *server) error { return s.ensureNginxBase(t.Context(), quiet) }, true},
		"a renewal": {func(s *server) error { _, err := s.renewNginx(t.Context()); return err }, true},
		"the page":  {func(s *server) error { return s.restartOf(api.ServiceRef{Name: api.ServiceNginx}) }, false},
		"an upgrade of a package": {func(s *server) error {
			s.process(nginxService, 100, "r-xp /usr/sbin/nginx (deleted)")
			var said []string
			s.Refresh(t.Context(), func(problem bool, line string) {
				if problem {
					said = append(said, line)
				}
			})
			if len(said) == 0 {
				return nil
			}
			return errorText(strings.Join(said, "\n"))
		}, false},
	}
	for name, h := range all {
		for problem, tt := range map[string]struct {
			prepare func(s *server)
			says    string
		}{
			"a mistake of root": {func(s *server) {
				s.refusesReloads("2026/12/25 03:00:25 [emerg] 100#100: unknown directive \"nonsense\"\n")
				s.fail["nginx -t"] = mistake
			}, "nonsense"},
			"a port that is taken": {func(s *server) { s.refusesReloads(portTaken) }, "bind() to 0.0.0.0:8081 failed (98: Address already in use). If nginx itself has this port"},
			"other files in the unit": {func(s *server) {
				s.shown[nginxService] = "Environment=CONFFILE=/etc/nginx/nginx.conf\n"
			}, "other files than those of the panel"},
			"nothing": {func(s *server) { s.shown[nginxService] = "Environment=A=b CONFFILE=" + nginxConf + "\n" }, ""},
		} {
			s := newServer(t)
			const earlier = "# earlier\n"
			if h.writes {
				s.write(nginxDropIn, earlier)
				if err := s.recordWritten(nginxDropIn, []byte(earlier)); err != nil {
					t.Fatal(err)
				}
			}
			tt.prepare(s)
			s.reset()
			err := h.do(s)
			if tt.says == "" {
				if err != nil || s.restarted(nginxService) != 1 {
					t.Errorf("%s, %s: %v, ran %q", name, problem, err, s.lines())
				}
				continue
			}
			if err == nil || !strings.Contains(err.Error(), tt.says) {
				t.Errorf("%s, %s: %v", name, problem, err)
			}
			if s.restarted(nginxService) != 0 || !s.running[nginxService] {
				t.Errorf("%s, %s: nginx was restarted: %q", name, problem, s.lines())
			}
			if h.writes && s.read(nginxDropIn) != earlier {
				t.Errorf("%s, %s: the unit is %q", name, problem, s.read(nginxDropIn))
			}
		}
	}
}

type errorText string

func (e errorText) Error() string { return string(e) }

// After an interruption nobody knows what nginx has read, so every file counts as changed. The marker
// stays until nginx has accepted them.
func TestNginxGoesOnAfterAnInterruption(t *testing.T) {
	quickReloads(t)
	s := newServer(t)
	if err := s.mark(nginxMarker, markApply); err != nil {
		t.Fatal(err)
	}
	s.refusesReloads("2026/12/25 03:00:25 [emerg] 100#100: unknown directive\n")
	s.fail["nginx -t"] = mistake
	s.reset()
	if _, err := s.renewNginx(t.Context()); err == nil || s.restarted(nginxService) != 0 {
		t.Errorf("%v, ran %q", err, s.lines())
	}
	if kind, err := s.unfinished(nginxMarker); err != nil || kind == "" {
		t.Errorf("the marker is gone: %v", err)
	}
	delete(s.fail, "nginx -t")
	s.before = nil
	if _, err := s.renewNginx(t.Context()); err != nil {
		t.Error(err)
	}
	if kind, _ := s.unfinished(nginxMarker); kind != "" {
		t.Error("the marker is still there")
	}
}

// The restart itself fails: then nginx is down, and the previous files bring it back.
func TestNginxComesBackWithThePreviousUnit(t *testing.T) {
	s := newServer(t)
	s.write(nginxDropIn, "# earlier\n")
	s.before = func(line string) {
		if strings.HasSuffix(line, " restart "+nginxService) {
			s.before = func(string) { delete(s.fail, " restart nginx") }
			s.fail[" restart nginx"] = "Job failed"
			s.running[nginxService] = false
		}
	}
	s.reset()
	if err := s.ensureNginxBase(t.Context(), quiet); err == nil || !s.running[nginxService] || s.restarted(nginxService) != 2 {
		t.Errorf("%v, ran %q", err, s.lines())
	}
}

// PHP was restarted with a new pool, and then nginx refuses the site. The previous pool cannot be used
// any more, for example because the site has taken the mode of its log away.
func TestPHPIsNotRestartedWithAPoolThatItRefuses(t *testing.T) {
	quickReloads(t)
	for name, refused := range map[string]bool{"it accepts the previous pool": false, "it refuses it": true} {
		s := newServer(t)
		spec := phpSite(t, "a.test")
		s.apply(spec)
		s.refusesReloads(portTaken)
		reload := s.before
		s.before = func(line string) {
			if reload(line); refused && strings.Contains(line, "reload-or-restart nginx") {
				s.fail["--test --fpm-config"] = "cannot open the log"
			}
		}
		changed := spec
		changed.PHP = new(api.PHPSpec)
		*changed.PHP = *spec.PHP
		changed.PHP.UploadMB++
		changed.Aliases = append(changed.Aliases, domain(t, "b.test"))
		s.write(servicePath(spec.User.String()), "[Service]\nExecStart=/usr/sbin/php-fpm8.5 --nodaemonize\n")
		s.reset()
		if _, err := s.applySite(overwriting(t.Context(), nil), changed, quiet); err == nil || strings.Contains(err.Error(), "cannot open the log") != refused {
			t.Errorf("%s: %v", name, err)
		}
		want := map[bool]int{false: 2, true: 1}[refused]
		if n := s.restarted(fpmUnit(spec.User.String()) + ".service"); n != want {
			t.Errorf("%s: %d restarts, want %d: %q", name, n, want, s.lines())
		}
		if attention := s.status(spec).Attention; strings.Contains(attention, "interrupted") != refused {
			t.Errorf("%s: %q", name, attention)
		}
	}
}

// The owner has a mistake in a file of his own, such as jail.local.
func TestFail2banIsNotRestartedWithRulesThatItRefuses(t *testing.T) {
	instantChecks(t)
	s := installed(t)
	s.outdate(jailConf)
	earlier := s.read(jailConf)
	s.fail[fail2banClient+" --test"] = "jail.local is wrong"
	s.reset()
	if err := s.renewJails(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "jail.local is wrong") {
		t.Errorf("%v", err)
	}
	if s.restarted(fail2banService) != 0 || s.read(jailConf) != earlier {
		t.Errorf("ran %q", s.lines())
	}
	if _, err := os.Stat(s.at(markerPath(jailsMarker))); err == nil {
		t.Error("it counts as interrupted")
	}
}

// fail2ban loads its jails one after the other once it has started. One that does not come back keeps nobody out any more.
func TestTheJailsComeBackAfterARestart(t *testing.T) {
	instantChecks(t)
	delay, wait := sshDelay, sshWait
	t.Cleanup(func() { sshDelay, sshWait = delay, wait })
	for comes, wait := range map[bool]time.Duration{true: time.Minute, false: 20 * time.Millisecond} {
		sshDelay, sshWait = time.Millisecond, wait
		s := installed(t)
		s.outdate(jailConf)
		earlier, asked := s.read(jailConf), 0
		s.jails = func() string {
			if s.restarted(fail2banService) == 0 || s.read(jailConf) == earlier {
				return "sshd, of-the-owner"
			}
			if asked++; comes && asked > 2 {
				return "of-the-owner, sshd"
			}
			return "sshd"
		}
		s.reset()
		err := s.renewJails(t.Context(), quiet)
		if comes && (err != nil || asked != 3 || s.read(jailConf) == earlier || s.restarted(fail2banService) != 1) {
			t.Errorf("it comes back: %v, asked %d times, ran %q", err, asked, s.lines())
		}
		if !comes && (err == nil || !strings.Contains(err.Error(), "without the jail of-the-owner") || s.read(jailConf) != earlier || s.restarted(fail2banService) != 2) {
			t.Errorf("it does not come back: %v, ran %q", err, s.lines())
		}
	}
}

// The fix that an upgrade has brought is not in force, and nothing else would tell.
func TestARefusedRestartIsShownAndRepeated(t *testing.T) {
	s := upgraded(t)
	clock := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	s.now = func() time.Time { return clock }
	spec := phpSite(t, "shop.test")
	s.apply(spec)
	fpm := fpmUnit(spec.User.String()) + ".service"
	shown := func() map[string]string {
		t.Helper()
		list, err := s.listServices(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		old := map[string]string{}
		for _, service := range list.Services {
			if service.OldSince.IsZero() != (service.OldReason == "") {
				t.Errorf("%+v", service)
			}
			if service.OldReason != "" {
				old[service.Name] = service.OldSince.Format(time.RFC3339) + " " + service.OldReason
			}
		}
		return old
	}
	// arms reports whether the pass of the agent has Refresh run again.
	arms := func() bool {
		t.Helper()
		s.reset()
		if err := s.retryRestarts(t.Context()); err != nil {
			t.Fatal(err)
		}
		return slices.Contains(s.lines(), systemctl+" "+armed)
	}
	if arms() || len(shown()) > 0 {
		t.Error("before any upgrade")
	}
	s.process(nginxService, 100, "r-xp /usr/sbin/nginx (deleted)")
	s.process(mariadbService, 200, "r-xp /usr/sbin/mariadbd", oldSSL)
	s.process(fpm, 300, "r-xp /usr/sbin/php-fpm8.5 (deleted)")
	s.fail = map[string]string{"nginx -t": mistake, "mariadbd --verbose": "unknown variable 'nonsense=1'", "--fpm-config " + poolPath(spec.User.String()): "cannot open the log"}
	upgrade := clock.Format(time.RFC3339)
	s.refresh()
	want := map[string]string{"nginx": "own.conf:1", "mariadb": "nonsense=1", "php": "cannot open the log"}
	check := func(what string) {
		t.Helper()
		got := shown()
		if len(got) != len(want) {
			t.Errorf("%s: %q", what, got)
		}
		for name, reason := range want {
			if !strings.HasPrefix(got[name], upgrade) || !strings.Contains(got[name], reason) {
				t.Errorf("%s: %s: %q", what, name, got[name])
			}
		}
		if arms() != (len(want) > 0) {
			t.Errorf("%s: %q", what, s.lines())
		}
	}
	check("at first")
	info, err := os.Stat(s.at(refusedFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}

	// It still counts from the upgrade.
	clock = clock.Add(checkEvery)
	s.refresh()
	check("once more")

	// Somebody restarts MariaDB, and nobody has to look at that.
	s.pids[mariadbService] = 201
	delete(want, "mariadb")
	check("after a restart by hand")

	// Root has corrected his file, and the site its log. The next pass restarts both.
	clear(s.fail)
	clock = clock.Add(checkEvery)
	did, _ := s.refresh()
	if !slices.Contains(did, "try-restart "+nginxService) || !slices.Contains(did, "try-restart "+fpm) {
		t.Errorf("did %q", did)
	}
	clear(want)
	check("at the end")
	if _, err := os.Stat(s.at(refusedFile)); err == nil {
		t.Error("the record is still there")
	}
}

// If the time is over before Refresh gets to a service, what was known about it stays.
func TestWhatWasNotTriedKeepsItsReason(t *testing.T) {
	s := newServer(t)
	nginx, other := outdated{nginxService, "x", 100}, outdated{mariadbService, "x", 200}
	first := refusals{map[string]string{nginx.unit: "one", other.unit: "two"}, nil}
	if err := s.recordRefusals(first, []outdated{nginx, other}); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		r    refusals
		all  []outdated
		want string // the reason for nginx
	}{
		"not tried":        {refusals{}, []outdated{nginx, other}, "one"},
		"another process":  {refusals{}, []outdated{{nginxService, "x", 101}, other}, ""},
		"another reason":   {refusals{map[string]string{nginx.unit: "three"}, nil}, []outdated{nginx, other}, "three"},
		"started":          {refusals{nil, map[string]bool{nginx.unit: true}}, []outdated{nginx, other}, ""},
		"a new program":    {refusals{}, []outdated{other}, ""},
		"nothing is wrong": {refusals{}, nil, ""},
	} {
		if err := s.recordRefusals(first, []outdated{nginx, other}); err != nil {
			t.Fatal(err)
		}
		if err := s.recordRefusals(tt.r, tt.all); err != nil {
			t.Fatal(err)
		}
		old, err := s.oldPrograms()
		if err != nil || old[nginxService].Reason != tt.want {
			t.Errorf("%s: %+v, %v", name, old, err)
		}
	}
	s.write(refusedFile, "{")
	s.reset()
	if err := s.retryRestarts(t.Context()); err == nil || !slices.Contains(s.lines(), systemctl+" "+armed) {
		t.Errorf("a record that cannot be read: %v, %q", err, s.lines())
	}
}

// The unit from before was not that of the panel, and the restart fails. Then nginx does not run, and
// nothing speaks against starting it with that one.
func TestNginxComesBackWithAUnitOfSomebodyElse(t *testing.T) {
	s := newServer(t)
	if err := os.Remove(s.at(nginxDropIn)); err != nil {
		t.Fatal(err)
	}
	s.before = func(line string) {
		if strings.HasSuffix(line, " restart "+nginxService) {
			s.before = func(string) { delete(s.fail, " restart nginx") }
			s.fail[" restart nginx"] = "Job failed"
			s.running[nginxService] = false
			s.shown[nginxService] = "Environment=CONFFILE=/etc/nginx/nginx.conf\n"
		}
	}
	if err := s.ensureNginxBase(t.Context(), quiet); err == nil || !s.running[nginxService] {
		t.Errorf("%v, runs: %v, ran %q", err, s.running[nginxService], s.lines())
	}
}
