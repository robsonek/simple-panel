package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	missingName = "a.example"
	missingPath = "/backups/restore/" + missingName
	oldID       = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// lose makes the server lose the site missingName and have two backups of it.
func (p *backupPanel) lose() {
	p.change(func() {
		p.state, p.check = api.SiteState{}, &api.SiteCheck{Sites: []api.CheckedSite{}}
		p.list.Snapshots = []api.BackupSnapshot{
			{Place: api.BackupLocal, ID: snapID, Time: p.time.Add(-time.Hour), Reason: api.BackupBeforeDeletion},
			{Place: api.BackupRemote, ID: oldID, Time: p.time.Add(-25 * time.Hour)},
		}
		p.list.Newest = &p.list.Snapshots[0]
		p.list.Deleted = []api.DeletedSite{{Domain: domain(missingName), Last: p.time.Add(-time.Hour), Places: []string{api.BackupLocal, api.BackupRemote}, Expires: true}}
	})
}

// comeBack makes the server have the site again, with the settings of its backup.
func (p *backupPanel) comeBack(t *testing.T) {
	t.Helper()
	schedule, err := ident.ParseCronExpr("0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	name := domain(missingName)
	record := api.SiteRecord{
		Spec:     api.SiteSpec{Domain: name, User: ident.DeriveSiteUser(name), Kind: api.KindStatic, Enabled: true, Aliases: []ident.Domain{domain("old.example")}},
		CronJobs: []api.CronJob{{ID: 5, Schedule: schedule, Command: "from-the-backup", Enabled: true}},
	}
	p.change(func() {
		p.records = []api.SiteRecord{record}
		p.state = api.SiteState{Exists: true, Applied: record.Spec.Fingerprint()}
		p.check = &api.SiteCheck{Sites: []api.CheckedSite{{Domain: name}}}
		p.list.Deleted = nil
	})
}

func (p *backupPanel) lastJob(t *testing.T) store.Job {
	t.Helper()
	recent, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil || len(recent) == 0 {
		t.Fatal(recent, err)
	}
	return recent[0]
}

// Whoever has deleted a site on the server looks for its backups here, and must not find a grey
// form.
func TestTheTabOfAMissingSiteBringsItBack(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	tab := sitePath(site) + "/backups"
	if page := p.get(tab); strings.Contains(page.body, missingPath) {
		t.Errorf("a site that is there: %s", page.text())
	}
	p.lose()
	page := p.get(tab)
	wantText(t, "tab", page, "The server does not have this site any more. A backup brings all of it back: its files and databases, its settings, its cron jobs, its programs and its SSH keys.",
		"If the site was empty or broken then, choose an earlier one", "Before a deletion")
	for _, no := range []string{"Back up now", "What to restore", " disabled", "sudo"} {
		if strings.Contains(page.body, no) {
			t.Errorf("the page has %q: %s", no, page.body)
		}
	}
	form := page.form(missingPath)
	if form.Get("backup") != "local "+snapID || form.Get("version") != p.version() {
		t.Errorf("form = %v", form)
	}

	jobs := p.jobs()
	question := p.panel.change(page, missingPath, "backup", "remote "+oldID)
	wantText(t, "question", question, "This brings a.example back from the backup of "+p.list.Snapshots[1].Time.Format("2 Jan 2006, 15:04:05 UTC")+" , remote, ID bbbbbbbb",
		"Comes back: its files, databases", "enabled cron jobs", "SSH keys of that time", "Comes back empty: its Redis, if it had any then.", "Reaches in the network: the internet, its databases, the websites on this server (not over HTTP/3) and name servers.", "Replaced: the settings, cron jobs, programs, SSH keys and Redis that the panel still lists", "nothing of the site stays on the server")
	if p.jobs() != jobs {
		t.Fatal("restored without a code")
	}
	res := p.confirm(question)
	job := p.lastJob(t)
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpSiteRestore || string(job.Payload) != `{"Site":"a.example","Place":"remote","Snapshot":"`+oldID+`"}` ||
		job.Title != "Restore a.example from the backup bbbbbbbb of "+backupTime(p.list.Snapshots[1].Time) {
		t.Errorf("%d %+v", res.StatusCode, job)
	}
	p.wantAudit(fmt.Sprintf("admin | site.restore | %s | %s | queued as job %d", job.Title, clientIP, job.ID))
	if site := p.site(); site.Status() != store.SiteWorking || site.Job.ID != job.ID {
		t.Errorf("site = %+v", site)
	}
	// The form says why it is grey.
	wantText(t, "while it runs", p.get(tab), "A job of this site has not ended yet.")
	if res := p.post(missingPath, "version", p.version(), "backup", "local "+snapID, codeField, p.code()); res.StatusCode != 409 || p.jobs() != jobs+1 {
		t.Errorf("a second time: %d %s", res.StatusCode, res.text())
	}
}

// The command of root takes that one as well.
func TestTheSuggestedBackupIsChosen(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	p.lose()
	p.change(func() {
		p.list.Snapshots[0].Reason = api.BackupBeforeRestore
		p.list.Newest = &p.list.Snapshots[1]
	})
	page := p.get(sitePath(site) + "/backups")
	if got := page.form(missingPath).Get("backup"); got != "remote "+oldID {
		t.Errorf("chosen: %q", got)
	}
	wantText(t, "why", page, "There is a newer one, but it has a state that a restore has replaced")
}

func TestAMissingSiteWithoutABackup(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	p.lose()
	p.change(func() { p.list.Snapshots, p.list.Newest, p.list.Deleted = nil, nil, nil })
	page := p.get(sitePath(site) + "/backups")
	wantText(t, "tab", page, "The server does not have this site any more, and there is no backup of it, so it cannot be restored.")
	if strings.Contains(page.body, "Continue") || strings.Contains(page.body, "Back up now") {
		t.Errorf("a button that leads to nothing: %s", page.text())
	}
	wantText(t, "a site that nobody knows", p.get("/backups/restore/other.example"), "The server does not have this site, and there is no backup of it.")
	if res := p.get("/backups/restore/..x"); res.StatusCode != 404 {
		t.Errorf("no domain: %d", res.StatusCode)
	}
}

// It was on an earlier server, or somebody has deleted it here as well.
func TestASiteThatThePanelDoesNotListIsBroughtBack(t *testing.T) {
	p := newBackupPanel(t)
	p.lose()
	list := p.get("/backups")
	if !strings.Contains(list.body, `href="`+missingPath+`"`) || strings.Contains(list.text(), "backup restore --site a.example") {
		t.Errorf("no way from the list: %s", list.body)
	}
	page := p.get(missingPath)
	wantText(t, "page", page, "a.example", "Not on the server", "The server does not have this site. A backup brings all of it back", "Before a deletion")
	question := p.panel.change(page, missingPath)
	if strings.Contains(question.text(), "still lists") {
		t.Errorf("the panel lists nothing: %s", question.text())
	}
	res := p.confirm(question)
	job := p.lastJob(t)
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpSiteRestore || string(job.Payload) != `{"Site":"a.example","Place":"local","Snapshot":"`+snapID+`"}` {
		t.Fatalf("%d %s %+v", res.StatusCode, res.text(), job)
	}
	page = p.get(missingPath)
	wantText(t, "while it runs", page, "this job has not ended yet", "A restore of this site has not ended yet.")
	if !strings.Contains(page.body, missingPath+"/wait") {
		t.Error("the page does not wait")
	}
	if res := p.get(missingPath+"/wait", "HX-Request", "true"); res.StatusCode != 204 {
		t.Errorf("wait: %d", res.StatusCode)
	}
	jobs := p.jobs()
	if res := p.post(missingPath, "version", "0", "backup", "local "+snapID, codeField, p.code()); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("a second time: %d %s", res.StatusCode, res.text())
	}

	// It fails, and the page says how to go on. A backup from after that says that the site was there since.
	p.finish(store.JobFailed, "a.example already belongs to the site b.example")
	if res := p.get(missingPath+"/wait", "HX-Request", "true"); res.Header.Get("HX-Refresh") != "true" {
		t.Errorf("wait: %d", res.StatusCode)
	}
	page = p.get(missingPath)
	wantText(t, "failed", page, "this job failed", "Nothing of the site is on the server", "already belongs to the site b.example", "Continue")
	if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+missingPath+`">Go to the backups of a.example`) {
		t.Errorf("no way back: %s", done.text())
	}
	// The backup of all sites has nothing to do with this one.
	p.change(func() { p.list.Running = true })
	page = p.get(missingPath)
	wantText(t, "during a backup of everything", page, "Nothing of the site is on the server, so you can restore it again.")
	if page.form(missingPath).Get("backup") == "" || strings.Contains(page.text(), "goes on by itself") || strings.Contains(page.body, missingPath+"/wait") {
		t.Errorf("waits for the backup of everything: %s", page.text())
	}
	if question := p.panel.change(page, missingPath); !question.isQuestion() {
		t.Errorf("refused because of a backup of everything: %d %s", question.StatusCode, question.text())
	}
	// The agent was stopped, and the restore goes on without it.
	p.change(func() { p.list.Restoring = true })
	page = p.get(missingPath)
	wantText(t, "goes on", page, "The restore goes on by itself. This page shows when it has ended.")
	if strings.Contains(page.text(), "you can restore it again") {
		t.Errorf("says two things: %s", page.text())
	}
	p.change(func() { p.list.Running, p.list.Restoring = false, false })
	p.change(func() { p.list.Snapshots[0].Time = time.Now().Add(time.Hour) })
	if page := p.get(missingPath); strings.Contains(page.text(), "this job failed") {
		t.Errorf("an old failure: %s", page.text())
	}

	p.confirm(p.panel.change(p.get(missingPath), missingPath))
	p.finish(store.JobSucceeded, "")
	p.comeBack(t)
	if res := p.get(missingPath); !res.redirectsTo(sitePath(p.site())) {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if site := p.site(); site.Status() != store.SiteActive || site.Spec.Aliases[0].String() != "old.example" {
		t.Errorf("site = %+v", site)
	}
}

func TestARestoreOfAMissingSiteIsRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		listed bool
		change func(*backupPanel)
		fields []string // instead of those of the form
		status int
		want   string
	}{
		"it has come back": {true, func(p *backupPanel) {
			p.check = &api.SiteCheck{Sites: []api.CheckedSite{{Domain: domain(missingName)}}}
		}, nil, 409, "The server has this site, so it was not restored."},
		"it has come back, unlisted": {false, func(p *backupPanel) {
			p.check = &api.SiteCheck{Sites: []api.CheckedSite{{Domain: domain(missingName)}}}
		}, nil, 409, "The server has this site, so it was not restored."},
		"nobody knows":                        {true, func(p *backupPanel) { p.check = &api.SiteCheck{} }, nil, 503, "It is not known right now whether the server has this site"},
		"nobody knows, unlisted":              {false, func(p *backupPanel) { p.check = &api.SiteCheck{} }, nil, 503, "It is not known right now whether the server has this site"},
		"another backup":                      {true, nil, []string{"backup", "local " + oldID}, 422, "This backup does not exist any more"},
		"another backup, unlisted":            {false, nil, []string{"backup", "local " + oldID}, 422, "This backup does not exist any more"},
		"an old page":                         {true, nil, []string{"version", "99"}, 409, "This site was changed meanwhile"},
		"the panel lists it by now":           {true, nil, []string{"version", "0"}, 409, "This site was changed meanwhile"},
		"the panel has forgotten it":          {false, nil, []string{"version", "3"}, 409, "This site was changed meanwhile"},
		"something runs":                      {true, func(p *backupPanel) { p.list.Restoring = true }, nil, 409, "A restore of this site is running"},
		"something runs, unlisted":            {false, func(p *backupPanel) { p.list.Restoring = true }, nil, 409, "A restore of this site is running"},
		"the backups are not known":           {true, func(p *backupPanel) { p.listFails = true }, nil, 422, "could not"},
		"the backups are not known, unlisted": {false, func(p *backupPanel) { p.listFails = true }, nil, 422, "The backups of the site could not be listed"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newBackupPanel(t)
			version := "0"
			if tt.listed {
				version = fmt.Sprint(p.activeSite(missingName).Version())
			}
			p.lose()
			if tt.change != nil {
				p.change(func() { tt.change(p) })
			}
			jobs, unused := p.jobs(), p.code()
			fields := map[string]string{"version": version, "backup": "local " + snapID, codeField: unused}
			for pair := range slices.Chunk(tt.fields, 2) {
				fields[pair[0]] = pair[1]
			}
			var form []string
			for key, value := range fields {
				form = append(form, key, value)
			}
			res := p.post(missingPath, form...)
			if res.StatusCode != tt.status || !strings.Contains(res.text(), tt.want) {
				t.Errorf("%d %s", res.StatusCode, res.text())
			}
			if p.jobs() != jobs {
				t.Error("a job was queued")
			}
			if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
				t.Errorf("the code is used up: %v", err)
			}
		})
	}
}

