package web

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const gb = 1 << 30

// diskUsage is what the agent says: every site has 2 GB of files and 1 GB in a database. usage changes that.
func (p *serverPanel) diskUsage(req json.RawMessage) (api.DiskUsage, error) {
	var query api.DiskUsageQuery
	if err := json.Unmarshal(req, &query); err != nil {
		return api.DiskUsage{}, err
	}
	all := api.DiskUsage{Looked: p.time.Add(-5 * time.Minute), Disks: []api.DiskUse{{Disk: api.Disk{Path: "/", Used: 7 * gb, Total: 100 * gb, Free: 93 * gb}, Holds: append(slices.Clone(everyPart), api.UseBackups, api.UseMariaDB)}},
		Others: []api.OtherUse{{Name: api.UseBackups, Time: p.time, Amount: api.Amount{Bytes: 9 * gb, Files: 100}}, {Name: api.UseMariaDB, Time: p.time, Amount: api.Amount{Bytes: 1 * gb, Files: 10}}}}
	sites, err := p.Store.Sites(p.t.Context())
	name, _ := ident.ParseDBName("shop")
	for _, site := range sites {
		all.Sites = append(all.Sites, api.SiteUse{Domain: site.Spec.Domain, Last: &api.SiteCount{Time: p.time.Add(-2 * time.Hour), Files: api.Amount{Bytes: 2 * gb, Files: 1000},
			Databases: []api.DatabaseUse{{Name: name, Amount: api.Amount{Bytes: 1 * gb, Files: 5}}}}})
	}
	if p.usage != nil {
		p.usage(&all)
	}
	if query.Site != nil {
		all = api.DiskUsage{Sites: slices.DeleteFunc(all.Sites, func(use api.SiteUse) bool { return use.Domain != *query.Site })}
	}
	return all, err
}

func (p *serverPanel) lookUp(name string) ident.Domain {
	d, err := ident.ParseDomain(name)
	if err != nil {
		p.t.Fatal(err)
	}
	return d
}

// What stops on a full disk depends on what is on it. A disk with everything has the words that it always had.
func TestAFullDiskSaysWhatStops(t *testing.T) {
	const room, shorter = " Delete what is not needed, or get a larger one.", " The page Backups has the command that keeps backups for a shorter time, which makes room at once."
	all := append(slices.Clone(everyPart), api.UseBackups, api.UseMariaDB)
	for name, tt := range map[string]struct {
		holds       []string
		short, text string // the bar on both pages, and the report
	}{
		"everything":        {all, "Once the disk is full, databases stop, uploads fail and backups on this server stop.", "Once it is full, databases stop and uploads fail, and backups on this server stop a little before that." + room + shorter},
		"only backups":      {[]string{api.UseBackups}, "Once the disk is full, backups on this server stop.", "Once the disk is full, backups on this server stop." + room + shorter},
		"files and MariaDB": {[]string{api.UseFiles, api.UseMariaDB}, "Once the disk is full, databases stop and uploads fail.", "Once the disk is full, databases stop and uploads fail." + room},
		"nothing known":     {nil, "Once the disk is full, nothing can be written to it any more.", "Once the disk is full, nothing can be written to it any more." + room},
	} {
		p := newServerPanel(t)
		p.status.Disks[0].Percent = 96
		p.usage = func(u *api.DiskUsage) { u.Disks[0].Holds = tt.holds }
		r := p.serverReport()
		if len(r.Problems) != 1 || !strings.HasPrefix(r.Problems[0].Text, tt.text) || !strings.Contains(tt.text, "The page Backups") && strings.Contains(r.Problems[0].Text, "The page Backups") {
			t.Errorf("%s: %+v", name, r.Problems)
		}
		for _, path := range []string{"/", "/server"} {
			wantText(t, name+", "+path, p.get(path), "The disk with / is 96% full. "+tt.short)
		}
	}
	p := newServerPanel(t)
	p.status.Disks[0].Percent, p.silent[api.OpDiskUsage] = 96, true
	const unknown = "Once the disk is full, nothing can be written to it any more. Databases, uploads and backups that are on it stop."
	if wantText(t, "no answer", p.get("/"), unknown); p.serverReport().Problems[0].Text != unknown+room {
		t.Errorf("no answer: %+v", p.serverReport().Problems)
	}
}

