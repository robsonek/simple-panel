package agent

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// installed is a server whose setup has ended, with everything that runs.
func installed(t *testing.T, sites ...api.SiteSpec) *server {
	t.Helper()
	old := testDelay
	testDelay = 0
	t.Cleanup(func() { testDelay = old })
	s := newServer(t)
	s.running[nginxService], s.running[fail2banService], s.running[mariadbService] = true, true, true
	s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
	s.writeAsPanel(PanelVhost, string(PanelVhostConf(ident.Domain{})))
	s.writeAsPanel(MariaDBConf, MariaDBOptions)
	s.writeAsPanel(mariadbDropIn, string(MariaDBDropIn()))
	s.write(fail2banClient, "")
	s.write("/etc/apt/apt.conf.d/README", "")
	s.ssh = func(c sysruntest.Call) (res sysrun.Result, err error) {
		if slices.Contains(c.Args, "-T") {
			res.Stdout = "port 22\nport 2222\nlistenaddress 0.0.0.0:22\nlistenaddress 0.0.0.0:2222\n"
		}
		return res, nil
	}
	for path, data := range JailFiles([]int{22, 2222}) {
		s.writeAsPanel(path, string(data))
	}
	for _, spec := range sites {
		s.apply(spec)
	}
	if !s.RenewFiles(t.Context()) {
		t.Fatalf("a new server: %+v", s.renewal)
	}
	s.reset()
	return s
}

// outdate makes a file one that an earlier version has written.
func (s *server) outdate(paths ...string) {
	s.t.Helper()
	for _, path := range paths {
		s.writeAsPanel(path, s.read(path)+"# earlier\n")
	}
}

// acts returns the calls that change something, or test it for that.
func (s *server) acts() []string {
	return slices.DeleteFunc(s.lines(), func(line string) bool { return line == sshd.Program+" -T" })
}

