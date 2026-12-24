package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	updateA = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
	updateB = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
)

// updateServer is a server with updates. The service that installs runs at once.
type updateServer struct {
	*server
	pending    apt.Pending
	unfinished []string
	problems   []apt.Problem
	upgraded   [][]apt.Update
	marked     []string
	altered    map[string]string
	asked      int      // how often apt was asked what is pending
	refreshed  int      // how often the lists were read
	ensured    []string // repositories whose keys were looked at
	// upgrade is what happens when the updates are installed.
	upgrade func(ctx context.Context) error
}

func newUpdates(t *testing.T) *updateServer {
	t.Helper()
	s := &updateServer{server: newServer(t), altered: map[string]string{}}
	s.write(SetupPath, `{"Finished": true}`)
	s.write(apt.AutomaticConf, string(apt.RenderAutomatic(apt.Upstream, nil)))
	s.write(unattendedUpgrade, "")
	for _, timer := range aptTimers {
		s.running[timer] = true
	}
	s.pending = apt.Pending{Updates: []apt.Update{
		{Name: "dbus", From: "1.0", To: "1.1", Source: apt.SourceSecurity},
		{Name: "linux-new", To: "6.13", Source: apt.SourceSecurity},
		{Name: "nginx", From: "1.31", To: "1.32", Source: "nginx"},
	}}
	s.packages = packageManager{
		refresh: func(context.Context, sysrun.Runner, []apt.Repo) ([]apt.Problem, error) {
			s.refreshed++
			return s.problems, nil
		},
		pending: func(context.Context, sysrun.Runner, []apt.Repo) (apt.Pending, error) {
			s.asked++
			return apt.Pending{Updates: slices.Clone(s.pending.Updates), Kept: s.pending.Kept}, nil
		},
		unfinished: func(context.Context, sysrun.Runner) ([]string, error) { return s.unfinished, nil },
		upgrade: func(ctx context.Context, _ sysrun.Runner, _ rpc.Progress, updates []apt.Update, remember func([]string) error) error {
			if err := remember([]string{"dbus"}); err != nil {
				return err
			}
			if s.upgrade != nil {
				if err := s.upgrade(ctx); err != nil {
					return err
				}
			}
			s.upgraded = append(s.upgraded, updates)
			s.pending.Updates = slices.DeleteFunc(s.pending.Updates, func(u apt.Update) bool { return slices.Contains(updates, u) })
			s.write(dpkgStatus, fmt.Sprint(s.pending))
			return nil
		},
		markAutomatic: func(_ context.Context, _ sysrun.Runner, names []string) error { s.marked = names; return nil },
		altered:       func(repo apt.Repo) (string, error) { return s.altered[repo.Name], nil },
	}
	s.Agent.repair = func(_ context.Context, _ sysrun.Runner, _ rpc.Progress, names ...string) error {
		s.unfinished = nil
		return nil
	}
	s.Agent.ensureRepo = func(_ context.Context, _ sysrun.Runner, repo apt.Repo, _ rpc.Progress) error {
		s.ensured = append(s.ensured, repo.Name)
		return nil
	}
	s.installs = func(id string) error { s.RunUpdates(s.t.Context(), id, quiet); return nil }
	return s
}

