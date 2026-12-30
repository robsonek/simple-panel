package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/cloudflare"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// Some files are written again with their present content and one thing changed. That must not
// make the work of somebody a file of the panel, which the next start of the agent replaces, and
// a file that is really still that of an earlier version must not become one of somebody.
func TestANewCertificateDoesNotAdoptAnEdit(t *testing.T) {
	const mine = "    deny 192.0.2.66; # mine\n"
	for name, change := range map[string]func(t *testing.T, s *tlsServer, spec *api.SiteSpec){
		"the first one of Let's Encrypt": func(t *testing.T, s *tlsServer, spec *api.SiteSpec) {
			s.records["a.test"] = ownAddress
			s.tendCertificates(t.Context())
		},
		"an upload": func(t *testing.T, s *tlsServer, spec *api.SiteSpec) {
			chain, key := s.ca.issue(-time.Hour, 365*24*time.Hour, "a.test")
			if res, err := s.upload(*spec, chain, key); err != nil || res.Refusal != "" {
				t.Fatalf("%+v, %v", res, err)
			}
			spec.TLS.Mode = api.TLSCustom
		},
	} {
		for _, byHand := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", changed by hand", false: ", earlier version"}[byHand], func(t *testing.T) {
				s := newTLS(t)
				s.running[nginxService] = true
				s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
				s.write(PanelVhost, string(PanelVhostConf(PanelHost{})))
				s.write("/etc/apt/apt.conf.d/README", "")
				spec := leSite(t, "a.test")
				s.apply(spec)
				path := vhostPath(spec.Domain)
				edited := strings.Replace(s.read(path), "    http2 on;\n", "    http2 on;\n"+mine, 1)
				if edited == s.read(path) {
					t.Fatal("nothing to change")
				}
				if byHand {
					s.write(path, edited)
				} else {
					s.writeAsPanel(path, edited)
				}
				change(t, s, &spec)
				if now := s.read(path); now == edited || !strings.Contains(now, mine) || strings.Contains(now, certificatePath(spec.Domain)) {
					t.Fatalf("the certificate is not in use, or the line is gone:\n%s", now)
				}
				drift := strings.Join(s.status(spec).Drift, "\n")
				if strings.Contains(drift, "earlier version") == byHand {
					t.Errorf("the page says %q", drift)
				}
				s.RenewFiles(t.Context())
				if stays := strings.Contains(s.read(path), mine); stays != byHand {
					t.Errorf("after the next start of the agent, the line is there: %v", stays)
				}
				if byHand {
					return
				}
				if drift := s.status(spec).Drift; len(drift) > 0 {
					t.Errorf("a file of the panel counts as changed: %q", drift)
				}
			})
		}
	}
}

// Without the address of its own repository, the panel keeps the present file.
func TestTheUpdatesFileOfSomebodyIsNotAdopted(t *testing.T) {
	s := installed(t)
	source := "Types: deb\nURIs: https://panel.example/deb\nSuites: trixie\nComponents: main\n"
	s.write(apt.PanelSource, source)
	if !s.RenewFiles(t.Context()) {
		t.Fatalf("%+v", s.renewal)
	}
	edited := s.read(apt.AutomaticConf) + "// mine\n"
	s.write(apt.AutomaticConf, edited)
	s.write(apt.PanelSource, "Types: deb\n")
	s.RenewFiles(t.Context())
	s.write(apt.PanelSource, source)
	s.RenewFiles(t.Context())
	if s.read(apt.AutomaticConf) != edited {
		t.Error("the edit is gone")
	}
	// A change of the mode would write all of it.
	if _, err := s.setUpdatesMode(t.Context(), api.UpdatesMode{Source: api.SourceNginx}, quiet); err == nil || !strings.Contains(err.Error(), "Somebody has changed "+apt.AutomaticConf) || s.read(apt.AutomaticConf) != edited {
		t.Errorf("manual mode: %v", err)
	}
}

