package web

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// All is well, and each value of the answers of the agent that is bad says something outside of what is folded. A new field
// has to say here what that is, or why nothing.
func TestWhatIsWrongWithADiskIsSaid(t *testing.T) {
	const calm = "Disk / 7.0 of 100.0 GB used, 93.0 GB left a.example 3.0 GB , files 2.0 GB, databases 1.0 GB , counted 23 Dec 2026, 08:01 UTC Backups on this server 9.0 GB , counted 23 Dec 2026, 10:01 UTC MariaDB itself 1.0 GB , without the databases of the sites , counted 23 Dec 2026, 10:01 UTC Everything else 0 B , the system, its programs, logs and temporary files Making room"
	type bad struct {
		change func(p *serverPanel, u *api.DiskUsage)
		want   string
	}
	inSite := func(change func(s *api.SiteUse), want string) []bad {
		return []bad{{func(_ *serverPanel, u *api.DiskUsage) { change(&u.Sites[0]) }, want}}
	}
	inBackups := func(change func(o *api.OtherUse), want string) []bad {
		return []bad{{func(_ *serverPanel, u *api.DiskUsage) { change(&u.Others[0]) }, want}}
	}
	harmless := []bad{}
	for of, fields := range map[reflect.Type]map[string][]bad{
		reflect.TypeFor[api.DiskUsage](): {
			"Sites": {{func(_ *serverPanel, u *api.DiskUsage) { u.Sites = nil }, "Disk / 7.0 of 100.0 GB used, 93.0 GB left Backups"}}, "Others": {{func(_ *serverPanel, u *api.DiskUsage) { u.Others = nil }, "MariaDB itself Not counted yet"}},
			"Disks":        {{func(_ *serverPanel, u *api.DiskUsage) { u.Disks = nil }, "What is on it is not known yet. The panel looks every ten minutes."}},
			"UnknownDisks": {{func(_ *serverPanel, u *api.DiskUsage) { u.UnknownDisks, u.Disks[0].Holds = []string{"/x"}, everyPart }, "Perhaps also here A disk did not answer when the panel last looked, so it is not known whether this is here: the backups on this server and MariaDB itself."}},
			"Looked": {{func(_ *serverPanel, u *api.DiskUsage) { u.Looked = time.Time{} }, "Warning: This could not be checked: whether a disk will be full soon."},
				{func(p *serverPanel, u *api.DiskUsage) { u.Looked = p.time.Add(-2 * time.Hour) }, "The agent has not looked at the disks since"}},
		},
		reflect.TypeFor[api.DiskUse](): {"Disk": harmless, "Holds": harmless,
			"Growing": {{func(_ *serverPanel, u *api.DiskUsage) {
				u.Disks[0].Growing = &api.Growing{Span: 24 * time.Hour, Pace: gb, Room: 93 * gb, Left: 9 * day}
			}, "The disk with / will be full in about 9 days. Read below how to make room . Nothing that was counted here has grown much, so look at Everything else below, and read how to find out what is in it . To make room at once, keep the backups"}}},
		reflect.TypeFor[api.SiteUse](): {
			"Domain": harmless,
			"Last":   inSite(func(s *api.SiteUse) { s.Last = nil }, "a.example Not counted yet Backups"),
			"Failed": append(inSite(func(s *api.SiteUse) { s.Failed = "no\n<b>memory" }, "At least 3.0 GB , files 2.0 GB, databases 1.0 GB , counted 23 Dec 2026, 08:01 UTC The last count did not succeed: no. <b>memory. Backups"),
				inSite(func(s *api.SiteUse) { s.Last, s.Failed = nil, "no memory" }, "a.example Not known The last count did not succeed: no memory. Backups")...),
			"Tried":   inSite(func(s *api.SiteUse) { s.Failed, s.Tried = "x", s.Last.Time }, "The count at 23 Dec 2026, 08:01 UTC did not succeed: x."),
			"Overdue": inSite(func(s *api.SiteUse) { s.Overdue = true }, "It was not counted for longer than it should be."),
		},
		reflect.TypeFor[api.SiteCount](): {
			"Time": inSite(func(s *api.SiteUse) { s.Last.Time = s.Last.Time.Add(-8 * day) }, "counted 15 Dec 2026, 08:01 UTC This number is more than a week old."),
			"Took": harmless, "Files": harmless, "Logs": harmless, "Databases": harmless,
			"Temporary": inSite(func(s *api.SiteUse) { s.Last.Temporary.Bytes = gb }, "a.example 4.0 GB , files 2.0 GB, databases 1.0 GB, temporary files 1.0 GB"),
			"Redis":     inSite(func(s *api.SiteUse) { s.Last.Redis.Bytes = 9 * gb }, "a.example 12.0 GB , Redis 9.0 GB, files 2.0 GB, databases 1.0 GB"),
			"OwnDisk":   inSite(func(s *api.SiteUse) { s.Last.OwnDisk = true }, "Its directory is on a disk of its own, so its files are not counted here."),
			"Unseen":    inSite(func(s *api.SiteUse) { s.Last.Unseen = 1234 }, "At least 3.0 GB , files 2.0 GB, databases 1.0 GB , counted 23 Dec 2026, 08:01 UTC 1,234 directories or files could not be looked at"),
			"Late":      inSite(func(s *api.SiteUse) { s.Last.Late = true }, "The count took too long and was ended."),
			"Unknown":   inSite(func(s *api.SiteUse) { s.Last.Unknown = []string{api.UseFiles, api.UseRedis, api.UseTemporary} }, "Not counted as a whole: files. Not known: Redis and temporary files."),
		},
		reflect.TypeFor[api.OtherUse](): {
			"Name": harmless, "Amount": harmless,
			"Time": append(inBackups(func(o *api.OtherUse) { o.Time = time.Time{} }, "Backups on this server Not known It could not be counted. The reason is in the log of the agent. MariaDB"),
				inBackups(func(o *api.OtherUse) { o.Time = o.Time.Add(-31 * time.Hour) }, "UTC It was not counted for longer than it should be. MariaDB")...),
			"AtLeast": inBackups(func(o *api.OtherUse) { o.AtLeast = true }, "Backups on this server At least 9.0 GB , counted 23 Dec 2026, 10:01 UTC It is too much to count all of it."),
		},
	} {
		for field := range of.Fields() {
			all, known := fields[field.Name]
			if !known {
				t.Errorf("what does the page say if %s of %s is bad?", field.Name, of)
			}
			for _, one := range all {
				p := newServerPanel(t)
				p.activeSite("a.example")
				p.status.Disks = []api.Disk{{Path: "/", Used: 7 * gb, Total: 100 * gb, Free: 93 * gb}}
				if page := p.get("/server/disk"); !strings.Contains(page.outsideFolds(), "Disk space "+calm) {
					t.Fatalf("all is well: %s", page.outsideFolds())
				}
				p.usage = func(u *api.DiskUsage) { one.change(p, u) }
				page := p.get("/server/disk")
				if text := page.outsideFolds(); !strings.Contains(text, one.want) || strings.Contains(page.body, "<b>") {
					t.Errorf("%s: %q lacks %q", field.Name, text, one.want)
				}
				// What is left over is only as sure as what was counted.
				vague := strings.Contains(page.text(), "Everything else At most ")
				if unsure := []string{"Others", "UnknownDisks", "Last", "Failed", "Tried", "Overdue", "Time", "Unseen", "Late", "Unknown", "AtLeast"}; vague != slices.Contains(unsure, field.Name) {
					t.Errorf("%s: %s", field.Name, page.text())
				}
			}
		}
	}
}