func TestAFullDiskNamesTheLargest(t *testing.T) {
	p := newServerPanel(t)
	for _, name := range []string{"a.example", "b.example", "c.example", "d.example"} {
		p.activeSite(name)
	}
	disk := &p.status.Disks[0]
	*disk = api.Disk{Path: "/", Used: 90 * gb, Free: 10 * gb, Total: 100 * gb, Percent: 90, Files: 10, FreeFiles: 90}
	p.usage = func(u *api.DiskUsage) {
		u.Sites[0].Last.Unseen, u.Sites[1].Failed, u.Sites[2].Last, u.Others[0].AtLeast = 1, "closed", nil, true
		u.Sites[1].Last.Time = p.time.Add(-40 * time.Hour)
		u.Sites[1].Last.Files.Bytes++ // so the order is certain
	}
	text := func() string {
		p.wantSameReport(p.get("/"))
		return p.serverReport().Problems[0].Text
	}
	const want = "The largest there that the panel has counted: the backups on this server (at least 9.0 GB), b.example (at least 3.0 GB), a.example (at least 3.0 GB). These numbers are from 21 Dec 2026, 18:01 UTC or later. Most of what is used is in nothing that was counted."
	if got := text(); !strings.HasSuffix(got, want) {
		t.Errorf("%s", got)
	}
	disk.Used = 24 * gb
	if got := text(); strings.Contains(got, "in nothing that was counted") {
		t.Errorf("half of it was counted: %s", got)
	}
	// It is full of files, so the sizes say nothing.
	disk.Files, disk.FreeFiles = 90, 10
	if got := text(); !strings.HasSuffix(got, "counted: d.example (1,005 files), b.example (at least 1,005 files), a.example (at least 1,005 files). These numbers are from 21 Dec 2026, 18:01 UTC or later.") && !strings.Contains(got, "a.example (at least 1,005 files), b.example (at least 1,005 files), d.example (1,005 files)") {
		t.Errorf("%s", got)
	}
	p.usage = func(u *api.DiskUsage) { u.Sites, u.Others = nil, nil }
	if got := text(); strings.Contains(got, "largest") || !strings.HasSuffix(got, " What takes the most there is not known yet: the panel is still counting.") {
		t.Errorf("without any number: %s", got)
	}
	p.usage = func(u *api.DiskUsage) { u.Disks[0].Holds = []string{} }
	if got := text(); strings.Contains(got, "largest") || strings.Contains(got, "counting") {
		t.Errorf("nothing of that is there: %s", got)
	}
}

func TestADiskThatFills(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	from := p.time.Add(-3 * time.Hour)
	for _, tt := range []struct {
		g     api.Growing
		level string
		want  []string
		not   string
	}{
		{api.Growing{Span: 2 * time.Hour, Pace: 2 * gb, Room: 93 * gb, Left: 9*time.Hour + 20*time.Minute, By: []api.Grown{{Name: "a.example", More: 5 * gb, From: from, To: p.time}, {Name: api.UseBackups, More: gb, From: from, To: p.time}}}, "warning",
			[]string{"The disk with / will be full in about 9 hours. Make room before that, or get a larger disk: the page Disk space says what takes the most, and how to make room.", "It grows by about 2.0 GB every 2 hours. This has grown: a.example by 5.0 GB from 23 Dec, 07:01 to 23 Dec, 10:01 UTC; the backups on this server by 1.0 GB from", "If nobody knows why a site grows, disable it"}, "not known"},
		{api.Growing{Span: 20 * time.Minute, Pace: 2 * gb, Room: 93 * gb, Left: 38 * time.Minute, Open: 3}, "danger",
			[]string{"will be full in about 40 minutes", "every 20 minutes. It is not known yet how much 3 sites grew: that is being counted, which usually takes some hours."}, "disable"},
		{api.Growing{Span: 24 * time.Hour, Pace: 2 * gb, Room: 93 * gb, Left: 9 * day, By: []api.Grown{{Name: "a.example", More: gb, From: from, To: p.time}}, MoreBy: 1, Open: 1, OpenOthers: []string{api.UseBackups, api.UseMariaDB}, Unsure: []string{"b.example", "c.example", "d.example"}, MoreUnsure: 4}, "warning",
			[]string{"will be full in about 9 days", "every day. This", "UTC and 1 other. It is not known yet how much 1 site, the backups on this server and MariaDB itself grew:", "nobody can tell for: b.example, c.example, d.example and 4 others. Once the disk is full, databases stop, uploads fail and backups on this server stop. If nobody knows why"}, "fullest"},
		{api.Growing{Span: 24 * time.Hour, Pace: gb, Room: 80 * gb, Left: 13 * day, Steady: 1}, "warning",
			[]string{"every day. None of the sites has grown much: look at Everything else on the page Disk space. At the fullest moment of the last day, only 80.0 GB were left, and the time is counted from that."}, "disable"},
		{api.Growing{Span: 24 * time.Hour, Pace: gb, Room: 85 * gb, Left: 13 * day, Steady: 1, OpenOthers: []string{api.UseBackups}, Unsure: []string{"b.example", api.UseMariaDB}}, "warning",
			[]string{"every day. None of the sites that could be counted has grown much. It is not known yet how much the backups on this server grew:", "nobody can tell for: b.example and MariaDB itself."}, "fullest"},
		{api.Growing{Span: 2 * time.Hour, Pace: gb, Room: 93 * gb, Left: 20 * time.Hour, By: []api.Grown{{Name: api.UseBackups, More: 9 * gb, From: from, To: p.time}}}, "warning", []string{"This has grown: the backups on this server by 9.0 GB"}, "disable"},
		{api.Growing{Files: true, Span: 24 * time.Hour, Pace: 5000, Room: 79_000, Left: 15 * day}, "warning", []string{"no room for another file in about 15 days"}, "fullest"},
		{api.Growing{Files: true, Span: 24 * time.Hour, Pace: 5000, Room: 50_000, Left: 20 * time.Hour, By: []api.Grown{{Name: "a.example", More: 15000, From: from, To: p.time}}, Unsure: []string{"a.example"}}, "warning",
			[]string{"no room for another file in about 20 hours", "about 5,000 files every day", "a.example by 15,000 files", "only room for 50,000 files was left, and the time", "nobody can tell for: a.example."}, " GB"},
	} {
		p.usage = func(u *api.DiskUsage) {
			u.Disks[0].Growing, u.Disks[0].Files, u.Disks[0].FreeFiles = &tt.g, 10, 80_000
		}
		p.wantSameReport(p.get("/"))
		r := p.serverReport()
		if len(r.Problems) != 1 || r.Problems[0].Key != "disk-growing" || r.Problems[0].Level != tt.level || !slices.Equal(r.Problems[0].Names, []string{"/"}) {
			t.Fatalf("%+v", r.Problems)
		}
		text := r.Problems[0].Title + ". " + r.Problems[0].Text
		if page := p.get("/server/disk"); !page.hasText(r.Problems[0].Title) || !page.hasText(r.Problems[0].Text) {
			t.Errorf("the page does not say %q: %s", text, page.text())
		}
		for _, want := range tt.want {
			if !strings.Contains(text, want) {
				t.Errorf("%q is missing in %q", want, text)
			}
		}
		if strings.Contains(text, tt.not) || strings.Contains(text, "in no site") {
			t.Errorf("%q in %q", tt.not, text)
		}
	}
	// The user of a site learns nothing about the server or about others from it.
	full := newFullSitePanel(t)
	full.usage = p.usage
	if own := full.siteReport(full.site.Spec.Domain, true); len(own.Problems)+len(own.Unknown) != 0 {
		t.Errorf("the user of the site reads %+v, %+v", own.Problems, own.Unknown)
	}
}