// Whether the other names in the backup are free only the agent can tell.
func TestTheNameOfADeletedSiteCanBelongToAnotherOne(t *testing.T) {
	p := newBackupPanel(t)
	p.lose()
	other := p.createSite("domain", "b.example", "kind", "static", "aliases", missingName)
	if other.StatusCode != 303 {
		t.Fatalf("%d %s", other.StatusCode, other.text())
	}
	p.finish(store.JobSucceeded, "")
	jobs := p.jobs()
	res := p.panel.change(p.get(missingPath), missingPath)
	if res.StatusCode != 409 || !strings.Contains(res.text(), "a.example already belongs to the site b.example. Nothing was restored.") || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// What the panel listed before must not get to the server, and the page must not say that the
// server has something else.
func TestThePanelTakesOverTheSettingsOfARestoredSite(t *testing.T) {
	for _, status := range []store.JobStatus{store.JobSucceeded, store.JobInterrupted} { // it goes on without the panel
		t.Run(string(status), func(t *testing.T) {
			p := newBackupPanel(t)
			site := p.activeSite(missingName)
			schedule, err := ident.ParseCronExpr("0 4 * * *")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, api.CronJob{Schedule: schedule, Command: "from-the-panel"}, "x", p.session().UserID, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
			path := sitePath(site)
			settings := p.get(path + "/settings").form(path + "/settings")
			p.lose()
			p.confirm(p.panel.change(p.get(path+"/backups"), missingPath))
			p.finish(status, "")

			// The agent cannot tell what the site has yet.
			p.comeBack(t)
			record := p.records
			p.change(func() { p.records = nil })
			for _, tab := range []string{"settings", "php", "tls", "access", "databases", "cron", "ssh", "backups"} {
				wantText(t, tab, p.get(path+"/"+tab), "the panel does not have its settings from the backup yet")
			}
			wantText(t, "server", p.get(path+"/server"), "This site was restored, but the panel does not have its settings from the backup yet")
			if text := p.get(path + "/server").text(); strings.Contains(text, "Apply the settings again") {
				t.Errorf("offers the earlier settings: %s", text)
			}
			jobs, version := p.jobs(), p.version()
			settings.Set("version", version)
			settings.Set(codeField, p.code())
			for what, res := range map[string]response{
				"settings": p.submit(path+"/settings", settings),
				"apply":    p.post(path+"/apply", "version", version),
				"cron":     p.post(path+"/cron/apply", "version", "3"),
			} {
				if res.StatusCode != 409 {
					t.Errorf("%s: %d %s", what, res.StatusCode, res.text())
				}
			}
			if p.jobs() != jobs {
				t.Fatalf("applied: %+v", p.lastJob(t))
			}

			p.change(func() { p.records = record })
			page := p.get(path)
			if text := page.text(); strings.Contains(text, "cut off") || !strings.Contains(text, "old.example") || !strings.Contains(text, "Active") {
				t.Errorf("overview: %s", text)
			}
			wantText(t, "server", p.get(path+"/server"), "The server matches the settings.")
			if cron := p.get(path + "/cron").text(); !strings.Contains(cron, "from-the-backup") || strings.Contains(cron, "from-the-panel") {
				t.Errorf("cron: %s", cron)
			}
			p.wantAudit("panel | site.import | a.example | " + clientIP + " | ok")
			// A form from before the restore does not bring the earlier ones back.
			if res := p.submit(path+"/settings", settings); res.StatusCode != 409 || !strings.Contains(res.text(), "changed meanwhile") {
				t.Errorf("an old form: %d %s", res.StatusCode, res.text())
			}
			entries := len(p.audited())
			p.get(path)
			if len(p.audited()) != entries {
				t.Error("taken over again")
			}
		})
	}
}

// The deletion of another site can take hours.
func TestARestoredSiteDoesNotWaitForAnotherOne(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	p.lose()
	p.confirm(p.panel.change(p.get(sitePath(site)+"/backups"), missingPath))
	p.finish(store.JobSucceeded, "")
	p.comeBack(t)
	other := p.createSite("domain", "b.example", "kind", "static")
	if other.isQuestion() {
		other = p.confirm(other)
	}
	if other.StatusCode != 303 {
		t.Fatalf("%d %s", other.StatusCode, other.text())
	}
	wantText(t, "restored", p.get(sitePath(site)), "old.example")
}

func TestANameThatKeepsTheSettingsAway(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	p.lose()
	p.confirm(p.panel.change(p.get(sitePath(site)+"/backups"), missingPath))
	p.finish(store.JobSucceeded, "")
	p.createSite("domain", "b.example", "kind", "static", "aliases", "old.example")
	p.finish(store.JobSucceeded, "")
	p.comeBack(t)
	wantText(t, "tab", p.get(sitePath(site)+"/settings"), "The reason: old.example already belongs to the site b.example. Take this name away from the site b.example, or delete the site b.example. Then load this page again.")
}

// Whoever deletes the wrong site loses what he has just brought back. So what helps names the other one, or says to wait.
func TestWhatHelpsNamesTheOtherSite(t *testing.T) {
	for want, taken := range map[string]*store.ErrDomainTaken{
		"Take this name away from the site b.example, or delete the site b.example. Then load this page again.":      {Owner: "b.example"},
		"If no job of b.example is running, apply its settings again. Load this page again once that has succeeded.": {Owner: "b.example", Given: true},
		"Load this page again once that has ended.":                                                                  {Restoring: true},
	} {
		if got := texts.InEnglish(whatHelps(taken)); got != want {
			t.Errorf("%+v: %q, want %q", taken, got, want)
		}
	}
}

// A restore that has not succeeded leaves nothing, and every way on is still there.
func TestAFailedRestoreOfAMissingSite(t *testing.T) {
	for status, want := range map[store.JobStatus]string{store.JobFailed: "this job failed", store.JobInterrupted: "If the site does not come back, restore it again"} {
		p := newBackupPanel(t)
		site := p.activeSite(missingName)
		path := sitePath(site)
		p.lose()
		p.confirm(p.panel.change(p.get(path+"/backups"), missingPath))
		job := p.lastJob(t)
		p.finish(status, "MariaDB does not run")
		overview := p.get(path)
		wantText(t, "overview", overview, want, "Restore it again")
		if strings.Contains(overview.text(), "Try again") || strings.Contains(overview.text(), "were requested") {
			t.Errorf("applies the earlier settings: %s", overview.text())
		}
		wantText(t, "server", p.get(path+"/server"), "Restore it from a backup", "Create it anew, empty")
		if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+path+`/backups"`) {
			t.Errorf("no way back: %s", done.text())
		}
		if res := p.confirm(p.panel.change(p.get(path+"/backups"), missingPath)); res.StatusCode != 303 {
			t.Errorf("again: %d %s", res.StatusCode, res.text())
		}
	}
}

