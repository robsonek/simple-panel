package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
)

// hide hides what the dashboard has with this title, with a code.
func (p *serverPanel) hide(title string) response {
	p.t.Helper()
	for n := range p.get("/").nodes() {
		if n.Data != "form" || attr(n, "action") != "/warnings/hide" || !strings.Contains(textOf(n), title) {
			continue
		}
		fields := url.Values{}
		for input := range n.Descendants() {
			if name := attr(input, "name"); name != "" {
				fields.Add(name, attr(input, "value"))
			}
		}
		return p.submit("/warnings/hide", fields)
	}
	p.t.Fatalf("nothing hides %q", title)
	return response{}
}

func hiddenIn(r status.Report) (keys []string) {
	for _, p := range r.Problems {
		if p.Hidden {
			keys = append(keys, p.Key)
		}
	}
	return keys
}

func TestAWarningCanBeHidden(t *testing.T) {
	p := newServerPanel(t)
	p.backups = api.BackupList{}
	p.firewall.Active = false
	wantText(t, "both", p.get("/"), "This server makes no backups", "The firewall is off")
	question := p.hide("makes no backups")
	wantText(t, "the question", question, "Hide the warning", "This hides the warning: ", "You get no mail about it until it is over and comes back, or gets worse.")
	if keys := hiddenIn(p.serverReport()); len(keys) > 0 {
		t.Errorf("hidden without a code: %q", keys)
	}
	if res := p.confirm(question); !res.redirectsTo("/") {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	home := p.get("/")
	wantText(t, "one is hidden", home, "Hidden: 1", "Show again", "The firewall is off")
	if got := shownOn(home); len(got) != 1 || !strings.Contains(got[0], "firewall") {
		t.Errorf("shown: %q", got)
	}
	r := p.serverReport()
	if keys := hiddenIn(r); !slices.Equal(keys, []string{"backup-none"}) || len(r.Problems) != 2 || r.ExitCode() != 1 {
		t.Errorf("%+v", r.Problems)
	}
	p.firewall.Active = true
	if r := p.serverReport(); r.ExitCode() != 0 || len(r.Problems) != 1 {
		t.Errorf("a hidden one counts: %d, %+v", r.ExitCode(), r.Problems)
	}
	home = p.get("/")
	if wantText(t, "only that", home, "Nothing needs you right now."); strings.Contains(home.text(), "is in order") {
		t.Error("all is in order, although there is no backup")
	}
	// It needs no code to have it back.
	if res := p.submit("/warnings/show", home.form("/warnings/show")); !res.redirectsTo("/") {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if home := p.get("/"); strings.Contains(home.text(), "Hidden:") || len(shownOn(home)) != 1 {
		t.Errorf("shown again: %s", home.text())
	}
}

// What is hidden is this one thing: not another name, not a danger if it was a warning, and nothing after it was over.
func TestWhatEndsHiding(t *testing.T) {
	p := newServerPanel(t)
	hides := func(title string) {
		t.Helper()
		if res := p.confirm(p.hide(title)); !res.redirectsTo("/") {
			t.Fatalf("%d %s", res.StatusCode, res.text())
		}
	}
	wants := func(when string, want ...string) {
		t.Helper()
		if keys := hiddenIn(p.serverReport()); !slices.Equal(keys, want) {
			t.Errorf("%s: %q is hidden, want %q", when, keys, want)
		}
	}
	look := func() {
		t.Helper()
		if err := p.forgetHidden(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	disk := &p.status.Disks[0]
	disk.Percent = 91
	hides("The disk with / is 91% full")
	disk.Percent = 92
	look()
	wants("a little more", "disk-full")
	disk.Percent = 96
	wants("urgent")
	disk.Percent = 91
	wants("a warning again", "disk-full")
	// Nobody knows for a while, and then it is over.
	p.silent[api.OpServerStatus] = true
	look()
	for _, op := range opsOfReport {
		p.silent[op] = true
	}
	look()
	clear(p.silent)
	wants("known again", "disk-full")
	disk.Percent = 40
	ctx, end := context.WithCancel(t.Context())
	var keeps sync.WaitGroup
	keeps.Go(func() { KeepHidden(ctx, p.reportDeps()) }) // which looks at once
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if hidden, err := p.Store.HiddenProblems(t.Context()); err != nil || len(hidden) == 0 {
			break
		}
	}
	end()
	keeps.Wait()
	disk.Percent = 91
	wants("over, and back")

	// Hidden as a danger, it is shown once more as a warning, and hidden when it is as bad as it was.
	disk.Percent = 96
	hides("The disk with / is 96% full")
	disk.Percent = 91
	look()
	wants("better")
	disk.Percent = 96
	wants("worse again, as it was hidden", "disk-full")
	disk.Percent = 40

	// Another name in the same warning.
	p.files.Notes = []string{"One thing"}
	hides("files")
	wants("one note", "files-attention")
	p.files.Notes = append(p.files.Notes, "Another")
	wants("a second one")
}

// What somebody has hidden hides nothing else, also if that is about the same thing.
func TestHidingHidesNothingElse(t *testing.T) {
	for name, tt := range map[string]struct {
		first, then func(p *serverPanel)
		title       string // of the first one
	}{
		"another package is held back": {func(p *serverPanel) { p.updates.Kept, p.updates.KeptSince = []string{"foo"}, p.time.Add(-5*day) },
			func(p *serverPanel) { p.updates.Kept = []string{"foo", "openssl"} }, "foo"},
		"another one waits for days": {func(p *serverPanel) { p.updates.Overdue, p.updates.OverdueSince = []string{"foo"}, p.time.Add(-5*day) },
			func(p *serverPanel) { p.updates.Overdue = []string{"foo", "openssl"} }, "Security updates"},
		"a repository was changed": {func(p *serverPanel) {
			p.updates.Problems = []api.SourceProblem{{Source: api.SourceSury, Message: "no answer"}}
		},
			func(p *serverPanel) { p.source(api.SourceSury).Altered = "/etc/apt/sources.list.d/x.sources" }, "PHP"},
		"another package needs a restart": {func(p *serverPanel) { p.status.Reboot = &api.RebootNeeded{Packages: []string{"dbus"}} },
			func(p *serverPanel) { p.status.Reboot.Packages = []string{"dbus", "linux-image-amd64"} }, "restarted"},
		"another note about files": {func(p *serverPanel) { p.files.Notes = []string{"One thing"} },
			func(p *serverPanel) { p.files.Notes = []string{"One thing", "Another"} }, "files"},
		"the service does not run any more": {func(p *serverPanel) { p.services.Services[1].Disabled = true },
			func(p *serverPanel) { p.services.Services[1].State = api.ServiceOff }, "MariaDB"},
		"SSH listens elsewhere": {func(p *serverPanel) { p.status.SSH.Stale = true },
			func(p *serverPanel) { p.status.SSH.OtherPort = true }, "SSH server"},
		"the disk is full": {func(p *serverPanel) { p.status.Disks[0].Percent = 96 },
			func(p *serverPanel) { p.status.Disks[0].Percent = 99 }, "96% full"},
		"another site did not start without rules": {func(p *serverPanel) { p.status.NetworkWaited = "a.example" },
			func(p *serverPanel) { p.status.NetworkWaited = "a.example, b.example" }, "with the server"},
	} {
		p := newServerPanel(t)
		tt.first(p)
		p.confirm(p.hide(tt.title))
		if r := p.serverReport(); r.ExitCode() != 0 || len(hiddenIn(r)) != 1 {
			t.Errorf("%s: at first %+v", name, r.Problems)
		}
		tt.then(p)
		if r := p.serverReport(); r.ExitCode() != 1 {
			t.Errorf("%s: %+v", name, r.Problems)
		}
	}
}

// Right after a start, nobody knows yet whether the clock is set, and the agent may not answer.
func TestHiddenBeforeTheAgentKnows(t *testing.T) {
	p := newServerPanel(t)
	p.settings.ClockSynced, p.status.SSH.Exceptions = false, []string{"a line"}
	p.confirm(p.hide("clock"))
	p.confirm(p.hide("makes exceptions"))
	p.settings.ClockKnown, p.settings.ClockSoon, p.silent[api.OpServerStatus] = false, true, true
	if err := p.forgetHidden(t.Context()); err != nil {
		t.Fatal(err)
	}
	if hidden, err := p.Store.HiddenProblems(t.Context()); err != nil || len(hidden) != 2 {
		t.Errorf("%v, %v", hidden, err)
	}
}

// The same thing has the same name, whatever a program says about it this time.
func TestTheSameIsHiddenWithOtherWords(t *testing.T) {
	p := newServerPanel(t)
	p.files.Problems = []string{"MariaDB: 2026-12-30 21:04:11 0 [ERROR] unknown variable"}
	p.files.Notes = []string{"The cron daemon may not know every change. What was in the way: process 7"}
	p.confirm(p.hide("could not be written"))
	p.confirm(p.hide("not as it should be"))
	p.files.Problems[0], p.files.Notes[0] = "MariaDB: 2026-12-31 03:04:11 0 [ERROR] unknown variable", "The cron daemon may not know every change. What was in the way: process 8"
	if r := p.serverReport(); r.ExitCode() != 0 || !slices.Equal(hiddenIn(r), []string{"files-outdated", "files-attention"}) {
		t.Errorf("%+v", r.Problems)
	}
}

// A site that a warning about backups names is hidden by its name, and stays so while nobody can tell how it is, and while
// nothing at all can be saved in the place.
func TestAHiddenSiteWithoutABackup(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	local := &p.backups.Places[0]
	failing := api.BackupSite{Domain: site.Spec.Domain, Error: "a table", LastSuccess: local.LastSuccess}
	local.Failing, local.Sites = []api.BackupSite{failing}, []api.BackupSite{failing}
	p.confirm(p.hide("a.example"))
	wants := func(when string) {
		t.Helper()
		if err := p.forgetHidden(t.Context()); err != nil {
			t.Fatal(err)
		}
		if hidden, err := p.Store.HiddenProblems(t.Context()); err != nil || !hidden[store.HiddenProblem{Key: "backup-failed", Name: "a.example", Level: "warning"}] {
			t.Errorf("%s: %v, %v", when, hidden, err)
		}
	}
	wants("at first")
	local.Site = &failing // which the agent only says if it is asked about this site
	if r := p.siteReport(site.Spec.Domain, false); !slices.Equal(hiddenIn(r), []string{"backup-failed"}) || r.ExitCode() != 0 {
		t.Errorf("the report about the site: %d, %+v", r.ExitCode(), r.Problems)
	}
	local.Site = nil
	p.broken["a.example"] = api.SiteBusy
	local.Failing = nil
	wants("it is being changed")
	delete(p.broken, "a.example")
	local.Failing, local.Error, local.Own = []api.BackupSite{failing}, "no key", &api.PlaceItself{LastSuccess: local.LastSuccess, Error: "no key", Whole: true}
	wants("nothing can be saved there")
}

// Several sites with the same trouble are one row, and each of them is hidden by itself.
func TestOneOfSeveralAlikeIsHidden(t *testing.T) {
	for _, danger := range []bool{false, true} {
		p := newServerPanel(t)
		for _, name := range []string{"a.example", "b.example", "c.example"} {
			site := p.activeSite(name)
			ends := map[bool]time.Time{false: p.time.Add(day), true: p.time.Add(-day)}[danger]
			p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: ends})
		}
		forms := func() int { return strings.Count(p.get("/").body, `action="/warnings/hide"`) }
		if forms() != 3 {
			t.Errorf("danger %t: %d buttons, not one for each site", danger, forms())
		}
		question := p.hide("b.example")
		if strings.Contains(question.text(), "a.example") {
			t.Errorf("danger %t: %s", danger, question.text())
		}
		p.confirm(question)
		if shown := strings.Join(shownOn(p.get("/")), " "); forms() != 2 || !strings.Contains(shown, "a.example") || strings.Contains(shown, "b.example") || !strings.Contains(shown, "c.example") {
			t.Errorf("danger %t: shown %s", danger, shown)
		}
	}
}

// Root reads the same about a single site, and its user learns nothing of what somebody has hidden.
func TestHiddenInTheReportOfASite(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceFailed})
	p.confirm(p.hide("a.example"))
	for owner, want := range map[bool][]string{false: {"service-down"}, true: nil} {
		if r := p.siteReport(site.Spec.Domain, owner); !slices.Equal(hiddenIn(r), want) || len(r.Problems) == 0 {
			t.Errorf("for its user: %t: %+v", owner, r.Problems)
		}
	}
}