func (s *server) listed() api.FileList {
	s.t.Helper()
	list, err := s.listFiles(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return list
}

func TestAnUpgradeWritesTheFilesOfASiteAgain(t *testing.T) {
	shop, blog, still := phpSite(t, "shop.test"), phpSite(t, "blog.test"), phpSite(t, "still.test")
	s := installed(t, shop, blog, still)
	want := s.snapshot()
	unit := func(spec api.SiteSpec) string { return servicePath(spec.User.String()) }
	pool := func(spec api.SiteSpec) string { return poolPath(spec.User.String()) }
	s.outdate(vhostPath(shop.Domain), unit(shop), pool(shop), pool(blog))
	s.write(vhostPath(blog.Domain), s.read(vhostPath(blog.Domain))+"# mine\n")

	if drift := s.status(shop).Drift; len(drift) != 3 || !strings.Contains(drift[0], "still that of an earlier version") {
		t.Errorf("before: %q", drift)
	}
	s.reset()
	if !s.RenewFiles(t.Context()) {
		t.Errorf("not done: %+v", s.renewal)
	}
	got := s.snapshot()
	want[vhostPath(blog.Domain)] += "# mine\n"
	for path := range want {
		if got[path] != want[path] {
			t.Errorf("%s:\n%s", path, got[path])
		}
	}
	lines := strings.Join(s.acts(), "\n")
	if !strings.Contains(lines, "restart "+fpmUnit(shop.User.String())) || strings.Contains(lines, " restart "+fpmUnit(blog.User.String())) || !strings.Contains(lines, "reload "+fpmUnit(blog.User.String())) {
		t.Errorf("a new unit needs a restart, and a new pool only a reload:\n%s", lines)
	}
	if strings.Contains(lines, still.User.String()) || strings.Contains(lines, "restart nginx") && !strings.Contains(lines, "reload-or-restart nginx") {
		t.Errorf("something else was restarted:\n%s", lines)
	}
	if drift := s.status(blog).Drift; len(drift) != 1 || strings.Contains(drift[0], "earlier version") {
		t.Errorf("what somebody has changed: %q", drift)
	}
	s.reset()
	if !s.RenewFiles(t.Context()) || len(s.acts()) > 0 {
		t.Errorf("again: %q", s.acts())
	}
	// "Apply again" is the way to repair it.
	if s.apply(blog); len(s.status(blog).Drift) > 0 {
		t.Errorf("after an apply: %q", s.status(blog).Drift)
	}
}

// A site that cannot be brought up to date does not keep the others from it, and goes on as before.
func TestOneSiteThatFailsKeepsItsFiles(t *testing.T) {
	shop, blog := phpSite(t, "shop.test"), phpSite(t, "blog.test")
	s := installed(t, shop, blog)
	pools := []string{poolPath(shop.User.String()), poolPath(blog.User.String())}
	s.outdate(pools...)
	before := s.snapshot()
	s.fail["reload "+fpmUnit(shop.User.String())] = "Job failed"
	if s.RenewFiles(t.Context()) {
		t.Error("it counts as done")
	}
	if s.read(pools[0]) != before[pools[0]] || s.read(pools[1]) == before[pools[1]] {
		t.Error("the wrong site was brought up to date")
	}
	if problems := s.listed().Problems; len(problems) != 1 || !strings.HasPrefix(problems[0], "shop.test: ") {
		t.Errorf("problems %q", problems)
	}
	if drift := s.status(shop).Drift; len(drift) != 1 || !strings.Contains(drift[0], "earlier version") {
		t.Errorf("drift %q", drift)
	}
	clear(s.fail)
	// Somebody solves it before the next try.
	if s.apply(shop); len(s.listed().Problems) > 0 {
		t.Errorf("an old problem is still shown: %q", s.listed().Problems)
	}
	s.outdate(pools[0])
	if !s.RenewFiles(t.Context()) || len(s.listed().Problems) > 0 || s.read(pools[0]) == before[pools[0]] {
		t.Error("the next try")
	}
	// Nothing is left of the records of a deleted site.
	if err := s.delete(shop); err != nil {
		t.Fatal(err)
	}
	if known, err := s.hashesOf(pools[0]); err != nil || len(known) > 0 {
		t.Errorf("records of a deleted file: %q, %v", known, err)
	}
}

// sshd can still listen at the port from before, which only the setup looks at.
func TestTheJailOfSSHKeepsItsPorts(t *testing.T) {
	s := installed(t)
	s.writeAsPanel(jailConf, string(JailFiles([]int{22, 222, 2222})[jailConf])+"# earlier\n")
	if !s.RenewFiles(t.Context()) || s.read(jailConf) != string(JailFiles([]int{22, 222, 2222})[jailConf]) {
		t.Errorf("%s", s.read(jailConf))
	}
}

func TestSitesInTheMiddleOfSomethingAreLeftAlone(t *testing.T) {
	shop := phpSite(t, "shop.test")
	s := installed(t, shop)
	s.outdate(vhostPath(shop.Domain), poolPath(shop.User.String()))
	for _, kind := range []string{markApply, markDelete} {
		if err := s.mark(shop.Domain.String(), kind); err != nil {
			t.Fatal(err)
		}
		before := s.snapshot()
		if s.RenewFiles(t.Context()); !maps.Equal(before, s.snapshot()) || len(s.acts()) > 0 {
			t.Errorf("%s: something was done: %q", kind, s.acts())
		}
	}
	if err := s.remove(markerPath(shop.Domain.String())); err != nil {
		t.Fatal(err)
	}
	// nginx could not say whether the site works.
	delete(s.running, nginxService)
	pool := s.read(poolPath(shop.User.String()))
	if s.RenewFiles(t.Context()) || s.read(poolPath(shop.User.String())) != pool || s.running[nginxService] {
		t.Error("while nginx does not run")
	}
}

func TestAnUpgradeWritesTheFilesOfTheServerAgain(t *testing.T) {
	s := installed(t)
	jails := filterDir + "/" + GateJail + ".conf"
	files := []string{nginxConf, PanelVhost, jailConf, jails, kernelConf, modulesConf, rotationPath, rotationTimer, MariaDBConf, mariadbDropIn}
	want := map[string]string{}
	for _, path := range files {
		want[path] = s.read(path)
	}
	s.outdate(files...)
	s.write(kernelConf, "# mine\n")
	if !s.RenewFiles(t.Context()) {
		t.Errorf("not done: %+v", s.renewal)
	}
	for _, path := range files {
		if got := s.read(path); path == kernelConf && got != "# mine\n" || path != kernelConf && got != want[path] {
			t.Errorf("%s:\n%s", path, got)
		}
	}
	lines := strings.Join(s.acts(), "\n")
	if n := strings.Count(lines, "restart "+fail2banService); n != 1 || strings.Contains(lines, "restart "+mariadbService) {
		t.Errorf("fail2ban needs one restart, and MariaDB none:\n%s", lines)
	}
	if list := s.listed(); !slices.Equal(changedPaths(list), []string{kernelConf}) || len(list.Problems) > 0 {
		t.Errorf("%+v", list)
	}
	s.reset()
	if !s.RenewFiles(t.Context()) || len(s.acts()) > 0 {
		t.Errorf("again: %q", s.acts())
	}

	// The jails of a version that did not record anything.
	earlierJails := strings.Replace(want[jailConf], "# These two leave SSH open. With it, somebody who has mistyped his own password can get\n# back in: \"simple-panel access reset\", \"simple-panel user reset\" or \"fail2ban-client unban\".\n", "", 1)
	earlierJails = strings.ReplaceAll(earlierJails, "port = 8443\n", "port = 22,2222,8443\n")
	if strings.Count(earlierJails, "port = 22,2222,8443\n") != 3 {
		t.Fatal(earlierJails)
	}
	if err := os.RemoveAll(s.at(writtenDir)); err != nil {
		t.Fatal(err)
	}
	s.write(jailConf, earlierJails)
	if !s.RenewFiles(t.Context()) || s.read(jailConf) != want[jailConf] {
		t.Errorf("without records:\n%s", s.read(jailConf))
	}

	// Nor for what that version wrote again at each start, whatever was in it.
	if err := os.RemoveAll(s.at(writtenDir)); err != nil {
		t.Fatal(err)
	}
	dropIn := s.read(nginxDropIn)
	for _, path := range []string{nginxDropIn, nginxConf, PanelVhost, rotationPath} {
		s.write(path, s.read(path)+"# earlier\n")
	}
	s.write(MariaDBConf, s.read(MariaDBConf)+"# mine\n")
	if !s.RenewFiles(t.Context()) || s.read(nginxDropIn) != dropIn || s.read(nginxConf) != want[nginxConf] || s.read(PanelVhost) != want[PanelVhost] || s.read(rotationPath) != want[rotationPath] {
		t.Errorf("without records: %+v", s.renewal)
	}
	if changed := changedPaths(s.listed()); !slices.Equal(changed, []string{MariaDBConf}) {
		t.Errorf("changed: %q", changed)
	}
	s.writeAsPanel(MariaDBConf, want[MariaDBConf])

	// fail2ban refuses them.
	s.outdate(jailConf)
	old := s.read(jailConf)
	s.fail["fail2ban-client --test"] = "ERROR no"
	if s.RenewFiles(t.Context()) || s.read(jailConf) != old {
		t.Error("the jails that fail2ban refuses stay")
	}
	if problems := s.listed().Problems; len(problems) != 1 || !strings.HasPrefix(problems[0], "fail2ban: ") {
		t.Errorf("problems %q", problems)
	}
	clear(s.fail)
	// One that is off stays off.
	delete(s.running, fail2banService)
	if !s.RenewFiles(t.Context()) || s.running[fail2banService] || s.read(jailConf) != want[jailConf] {
		t.Error("while fail2ban is off")
	}
}

func TestRepairWritesOnlyWhatWasConfirmed(t *testing.T) {
	s := installed(t)
	want, jails := s.read(kernelConf), s.read(jailConf)
	s.write(kernelConf, "# mine\n")
	s.write(PanelVhost, s.read(PanelVhost)+"# mine\n")
	if err := os.Remove(s.at(jailConf)); err != nil {
		t.Fatal(err)
	}
	if paths := changedPaths(s.listed()); !slices.Equal(slices.Sorted(slices.Values(paths)), []string{jailConf, PanelVhost, kernelConf}) {
		t.Errorf("changed: %q", paths)
	}
	// as the page has shown them
	seen := func(paths ...string) (req api.FilesRepair) {
		for _, path := range paths {
			hash, err := s.presentHash(path)
			if err != nil {
				t.Fatal(err)
			}
			req.Files = append(req.Files, api.ChangedFile{Path: path, Hash: hash})
		}
		return req
	}
	repair := func(req api.FilesRepair) error {
		_, err := s.repairFiles(t.Context(), req, quiet)
		return err
	}
	for _, paths := range [][]string{nil, {"/etc/shadow"}, {kernelConf, "/etc/passwd"}, {vhostPath(domain(t, "a.test"))}} {
		if err := repair(seen(paths...)); err == nil || s.read(kernelConf) != "# mine\n" {
			t.Errorf("%q: %v", paths, err)
		}
	}
	// Somebody goes on with his work after the question.
	stale := seen(jailConf, kernelConf)
	s.write(kernelConf, "# mine, and more\n")
	if err := repair(stale); err == nil || !strings.Contains(err.Error(), kernelConf+" was changed since you were asked about it") || s.read(kernelConf) != "# mine, and more\n" {
		t.Errorf("changed since: %v", err)
	}
	if ok, _ := s.exists(jailConf); ok {
		t.Error("one of the files was written nevertheless")
	}
	// The same if he does it while the others are being written.
	stale = seen(kernelConf)
	kernel := kernelFile()
	if due, err := s.mustWrite(gently(t.Context(), stale.Files...), &kernel); !due || err != nil {
		t.Errorf("as seen: %v, %v", due, err)
	}
	s.write(kernelConf, "# mine\n")
	if due, err := s.mustWrite(gently(t.Context(), stale.Files...), &kernel); due || err == nil {
		t.Errorf("right before it is written: %v, %v", due, err)
	}
	if err := repair(seen(kernelConf, jailConf)); err != nil {
		t.Fatal(err)
	}
	if s.read(kernelConf) != want || s.read(jailConf) != jails || !strings.HasSuffix(s.read(PanelVhost), "# mine\n") {
		t.Error("the wrong files were written")
	}
	if paths := changedPaths(s.listed()); !slices.Equal(paths, []string{PanelVhost}) {
		t.Errorf("changed: %q", paths)
	}
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if err := repair(seen(PanelVhost)); err == nil || !strings.HasSuffix(s.read(PanelVhost), "# mine\n") {
		t.Errorf("nginx refuses it: %v", err)
	}
}

func changedPaths(list api.FileList) []string {
	var paths []string
	for _, f := range list.Changed {
		paths = append(paths, f.Path)
	}
	return paths
}

// If the agent is killed at any moment, the next start finishes the work, and nothing counts as
// changed by hand.
func TestAnInterruptedRenewalIsFinished(t *testing.T) {
	shop := phpSite(t, "shop.test")
	s := installed(t, shop)
	want := s.snapshot()
	files := []string{nginxConf, jailConf, vhostPath(shop.Domain), poolPath(shop.User.String()), servicePath(shop.User.String())}
	for stop := 1; ; stop++ {
		s.outdate(files...)
		s.reset()
		n := 0
		s.before = func(string) {
			if n++; n == stop {
				panic("killed") // nothing is rolled back
			}
		}
		if s.RenewFiles(t.Context()) != (n < stop) {
			t.Fatalf("the end at step %d: %+v", stop, s.renewal)
		}
		s.before = nil
		if n < stop {
			t.Logf("%d steps", n)
			break
		}
		if !s.RenewFiles(t.Context()) {
			t.Fatalf("after the end at step %d: %+v", stop, s.renewal)
		}
		if got := s.snapshot(); !maps.Equal(got, want) {
			t.Fatalf("after the end at step %d: %d files, want %d", stop, len(got), len(want))
		}
		if drift, changed := s.status(shop).Drift, s.listed().Changed; len(drift)+len(changed) > 0 {
			t.Fatalf("after the end at step %d: %q %q", stop, drift, changed)
		}
	}

}

// A site that takes away the mode of its log keeps PHP from starting. That must not keep it from
// getting a stricter sandbox.
func TestASiteCannotKeepItsOldSandbox(t *testing.T) {
	shop := phpSite(t, "shop.test")
	s := installed(t, shop)
	unit, log := servicePath(shop.User.String()), phpLog(shop.Domain)
	want := s.read(unit)
	s.outdate(unit)
	if err := os.Chmod(s.at(log), 0o400); err != nil {
		t.Fatal(err)
	}
	s.before = func(line string) {
		if !strings.Contains(line, "php-fpm8.3 --test") {
			return
		}
		if info, err := os.Stat(s.at(log)); err != nil || info.Mode().Perm() != phpLogMode {
			t.Errorf("PHP cannot write to its log: %v, %v", info, err)
		}
	}
	if !s.RenewFiles(t.Context()) || s.read(unit) != want {
		t.Errorf("%+v", s.renewal)
	}
}

// One site about which nobody can find out anything is no reason to leave the others and nginx
// itself with the files of an earlier version.
func TestOneUnreadableSiteHoldsUpNothingElse(t *testing.T) {
	for name, damage := range map[string]func(s *server, spec api.SiteSpec){
		"its hashes": func(s *server, spec api.SiteSpec) {
			path := s.at(writtenPath(vhostPath(spec.Domain)))
			if err := errors.Join(os.Remove(path), os.Mkdir(path, 0o700)); err != nil {
				t.Fatal(err)
			}
		},
		"its settings": func(s *server, spec api.SiteSpec) { s.write(specPath(spec.Domain), "{") },
		"its restore":  func(s *server, spec api.SiteSpec) { s.write(journalDir(spec.Domain)+"/"+journalFile, "{") },
	} {
		shop, blog := phpSite(t, "shop.test"), phpSite(t, "blog.test")
		s := installed(t, shop, blog)
		files := []string{nginxConf, PanelVhost, vhostPath(blog.Domain), poolPath(blog.User.String())}
		var want []string
		for _, path := range files {
			want = append(want, s.read(path))
		}
		s.outdate(append(files, vhostPath(shop.Domain))...)
		damage(s, shop)
		if s.RenewFiles(t.Context()) {
			t.Errorf("%s: it counts as done", name)
		}
		for i, path := range files {
			if s.read(path) != want[i] {
				t.Errorf("%s: %s is still old", name, path)
			}
		}
		if problems := strings.Join(s.listed().Problems, "\n"); !strings.Contains(problems, "shop.test") && !strings.Contains(problems, specPath(shop.Domain)) {
			t.Errorf("%s: the page does not name the site: %q", name, problems)
		}
	}
}

// What was cut off, such as a restore, is finished once nginx is up to date, but before the many
// sites are.
func TestOthersBeginBetweenTheServerAndTheSites(t *testing.T) {
	shop := phpSite(t, "shop.test")
	s := installed(t, shop)
	want, pool := s.read(nginxConf), poolPath(shop.User.String())
	s.outdate(nginxConf, pool)
	old := s.read(pool)
	calls := 0
	begin := func() {
		calls++
		if s.read(nginxConf) != want {
			t.Error("nginx is not up to date")
		}
		if s.read(pool) != old {
			t.Error("the sites came first")
		}
	}
	if !s.RenewFilesAnd(t.Context(), begin) || calls != 1 {
		t.Errorf("called %d times, %+v", calls, s.renewal)
	}
	// Nor may anything keep them from beginning at all.
	for name, prepare := range map[string]func(){
		"the setup has not ended": func() { s.write(SetupPath, `{"Finished": false}`) },
		"a damaged record":        func() { s.write(SetupPath, "{") },
		"a panic": func() {
			s.write(SetupPath, `{"Finished": true}`)
			s.outdate(nginxConf)
			s.before = func(string) { panic("oh") }
		},
	} {
		calls = 0
		prepare()
		if s.RenewFilesAnd(t.Context(), func() { calls++ }); calls != 1 {
			t.Errorf("%s: called %d times", name, calls)
		}
		s.before = nil
	}
}

// Nobody has to act for these, but the page must not say that all is well.
func TestThePageSaysWhatIsNotKnownAboutTheFiles(t *testing.T) {
	shop := phpSite(t, "shop.test")
	s := installed(t, shop)
	if list := s.listed(); list.Looking || len(list.Changed)+len(list.Problems) > 0 {
		t.Fatalf("at first: %+v", list)
	}
	// The agent began before the setup had ended, which writes all files itself.
	last := s.renewal
	s.renewal = nil
	record := s.read(SetupPath)
	s.write(SetupPath, `{"Email": "a@example.com"}`)
	s.RenewFiles(t.Context())
	s.write(SetupPath, record)
	if list := s.listed(); list.Looking || len(list.Problems) > 0 {
		t.Errorf("after the setup: %+v", list)
	}
	if s.listed().Unclear {
		t.Error("it is not clear although everything was looked at")
	}
	// The last look has ended in the middle, or nobody can tell what is mounted.
	s.renewal = &renewal{Broken: true}
	if list := s.listed(); !list.Unclear || len(list.Notes) != 1 {
		t.Errorf("after half a look: %+v", list)
	}
	s.renewal = last
	mounted := s.read("/proc/self/mountinfo")
	s.remove("/proc/self/mountinfo")
	if list := s.listed(); !list.Unclear {
		t.Errorf("without a list of what is mounted: %+v", list)
	}
	s.write("/proc/self/mountinfo", mounted)
	// The agent has just started.
	s.renewal = nil
	if list := s.listed(); !list.Looking {
		t.Errorf("before the first look: %+v", list)
	}
	s.renewal = last
	// SSH has another port since, and nobody writes the jails again before the next look.
	ssh := s.ssh
	s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
		if slices.Contains(c.Args, "-T") {
			return sysrun.Result{Stdout: "port 22\nport 2222\nport 4022\nlistenaddress 0.0.0.0:22\nlistenaddress 0.0.0.0:2222\nlistenaddress 0.0.0.0:4022\n"}, nil
		}
		return ssh(c)
	}
	if list := s.listed(); len(list.Changed)+len(list.Problems) > 0 || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], jailConf) || !strings.Contains(list.Notes[0], "sudo simple-panel setup") {
		t.Errorf("jails without the port of SSH: %+v", list)
	}
	if !s.RenewFiles(t.Context()) || len(s.listed().Notes) > 0 {
		t.Errorf("the next look: %+v", s.listed())
	}
	// The settings of the kernel are no file, and somebody can have changed them since.
	s.write(ptraceScope, "0\n")
	if list := s.listed(); len(list.Problems) > 0 || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], "kernel.yama.ptrace_scope is 0") {
		t.Errorf("the kernel: %+v", list)
	}
	s.write(ptraceScope, "1\n")
	// Nobody can say anything about a site.
	s.write(specPath(shop.Domain), "{")
	if list := s.listed(); len(list.Problems) > 0 || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], specPath(shop.Domain)) {
		t.Errorf("a record that nobody can read: %+v", list)
	}
}