// Without the records nobody knows whose a file is that is not as this version writes it. Whoever refuses to replace the work of
// somebody refuses then as well, and the page of a site names it. A file that is right needs no record for that.
func TestAFileWithoutARecordIsNotReplacedWithoutAWord(t *testing.T) {
	shop, blog := phpSite(t, "shop.test"), phpSite(t, "blog.test")
	s := installed(t, shop, blog)
	s.write(apt.PanelSource, "Types: deb\nURIs: https://panel.example/deb\nSuites: trixie\nComponents: main\n")
	if !s.RenewFiles(t.Context()) {
		t.Fatalf("%+v", s.renewal)
	}
	lose := func() { s.mustDo(os.RemoveAll(s.at(writtenDir))) }
	lose()
	if changed := s.status(shop).ByHand; len(changed) > 0 {
		t.Errorf("all files are right, but the page names %q", changed)
	}
	mine := map[string]string{}
	for _, path := range []string{PanelVhost, apt.AutomaticConf, poolPath(shop.User.String())} {
		mine[path] = s.read(path) + "# whose\n"
		s.write(path, mine[path])
	}
	lose()
	wantError(t, s.gate(&api.BasicAuth{User: "ola", Hash: someHash}), rpc.CodeConflict, "somebody has changed "+PanelVhost)
	_, err := s.setUpdatesMode(t.Context(), api.UpdatesMode{Source: api.SourceNginx}, quiet)
	wantError(t, err, rpc.CodeConflict, "Somebody has changed "+apt.AutomaticConf)
	if changed := s.status(shop).ByHand; !slices.Equal(changed, []string{poolPath(shop.User.String())}) {
		t.Errorf("the page names %q", changed)
	}
	if changed := s.status(blog).ByHand; len(changed) > 0 {
		t.Errorf("the page of another site names %q", changed)
	}
	for path, content := range mine {
		if s.read(path) != content {
			t.Errorf("%s was replaced", path)
		}
	}
	// Such a list could let in anybody as Cloudflare.
	s.write(cloudflareRanges, string(cloudflareFiles(testRanges("198.51.100.0/24"))[0].data))
	lose()
	s.mustDo(os.RemoveAll(s.at(cloudflareList)))
	if ranges := s.cloudflare(); !slices.Equal(ranges, cloudflare.BuiltIn()) {
		t.Errorf("the list of nobody is believed: %v", ranges)
	}
}

// A file that is gone is named as missing and not as changed, and one that leaves mail() to the server is right as it is.
func TestThePageNamesNothingThatNobodyHasChanged(t *testing.T) {
	shop := phpSite(t, "shop.test")
	user := shop.User.String()
	s := newServer(t)
	for _, program := range []string{"fpm", "cli"} {
		s.write("/etc/php/8.3/"+program+"/php.ini", "sendmail_path = /usr/bin/msmtp -t\n")
	}
	s.apply(shop)
	if strings.Contains(s.read(poolPath(user)), mailProgram(user)) {
		t.Fatal("the site does not use the mail of the server")
	}
	s.mustDo(os.RemoveAll(s.at(writtenDir)))
	if changed := s.status(shop).ByHand; len(changed) > 0 {
		t.Errorf("without the records it names %q", changed)
	}
	s.apply(shop)
	s.mustDo(os.Remove(s.at(poolPath(user))))
	if state := s.status(shop); len(state.ByHand) > 0 || len(state.Drift) == 0 {
		t.Errorf("of a file that is gone it says: by hand %q, drift %q", state.ByHand, state.Drift)
	}
}

func TestApplyingASiteLeavesTheFilesOfTheServer(t *testing.T) {
	shop := phpSite(t, "shop.test")
	s := installed(t, shop)
	s.write(kernelConf, "# mine\n")
	s.write(ptraceScope, "0\n")
	if s.apply(shop); s.read(kernelConf) != "# mine\n" {
		t.Error("the settings of the kernel that somebody has changed were replaced")
	}
	if s.read(ptraceScope) != "1\n" {
		t.Error("what keeps sites apart is not enforced any more")
	}
}

// The page names what goes before, and the job when it goes.
func TestApplyingSaysWhatItReplaces(t *testing.T) {
	shop := phpSite(t, "shop.test")
	s := installed(t, shop)
	path := vhostPath(shop.Domain)
	if got := s.status(shop); len(got.ByHand) > 0 || got.Applied != shop.Fingerprint() {
		t.Errorf("before: %+v", got)
	}
	s.write(path, s.read(path)+"# mine\n")
	if got := s.status(shop); !slices.Equal(got.ByHand, []string{path}) {
		t.Errorf("changed: %+v", got)
	}
	_, uid, err := s.createdSite(shop.Domain)
	if err != nil {
		t.Fatal(err)
	}
	limits := sshLimits(uid).path
	s.write(limits, s.read(limits)+"# mine\n")
	if got := s.status(shop); !slices.Equal(got.ByHand, []string{path, limits}) {
		t.Errorf("changed: %+v", got)
	}
	var said []string
	if _, err := s.applyCertified(t.Context(), shop, func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.Join(said, "\n"), "Replacing what somebody has changed by hand in "+path); n != 1 {
		t.Errorf("said %d times: %q", n, said)
	}
	if strings.Contains(s.read(path), "# mine") || len(s.status(shop).ByHand) > 0 {
		t.Error("the change is still there")
	}
}

