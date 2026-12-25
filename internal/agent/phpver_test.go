package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func phpVersion(t *testing.T, s string) api.PHPRef {
	t.Helper()
	v, err := ident.ParsePHPVersion(s)
	if err != nil {
		t.Fatal(err)
	}
	return api.PHPRef{Version: v}
}

// packages records what the agent asks of package apt, among the calls of the
// server.
type packages struct {
	did        []string
	fail       error
	broken     []string // packages that are only half installed
	unmet      bool     // versions of packages do not go together
	unfinished error    // why that cannot be put right
}

func fakePackages(s *server) *packages {
	f := &packages{}
	s.ensureRepo = func(_ context.Context, _ apt.Runner, repo apt.Repo, _ rpc.Progress) error {
		f.did = append(f.did, "repository "+repo.Name)
		return nil
	}
	s.install = func(_ context.Context, _ apt.Runner, p rpc.Progress, pkgs ...string) error {
		// The stock service must not get a chance to start.
		f.did = append(f.did, s.lines()...)
		f.did = append(f.did, "install "+strings.Join(pkgs, " "))
		p("Setting up " + pkgs[0])
		return f.fail
	}
	s.installMinimal = func(_ context.Context, _ apt.Runner, _ rpc.Progress, pkgs ...string) error {
		f.did = append(f.did, "install alone "+strings.Join(pkgs, " "))
		return f.fail
	}
	s.packages.unfinished = func(context.Context, sysrun.Runner) ([]string, error) { return f.broken, nil }
	s.packages.unmet = func(context.Context, sysrun.Runner) (bool, error) { return f.unmet, nil }
	s.packages.finish = func(_ context.Context, _ apt.Runner, _ rpc.Progress, listed []apt.Update) error {
		if len(listed) > 0 {
			s.t.Errorf("nobody has chosen %v", listed)
		}
		f.did = append(f.did, "finish")
		if f.unfinished == nil {
			f.unmet = false
		}
		return f.unfinished
	}
	s.removePackages = func(_ context.Context, _ apt.Runner, _ rpc.Progress, pkgs ...string) error {
		f.did = append(f.did, "remove "+strings.Join(pkgs, " "))
		return f.fail
	}
	return f
}

func wantError(t *testing.T, err error, code, reason string) {
	t.Helper()
	var reported *rpc.Error
	if !errors.As(err, &reported) || reported.Code != code || !strings.Contains(reported.Message, reason) {
		t.Errorf("error %v, want %s with %q", err, code, reason)
	}
}

func TestInstallPHP(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	var progress []string
	if _, err := s.installPHP(t.Context(), phpVersion(t, "8.2"), func(m string) { progress = append(progress, m) }); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"repository sury",
		"/usr/bin/systemctl mask php8.2-fpm.service",
		"install " + strings.Join(apt.PHPPackages(phpVersion(t, "8.2").Version), " "),
	}
	if !slices.Equal(f.did, want) {
		t.Errorf("%q, want %q", f.did, want)
	}
	if len(progress) < 3 || !slices.Contains(progress, "Setting up php8.2-fpm") {
		t.Errorf("progress = %q", progress)
	}

	// A stock service that runs is stopped too.
	s.reset()
	f.did = nil
	if _, err := s.installPHP(t.Context(), phpVersion(t, "8.3"), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.did, "/usr/bin/systemctl mask --now php8.3-fpm.service") {
		t.Errorf("%q", f.did)
	}

	f.fail = &sysrun.ExitError{Cmd: "/usr/bin/apt-get", Code: 100, Stderr: "E: Unable to locate package php8.6-fpm\n"}
	_, err := s.installPHP(t.Context(), phpVersion(t, "8.6"), func(string) {})
	wantError(t, err, rpc.CodeFailed, "cannot install PHP 8.6: E: Unable to locate package php8.6-fpm")
}

