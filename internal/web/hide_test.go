package web

import (
	"context"
	"database/sql"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/status"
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

	// Hidden as a danger, it is hidden as a warning, and shown when it gets worse again.
	disk.Percent = 96
	hides("The disk with / is 96% full")
	disk.Percent = 91
	look()
	wants("better", "disk-full")
	disk.Percent = 96
	wants("worse again")
	disk.Percent = 40

	// Another name in the same warning.
	p.files.Changed = []api.ChangedFile{{Path: "/etc/a", Hash: "1"}}
	hides("changed")
	wants("one file", "files-changed")
	p.files.Changed = append(p.files.Changed, api.ChangedFile{Path: "/etc/b", Hash: "2"})
	wants("a second one")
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
	if page := p.get("/"); len(shownOn(page)) != 1 || strings.Contains(page.body, "/warnings/hide") {
		t.Errorf("mails that do not go out can be hidden: %s", page.text())
	}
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
