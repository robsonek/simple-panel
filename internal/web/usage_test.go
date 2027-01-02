package web

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/status"
)

const gb = 1 << 30

// diskUsage is what the agent says: every site has 2 GB of files and 1 GB in a database. usage changes that.
func (p *serverPanel) diskUsage(req json.RawMessage) (api.DiskUsage, error) {
	var query api.DiskUsageQuery
	if err := json.Unmarshal(req, &query); err != nil {
		return api.DiskUsage{}, err
	}
	var all api.DiskUsage
	sites, err := p.Store.Sites(p.t.Context())
	for _, site := range sites {
		all.Uses = append(all.Uses, api.DiskUse{Name: site.Spec.Domain.String(), Time: p.time.Add(-2 * time.Hour), Parts: map[string]int64{api.UseFiles: 2 * gb, api.UseDatabases: 1 * gb, api.UseLogs: 0, api.UseRedis: 0}})
	}
	all.Uses = append(all.Uses, api.DiskUse{Name: api.UseMariaDB, Time: p.time, Parts: map[string]int64{api.UseMariaDB: 1 * gb}}, api.DiskUse{Name: api.UseBackups, Time: p.time, Parts: map[string]int64{api.UseBackups: 9 * gb}})
	if p.usage != nil {
		p.usage(&all)
	}
	if query.Measure {
		p.measured = append(p.measured, query)
	}
	if query.Site != nil {
		all.Uses = slices.DeleteFunc(all.Uses, func(u api.DiskUse) bool { return u.Name != query.Site.String() })
	}
	return all, err
}

