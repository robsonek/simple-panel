package web

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// outsideFolds returns the text that is there although nothing is unfolded.
func (r response) outsideFolds() string {
	var b strings.Builder
	var look func(n *html.Node)
	look = func(n *html.Node) {
		for c := range n.ChildNodes() {
			switch {
			case c.Type == html.TextNode:
				b.WriteString(c.Data + " ")
			case n.Data != "details" || has(n, "open") || c.Data == "summary":
				look(c)
			}
		}
	}
	for n := range r.nodes() {
		if n.Data == "body" {
			look(n)
			break
		}
	}
	return strings.TrimSpace(spaces.ReplaceAllString(b.String(), " "))
}

// alerts returns those of a kind, one line for each.
func (r response) alerts(kind string) (found []string) {
	for n := range r.nodes() {
		if slices.Contains(strings.Fields(attr(n, "class")), "alert-"+kind) {
			var b strings.Builder
			if err := html.Render(&b, n); err != nil {
				panic(err)
			}
			found = append(found, response{body: b.String()}.text())
		}
	}
	return found
}

func fullPHP() *api.PHPList {
	return &api.PHPList{Versions: []ident.PHPVersion{version("8.4"), version("8.5")}, Broken: []ident.PHPVersion{},
		Extensions: map[string][]string{"8.4": {"mysql"}, "8.5": {"mysql"}}, Outdated: map[string][]string{}, GhostscriptKnown: true}
}

// The page is quiet if all is well, and each field of the answer of the agent says something if it is bad, outside of what is
// folded. A new field has to say here what that is.
func TestWhatIsWrongWithPHPIsSaid(t *testing.T) {
	quiet := func(page response) bool {
		return !strings.Contains(page.body, "alert") && !strings.Contains(page.outsideFolds(), "Warning:") && !strings.Contains(page.body, "status-red") && !strings.Contains(page.element("installed-title").body, "status-")
	}
	for field, bad := range map[string][]struct {
		change func(list *api.PHPList)
		want   string
	}{
		"Versions": {
			{func(l *api.PHPList) { l.Versions = l.Versions[1:] }, "PHP 8.4 is not on this server. This site is set to it, and its PHP cannot start without it: a.example. Install : PHP 8.4"},
			{func(l *api.PHPList) { l.Versions = nil }, "No PHP version is installed on this server."},
		},
		"Broken": {
			{func(l *api.PHPList) { l.Broken = []ident.PHPVersion{version("8.4")} }, "PHP 8.4 is not complete. Packages are missing or half installed, and this site uses it: a.example. Repair : PHP 8.4"},
			{func(l *api.PHPList) { l.Broken = []ident.PHPVersion{version("8.3")} }, "PHP 8.3 is not complete. Packages are missing or half installed. Repair : PHP 8.3"},
		},
		"Extensions": {
			{func(l *api.PHPList) { l.Extensions, l.Outdated, l.Broken = nil, nil, nil }, "It is not known which extensions there are, and whether a version is complete."},
			{func(l *api.PHPList) { delete(l.Extensions, "8.5") }, "PHP 8.5 Security support until 31 Dec 2029 , No sites Warning: Its extensions are not known."},
		},
		"Outdated": {
			{func(l *api.PHPList) { l.Outdated = nil }, "It is not known whether all sites use the extensions of their PHP."},
			{func(l *api.PHPList) { l.Outdated["8.4"] = []string{"a.example"} }, "Warning: Not all sites with PHP 8.4 use its extensions yet: a.example. Restart their PHP on the page Server"},
		},
		"GhostscriptKnown": {
			{func(l *api.PHPList) { l.GhostscriptKnown, l.Extensions["8.4"] = false, []string{"imagick"} }, "Warning: 1 extension: imagick : PHP 8.4"},
		},
		"Ghostscript": {
			{func(l *api.PHPList) { l.Ghostscript, l.Extensions["8.4"] = true, []string{"imagick"} }, "Warning: 1 extension: imagick : PHP 8.4"},
		},
	} {
		for _, one := range bad {
			list := fullPHP()
			p := phpServer(t, list)
			p.activeSite("a.example", "php", "8.4")
			if page := p.get("/php"); !quiet(page) {
				t.Fatalf("all is well: %s", page.outsideFolds())
			}
			p.mu.Lock()
			one.change(list)
			p.mu.Unlock()
			if text := p.get("/php").outsideFolds(); !strings.Contains(text, one.want) {
				t.Errorf("%s: %q lacks %q", field, text, one.want)
			}
		}
	}
	for field := range reflect.TypeFor[api.PHPList]().Fields() {
		if !slices.Contains([]string{"Versions", "Broken", "Extensions", "Outdated", "Ghostscript", "GhostscriptKnown", "Packages"}, field.Name) {
			t.Errorf("what does the page say if %s is bad?", field.Name)
		}
	}
}