func TestRemovePHP(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	first, second := phpSite(t, "b.test"), phpSite(t, "a.test")
	second.Enabled = false // it will need the version once it is enabled
	s.apply(first)
	s.apply(second)
	s.apply(staticSite(t, "static.test"))

	s.reset()
	_, err := s.removePHP(t.Context(), phpVersion(t, "8.3"), func(string) {})
	wantError(t, err, rpc.CodeConflict, "PHP 8.3 is used by a.test, b.test")
	if len(f.did) != 0 || len(s.Calls()) != 0 {
		t.Errorf("something was done: %v %v", f.did, s.lines())
	}

	// An interrupted change to another version has recorded that one, but the
	// service of the site still runs the old one.
	record := s.read(specPath(first.Domain))
	s.write(specPath(first.Domain), strings.Replace(record, `"8.3"`, `"8.5"`, 1))
	if err := s.delete(second); err != nil {
		t.Fatal(err)
	}
	_, err = s.removePHP(t.Context(), phpVersion(t, "8.3"), func(string) {})
	wantError(t, err, rpc.CodeConflict, "used by b.test")
	_, err = s.removePHP(t.Context(), phpVersion(t, "8.5"), func(string) {})
	wantError(t, err, rpc.CodeConflict, "used by b.test")
	s.write(specPath(first.Domain), record)

	before := s.snapshot()
	var progress []string
	if _, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), func(m string) { progress = append(progress, m) }); err != nil {
		t.Fatal(err)
	}
	want := "remove " + strings.Join(apt.PHPPackages(phpVersion(t, "8.5").Version), " ") + " php8.5-common"
	if !slices.Equal(f.did, []string{want}) || len(progress) == 0 {
		t.Errorf("%q, progress %q", f.did, progress)
	}
	for path, content := range s.snapshot() {
		if before[path] != content {
			t.Errorf("%s changed", path)
		}
	}
	if len(before) != len(s.snapshot()) {
		t.Error("files were removed")
	}

	// The agent was killed after it had written both files of the change to 8.3, but
	// before it restarted the service, which goes on with what it has loaded.
	f.did = nil
	unit := fpmUnit(first.User.String()) + ".service"
	s.process(unit, 77, "r-xp /usr/sbin/php-fpm8.5")
	_, err = s.removePHP(t.Context(), phpVersion(t, "8.5"), func(string) {})
	wantError(t, err, rpc.CodeConflict, "PHP 8.5 still runs for b.test")
	if got := listSites(strings.Split(strings.Repeat("x,", 21)+"x", ",")); !strings.HasSuffix(got, "x, 2 more") || strings.Count(got, "x") != listedSites {
		t.Errorf("a long list: %s", got)
	}
	s.fail["systemctl show"] = "no answer"
	_, err = s.removePHP(t.Context(), phpVersion(t, "8.5"), func(string) {})
	wantError(t, err, rpc.CodeFailed, "cannot find out which sites run PHP 8.5")
	delete(s.fail, "systemctl show")
	if len(f.did) > 0 {
		t.Errorf("did %q", f.did)
	}
	s.pids[unit] = 0

	f.fail = errors.New("broken")
	_, err = s.removePHP(t.Context(), phpVersion(t, "8.5"), func(string) {})
	wantError(t, err, rpc.CodeFailed, "cannot remove PHP 8.5")

	// Nobody knows what uses a version if a record cannot be read.
	f.did = nil
	s.write(specDir+"/broken.json", "{")
	if _, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), func(string) {}); err == nil || len(f.did) != 0 {
		t.Errorf("%v %v", err, f.did)
	}
}

func TestUploadSizeChangesTheVhost(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	if got := s.read(vhostPath(spec.Domain)); !strings.Contains(got, "client_max_body_size 65m;") {
		t.Errorf("vhost:\n%s", got)
	}
	spec.PHP.UploadMB = 512
	s.reset()
	s.apply(spec)
	if got := s.read(vhostPath(spec.Domain)); !strings.Contains(got, "client_max_body_size 513m;") {
		t.Errorf("vhost:\n%s", got)
	}
	if !slices.Contains(s.lines(), "/usr/bin/systemctl reload-or-restart nginx.service") {
		t.Errorf("nginx was not reloaded: %v", s.lines())
	}
}

