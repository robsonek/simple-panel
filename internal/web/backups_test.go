package web

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// backupPanel is a sitesPanel whose agent knows about backups.
type backupPanel struct {
	*panel
	list    api.BackupList
	records []api.SiteRecord // of the server
	state   api.SiteState
	check   *api.SiteCheck // nil: all are there
	// listFails: the agent answers everything but the list of the backups.
	listFails bool

	network      api.BackupNetwork // of each backup
	networkFails error
	networksRead int
}

func newBackupPanel(t *testing.T) *backupPanel {
	t.Helper()
	p := &backupPanel{panel: sitesPanel(t), state: api.SiteState{Exists: true}}
	p.now = func() time.Time { return p.time }
	hour := func(n int) time.Time { return p.time.Add(time.Duration(n) * time.Hour) }
	p.list = api.BackupList{
		Ready: true, Hours: 24, Next: hour(16),
		Places: []api.BackupPlace{
			{Name: api.BackupLocal, Address: "/var/backups/simple-panel", Keep: api.BackupKeep{Days: 14}, LastRun: hour(-8), LastSuccess: hour(-8), Checked: hour(-50)},
			{Name: api.BackupRemote, Keep: api.BackupKeep{Days: 14}, Address: "sftp://backup@storage.example:22/panel/server1", LastRun: hour(-8), LastSuccess: hour(-8), Checked: hour(-50)},
		},
	}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		case api.OpSiteStatus:
			return p.state, nil
		case api.OpDBList:
			return api.DBList{Databases: []api.Database{{Name: dbName("shop"), User: dbName("shop")}}}, nil
		case api.OpBackupList:
			list := p.list
			if p.listFails {
				return nil, rpc.Failed("no", nil)
			}
			var query api.BackupQuery
			if err := json.Unmarshal(req, &query); err != nil {
				return nil, err
			}
			if query.Site == nil {
				list.Snapshots = nil
			}
			return list, nil
		case api.OpSiteList:
			var query api.SiteListQuery
			if err := json.Unmarshal(req, &query); err != nil {
				return nil, err
			}
			if p.records == nil && p.check == nil {
				return nil, nil // see siteList
			}
			except := func(record api.SiteRecord) bool { return slices.Contains(query.Except, record.Spec.Domain) }
			return api.SiteList{Sites: slices.DeleteFunc(slices.Clone(p.records), except)}, nil
		case api.OpBackupNetwork:
			p.networksRead++
			if p.networkFails != nil {
				return nil, p.networkFails
			}
			return p.network, nil
		case api.OpSiteCheck:
			if p.check != nil {
				return p.check, nil
			}
		}
		return nil, nil
	})
	return p
}

func (p *backupPanel) change(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

const snapID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestBackupAgeFollowsTheSchedule(t *testing.T) {
	p := newBackupPanel(t)
	for _, tt := range []struct{ hours, limit int }{{1, 6}, {6, 12}, {12, 24}, {24, 48}, {0, 48}, {99, 48}} {
		p.change(func() {
			p.list.Hours = tt.hours
			at := p.time.Add(-time.Duration(tt.limit) * time.Hour)
			for i := range p.list.Places {
				p.list.Places[i].LastRun, p.list.Places[i].LastSuccess = at, at
			}
		})
		if page := p.get("/backups"); strings.Contains(page.body, "Too old") || strings.Contains(page.body, "alert-danger") {
			t.Errorf("schedule %d, warning at the limit: %s", tt.hours, page.text())
		}
		p.change(func() {
			remote := &p.list.Places[1]
			remote.LastSuccess = remote.LastSuccess.Add(-time.Second)
			remote.LastRun = remote.LastSuccess
		})
		page := p.get("/backups")
		wantText(t, "past the limit", page, fmt.Sprintf("more than %d hours old", tt.limit), "Too old", "In order")
		if strings.Count(page.body, "Too old") != 1 {
			t.Errorf("schedule %d, only the remote backup is old: %s", tt.hours, page.text())
		}
	}
}

func TestBackupsPage(t *testing.T) {
	p := newBackupPanel(t)
	page := p.get("/backups")
	wantText(t, "all is well", page, "On this server", "Remote", "sftp://backup@storage.example:22/panel/server1", backupTime(p.list.Places[0].LastSuccess), backupTime(p.list.Next), "14 days",
		"sudo simple-panel backup retention --days", "sudo simple-panel backup setup")
	if strings.Contains(page.body, "alert-warning") || strings.Contains(page.body, "alert-danger") {
		t.Errorf("a warning although all is well: %s", page.text())
	}
	for _, tt := range []struct {
		name   string
		change func(*api.BackupList)
		want   []string
	}{
		{"not set up", func(l *api.BackupList) { *l = api.BackupList{} }, []string{"no backups", "sudo simple-panel setup"}},
		{"no remote", func(l *api.BackupList) { l.Places = l.Places[:1] }, []string{"Remote Not set up If this server is lost, its backups are lost with it.", "sudo simple-panel backup setup"}},
		{"old", func(l *api.BackupList) { l.Places[1].LastSuccess = p.time.Add(-49 * time.Hour) }, []string{"Remote: no recent backup. The last complete backup is more than 48 hours old."}},
		{"never", func(l *api.BackupList) {
			l.Places[0].LastSuccess = time.Time{}
			l.Places[0].Error = "the disk with /var/backups/simple-panel has only 1.0 GB free"
		}, []string{"On this server: no complete backup. No backup of everything has succeeded here yet. The last attempt did not succeed: the disk", "only 1.0 GB free"}},
		{"check", func(l *api.BackupList) { l.Places[0].CheckError = "pack 1234 is damaged" }, []string{"On this server: backups may be damaged. The last check has found a problem: pack 1234 is damaged.", "Maybe damaged"}},
		{"days not set", func(l *api.BackupList) {
			l.Places[1].AsksRetention, l.Places[1].ExpiryError = true, "nothing is deleted until you say so"
		}, []string{"Remote: Not said yet Nothing is deleted there until you say for how many days.", "backup retention --days N", "nothing is deleted until you say so"}},
		{"nothing expires", func(l *api.BackupList) { l.Places[1].ExpiryError = "the clock of this server is not synchronized" }, []string{"No old backup is deleted there", "the clock of this server is not synchronized", "Remote Old ones stay", "On this server In order"}},
		{"failing site", func(l *api.BackupList) {
			l.Places[0].Error = "a.example: x"
			l.Places[0].Failing = []api.BackupSite{{Domain: domain("a.example"), Error: "the database shop could not be dumped"}}
		}, []string{"a.example", "the database shop could not be dumped"}},
		{"not scheduled", func(l *api.BackupList) { l.Next = time.Time{} }, []string{"No backup is scheduled. Somebody", "Next backup Not scheduled", "sudo systemctl enable --now simple-panel-backup.timer"}},
		{"deleted", func(l *api.BackupList) {
			l.Deleted = []api.DeletedSite{{Domain: domain("gone.example"), Last: p.time.Add(-24 * time.Hour), Places: []string{"local"}, Expires: true}}
		}, []string{"gone.example", "Restore : gone.example", "5 Jan 2027"}},
		{"lost", func(l *api.BackupList) {
			l.Deleted = []api.DeletedSite{{Domain: domain("lost.example"), Last: p.time.Add(-24 * time.Hour), Places: []string{"local"}}}
		}, []string{"Not on this server", "lost.example", "kept until root deletes it"}},
	} {
		q := newBackupPanel(t)
		tt.change(&q.list)
		wantText(t, tt.name, q.get("/backups"), tt.want...)
	}
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("no", nil) })
	wantText(t, "no answer", p.get("/backups"), "It is not known how the backups are. The server agent could not check")
}