func (s *updateServer) list() api.UpdatesList {
	s.t.Helper()
	list, err := s.listUpdates(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return list
}

func (s *updateServer) install(id string, sources ...string) (said []string, err error) {
	s.t.Helper()
	_, err = s.installUpdates(s.t.Context(), api.UpdatesInstall{ID: id, Sources: sources}, func(line string) { said = append(said, line) })
	return said, err
}

func TestUpdatesListTellsWhatIsPending(t *testing.T) {
	s := newUpdates(t)
	s.pending.Kept = []string{"sudo"}
	s.unfinished = []string{"broken"}
	list := s.list()
	if len(list.Pending) != 3 || list.Pending[2] != (api.Update{Name: "nginx", From: "1.31", To: "1.32", Source: "nginx"}) || !slices.Equal(list.Kept, []string{"sudo"}) || !slices.Equal(list.Unfinished, []string{"broken"}) ||
		list.Unknown != "" || list.Busy || list.Last != nil || len(list.Off) > 0 || !list.Security {
		t.Errorf("%+v", list)
	}
	if len(list.Sources) != 3 {
		t.Fatalf("sources %+v", list.Sources)
	}
	for _, source := range list.Sources {
		if !source.Auto || !source.Really || source.Altered != "" {
			t.Errorf("%+v", source)
		}
	}
	// Apt takes a second or more, so it is only asked again once something has changed.
	s.list()
	if s.asked != 1 {
		t.Errorf("asked %d times", s.asked)
	}
	s.write(dpkgStatus, "something was installed")
	s.list()
	if s.asked != 2 {
		t.Errorf("asked %d times after a change", s.asked)
	}
	s.held[packageLocks[0]] = true
	if list := s.list(); !list.Busy || len(list.Unfinished) > 0 {
		t.Errorf("while dpkg works: %+v", list)
	}
}

// The page gets the rest at once, and the next one gets the answer.
func TestAptMayTakeLongForAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newUpdates(t)
		pending := s.packages.pending
		s.packages.pending = func(ctx context.Context, r sysrun.Runner, repos []apt.Repo) (apt.Pending, error) {
			time.Sleep(5 * time.Second)
			return pending(ctx, r, repos)
		}
		if list := s.list(); !strings.Contains(list.Unknown, "still looking") || len(list.Sources) != 3 {
			t.Errorf("%+v", list)
		}
		time.Sleep(10 * time.Second)
		if list := s.list(); list.Unknown != "" || len(list.Pending) != 3 || s.asked != 1 {
			t.Errorf("%+v, asked %d times", list, s.asked)
		}
		s.packages.pending = func(context.Context, sysrun.Runner, []apt.Repo) (apt.Pending, error) {
			return apt.Pending{}, errors.New("E: Unmet dependencies")
		}
		s.write(dpkgStatus, "changed")
		if list := s.list(); !strings.Contains(list.Unknown, "Unmet dependencies") || len(list.Pending) > 0 {
			t.Errorf("an error: %+v", list)
		}
	})
}

func TestUpdatesListRespectsTheOwner(t *testing.T) {
	s := newUpdates(t)
	s.write(apt.ManualPath, string(apt.RenderManual([]string{"nginx", "sury"})))
	s.write(apt.AutomaticConf, string(apt.RenderAutomatic(apt.Upstream, []string{"nginx", "sury"})))
	s.write("/etc/apt/apt.conf.d/99mine", "Unattended-Upgrade::Origins-Pattern {\n\"site=packages.sury.*\";\n};\nUnattended-Upgrade::Package-Blacklist {\n\"linux-\";\n};\nAPT::Periodic::Unattended-Upgrade \"0\";\n")
	s.running[aptTimers[1]] = false
	s.altered["mariadb"] = "/etc/apt/sources.list.d/simple-panel-mariadb.sources"
	s.write(apt.PanelSource, "URIs: https://panel.example/\n")
	list := s.list()
	want := []api.UpdateSource{
		{Name: "sury", Host: "packages.sury.org", Really: true, Pattern: "site=packages.sury.*"},
		{Name: "nginx", Host: "nginx.org"},
		{Name: "mariadb", Host: "dlm.mariadb.com", Auto: true, Really: true, Pattern: "origin=MariaDB,codename=trixie,site=dlm.mariadb.com", Altered: s.altered["mariadb"]},
		{Name: "panel", Host: "panel.example", Auto: true},
	}
	if !slices.Equal(list.Sources, want) {
		t.Errorf("sources\n%+v\nwant\n%+v", list.Sources, want)
	}
	if !slices.Equal(list.Left, []string{"linux-"}) || len(list.Off) != 2 || !strings.Contains(list.Off[0], "APT::Periodic::Unattended-Upgrade") || !strings.Contains(list.Off[1], "apt-daily-upgrade.timer") {
		t.Errorf("left %q, off %q", list.Left, list.Off)
	}
}