// Everything that is true about a version at once is there, and only the buttons that the agent would obey.
func TestAllStatesOfAVersionTogether(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	site := store.Site{Spec: api.SiteSpec{Domain: domain("a.example")}}
	for v, support := range map[string]string{"8.5": "", "8.2": "Support ends soon", "8.1": "End of life since 31 Dec 2025"} {
		for mask := range 8 {
			there, broken, used := mask&1 > 0, mask&2 > 0, mask&4 > 0
			for doing, job := range map[string]*phpJob{"": nil, "A job waits": {Job: store.Job{Status: store.JobQueued}}, "Installing": {Job: store.Job{Status: store.JobRunning, NewJob: store.NewJob{Op: api.OpPHPInstall}}},
				"Removing": {Job: store.Job{Status: store.JobRunning, NewJob: store.NewJob{Op: api.OpPHPRemove}}}, "Changing its extensions": {Job: store.Job{Status: store.JobRunning, NewJob: store.NewJob{Op: api.OpPHPExtensionAdd}}}} {
				state := fmt.Sprintf("%s there=%v broken=%v used=%v %q", v, there, broken, used, doing)
				list, sites := api.PHPList{Extensions: map[string][]string{v: {"soap", "mysql"}}, Outdated: map[string][]string{v: {"a.example"}}}, []store.Site(nil)
				if there {
					list.Versions = []ident.PHPVersion{version(v)}
				}
				if broken {
					list.Broken = []ident.PHPVersion{version(v)}
				}
				if used {
					sites = []store.Site{site}
				}
				row := phpRowOf(version(v), list, sites, job, now)
				var want, got []string
				if broken && job == nil {
					want = append(want, "Not complete")
				} else if !there && used && job == nil {
					want = append(want, "Not installed")
				}
				if support != "" && (there || used || v == "8.2") {
					want = append(want, support)
				}
				if job != nil {
					want = append(want, doing)
				}
				for _, label := range row.Labels {
					got = append(got, texts.InEnglish(label.Label))
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s: %q, want %q", state, got, want)
				}
				bar := job == nil && (broken || !there && used)
				if (row.Bar != nil) != bar || row.Broken != (broken && job == nil) || row.Install != (job == nil && !there && !broken && !used) || row.Remove != (job == nil && there && !used) {
					t.Errorf("%s: %+v", state, row)
				}
				if row.Replace != (used && support != "") || (len(row.Outdated) > 0) != (job == nil) || row.Unknown {
					t.Errorf("%s: %+v", state, row)
				}
				if row.Fixed != (there && (job != nil || broken)) {
					t.Errorf("%s: %+v", state, row)
				}
				var present, missing []string
				for _, one := range row.Present {
					present = append(present, one.Name)
				}
				for _, one := range row.Missing {
					missing = append(missing, one.Name)
				}
				if there && (strings.Join(present, " ") != "soap" || strings.Join(missing, " ") != "apcu gmp imagick ldap mongodb pgsql" || !slices.Equal(row.Always, []string{"mysql"})) || !there && len(present)+len(missing)+len(row.Always) != 0 {
					t.Errorf("%s: %+v", state, row)
				}
			}
		}
	}
	// A version that nobody uses any more is no danger.
	for _, used := range []bool{false, true} {
		var sites []store.Site
		want := "status-orange"
		if used {
			sites, want = []store.Site{site}, "status-red"
		}
		if row := phpRowOf(version("8.1"), *fullPHP(), sites, nil, now); used && row.Labels[1].Class != want || !used && len(row.Labels) != 0 {
			t.Errorf("used=%v: %+v", used, row.Labels)
		}
		list := fullPHP()
		list.Versions = []ident.PHPVersion{version("8.1")}
		if row := phpRowOf(version("8.1"), *list, sites, nil, now); len(row.Labels) != 1 || row.Labels[0].Class != want {
			t.Errorf("used=%v: %+v", used, row.Labels)
		}
	}
}

