package apt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	waiting = "Waiting for another package operation to finish"
	locked  = "E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 42 (unattended-upgr)\n" +
		"E: Unable to acquire the dpkg frontend lock (/var/lib/dpkg/lock-frontend), is another process using it?\n"
)

type messages []string

func (m *messages) add(s string) { *m = append(*m, s) }

// step names the kind of an apt-get call.
func step(args []string) string {
	switch {
	case slices.Contains(args, "indextargets"):
		return "indextargets"
	case slices.Contains(args, "update"):
		return "update"
	case slices.Contains(args, "--download-only"):
		return "download"
	case args[0] == "-s":
		return "plan"
	}
	return "install"
}

func (s *system) steps() []string {
	var steps []string
	for _, c := range s.calls(aptGet) {
		steps = append(steps, step(c.Args))
	}
	return steps
}

func TestInstall(t *testing.T) {
	s := newSystem(t)
	s.installed = []string{"nginx"}
	s.apt = func(args []string) (sysrun.Result, error) {
		if step(args) != "install" {
			return sysrun.Result{Stdout: "Get:1 http://deb.debian.org trixie InRelease\n"}, nil
		}
		return sysrun.Result{Stdout: "Reading package lists...\nNeed to get 0 B/30.5 MB of archives.\nUnpacking php8.4-fpm (8.4.1) ...\n" +
			"Selecting previously unselected package x.\nSetting up php8.4-fpm (8.4.1) ...\n"}, nil
	}
	var got messages
	if err := Install(t.Context(), s.fake, got.add, "nginx", "php8.4-fpm"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"update", "download", "plan", "install"}; !slices.Equal(s.steps(), want) {
		t.Fatalf("steps = %v, want %v", s.steps(), want)
	}
	c := s.calls(aptGet)[3]
	for _, arg := range []string{"-y", "--no-upgrade", "--no-remove", "Dpkg::Options::=--force-confold", "DPkg::Lock::Timeout=0", "APT::Cmd::Pattern-Only=true"} {
		if !slices.Contains(c.Args, arg) {
			t.Errorf("apt-get %v lacks %s", c.Args, arg)
		}
	}
	// nginx is installed already: naming it could upgrade and restart it.
	for _, c := range s.calls(aptGet)[1:] {
		if tail := c.Args[len(c.Args)-2:]; !slices.Equal(tail, []string{"--", "php8.4-fpm"}) || slices.Contains(c.Args, "nginx") {
			t.Errorf("apt-get %v does not end in -- and the missing name", c.Args)
		}
	}
	if !slices.Contains(c.Env, "DEBIAN_FRONTEND=noninteractive") {
		t.Errorf("env = %v", c.Env)
	}
	want := []string{"Updating package lists", "Downloading packages", "Installing php8.4-fpm",
		"Unpacking php8.4-fpm (8.4.1) ...", "Setting up php8.4-fpm (8.4.1) ..."}
	if !slices.Equal([]string(got), want) {
		t.Errorf("progress = %q, want %q", got, want)
	}
}

