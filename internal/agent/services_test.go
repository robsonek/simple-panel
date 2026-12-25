package agent

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// instantChecks makes restarts look at the service at once.
func instantChecks(t *testing.T) {
	t.Helper()
	old := testDelay
	testDelay = 0
	t.Cleanup(func() { testDelay = old })
}

func (s *server) restartOf(ref api.ServiceRef) error {
	s.t.Helper()
	_, err := s.restartService(s.t.Context(), ref, quiet)
	return err
}

func phpOf(spec api.SiteSpec) api.ServiceRef {
	return api.ServiceRef{Name: api.ServicePHP, Site: &spec.Domain}
}

func TestServiceList(t *testing.T) {
	s := newServer(t)
	shop, off := phpSite(t, "shop.test"), phpSite(t, "off.test")
	s.apply(shop)
	s.apply(staticSite(t, "static.test"))
	off.Enabled = false
	s.apply(off)
	s.running[mariadbService] = true
	// It has read its configuration again since its start.
	s.shown[mariadbService] = "ActiveEnterTimestamp=@1766582549\nStateChangeTimestamp=@1766589999\n"
	s.shown[fail2banService] = "ActiveEnterTimestamp=@1766582549\nStateChangeTimestamp=@1766589999\n"
	s.states[fail2banService] = "failed failed"
	s.shown[cronService] = "LoadState=not-found\n"
	s.shown[nginxService] = "LoadState=masked\n"
	s.running[nginxService] = false
	list, err := s.listServices(t.Context(), struct{}{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []api.ServiceState{
		{ServiceRef: api.ServiceRef{Name: api.ServiceNginx}, State: api.ServiceOff},
		{ServiceRef: api.ServiceRef{Name: api.ServiceMariaDB}, State: api.ServiceRuns, Since: time.Unix(1766582549, 0).UTC()},
		{ServiceRef: api.ServiceRef{Name: api.ServiceFail2ban}, State: api.ServiceFailed, Since: time.Unix(1766589999, 0).UTC()},
		{ServiceRef: api.ServiceRef{Name: api.ServiceCron}, State: api.ServiceMissing},
		{ServiceRef: phpOf(shop), State: api.ServiceRuns},
	}
	if len(list.Services) != len(want) {
		t.Fatalf("services %+v", list.Services)
	}
	for i, got := range list.Services {
		if got.Name != want[i].Name || got.State != want[i].State || !got.Since.Equal(want[i].Since) || (got.Site == nil) != (want[i].Site == nil) || got.Site != nil && *got.Site != *want[i].Site {
			t.Errorf("%+v, want %+v", got, want[i])
		}
	}
	// It is gone after the next restart of the server.
	if !list.Services[1].Disabled || list.Services[4].Disabled {
		t.Errorf("%+v", list.Services)
	}
	if list.Services[3].Instead != "" {
		t.Errorf("%+v", list.Services[3])
	}
	s.dpkg = "installed cronie\nnot-installed bcron\n"
	if list, err := s.listServices(t.Context(), struct{}{}, nil); err != nil || list.Services[3].State != api.ServiceMissing || list.Services[3].Instead != "cronie" {
		t.Errorf("another cron: %+v, %v", list.Services[3], err)
	}
	// One that is enabled and does not run was not turned off on purpose.
	s.states[mariadbService], s.enabled[mariadbService] = "inactive dead", true
	if list, err := s.listServices(t.Context(), struct{}{}, nil); err != nil || list.Services[1].State != api.ServiceStopped {
		t.Errorf("%+v, %v", list.Services[1], err)
	}
}

func TestRestartServices(t *testing.T) {
	instantChecks(t)
	s := newServer(t)
	spec := phpSite(t, "shop.test")
	s.apply(spec)
	fpm := fpmUnit(spec.User.String()) + ".service"
	for _, tt := range []struct {
		ref        api.ServiceRef
		unit, test string
	}{
		{api.ServiceRef{Name: api.ServiceNginx}, nginxService, nginxProgram + " -t"},
		{api.ServiceRef{Name: api.ServiceMariaDB}, mariadbService, mariadbProgram + " --verbose --help"},
		{api.ServiceRef{Name: api.ServiceFail2ban}, fail2banService, fail2banClient + " --test"},
		{api.ServiceRef{Name: api.ServiceCron}, cronService, ""},
		{phpOf(spec), fpm, "--test --fpm-config"},
	} {
		s.reset()
		s.running[tt.unit] = false
		if err := s.restartOf(tt.ref); err != nil {
			t.Errorf("%s: %v", tt.unit, err)
		}
		lines := s.lines()
		restart := slices.Index(lines, systemctl+" restart "+tt.unit)
		test := slices.IndexFunc(lines, func(line string) bool { return tt.test != "" && strings.Contains(line, tt.test) })
		if restart < 0 || tt.test != "" && (test < 0 || test > restart) || !s.running[tt.unit] {
			t.Errorf("%s: ran %q", tt.unit, lines)
		}

		// What refuses its configuration goes on as it is.
		if tt.test == "" {
			continue
		}
		s.reset()
		s.fail = map[string]string{tt.test: "nginx: [emerg] unknown setting on line 3"}
		err := s.restartOf(tt.ref)
		s.fail = map[string]string{}
		wantError(t, err, rpc.CodeFailed, "unknown setting on line 3")
		if slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, "restart") }) {
			t.Errorf("%s was restarted: %q", tt.unit, s.lines())
		}
	}
}