// A page that nobody looks at must not keep its session alive.
func TestRoutesThatPagesAskForAreAutomatic(t *testing.T) {
	n := 0
	for _, rt := range newBackupPanel(t).routes {
		if strings.HasSuffix(rt.pattern, "/wait") || strings.HasSuffix(rt.pattern, "/progress") {
			if n++; !rt.automatic {
				t.Errorf("route %s", rt.pattern)
			}
		}
	}
	if n < 7 {
		t.Errorf("only %d routes", n)
	}
}

// Whoever takes over the web process, or an account, must not find a way here.
func TestBackupsCannotBeDeletedOrTurnedOff(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	p.list.Snapshots = []api.BackupSnapshot{{Place: api.BackupLocal, ID: snapID, Time: p.time}}
	p.check = &api.SiteCheck{Sites: []api.CheckedSite{{Domain: domain("a.example")}}}
	p.list.Deleted = []api.DeletedSite{{Domain: domain("gone.example"), Last: p.time, Places: []string{api.BackupLocal}}}
	for _, path := range []string{"/backups", sitePath(site) + "/backups", "/backups/restore/gone.example"} {
		page := p.get(path)
		for n := range page.nodes() {
			action := attr(n, "action")
			switch {
			case n.Data != "form" || !strings.Contains(action, "backup"):
			case action == "/backups/run", action == "/backups/schedule", action == sitePath(site)+"/backups/run", action == sitePath(site)+"/backups/restore", action == "/backups/restore/gone.example":
			default:
				t.Errorf("%s has a form for %s", path, action)
			}
		}
	}
	jobs := p.jobs()
	for _, hours := range []string{"", "0", "-1", "48", "720", "24h"} {
		if res := p.post("/backups/schedule", "hours", hours); res.StatusCode != 422 {
			t.Errorf("hours %q: %d", hours, res.StatusCode)
		}
	}
	if p.jobs() != jobs {
		t.Error("a schedule that does not exist was queued")
	}
	for _, rt := range p.routes {
		if strings.Contains(rt.pattern, "backups") && (strings.Contains(rt.pattern, "delete") || strings.Contains(rt.pattern, "retention")) {
			t.Errorf("route %s", rt.pattern)
		}
	}
}

func TestBackupsAreStartedAndScheduled(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	for _, tt := range []struct {
		path, title, op, payload, back string
		fields                         []string
	}{
		{"/backups/run", "Back up everything", api.OpBackupRun, `{"Site":null}`, "/backups", nil},
		{"/backups/schedule", "Back up every 6 hours", api.OpBackupSchedule, `{"Hours":6}`, "/backups", []string{"hours", "6"}},
		{sitePath(site) + "/backups/run", "Back up a.example", api.OpBackupRun, `{"Site":"a.example"}`, sitePath(site) + "/backups", []string{"version", p.version()}},
	} {
		res := p.post(tt.path, tt.fields...)
		recent, err := p.Store.RecentJobs(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		job := recent[0]
		if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != tt.op || string(job.Payload) != tt.payload || job.Title != tt.title {
			t.Errorf("%s: %d %+v", tt.path, res.StatusCode, job)
		}
		p.wantAudit(fmt.Sprintf("admin | %s | %s | %s | queued as job %d", tt.op, tt.title, clientIP, job.ID))
		p.finish(store.JobSucceeded, "")
		if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+tt.back+`"`) {
			t.Errorf("%s: no way back: %s", tt.path, done.text())
		}
	}
}

func TestFewerBackupsNeedACode(t *testing.T) {
	p := newBackupPanel(t)
	p.list.Hours = 6
	jobs := p.jobs()
	page := p.get("/backups")
	question := p.panel.change(page, "/backups/schedule", "hours", "24")
	wantText(t, "fewer", question, "every day instead of every 6 hours", "up to 24 hours")
	if p.jobs() != jobs {
		t.Fatal("changed without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 || p.jobs() != jobs+1 {
		t.Errorf("with a code: %d %s", res.StatusCode, res.text())
	}
	for _, hours := range []string{"6", "1"} {
		if res := p.post("/backups/schedule", "hours", hours); res.StatusCode != 303 {
			t.Errorf("every %s hours: %d %s", hours, res.StatusCode, res.text())
		}
	}
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("x", nil) })
	wantText(t, "not known", p.post("/backups/schedule", "hours", "1"), "not known how often that happens now")
}

func TestBackupsPageWaitsForTheEnd(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	for _, path := range []string{"/backups", sitePath(site) + "/backups"} {
		if strings.Contains(p.get(path).body, "every 5s") {
			t.Errorf("%s waits for nothing", path)
		}
		p.change(func() { p.list.Running = true })
		wantText(t, path, p.get(path), "running")
		if !strings.Contains(p.get(path).body, `hx-get="`+path+`/wait"`) {
			t.Errorf("%s does not wait", path)
		}
		if res := p.get(path+"/wait", "HX-Request", "true"); res.StatusCode != 204 {
			t.Errorf("%s: %d while it runs", path, res.StatusCode)
		}
		p.change(func() { p.list.Running = false })
		if res := p.get(path+"/wait", "HX-Request", "true"); res.Header.Get("HX-Refresh") != "true" {
			t.Errorf("%s: %d %v", path, res.StatusCode, res.Header)
		}
	}
}