// The last day with fixes is no day without them.
func TestTheLastDayOfAVersion(t *testing.T) {
	last := version("8.4").EOL()
	for now, want := range map[time.Time]string{last.Add(-time.Second): "Support ends soon", last: "Support ends soon", last.Add(24*time.Hour - time.Second): "Support ends soon", last.Add(24 * time.Hour): "End of life since 31 Dec 2028"} {
		if row := phpRowOf(version("8.4"), *fullPHP(), nil, nil, now); len(row.Labels) != 1 || texts.InEnglish(row.Labels[0].Label) != want {
			t.Errorf("%s: %+v, want %s", now, row.Labels, want)
		}
	}
}

// A page follows a job from the time that it waits to its end.
func TestThePagePHPFollowsAJob(t *testing.T) {
	p := phpServer(t, fullPHP())
	p.post("/php/install", "php", "8.3")
	follow := func(want string) string {
		t.Helper()
		page := p.get("/php")
		if row := page.row("8.3"); !strings.Contains(row, want) {
			t.Errorf("%q lacks %q", row, want)
		}
		for n := range page.nodes() {
			if address := attr(n, "hx-get"); strings.HasPrefix(address, "/php/wait") {
				return address
			}
		}
		return ""
	}
	news := func(address string) bool {
		t.Helper()
		res := p.get(address, "HX-Request", "true")
		if refresh := res.Header.Get("HX-Refresh") == "true"; refresh != (res.StatusCode == 200) {
			t.Errorf("%s: %d %v", address, res.StatusCode, res.Header)
		}
		return res.Header.Get("HX-Refresh") == "true"
	}
	waits := follow("A job waits")
	if news(waits) {
		t.Error("news although it still waits")
	}
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	if !news(waits) {
		t.Error("the page goes on saying that the job waits")
	}
	runs := follow("Installing")
	if news(runs) {
		t.Error("news although it still runs")
	}
	if err := p.Store.FinishJob(t.Context(), p.lastID(), store.JobSucceeded, "", p.time); err != nil {
		t.Fatal(err)
	}
	if !news(runs) || follow("Install : PHP 8.3") != "" {
		t.Error("the page does not see the end")
	}
}