// Whoever has turned the backups off, as the documentation says, can hide each of the warnings about that.
func TestWhoWantsNoBackups(t *testing.T) {
	p := newServerPanel(t)
	had := p.activeSite("a.example").Spec.Domain
	p.activeSite("new.example")
	last := p.time.Add(-20 * 24 * time.Hour)
	p.backups = api.BackupList{Ready: true, Hours: 24, Places: []api.BackupPlace{{Name: api.BackupLocal, Address: "/x", LastRun: last, LastSuccess: last, Checked: p.time.Add(-24 * time.Hour), Since: last, Sites: []api.BackupSite{{Domain: had, LastSuccess: last}}}}}
	for _, title := range []string{"No backup is scheduled", "On this server: no recent backup", "The backups are only on this server"} {
		p.confirm(p.hide(title))
	}
	// If the place is damaged as well, only that is new: its backups are no newer because of it.
	p.backups.Places[0].CheckError = "a pack is missing"
	if err := p.forgetHidden(t.Context()); err != nil {
		t.Fatal(err)
	}
	if shown := shownOn(p.get("/")); len(shown) != 1 {
		t.Errorf("damaged: %q", shown)
	}
	p.backups.Places[0].CheckError = ""
	home, r := p.get("/"), p.serverReport()
	wantText(t, "nothing is left", home, "Nothing needs you right now.", "Hidden: 3")
	if shown := shownOn(home); len(shown) > 0 || r.ExitCode() != 0 || len(r.Problems) != 3 {
		t.Errorf("%q, exit code %d, %+v", shown, r.ExitCode(), r.Problems)
	}
}