// If several things are wrong with a number, all of them are said.
func TestEverythingThatIsWrongWithANumber(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	says := []string{"The last count did not succeed: x.", "It was not counted for longer than it should be.", "This number is more than a week old", "The count took too long", "2 directories or files", "Not counted as a whole: files.", "Not known: logs."}
	for mask := range 1 << len(says) {
		is := func(i int) bool { return mask&(1<<i) > 0 }
		use := api.SiteUse{Domain: domain("a.example"), Overdue: is(1), Last: &api.SiteCount{Time: now, Files: api.Amount{Bytes: gb, Files: 1}, Late: is(3)}}
		if is(0) {
			use.Failed = "x"
		}
		if is(2) {
			use.Last.Time = now.Add(-8 * day)
		}
		if is(4) {
			use.Last.Unseen = 2
		}
		if is(5) {
			use.Last.Unknown = append(use.Last.Unknown, api.UseFiles)
		}
		if is(6) {
			use.Last.Unknown = append(use.Last.Unknown, api.UseLogs)
		}
		of := new(health).spaceOf(use, everyPart, now)
		text := inQuestion(of.Notes()...)
		for i, want := range says {
			// Overdue says more than old.
			if there := is(i) && (i != 2 || !is(1)); strings.Contains(text, want) != there {
				t.Errorf("%b: %q in %q", mask, want, text)
			}
		}
		if of.certain() != (mask == 0) || strings.HasPrefix(inQuestion(of.Size()), "At least") != (is(0) || mask>>3 > 0) {
			t.Errorf("%b: %v, %s", mask, of.certain(), inQuestion(of.Size()))
		}
	}
}

