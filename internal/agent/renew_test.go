package agent

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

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
	files := []string{nginxConf, PanelVhost, jailConf, jails, kernelConf, rotationPath, rotationTimer, MariaDBConf, mariadbDropIn}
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
	if list := s.listed(); !slices.Equal(list.Changed, []string{kernelConf}) || len(list.Problems) > 0 {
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
	if changed := s.listed().Changed; !slices.Equal(changed, []string{MariaDBConf}) {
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
	want := s.read(kernelConf)
	s.write(kernelConf, "# mine\n")
	s.write(PanelVhost, s.read(PanelVhost)+"# mine\n")
	if err := os.Remove(s.at(jailConf)); err != nil {
		t.Fatal(err)
	}
	if changed := s.listed().Changed; !slices.Equal(slices.Sorted(slices.Values(changed)), []string{jailConf, PanelVhost, kernelConf}) {
		t.Errorf("changed: %q", changed)
	}
	for _, paths := range [][]string{nil, {"/etc/shadow"}, {kernelConf, "/etc/passwd"}, {vhostPath(domain(t, "a.test"))}} {
		if _, err := s.repairFiles(t.Context(), api.FilesRepair{Paths: paths}, func(string) {}); err == nil || s.read(kernelConf) != "# mine\n" {
			t.Errorf("%q: %v", paths, err)
		}
	}
	if _, err := s.repairFiles(t.Context(), api.FilesRepair{Paths: []string{kernelConf, jailConf}}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if s.read(kernelConf) != want || !strings.HasSuffix(s.read(PanelVhost), "# mine\n") {
		t.Error("the wrong files were written")
	}
	if changed := s.listed().Changed; !slices.Equal(changed, []string{PanelVhost}) {
		t.Errorf("changed: %q", changed)
	}
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if _, err := s.repairFiles(t.Context(), api.FilesRepair{Paths: []string{PanelVhost}}, func(string) {}); err == nil || !strings.HasSuffix(s.read(PanelVhost), "# mine\n") {
		t.Errorf("nginx refuses it: %v", err)
	}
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