// Not every problem leaves a file behind that is not right.
func TestAProblemWithoutAFileIsShown(t *testing.T) {
	s := installed(t)
	s.mustRemove(siteLogDir)
	s.write(siteLogDir, "") // a file in the place of a directory that nginx needs
	if s.RenewFiles(t.Context()) || len(s.listed().Problems) != 1 {
		t.Errorf("%+v", s.listed())
	}
	s.mustRemove(siteLogDir)
	if !s.RenewFiles(t.Context()) || len(s.listed().Problems) > 0 {
		t.Errorf("afterwards: %+v", s.listed())
	}
}

// One problem is solved, and the other one is not, whichever of them has a file that shows it.
func TestAProblemDoesNotHideAnother(t *testing.T) {
	s := installed(t)
	s.mustRemove(siteLogDir)
	s.write(siteLogDir, "")
	jails := s.read(jailConf)
	s.outdate(jailConf)
	s.fail["fail2ban-client --test"] = "no"
	if s.RenewFiles(t.Context()) || len(s.listed().Problems) != 2 {
		t.Fatalf("%+v", s.listed())
	}
	s.writeAsPanel(jailConf, jails)
	if problems := s.listed().Problems; len(problems) != 1 || !strings.HasPrefix(problems[0], "nginx: ") {
		t.Errorf("with the right jails: %q", problems)
	}
}