// The ten largest are there, and the line of the others says how much they take and that something is wrong among them.
func TestManySitesOnADisk(t *testing.T) {
	p := newServerPanel(t)
	p.status.Disks = []api.Disk{{Path: "/", Used: 70 * gb, Total: 100 * gb, Free: 30 * gb}}
	for i := range 13 {
		p.activeSite(string(rune('a'+i)) + ".example")
	}
	change := func(*api.DiskUsage) {}
	p.usage = func(u *api.DiskUsage) {
		for i := range u.Sites {
			u.Sites[i].Last.Files.Bytes = int64(20-i) * gb
		}
		change(u)
	}
	for name, tt := range map[string]struct {
		change func(u *api.DiskUsage)
		want   string
	}{
		"well":              {func(*api.DiskUsage) {}, "j.example 12.0 GB , files 11.0 GB, databases 1.0 GB , counted 23 Dec 2026, 08:01 UTC 3 more sites , 30.0 GB Backups"},
		"one more":          {func(u *api.DiskUsage) { u.Sites = u.Sites[:11] }, "1 more site , 11.0 GB Backups"},
		"just ten":          {func(u *api.DiskUsage) { u.Sites = u.Sites[:10] }, "counted 23 Dec 2026, 08:01 UTC Backups"},
		"old":               {func(u *api.DiskUsage) { u.Sites[12].Overdue = true }, "Warning: 3 more sites , 30.0 GB , some of these numbers are old or not complete Backups"},
		"failed":            {func(u *api.DiskUsage) { u.Sites[11].Failed = "x" }, "Warning: 3 more sites , At least 30.0 GB , some of these"},
		"new":               {func(u *api.DiskUsage) { u.Sites[0].Last = nil }, "Warning: 3 more sites , At least 19.0 GB , 1 of them has no number Backups"},
		"three without any": {func(u *api.DiskUsage) { u.Sites[3].Last, u.Sites[4].Last, u.Sites[5].Last = nil, nil, nil }, "Warning: 3 more sites , 3 of them have no number Backups"},
		"two without any":   {func(u *api.DiskUsage) { u.Sites[3].Last, u.Sites[4].Last, u.Sites[12].Overdue = nil, nil, true }, "Warning: 3 more sites , At least 9.0 GB , 2 of them have no number , some of these numbers are old or not complete Backups"},
		"on its own disk":   {func(u *api.DiskUsage) { u.Sites[12].Last.OwnDisk = true }, "Warning: 3 more sites , 22.0 GB , some of these numbers are old or not complete Backups"},
		"the first":         {func(u *api.DiskUsage) { u.Sites[0].Failed = "x" }, "UTC 3 more sites , 30.0 GB Backups"},
	} {
		change = tt.change
		page := p.get("/server/disk")
		if text := page.outsideFolds(); !strings.Contains(text, tt.want) || strings.Contains(text, "m.example") != (name == "three without any") {
			t.Errorf("%s: %q lacks %q", name, text, tt.want)
		}
		if name != "just ten" && !strings.Contains(page.text(), "k.example") {
			t.Errorf("%s: a site is gone", name)
		}
	}
	change = func(*api.DiskUsage) {}
	p.status.Disks[0].Files, p.status.Disks[0].FreeFiles = 95, 5
	if text := p.get("/server/disk").outsideFolds(); !strings.Contains(text, "95 of 100 files that are possible.") || !strings.Contains(text, "3 more sites , 3,015 files") {
		t.Errorf("%s", text)
	}
}

