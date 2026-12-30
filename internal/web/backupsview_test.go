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
	calmHere   = "On this server In order last backup "
	calmRemote = "Remote In order last backup "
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

// notKnown stands at a place of which something cannot be told.
const notKnown = "Remote Not known "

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
		"Address": {inRemote(func(at *api.BackupPlace) { at.Address = "" }, notKnown)},
		"LastRun": {
			inRemote(func(at *api.BackupPlace) {
				*at = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}
			}, "Remote: no complete backup. The server has been running for more than 48 hours, but no backup of everything has ended here."),
			inRemote(func(at *api.BackupPlace) {
				*at = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}
			}, "Remote Too old Show"),
			{func(p *serverPanel) {
				at := &p.backups.Places[1]
				*at, p.status.Started = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}, p.time.Add(-time.Hour)
			}, calmRemote, "Remote No backup yet Show"},
			{func(p *serverPanel) {
				at := &p.backups.Places[1]
				*at, p.silent[api.OpServerStatus] = api.BackupPlace{Name: at.Name, Address: at.Address, Keep: at.Keep}, true
			}, calmRemote, notKnown},
			inRemote(func(at *api.BackupPlace) { at.LastRun = timeOfTests.Add(time.Hour) }, notKnown),
		},
		"LastSuccess": noDoubt("the same as LastSuccess of PlaceItself"),
		"Error":       {inRemote(func(at *api.BackupPlace) { at.Own, at.Error = nil, "no answer" }, "Remote: the last backup did not succeed. No answer.")},
		"Since":       noDoubt("see TestAPlaceThatIsNew"),
		"NotKnown":    {inRemote(func(at *api.BackupPlace) { at.NotKnown = true }, notKnown)},
		"Checked": {
			inRemote(func(at *api.BackupPlace) { at.Checked = time.Time{} }, notKnown),
			inRemote(func(at *api.BackupPlace) { at.Checked = timeOfTests.Add(-22 * 24 * time.Hour) }, notKnown),
			inRemote(func(at *api.BackupPlace) { at.Checked = timeOfTests.Add(time.Hour) }, notKnown),
		},
		"CheckError":  {inRemote(func(at *api.BackupPlace) { at.CheckError = "pack 1 is damaged" }, "Remote: backups may be damaged. The last check has found a problem: pack 1 is damaged.")},
		"ExpiryError": {{func(p *serverPanel) { p.backups.Places[1].ExpiryError = "the clock is wrong" }, stays, "No old backup is deleted there Until that is solved, the backups there need more and more space. The reason: the clock is wrong."}},
		"KeepsAll":    {{func(p *serverPanel) { p.backups.Places[1].KeepsAll = true }, stays, "Remote: as long as the storage keeps them. This server deletes nothing there."}},
		"Keep":        noDoubt("it is shown as it is"),
		"AsksRetention": {{func(p *serverPanel) {
			p.backups.Places[1].AsksRetention, p.backups.Places[1].ExpiryError = true, "nobody has said it"
		}, stays, "Remote: Not said yet Nothing is deleted there"}},
		"Own":  noDoubt("see PlaceItself, and without it, all counts for the place"),
		"Site": noDoubt("it is about the site that was asked for"),
		"Failing": {inRemote(func(at *api.BackupPlace) {
			at.Failing = []api.BackupSite{{Domain: domain("unlisted.example"), Error: "x"}}
		}, "unlisted.example No recent backup Remote: x. There is no backup of it there.")},
		"Sites": noDoubt("a site that is not among them is new, and the next run has it"),
	},
	reflect.TypeFor[api.PlaceItself](): {
		"LastSuccess": {
			inRemote(func(at *api.BackupPlace) { at.Own.LastSuccess = timeOfTests.Add(-49 * time.Hour) }, "Remote: no recent backup. The last complete backup is more than 48 hours old."),
			inRemote(func(at *api.BackupPlace) { at.Own.LastSuccess = timeOfTests.Add(time.Hour) }, notKnown),
		},
		"Error": {inRemote(func(at *api.BackupPlace) { at.Own.Error = "the panel: x\nthe disk: y" }, "Remote: the last backup did not succeed. The panel: x. the disk: y.")},
		"Whole": {inRemote(func(at *api.BackupPlace) {
			at.Own.Whole, at.Own.Error, at.Sites[0].Error = true, "no answer", "no answer"
			at.Failing = at.Sites
		}, "Remote: the last backup did not succeed. No answer.")},
	},
	reflect.TypeFor[api.BackupSite](): {
		"Domain": noDoubt("it only says which one it is"),
		"LastSuccess": {inSavedSite(func(one *api.BackupSite) {
			one.LastSuccess, one.LastSaved = timeOfTests.Add(-49*time.Hour), time.Time{}
		}, "a.example Too old Remote: Its last backup there is from 21 Dec 2026, 09:01 UTC .")},
		"Error":     {inSavedSite(func(one *api.BackupSite) { one.Error = "a table\ncannot be read" }, "a.example Failed Remote: a table. cannot be read. Its "+siteSaved)},
		"LastSaved": {inSavedSite(func(one *api.BackupSite) { one.LastSaved = timeOfTests.Add(time.Hour) }, notKnown), inSavedSite(func(one *api.BackupSite) { one.LastSaved, one.Error = timeOfTests.Add(-time.Hour), "shop is gone" }, "a.example Failed Remote: shop is gone. Its last backup there is from 23 Dec 2026, 09:01 UTC .")},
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
		at.Own = &api.PlaceItself{LastSuccess: at.LastSuccess.Add(100 * time.Nanosecond)} // the two need not be the same to the nanosecond
		at.Sites = []api.BackupSite{{Domain: domain("a.example"), LastSuccess: at.LastSuccess, LastSaved: at.LastSuccess}}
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
	wantText(t, "after it was off", page, "On this server Too old")
	if strings.Contains(page.body, "alert-danger") || strings.Contains(page.text(), "Sites with a problem") {
		t.Errorf("an alarm: %s", page.text())
	}
	// Nobody knows since when the server runs, so the page warns.
	p.silent[api.OpServerStatus] = true
	wantText(t, "without an answer", p.get("/backups"), "On this server: no recent backup.", "Remote: no recent backup.")
}