// What is installed comes first, the worst of it on top, and the line that unfolds the list counts it.
func TestTheExtensionsThatAreInstalled(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	about := func(op, extension string, status store.JobStatus) *phpJob {
		return &phpJob{Job: store.Job{Status: status, NewJob: store.NewJob{Op: op}}, Version: "8.4", Extension: extension}
	}
	const green, blue = "status-green", "status-blue"
	for name, tt := range map[string]struct {
		has         []string
		ghostscript bool
		job         *phpJob
		summary     string
		present     []string // with its label
	}{
		"nothing added":        {[]string{"curl", "mysql"}, false, nil, "2 extensions that are always there", nil},
		"one of those":         {[]string{"mysql"}, false, nil, "1 extension that is always there", nil},
		"one":                  {[]string{"curl", "imagick", "mysql"}, false, nil, "3 extensions: imagick and 2 that are always there", []string{"imagick Installed " + green}},
		"three":                {[]string{"apcu", "curl", "gmp", "soap"}, false, nil, "4 extensions: apcu, gmp, soap and 1 that is always there", []string{"apcu Installed " + green, "gmp Installed " + green, "soap Installed " + green}},
		"five":                 {[]string{"apcu", "curl", "gmp", "ldap", "soap", "yaml"}, false, nil, "6 extensions: apcu, gmp, ldap, 2 more and 1 that is always there", []string{"apcu Installed " + green, "gmp Installed " + green, "ldap Installed " + green, "soap Installed " + green}},
		"by hand":              {[]string{"curl", "yaml"}, false, nil, "2 extensions: yaml and 1 that is always there", nil},
		"none that is usual":   {[]string{"soap"}, false, nil, "1 extension: soap", []string{"soap Installed " + green}},
		"a dangerous one":      {[]string{"apcu", "imagick"}, true, nil, "2 extensions: imagick and apcu", []string{"imagick Installed " + green, "apcu Installed " + green}},
		"one waits":            {[]string{"apcu", "curl"}, false, about(api.OpPHPExtensionAdd, "soap", store.JobQueued), "2 extensions: apcu and 1 that is always there", []string{"soap Waits to be added " + blue, "apcu Installed " + green}},
		"one comes":            {[]string{"apcu", "curl"}, true, about(api.OpPHPExtensionAdd, "imagick", store.JobRunning), "2 extensions: apcu and 1 that is always there", []string{"imagick Installing " + blue, "apcu Installed " + green}},
		"one waits to go":      {[]string{"apcu", "gmp"}, false, about(api.OpPHPExtensionRemove, "gmp", store.JobQueued), "2 extensions: gmp and apcu", []string{"gmp Waits to be removed " + blue, "apcu Installed " + green}},
		"one goes":             {[]string{"apcu", "gmp"}, false, about(api.OpPHPExtensionRemove, "gmp", store.JobRunning), "2 extensions: gmp and apcu", []string{"gmp Removing " + blue, "apcu Installed " + green}},
		"another version of a": {[]string{"apcu"}, false, about(api.OpPHPInstall, "", store.JobRunning), "1 extension: apcu", []string{"apcu Installed " + green}},
	} {
		row := phpRowOf(version("8.4"), api.PHPList{Versions: []ident.PHPVersion{version("8.4")}, Extensions: map[string][]string{"8.4": tt.has}, Ghostscript: tt.ghostscript, GhostscriptKnown: true}, nil, tt.job, now)
		var present []string
		for _, one := range row.Present {
			present = append(present, one.Name+" "+texts.InEnglish(one.State.Label)+" "+one.State.Class)
		}
		if summary := texts.InEnglish(row.Summary()); summary != tt.summary || !slices.Equal(present, tt.present) || len(row.Present)+len(row.Missing) != len(ident.PHPExtensions()) {
			t.Errorf("%s: %q, %q", name, summary, present)
		}
		for _, one := range row.Missing {
			if one.State.Label != nil {
				t.Errorf("%s: %s has a label", name, one.Name)
			}
		}
	}
	// On the page, with one from the server and a job that is about one.
	list := fullPHP()
	list.Extensions["8.5"] = []string{"apcu", "curl", "yaml"}
	p := phpServer(t, list)
	const byHand = "Also installed , and only to be changed on the server: yaml. Always there , with each version, and cannot be removed here: curl."
	wantText(t, "the page", p.get("/php").element("extensions-8.5"), "3 extensions: apcu, yaml and 1 that is always there : PHP 8.5 Installed apcu Installed Keeps data", "Remove : apcu, PHP 8.5 "+byHand+" Can be added gmp Calculates")
	p.confirm(p.post("/php/extensions/add", "php", "8.5", "extension", "soap"))
	if row := p.get("/php").element("extensions-8.5"); !strings.Contains(row.text(), "Installed soap Waits to be added Talks to web services") || !strings.Contains(row.text(), byHand+" Not installed gmp") || strings.Contains(row.body, "<form") {
		t.Errorf("while a job waits: %s", row.text())
	}
}

func TestManySitesOfAVersion(t *testing.T) {
	list := fullPHP()
	p := phpServer(t, list)
	for i := range 6 {
		if i == 5 {
			if text := p.get("/php").element("php-8.4").outsideFolds(); !strings.Contains(text, ", a.example , b.example , c.example , d.example , e.example 1 extension that is always there") {
				t.Errorf("five: %s", text)
			}
		}
		p.activeSite(string(rune('a'+i))+".example", "php", "8.4")
	}
	row := p.get("/php").element("php-8.4")
	if text := row.outsideFolds(); !strings.Contains(text, "Security support until 31 Dec 2028 6 sites 1 extension that is always there") || !strings.Contains(row.text(), "f.example") || !strings.Contains(row.body, `<a href="/sites/6">f.example</a>`) {
		t.Errorf("six: %s", row.body)
	}
	p.mu.Lock()
	list.Broken = []ident.PHPVersion{version("8.4")}
	p.mu.Unlock()
	page := p.get("/php")
	if bars := page.alerts("danger"); len(bars) != 1 || !strings.Contains(bars[0], "these sites use it: a.example, b.example, c.example, d.example, e.example and 1 more. Repair") {
		t.Errorf("%q", bars)
	}
	// The question has all of them.
	wantText(t, "the question", p.post("/php/extensions/add", "php", "8.4", "extension", "soap"), "a.example, b.example, c.example, d.example, e.example and f.example.")
}