func TestWhatCannotBeRestarted(t *testing.T) {
	instantChecks(t)
	s := newServer(t)
	static, off := staticSite(t, "static.test"), phpSite(t, "off.test")
	off.Enabled = false
	s.apply(static)
	s.apply(off)
	s.shown[cronService] = "LoadState=masked\n"
	s.shown[fail2banService] = "LoadState=not-found\n"
	s.reset()
	for name, tt := range map[string]struct {
		ref        api.ServiceRef
		code, says string
	}{
		"SSH":                  {api.ServiceRef{Name: "ssh"}, rpc.CodeInvalid, "cannot restart"},
		"a unit":               {api.ServiceRef{Name: "nginx.service"}, rpc.CodeInvalid, "cannot restart"},
		"a site without PHP":   {phpOf(static), rpc.CodeConflict, "runs no PHP"},
		"a disabled site":      {phpOf(off), rpc.CodeConflict, "runs no PHP"},
		"no such site":         {phpOf(phpSite(t, "none.test")), rpc.CodeConflict, "none.test"},
		"off for good":         {api.ServiceRef{Name: api.ServiceCron}, rpc.CodeConflict, "sudo systemctl unmask cron.service"},
		"not on this computer": {api.ServiceRef{Name: api.ServiceFail2ban}, rpc.CodeConflict, "is not on this server"},
	} {
		wantError(t, s.restartOf(tt.ref), tt.code, tt.says)
		if slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, systemctl+" restart") }) {
			t.Errorf("%s: ran %q", name, s.lines())
		}
	}
}

func TestARestartThatDoesNotLast(t *testing.T) {
	instantChecks(t)
	s := newServer(t)
	s.journal = "No space left on device"
	s.fail["restart "+cronService] = "Job failed"
	wantError(t, s.restartOf(api.ServiceRef{Name: api.ServiceCron}), rpc.CodeFailed, "No space left on device")
	s.fail = map[string]string{}
	s.before = func(line string) {
		if strings.Contains(line, "systemctl show --property=Id,ActiveState,SubState,MainPID") {
			s.states[cronService] = "activating auto-restart"
		}
	}
	wantError(t, s.restartOf(api.ServiceRef{Name: api.ServiceCron}), rpc.CodeFailed, "does not stay up: No space left on device")
}