// Every attempt records what it is about to write. The file that comes back each time stays one
// of the panel, and the work of somebody does not become one.
func TestFailedAttemptsDoNotForgetTheFileOfThePanel(t *testing.T) {
	for _, byHand := range []bool{false, true} {
		shop := phpSite(t, "shop.test")
		s := installed(t, shop)
		path := poolPath(shop.User.String())
		if byHand {
			s.write(path, s.read(path)+"; mine\n")
		}
		present := s.read(path)
		s.fail["restart "+fpmUnit(shop.User.String())], s.fail["reload "+fpmUnit(shop.User.String())] = "no", "no"
		for i := range 3 * keptHashes {
			next := shop
			php := *shop.PHP
			php.MaxChildren, next.PHP = 6+i, &php
			if _, err := s.applyCertified(t.Context(), next, quiet); err == nil {
				t.Fatal("no error")
			}
		}
		if s.read(path) != present {
			t.Fatal("not rolled back")
		}
		if same, err := s.untouched(file{path: path}); err != nil || same == byHand {
			t.Errorf("changed by hand: %v, but it counts as untouched: %v, %v", byHand, same, err)
		}
		if known, err := s.hashesOf(path); err != nil || len(known) > keptHashes {
			t.Errorf("%d hashes, %v", len(known), err)
		}
	}
}