func TestSiteBackups(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/backups"
	wantText(t, "none", p.get(path), "There is no backup of this site yet")

	for i := range 45 {
		p.list.Snapshots = append(p.list.Snapshots, api.BackupSnapshot{Place: api.BackupLocal, ID: fmt.Sprintf("%064x", i), Time: p.time.Add(-time.Duration(i) * time.Hour), Size: 5 << 20})
	}
	p.list.Snapshots[0].ID, p.list.Snapshots[0].Time = strings.Repeat("0", 6)+"ab"+strings.Repeat("0", 56), time.Date(2026, 12, 23, 10, 0, 30, 0, time.UTC)
	p.list.Snapshots[1].Reason, p.list.Snapshots[2].Place = api.BackupBeforeRestore, api.BackupRemote
	p.list.Places[1].Site = &api.BackupSite{Domain: domain("a.example"), LastSuccess: p.time.Add(-72 * time.Hour), Error: "the remote repository: no answer within 1m0s", Note: "2 directories or files are not in the backup"}
	page := p.get(path)
	wantText(t, "list", page, "23 Dec 2026, 10:00 UTC 000000ab On this server", "5.0 MB", "On this server", "Remote", "Before a restore", "no answer within", "2 directories or files", "Remote Failed the remote repository: no answer within 1m0s. 2 directories", "45 backups, the oldest from ")
	// Two of the same minute, one of them before a restore, are not the same.
	wantText(t, "to choose from", page, "23 Dec 2026, 10:00:30 UTC, on this server, ID 000000ab")
	if got := page.form(path + "/restore").Get("backup"); got != "local "+p.list.Snapshots[0].ID {
		t.Errorf("chosen at first: %q", got)
	}
}

// The job of a restore can end before the restore does. The tab then tells how that went.
func TestTheTabTellsHowTheLastRestoreWent(t *testing.T) {
	p := newBackupPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/backups"
	p.list.Snapshots = []api.BackupSnapshot{{Place: api.BackupLocal, ID: snapID, Time: p.time}}
	began := p.time.Add(-3 * time.Hour)
	if page := p.get(path); strings.Contains(page.text(), "Last restore") {
		t.Errorf("there was none: %s", page.text())
	}
	for _, tt := range []struct {
		last    api.BackupRestored
		running bool
		want    []string
	}{
		{api.BackupRestored{Began: began, Ended: began.Add(time.Minute)}, false, []string{"Last restore", backupTime(began), "Succeeded"}},
		{api.BackupRestored{Began: began, Ended: began.Add(time.Minute), Error: "the database shop <b> could not be restored"}, false, []string{"Last restore", backupTime(began), "Failed", "the database shop <b> could not be restored"}},
		{api.BackupRestored{Began: began}, false, []string{"Last restore", backupTime(began), "Cut off"}},
		{api.BackupRestored{Began: began}, true, []string{"A backup or a restore is running"}},
	} {
		p.change(func() { p.list.LastRestore, p.list.Running = &tt.last, tt.running })
		page := p.get(path)
		wantText(t, fmt.Sprintf("%+v", tt.last), page, tt.want...)
		if tt.running && strings.Contains(page.text(), "Last restore") {
			t.Errorf("it goes on, and the page says how it went: %s", page.text())
		}
	}
}