func TestServerStatusTellsTheMemory(t *testing.T) {
	s := newServer(t)
	s.Handle = func(sysruntest.Call) (sysrun.Result, error) {
		return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\npasswordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\n"}, nil
	}
	s.write("/proc/meminfo", "MemTotal:        2014208 kB\nMemFree:          100000 kB\n")
	got, err := s.serverStatus(t.Context(), struct{}{}, nil)
	if err != nil || got.MemoryMB != 1967 {
		t.Errorf("%+v, %v", got, err)
	}
	if err := os.Remove(s.at("/proc/meminfo")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.serverStatus(t.Context(), struct{}{}, nil); err != nil || got.MemoryMB != 0 {
		t.Errorf("without meminfo: %+v, %v", got, err)
	}
}

// dpkgStates prints every package of a version as installed, except for those
// given another state.
func dpkgStates(t *testing.T, version string, other map[string]string) string {
	var out strings.Builder
	for _, name := range append(apt.PHPPackages(phpVersion(t, version).Version), "php"+version+"-common") {
		state := "installed"
		if s, ok := other[name]; ok {
			state = s
		}
		out.WriteString(state + " " + name + "\n")
	}
	return out.String()
}

func TestBrokenPHPVersions(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	f.broken = []string{"php8.5-common", "php8.5-fpm"}
	s.dpkg = dpkgStates(t, "8.3", nil) +
		dpkgStates(t, "8.4", map[string]string{"php8.4-gd": "config-files"}) +
		dpkgStates(t, "8.5", map[string]string{"php8.5-common": "half-configured", "php8.5-fpm": "unpacked"}) +
		"installed php8.4-imagick\n" + // by the owner
		// Removed, only the configuration is left.
		"config-files php8.1-fpm\nnot-installed php8.1-cli\nconfig-files php8.1-common\n"
	list, err := s.listPHP(t.Context(), struct{}{}, nil)
	if err != nil || fmt.Sprint(list.Broken) != "[8.4 8.5]" {
		t.Errorf("%v, %v", list.Broken, err)
	}
	if got := strings.Join(list.Extensions["8.3"], " "); got != "bcmath curl gd intl mbstring mysql redis sqlite3 xml zip" {
		t.Errorf("extensions of 8.3: %s", got)
	}
	if got := list.Extensions["8.4"]; slices.Contains(got, "gd") || !slices.Contains(got, "imagick") || len(list.Extensions["8.1"]) > 0 {
		t.Errorf("extensions: %v", list.Extensions)
	}

	if _, err := s.installPHP(t.Context(), phpVersion(t, "8.5"), func(string) {}); err != nil {
		t.Fatal(err)
	}
	repair := slices.Index(f.did, "finish")
	install := slices.IndexFunc(f.did, func(l string) bool { return strings.HasPrefix(l, "install ") })
	if repair < 0 || install < repair {
		t.Errorf("%q", f.did)
	}
}

// An installation of something else was cut off, and apt refuses everything until that is finished.
func TestPHPAfterAnInstallationThatWasCutOff(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	f.unmet = true
	if _, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), quiet); err == nil || !strings.Contains(err.Error(), "Finish the installation") || len(f.did) > 0 {
		t.Errorf("remove: %v, %q", err, f.did)
	}
	f.unfinished = &apt.MoreNeededError{Updates: []apt.Update{{Name: "nginx", From: "1.31", To: "1.32"}}}
	if _, err := s.installPHP(t.Context(), phpVersion(t, "8.5"), quiet); err == nil || !strings.Contains(err.Error(), "nginx") || !strings.Contains(err.Error(), "The page Server lists them") || slices.ContainsFunc(f.did, func(l string) bool { return strings.HasPrefix(l, "install") }) {
		t.Errorf("updates that nobody has chosen: %v, %q", err, f.did)
	}
	// A backup has begun after the look at the packages.
	f.unfinished = fmt.Errorf("finish: %w", mariaDBNeeded{"a backup is running"})
	_, err := s.installPHP(t.Context(), phpVersion(t, "8.5"), quiet)
	wantError(t, err, rpc.CodeConflict, "PHP 8.5 was not repaired completely, because MariaDB is needed right now: a backup is running")
	f.unfinished, f.did = nil, nil
	if _, err := s.installPHP(t.Context(), phpVersion(t, "8.5"), quiet); err != nil || slices.Index(f.did, "finish") < 0 {
		t.Errorf("%v, %q", err, f.did)
	}
}