func TestLinesOfCronAreTakenOutWithoutAdoptingTheRest(t *testing.T) {
	for _, byHand := range []bool{true, false} {
		s := newServer(t)
		const path = crontabDir + "/x"
		const table = "# table\n* * * * * root start one\n* * * * * root start two\n"
		s.writeAsPanel(path, "something else")
		if byHand {
			s.write(path, table)
		} else {
			s.writeAsPanel(path, table)
		}
		if err := s.dropCronLines(path, []string{"one"}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(s.read(path), "one") || !strings.Contains(s.read(path), "two") {
			t.Fatalf("%s", s.read(path))
		}
		if same, err := s.untouched(file{path: path}); err != nil || same == byHand {
			t.Errorf("changed by hand: %v, but untouched: %v, %v", byHand, same, err)
		}
	}
}

// The list of Cloudflare is fetched every day. One that somebody has added to stays.
func TestTheListOfCloudflareIsNotReadBackFromAnEditedFile(t *testing.T) {
	s := installed(t)
	lists := map[bool]string{}
	for _, r := range cloudflare.BuiltIn() {
		lists[r.Addr().Is4()] += r.String() + "\n"
	}
	s.download = func(_ context.Context, url string) (string, error) {
		return lists[strings.HasSuffix(url, "/ips-v4/")], nil
	}
	refresh := func(old, now string) {
		t.Helper()
		lists[true] = strings.Replace(lists[true], old, now, 1)
		if _, _, err := s.refreshCloudflare(t.Context()); err != nil || !strings.Contains(s.read(cloudflareTrust), now) {
			t.Fatalf("%v\n%s", err, s.read(cloudflareTrust))
		}
	}
	refresh("131.0.72.0/22", "198.51.100.0/24")
	edited := s.read(cloudflareRanges) + "192.0.2.0/24 1;\n"
	s.write(cloudflareRanges, edited)
	for range 2 {
		s.RenewFiles(t.Context())
		if changed := s.listed().Changed; s.read(cloudflareRanges) != edited || len(changed) != 1 || changed[0].Path != cloudflareRanges {
			t.Errorf("changed %+v:\n%s", changed, s.read(cloudflareRanges))
		}
		if strings.Contains(s.read(cloudflareTrust), "192.0.2.0/24") {
			t.Error("the edit of one file went into the other")
		}
		refresh("198.51.100.0/24", "203.0.113.0/24")
	}
}

// What the panel reads back from its own file, because it is a setting of the server, stays with
// a new version: the name servers of nginx.
func TestARenewalKeepsTheNameServersOfSomebody(t *testing.T) {
	s := installed(t)
	edited := strings.Replace(s.read(nginxConf), "resolver 127.0.0.53;", "resolver 192.0.2.53;", 1)
	if edited == s.read(nginxConf) {
		t.Fatal("nothing to change")
	}
	s.write(nginxConf, edited)
	s.RenewFiles(t.Context())
	s.outdate(nginxConf)
	if s.RenewFiles(t.Context()); s.read(nginxConf) != edited {
		t.Errorf("%s", s.read(nginxConf))
	}
}

// Applying cron jobs restarts PHP if it does not share their limits, for which an old unit is
// replaced, but not that of somebody.
func TestCronJobsLeaveTheUnitOfPHP(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	user := spec.User.String()
	unit, path := fpmUnit(user)+".service", servicePath(user)
	edited := s.read(path) + "# mine\n"
	s.write(path, edited)
	s.reset()
	if err := s.applyCron(spec, cronJob(t, 1, "* * * * *", "true", true)); err != nil || s.read(path) != edited || slices.Contains(s.lines(), systemctl+" restart "+unit) {
		t.Errorf("%v, ran %q\n%s", err, s.lines(), s.read(path))
	}
}

// The limits of a site are the usual thing that somebody changes. Nothing but applying the site
// replaces them, and nothing leaves a site without any.
func TestLimitsOfSomebodyStay(t *testing.T) {
	const mine = "# mine\n"
	for name, tt := range map[string]struct {
		path func(user string, uid int) string
		do   func(t *testing.T, s *sshServer, spec api.SiteSpec)
	}{
		"SSH at the start of the agent": {
			func(_ string, uid int) string { return sshLimitsPath(uid) },
			func(t *testing.T, s *sshServer, _ api.SiteSpec) {
				if err := s.updateSSH(t.Context()); err != nil {
					t.Error(err)
				}
			},
		},
		"SSH with another key": {
			func(_ string, uid int) string { return sshLimitsPath(uid) },
			func(t *testing.T, s *sshServer, spec api.SiteSpec) {
				s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
			},
		},
		"the slice with a cron job": {
			func(user string, _ int) string { return slicePath(user) },
			func(t *testing.T, s *sshServer, spec api.SiteSpec) {
				s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
			},
		},
		"the slice, and PHP moves into it": {
			func(user string, _ int) string { return slicePath(user) },
			func(t *testing.T, s *sshServer, spec api.SiteSpec) {
				unit := fpmUnit(spec.User.String()) + ".service"
				s.shown[unit] = "ControlGroup=/system.slice/" + unit + "\n"
				s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
			},
		},
		"the script of all cron jobs": {
			func(string, int) string { return cronScript },
			func(t *testing.T, s *sshServer, spec api.SiteSpec) {
				s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true), cronJob(t, 2, "@weekly", "true", true))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSSHServer(t)
			s.write("/etc/cron.d/.placeholder", "")
			s.write("/usr/bin/php8.3", "")
			spec := phpSite(t, "a.test")
			s.apply(spec)
			s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
			path := tt.path(spec.User.String(), 20000)
			want := s.read(path)
			s.write(path, want+mine)
			if tt.do(t, s, spec); s.read(path) != want+mine {
				t.Errorf("the change is gone:\n%s", s.read(path))
			}
			if err := os.Remove(s.at(path)); err != nil {
				t.Fatal(err)
			}
			tt.do(t, s, spec)
			if ok, err := s.exists(path); err != nil || !ok || s.read(path) != want {
				t.Errorf("the site is without its limits: %v", err)
			}
			s.write(path, want+mine)
			if s.apply(spec); s.read(path) != want {
				t.Error("applying the site does not write it again")
			}
		})
	}
}

// Somebody has changed the timer since a change of it was cut off.
func TestTheTimerOfLogrotateStays(t *testing.T) {
	s := installed(t)
	if err := s.mark(rotationMarker, markApply); err != nil {
		t.Fatal(err)
	}
	edited := s.read(rotationTimer) + "# mine\n"
	s.write(rotationTimer, edited)
	if !s.RenewFiles(t.Context()) || s.read(rotationTimer) != edited {
		t.Errorf("%+v\n%s", s.renewal, s.read(rotationTimer))
	}
	if kind, err := s.unfinished(rotationMarker); err != nil || kind != "" {
		t.Errorf("not finished: %q, %v", kind, err)
	}
}