// Nobody can confirm what a package needs besides, but the job says what it changes, and apt does
// just that, whatever it finds in the end.
func TestInstallDoesWhatItSays(t *testing.T) {
	want := Update{Name: "php8.5-fpm", To: "8.5.1"}
	library := Update{Name: "libpcre2-8-0", From: "10.42", To: "10.46"}
	for name, tt := range map[string]struct {
		plans, runs []Update // the update that comes with each attempt, if it has a name
		tries       int
		says        string
		refused     bool
	}{
		"alone":              {[]Update{{}}, []Update{{}}, 1, "", false},
		"with a new package": {[]Update{{Name: "php-common", To: "96"}}, []Update{{Name: "php-common", To: "96"}}, 1, "Also installing, because they need it: php-common 96", false},
		"with a library":     {[]Update{library}, []Update{library}, 1, "Also updating what is there, because they need it: libpcre2-8-0 from 10.42 to 10.46", false},
		"the lists change":   {[]Update{{}, library}, []Update{library, library}, 2, "The lists of packages have changed, so apt plans again\nInstalling php8.5-fpm\nAlso updating what is there, because they need it: libpcre2-8-0 from 10.42 to 10.46", false},
		"they always change": {[]Update{{}, {}, {}}, []Update{library, library, library}, 3, "", true},
	} {
		s := newSystem(t)
		plans, runs := 0, 0
		with := func(more Update) []Update {
			if more.Name == "" {
				return []Update{want}
			}
			return []Update{want, more}
		}
		s.apt = func(args []string) (sysrun.Result, error) {
			switch step(args) {
			case "plan":
				var out strings.Builder
				for _, u := range with(tt.plans[plans]) {
					from := ""
					if u.From != "" {
						from = "[" + u.From + "] "
					}
					fmt.Fprintf(&out, "Inst %s %s(%s x [arm64])\n", u.Name, from, u.To)
				}
				plans++
				return answer(out.String())
			case "install":
				err := hooked(t, args, with(tt.runs[runs]))
				if runs++; err != nil {
					return exit(100, "E: Failure running script")
				}
			}
			return sysrun.Result{}, nil
		}
		var got messages
		err := Install(t.Context(), s.fake, got.add, "php8.5-fpm")
		if _, more := errors.AsType[*MoreNeededError](err); more != tt.refused || err != nil && !tt.refused || runs != tt.tries {
			t.Errorf("%s: %v after %d attempts", name, err, runs)
		}
		if text := strings.Join(got, "\n"); !strings.Contains(text, tt.says) || tt.says == "" && strings.Contains(text, "Also ") {
			t.Errorf("%s: said %q", name, got)
		}
	}
}

// The Debian package of ufw breaks iptables-persistent, so apt would remove the firewall
// of the owner.
func TestInstallRemovesNothing(t *testing.T) {
	s := newSystem(t)
	s.apt = func(args []string) (sysrun.Result, error) {
		if step(args) == "update" {
			return sysrun.Result{}, nil
		}
		return sysrun.Result{Stdout: "Reading package lists...\nThe following additional packages will be installed:\n  iptables\n" +
				"The following packages will be REMOVED:\n  iptables-persistent\n  netfilter-persistent\nThe following NEW packages will be installed:\n  ufw\n", Stderr: "E: Packages need to be removed but remove is disabled.\n"},
			&sysrun.ExitError{Code: 100, Stderr: "E: Packages need to be removed but remove is disabled.\n"}
	}
	err := Install(t.Context(), s.fake, nil, "ufw")
	if err == nil || !strings.Contains(err.Error(), "apt would remove iptables-persistent, netfilter-persistent, which") {
		t.Errorf("%v", err)
	}
	if want := []string{"update", "download"}; !slices.Equal(s.steps(), want) {
		t.Errorf("steps %v, want %v", s.steps(), want)
	}
}