// All sites have a name, however many there are.
func TestManySitesWithAProblem(t *testing.T) {
	p := calmBackups(t)
	at := &p.backups.Places[1]
	for _, name := range manySites(23) {
		at.Failing = append(at.Failing, api.BackupSite{Domain: domain(name), LastSuccess: at.LastSuccess, Error: "a table"})
	}
	page := p.get("/backups")
	_, sites, _ := strings.Cut(page.text(), "Sites with a problem")
	wantText(t, "many", page, "3 more sites")
	for _, name := range manySites(23) {
		if !strings.Contains(sites, name+" ") {
			t.Errorf("%s has no name", name)
		}
	}
}

// Whatever comes together, nothing hides a failure or its reason, and what is not known is never in order.
func TestNoStateHidesAnother(t *testing.T) {
	type part struct {
		bad      func(at *api.BackupPlace)
		here, at string // what the page Backups says, and the tab of the site
	}
	parts := map[string]part{
		"the run has failed":     {func(at *api.BackupPlace) { at.Own.Error = "access denied" }, "Remote: the last backup did not succeed. Access denied.", ""},
		"nothing was saved":      {func(at *api.BackupPlace) { at.Own.Error, at.Own.Whole = "no route", true }, "Remote: the last backup did not succeed. No route.", "No route."},
		"damaged":                {func(at *api.BackupPlace) { at.CheckError, at.Checked = "pack 1", time.Time{} }, "Remote: backups may be damaged. The last check has found a problem: pack 1.", "pack 1."},
		"old":                    {func(at *api.BackupPlace) { at.Own.LastSuccess = timeOfTests.Add(-90 * time.Hour) }, "", ""},
		"not known":              {func(at *api.BackupPlace) { at.NotKnown = true }, "The state of one place is not known right now.", ""},
		"a clock that was ahead": {func(at *api.BackupPlace) { at.Since = timeOfTests.Add(time.Hour) }, "right now. The clock of the server is or was wrong.", ""},
		"nothing expires":        {func(at *api.BackupPlace) { at.ExpiryError = "the disk" }, "The reason: the disk.", ""},
		"the site has failed":    {func(at *api.BackupPlace) { at.Sites[0].Error = "a table" }, "", "a table."},
		"the site is old": {func(at *api.BackupPlace) {
			at.Sites[0].LastSuccess, at.Sites[0].LastSaved = timeOfTests.Add(-300*time.Hour), time.Time{}
		}, "", "from 10 Dec 2026"},
	}
	p := calmBackups(t)
	well, path := p.backups, sitePath(p.site())+"/backups"
	for a := range parts {
		for b := range parts {
			if a == b {
				continue
			}
			p.backups.Places = slices.Clone(well.Places)
			at := &p.backups.Places[1]
			own := *at.Own
			at.Own, at.Sites = &own, slices.Clone(at.Sites)
			parts[a].bad(at)
			parts[b].bad(at)
			if at.Sites[0].Error != "" {
				at.Failing = at.Sites
			}
			at.Site = &at.Sites[0]
			page := p.get("/backups")
			tab := p.get(path).text()
			if (a == "nothing was saved" && b == "the run has failed") || (b == "nothing was saved" && a == "the run has failed") {
				continue // one is the other
			}
			for _, one := range []part{parts[a], parts[b]} {
				failed := at.Sites[0].Error != "" && one.at != "a table." // which is enough for the site
				if !strings.Contains(page.text(), one.here) || !failed && !strings.Contains(tab, one.at) {
					t.Errorf("%s, and %s: no %q or %q: %s\n%s", a, b, one.here, one.at, page.text(), tab)
				}
			}
			if strings.Contains(page.text(), "Remote In order") {
				t.Errorf("%s, and %s: in order: %s", a, b, page.text())
			}
			if home := p.get("/").text(); strings.Contains(home, "is in order") || strings.Contains(home, "Nothing needs you") {
				t.Errorf("%s, and %s: the dashboard is calm: %s", a, b, home)
			}
			if ofPlace := func(name string) bool {
				return name == "the run has failed" || name == "old" || name == "nothing expires"
			}; strings.Contains(tab, "Remote Saved") && !(ofPlace(a) && ofPlace(b)) {
				t.Errorf("%s, and %s: the site is called saved: %s", a, b, tab)
			}
			if known := !strings.Contains(a+b, "known") && !strings.Contains(a+b, "clock"); known == strings.Contains(page.text(), "is not known right now") {
				t.Errorf("%s, and %s: known: %t", a, b, known)
			}
		}
	}
}