// A site whose deletion was cut off is still there. The form is grey, and says why.
func TestADeletionThatWasCutOffIsFinishedFirst(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	p.lose()
	p.change(func() {
		p.state = api.SiteState{Exists: true, Deleting: true}
		p.check = &api.SiteCheck{Sites: []api.CheckedSite{{Domain: domain(missingName), State: api.SiteDeletion}}}
	})
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, site.Version(), "Delete a.example", p.session().UserID, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobInterrupted, "")
	page := p.get(sitePath(site) + "/backups")
	if n := strings.Count(page.text(), "The deletion of this site has begun"); n != 1 {
		t.Errorf("the reason is there %d times, want it at the top: %s", n, page.text())
	}
	if strings.Contains(page.body, missingPath) {
		t.Errorf("offers to restore what is there: %s", page.text())
	}
}

// Of a site whose creation has failed there can be backups of an earlier one.
func TestTheTabOfASiteThatIsStillToBeCreated(t *testing.T) {
	p := newBackupPanel(t)
	p.lose()
	p.confirm(p.createSite("domain", missingName))
	p.finish(store.JobFailed, "nginx rejected it")
	path := sitePath(p.site()) + "/backups"
	page := p.get(path)
	wantText(t, "with backups", page, "The server does not have this site yet, but there are backups of an earlier one with this name.")
	if question := p.panel.change(page, missingPath); !question.isQuestion() {
		t.Errorf("%d %s", question.StatusCode, question.text())
	}
	p.change(func() { p.list.Snapshots, p.list.Newest = nil, nil })
	wantText(t, "without", p.get(path), "The server does not have this site yet, so there is nothing to back up or to restore.")
}