func TestThePageAboutTheDisk(t *testing.T) {
	p := newServerPanel(t)
	small, large, fresh := p.activeSite("a.example"), p.activeSite("b.example"), p.activeSite("c.example")
	p.status.Disks = []api.Disk{{Path: "/", Used: 60 * gb, Total: 100 * gb, Free: 35 * gb, Files: 1000, FreeFiles: 9000}}
	wantText(t, "all is well", p.get("/server/disk"), "Disk / 60.0 of 100.0 GB used, 35.0 GB left What takes space Counted 23 Dec 2026, 10:01 UTC . a.example 3.0 GB , files 2.0 GB, MariaDB 1.0 GB , counted 23 Dec 2026, 08:01 UTC b.example",
		"Backups on this server 9.0 GB MariaDB itself 1.0 GB , without the databases of the sites Everything else 41.0 GB , the system, its programs, logs and temporary files Making room")
	p.usage = func(u *api.DiskUsage) {
		u.Uses[0].Days, u.Uses[0].Grown = 7, 1288490189
		u.Uses[1].Parts[api.UseLogs], u.Uses[1].AtLeast = 5*gb, true
		u.Uses[2] = api.DiskUse{Name: "c.example"}
		u.Uses = append(u.Uses, api.DiskUse{Name: "only-there.example", Failed: "no\n<b>memory"})
		u.Uses[3].Days, u.Uses[3].Grown = 1, -2*gb
	}
	page := p.get("/server/disk")
	wantText(t, "the page", page, "UTC . b.example At least 8.0 GB , logs 5.0 GB, files 2.0 GB, MariaDB 1.0 GB , counted 23 Dec 2026, 08:01 UTC Not everything could be counted, for example because the site lets nobody read a directory. a.example 3.0 GB , +1.2 GB in 7 days , files",
		"c.example Not counted yet only-there.example Not known The last count did not succeed: no. <b>memory. Backups on this server", "MariaDB itself 1.0 GB , −2.0 GB in 1 day , without", "Everything else At most 39.0 GB , the system, its programs, logs and temporary files, and what was not counted")
	for _, want := range []string{`href="/sites/1">a.example</a>`, `<span>only-there.example</span>`, `href="/backups">Backups on this server</a>`, `<strong>3.0 GB</strong>`} {
		if !strings.Contains(page.body, want) {
			t.Errorf("%s is missing in %s", want, page.body)
		}
	}
	if strings.Contains(page.body, "alert") || strings.Contains(page.body, "hx-get") {
		t.Errorf("an alert, or it asks again, although all is well: %s", page.body)
	}
	docs, err := os.ReadFile("../../docs/server.md")
	if err != nil {
		t.Fatal(err)
	}
	if command := page.element("command-largest").text(); command == "" || !strings.Contains(string(docs), "\n"+command+"\n") {
		t.Errorf("another command than in the documentation: %q", command)
	}

	wantText(t, "the list", p.get("/sites"), "Disk space", "Disk: 3.0 GB", "Disk: at least 8.0 GB", "Disk: not counted yet", "the largest first. Counted 23 Dec 2026, 08:01 UTC .")
	p.wantRow(small, "Disk space", "3.0 GB, counted on")
	p.wantRow(small, "Disk space", "UTC , +1.2 GB in 7 days")
	p.wantRow(large, "Disk space", "At least 8.0 GB, counted on")
	p.wantRow(fresh, "Disk space", "Not counted yet.")
	p.usage = func(u *api.DiskUsage) {
		u.Uses[0].Time, u.Uses[2].Time = p.time.Add(-3*day), p.time.Add(-3*day)
		u.Uses[2].AtLeast = true
	}
	wantText(t, "older numbers in the list", p.get("/sites"), "Disk: 3.0 GB on 20 Dec 2026", "Disk: at least 3.0 GB on 20 Dec 2026")
	p.usage = func(u *api.DiskUsage) { u.Uses[1].Failed = "no memory" }
	wantText(t, "an old number after a count that has failed", p.get("/server/disk"), "b.example At least 3.0 GB ,", "The last count did not succeed: no memory.", "Everything else At most")
	wantText(t, "the same in the list", p.get("/sites"), "Disk: at least 3.0 GB")
	p.wantRow(large, "Disk space", "At least 3.0 GB, counted on")
	p.usage = func(u *api.DiskUsage) { u.Uses[2] = api.DiskUse{Name: "c.example", Failed: "x"} }
	wantText(t, "one without a number", p.get("/sites"), "Disk: not known")
	p.wantRow(fresh, "Disk space", "Not known, because it could not be counted.")
	p.usage = func(u *api.DiskUsage) { u.Uses = nil }
	p.wantRow(small, "Disk space", "Not known. The server does not have this site, or not yet.")

	// Two disks, one that is silent, and one that is nearer to its limit of files.
	p.usage = nil
	p.status.Disks, p.status.UnknownDisks = []api.Disk{{Path: "/", Used: 60 * gb, Total: 100 * gb, Free: 40 * gb, Files: 90, FreeFiles: 10}, {Path: "/var/backups", Used: 5 * gb, Total: 100 * gb, Free: 95 * gb}}, []string{"/srv"}
	page = p.get("/server/disk")
	wantText(t, "more disks", page, "90 of 100 files that are possible. The files are nearer to their limit than the space. Disk /var/backups 5.0 of 100.0 GB used, 95.0 GB left Disk /srv Not known It does not answer as it should.")
	if strings.Contains(page.text(), "Everything else") {
		t.Error("nobody can say on which disk something is")
	}

	p.silent[api.OpDiskUsage] = true
	wantText(t, "without the numbers", p.get("/server/disk"), "what is on the disks. ", "Disk / 60.0 of 100.0 GB used, 40.0 GB left")
	p.wantRow(small, "Disk space", "So it is not known how much the site takes.")
	wantText(t, "without the numbers", p.get("/sites"), "Disk: not known")
	delete(p.silent, api.OpDiskUsage)
	p.silent[api.OpServerStatus] = true
	wantText(t, "without how full they are", p.get("/server/disk"), "how full the disks are right now. ", "What takes space Counted 23 Dec 2026, 10:01 UTC . a.example 3.0 GB")
}