// A server that has the list only in the file of nginx gets it in one of its own at once.
func TestTheListOfCloudflareDoesNotWaitForNews(t *testing.T) {
	s := installed(t)
	lists := map[bool]string{}
	for _, r := range testRanges("198.51.100.0/24") {
		lists[r.Addr().Is4()] += r.String() + "\n"
	}
	s.download = func(_ context.Context, url string) (string, error) {
		return lists[strings.HasSuffix(url, "/ips-v4/")], nil
	}
	refresh := func() {
		t.Helper()
		if _, _, err := s.refreshCloudflare(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	for name, lose := range map[string]func(){
		"missing": func() {
			if err := os.Remove(s.at(cloudflareList)); err != nil {
				t.Fatal(err)
			}
		},
		"damaged": func() { s.write(cloudflareList, "{") },
		"empty":   func() { s.write(cloudflareList, "[]") },
	} {
		lose()
		if s.reset(); s.RenewFiles(t.Context()) {
			refresh()
		}
		if ranges := s.cloudflare(); !strings.Contains(s.read(cloudflareList), "198.51.100.0/24") || len(ranges) != len(testRanges("198.51.100.0/24")) {
			t.Errorf("%s: %s", name, s.read(cloudflareList))
		}
		if len(s.acts()) > 0 {
			t.Errorf("%s: ran %q", name, s.acts())
		}
	}
}

// A restore of the databases is not about the configuration, and undoing one is about nothing that
// was not there before. Only applying the site and a restore of all of it replace the work of
// somebody, as the question for that says.
func TestARestoreLeavesTheConfigurationOfSomebodyAlone(t *testing.T) {
	const mine = "# mine\n"
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	paths := []string{vhostPath(spec.Domain), poolPath(user), servicePath(user), slicePath(user), sshLimitsPath(20000), cronTablePath(user), filepath.Join(unitDir, cronUnit(user, 1))}
	for name, tt := range map[string]struct {
		options  RestoreOptions
		refuse   string // by MariaDB
		replaces bool
	}{
		"the databases":        {RestoreOptions{Databases: true}, "", false},
		"the files":            {RestoreOptions{Files: true}, "", false},
		"all of it":            {RestoreOptions{}, "", true},
		"all, chosen as such":  {RestoreOptions{Files: true, Databases: true}, "", true},
		"undone":               {RestoreOptions{Databases: true}, "CREATE PROCEDURE p", false},
		"a whole one, undone":  {RestoreOptions{}, "CREATE PROCEDURE p", false},
		"undone by the agent ": {RestoreOptions{}, "`sp-new-shop`.`orders` TO", false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, m := changedShopWithBackups(t)
			s.write("/etc/cron.d/.placeholder", "")
			s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
			want := map[string]string{}
			for _, path := range paths {
				want[path] = s.read(path)
				s.write(path, want[path]+mine)
			}
			m.fail = tt.refuse
			tt.options.Site = spec.Domain
			err := s.Restore(t.Context(), tt.options, quiet)
			if (err != nil) != (tt.refuse != "") {
				t.Fatalf("%v", err)
			}
			m.fail = ""
			if err := s.finishRestores(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				if got := s.read(path); (got == want[path]) != tt.replaces || !tt.replaces && got != want[path]+mine {
					t.Errorf("%s:\n%s", path, got)
				}
			}
			if s.apply(spec); s.read(cronTablePath(user)) != want[cronTablePath(user)] || s.read(vhostPath(spec.Domain)) != want[vhostPath(spec.Domain)] {
				t.Error("applying the site does not write them again")
			}
		})
	}
}

// Whoever deletes or empties the table of cron wants no job to start. A restore that is not about the
// configuration does not bring them back, and neither does undoing one, also after a crash.
func TestARestoreLeavesATableOfCronWithoutJobsAlone(t *testing.T) {
	spec := phpSite(t, "a.test")
	table := cronTablePath(spec.User.String())
	for state, change := range map[string]func(s *server){
		"deleted":        func(s *server) { s.mustRemove(table) },
		"empty":          func(s *server) { s.write(table, "") },
		"only a comment": func(s *server) { s.write(table, "# stopped for now\n") },
	} {
		for name, tt := range map[string]struct {
			options RestoreOptions
			refuse  string
			back    bool
		}{
			"the databases": {RestoreOptions{Databases: true}, "", false},
			"the files":     {RestoreOptions{Files: true}, "", false},
			"all of it":     {RestoreOptions{}, "", true},
			"undone":        {RestoreOptions{}, "`sp-new-shop`.`orders` TO", false},
		} {
			name = state + ", " + name
			s, _, m := changedShopWithBackups(t)
			s.write("/etc/cron.d/.placeholder", "")
			s.mustApplyCron(spec, cronJob(t, 1, "@daily", "true", true))
			full := s.read(table)
			change(s)
			look := func() string {
				if !s.has(table) {
					return "deleted"
				}
				return "is there: " + s.read(table)
			}
			before, drift := look(), s.status(spec).Drift
			m.fail = tt.refuse
			tt.options.Site = spec.Domain
			if err := s.Restore(t.Context(), tt.options, quiet); (err != nil) != (tt.refuse != "") {
				t.Fatalf("%s: %v", name, err)
			}
			m.fail = ""
			if err := s.finishRestores(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := look(); tt.back && got != "is there: "+full || !tt.back && got != before {
				t.Errorf("%s: the table %s", name, got)
			}
			if got := s.status(spec).Drift; !tt.back && !slices.Equal(got, drift) {
				t.Errorf("%s: the page says %q, before it was %q", name, got, drift)
			}
			if s.apply(spec); look() != "is there: "+full {
				t.Errorf("%s: applying the site does not write it again", name)
			}
		}
	}
}

// A record without a hash is not the same as none: something has happened to it, so nobody knows
// whose file that is.
func TestADamagedRecordProtectsTheFile(t *testing.T) {
	s := installed(t)
	want := s.read(kernelConf)
	for _, record := range []string{"", "\n", "not a hash\n"} {
		s.write(kernelConf, "# mine\n")
		s.write(writtenPath(kernelConf), record)
		if s.RenewFiles(t.Context()); s.read(kernelConf) != "# mine\n" {
			t.Errorf("%q: the file is gone", record)
		}
		if got := changedPaths(s.listed()); !slices.Equal(got, []string{kernelConf}) {
			t.Errorf("%q: shown %q", record, got)
		}
		hash, err := s.presentHash(kernelConf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.repairFiles(t.Context(), api.FilesRepair{Files: []api.ChangedFile{{Path: kernelConf, Hash: hash}}}, quiet); err != nil || s.read(kernelConf) != want || len(s.listed().Changed) > 0 {
			t.Errorf("%q: %v, %+v", record, err, s.listed())
		}
	}
}

// Nor is a journal without a site no journal.
func TestADamagedJournalIsNoEndOfARestore(t *testing.T) {
	s, _, _ := backupServer(t)
	site := domain(t, "a.test")
	for _, journal := range []string{"{}", "null", `{"Site":"b.test","Phase":"done"}`, "", `{"Site":"a.te`, `{"Site":7}`} {
		path := journalDir(site) + "/" + journalFile
		s.write(path, journal)
		_, loading := s.loadJournal(site)
		shop, err := ident.ParseDBName("shop")
		if err != nil {
			t.Fatal(err)
		}
		_, _, reserving := s.reservedFor("shop", shop, nil)
		for name, err := range map[string]error{"the site": loading, "the agent": s.finishRestores(t.Context()), "the databases": reserving} {
			if err == nil || !strings.Contains(err.Error(), path+" is damaged") || !strings.Contains(err.Error(), "delete it if none is") {
				t.Errorf("%q, %s: %v", journal, name, err)
			}
		}
		if _, err := s.applyCertified(t.Context(), phpSite(t, "a.test"), quiet); err == nil {
			t.Errorf("%s: the site was applied", journal)
		}
	}
}

// Nearly always, Cloudflare publishes just what the program has already. A new server must not get
// its first alarm from that.
func TestTheUsualListOfCloudflareIsNoAlarm(t *testing.T) {
	s := installed(t)
	lists := map[bool]string{}
	for _, r := range cloudflare.BuiltIn() {
		lists[r.Addr().Is4()] = r.String() + "\n" + lists[r.Addr().Is4()] // in another order
	}
	s.download = func(_ context.Context, url string) (string, error) {
		return lists[strings.HasSuffix(url, "/ips-v4/")], nil
	}
	for range 2 {
		if _, _, err := s.refreshCloudflare(t.Context()); err != nil {
			t.Fatal(err)
		}
		if list := s.listed(); len(list.Notes)+len(list.Problems)+len(list.Changed) > 0 {
			t.Errorf("after the first look: %+v", list)
		}
	}
	// There is news, and later it is as before again.
	builtIn := lists[true]
	for _, now := range []string{strings.Replace(builtIn, "131.0.72.0/22", "198.51.100.0/24", 1), builtIn} {
		lists[true] = now
		if _, _, err := s.refreshCloudflare(t.Context()); err != nil {
			t.Fatal(err)
		}
		if list := s.listed(); len(list.Notes)+len(list.Problems)+len(list.Changed) > 0 {
			t.Errorf("after news: %+v", list)
		}
	}
}

// The agent runs before the setup has got to nginx. The next look must not take a day.
func TestCloudflareIsAskedSoonAfterTheSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		conf := s.read(nginxConf)
		s.mustRemove(nginxConf)
		var asked atomic.Int32
		s.download = func(context.Context, string) (string, error) { asked.Add(1); return "", errors.New("no") }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s.KeepCloudflare(ctx); close(done) }()
		time.Sleep(10 * time.Minute)
		if asked.Load() > 0 {
			t.Error("asked although nothing needs the list yet")
		}
		s.write(nginxConf, conf)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if asked.Load() == 0 {
			t.Error("not asked after the setup")
		}
		cancel()
		<-done
	})
}