// The warnings of the dashboard with their whole text, the dangerous first.
func TestTheBarsAboutDisks(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.status.Disks = []api.Disk{{Path: "/", Used: 86 * gb, Total: 100 * gb, Free: 14 * gb, Percent: 86}, {Path: "/new", Used: 96, Total: 100, Free: 4, Percent: 96}}
	page := p.get("/server/disk")
	red, orange := page.alerts("danger"), page.alerts("warning")
	if len(red) != 1 || len(orange) != 1 || strings.Index(page.body, "alert-danger") > strings.Index(page.body, "alert-warning") {
		t.Fatalf("%q, %q", red, orange)
	}
	// Of the new one nobody knows what is on it.
	if !strings.HasPrefix(red[0], "The disk with /new is 96% full. Read below how to make room .") || !strings.HasPrefix(orange[0], "The disk with / is 86% full. The list below does not explain 73.0 GB of the 86.0 GB in use. Read how to find the rest and how to make room .") {
		t.Errorf("%q, %q", red, orange)
	}
	p.usage = func(u *api.DiskUsage) { u.Sites[0].Last, u.Others = nil, nil }
	if orange := p.get("/server/disk").alerts("warning"); len(orange) != 1 || !strings.HasPrefix(orange[0], "The disk with / is 86% full. The list below does not explain 86.0 GB of the 86.0 GB in use.") {
		t.Errorf("nothing is counted yet: %q", orange)
	}
	p.usage = nil
	for _, w := range p.serverReport().Problems {
		wantText(t, "the whole text", page, w.Title+".", w.Text)
	}
	if !strings.Contains(page.body, `<a href="#room-title">`) || !strings.Contains(page.body, `id="room-title"`) || strings.Contains(page.outsideFolds(), "Once it is full") {
		t.Errorf("%s", page.body)
	}
}

// What the bar says about the list below is only what the numbers there can carry.
func TestWhatTheListOfADiskExplains(t *testing.T) {
	const most, doubt = "Below is what takes the most, and how to make room .", "Some numbers in the list below are old or not complete."
	for name, tt := range map[string]struct {
		files  [2]uint64 // that there are, and that there is room for
		change func(u *api.DiskUsage)
		want   string
	}{
		"nearly all": {[2]uint64{}, func(*api.DiskUsage) {}, most},
		"half":       {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[0].Last.Files.Bytes = 34 * gb }, most},
		"less":       {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[0].Last.Files.Bytes = 33 * gb }, "does not explain 49.0 GB of the 96.0 GB in use."},
		"only the backups": {[2]uint64{}, func(u *api.DiskUsage) {
			u.Others[0].Bytes, u.Sites[0].Last, u.Sites[0].Failed, u.Sites[1].Last, u.Sites[1].Failed = 60*gb, nil, "x", nil, "x"
		}, "does not explain 35.0 GB of the 96.0 GB in use."},
		"only the backups, and all is known": {[2]uint64{}, func(u *api.DiskUsage) { u.Others[0].Bytes, u.Sites = 60*gb, nil }, most},
		"one site has no number":             {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[1].Last = nil }, "does not explain 6.0 GB of the 96.0 GB in use."},
		"one is at least":                    {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[1].Last.Unseen = 1 }, "does not explain 3.0 GB of the 96.0 GB in use."},
		"old": {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[1].Last.Time = u.Looked.Add(-9 * day) },
			"The list below does not explain 3.0 GB of the 96.0 GB in use. It may be more, because some numbers there are old. Read how to find the rest and how to make room ."},
		"overdue":                     {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[1].Overdue = true }, "It may be more, because some"},
		"failed":                      {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[1].Failed = "x" }, "It may be more, because some"},
		"old backups":                 {[2]uint64{}, func(u *api.DiskUsage) { u.Others[0].Time = u.Looked.Add(-40 * time.Hour) }, "It may be more, because some"},
		"old, and more than there is": {[2]uint64{}, func(u *api.DiskUsage) { u.Sites[1].Overdue, u.Sites[1].Last.Files.Bytes = true, 20*gb }, doubt},
		"a disk that was silent":      {[2]uint64{}, func(u *api.DiskUsage) { u.UnknownDisks, u.Disks[0].Holds = []string{"/x"}, everyPart }, "does not explain 13.0 GB of the 96.0 GB in use."},
		"files":                       {[2]uint64{2_500, 10}, func(*api.DiskUsage) {}, most},
		"files of nobody":             {[2]uint64{900_000, 1000}, func(*api.DiskUsage) {}, "does not explain 897,880 files of the 900,000 files in use."},
		"nobody has looked":           {[2]uint64{}, func(u *api.DiskUsage) { u.Disks = nil }, "Read below how to make room ."},
	} {
		p := newServerPanel(t)
		p.activeSite("a.example")
		p.activeSite("b.example")
		p.status.Disks = []api.Disk{{Path: "/", Used: 96 * gb, Total: 100 * gb, Free: 4 * gb, Percent: 96, Files: tt.files[0], FreeFiles: tt.files[1]}}
		p.usage = func(u *api.DiskUsage) {
			u.Sites[0].Last.Files.Bytes = 79 * gb
			tt.change(u)
		}
		bars := p.get("/server/disk").alerts("danger")
		if len(bars) != 1 || !strings.Contains(bars[0], tt.want) || strings.Contains(bars[0], most) != (tt.want == most) || strings.Contains(bars[0], "It may be more") != strings.Contains(tt.want, "It may be more") {
			t.Errorf("%s: %q lacks %q", name, bars, tt.want)
		}
	}
}