// What a warning says about a disk that holds only a part of what is counted.
func TestAWarningIsAboutItsDisk(t *testing.T) {
	const (
		page, other     = "the page Disk space says what takes the most", "look at Everything else on the page Disk space."
		databases       = "Once the disk is full, databases stop."
		nothing, noSite = "Nothing that the panel counts there has grown much: " + other, "None of the sites"
	)
	backups := []string{api.UseBackups}
	grown := []api.Grown{{Name: api.UseBackups, More: gb}}
	for name, tt := range map[string]struct {
		holds     []string
		g         api.Growing
		want, not []string
	}{
		"only the backups":                 {backups, api.Growing{}, []string{page, nothing, "Once the disk is full, backups on this server stop."}, []string{noSite, "databases", "uploads"}},
		"only the backups, which grow":     {backups, api.Growing{By: grown}, []string{"This has grown: the backups on this server by 1.0 GB"}, []string{noSite, "grown much", "disable"}},
		"only the backups, not yet known":  {backups, api.Growing{OpenOthers: backups}, []string{"It is not known yet how much the backups on this server grew"}, []string{"site", "grown much"}},
		"only the backups, which failed":   {backups, api.Growing{Unsure: backups}, []string{"nobody can tell for: the backups on this server."}, []string{noSite, "grown much", "not known yet"}},
		"only MariaDB":                     {[]string{api.UseDatabases, api.UseMariaDB}, api.Growing{Steady: 2}, []string{noSite + " has grown much: " + other, databases}, []string{"uploads", "backups"}},
		"only MariaDB, and no databases":   {[]string{api.UseDatabases, api.UseMariaDB}, api.Growing{}, []string{nothing, databases}, []string{noSite}},
		"MariaDB is not known yet":         {[]string{api.UseDatabases, api.UseMariaDB}, api.Growing{Steady: 2, OpenOthers: []string{api.UseMariaDB}}, []string{noSite + " has grown much. It is not known yet how much MariaDB itself grew"}, []string{other}},
		"only temporary files":             {[]string{api.UseTemporary}, api.Growing{Steady: 1}, []string{noSite, "Once the disk is full, uploads fail."}, []string{"databases", "backups"}},
		"only the logs":                    {[]string{api.UseLogs}, api.Growing{Steady: 1}, []string{noSite, "Once the disk is full, nothing can be written to it any more."}, []string{"databases", "uploads"}},
		"some sites are not known yet":     {everyPart, api.Growing{Steady: 1, Open: 2}, []string{"It is not known yet how much 2 sites grew"}, []string{"grown much"}},
		"the system, and nothing to count": {[]string{}, api.Growing{}, []string{"The panel counts nothing that is on this one, so look on the server what takes the most.", "nothing can be written to it any more."}, []string{page, "Everything else", "grown much", "site", "databases"}},
	} {
		tt.g.Span, tt.g.Pace, tt.g.Room = 24*time.Hour, gb, 20*gb
		text := texts.InEnglish(growthText(&tt.g, api.DiskUse{Disk: api.Disk{Free: 20 * gb}, Holds: tt.holds}))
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
	}
	// Two disks fill at the same time, and each says its own.
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.usage = func(u *api.DiskUsage) {
		u.Disks[0].Growing = &api.Growing{Span: 24 * time.Hour, Pace: gb, Room: 93 * gb, Left: 9 * day, By: []api.Grown{{Name: "a.example", More: gb}}}
		u.Disks = append(u.Disks, api.DiskUse{Disk: api.Disk{Path: "/var/backups", Free: 5 * gb}, Holds: backups, Growing: &api.Growing{Span: 2 * time.Hour, Pace: gb, Room: 5 * gb, Left: 10 * time.Hour, By: grown}})
	}
	if all := p.serverReport().Problems; len(all) != 2 || !strings.Contains(all[0].Text, "a.example") || strings.Contains(all[0].Text, "the backups on this server by") || !strings.Contains(all[1].Text, "the backups on this server by") || strings.Contains(all[1].Text, "a.example") || strings.Contains(all[1].Text, "disable") {
		t.Errorf("%+v", all)
	}
}