// Who opens a page that shows sizes has them measured. It asks again until that is done, which measures nothing, and neither
// does the dashboard or a report.
func TestNewSizesTakeTheirPlace(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.usage = func(u *api.DiskUsage) { u.Uses[0].Measuring = true }
	for _, tt := range []struct {
		page, again, target string
		orders              int // measurements
	}{
		{"/server/disk", "/server/disk/sizes", "#sizes", 1}, {"/server/disk/sizes", "/server/disk/sizes", "#sizes", 0}, {"/sites", "/sites/sizes", "#sizes", 1}, {"/sites/sizes", "/sites/sizes", "#sizes", 0},
		{"/sites/1/server", "/sites/1/size", "", 1}, {"/sites/1?now=1", "/sites/1/size", "", 1}, {"/sites/1/size", "/sites/1/size", "", 0},
	} {
		p.measured = nil
		page := p.get(tt.page)
		if len(p.measured) != tt.orders || !strings.Contains(page.body, `hx-get="`+tt.again+`"`) || tt.target != "" && (!strings.Contains(page.body, `hx-select="`+tt.target+`"`) || page.element("sizes").text() == "") {
			t.Errorf("%s: %d, %s", tt.page, len(p.measured), page.body)
		}
	}
	if page := p.get("/server/disk").text(); strings.Count(page, "counting …") != 1 || !strings.Contains(page, "counted 23 Dec 2026, 08:01 UTC , counting … ") {
		t.Errorf("what is being counted: %s", page)
	}
	if !strings.Contains(p.get("/server/disk").body, `<a id="use-a.example" href="/sites/1">`) {
		t.Error("the keyboard loses its place with each new number")
	}
	// An agent that is silent for a moment leaves an open page as it is.
	p.silent[api.OpDiskUsage] = true
	for _, again := range []string{"/server/disk/sizes", "/sites/sizes", "/sites/1/size"} {
		if res := p.get(again); res.StatusCode != http.StatusNoContent || res.body != "" {
			t.Errorf("%s without an answer: %d %s", again, res.StatusCode, res.body)
		}
	}
	delete(p.silent, api.OpDiskUsage)
	p.usage, p.measured = nil, nil
	if line := p.get("/sites/1/size"); strings.Contains(line.body, "hx-get") || !strings.Contains(line.text(), "3.0 GB, counted on") {
		t.Errorf("it goes on asking: %s", line.body)
	}
	p.measured = nil
	p.serverReport()
	p.siteReport(site.Spec.Domain, false)
	if p.get("/"); len(p.measured) > 0 {
		t.Errorf("the report or the dashboard measures: %+v", p.measured)
	}
}

func TestAFullDisk(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.activeSite("b.example")
	const all = "Once it is full, databases stop and uploads fail, and backups on this server stop a little before that. Delete what is not needed, or get a larger one. The page Backups has the command that keeps backups for a shorter time, which makes room at once."
	says := func(percent int, level, title, text string) {
		t.Helper()
		p.status.Disks[0].Percent = percent
		r := p.serverReport()
		if level == "" {
			if len(r.Problems) > 0 {
				t.Errorf("%d%%: %+v", percent, r.Problems)
			}
			return
		}
		if len(r.Problems) != 1 || r.Problems[0].Key != "disk-full" || r.Problems[0].Level != level || r.Problems[0].Title != title || r.Problems[0].Text != text {
			t.Errorf("%d%%: %+v", percent, r.Problems)
		}
		if page := p.get("/server/disk"); !page.hasText(title) || !page.hasText(text) {
			t.Errorf("the page says something else: %s", page.text())
		}
	}
	p.status.Disks = []api.Disk{{Path: "/", Total: 100 * gb}}
	says(89, "", "", "")
	says(90, status.Warning, "The disk with / is 90% full", all)
	p.usage = func(u *api.DiskUsage) {
		u.Uses[0].Days, u.Uses[0].Grown = 7, 2*gb
		u.Uses[1].Days, u.Uses[1].Grown = 6, 3*gb
		u.Uses[2].Days, u.Uses[2].Grown = 7, 50*gb // no site
	}
	says(95, status.Danger, "The disk with / is 95% full", all+" The site b.example has grown the most: by 3.0 GB in 6 days.")
	// What is hardly anything is no reason.
	p.usage = func(u *api.DiskUsage) { u.Uses[0].Days, u.Uses[0].Grown = 7, gb/2 }
	says(95, status.Danger, "The disk with / is 95% full", all)
	// The sites are on another disk.
	p.usage = func(u *api.DiskUsage) { u.Uses[0].Days, u.Uses[0].Grown = 7, 50*gb }
	p.status.Disks = append(p.status.Disks, api.Disk{Path: "/var"})
	says(95, status.Danger, "The disk with / is 95% full", "Delete what is not needed, or get a larger one.")
	p.silent[api.OpDiskUsage] = true
	p.status.Disks = p.status.Disks[:1]
	if r := p.serverReport(); len(r.Problems) != 1 || r.Problems[0].Text != all {
		t.Errorf("without the sizes: %+v", r.Problems)
	}
}