// The script of a package that never ends must not hold up everything behind it.
func TestAnInstallationThatHangsIsNotWaitedFor(t *testing.T) {
	s := newServer(t)
	synctest.Test(t, func(t *testing.T) {
		var said []string
		p := func(line string) { said = append(said, line) }
		release, over := make(chan struct{}), false
		began := time.Now()
		err := s.whileItSays(time.Hour, "The installation", p, func(p rpc.Progress) error {
			for range 3 {
				time.Sleep(50 * time.Minute)
				p("still at work")
			}
			<-release
			p("nobody hears this")
			over = true
			return nil
		})
		var reported *rpc.Error
		if !errors.As(err, &reported) || !strings.Contains(reported.Message, "has said nothing for 60 minutes. It goes on") || len(said) != 3 {
			t.Errorf("%v, said %q", err, said)
		}
		if d := time.Since(began); d != 210*time.Minute {
			t.Errorf("after %s", d)
		}
		close(release)
		synctest.Wait()
		if !over || len(said) != 3 {
			t.Errorf("it was ended, or somebody listened: %v %q", over, said)
		}
		if err := s.whileItSays(time.Hour, "x", p, func(rpc.Progress) error { panic("oh") }); err == nil || !strings.Contains(err.Error(), "oh") {
			t.Errorf("a panic: %v", err)
		}
	})
}

// apt finishes what is half installed whatever it is asked for, and MariaDB is restarted by that.
func TestPHPDoesNotRestartMariaDBDuringABackup(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	f.broken = []string{"mariadb-server", "x"}
	release, err := s.acquire(t.Context(), runLock)
	if err != nil {
		t.Fatal(err)
	}
	version := phpVersion(t, "8.5")
	touched := func() bool {
		return slices.ContainsFunc(f.did, func(l string) bool { return strings.HasPrefix(l, "install ") || strings.HasPrefix(l, "remove ") })
	}
	for name, do := range map[string]func(context.Context, api.PHPRef, rpc.Progress) (struct{}, error){"install": s.installPHP, "remove": s.removePHP} {
		if _, err := do(t.Context(), version, quiet); err == nil || !strings.Contains(err.Error(), "a backup is running") || !strings.Contains(err.Error(), "Finish the installation") || touched() {
			t.Errorf("%s: %v, %q", name, err, f.did)
		}
	}
	release()
	if _, err := s.installPHP(t.Context(), version, quiet); err != nil || !touched() {
		t.Errorf("without a backup: %v, %q", err, f.did)
	}
	// And none begins meanwhile.
	asked := 0
	install, remove := s.install, s.removePackages
	apts := func(ctx context.Context, r sysrun.Runner, what string) error {
		s.before = func(line string) {
			if line == "/usr/bin/apt-get "+what {
				asked++
				s.notUsable("during the " + what)
			}
		}
		defer func() { s.before = nil }()
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{what}})
		s.free() // while apt waits for another package manager
		return err
	}
	s.install = func(ctx context.Context, r apt.Runner, p rpc.Progress, pkgs ...string) error {
		return errors.Join(apts(ctx, r, "install"), install(ctx, r, p, pkgs...))
	}
	s.removePackages = func(ctx context.Context, r apt.Runner, p rpc.Progress, pkgs ...string) error {
		return errors.Join(apts(ctx, r, "remove"), remove(ctx, r, p, pkgs...))
	}
	_, installing := s.installPHP(t.Context(), version, quiet)
	_, removing := s.removePHP(t.Context(), version, quiet)
	if installing != nil || removing != nil || asked != 2 {
		t.Errorf("%v, %v, asked %d times", installing, removing, asked)
	}
	if after, err := s.useMariaDB(t.Context(), time.Second); err != nil {
		t.Errorf("afterwards: %v", err)
	} else {
		after()
	}
	// One begins between the look and the work of apt.
	s.install = func(ctx context.Context, r apt.Runner, _ rpc.Progress, _ ...string) error {
		release, err := s.useMariaDB(t.Context(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		_, err = r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install"}})
		return fmt.Errorf("install: %w", err)
	}
	if _, err := s.installPHP(t.Context(), version, quiet); err == nil || !strings.Contains(err.Error(), "MariaDB is needed right now") {
		t.Errorf("a backup that began meanwhile: %v", err)
	}
	// Nothing of MariaDB is half installed, so nobody has to wait.
	f.broken = []string{"x"}
	s.install = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
		release, err := s.useMariaDB(t.Context(), time.Millisecond)
		if err == nil {
			release()
		}
		return err
	}
	if _, err := s.installPHP(t.Context(), version, quiet); err != nil {
		t.Errorf("a backup waits for nothing: %v", err)
	}
}

