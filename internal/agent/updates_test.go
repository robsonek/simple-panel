package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	first      []apt.Update // what was pending at the beginning
	unfinished []string
	unmet      bool
	finishes   [][]apt.Update // what each repair was allowed to update
	problems   []apt.Problem
	upgraded   [][]apt.Update
	listed     []apt.Update // that may be installed with them
	marked     []string
	altered    map[string]string
	outdated   map[string]bool    // see apt.Repo.Outdated
	keys       map[string]apt.Key // that end soon
	asked      int                // how often apt was asked what is pending
	refreshed  int                // how often the lists were read
	ensured    []string           // repositories whose keys were looked at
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
	s.first = slices.Clone(s.pending.Updates)
	s.packages = packageManager{
		refresh: func(context.Context, sysrun.Runner, []apt.Repo) ([]apt.Problem, error) {
			s.refreshed++
			return s.problems, nil
		},
		pending: func(context.Context, sysrun.Runner, []apt.Repo) (apt.Pending, error) {
			s.asked++
			return apt.Pending{Updates: slices.Clone(s.pending.Updates), Kept: s.pending.Kept, Held: s.pending.Held, Unmet: s.pending.Unmet, Repair: s.pending.Repair}, nil
		},
		unfinished: func(context.Context, sysrun.Runner) ([]string, error) { return s.unfinished, nil },
		unmet:      func(context.Context, sysrun.Runner) (bool, error) { return s.unmet, nil },
		upgrade: func(ctx context.Context, _ apt.Runner, _ rpc.Progress, updates, listed []apt.Update, remember func([]string) error) error {
			s.listed = listed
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
		outdated:      func(repo apt.Repo) (bool, error) { return s.outdated[repo.Name], nil },
		altered:       func(repo apt.Repo) (string, error) { return s.altered[repo.Name], nil },
	}
	s.packages.finish = func(_ context.Context, _ apt.Runner, _ rpc.Progress, listed []apt.Update) error {
		s.finishes = append(s.finishes, listed)
		s.unfinished, s.unmet = nil, false
		return nil
	}
	s.packages.renew = func(_ context.Context, _ apt.Runner, repo apt.Repo, _ rpc.Progress) (apt.Key, error) {
		s.ensured = append(s.ensured, repo.Name)
		return s.keys[repo.Name], nil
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
	return s.request(s.chosen(id, sources...))
}

// chosen is the request of a page that has just been loaded.
func (s *updateServer) chosen(id string, sources ...string) api.UpdatesInstall {
	req := api.UpdatesInstall{ID: id, Sources: sources}
	for _, u := range s.first {
		if len(sources) > 0 {
			req.Listed = append(req.Listed, api.Update(u))
		}
	}
	return req
}

func (s *updateServer) request(req api.UpdatesInstall) (said []string, err error) {
	s.t.Helper()
	_, err = s.installUpdates(s.t.Context(), req, func(line string) { said = append(said, line) })
	// The agent has begun to ask apt again, see lookAhead.
	s.updates.mu.Lock()
	looking := s.updates.looking
	s.updates.mu.Unlock()
	if looking != nil {
		<-looking
	}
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
		if list := s.list(); !strings.Contains(list.Unknown, "still looking") || !list.Looking || len(list.Sources) != 3 {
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

// Whoever comes while apt still answers an earlier question must not get that answer, if the
// packages have changed since: the rest of the page is about what is there now.
func TestAnAnswerFromBeforeAChangeIsNotUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newUpdates(t)
		pending := s.packages.pending
		s.packages.pending = func(ctx context.Context, r sysrun.Runner, repos []apt.Repo) (apt.Pending, error) {
			answer, err := pending(ctx, r, repos)
			time.Sleep(300 * time.Millisecond)
			return answer, err
		}
		s.lookAhead()
		synctest.Wait()
		s.unfinished, s.pending = []string{"sp-a"}, apt.Pending{Unmet: true}
		s.write(dpkgStatus, "one package is only unpacked")
		if list := s.list(); !list.Unmet || len(list.Unfinished) != 1 || len(list.Pending) > 0 || s.asked != 2 {
			t.Errorf("%+v, asked %d times", list, s.asked)
		}
	})
}