// A mail has only the beginning of a text, and nothing that a site has chosen may push out who has grown.
func TestTheMailNamesWhoHasGrown(t *testing.T) {
	const inMail = 1000 // mostText in internal/notify
	g := &api.Growing{Span: 24 * time.Hour, Pace: 1 << 40, Room: 1 << 40, Left: time.Hour}
	for i := range mostNamed {
		name := strings.Repeat("a", 60) + "." + strings.Repeat("b", api.MaxSiteDomain-63) + "." + string(rune('x'+i))
		g.By = append(g.By, api.Grown{Name: name[:min(len(name), api.MaxSiteDomain)], More: 1 << 40, From: time.Now(), To: time.Now()})
	}
	text := texts.InEnglish(growthText(g, api.DiskUse{Disk: api.Disk{Free: 1 << 50}, Holds: everyPart}))
	for _, one := range g.By[:2] {
		if at := strings.Index(text, one.Name); at < 0 || at+len(one.Name) > inMail {
			t.Errorf("%s is at %d", one.Name, at)
		}
	}
	if at := strings.Index(text, g.By[2].Name); at < 0 || at+len(g.By[2].Name) > inMail {
		t.Errorf("the third one is at %d", at)
	}
	if !notify.Becomes("disk-growing", "disk-full") {
		t.Error("a disk that is full by now would be told as solved")
	}
}

func TestWhatIsNotKnownAboutGrowth(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *serverPanel, u *api.DiskUsage)
		want   string
	}{
		"never looked":         {func(_ *serverPanel, u *api.DiskUsage) { u.Looked = time.Time{} }, "whether a disk will be full soon"},
		"not looked for hours": {func(p *serverPanel, u *api.DiskUsage) { u.Looked = p.time.Add(-2 * time.Hour) }, "whether a disk will be full soon"},
		"a disk without one":   {func(_ *serverPanel, u *api.DiskUsage) { u.Disks = nil }, "whether the disk with / will be full soon"},
		"looked just now":      {func(*serverPanel, *api.DiskUsage) {}, ""},
	} {
		p := newServerPanel(t)
		p.usage = func(u *api.DiskUsage) { tt.change(p, u) }
		p.wantSameReport(p.get("/"))
		r := p.serverReport()
		if r.CanHave("disk-growing", "") != (tt.want != "") || tt.want != "" && (len(r.Unknown) != 1 || r.Unknown[0].What != tt.want) || len(r.Problems) > 0 {
			t.Errorf("%s: %+v", name, r)
		}
	}
	p := newServerPanel(t)
	for _, change := range []func(){func() { p.silent[api.OpDiskUsage] = true }, func() { p.silent, p.status.UnknownDisks = map[string]bool{}, []string{"/srv"} }, func() { p.status.UnknownDisks, p.status.Disks = nil, nil }} {
		if change(); !p.serverReport().CanHave("disk-growing", "") {
			t.Errorf("a disk that fills would be taken for solved: %+v", p.serverReport().Unknown)
		}
	}
}

func TestInAbout(t *testing.T) {
	for want, left := range map[string]time.Duration{"10 minutes": 0, "40 minutes": 38 * time.Minute, "2 hours": 100 * time.Minute, "47 hours": 47 * time.Hour, "2 days": 50 * time.Hour, "13 days": 14*day - time.Minute} {
		if got := texts.InEnglish(inAbout(left)); got != want {
			t.Errorf("%s: %q, want %q", left, got, want)
		}
	}
}