// What is not known about the backups is said wherever they are: on the page Backups, the tab of a site, the dashboard, and in
// the reports about the server and about the site. No reason is lost there, and none says it alone.
func TestWhatIsNotKnownIsSaidEverywhere(t *testing.T) {
	const inLog, ofClock = "The reason is in the log of the agent.", "The clock of the server is or was wrong."
	never := func(at *api.BackupPlace) {
		at.LastRun, at.LastSuccess, at.Checked, at.Since = time.Time{}, time.Time{}, time.Time{}, timeOfTests.Add(-90*time.Hour)
		at.Own, at.Sites = &api.PlaceItself{}, nil
	}
	remote := func(change func(at *api.BackupPlace)) func(p *serverPanel) {
		return func(p *serverPanel) { change(&p.backups.Places[1]) }
	}
	states := map[string]struct {
		change  func(p *serverPanel)
		reasons []string // or none if all is known
	}{
		"all is well":                     {func(*serverPanel) {}, nil},
		"the place has failed":            {remote(func(at *api.BackupPlace) { at.Own.Error = "x" }), nil},
		"the site has failed":             {remote(func(at *api.BackupPlace) { at.Sites[0].Error, at.Failing = "x", at.Sites }), nil},
		"the site is new":                 {remote(func(at *api.BackupPlace) { at.Sites = nil }), nil},
		"nothing was ever saved":          {remote(never), nil},
		"no scheduled backup":             {func(p *serverPanel) { p.backups.Next = time.Time{} }, nil},
		"the next one is not known":       {func(p *serverPanel) { p.backups.Next, p.backups.NextUnknown = time.Time{}, true }, []string{inLog}},
		"a place is not known":            {remote(func(at *api.BackupPlace) { at.NotKnown = true }), []string{inLog}},
		"without an address":              {remote(func(at *api.BackupPlace) { at.Address = "" }), []string{inLog}},
		"not checked for long":            {remote(func(at *api.BackupPlace) { at.Checked = timeOfTests.Add(-checksAreOld - time.Hour) }), []string{inLog}},
		"not known, and the site is new":  {remote(func(at *api.BackupPlace) { at.NotKnown, at.Sites = true, nil }), []string{inLog}},
		"not known, and the place failed": {remote(func(at *api.BackupPlace) { at.NotKnown, at.Own.Error = true, "x" }), []string{inLog}},
		"not known, and the site failed":  {remote(func(at *api.BackupPlace) { at.NotKnown, at.Sites[0].Error, at.Failing = true, "x", at.Sites }), []string{inLog}},
		"not known, and the site is broken": {func(p *serverPanel) {
			p.backups.Places[1].NotKnown, p.broken = true, map[string]string{"a.example": api.SiteNoFiles}
		}, []string{inLog}},
		"the clock of the place": {remote(func(at *api.BackupPlace) { at.Since = timeOfTests.Add(time.Hour) }), []string{ofClock}},
		"the clock of the site":  {remote(func(at *api.BackupPlace) { at.Sites[0].LastSaved = timeOfTests.Add(time.Hour) }), []string{ofClock}},
		"two places, two reasons": {func(p *serverPanel) {
			p.backups.Places[0].Since, p.backups.Places[1].NotKnown = timeOfTests.Add(time.Hour), true
		}, []string{ofClock, inLog}},
		"two places, one reason": {func(p *serverPanel) { p.backups.Places[0].NotKnown, p.backups.Places[1].NotKnown = true, true }, []string{inLog}},
		"since when the server runs": {func(p *serverPanel) {
			never(&p.backups.Places[1])
			p.silent[api.OpServerStatus] = true
		}, []string{inLog}},
		"no answer": {func(p *serverPanel) { p.silent[api.OpBackupList] = true }, []string{""}},
	}
	for name, tt := range states {
		p := calmBackups(t)
		p.status.Started = timeOfTests.Add(-500 * time.Hour)
		tt.change(p)
		h, err := p.pageHealth(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		dashboard, server, site := "", "", ""
		for _, one := range h.Unchecked {
			for _, what := range one.What {
				if text := texts.InEnglish(what); strings.Contains(text, "backup") {
					dashboard += text + " not known. " + texts.InEnglish(one.Reason) + " "
				}
			}
		}
		for report, r := range map[*string]status.Report{&server: p.serverReport(), &site: p.siteReport(domain("a.example"), false)} {
			for _, one := range r.Unknown {
				if strings.Contains(one.What, "backup") {
					*report += one.What + " not known. " + one.Reason + " "
				}
			}
		}
		said := map[string]string{
			"the page Backups": p.get("/backups").text(), "the tab Backups": p.get(sitePath(p.site()) + "/backups").text(),
			"the dashboard": dashboard, "the report of the server": server, "the report of the site": site,
		}
		for where, text := range said {
			if known := !strings.Contains(strings.ToLower(text), "not known") && !strings.Contains(text, "could not be listed"); known != (tt.reasons == nil) {
				t.Errorf("%s: %s: known: %t: %s", name, where, known, text)
			}
			for _, reason := range tt.reasons {
				if !strings.Contains(text, reason) && name != "the next one is not known" { // the pages have a sentence of their own for that
					t.Errorf("%s: %s does not say %q: %s", name, where, reason, text)
				}
			}
		}
		if page := said["the page Backups"]; strings.Count(page, inLog) > 1 {
			t.Errorf("%s: the same reason twice: %s", name, page)
		}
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
			at.Sites = append(at.Sites, api.BackupSite{Domain: domain(name), LastSuccess: hours(8)})
		}
	}
	here, remote := &p.backups.Places[0], &p.backups.Places[1]
	here.Sites[0].Error, remote.Sites[0].Error = "2 files", "too slow"
	for _, at := range []*api.BackupPlace{here, remote} {
		at.Sites[2].Error, at.Sites[2].LastSuccess = "a table", hours(90)
		at.Failing = []api.BackupSite{at.Sites[0], at.Sites[2]}
	}
	page := p.get("/backups")
	wantText(t, "three sites", page, "c.example has no recent backup. New changes are saved nowhere. Show", "On this server Failed last backup",
		"c.example No recent backup On this server: a table.", "a.example Failed On this server: 2 files.", "Remote: too slow.")
	if text := page.text(); strings.Index(text, "c.example No recent") > strings.Index(text, "a.example Failed") || strings.Contains(text, "Open : b.example") {
		t.Errorf("the order: %s", text)
	}
	if path := sitePath(*mustSite(t, p.panel, "c.example")) + "/backups"; !strings.Contains(page.body, `href="`+path+`"`) || !strings.Contains(page.body, `href="#sites-title"`) {
		t.Errorf("no way to %s: %s", path, page.body)
	}
	for _, at := range []*api.BackupPlace{here, remote} {
		at.Sites[1].Error, at.Sites[1].LastSuccess = "a table", hours(90)
		at.Failing = at.Sites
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
}

// A place that lets nobody in is closed for every site, and says so itself.
func TestAPlaceThatIsClosed(t *testing.T) {
	p := calmBackups(t)
	at := &p.backups.Places[1]
	at.Own.Whole, at.Own.Error = true, "no route"
	page := p.get("/backups")
	wantText(t, "closed", page, "Remote: the last backup did not succeed. No route.", "Remote Failed the last one that succeeded: 23 Dec 2026, 02:01 UTC")
	if strings.Contains(page.text(), "Sites with a problem") {
		t.Errorf("the sites have no trouble of their own: %s", page.text())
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
		"connected":                         {func() {}, "Remote No backup yet Show", false},
		"no answer about the server":        {func() { p.silent[api.OpServerStatus] = true }, "Remote No backup yet Show", false},
		"three days ago":                    {func() { at.Since = p.time.Add(-72 * time.Hour) }, "Remote Too old Show", true},
		"three days ago, but one runs":      {func() { at.Since, p.backups.Running = p.time.Add(-72*time.Hour), true }, "Remote No backup yet Show", false},
		"before the first run":              {func() { at.Since = time.Time{} }, "Remote Too old Show", true},
		"before the first run, and it runs": {func() { at.Since, p.backups.Running = time.Time{}, true }, "Remote No backup yet Show", false},
		"by a clock that was ahead":         {func() { at.Since = p.time.Add(9000 * time.Hour) }, notKnown, false},
		"with the sites of a lost server": {func() {
			p.backups.Deleted = []api.DeletedSite{{Domain: domain("gone.example"), Last: p.time, Places: []string{api.BackupRemote}}}
		}, "Remote No backup yet Show", false},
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

// What a place has told does not go away because something else is wrong as well, or a mail says that it is solved.
func TestNoBackupWarningGoesAwayUnsolved(t *testing.T) {
	p := calmBackups(t)
	was, ago := p.backups.Places[1], p.time.Add(-300*time.Hour)
	states := map[string]func(at *api.BackupPlace){
		"old": func(at *api.BackupPlace) { at.Own.LastSuccess, at.LastSuccess = ago, ago },
		"never": func(at *api.BackupPlace) {
			*at = api.BackupPlace{Name: at.Name, Address: at.Address, Own: &api.PlaceItself{}}
		},
		"a site is old": func(at *api.BackupPlace) { at.Sites[0].LastSuccess, at.Sites[0].LastSaved = ago, ago },
		"a site failed": func(at *api.BackupPlace) { at.Sites[0].Error = "a table"; at.Failing = at.Sites },
	}
	more := map[string]func(at *api.BackupPlace){
		"the run fails": func(at *api.BackupPlace) { at.LastRun, at.Own.Error = p.time.Add(-time.Hour), "access denied" },
		"nothing is saved": func(at *api.BackupPlace) {
			at.LastRun, at.Own.Error, at.Own.Whole = p.time.Add(-time.Hour), "no route", true
		},
		"a check fails":        func(at *api.BackupPlace) { at.CheckError, at.Checked = "pack 1", time.Time{} },
		"it gets old":          func(at *api.BackupPlace) { at.Own.LastSuccess = ago },
		"one runs":             func(*api.BackupPlace) { p.backups.Running = true },
		"the server was off":   func(*api.BackupPlace) { p.backups.Running, p.status.Started = true, p.time.Add(-time.Minute) },
		"a time is wrong":      func(at *api.BackupPlace) { at.Since = p.time.Add(time.Hour) },
		"the server is silent": func(*api.BackupPlace) { p.silent[api.OpServerStatus] = true },
	}
	started := p.status.Started
	for state, bad := range states {
		for what, change := range more {
			own := *was.Own
			p.backups.Places[1] = was
			at := &p.backups.Places[1]
			at.Own, at.Sites = &own, slices.Clone(was.Sites)
			p.backups.Running, p.status.Started = false, started
			clear(p.silent)
			bad(at)
			before := p.serverReport()
			change(at)
			after := p.serverReport()
			for _, problem := range before.Problems {
				for _, name := range problem.Names {
					there := slices.ContainsFunc(after.Problems, func(q status.Problem) bool { return q.Key == problem.Key && slices.Contains(q.Names, name) })
					if site := ""; !there {
						if strings.Contains(name, ".") {
							site = name
						}
						if !after.CanHave(problem.Key, site) {
							t.Errorf("%s, and %s: %s of %s is taken for solved: %+v", state, what, problem.Key, name, after.Problems)
						}
					}
				}
			}
		}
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
			"SSH state unknown: the server agent does not answer, so the panel cannot tell whether SSH accepts passwords."}
		if found := englishOn(page, values...); len(found) > 0 || page.StatusCode != 200 && page.StatusCode != 422 {
			t.Errorf("%s: %d, in English: %q", state, page.StatusCode, found)
		}
	}
	panel := func() *serverPanel {
		p := calmBackups(t)
		p.speaks(anotherLanguage(t))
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
				reasons = append(reasons, &sites[i].Error)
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
	wantText(t, "more", page, "12 ｍｏｎｔｈｓ (5…)", "3 ｍｏｒｅ ｓｉｔｅｓ (2–4)", "ｃａｎ ｂｅ ｄｅｌｅｔｅｄ ａｔ ａｎｙ ｔｉｍｅ")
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
		at := api.BackupPlace{Name: api.BackupRemote, Address: "/x", Checked: timeOfTests, LastRun: timeOfTests, LastSuccess: timeOfTests, Keep: api.BackupKeep{Days: 14}, Site: &api.BackupSite{Domain: domain("a.example"), LastSuccess: timeOfTests.Add(-8 * time.Hour)}}
		change(&at)
		p.change(func() { p.list.Places[1] = at })
		return p.get(path)
	}
	wantText(t, "all is well", state(func(*api.BackupPlace) {}), calm)
	bad := map[string]struct {
		change func(at *api.BackupPlace)
		says   string
	}{
		"LastSuccess": {func(at *api.BackupPlace) { at.Site.LastSuccess = timeOfTests.Add(-49 * time.Hour) }, "Remote Too old Its last backup there is from 21 Dec 2026, 09:01 UTC ."},
		"LastSaved":   {func(at *api.BackupPlace) { at.Site.LastSaved = timeOfTests.Add(time.Hour) }, "Remote Not known"},
		"Error":       {func(at *api.BackupPlace) { at.Site.Error, at.Site.LastSuccess = "too slow", time.Time{} }, "Remote Failed too slow. There is no backup of it there."},
		"no record":   {func(at *api.BackupPlace) { at.Site = nil }, "Remote No backup yet"},
		"nothing":     {func(at *api.BackupPlace) { at.Own = &api.PlaceItself{Error: "no route", Whole: true} }, "Remote Failed No route. Its last backup"},
		"NotKnown":    {func(at *api.BackupPlace) { at.NotKnown = true }, "Remote Not known Its last backup"},
		"closed":      {func(at *api.BackupPlace) { at.Error, at.Site.Error = "a.example: a table", "a table" }, "Remote Failed a table. Its last backup"},
		"a check":     {func(at *api.BackupPlace) { at.CheckError = "x" }, "Remote Failed The last check has found a problem: x."},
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
		if _, ok := bad[field.Name]; !ok && !slices.Contains([]string{"Domain", "Newest"}, field.Name) { // see doubtsAboutBackups
			t.Errorf("the new field %s: what does the tab say if it is bad?", field.Name)
		}
	}
	p.change(func() {
		p.list.Snapshots = []api.BackupSnapshot{{Place: api.BackupRemote, ID: snapID, Time: timeOfTests.Add(-time.Hour)}}
	})
	wantText(t, "a backup that the place knows nothing about", state(func(at *api.BackupPlace) { at.Site = nil }), "Remote No backup yet There is an earlier backup of it there, from 23 Dec 2026, 09:01 UTC .")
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
	p.speaks(anotherLanguage(t))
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
		"failed": func(one *api.BackupSite) { one.Error = "agent says" }, "old": func(one *api.BackupSite) { one.LastSuccess = began.Add(-300 * time.Hour) },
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
	q.languages = p.languages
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