// A look that ends in the middle has found out nothing.
func TestAPanicWhileFilesAreWrittenIsShown(t *testing.T) {
	s := installed(t)
	s.ssh = func(sysruntest.Call) (sysrun.Result, error) { panic("odd") }
	if s.RenewFiles(t.Context()) {
		t.Error("it is done")
	}
	s.ssh = func(sysruntest.Call) (sysrun.Result, error) {
		return sysrun.Result{Stdout: "port 22\nlistenaddress 0.0.0.0:22\n"}, nil
	}
	if list := s.listed(); !strings.Contains(strings.Join(list.Notes, " "), "journalctl -u simple-panel-agent") {
		t.Errorf("%+v", list)
	}
}

// A file that is gone was deleted by somebody if the panel has written it before.
func TestDeletedFilesOfTheServerAreShown(t *testing.T) {
	s := installed(t)
	s.writeAsPanel(renewalHook, string(renewalHookScript))
	s.write(mariadbProgram, "")
	conf := s.read(MariaDBConf)
	for _, path := range []string{MariaDBConf, renewalHook} {
		if err := os.Remove(s.at(path)); err != nil {
			t.Fatal(err)
		}
	}
	if !s.RenewFiles(t.Context()) {
		t.Errorf("%+v", s.renewal)
	}
	if got := changedPaths(s.listed()); !slices.Equal(slices.Sorted(slices.Values(got)), []string{renewalHook, MariaDBConf}) {
		t.Errorf("shown: %q", got)
	}
	if _, err := s.repairFiles(t.Context(), api.FilesRepair{Files: []api.ChangedFile{{Path: MariaDBConf}, {Path: renewalHook}}}, quiet); err != nil {
		t.Fatal(err)
	}
	if s.read(MariaDBConf) != conf || s.read(renewalHook) != string(renewalHookScript) || len(s.listed().Changed) > 0 {
		t.Errorf("%+v", s.listed())
	}
	// Without MariaDB there is nothing to write.
	for _, path := range []string{MariaDBConf, mariadbProgram} {
		if err := os.Remove(s.at(path)); err != nil {
			t.Fatal(err)
		}
	}
	if got := changedPaths(s.listed()); len(got) > 0 {
		t.Errorf("MariaDB is gone: %q", got)
	}
}

