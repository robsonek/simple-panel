package web

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Backups says if all is well. None of it may be there because something is missing.
const (
	calmHere   = "On this server In order last complete backup "
	calmRemote = "Remote In order last complete backup "
	calmNext   = "Next backup 23 Dec 2026, 20:01 UTC , every day"

	calmPlaces = calmHere + "|" + calmRemote
	siteSaved  = "last backup there is from 23 Dec 2026, 02:01 UTC ."
)

func inList(change func(l *api.BackupList), takes, says string) doubt {
	return doubt{func(p *serverPanel) { change(&p.backups) }, takes, says}
}

// inRemote changes the remote place alone.
func inRemote(change func(at *api.BackupPlace), says string) doubt {
	return doubt{func(p *serverPanel) { change(&p.backups.Places[1]) }, calmRemote, says}
}

// inSavedSite changes what the remote place says about the site.
func inSavedSite(change func(one *api.BackupSite), says string) doubt {
	return inRemote(func(at *api.BackupPlace) {
		change(&at.Sites[0])
		if at.Sites[0].Error != "" {
			at.Failing, at.Error = slices.Clone(at.Sites), "a.example: "+at.Sites[0].Error
		}
	}, says)
}

var timeOfTests = time.Date(2026, 12, 23, 10, 1, 0, 0, time.UTC) // once somebody has signed in

// doubtsAboutBackups has every field of the answer. A new one has to be added, after an answer to the question what the page
// says if it is bad.
var doubtsAboutBackups = map[reflect.Type]map[string][]doubt{
	reflect.TypeFor[api.BackupList](): {
		"Ready":       {inList(func(l *api.BackupList) { *l = api.BackupList{} }, calmPlaces+"|"+calmNext, "This server makes no backups.")},
		"Hours":       {inList(func(l *api.BackupList) { l.Hours = 1 }, calmPlaces+"|"+calmNext, "On this server: no recent backup. The last complete backup is more than 6 hours old.")},
		"Next":        {inList(func(l *api.BackupList) { l.Next = time.Time{} }, calmNext, "No backup is scheduled. Somebody has turned the timer off.")},
		"NextLater":   {inList(func(l *api.BackupList) { l.Next, l.NextLater = time.Time{}, true }, calmNext, "Next backup Known once the present one has ended.")},
		"NextUnknown": {inList(func(l *api.BackupList) { l.Next, l.NextUnknown = time.Time{}, true }, calmNext, "Next backup Not known The server does not tell.")},
		"Running":     {inList(func(l *api.BackupList) { l.Running = true }, stays, "A backup of everything is running.")},
		"Restoring":   noDoubt("it is about the site that was asked for"),
		"Places":      {inList(func(l *api.BackupList) { l.Places = l.Places[:1] }, calmRemote, "Remote Not set up If this server is lost, its backups are lost with it.")},
		"Snapshots":   noDoubt("it is about the site that was asked for"),
		"Newest":      noDoubt("the same"),
		"Deleted": {inList(func(l *api.BackupList) {
			l.Deleted = []api.DeletedSite{{Domain: domain("gone.example"), Last: timeOfTests.Add(-time.Hour), Places: []string{"local"}}}
		}, stays, "gone.example last backup 23 Dec 2026, 09:01 UTC , kept until root deletes it")},
		"LastRestore": noDoubt("it is about the site that was asked for"),
	},
	reflect.TypeFor[api.BackupPlace](): {
		"Name":    noDoubt("it only says which one it is"),
		"Address": {inRemote(func(at *api.BackupPlace) { at.Address = "" }, "Remote Address not known")},
		"LastRun": {
			inRemote(func(at *api.BackupPlace) {
				*at = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}
			}, "Remote: no complete backup. The server has been running for more than 48 hours, but no backup of everything has ended here."),
			inRemote(func(at *api.BackupPlace) {
				*at = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}
			}, "Remote Overdue Show"),
			{func(p *serverPanel) {
				at := &p.backups.Places[1]
				*at, p.status.Started = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}, p.time.Add(-time.Hour)
			}, calmRemote, "Remote Not used yet Show"},
			{func(p *serverPanel) {
				at := &p.backups.Places[1]
				*at, p.status.Started = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep, Sites: at.Sites}, p.time.Add(-time.Hour)
			}, calmRemote, "Remote No new one yet Show"},
			{func(p *serverPanel) {
				at := &p.backups.Places[1]
				*at, p.silent[api.OpServerStatus] = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}, true
			}, calmRemote, "Remote Not known Show"},
			inRemote(func(at *api.BackupPlace) { at.LastRun = timeOfTests.Add(time.Hour) }, "A time there is in the future"),
		},
		"LastSuccess": {inRemote(func(at *api.BackupPlace) { at.Own, at.LastSuccess = nil, time.Time{} }, "Remote: no complete backup. No backup of everything has succeeded here yet.")},
		"Error":       {inRemote(func(at *api.BackupPlace) { at.Own, at.Error = nil, "no answer" }, "Remote: the last backup did not succeed. No answer.")},
		"Since":       noDoubt("see TestAPlaceThatIsNew"),
		"LastBegan": {inRemote(func(at *api.BackupPlace) {
			at.LastBegan = at.LastRun.Add(-10 * time.Minute)
			at.Sites[0].LastSuccess, at.Sites[0].LastSaved = at.LastRun.Add(-time.Hour), time.Time{}
		}, "a.example Left out Remote: The last backup of everything left it out, most likely because something else was at work with it. Its last backup there is from 23 Dec 2026, 01:01 UTC ."),
			inRemote(func(at *api.BackupPlace) { at.LastBegan = timeOfTests.Add(time.Hour) }, "Remote Time not certain last complete backup")},
		"CutOff":        {inRemote(func(at *api.BackupPlace) { at.CutOff = timeOfTests.Add(-2 * time.Hour) }, "a.example Cut off Remote: The backup of everything that began at 23 Dec 2026, 08:01 UTC was cut off before this site was saved. Its "+siteSaved)},
		"CutOffUnknown": {inRemote(func(at *api.BackupPlace) { at.CutOffUnknown = true }, "Whether the last backup of everything was cut off is not known.")},
		"Checked": {
			inRemote(func(at *api.BackupPlace) { at.Checked = time.Time{} }, "Remote Not checked"),
			inRemote(func(at *api.BackupPlace) { at.Checked = timeOfTests.Add(-22 * 24 * time.Hour) }, "Remote Not checked"),
			inRemote(func(at *api.BackupPlace) { at.Checked = timeOfTests.Add(time.Hour) }, "Remote Time not certain"),
		},
		"CheckError":    {inRemote(func(at *api.BackupPlace) { at.CheckError = "pack 1 is damaged" }, "Remote: backups may be damaged. The last check has found a problem: pack 1 is damaged.")},
		"ExpiryError":   {inRemote(func(at *api.BackupPlace) { at.ExpiryError = "the clock is wrong" }, "Remote Old ones stay")},
		"KeepsAll":      {{func(p *serverPanel) { p.backups.Places[1].KeepsAll = true }, stays, "Remote: as long as the storage keeps them. This server deletes nothing there."}},
		"Keep":          noDoubt("it is shown as it is"),
		"AsksRetention": {inRemote(func(at *api.BackupPlace) { at.AsksRetention = true }, "Remote: Not said yet Nothing is deleted there")},
		"Own":           noDoubt("see PlaceItself, and without it, all counts for the place"),
		"Site":          noDoubt("it is about the site that was asked for"),
		"Failing": {inRemote(func(at *api.BackupPlace) {
			at.Failing = []api.BackupSite{{Domain: domain("unlisted.example"), Error: "x"}}
		}, "unlisted.example Failed Remote: x. There is no backup of it there.")},
		"Sites": {inRemote(func(at *api.BackupPlace) { at.Sites = nil }, "Remote Not all sites yet last backup 23 Dec 2026, 02:01 UTC Show")},
	},
	reflect.TypeFor[api.PlaceItself](): {
		"LastSuccess": {
			inRemote(func(at *api.BackupPlace) { at.Own.LastSuccess = timeOfTests.Add(-49 * time.Hour) }, "Remote: no recent backup. The last complete backup is more than 48 hours old."),
			inRemote(func(at *api.BackupPlace) { at.Own.LastSuccess = time.Time{} }, "Remote: no complete backup."),
			inRemote(func(at *api.BackupPlace) { at.Own.LastSuccess = timeOfTests.Add(time.Hour) }, "Remote Time not certain"),
		},
		"Error": {inRemote(func(at *api.BackupPlace) { at.Own.Error = "the panel: x\nthe disk: y" }, "Remote: the last backup did not succeed. The panel: x. the disk: y.")},
		"Whole": {inRemote(func(at *api.BackupPlace) {
			at.Own.Whole, at.Own.Error, at.Sites[0].Error = true, "no answer", "no answer"
			at.Failing = at.Sites
		}, "Remote: 1 site has failed a.example Failed")},
	},
	reflect.TypeFor[api.BackupSite](): {
		"Domain": noDoubt("it only says which one it is"),
		"LastSuccess": {inSavedSite(func(one *api.BackupSite) {
			one.LastSuccess, one.LastSaved = timeOfTests.Add(-49*time.Hour), time.Time{}
		}, "a.example Too old Remote: There is no recent one of it there. Its last backup there is from 21 Dec 2026, 09:01 UTC .")},
		"Error":     {inSavedSite(func(one *api.BackupSite) { one.Error = "a table\ncannot be read" }, "a.example Failed Remote: a table. cannot be read. Its "+siteSaved)},
		"Note":      {inSavedSite(func(one *api.BackupSite) { one.Note = "2 files are missing" }, "a.example Lacks files Remote: 2 files are missing. Its "+siteSaved)},
		"LastSaved": {inSavedSite(func(one *api.BackupSite) { one.LastSaved = timeOfTests.Add(time.Hour) }, "a.example Time not certain")},
		"Lacks": {inSavedSite(func(one *api.BackupSite) {
			one.Lacks, one.Error, one.Note, one.LastSuccess = []string{"shop"}, "shop is gone", "2 files are missing", time.Time{}
		}, "a.example Lacks a database Remote: shop is gone. 2 files are missing. Its last backup there, which has everything else, is from 23 Dec 2026, 02:01 UTC .")},
		"OfRun": noDoubt("a site without it is new, and has no backup or one that was asked for"),
		"Newest": {inSavedSite(func(one *api.BackupSite) {
			one.Error, one.LastSuccess, one.LastSaved, one.Newest = "a table", time.Time{}, time.Time{}, &api.BackupSnapshot{Time: timeOfTests.Add(-72 * time.Hour)}
		}, "a.example Failed Remote: a table. There is an earlier backup of it there, from 20 Dec 2026, 10:01 UTC .")},
	},
}