func TestWhatIsNotKnownAboutTheSites(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *serverPanel, u *api.DiskUsage)
		said   bool
		known  bool // what the site takes
		list   string
	}{
		"all is well":     {func(*serverPanel, *api.DiskUsage) {}, false, true, "Disk: 3.0 GB"},
		"a new site":      {func(_ *serverPanel, u *api.DiskUsage) { u.Sites[0].Last = nil }, false, false, "Disk: not counted yet"},
		"never for a day": {func(_ *serverPanel, u *api.DiskUsage) { u.Sites[0].Last, u.Sites[0].Overdue = nil, true }, true, false, "Disk: not counted yet"},
		"never worked": {func(_ *serverPanel, u *api.DiskUsage) {
			u.Sites[0].Last, u.Sites[0].Failed, u.Sites[0].Overdue = nil, "/secret: no", true
		}, true, false, "Disk: not known"},
		"failed once":       {func(_ *serverPanel, u *api.DiskUsage) { u.Sites[0].Failed = "/secret: no" }, false, true, "Disk: at least 3.0 GB"},
		"overdue":           {func(_ *serverPanel, u *api.DiskUsage) { u.Sites[0].Overdue = true }, true, true, "Disk: 3.0 GB on 23 Dec 2026"},
		"older than a week": {func(p *serverPanel, u *api.DiskUsage) { u.Sites[0].Last.Time = u.Looked.Add(-8 * day) }, false, true, "Disk: 3.0 GB on 15 Dec 2026"},
		"a site of nobody": {func(p *serverPanel, u *api.DiskUsage) {
			u.Sites = append(u.Sites, api.SiteUse{Domain: p.lookUp("b.example"), Overdue: true})
		}, false, true, "Disk: 3.0 GB"},
		"unknown to an agent": {func(_ *serverPanel, u *api.DiskUsage) { u.Sites = nil }, false, false, "Disk: not known"},
	} {
		p := newServerPanel(t)
		site := p.activeSite("a.example")
		p.usage = func(u *api.DiskUsage) { tt.change(p, u) }
		p.wantSameReport(p.get("/"))
		wantText(t, name, p.get("/sites"), tt.list)
		r := p.serverReport()
		about := func(m status.Missing) bool { return m.Site == "a.example" && m.What == "how much disk a.example takes" }
		if got := slices.ContainsFunc(r.Unknown, about); got != tt.said || len(r.Unknown) > 1 || len(r.Problems) > 0 {
			t.Errorf("%s: %+v, %+v", name, r.Unknown, r.Problems)
		}
		for _, one := range r.Unknown {
			if strings.Contains(one.Reason, "/secret") {
				t.Errorf("%s: %q", name, one.Reason)
			}
		}
		if (r.Sites[0].Disk != nil) != tt.known {
			t.Errorf("%s: %+v", name, r.Sites[0].Disk)
		}
		// What is wrong with the site itself is said in another place.
		p.broken[site.Spec.Domain.String()] = "gone"
		if r := p.serverReport(); slices.ContainsFunc(r.Unknown, about) {
			t.Errorf("%s: a site that is gone was not counted: %+v", name, r.Unknown)
		}
	}
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.silent[api.OpDiskUsage] = true
	wantText(t, "without an answer", p.get("/sites"), "Disk: not known")
}

func TestGroupedDigits(t *testing.T) {
	for want, n := range map[string]any{"0": 0, "999": 999, "1,000": int64(1000), "1,240,518": uint64(1240518), "-100": -100, "-1,000": -1000} {
		if got := groupedDigits(n); got != want {
			t.Errorf("%v: %q, want %q", n, got, want)
		}
	}
}

func TestThePageAboutTheDisk(t *testing.T) {
	p := newServerPanel(t)
	small, large, fresh := p.activeSite("a.example"), p.activeSite("b.example"), p.activeSite("c.example")
	p.status.Disks = []api.Disk{{Path: "/", Used: 60 * gb, Total: 100 * gb, Free: 35 * gb, Files: 1000, FreeFiles: 9000}, {Path: "/var/backups", Used: 5 * gb, Total: 100 * gb, Free: 95 * gb}, {Path: "/new", Used: gb, Total: 2 * gb, Free: gb}}
	p.usage = func(u *api.DiskUsage) {
		u.Disks[0].Used = 50 * gb // of the last look
		u.Disks = append(u.Disks, api.DiskUse{Disk: api.Disk{Path: "/var/backups"}, Holds: []string{}})
		u.Sites[1].Last.Logs, u.Sites[1].Last.Unseen, u.Sites[1].Last.Unknown = api.Amount{Bytes: 5 * gb, Files: 3}, 4, []string{api.UseDatabases}
		u.Sites[2].Last = nil
	}
	page := p.get("/server/disk")
	wantText(t, "the page", page, "60.0 of 100.0 GB used, 35.0 GB left b.example At least 8.0 GB , logs 5.0 GB, files 2.0 GB, databases 1.0 GB , counted 23 Dec 2026, 08:01 UTC 4 directories or files could not be looked at",
		"Not counted as a whole: databases.", "c.example Not counted yet Backups on this server 9.0 GB , counted 23 Dec 2026, 10:01 UTC MariaDB itself 1.0 GB , without the databases of the sites , counted",
		"Everything else At most 39.0 GB , the system, its programs, logs and temporary files, and what was not counted", "Disk /var/backups 5.0 of 100.0 GB used, 95.0 GB left Everything else 5.0 GB , the system, its programs, logs and temporary files Disk /new 1.0 of 2.0 GB used, 1.0 GB left What is on it is not known yet. The panel looks every ten minutes.", "Making room")
	text := page.text()
	if a, b, c := strings.Index(text, "a.example"), strings.Index(text, "b.example"), strings.Index(text, "c.example"); b > a || a > c {
		t.Errorf("the largest is not the first: %s", text)
	}
	if strings.Contains(page.body, "alert") || strings.Contains(text, " files ,") { // /new is not looked at yet
		t.Errorf("an alert although all is well: %s", text)
	}
	list := p.get("/sites")
	wantText(t, "the list", list, "Disk space", "Disk: 3.0 GB", "Disk: at least 8.0 GB", "Disk: not counted yet")
	if !strings.Contains(list.body, `href="/server/disk"`) || !strings.Contains(p.get("/").body, `href="/server/disk"`) || !strings.Contains(p.get("/server").body, `href="/server/disk"`) {
		t.Error("nothing leads to the page")
	}
	p.wantRow(small, "Disk space", "3.0 GB, counted on")
	p.wantRow(large, "Disk space", "At least 8.0 GB, counted on") // the page says what is missing
	p.wantRow(fresh, "Disk space", "Not counted yet.")

	p.silent[api.OpDiskUsage] = true
	wantText(t, "without an answer", p.get("/server/disk"), "what is on the disks. ", "Disk / 60.0 of 100.0 GB used, 35.0 GB left What is on it is not known. Disk")
	p.wantRow(small, "Disk space", "So it is not known how much the site takes.")
	p.silent = map[string]bool{api.OpServerStatus: true}
	wantText(t, "without how full they are", p.get("/server/disk"), "how full the disks are right now. ", "50.0 of 100.0 GB used, 93.0 GB left at 23 Dec 2026, 09:56 UTC . How full it is right now is not known.")
}