func TestInstallUpdates(t *testing.T) {
	s := newUpdates(t)
	s.unfinished = []string{"broken"}
	s.problems = []apt.Problem{{Source: "sury", Message: "Missing key"}}
	said, err := s.install(updateA, "security")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.upgraded) != 1 || len(s.upgraded[0]) != 2 || s.upgraded[0][0].Name != "dbus" || s.refreshed != 1 || s.unfinished != nil {
		t.Errorf("upgraded %+v", s.upgraded)
	}
	for _, want := range []string{"Updating package lists", "the repository sury cannot be read or verified: Missing key", "has left: broken", "Update: dbus from 1.0 to 1.1", "New: linux-new 6.13", "All of them are installed"} {
		if !strings.Contains(strings.Join(said, "\n"), want) {
			t.Errorf("without %q: %q", want, said)
		}
	}
	list := s.list()
	if last := list.Last; last == nil || last.Ended.IsZero() || last.Error != "" || last.Running || len(last.Updates) != 2 || !slices.Equal(last.Sources, []string{"security"}) {
		t.Errorf("last %+v", list.Last)
	}
	if len(list.Pending) != 1 || list.Pending[0].Name != "nginx" {
		t.Errorf("pending %+v", list.Pending)
	}
	// Its own service, which a restart of the agent does not end.
	i := slices.IndexFunc(s.lines(), func(line string) bool { return strings.HasPrefix(line, systemdRun) })
	if line := s.lines()[i]; !strings.Contains(line, "--unit="+updatesUnit) || !strings.HasSuffix(line, "-- "+panelProgram+" run-updates "+updateA) || strings.Contains(line, "OOMScoreAdjust") {
		t.Errorf("ran %s", line)
	}

	// The same request again only tells what has happened.
	again, err := s.install(updateA, "security")
	if err != nil || !slices.Equal(again, said) || len(s.upgraded) != 1 {
		t.Errorf("again: %q, %v", again, err)
	}
	if said, err := s.install(updateB, "security"); err != nil || !slices.Contains(said, "Nothing is left to install") || len(s.upgraded) != 1 {
		t.Errorf("nothing is pending: %q, %v", said, err)
	}
}

func TestInstallUpdatesFails(t *testing.T) {
	s := newUpdates(t)
	s.upgrade = func(context.Context) error { return errors.New("not installed: nginx") }
	_, err := s.install(updateA, "nginx")
	wantError(t, err, rpc.CodeFailed, "not installed: nginx")
	if last := s.list().Last; last.Error != "not installed: nginx" || last.Ended.IsZero() {
		t.Errorf("last %+v", last)
	}
	_, err = s.install(updateA, "nginx") // after a restart of the panel
	wantError(t, err, rpc.CodeFailed, "not installed: nginx")

	for name, req := range map[string]api.UpdatesInstall{"no source": {ID: updateB}, "another ID": {ID: "../x", Sources: []string{"nginx"}}, "an unknown source": {ID: updateB, Sources: []string{"x"}}} {
		if _, err := s.installUpdates(t.Context(), req, quiet); err == nil {
			t.Errorf("%s: no error", name)
		} else {
			wantErr(t, err, rpc.CodeInvalid)
		}
	}
	s.fail[systemdRun] = "Unit already exists"
	_, err = s.install(updateB, "nginx")
	wantError(t, err, rpc.CodeFailed, "could not be started")
	if last := s.list().Last; last.Error == "" || last.Ended.IsZero() {
		t.Errorf("last %+v", last)
	}
}

// The package of the panel restarts the agent. The next one tells how it ends.
func TestAnotherAgentFollowsTheInstallation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newUpdates(t)
		end := make(chan struct{})
		s.upgrade = func(context.Context) error { <-end; return nil }
		s.installs = func(id string) error {
			s.running[updatesUnit] = true
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				s.RunUpdates(context.Background(), id, quiet)
			}()
			s.before = func(string) {
				select {
				case <-ended:
					delete(s.running, updatesUnit)
				default:
				}
			}
			return nil
		}
		agent, stop := context.WithTimeout(t.Context(), 3*time.Second)
		defer stop()
		var first []string
		_, err := s.installUpdates(rpc.Attached(t.Context(), agent), api.UpdatesInstall{ID: updateA, Sources: []string{"nginx"}}, func(line string) { first = append(first, line) })
		wantErr(t, err, rpc.CodeGoesOn)
		if last := s.list().Last; !last.Running || !last.Ended.IsZero() {
			t.Errorf("last %+v", last)
		}
		_, err = s.install(updateB, "nginx")
		wantError(t, err, rpc.CodeConflict, "other updates are being installed")

		time.AfterFunc(time.Minute, func() { close(end) })
		said, err := s.install(updateA, "nginx")
		if err != nil || len(first) == 0 || len(said) <= len(first) || !slices.Equal(said[:len(first)], first) || len(s.upgraded) != 1 {
			t.Errorf("first %q, then %q, %v", first, said, err)
		}
		synctest.Wait()
	})
}