// A version that nobody needs is no danger, and one that a site needs is one.
func TestTheBarsOfPHP(t *testing.T) {
	list := fullPHP()
	list.Broken = []ident.PHPVersion{version("8.4"), version("8.6")}
	list.Versions = []ident.PHPVersion{version("8.4")}
	p := phpServer(t, list)
	p.activeSite("a.example", "php", "8.4")
	page := p.get("/php")
	red, orange := page.alerts("danger"), page.alerts("warning")
	if len(red) != 1 || !strings.Contains(red[0], "PHP 8.4") || len(orange) != 1 || !strings.Contains(orange[0], "PHP 8.6") {
		t.Errorf("red %q, orange %q", red, orange)
	}
	if strings.Index(page.body, "alert-danger") > strings.Index(page.body, "alert-warning") {
		t.Error("the dangerous one is not the first")
	}
	for n := range page.nodes() {
		if n.Data == "form" && attr(n, "action") == "/php/install" {
			fields := map[string]string{}
			for c := range n.Descendants() {
				fields[attr(c, "name")] = attr(c, "value")
			}
			if repair := fields["php"] == "8.4" || fields["php"] == "8.6"; (fields["repair"] == "1") != repair {
				t.Errorf("%v", fields)
			}
		}
	}
	// While a job is at it, nobody has to do anything.
	p.post("/php/install", "php", "8.4", "repair", "1")
	page = p.get("/php")
	if red := page.alerts("danger"); len(red) != 0 || len(page.alerts("info")) != 1 {
		t.Errorf("%s", page.text())
	}
	// Without an answer, only what the panel knows itself is there.
	silent := phpServer(t, nil)
	silent.post("/php/install", "php", "8.5")
	page = silent.get("/php")
	wantText(t, "silent", page, "Install PHP 8.5: this job has not ended yet.", "The panel cannot reach its agent, the service that manages this server. The installed PHP versions are therefore not known.")
	if strings.Contains(page.body, "/php/remove") || strings.Contains(page.body, `action="/php/install"`) || strings.Contains(page.text(), "Installed") {
		t.Errorf("%s", page.text())
	}
}

// Where the page leads, and which alerts are read aloud.
func TestTheWaysOfThePagePHP(t *testing.T) {
	list := fullPHP()
	list.Broken, list.Outdated["8.4"] = []ident.PHPVersion{version("8.3"), version("8.5")}, []string{"a.example"}
	p := phpServer(t, list)
	p.activeSite("a.example", "php", "8.5")
	p.post("/php/install", "php", "7.4")
	page := p.get("/php")
	for _, want := range []string{`<a href="/server#services-title">Server</a>`, fmt.Sprintf(`<a class="btn" href="/jobs/%d">Show progress`, p.lastID()), `<a href="/sites/1">a.example</a>`,
		`<div class="alert alert-danger notice" role="alert">`, `<div class="alert alert-warning notice" role="status">`} {
		if !strings.Contains(page.body, want) {
			t.Errorf("%s is missing in %s", want, page.body)
		}
	}
	// What somebody does with an old version is not folded, and neither is one that a site needs.
	p.mu.Lock()
	list.Versions = nil
	p.mu.Unlock()
	p.finish(store.JobSucceeded, "")
	if text := p.get("/php").outsideFolds(); strings.Contains(text, "PHP 7.4") || !strings.Contains(text, "3 versions at their end of life") {
		t.Errorf("%s", text)
	}
	p.post("/php/install", "php", "7.4")
	if text := p.get("/php").outsideFolds(); !strings.Contains(text, "PHP 7.4 A job waits") || !strings.Contains(text, "2 versions at their end of life") {
		t.Errorf("%s", text)
	}
}