// Whoever fills a disk is named outside of any fold, and what can be done at once, also if a hundred others are larger.
func TestWhoFillsADiskIsNeverFolded(t *testing.T) {
	p := newServerPanel(t)
	for i := range 13 {
		p.activeSite(string(rune('a'+i)) + ".example")
	}
	p.status.Disks = []api.Disk{{Path: "/", Used: 96 * gb, Total: 100 * gb, Free: 4 * gb}}
	const disable, atOnce, open = "If nobody knows why a site grows, disable it on its tab Settings until somebody does.", "To make room at once, keep the backups on this server for a shorter time: the page Backups has the command. Those that go are gone for good, so find out first what fills the disk.", "It is not known yet of everything whether it has grown."
	const nowhere = "Nothing that was counted here has grown much, so look at Everything else below, and read how to find out what is in it ."
	for name, tt := range map[string]struct {
		g         api.Growing
		holds     []string
		want, not []string
	}{
		"a small site": {api.Growing{By: []api.Grown{{Name: "m.example", More: 2 * gb}}}, nil, []string{"This has grown: m.example (2.0 GB). " + disable, atOnce}, []string{"nobody can tell", open}},
		"a time ago": {api.Growing{By: []api.Grown{{Name: "m.example", More: 2 * gb, From: p.time.Add(-80 * time.Hour), To: p.time.Add(-30 * time.Hour)}}}, nil,
			[]string{"This has grown: m.example (2.0 GB between 20 Dec 2026, 02:01 UTC and 22 Dec 2026, 04:01 UTC )."}, nil},
		"nothing that is counted":   {api.Growing{Steady: 13}, nil, []string{nowhere, "does not explain"}, []string{"This has grown", disable, "None of the"}},
		"no site, backups are open": {api.Growing{Steady: 13, OpenOthers: []string{api.UseBackups}}, nil, []string{"None of the sites has grown much.", open}, []string{nowhere}},
		"no site, some cannot tell": {api.Growing{Steady: 12, Unsure: []string{"m.example"}}, nil, []string{"None of the sites that could be counted has grown much.", "nobody can tell whether it grows: m.example."}, []string{nowhere}},
		"sites are open":            {api.Growing{Steady: 12, Open: 1}, nil, []string{open}, []string{nowhere, "None of the"}},
		"nothing is counted here":   {api.Growing{}, []string{}, []string{"The panel counts nothing that is on this disk. Read how to find out what takes the most ."}, []string{nowhere}},
		"several": {api.Growing{By: []api.Grown{{Name: "m.example", More: 2 * gb}, {Name: "l.example", More: gb}, {Name: api.UseBackups, More: gb}}, MoreBy: 1}, nil,
			[]string{"This has grown: m.example (2.0 GB), l.example (1.0 GB), the backups on this server (1.0 GB) and 1 other. " + disable}, nil},
		"only the backups":             {api.Growing{By: []api.Grown{{Name: api.UseBackups, More: gb}}}, nil, []string{"This has grown: the backups on this server (1.0 GB).", atOnce}, []string{disable}},
		"a site that hides files":      {api.Growing{Unsure: []string{"m.example", api.UseMariaDB}}, nil, []string{"Not counted as a whole, so nobody can tell whether it grows: m.example and MariaDB itself."}, []string{"This has grown", disable}},
		"many that hide files":         {api.Growing{Unsure: []string{"m.example", "l.example"}, MoreUnsure: 2}, nil, []string{"whether it grows: m.example and l.example and 2 others."}, nil},
		"not known yet":                {api.Growing{Open: 2}, nil, []string{open}, []string{"This has grown"}},
		"the others are not known yet": {api.Growing{OpenOthers: []string{api.UseBackups}, By: []api.Grown{{Name: "m.example", More: gb}}}, nil, []string{open, "m.example (1.0 GB)"}, nil},
		"files":                        {api.Growing{Files: true, By: []api.Grown{{Name: "m.example", More: 1234567}}}, nil, []string{"Read below how to make room . This has grown: m.example (1,234,567 files)."}, nil},
		"a site of nobody":             {api.Growing{By: []api.Grown{{Name: "only-there.example", More: gb}}}, nil, []string{"This has grown: only-there.example (1.0 GB)."}, nil},
		"no backups here":              {api.Growing{By: []api.Grown{{Name: "m.example", More: gb}}}, append(slices.Clone(everyPart), api.UseMariaDB), []string{disable}, []string{atOnce}},
		"no backup yet":                {api.Growing{Steady: 1}, nil, []string{"does not explain 63.8 GB"}, []string{atOnce}},
	} {
		tt.g.Span, tt.g.Pace, tt.g.Room, tt.g.Left = 20*time.Minute, gb, 4*gb, time.Hour
		p.usage = func(u *api.DiskUsage) {
			if u.Disks[0].Growing = &tt.g; tt.holds != nil {
				u.Disks[0].Holds = tt.holds
			}
			if name == "no backup yet" {
				u.Others[0].Amount = api.Amount{}
			}
			for i := range u.Sites {
				u.Sites[i].Last.Files.Bytes = int64(20-i) * gb / 10
			}
		}
		page := p.get("/server/disk")
		text := page.outsideFolds()
		for _, want := range tt.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s: %q lacks %q", name, text, want)
			}
		}
		for _, not := range tt.not {
			if strings.Contains(text, not) {
				t.Errorf("%s: %q in %q", name, not, text)
			}
		}
		if len(tt.g.By) > 0 && tt.g.By[0].Name == "m.example" && !strings.Contains(page.body, `<a href="/sites/13/settings">m.example</a>`) {
			t.Errorf("%s: no way to turn it off: %s", name, page.body)
		}
	}
	// A disk that is full and fills has two bars, and what is the same for both is said once.
	p.status.Disks[0].Percent = 96
	p.usage = func(u *api.DiskUsage) {
		u.Disks[0].Growing = &api.Growing{Span: 20 * time.Minute, Pace: gb, Room: gb, Left: time.Hour, By: []api.Grown{{Name: "m.example", More: gb}}}
	}
	bars := p.get("/server/disk").alerts("danger")
	if len(bars) != 2 || !strings.Contains(bars[0], "Below is what") || strings.Contains(bars[0], atOnce) || strings.Contains(bars[1], "Below is what") || !strings.Contains(bars[1], atOnce) || strings.Index(bars[1], atOnce) < strings.Index(bars[1], "has grown") || !strings.Contains(bars[1], "has grown") {
		t.Errorf("full, and fills: %q", bars)
	}
	// If it is no site, neither bar leads to the largest one.
	p.usage = func(u *api.DiskUsage) {
		u.Disks[0].Growing = &api.Growing{Span: 20 * time.Minute, Pace: gb, Room: gb, Left: time.Hour, Steady: 13}
	}
	bars = p.get("/server/disk").alerts("danger")
	if len(bars) != 2 || strings.Contains(bars[0], "takes the most, and") || !strings.Contains(bars[0], "Read below how to make room") || !strings.Contains(bars[1], nowhere) {
		t.Errorf("full, and it is no site: %q", bars)
	}
	p.status.Disks[0].Percent = 80
	// Two disks at a time: each bar has its own.
	p.usage = func(u *api.DiskUsage) {
		grows := func(name string) *api.Growing {
			return &api.Growing{Span: 20 * time.Minute, Pace: gb, Room: gb, Left: time.Hour, By: []api.Grown{{Name: name, More: gb}}}
		}
		u.Disks[0].Growing = grows("m.example")
		u.Disks = append(u.Disks, api.DiskUse{Disk: api.Disk{Path: "/x"}, Holds: []string{}, Growing: grows("l.example")})
	}
	bars = p.get("/server/disk").alerts("danger")
	if len(bars) != 2 || !strings.Contains(bars[0], "m.example") || strings.Contains(bars[0], "l.example") || !strings.Contains(bars[1], "l.example") || strings.Contains(bars[1], "m.example") {
		t.Errorf("%q", bars)
	}
}