// What nobody has confirmed is not installed. The way to confirm it is on the page Server.
func TestPHPThatNeedsMoreLeadsToThePageServer(t *testing.T) {
	more := &apt.MoreNeededError{Updates: []apt.Update{{Name: "php-common", From: "95", To: "96"}}}
	for name, prepare := range map[string]func(f *packages){
		"to finish what was cut off": func(f *packages) { f.unmet, f.unfinished = true, more },
		"for the installation":       func(f *packages) { f.fail = fmt.Errorf("install php8.5-fpm: %w", more) },
	} {
		s := newServer(t)
		prepare(fakePackages(s))
		if _, err := s.installPHP(t.Context(), phpVersion(t, "8.5"), quiet); err == nil || !strings.Contains(err.Error(), "php-common 96") || !strings.Contains(err.Error(), "page Server") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The removal gives the lock of the sites back after a while, but goes on.
func TestAVersionThatIsBeingRemovedIsGivenToNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		s.running[nginxService] = true
		fakePackages(s)
		hold := make(chan struct{})
		s.removePackages = func(context.Context, apt.Runner, rpc.Progress, ...string) error { <-hold; return nil }
		version := phpVersion(t, "8.5")
		if _, err := s.removePHP(t.Context(), version, quiet); err == nil || !strings.Contains(err.Error(), "It goes on") {
			t.Fatalf("%v", err)
		}
		spec := phpSite(t, "a.test")
		spec.PHP.Version = version.Version
		if _, err := s.applyCertified(t.Context(), spec, quiet); err == nil || !strings.Contains(err.Error(), "PHP 8.5 is being removed") {
			t.Errorf("a site with that version: %v", err)
		}
		// A restore is another process, which cannot ask this one.
		another := New(s.Fake)
		another.root = s.root
		if err := another.checkInstalled(version.Version); err == nil || !strings.Contains(err.Error(), "PHP 8.5 is being removed") {
			t.Errorf("in another process: %v", err)
		}
		other := phpSite(t, "b.test")
		s.apply(other)
		// Nor does the agent end, because nobody would read what dpkg writes.
		ended := false
		go func() { s.WaitForPackages(nil); ended = true }()
		if synctest.Wait(); ended {
			t.Error("the agent ends in the middle of it")
		}
		close(hold)
		time.Sleep(time.Second)
		if synctest.Wait(); !ended {
			t.Error("the agent does not end")
		}
		s.apply(spec) // its program is still there in this test
	})
}