// Somebody has confirmed one file. What the others need, such as a restart of fail2ban, is the
// matter of the next look, and what goes wrong with them does not count here.
func TestRepairDoesNothingElse(t *testing.T) {
	s := installed(t)
	want, jails := s.read(kernelConf), s.read(jailConf)
	s.write(kernelConf, "# mine\n")
	s.outdate(jailConf, PanelVhost)
	s.fail["fail2ban-client --test"] = "no"
	hash, err := s.presentHash(kernelConf)
	if err != nil {
		t.Fatal(err)
	}
	s.reset()
	if _, err := s.repairFiles(t.Context(), api.FilesRepair{Files: []api.ChangedFile{{Path: kernelConf, Hash: hash}}}, quiet); err != nil || s.read(kernelConf) != want {
		t.Errorf("%v\n%s", err, s.read(kernelConf))
	}
	if s.read(jailConf) == jails || !strings.HasSuffix(s.read(PanelVhost), "# earlier\n") || strings.Contains(strings.Join(s.lines(), "\n"), "restart") {
		t.Errorf("something else was written, or restarted: %q", s.lines())
	}
}

// A site that was in the middle of a restore gets its turn later, and so does the server if
// something else changes that a file depends on.
func TestFilesAreLookedAtAgainAndAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := installed(t)
		ctx, cancel := context.WithCancel(t.Context())
		ended := make(chan struct{})
		go func() { s.KeepFiles(ctx, true); close(ended) }()
		time.Sleep(time.Hour)
		want := s.read(PanelVhost)
		s.outdate(PanelVhost)
		time.Sleep(renewSlowly)
		synctest.Wait()
		if s.read(PanelVhost) != want {
			t.Error("nobody has looked again")
		}
		// After a failure it does not take as long.
		s.outdate(PanelVhost)
		s.breaks("nginx -t", "nginx: [emerg] no")
		time.Sleep(renewSlowly - time.Hour + time.Minute)
		synctest.Wait()
		if len(s.listed().Problems) != 1 {
			t.Errorf("%+v", s.listed())
		}
		s.works("nginx -t")
		time.Sleep(renewAgain)
		if synctest.Wait(); s.read(PanelVhost) != want || len(s.listed().Problems) > 0 {
			t.Errorf("after the failure: %+v", s.listed())
		}
		cancel()
		<-ended
	})
}