// Where the page leads, which alerts are read aloud, and the command, which is that of the documentation.
func TestTheWaysOfThePageAboutTheDisk(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.status.Disks = []api.Disk{{Path: "/", Used: 86 * gb, Total: 100 * gb, Free: 14 * gb, Percent: 86}, {Path: "/x", Used: 96, Total: 100, Free: 4, Percent: 96}}
	p.usage = func(u *api.DiskUsage) { u.Sites = append(u.Sites, api.SiteUse{Domain: domain("only-there.example")}) }
	page := p.get("/server/disk")
	for _, want := range []string{`<p class="back"><a href="/server">Server</a></p>`, `<a href="/sites/1">a.example</a>`, `<span>only-there.example</span>`, `<a href="/backups">Backups on this server</a>`, `The page <a href="/backups">Backups</a>`,
		`<div class="alert alert-danger notice" role="alert">`, `<div class="alert alert-warning notice" role="status">`, `<strong>3.0 GB</strong>`, `<div class="fact">` + "\n      Not counted yet"} {
		if !strings.Contains(page.body, want) {
			t.Errorf("%s is missing in %s", want, page.body)
		}
	}
	docs, err := os.ReadFile("../../docs/server.md")
	if err != nil {
		t.Fatal(err)
	}
	if command := page.element("command-largest").text(); command == "" || !strings.Contains(string(docs), "\n"+command+"\n") {
		t.Errorf("another command than in the documentation: %q", command)
	}
	// What was not seen of the files says nothing about a disk that has only databases.
	now := p.time
	of := new(health).spaceOf(api.SiteUse{Last: &api.SiteCount{Time: now, Late: true, Unseen: 3, OwnDisk: true}}, []string{api.UseDatabases}, now)
	if len(of.Notes()) != 0 || of.AtLeast {
		t.Errorf("%+v", of)
	}
}