func TestRestoreABackup(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/backups"
	p.list.Snapshots = []api.BackupSnapshot{{Place: api.BackupLocal, ID: snapID, Time: p.time.Add(-time.Hour)}}
	jobs := p.jobs()
	unused := p.code()
	for _, tt := range []struct {
		name, backup, what, version, code string
		status                            int
		want                              string
	}{
		{"no code", "local " + snapID, "both", p.version(), "", 200, "Replaced: all files in /var/www/a.example, and the content and passwords of its databases, also of one that was deleted since then. If a password was changed since then because somebody knew it, change it again."},
		{"what somebody has changed", "local " + snapID, "both", p.version(), "", 200, "Changes by hand to the files of its configuration go as well"},
		{"what stays with files", "local " + snapID, "files", p.version(), "", 200, "Stays: its settings, cron jobs, programs, SSH keys and databases."},
		{"what stays with databases", "local " + snapID, "databases", p.version(), "", 200, "Stays: its files, settings, cron jobs, programs and SSH keys, and a database that is not in the backup. "},
		{"what is lost meanwhile", "local " + snapID, "both", p.version(), "", 200, "Can be lost: what changes there while this runs, such as a new order. That can take an hour for a large site. If it matters, disable the site"},
		{"files", "local " + snapID, "files", p.version(), "", 200, "the databases get the passwords that they had then"},
		{"databases", "local " + snapID, "databases", p.version(), "", 200, "Replaced: the content of its databases, also of one that was deleted since then, which gets its password of that time again. Stays: its files, settings"},
		{"wrong code", "local " + snapID, "both", p.version(), "000000", 422, "Wrong code"},
		{"another backup", "local " + strings.Repeat("b", 64), "both", p.version(), unused, 422, "This backup does not exist any more"},
		{"another place", "remote " + snapID, "both", p.version(), unused, 422, "This backup does not exist any more"},
		{"nothing", "local " + snapID, "", p.version(), unused, 422, "Choose what to restore"},
		{"an old page", "local " + snapID, "both", "99", unused, 409, "changed meanwhile"},
	} {
		res := p.post(path+"/restore", "version", tt.version, "backup", tt.backup, "what", tt.what, codeField, tt.code)
		if res.StatusCode != tt.status || !strings.Contains(res.text(), tt.want) {
			t.Errorf("%s: %d %s", tt.name, res.StatusCode, res.text())
		}
	}
	if question := p.post(path+"/restore", "version", p.version(), "backup", "local "+snapID, "what", "both"); !strings.Contains(question.body, `class="btn btn-danger">Restore the site`) {
		t.Errorf("the button of a restore does not look like the one before: %s", question.body)
	}
	question := p.post(path+"/restore", "version", p.version(), "backup", "local "+snapID, "what", "both")
	points := 0
	for n := range question.nodes() {
		if n.Data == "li" && n.Parent != nil && attr(n.Parent, "class") == "question" {
			points++
		}
	}
	for most, has := range map[int]struct {
		redis    hasRedis
		programs hasPrograms
	}{151: {}, 166: {redis: hasRedis{Names: ident.RedisNames()}}, 178: {hasRedis{Names: ident.RedisNames()}, hasPrograms{some: true}}} {
		if words := len(strings.Fields(inQuestion(restoreQuestion(site, api.BackupRestore{Files: true, Databases: true}, describeBackup(p.list.Snapshots[0]), has.redis, has.programs)))); points != 4 || words > most {
			t.Errorf("nobody reads %d points with %d words", points, words)
		}
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
	if p.jobs() != jobs {
		t.Fatal("restored without a confirmation")
	}
	res := p.post(path+"/restore", "version", p.version(), "backup", "local "+snapID, "what", "files", codeField, p.code())
	recent, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	job := recent[0]
	want := fmt.Sprintf(`{"Site":"a.example","Place":"local","Snapshot":%q,"Files":true,"Databases":false}`, snapID)
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpBackupRestore || string(job.Payload) != want ||
		job.Title != "Restore the files of a.example from the backup aaaaaaaa of "+backupTime(p.list.Snapshots[0].Time) {
		t.Errorf("%d %+v", res.StatusCode, job)
	}
	p.wantAudit(fmt.Sprintf("admin | backup.restore | %s | %s | queued as job %d", job.Title, clientIP, job.ID))
}

// Whoever has lost a server and creates a site by hand gets an empty one, whose backups take
// the place of those that he needs.
func TestANewSiteWithOldBackupsIsAQuestion(t *testing.T) {
	p := newBackupPanel(t)
	p.change(func() {
		p.state = api.SiteState{}
		p.list.Deleted = []api.DeletedSite{{Domain: domain("lost.example"), Last: p.time.Add(-20 * 24 * time.Hour), Places: []string{"remote"}}}
	})
	if res := p.createSite("domain", "other.example", "kind", "static"); res.StatusCode != 303 {
		t.Fatalf("a site without backups: %d %s", res.StatusCode, res.text())
	}
	p.change(func() { p.listFails = true })
	wantText(t, "not known", p.createSite("domain", "third.example", "kind", "static"), "not known whether there are backups of a site third.example")
	p.change(func() { p.listFails = false })
	res := p.createSite("domain", "lost.example", "kind", "static")
	wantText(t, "the question", res, "There are backups of a site lost.example", "the last one from "+backupTime(p.time.Add(-20*24*time.Hour)), "restore it on the page Backups")
	form := res.form("/sites")
	form.Set(codeField, p.code())
	if res := p.submit("/sites", form); res.StatusCode != 303 {
		t.Errorf("with a code: %d %s", res.StatusCode, res.text())
	}
}

// Root has deleted the site on the server. An empty one in its place would push its backups out, so
// no form creates it by the way.
func TestAMissingSiteIsNotCreatedByTheWay(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	path, version := sitePath(site), p.version()
	form := p.get(path + "/settings").form(path + "/settings")
	p.change(func() { p.state, p.check = api.SiteState{}, &api.SiteCheck{Sites: []api.CheckedSite{}} })
	overview := p.get(path + "/server")
	wantText(t, "without backups", overview, "does not exist on the server", "There is no backup of it, so it cannot be restored", "Delete it from the panel as well", "Create it anew")
	if strings.Contains(overview.text(), "Apply the settings again") || strings.Contains(overview.body, path+"/backups") {
		t.Errorf("%s", overview.text())
	}
	p.change(func() {
		p.list.Deleted = []api.DeletedSite{{Domain: domain("a.example"), Last: p.time.Add(-time.Hour), Places: []string{"local"}}}
	})
	overview = p.get(path + "/server")
	wantText(t, "with backups", overview, "the last one from "+backupTime(p.time.Add(-time.Hour)), "Restore it from a backup Delete it from the panel as well Create it anew, empty")
	if !strings.Contains(overview.body, `href="`+path+`/backups"`) || strings.Contains(overview.text(), "sudo") {
		t.Errorf("no way to the restore: %s", overview.body)
	}

	jobs := p.jobs()
	for _, tab := range []string{"settings", "php", "tls", "access", "databases", "cron", "ssh", "backups"} {
		wantText(t, tab, p.get(path+"/"+tab), "The server does not have this site any more")
	}
	unused := p.code()
	form.Set("public_dir", "other")
	form.Set(codeField, unused)
	for what, res := range map[string]response{
		"settings":    p.submit(path+"/settings", form),
		"apply":       p.post(path+"/apply", "version", version),
		"php":         p.post(path+"/php", "version", version, "memory", "512"),
		"certificate": p.post(path+"/tls/mode", "version", version, "mode", "selfsigned"),
		"access":      p.post(path+"/access", "version", version, "blocked", "192.0.2.7", codeField, unused),
		"password":    p.post(path+"/access/password", "version", version, "user", "x", "password", goodPassword, "password2", goodPassword, codeField, unused),
	} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "The server does not have this site any more") {
			t.Errorf("%s: %d %s", what, res.StatusCode, res.text())
		}
	}
	question := p.post(path+"/recreate", "version", version)
	wantText(t, "a new beginning", question, "creates a.example anew", "without any files or databases", "take the place of the old ones", "restore it on the page Backups")
	if p.jobs() != jobs {
		t.Fatal("created without a code")
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if site := p.site(); !site.Creating() || site.Job.Title != "Create a.example anew" {
		t.Errorf("%+v", site.Job)
	}
	// It failed. The next try is still the one that was confirmed.
	p.finish(store.JobFailed, "nginx rejected it")
	if res := p.post(path+"/apply", "version", p.version()); res.StatusCode != 303 || !p.site().Creating() {
		t.Errorf("try again: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	p.change(func() { p.state, p.check = api.SiteState{Exists: true}, nil })
	if res := p.post(path+"/recreate", "version", p.version()); res.StatusCode != 409 && res.StatusCode != 503 {
		t.Errorf("one that is there: %d %s", res.StatusCode, res.text())
	}
	if res := p.post(path+"/apply", "version", p.version()); res.StatusCode != 303 || p.site().Creating() {
		t.Errorf("a site that is there: %d, %s", res.StatusCode, p.site().Job.Payload)
	}
}

// The agent does not know the site, so it makes no last backup, and the days of the real one go on.
func TestTheDeletionOfALostSiteSaysWhatIsLeft(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site)
	schedule, err := ident.ParseCronExpr("0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, api.CronJob{Schedule: schedule, Command: "true"}, "x", p.session().UserID, p.time); err != nil {
		t.Fatal(err)
	}
	p.change(func() { p.state, p.check = api.SiteState{}, &api.SiteCheck{Sites: []api.CheckedSite{}} })
	last := p.time.AddDate(0, 0, -13)
	deleted := api.DeletedSite{Domain: domain("a.example"), Last: last, Places: []string{api.BackupLocal, api.BackupRemote}, Expires: true}
	for name, tt := range map[string]struct {
		change func()
		want   string
	}{
		"none":    {func() { p.list.Deleted = nil }, "There is no backup of it."},
		"one":     {func() { p.list.Deleted = []api.DeletedSite{deleted} }, "from " + backupTime(last) + " and is kept until " + last.AddDate(0, 0, 14).Format("2 Jan 2006") + ". As long as it is there, the page Backups can bring the site back."},
		"lost":    {func() { d := deleted; d.Expires = false; p.list.Deleted = []api.DeletedSite{d} }, "is kept until root deletes it"},
		"waiting": {func() { p.list.Deleted, p.list.Places[1].AsksRetention = []api.DeletedSite{deleted}, true }, "is kept until somebody says on the server for how many days"},
	} {
		p.change(tt.change)
		page := p.deletion(site)
		wantText(t, name, page, "The server does not have a.example, so this only removes it from the panel, with 1 cron job and 0 SSH keys that are listed here. No backup is made", tt.want)
		if strings.Contains(page.text(), "last backup is made first") || strings.Contains(page.text(), "/var/www/a.example,") {
			t.Errorf("%s: %s", name, page.text())
		}
		p.change(func() { p.list.Places[1].AsksRetention = false })
	}
	p.change(func() { p.listFails = true })
	wantText(t, "not known", p.deletion(site), "It is not known right now whether there are backups of it")
	p.change(func() { p.listFails, p.list.Deleted = false, []api.DeletedSite{deleted} })

	// Root has brought it back meanwhile. What was confirmed was not its deletion.
	form := p.deletion(site).form(path + "/delete")
	form.Set("confirm_domain", "a.example")
	question := p.submit(path+"/delete", form)
	wantText(t, "question", question, "only removes it from the panel")
	jobs := p.jobs()
	p.change(func() {
		p.state, p.check = api.SiteState{Exists: true}, &api.SiteCheck{Sites: []api.CheckedSite{{Domain: domain("a.example")}}}
	})
	if res := p.confirm(question); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("a site that has come back: %d %s", res.StatusCode, res.text())
	}
}