// The sentence about the maintainer of the packages is for a server that has some of these versions to offer. One without the
// repository of PHP has none.
func TestWhoCarriesFixesOverIsOnlySaidWithSuchPackages(t *testing.T) {
	const says = "The maintainer of the packages still carries security fixes over"
	list := fullPHP()
	p := phpServer(t, list)
	for v, want := range map[string]bool{"8.4": false, "8.3": false, "7.4": true} {
		p.mu.Lock()
		list.Packages = map[string]api.PHPPackage{v: {Version: v + ".9"}}
		p.mu.Unlock()
		text := p.get("/php").text()
		if strings.Contains(text, says) != want || !strings.Contains(text, "PHP itself no longer supports them.") || !strings.Contains(text, v+".9") {
			t.Errorf("with a package of %s: %q", v, text)
		}
	}
}

// lastID is that of the newest job.
func (p *panel) lastID() int64 {
	p.t.Helper()
	job, _ := lastJobOf(p.t, p)
	return job.ID
}

// The page in a language that has only files, in every state that it has words for.
func TestThePHPPageInAnotherLanguage(t *testing.T) {
	list := fullPHP()
	p := phpServer(t, list)
	p.speaks(anotherLanguage(t))
	look := func(state string, wants ...string) {
		t.Helper()
		page := p.get("/php")
		if found := englishOn(page, "a.example", "b.example", "c.example", "d.example", "e.example", "f.example", "g.example", "PHP", "mysql", "Install PHP 8.3", "Remove PHP 8.5", "Add the extension soap to PHP 8.5",
			"apcu", "gmp", "imagick", "ldap", "mongodb", "pgsql", "soap"); len(found) > 0 || page.StatusCode != 200 {
			t.Errorf("%s: %d, in English: %q", state, page.StatusCode, found)
		}
		wantText(t, state, page, wants...)
	}
	onServer := func(change func()) {
		p.mu.Lock()
		defer p.mu.Unlock()
		change()
	}
	look("all is well", "Ｎｏ ｓｉｔｅｓ", "1 ｅｘｔｅｎｓｉｏｎ")
	for i, v := range []string{"8.4", "8.4", "8.4", "8.4", "8.4", "8.4", "8.5"} {
		p.activeSite(string(rune('a'+i))+".example", "php", v)
	}
	onServer(func() {
		list.Outdated["8.4"], list.Ghostscript, list.Extensions["8.4"] = []string{"a.example"}, true, []string{"imagick"}
	})
	look("many sites", "6 ｓｉｔｅｓ (5…)", "Ｉｎｓｔａｌｌｅｄ")
	onServer(func() {
		list.Broken, list.Versions = []ident.PHPVersion{version("8.4"), version("8.3")}, []ident.PHPVersion{version("8.4"), version("8.1"), version("8.2")}
	})
	look("broken and lacking", "ｉｓ ｎｏｔ ｃｏｍｐｌｅｔｅ", "ｉｓ ｎｏｔ ｏｎ ｔｈｉｓ ｓｅｒｖｅｒ", "Ｅｎｄ ｏｆ ｌｉｆｅ ｓｉｎｃｅ")
	onServer(func() { list.Versions = append(list.Versions, version("8.5")); list.Outdated = nil })
	for _, post := range [][]string{{"/php/install", "php", "8.3"}, {"/php/extensions/add", "php", "8.5", "extension", "soap"}} {
		res := p.post(post[0], post[1:]...)
		if res.isQuestion() {
			p.confirm(res)
		}
		look(post[0]+" waits", "Ａ ｊｏｂ ｗａｉｔｓ")
		if _, err := p.startOldest(); err != nil {
			t.Fatal(err)
		}
		look(post[0] + " runs")
		job, _ := lastJobOf(t, p)
		if err := p.Store.FinishJob(t.Context(), job.ID, store.JobSucceeded, "", p.time); err != nil {
			t.Fatal(err)
		}
	}
	onServer(func() { list.Extensions, list.Versions = nil, nil })
	look("nothing is known", "Ｉｔ ｉｓ ｎｏｔ ｋｎｏｗｎ ｗｈｉｃｈ ｅｘｔｅｎｓｉｏｎｓ")
	p.setAgent(nil)
	silent := phpServer(t, nil)
	silent.languages = p.languages
	// So are the answers to a form that cannot be done.
	p.post("/php/install", "php", "8.3")
	for want, res := range map[string]response{
		"ｉｓ ｕｓｅｄ ｂｙ a.example":         p.post("/php/remove", "php", "8.4"),
		"ｈａｓ ｎｏｔ ｅｎｄｅｄ ｙｅｔ":            p.post("/php/install", "php", "8.3"),
		"ｄｏｅｓ ｎｏｔ ｋｎｏｗ ｔｈｉｓ ＰＨＰ":       p.post("/php/install", "php", "5"),
		"ｄｏｅｓ ｎｏｔ ｋｎｏｗ ｔｈｉｓ ｅｘｔｅｎｓｉｏｎ": p.post("/php/extensions/add", "php", "8.4", "extension", "x"),
		"Ｓｏ ｎｏｔｈｉｎｇ ｗａｓ ｃｈａｎｇｅｄ":       silent.post("/php/extensions/add", "php", "8.4", "extension", "imagick"),
	} {
		if found := englishOn(res, "a.example", "b.example", "c.example", "d.example", "e.example", "f.example", "PHP"); len(found) > 0 || res.StatusCode < 400 {
			t.Errorf("%d, in English: %q", res.StatusCode, found)
		}
		wantText(t, "a refusal", res, want)
	}
	if found := englishOn(silent.get("/php"), "PHP"); len(found) > 0 {
		t.Errorf("silent: %q", found)
	}
}