func TestThePageOfAMissingSiteWithoutTheAgent(t *testing.T) {
	p := newBackupPanel(t)
	p.lose()
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("no", nil) })
	page := p.get(missingPath)
	wantText(t, "page", page, "The backups of the site could not be listed")
	if strings.Contains(page.body, "Continue") {
		t.Errorf("%s", page.text())
	}
}

// The restore of a site that the panel does not list can take an hour, and nothing on the page Sites
// tells of it. A creation behind it would replace the settings of the restored site.
func TestNoSiteIsCreatedBehindARestore(t *testing.T) {
	p := newBackupPanel(t)
	p.lose()
	other := p.activeSite("b.example", "kind", "static")
	p.change(func() { p.check.Sites = []api.CheckedSite{{Domain: other.Spec.Domain}} })
	fields := []string{"domain", missingName, "kind", "static"}
	early := p.createSite(fields...) // whose question is answered too late
	if !early.isQuestion() {
		t.Fatalf("%d %s", early.StatusCode, early.text())
	}
	p.confirm(p.panel.change(p.get(missingPath), missingPath))
	for _, step := range []string{"waits", "runs", "goes on without its job"} {
		switch step {
		case "runs":
			if _, err := p.startOldest(); err != nil {
				t.Fatal(err)
			}
		case "goes on without its job":
			if err := p.Store.FinishJob(t.Context(), p.lastJob(t).ID, store.JobInterrupted, "", p.time); err != nil {
				t.Fatal(err)
			}
			p.change(func() { p.list.Restoring = true })
		}
		jobs, unused := p.jobs(), p.code()
		late := early.form("/sites")
		late.Set(codeField, unused)
		settings := p.get(sitePath(other) + "/settings").form(sitePath(other) + "/settings")
		settings.Set("aliases", missingName)
		answers := map[string]response{"the same domain": p.createSite(fields...), "a question from before": p.submit("/sites", late)}
		if step != "goes on without its job" { // then the agent looks at the names
			answers["another name"] = p.createSite("domain", "c.example", "kind", "static", "aliases", missingName)
			answers["another name of a site that is there"] = p.submit(sitePath(other)+"/settings", settings)
		}
		for what, res := range answers {
			if res.StatusCode != 422 || !strings.Contains(res.text(), "a.example is being restored from a backup, so no other site can have this name until that has ended.") {
				t.Errorf("%s, %s: %d %s", step, what, res.StatusCode, res.text())
			}
		}
		if p.jobs() != jobs {
			t.Fatalf("%s: queued %+v", step, p.lastJob(t))
		}
		if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
			t.Errorf("%s: the code is used up: %v", step, err)
		}
	}
	p.change(func() { p.list.Restoring = false })
	if res := p.confirm(p.createSite(fields...)); res.StatusCode != 303 {
		t.Errorf("after it: %d %s", res.StatusCode, res.text())
	}
	// And the other way round: now there is a site with this name.
	jobs := p.jobs()
	if res := p.post(missingPath, "version", "0", "backup", "local "+snapID, codeField, p.code()); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("a restore behind the creation: %d %s", res.StatusCode, res.text())
	}
}