// Whoever tries again to create a site may have forgotten that there was one.
func TestTryingAgainNamesEarlierBackups(t *testing.T) {
	p := newBackupPanel(t)
	p.change(func() {
		p.state, p.check = api.SiteState{}, &api.SiteCheck{Sites: []api.CheckedSite{}}
		p.list.Deleted = []api.DeletedSite{{Domain: domain("a.example"), Last: p.time.Add(-time.Hour), Places: []string{api.BackupLocal}}}
	})
	if res := p.confirm(p.createSite("domain", "a.example")); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobFailed, "nginx rejected it")
	path := sitePath(p.site())
	page := p.get(path)
	wantText(t, "with backups", page, "There are backups of a site with this name", "Try again Restore the earlier site")
	if !strings.Contains(page.body, `href="`+path+`/backups">Restore the earlier site`) {
		t.Errorf("no way to the restore: %s", page.body)
	}
	p.change(func() { p.list.Deleted = nil })
	if page := p.get(path); !strings.Contains(page.text(), "Try again") || strings.Contains(page.text(), "Restore the earlier site") {
		t.Errorf("without: %s", page.text())
	}
	if res := p.post(path+"/apply", "version", p.version()); res.StatusCode != 303 {
		t.Errorf("no code is needed: %d %s", res.StatusCode, res.text())
	}
}

// Each place can keep backups for another time. What is said about a site that is deleted counts only the
// days, because its weekly and monthly backups go with the others.
func TestHowLongBackupsAreKept(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	p.list.Snapshots = []api.BackupSnapshot{{Place: api.BackupLocal, ID: snapID, Time: p.time.Add(-time.Hour)}}
	last := p.time.AddDate(0, 0, -5)
	p.list.Deleted = []api.DeletedSite{{Domain: domain("gone.example"), Last: last, Places: []string{api.BackupLocal, api.BackupRemote}, Expires: true}}
	databases, tab := sitePath(site)+"/databases", sitePath(site)+"/backups"
	until := func(days int) string { return "kept until " + last.AddDate(0, 0, days).Format("2 Jan 2006") }

	p.change(func() { p.list.Places[1].Keep = api.BackupKeep{Days: 14, Weeks: 8, Months: 1} })
	wantText(t, "weeks", p.get("/backups"), "How long they are kept On this server: 14 days Remote: 14 days, then one of each week or month: 8 weeks and 1 month", until(14), "backup retention --days 14")
	const beyond = "or longer stays the newest one of each of the last 8 weeks that have one and of the latest month that has one (remote)"
	wantText(t, "weeks", p.get(tab), "How long they are kept On this server: 14 days Remote: 14 days, then one of each week or month: 8 weeks and 1 month")
	wantText(t, "weeks", p.databaseQuestion(databases), "as long as that is kept (14 days; f"+beyond+")")
	wantText(t, "weeks", p.deletion(site), "The backup is kept for 14 days. When that time is over, it is deleted together with all earlier backups of a.example, also those of weeks and months and of a server that was lost.")

	p.change(func() { p.list.Places[0].Keep.Days = 7 })
	wantText(t, "days", p.get("/backups"), "On this server: 7 days Remote: 14 days", until(14), "backup retention --days N")
	wantText(t, "days", p.deletion(site), "The backup is kept for at least 7 days.")
	// What the remote place would delete does not matter while it deletes nothing.
	p.change(func() { p.list.Places[1].KeepsAll = true })
	wantText(t, "append-only", p.get(tab), "On this server: 7 days Remote: as long as the storage keeps them. This server deletes nothing there.")
	p.change(func() { p.list.Places[0].Keep.Days, p.list.Places[1].Keep.Days = 14, 7 })
	wantText(t, "append-only", p.get(tab), "On this server: 14 days Remote: as long as")
	p.change(func() {
		p.list.Deleted[0].Places, p.list.Places[1].KeepsAll = []string{api.BackupRemote}, false
	})
	wantText(t, "only in one place", p.get("/backups"), until(7))
}

// databaseQuestion asks for the deletion of the first database on the tab.
func (p *backupPanel) databaseQuestion(tab string) response {
	form := p.get(tab).form(tab + "/delete")
	name, _, _ := strings.Cut(form.Get("database"), " ")
	form.Set("confirm_name", name)
	return p.submit(tab+"/delete", form)
}

func TestDeletionTextsAreTrue(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	p.list.Snapshots = []api.BackupSnapshot{{Place: api.BackupLocal, ID: snapID, Time: p.time.Add(-time.Hour)}}
	databases := sitePath(site) + "/databases"
	wantText(t, "site", p.deletion(site), "A last backup is made first", "If that fails, nothing is deleted", "until the site is stopped, may not be in it", "kept for 14 days", "When that time is over, it is deleted together with all earlier backups of a.example", "Until then, the page Backups can bring the site back")
	wantText(t, "database", p.databaseQuestion(databases), "at the last backup of the site, from "+backupTime(p.list.Snapshots[0].Time))
	for name, page := range map[string]response{"site": p.deletion(site), "database": p.databaseQuestion(databases)} {
		if text := page.text(); strings.Contains(text, "cannot be undone") {
			t.Errorf("%s: %s", name, text)
		}
	}
	p.change(func() { p.list.Places[1].KeepsAll = true })
	wantText(t, "append-only", p.deletion(site), "at least 14 days", "In the remote place, this server deletes nothing")
	wantText(t, "append-only", p.databaseQuestion(databases), "at least 14 days")
	wantText(t, "append-only", p.get(sitePath(site)+"/backups"), "On this server: 14 days Remote: as long as")
	p.change(func() { p.list.Snapshots = nil })
	wantText(t, "a database without a backup", p.databaseQuestion(databases), "There is no backup of this site, so this cannot be undone")
	p.change(func() { p.list = api.BackupList{} })
	wantText(t, "without backups", p.deletion(site), "sudo simple-panel setup")
}