func TestThePageAboutTheDiskInAnotherLanguage(t *testing.T) {
	p := newServerPanel(t)
	p.pages = loadPages(p.static, anotherLanguage(t))
	for i := range 12 {
		p.activeSite(string(rune('a'+i)) + ".example")
	}
	look := func(state string, wants ...string) {
		t.Helper()
		page := p.get("/server/disk")
		values := []string{"MariaDB", "Redis", "SSH", "UTC", " B", "from the agent", "From the agent", "/srv", "/new", "/x"}
		for i := range 12 {
			values = append(values, string(rune('a'+i))+".example")
		}
		// The warnings are those of the dashboard, which has not moved, and so is what is not known about them.
		r := p.serverReport()
		for _, w := range r.Problems {
			values = append(values, w.Title, w.Text)
		}
		for _, unknown := range r.Unknown {
			values = append(values, unknown.What, unknown.Reason)
		}
		values = append(values, "SSH state unknown: the server agent does not answer, so the panel cannot tell whether SSH still accepts passwords or logins of root.", "how full the disks are right now", "what is on the disks", "The panel cannot reach its agent, the service that manages this server.", inAgentLog)
		if found := englishOn(page, values...); len(found) > 0 || page.StatusCode != 200 {
			t.Errorf("%s: %d, in English: %q", state, page.StatusCode, found)
		}
		wantText(t, state, page, wants...)
	}
	look("all is well", "Ｍａｋｉｎｇ ｒｏｏｍ", "2 ｍｏｒｅ ｓｉｔｅｓ (2–4)")
	p.status.UnknownDisks = []string{"/srv"}
	p.status.Disks = append(p.status.Disks, api.Disk{Path: "/new", Used: 96, Total: 100, Percent: 96})
	p.usage = func(u *api.DiskUsage) {
		s := u.Sites
		s[0].Failed, s[1].Failed, s[1].Tried, s[2].Overdue, s[3].Last.Late, s[3].Last.Unseen = "from the agent", "from the agent", p.time, true, true, 7
		s[4].Last.Unknown, s[5].Last, s[6].Last, s[6].Failed = []string{api.UseFiles, api.UseLogs, api.UseRedis, api.UseTemporary}, nil, nil, "from the agent"
		s[7].Last.OwnDisk, s[8].Last.Time, s[9].Last.Unseen = true, p.time.Add(-9*day), 1
		s[9].Last.Logs.Bytes, s[9].Last.Redis.Bytes, s[9].Last.Temporary.Bytes = 9*gb, 9*gb, 9*gb
		u.Others[0].AtLeast, u.Others[1].Time = true, time.Time{}
	}
	look("a lot is wrong", "Ａｔ ｌｅａｓｔ")
	was := p.usage
	for i, g := range []api.Growing{{By: []api.Grown{{Name: "a.example", More: gb, From: p.time, To: p.time}, {Name: api.UseBackups, More: gb}}, MoreBy: 1, Open: 1, Unsure: []string{"b.example"}}, {Files: true, By: []api.Grown{{Name: "a.example", More: 1}}, Unsure: []string{"b.example"}, MoreUnsure: 4}, {Steady: 3}, {Steady: 3, Unsure: []string{"b.example"}}, {Steady: 3, OpenOthers: []string{api.UseBackups}}} {
		g.Span, g.Pace, g.Room, g.Left = 24*time.Hour, gb, gb, 9*day
		p.usage = func(u *api.DiskUsage) { was(u); u.Disks[0].Growing = &g }
		look("it fills", []string{"ａｎｄ 1 ｏｔｈｅｒ.", "ａｎｄ 4 ｏｔｈｅｒｓ. (2–4)", "Ｎｏｔｈｉｎｇ ｔｈａｔ ｗａｓ ｃｏｕｎｔｅｄ", "Ｎｏｎｅ ｏｆ ｔｈｅ ｓｉｔｅｓ ｔｈａｔ", "Ｎｏｎｅ ｏｆ ｔｈｅ ｓｉｔｅｓ ｈａｓ"}[i])
	}
	p.usage = was
	p.status.Disks[0].Files, p.status.Disks[0].FreeFiles = 99, 1
	p.usage = func(u *api.DiskUsage) {
		u.Sites[0].Failed, u.Others[0].Time, u.Others = "from the agent", p.time.Add(-40*time.Hour), u.Others[:1]
		u.UnknownDisks, u.Disks[0].Holds = []string{"/x"}, []string{api.UseBackups, api.UseMariaDB, api.UseFiles}
	}
	look("full of files", "Ｐｅｒｈａｐｓ ａｌｓｏ ｈｅｒｅ")
	p.silent[api.OpServerStatus] = true
	look("not how full they are", "Ｈｏｗ ｆｕｌｌ ｉｔ ｉｓ ｒｉｇｈｔ ｎｏｗ")
	p.silent = map[string]bool{api.OpDiskUsage: true}
	look("not what is on them", "Ｗｈａｔ ｉｓ ｏｎ ｉｔ ｉｓ ｎｏｔ ｋｎｏｗｎ.")
	p.silent[api.OpServerStatus] = true
	if page := p.get("/server/disk"); page.StatusCode != 200 || strings.Contains(page.body, "room-title") || !strings.Contains(page.text(), "how full the disks are right now") {
		t.Errorf("nothing is known: %s", page.text())
	}
}