// The deletion of a large site has the lock for longer than a command of root would wait.
func TestAnOperationWaitsForALongOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		release, err := s.acquire(t.Context(), changeLock)
		if err != nil {
			t.Fatal(err)
		}
		go func(release func()) {
			time.Sleep(20 * time.Minute)
			release()
		}(release)
		var said []string
		if _, err := s.applyCertified(t.Context(), staticSite(t, "a.test"), func(m string) { said = append(said, m) }); err != nil {
			t.Fatal(err)
		}
		if len(said) == 0 || said[0] != "Waiting until something else that changes this server has ended" {
			t.Errorf("said %q", said)
		}
		// Whoever has left does not get it later.
		if release, err = s.acquire(t.Context(), changeLock); err != nil {
			t.Fatal(err)
		}
		defer release()
		client, leave := context.WithTimeout(t.Context(), time.Minute)
		defer leave()
		_, err = s.applyCertified(rpc.Attached(t.Context(), client), staticSite(t, "b.test"), quiet)
		wantErr(t, err, rpc.CodeNotStarted)
		if ok, _ := s.exists(vhostPath(domain(t, "b.test"))); ok {
			t.Error("done for a client that has left")
		}
	})
}

// Only a lock that somebody has says that a version is being removed.
func TestARemovalSaysWhatIsWrong(t *testing.T) {
	s := newServer(t)
	fakePackages(s)
	version := phpVersion(t, "8.5")
	if err := os.MkdirAll(s.at(removalLock(version.Version)), 0o700); err != nil { // so it cannot be opened
		t.Fatal(err)
	}
	if _, err := s.removePHP(t.Context(), version, quiet); err == nil || strings.Contains(err.Error(), "is being removed already") {
		t.Errorf("%v", err)
	}
}

// Apt would install something else in the place of PHP, which nobody has asked for.
func TestPHPIsNotReplacedByItsRemoval(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	f.fail = fmt.Errorf("remove php8.5-common: %w", &apt.MoreNeededError{Updates: []apt.Update{{Name: "libapache2-mod-php8.4", To: "8.4.1"}}})
	_, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), quiet)
	wantError(t, err, rpc.CodeConflict, "libapache2-mod-php8.4 8.4.1")
	wantError(t, err, rpc.CodeConflict, "sudo apt-get -s remove php8.5-common")
}

// Dpkg can have done some of it before something needs MariaDB, and advice about updates helps
// nobody who installs PHP.
func TestWhatIsSaidIfMariaDBIsNeeded(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	f.broken = []string{"mariadb-server"}
	s.install = func(ctx context.Context, r apt.Runner, _ rpc.Progress, _ ...string) error {
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/dpkg", Args: []string{"--configure", "-a"}})
		release, needed := s.useMariaDB(ctx, time.Second)
		if err != nil || needed != nil {
			t.Fatal(err, needed)
		}
		defer release()
		_, err = r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/apt-get", Args: []string{"install"}})
		return fmt.Errorf("install: %w", err)
	}
	_, begun := s.installPHP(t.Context(), phpVersion(t, "8.5"), quiet)
	wantError(t, begun, rpc.CodeConflict, "PHP 8.5 was not installed completely")
	release, err := s.useMariaDB(t.Context(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, install := s.installPHP(t.Context(), phpVersion(t, "8.5"), quiet)
	_, remove := s.removePHP(t.Context(), phpVersion(t, "8.5"), quiet)
	_, setup := s.runnerForPackages(t.Context())
	for name, err := range map[string]error{"in the middle": begun, "installation": install, "removal": remove, "setup": setup} {
		if err == nil || !strings.Contains(err.Error(), "MariaDB is needed right now") || strings.Contains(err.Error(), "Nothing was installed") || strings.Contains(err.Error(), "install the others alone") || name == "setup" && strings.Contains(err.Error(), "page Server") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// More would go than the simulation has said.
func TestTheRemovalOfPHPSaysWhatElseWouldGo(t *testing.T) {
	s := newServer(t)
	f := fakePackages(s)
	f.fail = fmt.Errorf("remove php8.5-common: %w", &apt.MoreRemovedError{Names: []string{"own-tool"}})
	_, err := s.removePHP(t.Context(), phpVersion(t, "8.5"), quiet)
	wantError(t, err, rpc.CodeConflict, "PHP 8.5 was not removed, because apt would also remove this, which the job has not named: own-tool")
}