func TestSitesOfTheServerAreImported(t *testing.T) {
	p := newBackupPanel(t)
	p.activeSite("a.example")
	spec := api.SiteSpec{Domain: domain("restored.example"), User: ident.DeriveSiteUser(domain("restored.example")), Kind: api.KindStatic, Enabled: true}
	schedule, err := ident.ParseCronExpr("0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	p.records = []api.SiteRecord{{Spec: spec, CronJobs: []api.CronJob{{ID: 5, Schedule: schedule, Command: "true", Enabled: true}}}}
	wantText(t, "list", p.get("/sites"), "restored.example", "a.example")
	sites, err := p.Store.Sites(t.Context())
	if err != nil || len(sites) != 2 || sites[1].Status() != store.SiteActive {
		t.Fatalf("sites = %+v, %v", sites, err)
	}
	p.wantAudit("panel | site.import | restored.example | " + clientIP + " | ok")
	wantText(t, "cron", p.get(sitePath(sites[1])+"/cron"), "true")
	entries := len(p.audited())
	p.get("/sites")
	if len(p.audited()) != entries {
		t.Error("imported again")
	}

	// Whoever has restored one on the server looks at the first page, and wants to know there
	// what it lacks.
	first := newBackupPanel(t)
	first.records = p.records
	if home := first.get("/"); !strings.Contains(home.body, `href="/sites"`) || strings.Contains(home.text(), "No sites yet") {
		t.Errorf("the dashboard has no site: %s", home.text())
	}

	// A site that a job of the panel is deleting right now is no site to import.
	q := newBackupPanel(t)
	q.records = p.records
	q.createSite("domain", "b.example")
	q.get("/sites")
	if sites, _ := q.Store.Sites(t.Context()); len(sites) != 1 {
		t.Errorf("imported while a job runs: %+v", sites)
	}
}

// A backup without a database must not look like one that has everything.
func TestRemarksOfBackups(t *testing.T) {
	for _, test := range []struct {
		reason  string
		lacking bool
		want    string
	}{
		{"", false, ""}, {"", true, ", lacks a database"},
		{api.BackupBeforeRestore, false, ", before a restore"}, {api.BackupBeforeDeletion, true, ", before a deletion, lacks a database"},
	} {
		b := describeBackup(api.BackupSnapshot{Place: api.BackupRemote, ID: snapID, Reason: test.reason, Lacking: test.lacking, Time: time.Date(2026, 12, 23, 10, 0, 30, 0, time.UTC)})
		if got, want := texts.InEnglish(b.label()), "23 Dec 2026, 10:00:30 UTC, remote, ID aaaaaaaa"+test.want; got != want || len(b.Remarks) != strings.Count(test.want, ",") {
			t.Errorf("%+v: %q", test, got)
		}
	}
}

func manySites(n int) (names []string) {
	for i := range n {
		names = append(names, fmt.Sprintf("s%02d.example", i))
	}
	return names
}

// Sites that were not saved are one warning, apart from the places that work. It is urgent only if there is nothing recent.
func TestSitesWithoutABackup(t *testing.T) {
	p := newServerPanel(t)
	names := []string{"a.example", "b.example", "c.example", "d.example", "e.example", "f.example", "g.example"}
	for _, name := range names {
		p.activeSite(name)
	}
	hours := func(n int) time.Time { return p.time.Add(-time.Duration(n) * time.Hour) }
	well := api.PlaceItself{LastSuccess: hours(8)}
	// The states come in any order, so none may leave anything behind.
	reset := func() {
		p.backups.Places = []api.BackupPlace{{Name: api.BackupLocal, LastRun: hours(8), LastSuccess: hours(8)}, {Name: api.BackupRemote, LastRun: hours(8), LastSuccess: hours(8)}}
		clear(p.broken)
		p.backups.Hours, p.backups.Running, p.status.Started = 24, false, hours(100)
	}
	// fails has a site fail in a place, where its last good backup is so many hours old.
	fails := func(place int, name, reason string, old int) {
		one := api.BackupSite{Domain: domain(name), Error: reason, LastSuccess: hours(old)}
		at := &p.backups.Places[place]
		at.Error, at.Failing, at.Sites = strings.TrimSpace(at.Error+"\n"+name+": "+reason), append(at.Failing, one), append(at.Sites, one)
	}
	// lacks says that this was only because of lost databases, and all else was saved an hour ago.
	lacks := func(place int, databases []string) {
		at := &p.backups.Places[place]
		for _, one := range []*api.BackupSite{&at.Failing[len(at.Failing)-1], &at.Sites[len(at.Sites)-1]} {
			one.Lacks, one.LastSaved = databases, hours(1)
		}
	}
	saved := func(place int, name string, old int) {
		at := &p.backups.Places[place]
		at.Sites = append(at.Sites, api.BackupSite{Domain: domain(name), LastSuccess: hours(old)})
	}
	itself := func(local, remote api.PlaceItself) {
		p.backups.Places[0].Own, p.backups.Places[1].Own = &local, &remote
	}
	down := api.PlaceItself{LastSuccess: hours(32), Error: "the network is down", Whole: true}
	for name, tt := range map[string]struct {
		change func()
		want   []string // "KEY LEVEL TITLE: NAMES"
		text   []string // of the first one
	}{
		"in both places": {func() {
			itself(well, well)
			fails(0, "a.example", "the table orders cannot be read", 32)
			fails(1, "a.example", "the table orders cannot be read", 32)
		}, []string{"warning The last backup of a.example did not succeed: a.example"}, []string{"Its earlier backups stay", "a.example, on this server and in the remote place: the table orders cannot be read."}},
		"in one place, for long": {func() {
			itself(well, well)
			p.backups.Places[1].LastSuccess = hours(500) // the last one that was complete
			fails(1, "a.example", "too slow", 500)
			saved(0, "a.example", 8)
		}, []string{"warning The last backup of a.example did not succeed: a.example"}, []string{"a.example, in the remote place: too slow."}},
		"nothing recent anywhere": {func() {
			itself(well, well)
			fails(0, "a.example", "x", 49)
			fails(1, "a.example", "x", 60)
			fails(0, "b.example", "y", 32)
		}, []string{"danger a.example has no recent backup: a.example", "warning The last backup of b.example did not succeed: b.example"}, []string{"what changes on it is saved nowhere"}},
		"never one": {func() {
			itself(well, well)
			fails(0, "a.example", "x", 0)
			p.backups.Places[0].Sites[0].LastSuccess, p.backups.Places[0].Sites[0].OfRun = time.Time{}, true
			p.backups.Places[0].Failing[0] = p.backups.Places[0].Sites[0]
		}, []string{"danger a.example has no recent backup: a.example"}, nil},
		"a new one, before the first run": {func() {
			itself(well, well)
			fails(0, "a.example", "x", 0)
			p.backups.Places[0].Sites[0].LastSuccess, p.backups.Places[0].Failing[0].LastSuccess = time.Time{}, time.Time{}
		}, []string{"warning The last backup of a.example did not succeed: a.example"}, []string{"It has none yet. The next attempt comes by itself."}},
		"another reason in each place": {func() {
			itself(well, well)
			fails(0, "a.example", "the table orders cannot be read", 32)
			fails(1, "a.example", "the upload took more than 24 hours", 32)
		}, []string{"warning The last backup of a.example did not succeed: a.example"}, []string{"a.example, on this server: the table orders cannot be read. And in the remote place: the upload took more than 24 hours."}},
		"a lost database, for long": {func() {
			itself(well, well)
			for place := range 2 {
				fails(place, "a.example", "MariaDB does not have the database shop any more", 500)
				lacks(place, []string{"shop"})
			}
		}, []string{"warning The backups of a.example lack a database: a.example"}, []string{"Everything else is saved. Restore the databases from an earlier backup", "a.example: shop."}},
		"lost databases of several sites, one of which has more": {func() {
			itself(well, well)
			fails(0, "a.example", "x", 500)
			lacks(0, []string{"shop", "b", "c", "d", "e"})
			fails(0, "b.example", "x", 500)
			lacks(0, []string{"blog"})
			fails(0, "c.example", "x", 32)
			lacks(0, []string{"wiki"})
			fails(1, "c.example", "the network is slow", 32)
		}, []string{"warning The last backup of c.example did not succeed: c.example", "warning The backups of 3 sites lack a database: a.example b.example c.example"}, []string{"c.example, in the remote place: the network is slow."}},
		"many lost databases with long names, and the other place fails as well": {func() {
			itself(well, well)
			fails(0, "a.example", "MariaDB does not have the database x any more", 32)
			var lost []string
			for i := range 8 {
				lost = append(lost, fmt.Sprintf("a_customer_database_with_a_rather_long_name_%02d", i))
			}
			lacks(0, lost)
			fails(1, "a.example", "the upload took too long", 32)
		}, []string{"warning The last backup of a.example did not succeed: a.example", "warning The backups of a.example lack a database: a.example"}, []string{"a.example, in the remote place: the upload took too long."}},
		"a lost database, and nothing is saved any more": {func() {
			itself(well, well)
			fails(0, "a.example", "x", 500)
			lacks(0, []string{"shop"})
			p.backups.Places[0].Sites[0].LastSaved, p.backups.Places[0].Failing[0].LastSaved = hours(60), hours(60)
		}, []string{"danger a.example has no recent backup: a.example"}, nil},
		"the server was off for days, and makes a backup now": {func() {
			itself(well, well)
			p.status.Started, p.backups.Running, p.backups.Places[0].LastRun = hours(1), true, hours(80)
			fails(0, "a.example", "x", 90)
		}, []string{"warning The last backup of a.example did not succeed: a.example"}, nil},
		"it has failed for days, and the server was restarted": {func() {
			itself(well, well)
			p.status.Started, p.backups.Running = hours(1), true
			fails(0, "a.example", "x", 90)
		}, []string{"danger a.example has no recent backup: a.example"}, nil},
		"the place has failed for days, and the server was restarted": {func() {
			itself(well, api.PlaceItself{LastSuccess: hours(240), Error: "access denied", Whole: true})
			p.status.Started, p.backups.Running = hours(1), true
			saved(0, "a.example", 8)
		}, []string{"danger Backups: Remote: remote"}, []string{"more than 48 hours old", "access denied"}},
		"a backup every hour": {func() {
			p.backups.Hours = 1
			itself(api.PlaceItself{LastSuccess: hours(1)}, api.PlaceItself{LastSuccess: hours(1)})
			fails(0, "a.example", "x", 7)
			fails(0, "b.example", "x", 5)
		}, []string{"danger a.example has no recent backup: a.example", "warning The last backup of b.example did not succeed: b.example"}, nil},
		"more than have a name in the text": {func() {
			itself(well, well)
			for i := range 32 {
				fails(0, fmt.Sprintf("s%02d.example", i), "x", 32)
			}
		}, []string{"warning The last backups of 32 sites did not succeed: " + strings.Join(manySites(32), " ")}, []string{"s28.example, s29.example and 2 others."}},
		"a site whose record cannot be read": {func() {
			itself(well, well)
			p.broken["a.example"] = api.SiteUnknown
			fails(0, "a.example", "x", 500)
		}, []string{"danger a.example has no recent backup: a.example", "warning It is not known how a.example is: "}, nil},
		"a change that was cut off": {func() {
			itself(well, well)
			p.broken["a.example"] = api.SiteCutOff
			fails(0, "a.example", "x", 32)
		}, []string{"danger The last change of a.example is not finished: ", "warning The last backup of a.example did not succeed: a.example"}, nil},
		"many": {func() {
			itself(well, well)
			for _, name := range names {
				fails(0, name, strings.Repeat("long ", 100)+"\x1b[31m\nfile", 32)
			}
		}, []string{"warning The last backups of 7 sites did not succeed: " + strings.Join(names, " ")}, []string{"Earlier backups stay", "e.example, on this server: long long", "It is about a.example, b.example, c.example, d.example, e.example, f.example and g.example.", "The page Backups has the reasons of the other 2."}},
		// The place has a warning, and the sites are not told as if that were something else.
		"nobody reaches a place": {func() {
			itself(well, down)
			fails(1, "a.example", "from the day before", 56)
			saved(0, "a.example", 8)
		}, []string{"danger Backups: Remote: remote a.example"}, []string{"The last backup did not succeed: the network is down"}},
		"nobody reaches a place, and the site fails in the other one": {func() {
			itself(well, down)
			fails(0, "a.example", "x", 32)
			fails(1, "a.example", "x", 32)
			fails(1, "b.example", "x", 32)
			saved(0, "b.example", 8)
		}, []string{"danger Backups: Remote: remote b.example", "warning The last backup of a.example did not succeed: a.example"}, nil},
		// It fails there as well, which only the place can say: here it lacks no more than a database.
		"nobody reaches a place, and the site lacks a database in the other one": {func() {
			itself(well, down)
			fails(0, "a.example", "x", 32)
			lacks(0, []string{"shop"})
			fails(1, "a.example", "too slow", 32)
		}, []string{"danger Backups: Remote: remote a.example", "warning The backups of a.example lack a database: a.example"}, []string{"the network is down"}},
		"nobody reaches a place, and the site lacks a database in both": {func() {
			itself(well, down)
			for place := range 2 {
				fails(place, "a.example", "x", 32)
				lacks(place, []string{"shop"})
			}
		}, []string{"danger Backups: Remote: remote", "warning The backups of a.example lack a database: a.example"}, []string{"the network is down"}},
		"nobody reaches a place, and the site lacked a database only there": {func() {
			itself(well, down)
			fails(1, "a.example", "x", 32)
			lacks(1, []string{"shop"})
			saved(0, "a.example", 8)
		}, []string{"danger Backups: Remote: remote a.example"}, []string{"the network is down"}},
		"a place and a site": {func() {
			itself(api.PlaceItself{LastSuccess: hours(32), Error: "the panel: no"}, well)
			fails(0, "a.example", "x", 32)
		}, []string{"danger Backups: On this server: local", "warning The last backup of a.example did not succeed: a.example"}, []string{"The last backup did not succeed: the panel: no"}},
		"a place for long": {func() {
			itself(well, api.PlaceItself{LastSuccess: hours(60), Error: "the network is down", Whole: true})
			fails(1, "a.example", "x", 60)
			saved(0, "a.example", 8)
		}, []string{"danger Backups: Remote: remote a.example"}, []string{"more than 48 hours old", "the network is down"}},
		"before the first run after an update": {func() {
			fails(0, "a.example", "x", 32)
			saved(1, "a.example", 8)
		}, []string{"danger Backups: On this server: local a.example"}, []string{"a.example: x"}},
		"a site that is damaged": {func() {
			itself(well, well)
			p.broken["a.example"] = api.SiteNoFiles
			fails(0, "a.example", "its files are gone", 32)
		}, []string{"danger The files or the system user of a.example are gone: "}, nil},
		"one that the panel does not list": {func() {
			itself(well, well)
			fails(0, "foreign.example", "x", 32)
		}, []string{"warning The last backup of foreign.example did not succeed: foreign.example"}, nil},
	} {
		reset()
		tt.change()
		r := p.serverReport()
		p.wantTheSameAboutEachSite(name, r)
		var got []string
		for _, problem := range r.Problems {
			got = append(got, fmt.Sprintf("%s %s: %s", problem.Level, problem.Title, strings.Join(problem.Names, " ")))
			if strings.HasPrefix(problem.Key, "site-") {
				continue
			}
			want := map[bool]string{true: "backup-old", false: "backup-failed"}[strings.Contains(problem.Text, "hours old")]
			if strings.Contains(problem.Title, "lack a database") {
				want = "backup-lacks"
				if short := problem.Text[:min(len(problem.Text), 400)]; !strings.Contains(short, "Restore the databases") || !strings.Contains(short, "or delete what can go") {
					t.Errorf("%s: what to do comes too late: %s", name, problem.Text)
				}
			}
			if problem.Key != want || problem.Site != "" {
				t.Errorf("%s: %+v", name, problem)
			}
			if len(problem.Text) > 3000 || strings.Contains(problem.Text, "\x1b") {
				t.Errorf("%s: a text of %d bytes: %q", name, len(problem.Text), problem.Text)
			}
		}
		if len(got) > 0 && strings.HasPrefix(got[0], "danger ") && strings.Contains(got[0], "are gone") {
			got[0] = tt.want[0] // its words are not those of the backups
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s:\n%q, want\n%q", name, got, tt.want)
			continue
		}
		for _, part := range tt.text {
			if !strings.Contains(r.Problems[0].Text, part) {
				t.Errorf("%s: no %q in %q", name, part, r.Problems[0].Text)
			}
		}
		p.wantSameReport(p.get("/"))
	}
	// The page Backups does not call a place broken because of a site.
	reset()
	p.backups.Places[0].LastSuccess = hours(500)
	itself(well, well)
	fails(0, "a.example", "the table orders cannot be read", 500)
	page := p.get("/backups").text()
	if !strings.Contains(page, "Not complete") || !strings.Contains(page, "a.example No recent backup On this server: the table orders cannot be read. Its last backup there is from ") || strings.Contains(page, "hours old") {
		t.Errorf("the page: %s", page)
	}
}

// How a place does is its own matter, wherever its last backup is shown: a site that fails for weeks makes it no older.
func TestASiteMakesNoPlaceOlder(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	old, last := p.time.Add(-500*time.Hour), p.time.Add(-8*time.Hour)
	for i := range p.backups.Places {
		at := &p.backups.Places[i]
		one := api.BackupSite{Domain: domain("a.example"), Error: "x", LastSuccess: old}
		at.LastSuccess, at.Error, at.Own, at.Failing, at.Sites = old, "a.example: x", &api.PlaceItself{LastSuccess: last}, []api.BackupSite{one}, []api.BackupSite{one}
	}
	for _, place := range p.serverReport().Server.Backups.Places {
		if place.Failed || place.LastSuccess == nil || !place.LastSuccess.Equal(last) {
			t.Errorf("%+v", place)
		}
	}
	for _, path := range []string{"/", "/backups"} {
		page := p.get(path)
		if !strings.Contains(page.body, last.Format("2006-01-02T15:04")) {
			t.Errorf("%s does not say when the last backup was", path)
		}
	}
}

// A site that has lost a database is saved but for that, also in the list of the sites, and alone.
func TestTheListSaysWhenASiteWasSaved(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	saved := p.time.Add(-8 * time.Hour)
	for i := range p.backups.Places {
		at := &p.backups.Places[i]
		one := api.BackupSite{Domain: domain("a.example"), Error: "x", LastSuccess: p.time.Add(-500 * time.Hour), LastSaved: saved, Lacks: []string{"shop"}}
		at.Own, at.Failing, at.Sites, at.Site = &api.PlaceItself{LastSuccess: saved}, []api.BackupSite{one}, []api.BackupSite{one}, &one
	}
	for _, r := range []status.Report{p.serverReport(), p.siteReport(domain("a.example"), false)} {
		for _, place := range r.Sites[0].Backups {
			if place.LastSuccess == nil || !place.LastSuccess.Equal(saved) || !place.Failed {
				t.Errorf("%s: %+v", r.About, place)
			}
		}
		if !slices.ContainsFunc(r.Problems, func(p status.Problem) bool {
			return p.Key == "backup-lacks" && p.Level == status.Warning && strings.Contains(p.Text, "Restore the databases")
		}) {
			t.Errorf("%s: %+v", r.About, r.Problems)
		}
	}
}

// What a question says about the backups that stay for longer is what the commands of root say.
func TestTheNewestBackupsThatStay(t *testing.T) {
	for weeks := range 4 {
		for months := range 4 {
			keep, words := api.BackupKeep{Days: 14, Weeks: weeks, Months: months}, ""
			if newest := newestOf(keep); newest != nil {
				words = inQuestion(newest)
			}
			if words != keep.Beyond() {
				t.Errorf("%d weeks and %d months: %q, want %q", weeks, months, words, keep.Beyond())
			}
		}
	}
	list := api.BackupList{Places: []api.BackupPlace{{Name: api.BackupLocal, Keep: api.BackupKeep{Days: 14, Weeks: 1}}, {Name: api.BackupRemote, Keep: api.BackupKeep{Days: 14, Months: 2}}}}
	if got, want := inQuestion(keptBeyond(list)), "the newest one of the latest week that has one (on this server), and the newest one of each of the last 2 months that have one (remote)"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	list.Places[0].KeepsAll, list.Places[1].AsksRetention = true, true
	if got := keptBeyond(list); got != nil {
		t.Errorf("nothing expires, and it says %q", inQuestion(got))
	}
}