// The server has lost power, or somebody has killed the service.
func TestAnInstallationThatWasCutOffGoesOn(t *testing.T) {
	s := newUpdates(t)
	stopped, stop := context.WithCancel(t.Context())
	s.upgrade = func(context.Context) error { stop(); return stopped.Err() }
	install := s.installs
	s.installs = func(id string) error {
		s.installs = install
		if err := s.RunUpdates(stopped, id, quiet); err == nil || !strings.Contains(err.Error(), "stopped") {
			t.Errorf("error %v", err)
		}
		if run, err := s.loadUpdatesRun(); err != nil || !run.Ended.IsZero() || !slices.Equal(run.Automatic, []string{"dbus"}) {
			t.Errorf("run %+v, %v", run, err)
		}
		if last := s.list().Last; last.Running || !last.Ended.IsZero() {
			t.Errorf("last %+v", last)
		}
		s.upgrade = nil
		return nil
	}
	said, err := s.install(updateA, "nginx")
	if err != nil || len(s.upgraded) != 1 || !slices.Contains(said, "The installation was cut off. Going on with it") || !slices.Equal(s.marked, []string{"dbus"}) {
		t.Errorf("said %q, marked %q, %v", said, s.marked, err)
	}

	// Not for ever.
	starts := 0
	s.installs = func(string) error { starts++; return nil }
	_, err = s.install(updateB, "nginx")
	wantError(t, err, rpc.CodeFailed, "cut off several times")
	if starts != updateAttempts {
		t.Errorf("started %d times", starts)
	}
}