// What the questions about PHP say, word for word.
func TestTheQuestionsAboutPHP(t *testing.T) {
	list := fullPHP()
	list.Extensions["8.4"] = []string{"soap"}
	p := phpServer(t, list)
	p.activeSite("b.example", "php", "8.4")
	p.activeSite("a.example", "php", "8.4")
	const restarts = "Their PHP is restarted one after the other, each only if it would start again. What a site is answering at that moment has up to 10 seconds to end. Programs of these sites may first finish what they are doing."
	for _, tt := range []struct {
		path, version, extension, want string
	}{
		{"/php/remove", "8.5", "", "Remove PHP This removes PHP 8.5 from the server. Its configuration in /etc/php/8.5 stays, and no site is changed. Packages that need this version go as well, such as extensions or programs that somebody has installed besides the panel. To confirm"},
		{"/php/extensions/add", "8.4", "gmp", "This adds the extension gmp to PHP 8.4. gmp: Calculates with very large whole numbers, for example for encryption. All sites with this version get it, also in their cron jobs, programs and SSH sessions: a.example and b.example. " + restarts + " If an update of this version is waiting, it may be installed as well. To confirm"},
		{"/php/extensions/add", "8.5", "imagick", "This adds the extension imagick to PHP 8.5. imagick: Edits images with ImageMagick. WordPress recommends it, but does the same with GD, which is always there. No site uses PHP 8.5 right now. Those that use it later have the extension from the start. ImageMagick reads hundreds of formats, and security holes are found in it again and again. A site that accepts uploads gives them to it, so add it only if a site needs it. It cannot read PDF files here, because that would take Ghostscript, one more program with a history of holes. If an update of this version is waiting, it may be installed as well. To confirm"},
		{"/php/extensions/remove", "8.4", "soap", "This removes the extension soap from PHP 8.4. soap: Talks to web services that use SOAP, as those of some shops, carriers and authorities do. All sites with this version lose it, and pages, cron jobs and programs that need it show errors from then on: a.example and b.example. " + restarts + " To confirm"},
		{"/php/extensions/remove", "8.5", "soap", "No site uses PHP 8.5 right now. The settings of the extension stay. To confirm"},
	} {
		wantText(t, tt.path+" "+tt.extension, p.post(tt.path, "php", tt.version, "extension", tt.extension), tt.want)
	}
	for want, res := range map[string]response{
		"PHP 8.4 is used by a.example and b.example. Choose another version for them first.":              p.post("/php/remove", "php", "8.4"),
		"The panel does not know this PHP version.":                                                       p.post("/php/remove", "php", "5"),
		"The panel does not know this extension of PHP.":                                                  p.post("/php/extensions/add", "php", "8.4", "extension", "x"),
		"The panel cannot reach its agent, the service that manages this server. So nothing was changed.": phpServer(t, nil).post("/php/extensions/add", "php", "8.4", "extension", "imagick"),
	} {
		if wantText(t, want, res, want); res.StatusCode < 400 {
			t.Errorf("%s: %d", want, res.StatusCode)
		}
	}
}