// Whatever is not known on a disk is said on that disk, and the rest is never a number that looks exact then.
func TestWhatIsNotKnownOnADisk(t *testing.T) {
	const exact, vague = "Everything else 47.0 GB", "Everything else At most 47.0 GB"
	separate := func(s *api.ServerStatus) {
		s.Disks = append(s.Disks, api.Disk{Path: "/db", Used: 30 * gb, Total: 40 * gb, Free: 10 * gb})
	}
	onTheirOwn := func(u *api.DiskUsage) {
		u.Disks[0].Holds = []string{api.UseFiles, api.UseLogs, api.UseRedis, api.UseTemporary, api.UseBackups}
		u.Disks = append(u.Disks, api.DiskUse{Disk: api.Disk{Path: "/db"}, Holds: []string{api.UseDatabases, api.UseMariaDB}})
	}
	for name, tt := range map[string]struct {
		status func(s *api.ServerStatus)
		usage  func(u *api.DiskUsage)
		want   []string
		not    string
	}{
		"all is known":           {want: []string{exact}, not: "At most"},
		"a disk that is silent":  {status: func(s *api.ServerStatus) { s.UnknownDisks = []string{"/srv"} }, want: []string{exact, "Disk /srv Not known It does not answer as it should."}, not: "At most"},
		"none answers":           {status: func(s *api.ServerStatus) { s.Disks = nil }, want: []string{"how full the disks are right now. ", "7.0 of 100.0 GB used, 93.0 GB left at"}, not: exact},
		"a failed count":         {usage: func(u *api.DiskUsage) { u.Sites[0].Failed, u.Sites[0].Tried = "no memory", u.Looked }, want: []string{vague, "At least 3.0 GB", "The count at 23 Dec 2026, 09:56 UTC did not succeed: no memory."}, not: exact},
		"one that was ended":     {usage: func(u *api.DiskUsage) { u.Sites[0].Last.Late = true }, want: []string{vague, "At least 3.0 GB", "took too long"}, not: exact},
		"an old count":           {usage: func(u *api.DiskUsage) { u.Sites[0].Overdue = true }, want: []string{vague, "It was not counted for longer than it should be."}, not: exact},
		"older than a week":      {usage: func(u *api.DiskUsage) { u.Sites[0].Last.Time = u.Looked.Add(-8 * day) }, want: []string{vague, "more than a week old"}, not: exact},
		"a new site":             {usage: func(u *api.DiskUsage) { u.Sites[0].Last = nil }, want: []string{"Everything else At most 50.0 GB"}, not: exact},
		"the backups":            {usage: func(u *api.DiskUsage) { u.Others[0] = api.OtherUse{Name: api.UseBackups} }, want: []string{"Everything else At most 56.0 GB", "Backups on this server Not known It could not be counted. The reason is in the log of the agent."}, not: exact},
		"none of the others yet": {usage: func(u *api.DiskUsage) { u.Others = nil }, want: []string{"Backups on this server Not counted yet", "MariaDB itself Not counted yet , without", "Everything else At most 57.0 GB"}, not: exact},
		"one of them not yet":    {usage: func(u *api.DiskUsage) { u.Others = u.Others[1:] }, want: []string{"Backups on this server Not counted yet", "1.0 GB", "Everything else At most 56.0 GB"}, not: exact},
		"silent at the last look, and none answers now": {status: func(s *api.ServerStatus) { s.Disks = nil }, usage: func(u *api.DiskUsage) { u.UnknownDisks = []string{"/srv"} },
			want: []string{"Disk /srv Not known It does not answer as it should."}, not: exact},
		"a part of the databases": {usage: func(u *api.DiskUsage) {
			u.Sites[0].Last.Unknown = []string{api.UseDatabases, api.UseLogs}
		}, want: []string{vague, "At least 3.0 GB , files 2.0 GB, databases 1.0 GB , counted 23 Dec 2026, 08:01 UTC Not counted as a whole: databases. Not known: logs."}, not: exact},
		"backups cut off": {usage: func(u *api.DiskUsage) { u.Others[0].AtLeast = true }, want: []string{vague, "At least 9.0 GB", "too much to count"}, not: exact},
		"old backups":     {usage: func(u *api.DiskUsage) { u.Others[0].Time = u.Looked.Add(-31 * time.Hour) }, want: []string{vague, "Backups on this server 9.0 GB , counted 22 Dec 2026, 02:56 UTC It was not counted for longer than it should be."}, not: exact},
		// The disk of the system, if everything has disks of its own: that is known, and has nothing to do with a failed count.
		"nothing that is counted": {status: func(s *api.ServerStatus) {
			s.Disks = append(s.Disks, api.Disk{Path: "/boot", Used: gb, Total: 2 * gb, Free: gb})
		},
			usage: func(u *api.DiskUsage) {
				u.Disks, u.Sites[0].Failed = append(u.Disks, api.DiskUse{Disk: api.Disk{Path: "/boot"}}), "no"
			}, want: []string{"Disk /boot 1.0 of 2.0 GB used, 1.0 GB left Everything else 1.0 GB"}, not: "Disk /boot 1.0 of 2.0 GB used, 1.0 GB left What"},
		"a failed count and only backups": {status: separate, usage: func(u *api.DiskUsage) {
			u.Disks[0].Holds, u.Sites[0].Failed = everyPart, "no"
			u.Disks = append(u.Disks, api.DiskUse{Disk: api.Disk{Path: "/db"}, Holds: []string{api.UseBackups}})
		}, want: []string{"Everything else 21.0 GB"}, not: "At least 0 B"},
		"deleted since": {status: func(s *api.ServerStatus) { s.Disks[0].Used = gb }, want: []string{"Everything else 0 B"}, not: exact},
		// With a disk of its own for MariaDB, what is not known about it is on that one alone, and the other way round.
		"databases that are not known": {status: separate, usage: func(u *api.DiskUsage) {
			onTheirOwn(u)
			u.Sites[0].Last.Databases, u.Sites[0].Last.Unknown = nil, []string{api.UseDatabases}
		}, want: []string{"a.example 2.0 GB , files 2.0 GB", "a.example At least 0 B , counted 23 Dec 2026, 08:01 UTC Not known: databases.", "Everything else 49.0 GB", "At least 0 B", "Everything else At most 29.0 GB"}, not: "At least 2.0 GB"},
		"a new site, on both disks": {status: separate, usage: func(u *api.DiskUsage) { onTheirOwn(u); u.Sites[0].Last = nil },
			want: []string{"a.example Not counted yet Backups on this server", "Everything else At most 51.0 GB", "a.example Not counted yet MariaDB itself", "Everything else At most 29.0 GB"}, not: "Everything else 29.0 GB"},
		"a new site, and only backups here": {status: separate, usage: func(u *api.DiskUsage) {
			u.Disks[0].Holds, u.Sites[0].Last = everyPart, nil
			u.Disks = append(u.Disks, api.DiskUse{Disk: api.Disk{Path: "/db"}, Holds: []string{api.UseBackups}})
		}, want: []string{"Everything else 21.0 GB"}, not: "a.example Not counted yet Backups"},
		"no databases a week ago": {status: separate, usage: func(u *api.DiskUsage) {
			onTheirOwn(u)
			u.Sites[0].Last.Databases, u.Sites[0].Last.Time = nil, u.Looked.Add(-8*day)
		}, want: []string{"a.example 0 B , counted 15 Dec 2026, 09:56 UTC This number is more than a week old. Large sites are counted seldom.", "Everything else At most 29.0 GB"}, not: "Everything else 29.0 GB"},
		"no databases, and overdue": {status: separate, usage: func(u *api.DiskUsage) {
			onTheirOwn(u)
			u.Sites[0].Last.Databases, u.Sites[0].Overdue = nil, true
		}, want: []string{"a.example 0 B , counted 23 Dec 2026, 08:01 UTC It was not counted for longer than it should be.", "Everything else At most 29.0 GB"}, not: "Everything else 29.0 GB"},
		"no databases": {status: separate, usage: func(u *api.DiskUsage) { onTheirOwn(u); u.Sites[0].Last.Databases = nil },
			want: []string{"Disk /db 30.0 of 40.0 GB used, 10.0 GB left MariaDB itself", "Everything else 29.0 GB"}, not: "At most"},
		"a part that was silent, and answers now": {usage: func(u *api.DiskUsage) {
			u.Disks[0].Holds, u.UnknownDisks = []string{api.UseFiles, api.UseLogs, api.UseRedis, api.UseTemporary, api.UseBackups}, []string{"/var/lib/mysql"}
		}, want: []string{"Perhaps also here A disk did not answer when the panel last looked, so it is not known whether this is here: databases and MariaDB itself. The panel looks every ten minutes.", "Everything else At most 49.0 GB"}, not: exact},
		"a part that is still silent": {status: func(s *api.ServerStatus) { s.UnknownDisks = []string{"/var/lib/mysql"} }, usage: func(u *api.DiskUsage) {
			u.Disks[0].Holds, u.UnknownDisks = []string{api.UseFiles, api.UseLogs, api.UseRedis, api.UseTemporary, api.UseBackups}, []string{"/var/lib/mysql"}
		}, want: []string{"Everything else 49.0 GB", "Disk /var/lib/mysql Not known"}, not: "At most"},
		"a disk for the site": {usage: func(u *api.DiskUsage) { u.Sites[0].Last.OwnDisk = true },
			want: []string{"a.example 1.0 GB , databases 1.0 GB , counted 23 Dec 2026, 08:01 UTC Its directory is on a disk of its own, so its files are not counted here. The panel does not look at how full that disk is.", "Everything else 49.0 GB"}, not: "At most"},
		"a disk for the site, which has nothing else": {usage: func(u *api.DiskUsage) { u.Sites[0].Last.OwnDisk, u.Sites[0].Last.Databases = true, nil },
			want: []string{"a.example 0 B , counted 23 Dec 2026, 08:01 UTC Its directory is on a disk of its own", "Everything else 50.0 GB"}, not: "At most"},
		"files that are not known": {status: separate, usage: func(u *api.DiskUsage) { onTheirOwn(u); u.Sites[0].Last.Unseen = 1 },
			want: []string{"a.example At least 2.0 GB , files 2.0 GB , counted 23 Dec 2026, 08:01 UTC 1 directory or file could not be looked at", "a.example 1.0 GB , databases 1.0 GB", "Everything else At most 49.0 GB", "Everything else 28.0 GB"}, not: "At least 1.0 GB"},
	} {
		p := newServerPanel(t)
		p.activeSite("a.example")
		p.status.Disks = []api.Disk{{Path: "/", Used: 60 * gb, Total: 100 * gb, Free: 40 * gb}}
		if tt.status != nil {
			tt.status(&p.status)
		}
		p.usage = tt.usage
		page := p.get("/server/disk")
		wantText(t, name, page, tt.want...)
		if strings.Contains(page.text(), tt.not) {
			t.Errorf("%s: %q in %s", name, tt.not, page.text())
		}
	}
}