func TestThePageAboutTheDiskInAnotherLanguage(t *testing.T) {
	p := newServerPanel(t)
	p.speaks(anotherLanguage(t))
	for i := range 4 {
		p.activeSite(string(rune('a'+i)) + ".example")
	}
	look := func(state string, wants ...string) {
		t.Helper()
		page := p.get("/server/disk")
		values := []string{"MariaDB", "Redis", "SSH", "UTC", " B", "from the agent", "/srv", "/new", "a.example", "b.example", "c.example", "d.example"}
		if found := englishOn(page, values...); len(found) > 0 || page.StatusCode != 200 {
			t.Errorf("%s: %d, in English: %q", state, page.StatusCode, found)
		}
		wantText(t, state, page, wants...)
	}
	look("all is well", "Ｍａｋｉｎｇ ｒｏｏｍ", "Ｅｖｅｒｙｔｈｉｎｇ ｅｌｓｅ")
	p.usage = func(u *api.DiskUsage) {
		u.Uses[0].Measuring, u.Uses[0].AtLeast, u.Uses[1].Failed, u.Uses[2].Time = true, true, "from the agent", time.Time{}
		u.Uses[3].Days, u.Uses[3].Grown, u.Uses[4].Days, u.Uses[4].Grown = 7, 9*gb, 7, -gb
	}
	look("a lot is wrong", "Ａｔ ｌｅａｓｔ", "ｃｏｕｎｔｉｎｇ")
	p.status.UnknownDisks = []string{"/srv"}
	p.status.Disks = append(p.status.Disks, api.Disk{Path: "/new", Used: 96, Total: 100, Percent: 96, Files: 99, FreeFiles: 1})
	p.status.Disks[0].Percent = 96
	look("full")
	p.silent[api.OpServerStatus], p.silent[api.OpDiskUsage] = true, true
	look("nothing is known", "ｈｏｗ ｆｕｌｌ ｔｈｅ ｄｉｓｋｓ ａｒｅ ｒｉｇｈｔ ｎｏｗ")
}

// What takes room in a database goes only if its server is told to give it back, and nobody reads about one that he does not have.
func TestHowDatabasesMakeRoom(t *testing.T) {
	const mariadb, postgres = "MariaDB gives the space back only after OPTIMIZE TABLE", "PostgreSQL gives the space back only after VACUUM FULL"
	without := func(all *api.DiskUsage, name string) {
		all.Uses = slices.DeleteFunc(all.Uses, func(u api.DiskUse) bool { return u.Name == name })
	}
	for name, tt := range map[string]struct {
		usage             func(all *api.DiskUsage)
		silent            bool
		mariadb, postgres bool
	}{
		"MariaDB": {func(*api.DiskUsage) {}, false, true, false},
		"both":    {func(all *api.DiskUsage) { all.Uses[0].Parts[api.UsePostgreSQL] = 60 << 20 }, false, true, true},
		"PostgreSQL": {func(all *api.DiskUsage) {
			all.Uses[0].Parts[api.UsePostgreSQL] = 60 << 20
			without(all, api.UseMariaDB)
		}, false, false, true},
		"neither":         {func(all *api.DiskUsage) { without(all, api.UseMariaDB) }, false, false, false},
		"nobody can tell": {nil, true, true, true},
	} {
		p := newServerPanel(t)
		p.activeSite("a.example")
		p.usage, p.silent[api.OpDiskUsage] = tt.usage, tt.silent
		text := p.get("/server/disk").text()
		for what, want := range map[string]bool{mariadb: tt.mariadb, postgres: tt.postgres, "Delete old rows": tt.mariadb || tt.postgres, "Databases Delete": tt.mariadb || tt.postgres} {
			if strings.Contains(text, what) != want {
				t.Errorf("%s: %q is there: %v\n%s", name, what, !want, text)
			}
		}
	}
}

// All that the PostgreSQL of a site has counts for the site, by its name on the page and among the databases in the report.
func TestWhatPostgresTakesCountsForItsSite(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.usage = func(all *api.DiskUsage) { all.Uses[0].Parts[api.UsePostgreSQL] = 3 * gb }
	wantText(t, "the page", p.get("/server/disk"), "a.example 6.0 GB , PostgreSQL 3.0 GB, files 2.0 GB, MariaDB 1.0 GB ,", "Everything else")
	p.wantRow(site, "Disk space", "6.0 GB")
	if r := p.serverReport(); r.Sites[0].Disk == nil || r.Sites[0].Disk.Bytes != 6*gb || r.Sites[0].Disk.DatabaseBytes != 4*gb {
		t.Errorf("the report: %+v", r.Sites[0].Disk)
	}
}