// The agent has the last word about a site that comes while the creation waits. It has to know what
// somebody has confirmed.
func TestACreationSaysWhetherItTakesOver(t *testing.T) {
	request := func(p *backupPanel) api.SiteApply {
		t.Helper()
		var req api.SiteApply
		if err := json.Unmarshal(p.lastJob(t).Payload, &req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	fields := []string{"domain", missingName, "kind", "static"}

	p := newBackupPanel(t)
	p.change(func() { p.state = api.SiteState{} })
	p.createSite(fields...)
	if req := request(p); !req.New || req.Existing {
		t.Errorf("a new site: %+v", req)
	}
	p.finish(store.JobFailed, "nginx rejected it")
	p.change(func() { p.check = &api.SiteCheck{Sites: []api.CheckedSite{}} })
	p.post(sitePath(p.site())+"/apply", "version", p.version())
	p.change(func() { p.check = nil })
	if req := request(p); !req.New || req.Existing {
		t.Errorf("tried again: %+v", req)
	}
	p.finish(store.JobSucceeded, "")
	p.change(func() { p.state = api.SiteState{Exists: true} })
	p.post(sitePath(p.site())+"/apply", "version", p.version())
	if req := request(p); req.New || !req.Existing {
		t.Errorf("a site that is there: %+v", req)
	}

	p = newBackupPanel(t) // the server has the site
	question := p.createSite(fields...)
	wantText(t, "takeover", question, "This takes it over.")
	p.confirm(question)
	if req := request(p); req.New || req.Existing {
		t.Errorf("a takeover: %+v", req)
	}

	p = newBackupPanel(t)
	site := p.activeSite(missingName)
	p.lose()
	p.confirm(p.post(sitePath(site)+"/recreate", "version", p.version()))
	if req := request(p); !req.New || req.Existing {
		t.Errorf("a new beginning: %+v", req)
	}
}

// Whoever wanted to create a site that was there already sees what the server has.
func TestACreationThatWasRefusedShowsTheSiteOfTheServer(t *testing.T) {
	p := newBackupPanel(t)
	p.lose()
	p.confirm(p.createSite("domain", missingName, "kind", "static", "aliases", "wanted.example"))
	p.comeBack(t) // by root, meanwhile
	p.finish(store.JobFailed, "a.example is on this server already")
	page := p.get(sitePath(p.site()))
	if text := page.text(); !strings.Contains(text, "old.example") || strings.Contains(text, "wanted.example") || strings.Contains(text, "Try again") {
		t.Errorf("overview: %s", text)
	}
	if site := p.site(); site.Status() != store.SiteActive || site.Creating() {
		t.Errorf("site = %+v", site)
	}

	// The site is the one that was created here, and something was missing at the end.
	p = newBackupPanel(t)
	p.lose()
	p.comeBack(t)
	p.change(func() { p.state = api.SiteState{} })
	p.createSite("domain", missingName, "kind", "static")
	created := p.site()
	p.change(func() { p.records[0].Spec, p.records[0].CronJobs = created.Spec, nil })
	p.finish(store.JobFailed, "something is missing")
	wantText(t, "the same settings", p.get(sitePath(created)), "something is missing", "Try again")
}

// The panel was restarted, and the restore goes on. Both questions say that there is nothing on the
// server, which is not true for long.
func TestARestoreThatGoesOnIsNotDisturbed(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	path := sitePath(site)
	p.lose()
	p.confirm(p.panel.change(p.get(path+"/backups"), missingPath))
	p.finish(store.JobInterrupted, "")
	deletion := p.get(path + "/settings").form(path + "/delete")
	deletion.Set("confirm_domain", missingName)
	jobs, unused := p.jobs(), p.code()
	ask := func() map[string]response {
		return map[string]response{"deletion": p.submit(path+"/delete", deletion), "new beginning": p.post(path+"/recreate", "version", p.version())}
	}
	questions := ask()
	p.change(func() { p.list.Restoring = true })
	for what, res := range ask() {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "A restore of this site is running, so nothing was done.") {
			t.Errorf("%s: %d %s", what, res.StatusCode, res.text())
		}
	}
	for what, question := range questions { // from before
		form := question.form(path + map[string]string{"deletion": "/delete", "new beginning": "/recreate"}[what])
		form.Set(codeField, unused)
		if res := p.submit(path+map[string]string{"deletion": "/delete", "new beginning": "/recreate"}[what], form); res.StatusCode != 409 {
			t.Errorf("%s, confirmed: %d %s", what, res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Errorf("queued: %+v", p.lastJob(t))
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
	p.change(func() { p.list.Restoring = false })
	for what, res := range ask() {
		if !res.isQuestion() {
			t.Errorf("%s after it: %d %s", what, res.StatusCode, res.text())
		}
	}
}

// A restore creates the site first, so the server has it long before all of it is back. The agent would
// wait for the end, and then delete what has just come back.
func TestASiteThatIsHalfBackIsNotDeleted(t *testing.T) {
	p := newBackupPanel(t)
	path := sitePath(p.activeSite(missingName))
	p.lose()
	p.confirm(p.panel.change(p.get(path+"/backups"), missingPath))
	p.finish(store.JobInterrupted, "")
	p.comeBack(t)
	restoring := func(is bool) { p.change(func() { p.records, p.list.Restoring = nil, is }) }
	restoring(false)
	deletion := p.get(path + "/settings").form(path + "/delete")
	deletion.Set("confirm_domain", missingName)
	question := p.submit(path+"/delete", deletion)
	if !question.isQuestion() {
		t.Fatalf("not restored at the moment: %d %.300s", question.StatusCode, question.text())
	}
	confirmed := question.form(path + "/delete")
	confirmed.Set(codeField, p.code())
	restoring(true)
	jobs := p.jobs()
	for what, form := range map[string]url.Values{"asked": deletion, "confirmed": confirmed} {
		if res := p.submit(path+"/delete", form); res.StatusCode != 409 || !strings.Contains(res.text(), "A restore of this site is running, so nothing was done.") {
			t.Errorf("%s: %d %.300s", what, res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Errorf("queued: %+v", p.lastJob(t))
	}
}

// Whoever follows the advice of the page changes or deletes the site that it names.
func TestTheReasonIsThatOfThisSite(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	p.lose()
	p.confirm(p.panel.change(p.get(sitePath(site)+"/backups"), missingPath))
	p.finish(store.JobInterrupted, "")
	p.createSite("domain", "b.example", "kind", "static", "aliases", "y.example")
	p.finish(store.JobSucceeded, "")
	p.comeBack(t)
	stranger := api.SiteSpec{Domain: domain("c.example"), User: ident.DeriveSiteUser(domain("c.example")), Kind: api.KindStatic, Enabled: true, Aliases: []ident.Domain{domain("y.example")}}
	p.change(func() { p.records = []api.SiteRecord{{Spec: stranger}} }) // a.example is still being restored
	page := p.get(sitePath(site) + "/settings")
	wantText(t, "tab", page, "The restore may still be running.")
	if strings.Contains(page.text(), "b.example") {
		t.Errorf("the reason of another site: %s", page.text())
	}
}

// If the panel was restarted, only the agent knows why the site has not come back.
func TestAMissingSiteSaysWhyItHasNotComeBack(t *testing.T) {
	const reason = "MariaDB does not run. Nothing of the site stays on this server"
	for _, status := range []store.JobStatus{store.JobInterrupted, store.JobFailed} {
		for _, listed := range []bool{true, false} {
			p := newBackupPanel(t)
			path := missingPath
			if listed {
				path = sitePath(p.activeSite(missingName)) + "/backups"
			}
			p.lose()
			p.confirm(p.panel.change(p.get(path), missingPath))
			message := ""
			if status == store.JobFailed {
				message = reason
			}
			p.finish(status, message)
			p.change(func() {
				p.list.LastRestore = &api.BackupRestored{Began: p.time, Ended: p.time.Add(time.Minute), Error: reason}
				p.list.Snapshots[0].Time = p.time.Add(-time.Hour)
			})
			page := p.get(path)
			if n := strings.Count(page.text(), reason); n != 1 {
				t.Errorf("%s, listed %v: the reason is there %d times, want once: %s", status, listed, n, page.text())
			}
			p.change(func() { p.list.LastRestore.Began = p.time.Add(-2 * time.Hour) })
			if page := p.get(path); status == store.JobInterrupted && strings.Contains(page.text(), reason) {
				t.Errorf("listed %v: the reason of an earlier one: %s", listed, page.text())
			}
		}
	}
}

// The message of the job says that the page has the reason.
func TestTheReasonIsShownIfTheJobHasAnotherOne(t *testing.T) {
	const reason = "MariaDB does not run. Nothing of the site stays on this server"
	for _, listed := range []bool{true, false} {
		p := newBackupPanel(t)
		path := missingPath
		if listed {
			path = sitePath(p.activeSite(missingName)) + "/backups"
		}
		p.lose()
		p.confirm(p.panel.change(p.get(path), missingPath))
		p.finish(store.JobFailed, "The agent was stopped, but the restore goes on.")
		p.change(func() {
			p.list.LastRestore = &api.BackupRestored{Began: p.time, Ended: p.time.Add(time.Minute), Error: reason}
			p.list.Snapshots[0].Time = p.time.Add(-time.Hour)
		})
		wantText(t, fmt.Sprintf("listed %v", listed), p.get(path), "The agent was stopped", "Reason "+reason)
	}

	// The panel has restored it once, and root has tried the same since it was deleted again.
	p := newBackupPanel(t)
	p.lose()
	p.confirm(p.panel.change(p.get(missingPath), missingPath))
	p.finish(store.JobSucceeded, "")
	p.change(func() {
		p.list.LastRestore = &api.BackupRestored{Began: p.time, Ended: p.time.Add(time.Minute), Error: reason}
		p.list.Snapshots[0].Time = p.time.Add(-time.Hour)
	})
	wantText(t, "by root", p.get(missingPath), "Reason "+reason)
}

// The question of a new beginning says that the cron jobs and SSH keys come back once somebody
// applies them. The site has none of them on the server yet.
func TestANewBeginningThatWasCutOffKeepsTheLists(t *testing.T) {
	for _, status := range []store.JobStatus{store.JobInterrupted, store.JobFailed} {
		p := newBackupPanel(t)
		site := p.activeSite(missingName, "kind", "static")
		schedule, err := ident.ParseCronExpr("0 4 * * *")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, api.CronJob{Schedule: schedule, Command: "from-the-panel"}, "x", p.session().UserID, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
		path := sitePath(site)
		p.lose()
		p.confirm(p.post(path+"/recreate", "version", p.version()))
		p.finish(status, "something is missing")

		// The agent has finished it, with the settings of the panel.
		p.comeBack(t)
		p.change(func() { p.records = []api.SiteRecord{{Spec: site.Spec}} })
		page := p.get(path + "/settings")
		if text := page.text(); !strings.Contains(text, "Try again") || strings.Contains(text, "There are backups of a site with this name") {
			t.Errorf("%s: how the job went is lost: %s", status, text)
		}
		res := p.panel.change(page, path+"/settings", "public_dir", "other")
		if res.isQuestion() {
			res = p.confirm(res)
		}
		if res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", status, res.StatusCode, res.text())
		}
		var req api.SiteApply
		if err := json.Unmarshal(p.lastJob(t).Payload, &req); err != nil || req.New || !req.Existing || req.PublicDir.String() != "other" {
			t.Errorf("%s: the agent would refuse %+v, %v", status, req, err)
		}
		wantText(t, string(status), p.get(path+"/cron"), "from-the-panel")
	}
}

// A backup of all sites can take hours, and changes nothing for a site that is not there.
func TestTheTabOfAMissingSiteWaitsOnlyForItsRestore(t *testing.T) {
	p := newBackupPanel(t)
	path := sitePath(p.activeSite(missingName)) + "/backups"
	refreshes := func(when string, want bool) {
		t.Helper()
		res := p.get(path+"/wait", "HX-Request", "true")
		if got := res.Header.Get("HX-Refresh") == "true"; got != want || !want && res.StatusCode != 204 {
			t.Errorf("%s: loads again %v, %d", when, got, res.StatusCode)
		}
		if waits := strings.Contains(p.get(path).body, path+"/wait"); waits == want {
			t.Errorf("%s: the page waits %v", when, waits)
		}
	}
	p.change(func() { p.list.Running = true })
	refreshes("a site that is there", false)
	p.lose()
	refreshes("a missing one, during a backup of everything", true)
	p.change(func() { p.list.Restoring = true })
	refreshes("its restore", false)
}

// "Try again" would be refused each time.
func TestARefusedCreationNamesTheSiteInTheWay(t *testing.T) {
	p := newBackupPanel(t)
	p.lose()
	p.createSite("domain", "b.example", "kind", "static", "aliases", "old.example")
	p.finish(store.JobSucceeded, "")
	p.confirm(p.createSite("domain", missingName, "kind", "static"))
	id := p.lastJob(t).ID
	p.comeBack(t) // by root, with the name old.example
	p.finish(store.JobFailed, "a.example is on this server already")
	sites, err := p.Store.Sites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	path := sitePath(sites[slices.IndexFunc(sites, func(s store.Site) bool { return s.Job.ID == id })])
	const why = "The reason: old.example already belongs to the site b.example."
	wantText(t, "server", p.get(path+"/server"), "The server has this site already, with other settings", why+" Take this name away from the site b.example, or delete the site b.example. Then load this page again.")
	wantText(t, "settings", p.get(path+"/settings"), why)
	if page := p.get(path); strings.Contains(page.text(), "Try again") {
		t.Errorf("offers what the agent refuses: %s", page.text())
	}
	jobs := p.jobs()
	if res := p.post(path+"/apply", "version", fmt.Sprint(id)); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// The site is listed, and is to come back with a name that another one has by now. The agent would refuse that later.
func TestAListedSiteWhoseNameAnotherOneHas(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite(missingName)
	other := p.activeSite("other.example")
	if _, err := p.Store.UpdateSite(t.Context(), other.ID, other.Version(), func(spec *api.SiteSpec) { spec.Main = domain("called.example") }, "Change", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	p.lose()
	p.change(func() { p.list.Snapshots[1].Name = "called.example" })
	jobs := p.jobs()
	tab := sitePath(site) + "/backups"
	res := p.panel.change(p.get(tab), missingPath, "backup", "remote "+oldID)
	if res.StatusCode != 409 || res.isQuestion() || !strings.Contains(res.text(), "called.example already belongs to the site called.example") || p.jobs() != jobs {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if res := p.panel.change(p.get(tab), missingPath, "backup", "local "+snapID); !res.isQuestion() {
		t.Errorf("the backup with a free name: %d %s", res.StatusCode, res.text())
	}
}

// The other commands of root say it in the same way.
func TestTheReportForAFirstName(t *testing.T) {
	p := newCalmSite(t)
	p.isCalledOtherwise()
	_, err := SiteReport(t.Context(), p.reportDeps(), domain(firstName), false)
	if !errors.Is(err, ErrNotListed) || err.Error() != "the site "+firstName+" is called "+presentName+" now, so say that name" {
		t.Error(err)
	}
}