// A disk without room for another file has those with the most files first.
func TestADiskFullOfFiles(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.activeSite("b.example")
	p.status.Disks = []api.Disk{{Path: "/", Used: 60 * gb, Total: 100 * gb, Free: 40 * gb, Files: 90, FreeFiles: 10}}
	p.usage = func(u *api.DiskUsage) { u.Sites[1].Last.Files = api.Amount{Bytes: 5, Files: 5_000_000} }
	text := p.get("/server/disk").text()
	if a, b := strings.Index(text, "a.example"), strings.Index(text, "b.example"); b > a || !strings.Contains(text, "90 of 100 files that are possible. The files are nearer to their limit than the space. b.example 5,000,005 files , 1.0 GB, databases 1.0 GB, files 5 B , counted") || !strings.Contains(text, "Backups on this server 100 files , 9.0 GB , counted") {
		t.Errorf("%s", text)
	}
}

// The overview promises a count only if there will be one.
func TestTheSizeOnTheOverview(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(u *api.DiskUsage)
		want   string
		not    string
	}{
		"counted":                {func(*api.DiskUsage) {}, "3.0 GB, counted on", "within some minutes"},
		"new":                    {func(u *api.DiskUsage) { u.Sites[0].Last = nil }, "Not counted yet. The server counts a new site within some minutes.", "Not known"},
		"failed":                 {func(u *api.DiskUsage) { u.Sites[0].Last, u.Sites[0].Failed = nil, "no memory" }, "Not known, because it could not be counted.", "within some minutes"},
		"not on the server":      {func(u *api.DiskUsage) { u.Sites = nil }, "Not known. The server does not have this site, or not yet.", "within some minutes"},
		"with a disk for itself": {func(u *api.DiskUsage) { u.Sites[0].Last.OwnDisk = true }, "3.0 GB, counted on", "disk of its own"},
	} {
		p := newServerPanel(t)
		site := p.activeSite("a.example")
		p.usage = tt.change
		if row := p.overviewRow(site, "Disk space"); !strings.Contains(row, tt.want) || strings.Contains(row, tt.not) {
			t.Errorf("%s: %s", name, row)
		}
	}
}