// A restart would cut these off.
func TestMariaDBIsNotRestartedDuringOtherWork(t *testing.T) {
	instantChecks(t)
	s := newServer(t)
	spec := phpSite(t, "shop.test")
	s.apply(spec)
	restart := func(name, says string) {
		t.Helper()
		s.reset()
		err := s.restartOf(api.ServiceRef{Name: api.ServiceMariaDB})
		if says == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			return
		}
		wantError(t, err, rpc.CodeConflict, says)
		if len(s.lines()) > 0 {
			t.Errorf("%s: ran %q", name, s.lines())
		}
	}
	s.held[packageLocks[0]] = true
	restart("packages", "packages are being installed")
	s.held[packageLocks[0]] = false
	for lock, says := range map[string]string{ // of commands in a terminal, which have no unit
		runLock:               "a backup is running",
		SetupLock:             "a command of the panel is changing the server",
		siteLock(spec.Domain): "a backup, restore or deletion of shop.test is running",
	} {
		release, err := s.acquire(t.Context(), lock)
		if err != nil {
			t.Fatal(err)
		}
		restart(lock, says)
		release()
	}
	for unit, says := range map[string]string{
		backupService:                          "a backup is running",
		updatesUnit:                            "updates are being installed",
		backupUnit("backup", spec.Domain):      "a backup of shop.test is running",
		backupUnit("restore", spec.Domain):     "shop.test is being restored",
		backupUnit("last-backup", spec.Domain): "the last backup of shop.test",
	} {
		s.running[unit] = true
		restart(unit, says)
		delete(s.running, unit)
	}
	if err := os.MkdirAll(s.at(restoreDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.beginJournal(t.Context(), &restoreJournal{Site: spec.Domain, Phase: phasePreparing}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	restart("a restore of root", "shop.test is being restored")
	if err := os.RemoveAll(s.at(journalDir(spec.Domain))); err != nil {
		t.Fatal(err)
	}
	restart("nothing", "")
}

// Whoever has got into the panel could otherwise keep all sites down with this alone.
func TestAServiceIsNotRestartedForEver(t *testing.T) {
	instantChecks(t)
	s := newServer(t)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	mariadb := api.ServiceRef{Name: api.ServiceMariaDB}
	s.running[mariadbService], s.running[cronService] = true, true
	for range maxRestarts {
		if err := s.restartOf(mariadb); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	restarts := func() int {
		return len(slices.DeleteFunc(s.lines(), func(line string) bool { return line != systemctl+" restart "+mariadbService }))
	}
	wantError(t, s.restartOf(mariadb), rpc.CodeConflict, "11:00 UTC")
	if n := restarts(); n != maxRestarts {
		t.Errorf("%d restarts", n)
	}
	// Another agent knows it as well, and other services have their own number.
	another := New(s.Fake)
	another.root, another.owner, another.now, another.locked = s.root, s.owner, s.now, s.locked
	if _, err := another.restartService(t.Context(), mariadb, quiet); err == nil {
		t.Error("after a restart of the agent")
	}
	if err := s.restartOf(api.ServiceRef{Name: api.ServiceCron}); err != nil {
		t.Error(err)
	}
	// What does not run can always be started.
	s.running[mariadbService] = false
	if err := s.restartOf(mariadb); err != nil {
		t.Error(err)
	}
	for _, state := range []string{"activating auto-restart", "failed failed"} {
		s.states[mariadbService] = state
		if err := s.restartOf(mariadb); err != nil {
			t.Errorf("%s: %v", state, err)
		}
	}
	now = now.Add(time.Hour)
	if err := s.restartOf(mariadb); err != nil {
		t.Errorf("an hour later: %v", err)
	}
	// A clock that was ahead does not count for ever.
	now = now.Add(-100 * time.Hour)
	for range maxRestarts {
		if err := s.restartOf(mariadb); err != nil {
			t.Errorf("the clock was set back: %v", err)
		}
	}
}