// Only the jail has ports. What is wrong with another file of fail2ban is something else.
func TestTheSentenceAboutPortsIsOnlyAboutPorts(t *testing.T) {
	filter := filterDir + "/" + GateJail + ".conf"
	for name, change := range map[string]func(s *server){
		"a filter of an earlier version": func(s *server) { s.outdate(filter) },
		"the mode of a filter": func(s *server) {
			if err := os.Chmod(s.at(filter), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a jail with something else": func(s *server) { s.outdate(jailConf) },
	} {
		s := installed(t)
		change(s)
		if notes := s.listed().Notes; len(notes) != 1 || strings.Contains(notes[0], "ports") || !strings.Contains(notes[0], "/etc/fail2ban/") {
			t.Errorf("%s: %q", name, notes)
		}
	}
}

// Sites from before there was a limit of the swap get it at the upgrade, for PHP, cron jobs and SSH
// sessions, and none of them is stopped or started for that.
func TestAnUpgradeLimitsTheSwapWithoutARestart(t *testing.T) {
	shop, plain := phpSite(t, "shop.test"), staticSite(t, "plain.test")
	s := installed(t, shop, plain)
	s.write("/etc/cron.d/.placeholder", "")
	s.mustApplyCron(plain, cronJob(t, 1, "@daily", "true", true))
	const limit = "536870912"
	want := s.snapshot()
	files := map[string]string{}
	for _, uid := range []int{20000, 20001} { // the sites, in this order
		files[userSlice(uid)] = sshLimitsPath(uid)
	}
	for _, spec := range []api.SiteSpec{shop, plain} {
		files[sliceName(spec.User.String())] = slicePath(spec.User.String())
	}
	group := func(slice string) string { return "/sys/fs/cgroup/x/" + slice + "/memory.swap.max" }
	for slice, path := range files {
		before := swapLimit.ReplaceAllString(s.read(path), "")
		if before == s.read(path) {
			t.Fatalf("%s has no limit:\n%s", path, before)
		}
		s.writeAsPanel(path, before)
		s.running[slice] = true
		s.shown[slice] = "ControlGroup=/x/" + slice + "\nMemorySwapMax=" + limit + "\n"
		s.write(group(slice), "max\n")
	}
	delete(s.running, userSlice(20001)) // nobody is logged in there
	s.reset()
	if !s.RenewFiles(t.Context()) {
		t.Fatalf("%+v", s.renewal)
	}
	if !maps.Equal(s.snapshot(), want) {
		t.Error("not all files are those of this version")
	}
	for slice := range files {
		want := limit
		if slice == userSlice(20001) {
			want = "max"
		}
		if got := strings.TrimSpace(s.read(group(slice))); got != want {
			t.Errorf("%s may have %s of the swap, want %s", slice, got, want)
		}
	}
	for _, line := range s.lines() {
		for _, word := range []string{" restart ", " reload ", " stop ", " start "} {
			if strings.Contains(line, word) {
				t.Errorf("ran %q", line)
			}
		}
	}
	// What else changes in the slice of a site still needs a restart.
	s.reset()
	s.outdate(slicePath(shop.User.String()))
	if s.apply(shop); !slices.Contains(s.lines(), systemctl+" restart "+fpmUnit(shop.User.String())+".service") {
		t.Errorf("ran %q", s.lines())
	}
}

func TestTheLimitOfTheSwapIsThatOfTheFiles(t *testing.T) {
	const path = "/sys/fs/cgroup/x.slice/memory.swap.max"
	for name, tt := range map[string]struct{ shown, present, want string }{
		"missing":                  {"536870912", "max", "536870912"},
		"that of somebody":         {"1073741824", "536870912", "1073741824"},
		"none on purpose":          {"infinity", "max", "max"},
		"none any more":            {"infinity", "536870912", "max"},
		"there already":            {"536870912", "536870912", "536870912"},
		"a kernel without a limit": {"536870912", "", ""},
	} {
		s := newServer(t)
		s.running["x.slice"] = true
		s.shown["x.slice"] = "ControlGroup=/x.slice\nMemorySwapMax=" + tt.shown + "\n"
		if tt.present != "" {
			s.write(path, tt.present+"\n")
		}
		if err := s.limitSwap(t.Context(), "x.slice"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if ok, _ := s.exists(path); ok != (tt.want != "") || ok && strings.TrimSpace(s.read(path)) != tt.want {
			t.Errorf("%s: there %t, want %q", name, ok, tt.want)
		}
	}
}

// Check changes to sandbox.tmpl and fpm.service.tmpl here too, or a unit from
// before there were records counts as the work of somebody.
func TestEarlierUnitsAreFound(t *testing.T) {
	for _, name := range []string{"site.slice", "user.slice.conf"} {
		now, err := os.ReadFile("testdata/" + name + ".golden")
		if err != nil {
			t.Fatal(err)
		}
		before := string(earlier(file{path: unitDir + "/sp-" + name, data: now})[0])
		if strings.Contains(before, "wap") || !strings.HasSuffix(before, "\nIPAddressDeny=169.254.0.0/16 fe80::/10 fd00:ec2::254/128\n") {
			t.Errorf("%s:\n%s", name, before)
		}
	}
	for _, name := range []string{"fpm.service", "cron.service"} {
		now, err := os.ReadFile("testdata/" + name + ".golden")
		if err != nil {
			t.Fatal(err)
		}
		before := string(earlier(file{path: unitDir + "/sp-" + name, data: now})[0])
		if strings.Contains(before, "read-only view") || strings.Contains(before, "ProtectControlGroups") || strings.Contains(before, "ProtectKernel") {
			t.Errorf("%s still has the new protections", name)
		}
		for _, added := range []string{"LimitNOFILE", "Each connection", "CapabilityBoundingSet", "None of these", "io.systemd.", "ssh-unix-local", "RestrictNamespaces", "SystemCall", "of the kernel begin", "ReadOnlyPaths", "leaves /run", "Nothing in these", "/etc/simple-panel/tls", "php/sessions", "SIGQUIT", "KillMode=mixed", "=12s", "A restart"} {
			if strings.Contains(before, added) {
				t.Errorf("%s: %q is left", name, added)
			}
		}
		for _, kept := range []string{"SocketBindDeny=", "OOMScoreAdjust=500\nNoNewPrivileges=yes\n", "InaccessiblePaths=-/run/dbus\nRestrictSUIDSGID=yes\n", "\nTimeoutStopSec=5s\n"} {
			if !strings.Contains(before, kept) {
				t.Errorf("%s: no %q in\n%s", name, kept, before)
			}
		}
	}
}