// Nobody has asked for the outcome of the one that was cut off, but what it has left stays to do.
func TestAnotherInstallationPutsRightWhatOneHasLeft(t *testing.T) {
	s := newUpdates(t)
	if err := os.MkdirAll(s.at(updatesDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.saveUpdatesRun(&updatesRun{ID: updateA, Automatic: []string{"libssl3t64"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.install(updateB, "nginx"); err != nil || !slices.Equal(s.marked, []string{"libssl3t64"}) {
		t.Errorf("marked %q, %v", s.marked, err)
	}
}

func TestUpdatesMode(t *testing.T) {
	s := newUpdates(t)
	set := func(source string, auto bool) (said string, err error) {
		t.Helper()
		_, err = exclusively(s.Agent, s.setUpdatesMode)(t.Context(), api.UpdatesMode{Source: source, Auto: auto}, func(line string) { said += line })
		return said, err
	}
	source := func(name string) api.UpdateSource {
		t.Helper()
		sources := s.list().Sources
		return sources[slices.IndexFunc(sources, func(u api.UpdateSource) bool { return u.Name == name })]
	}
	if said, err := set("nginx", false); err != nil || !strings.Contains(said, "nginx.org, security updates too, now wait") {
		t.Errorf("%q, %v", said, err)
	}
	if u := source("nginx"); u.Auto || u.Really {
		t.Errorf("%+v", u)
	}
	if u := source("sury"); !u.Auto || !u.Really || !s.list().Security {
		t.Errorf("another source: %+v", u)
	}
	if _, err := set("mariadb", false); err != nil || source("nginx").Auto || source("mariadb").Really {
		t.Errorf("a second one: %v, %+v", err, s.list().Sources)
	}
	if said, err := set("nginx", true); err != nil || !strings.Contains(said, "by themselves again") || !source("nginx").Really || source("mariadb").Auto {
		t.Errorf("%q, %v, %+v", said, err, s.list().Sources)
	}
	s.write("/etc/apt/apt.conf.d/99mine", "Unattended-Upgrade::Origins-Pattern {\n\"origin=nginx\";\n};\n")
	if said, err := set("nginx", false); err != nil || !strings.Contains(said, `still has these updates installed by themselves, with the pattern "origin=nginx"`) {
		t.Errorf("another file has the pattern: %q, %v", said, err)
	}

	before := []string{s.read(apt.ManualPath), s.read(apt.AutomaticConf)}
	unchanged := func(name string) {
		t.Helper()
		if !slices.Equal(before, []string{s.read(apt.ManualPath), s.read(apt.AutomaticConf)}) {
			t.Errorf("%s: something was changed", name)
		}
	}
	for _, name := range []string{"security", "debian", "other", "", "x"} {
		_, err := set(name, false)
		wantErr(t, err, rpc.CodeInvalid)
		unchanged(name)
	}
	_, err := set("panel", false)
	wantError(t, err, rpc.CodeConflict, "does not have the repository")
	s.fail["/usr/bin/apt-config"] = "Syntax error 52simple-panel:1"
	_, err = set("sury", false)
	wantErr(t, err, rpc.CodeFailed)
	unchanged("apt refuses the file")
	delete(s.fail, "/usr/bin/apt-config")
	s.write(SetupPath, `{}`)
	_, err = set("sury", false)
	wantError(t, err, rpc.CodeConflict, "setup")
	unchanged("before the end of the setup")
}

func TestKeepUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newUpdates(t)
		s.now = time.Now
		s.altered["sury"] = "/etc/apt/sources.list.d/simple-panel-sury.sources"
		var ran []string
		note := func(what string) { ran = append(ran, what) }
		refresh := s.packages.refresh
		var mu sync.Mutex // for what the test changes while the loop runs
		var expired error
		change := func(f func()) {
			mu.Lock()
			defer mu.Unlock()
			f()
		}
		free := func(what string) {
			release, err := s.acquireWithin(t.Context(), changeLock, time.Millisecond)
			if err != nil {
				t.Errorf("%s: nothing else can change the server", what)
				return
			}
			release()
		}
		s.packages.refresh = func(ctx context.Context, r sysrun.Runner, repos []apt.Repo) ([]apt.Problem, error) {
			mu.Lock()
			defer mu.Unlock()
			note("refresh")
			free("refresh")
			return refresh(ctx, r, repos)
		}
		s.Agent.ensureRepo = func(ctx context.Context, r sysrun.Runner, repo apt.Repo, p rpc.Progress) error {
			mu.Lock()
			defer mu.Unlock()
			note(repo.Name)
			free(repo.Name)
			return expired
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s.KeepUpdates(ctx); close(done) }()
		after := func(d time.Duration, want ...string) {
			t.Helper()
			time.Sleep(d)
			synctest.Wait()
			change(func() {
				if !slices.Equal(ran, want) {
					t.Errorf("after %s: %q, want %q", d, ran, want)
				}
				ran = nil
			})
		}
		after(time.Minute)
		after(2*time.Minute, "nginx", "mariadb", "refresh") // whoever has changed Sury keeps it
		if list := s.list(); list.Refreshed.IsZero() || !list.Refreshed.Equal(list.Tried) || len(list.Problems) > 0 {
			t.Errorf("%+v", list)
		}
		after(5 * time.Hour)
		after(70*time.Minute, "refresh")
		change(func() { s.problems = []apt.Problem{{Source: "nginx", Message: "Missing key"}} })
		after(6*time.Hour, "refresh")
		list := s.list()
		if len(list.Problems) != 1 || list.Problems[0].Source != "nginx" || !list.Refreshed.Before(list.Tried) {
			t.Errorf("%+v", list)
		}
		after(65*time.Minute, "refresh") // sooner after a failure
		change(func() { s.problems = nil })
		after(65*time.Minute, "refresh")
		if list := s.list(); len(list.Problems) > 0 || !list.Refreshed.Equal(list.Tried) {
			t.Errorf("%+v", list)
		}
		change(func() { expired = errors.New("the key has expired") })
		time.Sleep(20 * time.Hour)
		if list := s.list(); len(list.Problems) != 2 || !strings.Contains(list.Problems[0].Message, "the key has expired") {
			t.Errorf("%+v", list.Problems)
		}
		cancel()
		<-done
	})
}

func TestNoLookForUpdatesBeforeTheSetup(t *testing.T) {
	s := newUpdates(t)
	if err := os.Remove(s.at(SetupPath)); err != nil {
		t.Fatal(err)
	}
	if err := s.tendUpdates(t.Context()); err != nil || s.refreshed > 0 || len(s.ensured) > 0 {
		t.Errorf("%v, refreshed %d times, looked at %q", err, s.refreshed, s.ensured)
	}
}