// What would hide others has no button, and if it cannot be read what is hidden, all is shown.
func TestWhatCannotBeHidden(t *testing.T) {
	p := newServerPanel(t)
	p.notify.Stopped = true
	p.backups.Places[0].CheckError = "no answer"
	p.status.Unguarded, p.status.NetworkProblem = []api.Unguarded{{About: api.UnguardedKernel, What: "one"}}, "no nft"
	if page := p.get("/"); len(shownOn(page)) != 4 || strings.Contains(page.body, "/warnings/hide") {
		t.Errorf("mails that do not go out, a place that may be damaged, or sites that may not be kept from each other can be hidden: %s", page.text())
	}
	p.status.Unguarded, p.status.NetworkProblem = nil, ""
	p.notify.Stopped, p.backups = false, api.BackupList{}
	p.confirm(p.hide("makes no backups"))
	db, err := sql.Open("sqlite", p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("ALTER TABLE hidden_problems RENAME TO gone"); err != nil {
		t.Fatal(err)
	}
	if page := p.get("/"); len(shownOn(page)) != 1 || len(hiddenIn(p.serverReport())) > 0 {
		t.Errorf("it is hidden, although nobody can tell: %s", page.text())
	}
}

// What is hidden belongs to the site and not to its name: it goes on with the site, and not with whoever has the name then.
func TestHiddenForASiteThatGetsAnotherName(t *testing.T) {
	p := newCalmSite(t)
	p.state.Attention, p.tls.Names = "", nil
	d := p.site.Spec.Domain
	before := p.agent
	of := d // whose files are gone
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		answer, err := before(op, req, progress)
		if check, ok := answer.(api.SiteCheck); ok {
			check.Sites = slices.Clone(check.Sites)
			for i := range check.Sites {
				if check.Sites[i].Domain == of {
					check.Sites[i].State = api.SiteNoFiles
				}
			}
			return check, err
		}
		return answer, err
	})
	if res := p.confirm(p.hide(firstName)); !res.redirectsTo("/") {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	hidden := func(when string, want ...string) {
		t.Helper()
		if err := p.forgetHidden(t.Context()); err != nil {
			t.Fatal(err)
		}
		if keys := hiddenIn(p.serverReport()); !slices.Equal(keys, want) {
			t.Errorf("%s: %q is hidden, want %q", when, keys, want)
		}
	}
	hidden("before", "site-damaged")
	p.isCalledOtherwise()
	hidden("with another name", "site-damaged")
	// The other site gets the name, and the same trouble. That of the first one is over.
	if _, err := p.Store.UpdateSite(t.Context(), p.other.ID, p.latest(p.other.ID).Version(), func(spec *api.SiteSpec) { spec.Main = d }, "Change", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	of = p.other.Spec.Domain
	hidden("another site with the first name")
}