// Only Remove may remove packages. apt-get would otherwise do that to install others, and
// "-y" agrees. Every call in the repository has to be known here.
func TestOnlyRemoveCanRemovePackages(t *testing.T) {
	const guard = "--no-remove"
	some := []string{"php8.4-fpm", "php8.4-cli"}
	for name, change := range map[string]func(context.Context, Runner, rpc.Progress, ...string) error{
		"Install": Install, "InstallMinimal": InstallMinimal, "Remove": Remove,
	} {
		s := newSystem(t)
		s.installed = []string{"php8.4-cli"}
		if name == "Remove" {
			s.installed = some
		}
		interrupted := false
		s.apt = func(args []string) (sysrun.Result, error) {
			if !slices.Contains(args, "update") && args[0] != "-s" && !interrupted { // the second attempt counts as well
				interrupted = true
				return exit(100, "E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem.\n")
			}
			return sysrun.Result{}, nil
		}
		if err := change(t.Context(), s.fake, nil, some...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		calls := 0
		for _, c := range s.calls(aptGet) {
			if slices.Contains(c.Args, "update") {
				continue
			}
			calls++
			if slices.Contains(c.Args, guard) != (name != "Remove") {
				t.Errorf("%s: apt-get %q", name, c.Args)
			}
		}
		if calls == 0 {
			t.Errorf("%s has not called apt-get", name)
		}
	}

	// Nobody else calls apt-get, except to ask it, and neither do scripts without the guard.
	call := regexp.MustCompile(`(?:\baptGet\(|"/usr/bin/(?:apt|apt-get|aptitude)"|\baptGet\b.*Args:).*`)
	install := regexp.MustCompile(`^\s*(?:run_apt|apt-get|apt)\s.*\b(?:install|upgrade|full-upgrade|dist-upgrade|remove|purge|autoremove)\b`)
	found := 0
	for _, dir := range []string{"cmd", "internal", "packaging", "scripts", "install.sh"} {
		err := filepath.WalkDir(filepath.Join("../..", dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || strings.HasSuffix(path, "_test.go") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			inside := filepath.Dir(path) == "../../internal/apt"
			for line := range strings.Lines(string(data)) {
				switch {
				case strings.HasSuffix(path, ".go"):
					if m := call.FindString(line); m != "" && !inside && !strings.Contains(m, `"indextargets"`) {
						t.Errorf("%s calls apt-get past this package: %s", path, line)
					}
				case install.MatchString(line):
					// What build-repo.sh downloads is for a container that is thrown away.
					if found++; !strings.Contains(line, guard) && !strings.Contains(line, "--download-only") {
						t.Errorf("%s has no %s: %s", path, guard, line)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	}
	if found < 2 {
		t.Errorf("%d calls in scripts, so this test does not find them", found)
	}
}

func TestInstallMinimal(t *testing.T) {
	for name, minimal := range map[string]bool{"Install": false, "InstallMinimal": true} {
		s := newSystem(t)
		install := Install
		if minimal {
			install = InstallMinimal
		}
		if err := install(t.Context(), s.fake, nil, "cron"); err != nil {
			t.Fatal(err)
		}
		for _, c := range s.calls(aptGet)[1:] {
			if slices.Contains(c.Args, "--no-install-recommends") != minimal {
				t.Errorf("%s: apt-get %v", name, c.Args)
			}
		}
	}
}

func TestInstallDoesNothingWhenInstalled(t *testing.T) {
	s := newSystem(t)
	s.installed = []string{"nginx", "mariadb-server"}
	var got messages
	if err := Install(t.Context(), s.fake, got.add, "nginx", "mariadb-server"); err != nil {
		t.Fatal(err)
	}
	if err := Install(t.Context(), s.fake, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.calls(aptGet)) != 0 || len(got) != 0 {
		t.Errorf("apt-get ran %v, progress %q", s.steps(), got)
	}
}

func TestInstallRejectsNames(t *testing.T) {
	for _, name := range []string{"", "a", "-y", "--purge", "Nginx", "nginx-", "nginx=1.0", "nginx/trixie", "a b", "php.*", "nginx\n", "./x.deb"} {
		s := newSystem(t)
		if err := Install(t.Context(), s.fake, nil, "nginx", name); err == nil {
			t.Errorf("%q was accepted", name)
		}
		if len(s.fake.Calls()) != 0 {
			t.Errorf("%q: something ran", name)
		}
	}
	for _, name := range []string{"g++", "libstdc++6", "php8.4-fpm", "mariadb-server"} {
		s := newSystem(t)
		if err := Install(t.Context(), s.fake, nil, name); err != nil {
			t.Error(err)
		}
	}
}

func TestInstallWaitsForLock(t *testing.T) {
	s := newSystem(t)
	busy := map[string]int{"update": 2, "install": 3}
	lockText := map[string]string{"update": "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 3\nE: Unable to lock directory /var/lib/apt/lists/\n", "install": locked}
	s.apt = func(args []string) (sysrun.Result, error) {
		if st := step(args); busy[st] > 0 {
			busy[st]--
			return exit(100, lockText[st])
		}
		return sysrun.Result{}, nil
	}
	var got messages
	if err := Install(t.Context(), s.fake, got.add, "nginx"); err != nil {
		t.Fatal(err)
	}
	if n := len(s.calls(aptGet)); n != 9 {
		t.Errorf("%d apt-get calls, want 9", n)
	}
	count := 0
	for _, m := range got {
		if m == waiting {
			count++
		}
	}
	if count != 1 {
		t.Errorf("%q reported %d times in %q", waiting, count, got)
	}
}

func TestInstallGivesUpOnLock(t *testing.T) {
	s := newSystem(t)
	set(t, &lockRetries, 3)
	s.apt = func([]string) (sysrun.Result, error) { return exit(100, locked) }
	err := Install(t.Context(), s.fake, nil, "nginx")
	if err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("error = %v", err)
	}
	if n := len(s.calls(aptGet)); n != 4 {
		t.Errorf("%d apt-get calls, want 4", n)
	}
}

func TestInstallFailsAtOnceOnOtherErrors(t *testing.T) {
	s := newSystem(t)
	s.apt = func([]string) (sysrun.Result, error) {
		return exit(100, "W: something\nE: Unable to locate package nosuch\n")
	}
	var got messages
	err := Install(t.Context(), s.fake, got.add, "nosuch")
	var exited *sysrun.ExitError
	if !errors.As(err, &exited) || !strings.Contains(err.Error(), "Unable to locate package nosuch") {
		t.Fatalf("error = %v", err)
	}
	// The update of the lists may fail; the installation says what is wrong.
	if len(s.calls(aptGet)) != 2 || slices.Contains(got, waiting) {
		t.Errorf("waited: %v, %q", s.steps(), got)
	}
}

func TestInstallCancelWhileWaiting(t *testing.T) {
	s := newSystem(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.apt = func([]string) (sysrun.Result, error) {
		cancel()
		return exit(100, locked)
	}
	if err := Install(ctx, s.fake, nil, "nginx"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if len(s.calls(aptGet)) != 1 {
		t.Errorf("steps = %v", s.steps())
	}
}

// ctxRunner notes whether the context of each apt-get step can be cancelled.
type ctxRunner struct {
	sysrun.Runner
	cancellable map[string]bool
}

func (r ctxRunner) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	switch c.Path {
	case aptGet:
		r.cancellable[step(c.Args)] = ctx.Done() != nil
	case dpkg:
		r.cancellable["dpkg"] = ctx.Done() != nil
	}
	return r.Runner.Run(ctx, c)
}

func (r ctxRunner) Change(ctx context.Context, c sysrun.Cmd, _ []string) (sysrun.Result, error) {
	return r.Run(ctx, c)
}

func TestInstallNeverKillsDpkg(t *testing.T) {
	s := newSystem(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := ctxRunner{s.fake, map[string]bool{}}
	if err := Install(ctx, r, nil, "nginx"); err != nil {
		t.Fatal(err)
	}
	if !r.cancellable["update"] || !r.cancellable["download"] || r.cancellable["install"] {
		t.Errorf("cancellable = %v", r.cancellable)
	}

	// A context that ends before dpkg would start stops the installation.
	s = newSystem(t)
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	s.apt = func(args []string) (sysrun.Result, error) {
		if step(args) == "download" {
			cancel()
		}
		return sysrun.Result{}, nil
	}
	if err := Install(ctx, s.fake, nil, "nginx"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if slices.Contains(s.steps(), "install") {
		t.Errorf("steps = %v", s.steps())
	}
}

const interrupted = "E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem.\n"

const repairing = "Finishing an interrupted package installation"

func TestInstallRepairsInterruptedDpkg(t *testing.T) {
	s := newSystem(t)
	broken := true
	s.apt = func(args []string) (sysrun.Result, error) {
		if broken && step(args) != "update" {
			return exit(100, interrupted)
		}
		return sysrun.Result{}, nil
	}
	outcomes := []string{"dpkg: error: dpkg frontend lock was locked by /usr/bin/apt-get process with pid 9\n", ""}
	s.dpkg = func() (sysrun.Result, error) {
		stderr := outcomes[0]
		outcomes = outcomes[1:]
		if stderr != "" {
			return exit(2, stderr)
		}
		broken = false
		return sysrun.Result{Stdout: "Setting up half (1) ...\n"}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := ctxRunner{s.fake, map[string]bool{}}
	var got messages
	if err := Install(ctx, r, got.add, "nginx"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"update", "download", "download", "plan", "install"}; !slices.Equal(s.steps(), want) {
		t.Errorf("steps = %v, want %v", s.steps(), want)
	}
	calls := s.calls(dpkg)
	if len(calls) != 2 {
		t.Fatalf("dpkg calls = %v", calls)
	}
	if want := []string{"--force-confdef", "--force-confold", "--configure", "-a"}; !slices.Equal(calls[0].Args, want) {
		t.Errorf("dpkg %v, want %v", calls[0].Args, want)
	}
	if !slices.Contains(calls[0].Env, "DEBIAN_FRONTEND=noninteractive") || r.cancellable["dpkg"] {
		t.Errorf("env %v, cancellable %v", calls[0].Env, r.cancellable)
	}
	want := []string{"Updating package lists", "Downloading packages", repairing, waiting, "Setting up half (1) ...", "Installing nginx"}
	if !slices.Equal([]string(got), want) {
		t.Errorf("progress = %q, want %q", got, want)
	}
}

func TestInstallReportsFailedRepair(t *testing.T) {
	s := newSystem(t)
	s.apt = func(args []string) (sysrun.Result, error) {
		if step(args) != "update" {
			return exit(100, interrupted)
		}
		return sysrun.Result{}, nil
	}
	s.dpkg = func() (sysrun.Result, error) { return exit(1, "dpkg: error processing package half") }
	err := Install(t.Context(), s.fake, nil, "nginx")
	if err == nil || !strings.Contains(err.Error(), "processing package half") || len(s.calls(dpkg)) != 1 {
		t.Fatalf("error = %v, dpkg calls %d", err, len(s.calls(dpkg)))
	}
}

func TestInstallLogsUpdateProblems(t *testing.T) {
	s := newSystem(t)
	s.apt = func(args []string) (sysrun.Result, error) {
		if step(args) == "update" {
			return sysrun.Result{Stderr: "W: Failed to fetch http://mirror.invalid\nnoise\nE: Some index files failed to download.\n"}, nil
		}
		return sysrun.Result{}, nil
	}
	if err := Install(t.Context(), s.fake, nil, "nginx"); err != nil {
		t.Fatal(err)
	}
	log := s.log.String()
	for _, want := range []string{"W: Failed to fetch http://mirror.invalid", "E: Some index files failed to download."} {
		if !strings.Contains(log, want) {
			t.Errorf("%q is not logged: %q", want, log)
		}
	}
	if strings.Contains(log, "noise") {
		t.Errorf("logged too much: %q", log)
	}
}

// A repository that does not answer, such as that of the panel, must not keep
// anybody from installing what the other ones offer.
func TestInstallGoesOnWhenTheUpdateFails(t *testing.T) {
	s := newSystem(t)
	s.apt = func(args []string) (sysrun.Result, error) {
		if step(args) == "update" {
			return exit(100, "E: The repository 'https://example.invalid trixie Release' is not signed.\n")
		}
		return sysrun.Result{}, nil
	}
	var got messages
	if err := Install(t.Context(), s.fake, got.add, "php8.3-fpm"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"update", "download", "plan", "install"}; !slices.Equal(s.steps(), want) {
		t.Errorf("steps = %v, want %v", s.steps(), want)
	}
	if !slices.ContainsFunc(got, func(m string) bool { return strings.HasPrefix(m, "Warning: ") }) {
		t.Errorf("progress = %q, without a warning", got)
	}
	if !strings.Contains(s.log.String(), "level=WARN") || !strings.Contains(s.log.String(), "not signed") {
		t.Errorf("log = %s", s.log.String())
	}
}

func TestRemove(t *testing.T) {
	s := newSystem(t)
	s.installed = []string{"php8.3-fpm", "php8.3-common"}
	broken := true
	s.apt = func(args []string) (sysrun.Result, error) {
		if broken && args[0] != "-s" {
			broken = false
			return exit(100, "E: dpkg was interrupted, you must manually run 'sudo dpkg --configure -a' to correct the problem.\n")
		}
		return sysrun.Result{Stdout: "Removing php8.3-fpm (8.3.1) ...\n"}, nil
	}
	var got messages
	if err := Remove(t.Context(), s.fake, got.add, "php8.3-fpm", "php8.3-gd", "php8.3-common"); err != nil {
		t.Fatal(err)
	}
	calls := s.calls(aptGet)
	if len(calls) != 3 || len(s.calls(dpkg)) != 1 { // the plan, and two attempts
		t.Fatalf("apt-get %v, dpkg %v", calls, s.calls(dpkg))
	}
	args := calls[2].Args
	if !slices.Contains(args, "remove") || slices.Contains(args, "purge") || slices.Contains(args, "--purge") {
		t.Errorf("apt-get %v", args)
	}
	if i := slices.Index(args, "--"); i < 0 || !slices.Equal(args[i+1:], []string{"php8.3-fpm", "php8.3-common"}) {
		t.Errorf("apt-get %v, want only the installed packages", args)
	}
	if !slices.Contains(got, "Removing php8.3-fpm (8.3.1) ...") {
		t.Errorf("progress = %q", got)
	}

	s = newSystem(t)
	if err := Remove(t.Context(), s.fake, nil, "php8.3-fpm"); err != nil || len(s.calls(aptGet)) != 0 {
		t.Errorf("nothing installed: %v, %v", err, s.calls(aptGet))
	}
	if err := Remove(t.Context(), s.fake, nil, "-y"); err == nil {
		t.Error("an option was accepted as a name")
	}
}

// Whoever calls it has to look again after a wait whether somebody needs the packages.
func TestRemoveDoesNotWaitForLock(t *testing.T) {
	s := newSystem(t)
	s.installed = []string{"php8.3-fpm"}
	s.apt = func(args []string) (sysrun.Result, error) {
		if args[0] == "-s" {
			return sysrun.Result{}, nil // it takes none
		}
		return exit(100, "E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 1 (apt)\n")
	}
	var got messages
	if err := Remove(t.Context(), s.fake, got.add, "php8.3-fpm"); !errors.Is(err, ErrLocked) {
		t.Errorf("error = %v, want ErrLocked", err)
	}
	if n := len(s.calls(aptGet)); n != 2 || slices.Contains(got, waitingMessage) {
		t.Errorf("%d attempts, progress %q", n, got)
	}
}

// An interrupted installation leaves packages that are not installed, but whose files
// are there.
func TestRemoveWhatIsHalfInstalled(t *testing.T) {
	s := newSystem(t)
	s.states = map[string]string{
		"php8.3-fpm": "half-configured", "php8.3-cli": "unpacked", "php8.3-gd": "half-installed", "php8.3-xml": "triggers-pending",
		"php8.3-curl": "config-files", "php8.3-zip": "not-installed",
	}
	pkgs := []string{"php8.3-fpm", "php8.3-cli", "php8.3-gd", "php8.3-xml", "php8.3-curl", "php8.3-zip", "php8.3-intl"}
	if err := Remove(t.Context(), s.fake, nil, pkgs...); err != nil {
		t.Fatal(err)
	}
	calls := s.calls(aptGet)
	if len(calls) != 2 || !slices.Equal(calls[1].Args[slices.Index(calls[1].Args, "--")+1:], pkgs[:4]) {
		t.Errorf("apt-get %v, want the removal of %q", calls, pkgs[:4])
	}
}

func TestPHPPackages(t *testing.T) {
	v, err := ident.ParsePHPVersion("8.3")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"php8.3-fpm", "php8.3-cli", "php8.3-mbstring", "php8.3-xml", "php8.3-bcmath", "php8.3-curl",
		"php8.3-intl", "php8.3-zip", "php8.3-gd", "php8.3-redis", "php8.3-mysql", "php8.3-sqlite3"}
	if got := PHPPackages(v); !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
}

// Somebody else is cut off between the plan and the installation. Another plan would only fail, and
// nobody would hear what to do.
func TestInstallDoesNotHideWhatWasCutOff(t *testing.T) {
	s := newCutOff(t, "1", "1")
	handle := s.fake.Handle
	planned := 0
	s.fake.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		res, err := handle(c)
		if c.Path == aptGet && c.Args[0] == "-s" && slices.Contains(c.Args, "php8.5-fpm") {
			planned++
			s.a = "2"
		}
		return res, err
	}
	err := Install(t.Context(), s.fake, nil, "php8.5-fpm")
	if err == nil || !strings.Contains(err.Error(), "The page Server lists them") || planned != 1 {
		t.Errorf("%v, planned %d times", err, planned)
	}
}

// The lists or the packages change after the plan, and more would go than the job has said.
func TestRemoveRemovesOnlyWhatItSays(t *testing.T) {
	s := newSystem(t)
	s.installed = []string{"php8.3-fpm"}
	s.apt = func(args []string) (sysrun.Result, error) {
		if args[0] == "-s" {
			return answer("Remv php8.3-fpm [8.3.1]\n")
		}
		if err := hooked(t, args, nil, "php8.3-fpm", "own-tool"); err != nil {
			return exit(100, "E: Failure running script")
		}
		t.Error("something else is gone")
		return sysrun.Result{}, nil
	}
	err := Remove(t.Context(), s.fake, nil, "php8.3-fpm")
	if more, ok := errors.AsType[*MoreRemovedError](err); !ok || !slices.Equal(more.Names, []string{"own-tool"}) || !strings.Contains(err.Error(), "apt would also remove own-tool") {
		t.Errorf("%v", err)
	}
}

// Something that stays can need one of several packages. If the one that it has goes, apt installs
// another one, which nobody has asked for.
func TestRemoveInstallsNothing(t *testing.T) {
	for name, tt := range map[string]struct {
		plan, real []Update
		more       bool
	}{
		"nothing else":    {nil, nil, false},
		"another instead": {[]Update{{Name: "libapache2-mod-php8.3", To: "8.3.1"}}, nil, true},
		"only in the end": {nil, []Update{{Name: "libapache2-mod-php8.3", To: "8.3.1"}}, true},
	} {
		s := newSystem(t)
		s.installed = []string{"php8.3-fpm"}
		removed := false
		s.apt = func(args []string) (sysrun.Result, error) {
			if slices.Contains(args, "--no-remove") {
				t.Errorf("it is to remove something: %q", args)
			}
			if args[0] == "-s" {
				out := "Remv php8.3-fpm [8.3.1]\nRemv php8.3 [8.3.1]\n"
				for _, u := range tt.plan {
					out += fmt.Sprintf("Inst %s (%s x [arm64])\n", u.Name, u.To)
				}
				return answer(out)
			}
			if err := hooked(t, args, tt.real, "php8.3-fpm", "php8.3"); err != nil {
				return exit(100, "E: Failure running script")
			}
			removed = true
			return sysrun.Result{}, nil
		}
		var got messages
		err := Remove(t.Context(), s.fake, got.add, "php8.3-fpm")
		more, ok := errors.AsType[*MoreNeededError](err)
		if ok != tt.more || removed == tt.more || !tt.more && err != nil || ok && more.Updates[0].Name != "libapache2-mod-php8.3" {
			t.Errorf("%s: %v, removed %v", name, err, removed)
		}
		if !tt.more && !slices.Contains(got, "Also removing, because it needs them: php8.3") {
			t.Errorf("%s: said %q", name, got)
		}
	}
}