// A version can bring a new file, and the change that writes it can fail. The next look must not
// take the file for one that somebody has deleted.
func TestANewFileThatIsTakenBackIsWrittenLater(t *testing.T) {
	s := newServer(t)
	fresh, old := file{path: unitDir + "/new.service", data: []byte("new\n"), mode: 0o644}, file{path: unitDir + "/old.service", data: []byte("new\n"), mode: 0o644}
	s.writeAsPanel(old.path, "old\n")
	try := func(activate error) error {
		c, err := s.newChange(gently(t.Context()), "x", fresh, old)
		if err != nil {
			t.Fatal(err)
		}
		if !c.pending() {
			return nil
		}
		return c.commit(func() error { return activate }, func() error { return nil }, func(_ context.Context, restore func() error) error { return restore() })
	}
	if err := try(errors.New("no")); err == nil {
		t.Fatal("no error")
	}
	if known, err := s.hashesOf(fresh.path); err != nil || len(known) > 0 {
		t.Errorf("a record of a file that nobody has: %q, %v", known, err)
	}
	if known, err := s.hashesOf(old.path); err != nil || len(known) != 2 || s.read(old.path) != "old\n" {
		t.Errorf("the other file: %q, %v", known, err)
	}
	if err := try(nil); err != nil || s.read(fresh.path) != "new\n" || s.read(old.path) != "new\n" {
		t.Errorf("the next look: %v", err)
	}

	// Somebody deletes it. A change that replaces that, and is taken back, is no reason to forget it.
	if err := os.Remove(s.at(fresh.path)); err != nil {
		t.Fatal(err)
	}
	c, err := s.newChange(t.Context(), "x", fresh)
	if err != nil || !c.pending() {
		t.Fatal(err)
	}
	if err := c.commit(func() error { return errors.New("no") }, func() error { return nil }, func(_ context.Context, restore func() error) error { return restore() }); err == nil {
		t.Fatal("no error")
	}
	if err := try(nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.exists(fresh.path); ok || err != nil {
		t.Errorf("what somebody has deleted was written again without a word: %v", err)
	}

	// The server was cut off between the record and the file.
	for name, tt := range map[string]struct {
		record      string
		interrupted bool
		want        bool
	}{
		"cut off":                    {"new\n", true, true},
		"deleted":                    {"new\n", false, false},
		"deleted by somebody before": {"earlier\n", true, false},
	} {
		if err := s.remove(fresh.path); err != nil {
			t.Fatal(err)
		}
		if err := s.recordWritten(fresh.path, []byte(tt.record)); err != nil {
			t.Fatal(err)
		}
		if tt.interrupted {
			if err := s.mark("x", markApply); err != nil {
				t.Fatal(err)
			}
		}
		if err := try(nil); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.exists(fresh.path); err != nil || ok != tt.want {
			t.Errorf("%s: written again: %v, %v", name, ok, err)
		}
	}
}