func TestUpdatesListRespectsTheOwner(t *testing.T) {
	s := newUpdates(t)
	s.write(apt.ManualPath, string(apt.RenderManual([]string{"nginx", "sury"})))
	s.write(apt.AutomaticConf, string(apt.RenderAutomatic(apt.Upstream, []string{"nginx", "sury"})))
	s.write("/etc/apt/apt.conf.d/99mine", "Unattended-Upgrade::Origins-Pattern {\n\"site=packages.sury.*\";\n};\nUnattended-Upgrade::Package-Blacklist {\n\"linux-\";\n};\nUnattended-Upgrade::Update-Days {\n\"Mon\";\n};\nUnattended-Upgrade::Package-Whitelist {\n\"nginx\";\n};\nAPT::Periodic::Unattended-Upgrade \"0\";\n")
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
	if !slices.Equal(list.Days, []string{"Mon"}) || !slices.Equal(list.Only, []string{"nginx"}) {
		t.Errorf("days %q, only %q", list.Days, list.Only)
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

	for name, req := range map[string]api.UpdatesInstall{"no list": {ID: updateB, Sources: []string{"nginx"}}, "another ID": {ID: "../x", Sources: []string{"nginx"}}, "an unknown source": {ID: updateB, Sources: []string{"x"}}} {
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
		_, err := s.installUpdates(rpc.Attached(t.Context(), agent), s.chosen(updateA, "nginx"), func(line string) { first = append(first, line) })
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
	if said, err := set("nginx", false); err != nil || !strings.Contains(said, "Automatic updates from nginx.org are turned off. Security updates from this source wait as well, until somebody installs them on the page Server") {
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
	if said, err := set("nginx", true); err != nil || !strings.Contains(said, "Automatic updates from nginx.org are turned on") || !source("nginx").Really || source("mariadb").Auto {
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

// Whoever has heard of a new version does not want to wait for hours.
func TestLookingForUpdatesNow(t *testing.T) {
	s := newUpdates(t)
	var said []string
	look := func() error {
		said = nil
		_, err := s.lookForUpdates(t.Context(), struct{}{}, func(line string) { said = append(said, line) })
		return err
	}
	if err := look(); err != nil || s.refreshed != 1 || !slices.Contains(said, "3 packages can be installed, see the page Server") {
		t.Errorf("%v, %d, %q", err, s.refreshed, said)
	}
	if list := s.list(); list.Tried.IsZero() || !list.Refreshed.Equal(list.Tried) || len(s.upgraded) > 0 {
		t.Errorf("%+v, installed %v", list, s.upgraded)
	}
	s.problems = []apt.Problem{{Source: "nginx", Message: "no answer"}}
	wantError(t, look(), rpc.CodeFailed, "the repository nginx cannot be read or verified: no answer")
	if list := s.list(); len(list.Problems) != 1 {
		t.Errorf("%+v", list.Problems)
	}
	s.problems = nil
	refresh := s.packages.refresh
	s.packages.refresh = func(context.Context, sysrun.Runner, []apt.Repo) ([]apt.Problem, error) { return nil, apt.ErrLocked }
	wantError(t, look(), rpc.CodeConflict, "another program is reading the lists")
	s.packages.refresh = refresh

	for range maxLooks - 3 {
		if err := look(); err != nil {
			t.Fatal(err)
		}
	}
	before := s.refreshed
	wantError(t, look(), rpc.CodeConflict, "updates were looked for from the panel 10 times within the last hour")
	if s.refreshed != before {
		t.Error("the lists were read in spite of the limit")
	}
	s.write(SetupPath, `{}`)
	wantError(t, look(), rpc.CodeConflict, "setup")
}

func TestTheFirstLookForUpdatesComesSoon(t *testing.T) {
	s := newUpdates(t)
	if list := s.list(); !list.Soon {
		t.Error("a new server is said to have missed something")
	}
	s.launched = time.Now().Add(-2 * time.Hour)
	if list := s.list(); list.Soon {
		t.Error("it is still about to look after two hours")
	}
	s.launched = time.Now()
	if err := s.tendUpdates(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list := s.list(); list.Soon || list.Tried.IsZero() {
		t.Errorf("after the first look: %+v", list)
	}
}

// A new version of the panel allows the next line of Redis. That is not to wait for a day.
func TestTheNextLineOfARepositoryComesSoon(t *testing.T) {
	s := newUpdates(t)
	s.write(apt.RedisSource, "x\n")
	clock := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	tend := func(want bool, when string) {
		t.Helper()
		s.ensured = nil
		if err := s.tendUpdates(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(s.ensured, apt.Redis.Name); got != want {
			t.Errorf("%s: brought up to date %v, want %v", when, got, want)
		}
	}
	tend(true, "at first")
	clock = clock.Add(2 * time.Hour)
	tend(false, "nothing is new")
	s.outdated = map[string]bool{apt.Redis.Name: true}
	tend(true, "another line")
	clock = clock.Add(5 * time.Minute)
	tend(false, "right after an attempt that has not helped")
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
		s.packages.renew = func(ctx context.Context, r apt.Runner, repo apt.Repo, p rpc.Progress) (apt.Key, error) {
			mu.Lock()
			defer mu.Unlock()
			note(repo.Name)
			free(repo.Name)
			return apt.Key{}, expired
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
		change(func() {
			if s.asked != 1 { // before any page
				t.Errorf("apt was asked %d times", s.asked)
			}
		})
		if list := s.list(); list.Unknown != "" || list.Refreshed.IsZero() || !list.Refreshed.Equal(list.Tried) || len(list.Problems) > 0 {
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

// Whatever comes after the page was loaded waits for the next look at it.
func TestOnlyWhatWasListedIsInstalled(t *testing.T) {
	newer := apt.Update{Name: "nginx", From: "1.31", To: "1.33", Source: "nginx"}
	t.Run("another version", func(t *testing.T) {
		s := newUpdates(t)
		s.pending.Updates[2] = newer
		_, err := s.install(updateA, "nginx")
		if wantError(t, err, rpc.CodeFailed, "has changed since it was shown. There is now: nginx 1.33"); len(s.upgraded) > 0 {
			t.Errorf("upgraded %+v", s.upgraded)
		}
	})
	t.Run("one more", func(t *testing.T) {
		s := newUpdates(t)
		s.pending.Updates = append(s.pending.Updates, apt.Update{Name: "nginx-module", From: "1", To: "2", Source: "nginx"})
		said, err := s.install(updateA, "nginx", "security")
		if err != nil || len(s.upgraded) != 1 || !slices.Equal(s.upgraded[0], s.first) || !strings.Contains(strings.Join(said, "\n"), "came after the list was shown: nginx-module 2") {
			t.Errorf("said %q, upgraded %+v, %v", said, s.upgraded, err)
		}
	})
	t.Run("they need others", func(t *testing.T) {
		s := newUpdates(t)
		s.write(apt.ManualPath, string(apt.RenderManual([]string{"nginx"})))
		s.upgrade = func(context.Context) error {
			return &apt.MoreNeededError{Updates: []apt.Update{newer}}
		}
		_, err := s.install(updateA, "security")
		wantError(t, err, rpc.CodeFailed, "need others that were not chosen: nginx 1.33")
		// Those that are installed by themselves anyway may come with them, others not.
		if !slices.Equal(s.listed, s.first[:2]) {
			t.Errorf("allowed %+v", s.listed)
		}
		if _, err := s.install(updateB, "nginx"); err == nil || !slices.Equal(s.listed, s.first) {
			t.Errorf("allowed %+v, %v", s.listed, err)
		}
	})
}

// The page offers it if nothing is pending. What has come since is not installed.
func TestFinishingInstallsNoUpdates(t *testing.T) {
	s := newUpdates(t)
	s.unfinished = []string{"linux-image-6.12"}
	said, err := s.install(updateA)
	if err != nil || len(s.unfinished) > 0 || len(s.upgraded) > 0 || s.refreshed > 0 || !strings.Contains(strings.Join(said, "\n"), "linux-image-6.12") {
		t.Errorf("said %q, upgraded %+v, read the lists %d times, %v", said, s.upgraded, s.refreshed, err)
	}
	s.unfinished = []string{"broken"}
	s.packages.finish = func(context.Context, apt.Runner, rpc.Progress, []apt.Update) error {
		return &apt.MoreNeededError{Updates: s.first[2:]}
	}
	_, err = s.install(updateB)
	wantError(t, err, rpc.CodeFailed, "were not chosen: nginx 1.32")
}

func TestInstallationsHaveALimit(t *testing.T) {
	s := newUpdates(t)
	for i := range maxInstallations {
		if _, err := s.install(fmt.Sprintf("%s%d", updateA, i), "nginx"); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.install(updateB, "nginx")
	wantError(t, err, rpc.CodeConflict, "20 times within the last hour")
	// Known ones are still told about.
	if _, err := s.install(fmt.Sprintf("%s%d", updateA, maxInstallations-1), "nginx"); err != nil {
		t.Error(err)
	}
	mode := func(auto bool) error {
		_, err := s.setUpdatesMode(t.Context(), api.UpdatesMode{Source: "nginx", Auto: auto}, quiet)
		return err
	}
	for range maxModes {
		if err := mode(false); err != nil {
			t.Fatal(err)
		}
	}
	wantError(t, mode(false), rpc.CodeConflict, "automatic updates were turned off from the panel")
	if err := mode(true); err != nil {
		t.Errorf("back to automatic updates: %v", err)
	}
}

// Its packages restart it, which would cut off a backup or undo a restore.
func TestMariaDBIsNotUpdatedDuringABackup(t *testing.T) {
	s := newUpdates(t)
	s.pending.Updates = append(s.pending.Updates, apt.Update{Name: "mariadb-server", From: "12.3.1", To: "12.3.2", Source: "mariadb"})
	s.first = slices.Clone(s.pending.Updates)
	release, err := s.acquire(t.Context(), runLock)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.install(updateA, "nginx", "mariadb")
	if wantError(t, err, rpc.CodeFailed, "a backup is running"); len(s.upgraded) > 0 {
		t.Errorf("upgraded %+v", s.upgraded)
	}
	if _, err := s.install(updateB, "nginx"); err != nil {
		t.Errorf("nginx has nothing to do with it: %v", err)
	}
	s.unfinished = []string{"mariadb-server"}
	_, err = s.install(updateA + "2")
	wantError(t, err, rpc.CodeFailed, "a backup is running")
	release()
	if _, err := s.install(updateB+"2", "mariadb"); err != nil || len(s.upgraded) != 2 {
		t.Errorf("after the backup: %v", err)
	}
}

// The panel was restarted and asks again, before the agent has noticed that nobody waits any more.
func TestTheSameRequestWaitsForItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newUpdates(t)
		s.updating.Lock()
		time.AfterFunc(updatesTurn-time.Second, s.updating.Unlock)
		if _, err := s.install(updateA, "nginx"); err != nil {
			t.Error(err)
		}
		s.updating.Lock()
		defer s.updating.Unlock()
		_, err := s.install(updateB, "nginx")
		wantError(t, err, rpc.CodeConflict, "other updates are being installed")
		gone, leave := context.WithCancel(t.Context())
		leave()
		began := time.Now()
		if _, err := s.installUpdates(rpc.Attached(t.Context(), gone), s.chosen(updateB, "nginx"), quiet); err == nil || time.Since(began) > time.Second {
			t.Errorf("nobody waits: %v after %s", err, time.Since(began))
		}
		synctest.Wait()
	})
}

// A script of a package can wait for ever. The queue must not.
func TestAnInstallationThatHangsHoldsUpNothingElse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newUpdates(t)
		s.now = time.Now
		s.write("/proc/uptime", "9000.00 1.00\n")
		s.scripted(61, 1, 0, 1800, "/bin/sh", "/var/lib/dpkg/info/hangs.postinst", "configure")
		s.installs = func(string) error { s.running[updatesUnit] = true; return nil }
		began := time.Now()
		_, err := s.install(updateA, "nginx")
		if wantError(t, err, rpc.CodeFailed, "/var/lib/dpkg/info/hangs.postinst configure"); time.Since(began) > followLimit+time.Minute {
			t.Errorf("after %s", time.Since(began))
		}
		s.held[packageLocks[0]] = true
		if list := s.list(); !list.Last.Running || list.Script == nil || list.Script.Package != "hangs" {
			t.Errorf("%+v", list)
		}
		synctest.Wait()
	})
}

func TestSecurityUpdatesThatDoNotCome(t *testing.T) {
	s := newUpdates(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	first := now
	look := func() api.UpdatesList {
		t.Helper()
		if err := s.tendUpdates(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s.list()
	}
	if list := look(); len(list.Overdue) > 0 {
		t.Errorf("at once: %+v", list)
	}
	now = now.Add(api.OverdueAfter)
	if list := look(); len(list.Overdue) > 0 {
		t.Errorf("after three days: %q", list.Overdue)
	}
	now = now.Add(time.Hour)
	if list := look(); !slices.Equal(list.Overdue, []string{"dbus", "linux-new"}) || !list.OverdueSince.Equal(first) {
		t.Errorf("an hour later: %q since %s", list.Overdue, list.OverdueSince)
	}
	s.pending.Updates = s.pending.Updates[1:]
	s.write(dpkgStatus, "dbus was installed")
	if list := look(); !slices.Equal(list.Overdue, []string{"linux-new"}) {
		t.Errorf("one was installed: %q", list.Overdue)
	}
	// An installation was cut off, so apt does not say what is pending. That ends no wait.
	pending := s.pending
	s.pending = apt.Pending{Unmet: true}
	s.write(dpkgStatus, "cut off")
	look()
	s.pending = pending
	s.write(dpkgStatus, "finished it")
	if list := look(); !list.OverdueSince.Equal(first) {
		t.Errorf("since %s", list.OverdueSince)
	}
	// What the owner has set is no fault.
	s.write("/etc/apt/apt.conf.d/99mine", "Unattended-Upgrade::Package-Blacklist {\n\"linux-\";\n};\n")
	if list := look(); len(list.Overdue) > 0 {
		t.Errorf("one that the owner leaves out: %q", list.Overdue)
	}
	s.write("/etc/apt/apt.conf.d/99mine", "Unattended-Upgrade::Update-Days {\n\"Sun\";\n};\n")
	if list := look(); len(list.Overdue) > 0 {
		t.Errorf("only on Sundays: %q", list.Overdue)
	}
	now = first.Add(api.OverdueAfterDays + time.Hour)
	if list := look(); len(list.Overdue) != 1 {
		t.Errorf("after more than a week: %q", list.Overdue)
	}
}

// Somebody else reads the lists for longer than apt waits, which is nothing wrong with a source.
func TestListsThatAreLocked(t *testing.T) {
	s := newUpdates(t)
	refresh := s.packages.refresh
	s.packages.refresh = func(context.Context, sysrun.Runner, []apt.Repo) ([]apt.Problem, error) {
		return nil, fmt.Errorf("update the package lists: %w", apt.ErrLocked)
	}
	if err := s.tendUpdates(t.Context()); err != nil {
		t.Error(err)
	}
	if list := s.list(); len(list.Problems) > 0 || !list.Tried.IsZero() || len(list.Pending) != 3 {
		t.Errorf("%+v", list)
	}
	if said, err := s.install(updateA, "nginx"); err != nil || len(s.upgraded) != 1 || !strings.Contains(strings.Join(said, "\n"), "another program has been reading") {
		t.Errorf("%q, %v", said, err)
	}
	s.packages.refresh = refresh
	if err := s.tendUpdates(t.Context()); err != nil || s.refreshed != 1 || s.list().Tried.IsZero() {
		t.Errorf("the next time: %v", err)
	}
}

func TestAKeyThatEndsIsNamed(t *testing.T) {
	s := newUpdates(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.keys = map[string]apt.Key{"nginx": {Ends: now.Add(keyEndsSoon + time.Hour), Problem: "connection refused"}}
	ends := func() (at time.Time, problem string) {
		t.Helper()
		if err := s.tendUpdates(t.Context()); err != nil {
			t.Fatal(err)
		}
		list := s.list()
		if len(list.Problems) > 0 {
			t.Errorf("it still works: %+v", list.Problems)
		}
		i := slices.IndexFunc(list.Sources, func(u api.UpdateSource) bool { return u.Name == "nginx" })
		return list.Sources[i].KeyEnds, list.Sources[i].KeyProblem
	}
	if at, _ := ends(); !at.IsZero() {
		t.Errorf("a month before: %s", at)
	}
	now = now.Add(keysEvery)
	if at, problem := ends(); !at.Equal(s.keys["nginx"].Ends) || problem != "connection refused" {
		t.Errorf("%s, %q", at, problem)
	}
	now, s.keys = now.Add(keysEvery), nil
	if at, _ := ends(); !at.IsZero() {
		t.Errorf("after it was renewed: %s", at)
	}
}

// The owner has written the file in a way that nobody understands. The rest goes on.
func TestARepositoryOfThePanelWithoutAnAddress(t *testing.T) {
	s := newUpdates(t)
	s.write(apt.PanelSource, "Types: deb\n")
	list := s.list()
	if last := list.Sources[len(list.Sources)-1]; len(list.Sources) != 4 || len(list.Pending) != 3 || last.Name != "panel" || last.Altered != apt.PanelSource || last.Host != "" {
		t.Errorf("%+v", list)
	}
	if err := s.tendUpdates(t.Context()); err != nil || s.refreshed != 1 || len(s.ensured) != 3 {
		t.Errorf("%v, read the lists %d times", err, s.refreshed)
	}
	if _, err := s.install(updateA, "nginx"); err != nil {
		t.Error(err)
	}
	before := s.read(apt.AutomaticConf)
	_, err := s.setUpdatesMode(t.Context(), api.UpdatesMode{Source: "nginx"}, quiet)
	if wantError(t, err, rpc.CodeConflict, "install.sh"); s.read(apt.AutomaticConf) != before {
		t.Error("the file was changed")
	}
}

// Two packages need each other in the same version, and the installation was killed between them.
func TestACutOffInstallationFinishesWhatItWasAskedFor(t *testing.T) {
	s := newUpdates(t)
	s.unmet = true
	if _, err := s.install(updateA, "security"); err != nil || len(s.finishes) != 1 || !slices.Equal(s.finishes[0], s.first) {
		t.Errorf("%v, allowed %+v", err, s.finishes)
	}
	// Those of a source that waits only if they were chosen.
	s = newUpdates(t)
	s.write(apt.ManualPath, string(apt.RenderManual([]string{"nginx"})))
	s.unfinished = []string{"dbus"}
	if _, err := s.install(updateA, "security"); err != nil || len(s.finishes) != 1 || !slices.Equal(s.finishes[0], s.first[:2]) {
		t.Errorf("%v, allowed %+v", err, s.finishes)
	}
}

// The page says what the repair needs, and its button installs that and nothing else.
func TestTheRepairIsListed(t *testing.T) {
	s := newUpdates(t)
	needed := apt.Update{Name: "sp-b", From: "1", To: "2", Source: "other"}
	s.pending, s.unmet = apt.Pending{Unmet: true, Repair: []apt.Update{needed}}, true
	list := s.list()
	if !list.Unmet || !slices.Equal(list.Repair, []api.Update{api.Update(needed)}) || list.Unknown != "" || len(list.Pending) > 0 {
		t.Errorf("%+v", list)
	}
	if _, err := s.request(api.UpdatesInstall{ID: updateA, Listed: list.Repair}); err != nil || len(s.finishes) != 1 || !slices.Equal(s.finishes[0], []apt.Update{needed}) || len(s.upgraded) > 0 {
		t.Errorf("%v, allowed %+v", err, s.finishes)
	}
}

// A repair is never refused because of the number of installations.
func TestARepairHasNoLimit(t *testing.T) {
	s := newUpdates(t)
	for i := range maxInstallations {
		if _, err := s.install(fmt.Sprintf("%s%d", updateA, i)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.install(updateB)
	wantErr(t, err, rpc.CodeConflict) // there is nothing to repair
	s.unfinished = []string{"broken"}
	if _, err := s.install(updateB); err != nil {
		t.Error(err)
	}
	s.unmet = true
	if _, err := s.install(updateB + "2"); err != nil {
		t.Error(err)
	}
}

// Editors change a file in place, which leaves the time of its directory as it is, and somebody can
// give a file any time that he likes.
func TestAChangedFileOfAptCounts(t *testing.T) {
	s := newUpdates(t)
	files := []string{"/etc/apt/preferences.d/mine", "/etc/apt/sources.list.d/mine.list", "/etc/apt/apt.conf.d/99mine", "/etc/apt/preferences", "/etc/apt/apt.conf"}
	at := time.Unix(1700000000, 0)
	for _, path := range files {
		s.write(path, "one")
		if err := os.Chtimes(s.at(path), at, at); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1100 * time.Millisecond) // see sshd.Changed, which knows only seconds
	s.list()
	for i, path := range files {
		dir := filepath.Dir(s.at(path))
		before, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		s.write(path, "two")
		if err := os.Chtimes(s.at(path), at, at); err != nil {
			t.Fatal(err)
		}
		if after, err := os.Stat(dir); err != nil || !after.ModTime().Equal(before.ModTime()) {
			t.Fatalf("the directory of %s has changed: %v", path, err)
		}
		s.list()
		if s.list(); s.asked != i+2 {
			t.Errorf("%s: asked %d times", path, s.asked)
		}
	}
}

// Whoever looks for updates and finds nothing new must not have the next page wait for apt.
func TestTheSameListsAgainAreNoChange(t *testing.T) {
	s := newUpdates(t)
	at := time.Unix(1700000000, 0)
	list := func(text string, at time.Time) {
		t.Helper()
		s.write(aptLists+"/partial/x_Packages", text)
		if err := errors.Join(os.Chtimes(s.at(aptLists+"/partial/x_Packages"), at, at), os.Rename(s.at(aptLists+"/partial/x_Packages"), s.at(aptLists+"/x_Packages"))); err != nil {
			t.Fatal(err)
		}
	}
	list("one", at)
	s.list()
	time.Sleep(1100 * time.Millisecond)
	list("one", at)
	if s.list(); s.asked != 1 {
		t.Errorf("asked %d times", s.asked)
	}
	list("two", at.Add(time.Hour))
	if s.list(); s.asked != 2 {
		t.Errorf("asked %d times after a change", s.asked)
	}
}

// The agent and an installation, which is another process, remember things in the same file.
func TestNothingThatIsRememberedAboutUpdatesIsLost(t *testing.T) {
	s := newUpdates(t)
	refresh := s.packages.refresh
	s.packages.refresh = func(ctx context.Context, r sysrun.Runner, repos []apt.Repo) ([]apt.Problem, error) {
		if err := s.changeUpdates(func(record *updatesRecord) {
			record.Security = map[string]time.Time{"libc6": time.Unix(1, 0)}
			record.OldKeys = map[string]apt.Key{"nginx": {Problem: "x"}}
		}); err != nil {
			t.Error(err)
		}
		return refresh(ctx, r, repos)
	}
	if err := s.refreshUpdates(t.Context(), apt.Upstream); err != nil {
		t.Fatal(err)
	}
	if record, err := s.loadUpdates(); err != nil || record.Tried.IsZero() || len(record.Security) != 1 || len(record.OldKeys) != 1 {
		t.Errorf("%+v, %v", record, err)
	}
}

func TestUpdatesThatAreHeldBack(t *testing.T) {
	s := newUpdates(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	first := now
	s.now = func() time.Time { return now }
	s.pending.Kept = []string{"sudo"}
	since := func() time.Time {
		t.Helper()
		if err := s.tendUpdates(t.Context()); err != nil {
			t.Fatal(err)
		}
		return s.list().KeptSince
	}
	if got := since(); !got.IsZero() {
		t.Errorf("at once: %s", got)
	}
	now = now.Add(api.OverdueAfter + time.Hour)
	if got := since(); !got.Equal(first) {
		t.Errorf("after three days: %s", got)
	}
	// Nothing is wrong with one that somebody holds on purpose.
	s.pending.Held = []string{"sudo"}
	s.write(dpkgStatus, "apt-mark hold sudo")
	if got := since(); !got.IsZero() || !slices.Equal(s.list().Held, []string{"sudo"}) {
		t.Errorf("held on purpose: %s", got)
	}
}

// Apt says nothing about updates then, which does not mean that there are none.
func TestNothingIsLeftOnlyIfThatIsKnown(t *testing.T) {
	s := newUpdates(t)
	s.packages.pending = func(context.Context, sysrun.Runner, []apt.Repo) (apt.Pending, error) {
		return apt.Pending{Unmet: true}, nil
	}
	said, err := s.install(updateA, "nginx")
	if wantError(t, err, rpc.CodeFailed, "do not go together any more"); slices.Contains(said, "Nothing is left to install") {
		t.Errorf("said %q", said)
	}
	s.packages.pending = func(context.Context, sysrun.Runner, []apt.Repo) (apt.Pending, error) {
		return apt.Pending{RepairProblem: "apt would remove own-tool"}, nil
	}
	s.unfinished = []string{"broken"}
	s.write(dpkgStatus, "broken")
	if list := s.list(); list.RepairProblem != "apt would remove own-tool" {
		t.Errorf("%+v", list)
	}
}