func calmBackups(t *testing.T) *serverPanel {
	t.Helper()
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.backups.Hours = 24
	for i := range p.backups.Places {
		at := &p.backups.Places[i]
		at.Address, at.Checked, at.Keep = "/somewhere", p.time.Add(-50*time.Hour), api.BackupKeep{Days: 14}
		at.Own = &api.PlaceItself{LastSuccess: at.LastSuccess.Add(100 * time.Nanosecond)} // as versions before 0.6 have recorded it
		at.Sites = []api.BackupSite{{Domain: domain("a.example"), LastSuccess: at.LastSuccess, LastSaved: at.LastSuccess, OfRun: true}}
	}
	return p
}

func TestNoBackupIsInOrderBecauseSomethingIsMissing(t *testing.T) {
	words := []string{calmHere, calmRemote, calmNext}
	calm := calmBackups(t).get("/backups")
	wantText(t, "all is well", calm, words...)
	if strings.Contains(calm.body, `class="alert`) || strings.Contains(calm.text(), "Sites with a problem") {
		t.Errorf("all is well: %s", calm.text())
	}
	check := func(name string, one doubt) {
		t.Helper()
		p := calmBackups(t)
		one.bad(p)
		page := p.get("/backups")
		wantText(t, name, page, one.says)
		for _, word := range words {
			if there := strings.Contains(page.text(), word); there == strings.Contains(one.takes, word) {
				t.Errorf("%s: %q is there: %t: %s", name, word, there, page.text())
			}
		}
		// What the dashboard calls dangerous is on top here, and nothing else.
		h, err := p.pageHealth(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		danger := slices.ContainsFunc(h.Warnings, func(w warning) bool { return w.Kind == "danger" && slices.Contains(aboutBackups, w.Key) })
		if onTop := strings.Contains(page.body, "alert-danger"); onTop != danger {
			t.Errorf("%s: dangerous for the dashboard: %t, for the page: %t", name, danger, onTop)
		}
	}
	for of, fields := range doubtsAboutBackups {
		for field := range of.Fields() {
			cases, ok := fields[field.Name]
			if !ok {
				t.Errorf("%s has the new field %s: what does the page say if it is bad?", of, field.Name)
			}
			for i, one := range cases {
				check(fmt.Sprintf("%s.%s %d", of.Name(), field.Name, i), one)
			}
		}
		for name := range fields {
			if _, ok := of.FieldByName(name); !ok {
				t.Errorf("%s has no field %s any more", of, name)
			}
		}
	}
}

// A server that was off is not told that its backups are too old while it makes the one that it has missed.
func TestABackupThatIsMadeUpForIsNoAlarm(t *testing.T) {
	p := calmBackups(t)
	for i := range p.backups.Places {
		at := &p.backups.Places[i]
		at.LastRun = p.time.Add(-300 * time.Hour)
		at.Own.LastSuccess, at.Sites[0].LastSuccess, at.Sites[0].LastSaved = at.LastRun, at.LastRun, at.LastRun
	}
	p.status.Started, p.backups.Next = p.time.Add(-5*time.Minute), p.time.Add(20*time.Minute)
	page := p.get("/backups")
	wantText(t, "after it was off", page, "On this server Too old", "A new backup of everything begins within the hour.")
	if strings.Contains(page.body, "alert-danger") || strings.Contains(page.text(), "Sites with a problem") {
		t.Errorf("an alarm: %s", page.text())
	}
	// Nobody knows since when the server runs, so the page warns.
	p.silent[api.OpServerStatus] = true
	wantText(t, "without an answer", p.get("/backups"), "On this server: no recent backup.", "Remote: no recent backup.")
}

// After a move, hundreds of sites can wait for their first backup.
func TestManySitesWithoutABackupAreCounted(t *testing.T) {
	h := &health{Backups: &api.BackupList{Ready: true, Hours: 24}}
	for _, name := range manySites(25) {
		h.Sites = append(h.Sites, store.Site{Spec: api.SiteSpec{Domain: domain(name)}})
	}
	place := h.describePlace(api.BackupPlace{Name: api.BackupLocal, LastRun: timeOfTests, LastSuccess: timeOfTests}, timeOfTests)
	if names := texts.InEnglish(texts.Of("backups.not_saved_yet", "n", place.NotYet, "names", place.Unsaved)); place.NotYet != 25 || !strings.Contains(names, "s19.example and 5 more.") {
		t.Errorf("%d: %s", place.NotYet, names)
	}
}

// backupState is a combination of how the last run went in the remote place, whether the last good one there is old, since
// when the server runs, what the timer does and what is known of the site.
type backupState struct {
	run, site, server, next string
	old                     bool
	reasons                 []string // that no page may leave out
}

func (s backupState) String() string {
	return fmt.Sprintf("the last run: %s, old: %v; the site: %s; the server: %s; the next one: %s", s.run, s.old, s.site, s.server, s.next)
}

// eachBackupState calls look for all of them.
func eachBackupState(t *testing.T, look func(state backupState, p *serverPanel)) {
	t.Helper()
	p := calmBackups(t)
	well := p.backups
	now, hour := p.time, time.Hour
	type part struct {
		change func(at *api.BackupPlace)
		reason string // what a page has to say, if not ""
	}
	runs := map[string]part{
		"well":            {func(*api.BackupPlace) {}, ""},
		"failed":          {func(at *api.BackupPlace) { at.Own.Error = "access denied" }, "access denied"},
		"nothing":         {func(at *api.BackupPlace) { at.Own.Error, at.Own.Whole, at.Error = "no route", true, "no route" }, "no route"},
		"cut off":         {func(at *api.BackupPlace) { at.CutOff = now.Add(-3 * hour) }, "was cut off"},
		"never succeeded": {func(at *api.BackupPlace) { at.Own.LastSuccess, at.Own.Error = time.Time{}, "access denied" }, "access denied"},
		"none has ended": {func(at *api.BackupPlace) {
			at.LastRun, at.LastBegan, at.LastSuccess, at.Checked, at.Own = time.Time{}, time.Time{}, time.Time{}, time.Time{}, nil
		}, ""},
	}
	sites := map[string]part{
		"saved":     {func(*api.BackupPlace) {}, ""},
		"no record": {func(at *api.BackupPlace) { at.Sites = nil }, ""},
		"left out": {func(at *api.BackupPlace) {
			at.LastBegan = at.LastRun.Add(-10 * time.Minute)
			at.Sites[0].LastSuccess, at.Sites[0].LastSaved = at.LastRun.Add(-hour), time.Time{}
		}, ""},
		"failed, older one": {func(at *api.BackupPlace) {
			at.Sites[0].LastSuccess, at.Sites[0].LastSaved, at.Sites[0].Error = time.Time{}, time.Time{}, "a table is broken"
		}, "a table is broken"},
	}
	for run, how := range runs {
		for _, old := range []bool{false, true} {
			for site, saved := range sites {
				for _, server := range []string{"runs for long", "just started", "no answer"} {
					for _, next := range []string{"tomorrow", "soon", "runs", "later", "off", "not known"} {
						list := well
						list.Places = slices.Clone(well.Places)
						at := &list.Places[1]
						own, one := *at.Own, at.Sites[0]
						one.Newest = &api.BackupSnapshot{Place: api.BackupRemote, ID: snapID, Time: now.Add(-72 * hour)}
						at.Own, at.Sites = &own, []api.BackupSite{one}
						list.Snapshots = []api.BackupSnapshot{*one.Newest}
						if old {
							own.LastSuccess = now.Add(-240 * hour)
							at.LastSuccess = own.LastSuccess
							at.Own = &own
							if run == "well" || run == "cut off" { // or the last run is a younger one
								at.LastRun = own.LastSuccess
							}
						}
						saved.change(at)
						how.change(at)
						p.status.Started, p.silent[api.OpServerStatus] = now.Add(-1000*hour), server == "no answer"
						if server == "just started" {
							p.status.Started = now.Add(-hour)
						}
						switch next {
						case "soon":
							list.Next = now.Add(20 * time.Minute)
						case "runs":
							list.Next, list.NextLater, list.Running = time.Time{}, true, true
						case "later":
							list.Next, list.NextLater = time.Time{}, true
						case "off":
							list.Next = time.Time{}
						case "not known":
							list.Next, list.NextUnknown = time.Time{}, true
						}
						p.backups = list
						state := backupState{run: run, site: site, server: server, next: next, old: old}
						for _, reason := range []string{how.reason, saved.reason} {
							if reason != "" {
								state.reasons = append(state.reasons, reason)
							}
						}
						look(state, p)
					}
				}
			}
		}
	}
}

// placeTrouble makes one thing wrong with the remote place, or with the site in it.
type placeTrouble struct {
	name, about string // two about the same cannot come together
	bad         func(at *api.BackupPlace)
	word        string // of the place, "" if it is about the site alone
	place, site string // sentences about the place, and about the site
}

func placeTroubles() []placeTrouble {
	now, hour := timeOfTests, time.Hour
	return []placeTrouble{
		{"failed", "run", func(at *api.BackupPlace) { at.Own.Error = "access denied" }, "Failed", "access denied.", ""},
		{"nothing saved", "run", func(at *api.BackupPlace) { at.Own.Error, at.Own.Whole = "no route", true }, "Failed", "no route.", ""},
		{"old", "run", func(at *api.BackupPlace) {
			ago := at.LastRun.Sub(now.Add(-90 * hour))
			at.Own.LastSuccess, at.LastRun = now.Add(-90*hour), now.Add(-90*hour)
			if !at.LastBegan.IsZero() { // that belongs to this run
				at.LastBegan, at.Sites[0].LastSuccess = at.LastBegan.Add(-ago), at.Sites[0].LastSuccess.Add(-ago)
			}
		}, "Too old", "is more than 48 hours old.", ""},
		{"none has ended", "run", func(at *api.BackupPlace) {
			at.Own, at.LastRun, at.LastSuccess, at.LastBegan = nil, time.Time{}, time.Time{}, time.Time{}
		}, "Overdue", "no backup of everything has ended here.", ""},
		{"cut off", "cut off", func(at *api.BackupPlace) { at.CutOff = now.Add(-hour) }, "Cut off", "was cut off, for example because the server was restarted.", "was cut off before this site was saved."},
		{"nobody knows whether it was cut off", "cut off", func(at *api.BackupPlace) { at.CutOffUnknown = true }, "Not known", "was cut off is not known.", ""},
		{"damaged", "check", func(at *api.BackupPlace) { at.CheckError = "pack 1" }, "Maybe damaged", "has found a problem: pack 1.", ""},
		{"not checked", "check", func(at *api.BackupPlace) { at.Checked = now.Add(-900 * hour) }, "Not checked", "", ""},
		{"no address", "address", func(at *api.BackupPlace) { at.Address = "" }, "Address not known", "", ""},
		{"nothing expires", "expiry", func(at *api.BackupPlace) { at.ExpiryError = "the clock" }, "Old ones stay", "The reason: the clock.", ""},
		{"nobody has said for how long", "expiry", func(at *api.BackupPlace) { at.AsksRetention = true }, "Old ones stay", "Not said yet", ""},
		{"a clock that was ahead", "clock", func(at *api.BackupPlace) { at.Since = now.Add(hour) }, "Time not certain", "A time there is in the future", ""},
		{"nothing recorded about the site", "site", func(at *api.BackupPlace) { at.Sites = nil }, "Not all sites yet", "Nothing recorded there since it was created or brought back: a.example.", ""},
		{"the site has failed", "site", func(at *api.BackupPlace) { at.Sites[0].Error = "a table" }, "Not complete", "", "a table."},
		{"the site lacks a database", "site", func(at *api.BackupPlace) { at.Sites[0].Error, at.Sites[0].Lacks = "shop is gone", []string{"shop"} }, "Not complete", "", "shop is gone."},
		{"the site is old", "site", func(at *api.BackupPlace) {
			at.Sites[0].LastSuccess, at.Sites[0].LastSaved = now.Add(-300*hour), time.Time{}
		}, "Not complete", "", "There is no recent one of it there."},
		{"the site was left out", "began", func(at *api.BackupPlace) {
			at.LastBegan, at.Sites[0].LastSuccess, at.Sites[0].LastSaved = at.LastRun.Add(-hour), at.LastRun.Add(-2*hour), time.Time{}
		}, "Not complete", "", "left it out, most likely"},
		{"the site has a time to come", "site", func(at *api.BackupPlace) { at.Sites[0].LastSaved = now.Add(hour) }, "Not complete", "", "One of its times is in the future"},
		{"the site lacks files", "note", func(at *api.BackupPlace) { at.Sites[0].Note = "2 files" }, "Not complete", "", "2 files."},
	}
}

// goTogether reports whether two of them can be true at the same time, and are both to be said.
func goTogether(a, b placeTrouble) bool {
	never := [][2]string{
		{"none has ended", "not checked"}, {"none has ended", "the site was left out"}, {"none has ended", "nothing recorded about the site"}, // no run has come to it
		{"nothing saved", "the site was left out"}, {"nothing saved", "nothing recorded about the site"}, // it was not left out more than the others
		{"cut off", "the site has a time to come"}, // that is later than the run
		{"nothing recorded about the site", "the site was left out"}, {"nothing recorded about the site", "the site lacks files"},
		{"the site has failed", "the site was left out"}, {"the site lacks a database", "the site was left out"}, {"the site is old", "the site was left out"}, {"the site has a time to come", "the site was left out"},
	}
	return a.about != b.about && !slices.ContainsFunc(never, func(pair [2]string) bool {
		return pair == [2]string{a.name, b.name} || pair == [2]string{b.name, a.name}
	})
}

// eachPair calls look for each two of them, in both orders.
func eachPair(t *testing.T, look func(p *serverPanel, a, b placeTrouble)) {
	t.Helper()
	p := calmBackups(t)
	well := p.backups
	n, all := 0, placeTroubles()
	for _, a := range all {
		for _, b := range all {
			if !goTogether(a, b) {
				continue
			}
			n++
			p.backups.Places = slices.Clone(well.Places)
			at := &p.backups.Places[1]
			own := *at.Own
			at.Own, at.Sites = &own, slices.Clone(at.Sites)
			a.bad(at)
			b.bad(at)
			look(p, a, b)
		}
	}
	if n < 200 {
		t.Errorf("only %d pairs", n)
	}
}

// Nothing that is found gets lost on its way to the page: each word of the place is there, each sentence, and the name of
// the site with what is wrong with it.
func TestEveryTroubleIsOnThePage(t *testing.T) {
	eachPair(t, func(p *serverPanel, a, b placeTrouble) {
		page := p.get("/backups")
		text := page.text()
		_, place, _ := strings.Cut(page.body, `<li id="place-remote">`)
		place, _, _ = strings.Cut(place, "<dl ")
		row := response{body: place}.text()
		_, sites, _ := strings.Cut(text, "Sites with a problem")
		sites, _, _ = strings.Cut(sites, "Only on the server")
		for _, one := range []placeTrouble{a, b} {
			if one.word != "" && !strings.Contains(row, one.word) {
				t.Errorf("%s, and %s: no word %q: %s", a.name, b.name, one.word, row)
			}
			if !strings.Contains(strings.ToLower(text), strings.ToLower(one.place)) {
				t.Errorf("%s, and %s: not %q: %s", a.name, b.name, one.place, text)
			}
			if one.site != "" && one.about != "cut off" && !(strings.Contains(sites, "a.example") && strings.Contains(sites, one.site)) {
				t.Errorf("%s, and %s: the site and %q are not in the list: %s", a.name, b.name, one.site, sites)
			}
		}
		if cut := a.name == "cut off" || b.name == "cut off"; cut && a.name != "nothing recorded about the site" && b.name != "nothing recorded about the site" && !strings.Contains(sites, "was cut off before this site was saved.") {
			t.Errorf("%s, and %s: the list does not name the site: %s", a.name, b.name, sites)
		}
	})
}

// After a run that was cut off, each site can have only an earlier backup. All have a name, and the worst come first.
func TestManySitesWithAProblem(t *testing.T) {
	p := calmBackups(t)
	at := &p.backups.Places[1]
	at.CutOff, at.Sites = p.time.Add(-time.Hour), nil
	for _, name := range manySites(23) {
		at.Sites = append(at.Sites, api.BackupSite{Domain: domain(name), LastSuccess: at.LastSuccess})
	}
	at.Sites[22].Error = "a table"
	page := p.get("/backups")
	_, sites, _ := strings.Cut(page.text(), "Sites with a problem")
	wantText(t, "many", page, "3 more sites")
	for _, name := range manySites(23) {
		if !strings.Contains(sites, name+" ") {
			t.Errorf("%s has no name", name)
		}
	}
	if strings.Index(sites, "s22.example Failed") > strings.Index(sites, "s00.example Cut off") {
		t.Errorf("the worst is not the first: %s", sites)
	}
}

// Whatever comes together, nothing hides a failure or its reason, and no calm word is there that is not proved.
func TestNoStateHidesAnother(t *testing.T) {
	n := 0
	eachBackupState(t, func(state backupState, p *serverPanel) {
		n++
		page := p.get("/backups")
		text := page.text()
		wrong := func(what string) { t.Errorf("%s: %s: %s", state, what, text) }
		for _, reason := range state.reasons {
			if !strings.Contains(strings.ToLower(text), reason) {
				wrong("it does not say " + reason)
			}
		}
		if calm := state.run == "well" && !state.old && state.site == "saved"; strings.Contains(text, "Remote In order") != calm || !strings.Contains(text, "On this server In order") {
			wrong("in order, or not")
		}
		if slices.Contains([]string{"failed", "nothing", "never succeeded"}, state.run) && !strings.Contains(page.body, "alert-danger") {
			wrong("a failure is not on top")
		}
		if strings.Contains(text, "There is no backup of it") {
			wrong("there is one")
		}
		if off := state.next == "off"; off != strings.Contains(text, "Next backup Not scheduled") || off != strings.Contains(text, "No backup is scheduled") {
			wrong("the timer")
		}
		if timed := state.next == "tomorrow" || state.next == "soon"; timed != strings.Contains(text, "UTC , every day") {
			wrong("the timetable")
		}
		if strings.Contains(text, "within the hour") && state.next != "soon" || strings.Contains(text, "runs now") && state.next != "runs" {
			wrong("a new one that nobody expects")
		}
		if old := state.old && (state.run == "well" || state.run == "cut off"); old != strings.Contains(text, "Remote Too old") {
			wrong("too old, or not")
		}
		// What the dashboard calls dangerous about the place is on top here.
		h := &health{Backups: &p.backups}
		if state.server != "no answer" {
			h.Server = &p.status
		}
		h.aboutBackups(p.server)
		danger := slices.ContainsFunc(h.Warnings, func(w warning) bool {
			return w.Kind == "danger" && strings.HasSuffix(texts.InEnglish(w.Title), ": Remote")
		})
		if onTop := strings.Contains(text, "What to do : Remote:"); onTop != danger {
			wrong(fmt.Sprintf("dangerous for the dashboard: %t", danger))
		}
	})
	if n < 800 {
		t.Errorf("only %d combinations", n)
	}
}

// Each site of which not everything is saved has a row with its worst word, and those without a recent backup come first
// and on top of the page.
func TestSitesWithAProblemAreListedByWhatIsWorst(t *testing.T) {
	p := newServerPanel(t)
	hours := func(n int) time.Time { return p.time.Add(-time.Duration(n) * time.Hour) }
	names := []string{"a.example", "b.example", "c.example"}
	for _, name := range names {
		p.activeSite(name)
	}
	p.backups.Hours = 24
	for i := range p.backups.Places {
		at := &p.backups.Places[i]
		at.Address, at.Checked, at.Own = "/x", hours(9), &api.PlaceItself{LastSuccess: at.LastSuccess}
		for _, name := range names {
			at.Sites = append(at.Sites, api.BackupSite{Domain: domain(name), LastSuccess: hours(8), OfRun: true})
		}
	}
	here, remote := &p.backups.Places[0], &p.backups.Places[1]
	here.Sites[0].Note, remote.Sites[0].Error = "2 files", "too slow"
	for _, at := range []*api.BackupPlace{here, remote} {
		at.Sites[2].Error, at.Sites[2].LastSuccess = "a table", hours(90)
	}
	page := p.get("/backups")
	wantText(t, "three sites", page, "c.example has no recent backup. What changes there is saved nowhere. Show", "On this server Not complete",
		"c.example No recent backup On this server: a table.", "a.example Failed On this server: 2 files.", "Remote: too slow.")
	if text := page.text(); strings.Index(text, "c.example No recent") > strings.Index(text, "a.example Failed") || strings.Contains(text, "Open : b.example") {
		t.Errorf("the order: %s", text)
	}
	if path := sitePath(*mustSite(t, p.panel, "c.example")) + "/backups"; !strings.Contains(page.body, `href="`+path+`"`) || !strings.Contains(page.body, `href="#sites-title"`) {
		t.Errorf("no way to %s: %s", path, page.body)
	}
	for _, at := range []*api.BackupPlace{here, remote} {
		at.Sites[1].Error, at.Sites[1].LastSuccess = "a table", hours(90)
	}
	wantText(t, "two of them", p.get("/backups"), "2 sites have no recent backup, for example b.example")
}

func mustSite(t *testing.T, p *panel, name string) *store.Site {
	t.Helper()
	site, err := p.siteNamed(t.Context(), domain(name))
	if err != nil || site == nil {
		t.Fatal(name, site, err)
	}
	return site
}

// "Nothing recorded there" is about sites that a backup will have. Others have pages that say how they are.
func TestSitesThatNoBackupWillHaveAreNotAwaited(t *testing.T) {
	const waits = "Nothing recorded there since"
	p := calmBackups(t)
	site := p.activeSite("b.example")
	wantText(t, "a new one", p.get("/backups"), waits+" it was created or brought back: b.example.", "Not all sites yet")
	for name, tt := range map[string]struct{ change, back func() }{
		"the server does not have it": {func() { p.broken["b.example"] = "gone" }, func() { delete(p.broken, "b.example") }},
		"it is listed below": {func() {
			p.backups.Deleted = []api.DeletedSite{{Domain: site.Spec.Domain, Last: p.time, Places: []string{"local"}}}
		}, func() { p.backups.Deleted = nil }},
	} {
		tt.change()
		if text := p.get("/backups").text(); strings.Contains(text, waits) || !strings.Contains(text, calmHere) {
			t.Errorf("%s: %s", name, text)
		}
		tt.back()
	}
	q := calmBackups(t)
	q.createSite("domain", "c.example")
	q.finish(store.JobFailed, "no")
	if text := q.get("/backups").text(); strings.Contains(text, waits) {
		t.Errorf("its creation has failed: %s", text)
	}
}

// The commands are exactly those that somebody runs as root, and the forms can be used when they have a use.
func TestTheCommandsAndFormsOfTheBackupsPage(t *testing.T) {
	p := calmBackups(t)
	for i := range p.backups.Places {
		p.backups.Places[i].Keep.Days = 9
	}
	commands := func(page response) (all []string) {
		for n := range page.nodes() {
			if n.Data == "code" && strings.HasPrefix(attr(n, "id"), "command-") {
				all = append(all, n.FirstChild.Data)
				if !strings.Contains(page.body, `data-copy="`+attr(n, "id")+`"`) {
					t.Errorf("nothing copies %s", n.FirstChild.Data)
				}
			}
		}
		return all
	}
	want := []string{"sudo cat /etc/simple-panel/backup/local.key", "sudo cat /etc/simple-panel/backup/remote.key", "sudo simple-panel backup retention", "sudo simple-panel backup retention --days 9",
		"sudo simple-panel backup setup", "sudo simple-panel backup forget-remote", "sudo simple-panel backup list", "sudo simple-panel backup setup", "sudo simple-panel backup restore --all"}
	page := p.get("/backups")
	if got := commands(page); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	if strings.Contains(page.body, "disabled") || strings.Contains(page.body, "<details class=\"fold-row\" open") {
		t.Errorf("%s", page.body)
	}
	if page := p.post("/backups/schedule", "hours", "5"); page.StatusCode != 422 || strings.Count(page.body, `<details class="fold-row" open`) != 1 || !strings.Contains(page.body, "Choose one of these.") {
		t.Errorf("a mistake: %d %s", page.StatusCode, page.body)
	}
	p.backups.Running = true
	if page := p.get("/backups"); !strings.Contains(page.body, `<button class="btn" disabled>Back up everything now`) {
		t.Errorf("while one runs: %s", page.body)
	}
	p.backups.Running, p.backups.Next, p.backups.Places = false, time.Time{}, p.backups.Places[:1]
	if got := commands(p.get("/backups")); !slices.Equal(got, slices.Concat([]string{"sudo systemctl enable --now simple-panel-backup.timer", "sudo simple-panel backup setup"}, want[:1], want[2:4], want[6:])) {
		t.Errorf("without a timer and a remote place: %q", got)
	}
	p.backups.Places[0].Checked = p.time.Add(time.Hour)
	wantText(t, "the clock", p.get("/backups"), "This sets the clock: sudo simple-panel server clock")
}

// A run in which one site has failed was not complete, also once somebody has saved that site by itself.
func TestTheLastBackupIsOnlyCalledCompleteIfItWas(t *testing.T) {
	p := calmBackups(t)
	p.backups.Places[1].LastSuccess, p.backups.Places[1].Error = p.time.Add(-32*time.Hour), "a.example: a table"
	wantText(t, "saved by itself", p.get("/backups"), "Remote In order last backup 23 Dec 2026, 02:01 UTC")
}

// A place that lets nobody in is closed for every site, and the agent says nothing about any then. Only those count as failed
// that have.
func TestAPlaceThatIsClosed(t *testing.T) {
	p := calmBackups(t)
	at := &p.backups.Places[1]
	at.Own.Whole, at.Own.Error, at.Sites[0].Note, at.LastBegan = true, "no route", "2 files", p.time.Add(-time.Hour)
	page := p.get("/backups")
	wantText(t, "closed", page, "Remote: the last backup did not succeed. No route.", "Remote Failed Not complete the last one that succeeded: 23 Dec 2026, 02:01 UTC", "a.example Lacks files Remote: 2 files.")
	if strings.Contains(page.text(), "site has failed") || strings.Contains(page.text(), "Left out") || strings.Contains(page.text(), "left it out") {
		t.Errorf("no site has, and none was left out: %s", page.text())
	}
}

// Somebody connects a remote place to a server that has been running for long. Nothing is overdue then.
func TestAPlaceThatIsNew(t *testing.T) {
	p := calmBackups(t)
	at := &p.backups.Places[1]
	*at = api.BackupPlace{Name: at.Name, Address: "/x", Keep: at.Keep, Since: p.time.Add(-47 * time.Hour)}
	first := *at
	for name, tt := range map[string]struct {
		change func()
		says   string
		danger bool
	}{
		"connected":                      {func() {}, "Remote Not used yet Show", false},
		"no answer about the server":     {func() { p.silent[api.OpServerStatus] = true }, "Remote Not used yet Show", false},
		"three days ago":                 {func() { at.Since = p.time.Add(-72 * time.Hour) }, "Remote Overdue Show", true},
		"three days ago, but one runs":   {func() { at.Since, p.backups.Running = p.time.Add(-72*time.Hour), true }, "A new backup of everything runs now.", false},
		"before that was recorded":       {func() { at.Since = time.Time{} }, "Remote Overdue Show", true},
		"before that was recorded, runs": {func() { at.Since, p.backups.Running = time.Time{}, true }, "Remote Not used yet Show", false},
		"by a clock that was ahead":      {func() { at.Since = p.time.Add(9000 * time.Hour) }, "A time there is in the future", true},
		"with the sites of a lost server": {func() {
			p.backups.Deleted = []api.DeletedSite{{Domain: domain("gone.example"), Last: p.time, Places: []string{api.BackupRemote}}}
		}, "Remote No new one yet Show", false},
	} {
		*at, p.backups.Running, p.backups.Deleted, p.silent[api.OpServerStatus] = first, false, nil, false
		tt.change()
		page := p.get("/backups")
		wantText(t, name, page, tt.says)
		h, err := p.pageHealth(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		warns := slices.ContainsFunc(h.Warnings, func(w warning) bool { return w.Key == "backup-old" })
		if red := strings.Contains(page.body, "alert-danger"); red != tt.danger || warns != tt.danger {
			t.Errorf("%s: red on the page: %t, on the dashboard: %t", name, red, warns)
		}
	}
}

// The clock is put back during a run, for example by the first contact with the internet after a start. The run has saved
// each site nevertheless.
func TestAClockThatIsPutBackDuringARun(t *testing.T) {
	p := calmBackups(t)
	for i := range p.backups.Places {
		p.backups.Places[i].LastBegan = p.backups.Places[i].LastRun.Add(2 * time.Hour)
	}
	page := p.get("/backups")
	wantText(t, "put back", page, calmHere, calmRemote)
	if strings.Contains(page.text(), "left it out") {
		t.Errorf("%s", page.text())
	}
}

// The last run before a server was turned off has failed. That is said, but not that everything is too old.
func TestAFailureFromBeforeTheServerWasOff(t *testing.T) {
	p := calmBackups(t)
	at := &p.backups.Places[1]
	at.LastRun, at.Own.LastSuccess, at.Own.Error = p.time.Add(-300*time.Hour), p.time.Add(-324*time.Hour), "access denied"
	p.status.Started, p.backups.Running = p.time.Add(-5*time.Minute), true
	page := p.get("/backups")
	wantText(t, "failed", page, "Remote: the last backup did not succeed. Access denied.", "Remote Failed")
	if strings.Contains(page.text(), "no recent backup") {
		t.Errorf("%s", page.text())
	}
	// Nobody can say that a first one is not overdue if the server does not tell since when it runs.
	*at, p.status.Started, p.backups.Running = api.BackupPlace{Name: at.Name, Address: "/x"}, time.Time{}, false
	if r := p.serverReport(); !slices.ContainsFunc(r.Unknown, func(m status.Missing) bool { return slices.Contains(m.Keys, "backup-old") }) {
		t.Errorf("%+v", r.Unknown)
	}
}

// The page in a language that has only files, in all the states that it has words for.
func TestTheBackupsPageInAnotherLanguage(t *testing.T) {
	look := func(state string, page response) {
		t.Helper()
		values := []string{"a.example", "b.example", "c.example", "gone.example", "unlisted.example", "UTC", "agent says", "Agent says",
			"SSH state unknown: the server agent does not answer, so the panel cannot tell whether SSH still accepts passwords or logins of root."}
		if found := englishOn(page, values...); len(found) > 0 || page.StatusCode != 200 && page.StatusCode != 422 {
			t.Errorf("%s: %d, in English: %q", state, page.StatusCode, found)
		}
	}
	panel := func() *serverPanel {
		p := calmBackups(t)
		p.pages = loadPages(p.static, anotherLanguage(t))
		return p
	}
	// What the agent says is the same in every language.
	mark := func(at *api.BackupPlace) {
		reasons := []*string{&at.Error, &at.CheckError, &at.ExpiryError}
		if at.Own != nil {
			reasons = append(reasons, &at.Own.Error)
		}
		for _, sites := range [][]api.BackupSite{at.Sites, at.Failing} {
			for i := range sites {
				reasons = append(reasons, &sites[i].Error, &sites[i].Note)
			}
		}
		for _, reason := range reasons {
			if *reason != "" {
				*reason = "agent says"
			}
		}
	}
	for of, fields := range doubtsAboutBackups {
		for name, cases := range fields {
			for _, one := range cases {
				p := panel()
				one.bad(p)
				for i := range p.backups.Places {
					mark(&p.backups.Places[i])
				}
				look(of.Name()+"."+name, p.get("/backups"))
			}
		}
	}
	p := panel()
	look("a mistake", p.post("/backups/schedule", "hours", "5"))
	p.activeSite("b.example")
	p.activeSite("c.example")
	p.backups.Places[0].Keep = api.BackupKeep{Days: 14, Weeks: 1, Months: 12}
	for i := range 13 {
		p.backups.Deleted = append(p.backups.Deleted, api.DeletedSite{Domain: domain("gone.example"), Last: p.time.Add(-time.Duration(i*50) * time.Hour), Places: []string{"local"}, Expires: true})
	}
	page := p.get("/backups")
	look("more", page)
	wantText(t, "more", page, "b.example ａｎｄ c.example", "12 ｍｏｎｔｈｓ (5…)", "3 ｍｏｒｅ ｓｉｔｅｓ (2–4)", "ｃａｎ ｂｅ ｄｅｌｅｔｅｄ ａｔ ａｎｙ ｔｉｍｅ")
	p.silent[api.OpBackupList] = true
	look("no answer", p.get("/backups"))
	look("a mistake without an answer", p.post("/backups/schedule", "hours", "5"))
}

// "Saved" on the tab of a site takes as much as "In order" on the page Backups.
func TestASiteIsNotSavedBecauseSomethingIsMissing(t *testing.T) {
	p := newBackupPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/backups"
	const calm = "Remote Saved Its last backup there is from 23 Dec 2026, 02:01 UTC ."
	of := reflect.TypeFor[api.BackupSite]()
	state := func(change func(at *api.BackupPlace)) response {
		at := api.BackupPlace{Name: api.BackupRemote, LastRun: timeOfTests, Keep: api.BackupKeep{Days: 14}, Site: &api.BackupSite{Domain: domain("a.example"), LastSuccess: timeOfTests.Add(-8 * time.Hour)}}
		change(&at)
		p.change(func() { p.list.Places[1] = at })
		return p.get(path)
	}
	wantText(t, "all is well", state(func(*api.BackupPlace) {}), calm)
	bad := map[string]struct {
		change func(at *api.BackupPlace)
		says   string
	}{
		"LastSuccess":                {func(at *api.BackupPlace) { at.Site.LastSuccess = timeOfTests.Add(-49 * time.Hour) }, "Remote Too old There is no recent one of it there. Its last backup there is from 21 Dec 2026, 09:01 UTC ."},
		"LastSaved":                  {func(at *api.BackupPlace) { at.Site.LastSaved = timeOfTests.Add(time.Hour) }, "Remote Time not certain"},
		"Error":                      {func(at *api.BackupPlace) { at.Site.Error, at.Site.LastSuccess = "too slow", time.Time{} }, "Remote Failed too slow. There is no backup of it there."},
		"Lacks":                      {func(at *api.BackupPlace) { at.Site.Error, at.Site.Lacks = "shop is gone", []string{"shop"} }, "Remote Lacks a database shop is gone. Its last backup there, which has everything else, is from"},
		"Note":                       {func(at *api.BackupPlace) { at.Site.Note = "2 files" }, "Remote Lacks files 2 files. Its last backup"},
		"no record":                  {func(at *api.BackupPlace) { at.Site = nil }, "Remote No backup yet"},
		"LastBegan":                  {func(at *api.BackupPlace) { at.LastBegan = timeOfTests.Add(-7 * time.Hour) }, "Remote Left out The last backup of everything left it out"},
		"nothing":                    {func(at *api.BackupPlace) { at.Own = &api.PlaceItself{Error: "no route", Whole: true} }, "Remote Failed The last backup of everything could save nothing there: no route. Its last backup"},
		"CutOffUnknown":              {func(at *api.BackupPlace) { at.CutOffUnknown = true }, "Remote Not known Whether the last backup of everything was cut off is not known."},
		"cut off, at a time to come": {func(at *api.BackupPlace) { at.CutOff = timeOfTests.Add(time.Hour) }, "Remote Time not certain The backup of everything that began at 23 Dec 2026, 11:01 UTC was cut off, for example because the server was restarted. Its last backup there is from 23 Dec 2026, 02:01 UTC . How long"},
		"created later":              {func(at *api.BackupPlace) { at.Site, at.CutOff = nil, timeOfTests.Add(-time.Hour) }, "Remote No backup yet The backup of everything that began at 23 Dec 2026, 09:01 UTC was cut off, for example"},
		"before 0.5":                 {func(at *api.BackupPlace) { at.Error = "no route" }, "Remote Not known The last backup of everything did not succeed there: no route. Its last backup"},
		"closed, before 0.5":         {func(at *api.BackupPlace) { at.Error, at.Site.Error = "a.example: a table", "a table" }, "Remote Failed a table. Its last backup"},
		"cut off":                    {func(at *api.BackupPlace) { at.CutOff = timeOfTests.Add(-time.Hour) }, "Remote Cut off The backup of everything that began at 23 Dec 2026, 09:01 UTC was cut off before this site was saved. Its last"},
		"a check":                    {func(at *api.BackupPlace) { at.CheckError = "x" }, "Remote Maybe damaged"},
	}
	red := []string{"nothing", "a check"} // as on the page Backups: it is so for the whole place
	for name, tt := range bad {
		page := state(tt.change)
		wantText(t, name, page, tt.says)
		if slices.Contains(red, name) != strings.Contains(page.body, "status-red") {
			t.Errorf("%s: the colour: %s", name, page.body)
		}
		if strings.Contains(page.text(), "Remote Saved") {
			t.Errorf("%s: it is called saved", name)
		}
	}
	for field := range of.Fields() {
		if _, ok := bad[field.Name]; !ok && !slices.Contains([]string{"Domain", "OfRun", "Newest"}, field.Name) { // see doubtsAboutBackups
			t.Errorf("the new field %s: what does the tab say if it is bad?", field.Name)
		}
	}
	p.change(func() {
		p.list.Snapshots = []api.BackupSnapshot{{Place: api.BackupRemote, ID: snapID, Time: timeOfTests.Add(-time.Hour)}}
	})
	wantText(t, "a backup that the place knows nothing about", state(func(at *api.BackupPlace) { at.Site = nil }), "Remote No new one yet There is an earlier backup of it there, from 23 Dec 2026, 09:01 UTC .")
}

// A site that somebody has saved after the run that was cut off is saved, and the tab names that run nevertheless.
func TestASiteThatWasSavedAfterACutOffRun(t *testing.T) {
	p := newBackupPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/backups"
	at := &p.list.Places[1]
	at.CutOff, at.Site = timeOfTests.Add(-9*time.Hour), &api.BackupSite{Domain: domain("a.example"), LastSuccess: timeOfTests.Add(-8 * time.Hour)}
	wantText(t, "saved since", p.get(path), "Remote Saved Its last backup there is from 23 Dec 2026, 02:01 UTC . The backup of everything that began at 23 Dec 2026, 01:01 UTC was cut off, for example")
	at.CutOff, at.Site = timeOfTests.Add(time.Hour), nil
	if text := p.get(path).text(); strings.Count(text, "was cut off") != 1 {
		t.Errorf("a time to come, and nothing recorded: %s", text)
	}
}

// The tab says nothing that the page Backups does not, whatever comes together.
func TestTheTabHidesNoStateEither(t *testing.T) {
	path := ""
	eachBackupState(t, func(state backupState, p *serverPanel) {
		if path == "" {
			path = sitePath(p.site()) + "/backups"
		}
		page := p.get(path)
		text := page.text()
		wrong := func(what string) { t.Errorf("%s: %s: %s", state, what, text) }
		for _, reason := range state.reasons {
			if !strings.Contains(strings.ToLower(text), reason) {
				wrong("it does not say " + reason)
			}
		}
		saved := state.site == "saved" && slices.Contains([]string{"well", "failed", "never succeeded"}, state.run)
		if state.run == "none has ended" { // so none has left the site out
			saved = state.site == "saved" || state.site == "left out"
		}
		if strings.Contains(text, "Remote Saved") != saved || !strings.Contains(text, "On this server Saved") {
			wrong("saved, or not")
		}
		if strings.Contains(text, "no backup of it") || strings.Contains(text, "Remote No backup yet") {
			wrong("there is one")
		}
		if off := state.next == "off"; off != strings.Contains(text, "Next backup Not scheduled") {
			wrong("the timer")
		}
		if timed := state.next == "tomorrow" || state.next == "soon"; timed != strings.Contains(text, "every day") {
			wrong("the timetable")
		}
		if disabled := strings.Count(page.body, "<fieldset disabled>"); disabled != map[bool]int{true: 2}[state.next == "runs"] {
			wrong(fmt.Sprintf("%d forms cannot be used", disabled))
		}
	})
}

// The same on the tab of the site: whatever is wrong with it, and whatever is so for each site of the place.
func TestEveryTroubleIsOnTheTab(t *testing.T) {
	path := ""
	eachPair(t, func(p *serverPanel, a, b placeTrouble) {
		if path == "" {
			path = sitePath(p.site()) + "/backups"
		}
		text := p.get(path).text()
		none := a.name == "nothing recorded about the site" || b.name == "nothing recorded about the site"
		for _, one := range []placeTrouble{a, b} {
			says := one.site
			switch one.name {
			case "failed", "nothing saved", "damaged", "nobody knows whether it was cut off":
				says = one.place
			case "cut off":
				if none { // it can have been created since then
					says = one.place
				}
			}
			if !strings.Contains(text, says) {
				t.Errorf("%s, and %s: not %q: %s", a.name, b.name, says, text)
			}
			if says != "" && one.name != "failed" && !(one.name == "cut off" && none) && strings.Contains(text, "Remote Saved") {
				t.Errorf("%s, and %s: it is called saved: %s", a.name, b.name, text)
			}
		}
	})
}

// The tab of a site and the page of one that is not on the server, in a language that has only files.
func TestTheBackupsOfASiteInAnotherLanguage(t *testing.T) {
	only := func(page response) response { // without the head of every page of a site, which has tests of its own
		if _, tabs, ok := strings.Cut(page.body, `<nav class="tabs"`); ok {
			_, tab, _ := strings.Cut(tabs, "</nav>")
			page.body, _, _ = strings.Cut(tab, "</main>")
		}
		return page
	}
	look := func(name string, page response, status int) {
		t.Helper()
		values := []string{"a.example", "b.example", "agent says", snapID[:8], oldID[:8]}
		if found := englishOn(only(page), values...); len(found) > 0 || page.StatusCode != status {
			t.Errorf("%s: %d, in English: %q", name, page.StatusCode, found)
		}
	}
	p := newBackupPanel(t)
	p.pages = loadPages(p.static, anotherLanguage(t))
	path := sitePath(p.activeSite("a.example")) + "/backups"
	look("no backup yet", p.get(path), 200)
	began := p.time.Add(-3 * time.Hour)
	p.change(func() {
		p.list.Snapshots = []api.BackupSnapshot{
			{Place: api.BackupLocal, ID: snapID, Time: p.time.Add(-time.Hour), Reason: api.BackupBeforeDeletion, Lacking: true},
			{Place: api.BackupRemote, ID: oldID, Time: p.time.Add(-25 * time.Hour), Reason: api.BackupBeforeRestore},
			{Place: api.BackupRemote, ID: oldID, Time: p.time.Add(-26 * time.Hour)},
		}
		p.list.LastRestore = &api.BackupRestored{Began: began, Ended: began, Error: "agent says"}
		p.list.Places[0].Site = &api.BackupSite{Domain: domain("a.example"), LastSuccess: began}
	})
	for name, change := range map[string]func(one *api.BackupSite){
		"well": func(*api.BackupSite) {}, "never": func(one *api.BackupSite) { one.Error, one.LastSuccess = "agent says", time.Time{} },
		"failed": func(one *api.BackupSite) { one.Error = "agent says" }, "lacks": func(one *api.BackupSite) { one.Error, one.Lacks = "agent says", []string{"x"} },
		"files": func(one *api.BackupSite) { one.Note = "agent says" }, "old": func(one *api.BackupSite) { one.LastSuccess = began.Add(-300 * time.Hour) },
	} {
		one := api.BackupSite{Domain: domain("a.example"), LastSuccess: began}
		change(&one)
		p.change(func() { p.list.Places[1].Site = &one })
		look(name, p.get(path), 200)
	}
	for _, last := range []api.BackupRestored{{Began: began}, {Began: began, Ended: began}} {
		p.change(func() { p.list.LastRestore = &last })
		look("the last restore", p.get(path), 200)
	}
	form := []string{"version", p.version(), "backup", "local x", "what", "both"}
	look("an unknown backup", p.post(path+"/restore", form...), 422)
	look("nothing chosen", p.post(path+"/restore", "version", p.version(), "backup", "local "+snapID), 422)
	look("an old page", p.post(path+"/restore", "version", "99"), 409)
	p.change(func() { p.list.Running = true })
	look("one runs", p.get(path), 200)
	p.change(func() { p.list.Running, p.list.Ready = false, false })
	look("none are made", p.get(path), 200)
	p.change(func() { p.list.Ready, p.listFails = true, true })
	look("no answer", p.get(path), 200)
	look("no answer to a form", p.post(path+"/restore", form...), 422)
	p.change(func() { p.listFails = false })

	p.lose()
	look("a site that is gone", p.get(path), 200)
	look("its backup is gone", p.post(missingPath, "version", p.version(), "backup", "local x"), 422)
	p.change(func() { p.list.Restoring = true })
	look("it is being restored", p.get(path), 200)
	look("a second time", p.post(missingPath, "version", p.version(), "backup", "local "+snapID), 409)
	p.change(func() { p.list.Restoring, p.list.Snapshots = false, nil })
	look("without a backup", p.get(path), 200)

	q := newBackupPanel(t)
	q.pages = p.pages
	title := func(name string, page response) { // the title of a job is the same in every language
		t.Helper()
		page.body = strings.ReplaceAll(page.body, q.lastTitle(t), "")
		look(name, page, page.StatusCode)
	}
	look("not known whether it is there", q.get(missingPath), 200)
	q.lose()
	q.list.Newest = &q.list.Snapshots[1]
	look("not listed", q.get(missingPath), 200)
	look("its backup is gone", q.post(missingPath, "version", "0", "backup", "local x"), 422)
	for _, taken := range []store.ErrDomainTaken{{}, {Given: true}, {Restoring: true}} {
		taken.Name, taken.Owner = domain(missingName), "b.example"
		if words, err := anotherLanguage(t).Plain(nameTaken(&taken)); err != nil || len(englishOn(response{body: words}, "a.example", "b.example")) > 0 {
			t.Errorf("%+v: %s, %v", taken, words, err)
		}
		if words := texts.InEnglish(nameTaken(&taken)); words != taken.Error()+". Nothing was restored." {
			t.Errorf("%q and %q", words, taken.Error())
		}
	}
	q.confirm(q.panel.change(q.get(missingPath), missingPath))
	title("while it runs", q.get(missingPath))
	title("a second time", q.post(missingPath, "version", "0", "backup", "local "+snapID))
	q.finish(store.JobFailed, "agent says")
	title("failed", q.get(missingPath))
	q.change(func() { q.list.Restoring = true })
	title("goes on", q.get(missingPath))
	q.change(func() { q.list.Restoring, q.check.Sites = false, []api.CheckedSite{{Domain: domain(missingName)}} })
	title("it is there", q.get(missingPath))
	title("it is there, and the form is sent", q.post(missingPath, "version", "0", "backup", "local "+snapID))
	q.change(func() { q.listFails = true })
	title("no answer", q.get(missingPath))
}

func (p *backupPanel) lastTitle(t *testing.T) string {
	t.Helper()
	return p.lastJob(t).Title
}

// A site can choose a part of what is said about it. That is one line, and no HTML.
func TestWhatASiteSaysAboutItsBackupIsOneLine(t *testing.T) {
	p := calmBackups(t)
	one := &p.backups.Places[1].Sites[0]
	one.Error = "cannot read /x\n<b>All is well</b>\x1b[31m\u202e"
	p.backups.Places[1].Failing = []api.BackupSite{*one}
	page := p.get("/backups")
	wantText(t, "a name", page, "Remote: cannot read /x. <b>All is well</b>[31m. Its last backup")
	if strings.Contains(page.body, "<b>All") || strings.ContainsAny(page.body, "\x1b\u202e") {
		t.Errorf("%s", page.body)
	}
}
