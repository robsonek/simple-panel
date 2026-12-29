package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// phpPanel is a sitesPanel whose pages have the date of the panel's clock and
// whose server has 2 GB.
func phpPanel(t *testing.T) *panel {
	t.Helper()
	p := sitesPanel(t)
	p.now = func() time.Time { return p.time }
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpPHPList:
			list := api.PHPList{}
			for _, v := range []string{"8.1", "8.2", "8.4", "8.5"} {
				list.Versions = append(list.Versions, version(v))
			}
			list.Extensions = map[string][]string{"8.5": {"mysql", "sqlite3"}, "8.4": {"imagick", "mysql"}}
			list.Outdated, list.GhostscriptKnown = map[string][]string{}, true
			list.Packages = map[string]api.PHPPackage{ // of the others nothing is known
				"7.4": {Version: "7.4.33", Built: time.Date(2026, 12, 15, 18, 32, 41, 0, time.UTC)}, "8.1": {Version: "8.1.34"}, "8.4": {Version: "8.4.29", Built: time.Date(2026, 12, 23, 7, 0, 0, 0, time.UTC)},
			}
			return list, nil
		case api.OpServerStatus:
			return api.ServerStatus{MemoryMB: 1967}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		}
		return nil, nil
	})
	return p
}

// row returns the text of the row of a PHP version, or "".
func (r response) row(version string) string { return r.element("php-" + version).text() }

// element returns the element with this ID alone, or an empty one.
func (r response) element(id string) response {
	for n := range r.nodes() {
		if attr(n, "id") == id {
			var b strings.Builder
			if err := html.Render(&b, n); err != nil {
				panic(err)
			}
			return response{Response: r.Response, body: b.String()}
		}
	}
	return response{Response: r.Response}
}

// WordPress asks for extensions that are not there.
func TestThePHPPageNamesTheExtensions(t *testing.T) {
	page := phpPanel(t).get("/php")
	wantText(t, "PHP 8.5", page.element("php-8.5"), "2 extensions that are always there", "Installed Always there , with each version, and cannot be removed here: mysql and sqlite3. Can be added apcu Keeps data", "All others can only be installed on the server. How to do that")
	wantText(t, "PHP 8.4", page.element("php-8.4"), "2 extensions: imagick and 1 that is always there : PHP 8.4 Installed imagick Installed Edits images with ImageMagick. WordPress recommends it, but does the same with GD, which is always there. Security holes are found in it again and again, so take care if a site accepts uploads. Remove : imagick, PHP 8.4 Always there , with each version, and cannot be removed here: mysql. Can be added apcu Keeps data")
	if !strings.Contains(page.body, `href="/docs/php#extensions"`) {
		t.Error("no way to those that the panel cannot add")
	}
	// What is not known is not in the fold, and nothing can be changed.
	unknown := page.element("php-8.1")
	if wantText(t, "PHP 8.1", unknown, "Its extensions are not known."); strings.Contains(unknown.body, "<details") || strings.Contains(unknown.body, "/php/extensions/") {
		t.Errorf("%s", unknown.body)
	}
}

func TestPHPPage(t *testing.T) {
	p := phpPanel(t)
	p.activeSite("b.example", "php", "8.4")
	p.activeSite("a.example", "php", "8.4")
	p.activeSite("old.example", "php", "8.1")
	page := p.get("/php")
	if page.StatusCode != 200 || !strings.Contains(page.body, `href="/php" aria-current="page"`) {
		t.Fatalf("%d %s", page.StatusCode, page.text())
	}
	for v, want := range map[string][]string{
		"8.1": {"PHP 8.1 End of life since 31 Dec 2025 , 8.1.34 , old.example Choose a newer version on the tab Settings of this site."},
		"8.2": {"PHP 8.2 Support ends soon Security support until 31 Dec 2026 , No sites", "Remove : PHP 8.2"},
		"8.4": {"PHP 8.4 Security support until 31 Dec 2028 , 8.4.29, package of 23 Dec 2026 , a.example , b.example 2 extensions: imagick and 1 that is always there"},
		"8.5": {"PHP 8.5 Security support until 31 Dec 2029 , No sites", "Remove : PHP 8.5"},
		"8.3": {"PHP 8.3 Security support until 31 Dec 2027 , No sites Install : PHP 8.3"},
		"7.4": {"PHP 7.4 End of life since 28 Nov 2022 , 7.4.33, package of 15 Dec 2026 , No sites Install : PHP 7.4"},
	} {
		for _, w := range want {
			if !strings.Contains(page.row(v), w) {
				t.Errorf("row of %s: %q lacks %q", v, page.row(v), w)
			}
		}
	}
	for v, not := range map[string]string{"8.4": "Remove : PHP", "8.1": "Remove : PHP", "8.5": "Install :", "8.3": "Remove", "8.2": "Choose a newer"} {
		if strings.Contains(page.row(v), not) {
			t.Errorf("row of %s: %q has %q", v, page.row(v), not)
		}
	}
	for v, action := range map[string]string{"8.3": "/php/install", "8.5": "/php/remove"} {
		if !strings.Contains(page.body, `action="`+action+`"`) || !strings.Contains(page.body, `value="`+v+`"`) {
			t.Errorf("no form %s for %s", action, v)
		}
	}
	if text := page.text(); !strings.Contains(text, "2 versions at their end of life PHP itself no longer supports them. Install one only for a site that does not work with a newer version. The maintainer of the packages still carries security fixes over to them from newer versions, without a promise. The day of the package says when it was last built. PHP 8.0 End of life since 26 Nov 2023 , No sites") || strings.Contains(page.body, "alert") || strings.Contains(text, "not known whether") {
		t.Errorf("%s", text)
	}
	if polled(page) != "" || strings.Contains(page.body, "/php/wait") {
		t.Error("the page waits although nothing is going on")
	}

	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, fmt.Errorf("hang up") })
	page = p.get("/php")
	wantText(t, "without the agent", page, "cannot reach its agent")
	if strings.Contains(page.body, `action="/php/`) {
		t.Errorf("offers to change what it does not know: %s", page.text())
	}
}

func TestInstallAndRemovePHP(t *testing.T) {
	p := phpPanel(t)
	p.activeSite("a.example", "php", "8.4")

	res := p.post("/php/install", "php", "8.3")
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	job := jobs[0]
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpPHPInstall || string(job.Payload) != `{"Version":"8.3"}` || job.Title != "Install PHP 8.3" {
		t.Fatalf("%d %+v", res.StatusCode, job)
	}
	p.wantAudit(fmt.Sprintf("admin | php.install | Install PHP 8.3 | %s | queued as job %d", clientIP, job.ID))

	// The page says that it runs, waits for it and does not offer it again.
	page := p.get("/php")
	wantText(t, "while it runs", page, "Install PHP 8.3", "Show progress")
	if row := page.row("8.3"); strings.Contains(row, "Install :") || !strings.Contains(row, "PHP 8.3 A job waits Security") {
		t.Errorf("row %q", row)
	}
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	page = p.get("/php")
	if row := page.row("8.3"); !strings.Contains(row, "PHP 8.3 Installing Security") {
		t.Errorf("row %q", row)
	}
	wait := fmt.Sprintf("/php/wait?job=%d-running", job.ID)
	if !strings.Contains(page.body, `hx-get="`+wait+`"`) {
		t.Errorf("the page does not wait: %s", page.body)
	}
	if res := p.get(wait, "HX-Request", "true"); res.StatusCode != 204 {
		t.Errorf("waiting: %d", res.StatusCode)
	}
	for _, res := range []response{p.post("/php/install", "php", "8.3"), p.post("/php/remove", "php", "8.3", codeField, p.code())} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "has not ended yet") {
			t.Errorf("a second job: %d %s", res.StatusCode, res.text())
		}
	}
	if err := p.Store.FinishJob(t.Context(), job.ID, store.JobSucceeded, "", p.time); err != nil {
		t.Fatal(err)
	}
	if res := p.get(wait, "HX-Request", "true"); res.Header.Get("HX-Refresh") != "true" {
		t.Errorf("after the end: %d %v", res.StatusCode, res.Header)
	}
	wantText(t, "job page", p.get(fmt.Sprintf("/jobs/%d", job.ID)), "Go to the page PHP")

	for _, bad := range []string{"", "9.0", "8.3; rm"} {
		if res := p.post("/php/install", "php", bad); res.StatusCode != 400 {
			t.Errorf("%q: %d %s", bad, res.StatusCode, res.text())
		}
	}

	// Removal is destructive, and refused at once for a version in use.
	n := p.jobs()
	res = p.post("/php/remove", "php", "8.4")
	if res.StatusCode != 409 || !strings.Contains(res.text(), "PHP 8.4 is used by a.example") {
		t.Errorf("in use: %d %s", res.StatusCode, res.text())
	}
	res = p.post("/php/remove", "php", "8.5")
	if res.StatusCode != 200 || !strings.Contains(res.text(), "Remove PHP") || !strings.Contains(res.text(), "removes PHP 8.5") || !strings.Contains(res.text(), "Packages that need this version go as well") || !res.inputs().Has(codeField) {
		t.Fatalf("no confirmation: %d %s", res.StatusCode, res.text())
	}
	if p.jobs() != n {
		t.Fatal("removed without a code")
	}
	res = p.post("/php/remove", "php", "8.5", codeField, p.code())
	jobs, err = p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if job = jobs[0]; !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpPHPRemove || string(job.Payload) != `{"Version":"8.5"}` {
		t.Fatalf("%d %+v", res.StatusCode, job)
	}
	p.wantAudit(fmt.Sprintf("admin | php.remove | Remove PHP 8.5 | %s | queued as job %d", clientIP, job.ID))
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	if row := p.get("/php").row("8.5"); !strings.Contains(row, "PHP 8.5 Removing Security") || strings.Contains(row, "Remove :") {
		t.Errorf("row %q", row)
	}
}

func TestPHPTab(t *testing.T) {
	p := phpPanel(t)
	site := p.activeSite("a.example", "php", "8.4")
	path := sitePath(site) + "/php"
	page := p.get(path)
	form := page.form(path)
	want := url.Values{
		"memory_mb": {"256"}, "upload_mb": {"64"}, "max_exec": {"60"}, "input_vars": {"3000"}, "max_children": {"5"},
		"version": {p.version()},
	}
	if !reflect.DeepEqual(form, want) {
		t.Errorf("form %v, want %v", form, want)
	}
	wantText(t, "tab", page, "From 64 to 4096", "From 1 to 2048", "From 10 to 3600", "From 1000 to 100000", "From 1 to 200", "PHP 8.4")
	if strings.Contains(page.text(), "that a site can have") {
		t.Errorf("a warning although 5 x 256 MB fit: %s", page.text())
	}

	// Values outside the ranges are errors at their fields, which keep them.
	for field, bad := range map[string]string{"memory_mb": "63", "upload_mb": "2049", "max_exec": "9", "input_vars": "many", "max_children": ""} {
		sent := p.get(path).form(path)
		sent.Set(field, bad)
		res := p.submit(path, sent)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt(field), "Enter a whole number from") {
			t.Errorf("%s=%q: %d %q", field, bad, res.StatusCode, res.errorAt(field))
		}
		if got := res.form(path); !reflect.DeepEqual(got, sent) {
			t.Errorf("%s: form %v, want %v", field, got, sent)
		}
	}
	if p.jobs() != 1 {
		t.Fatal("a refused form started a job")
	}

	sent := p.get(path).form(path)
	for field, value := range map[string]string{"memory_mb": "1024", "upload_mb": " 512 ", "max_exec": "300", "input_vars": "5000", "max_children": "10"} {
		sent.Set(field, value)
	}
	const tooMuch = "10 processes of 1024 MB each can use 10240 MB, more than the 1475 MB that a site can have (75% of the memory of this server)"
	// Asked for once, with everything as it was typed.
	res := p.submit(path, sent)
	wantText(t, "asks first", res, tooMuch, "Save anyway")
	asked := res.form(path)
	if res.StatusCode != 200 || p.jobs() != 1 || asked.Get("accept_memory") == "" {
		t.Fatalf("%d, %d jobs, %v", res.StatusCode, p.jobs(), asked)
	}
	for field := range sent {
		if asked.Get(field) != sent.Get(field) {
			t.Errorf("%s: %q, typed %q", field, asked.Get(field), sent.Get(field))
		}
	}
	// Other values are asked about again.
	more := res.form(path)
	more.Set("max_children", "11")
	if res := p.submit(path, more); res.StatusCode != 200 || p.jobs() != 1 {
		t.Fatalf("saved without asking: %d", res.StatusCode)
	}
	res = p.submit(path, asked)
	changed := p.site()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", changed.Job.ID)) {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if php := changed.Spec.PHP; php.MemoryMB != 1024 || php.UploadMB != 512 || php.MaxExecSec != 300 || php.MaxInputVars != 5000 || php.MaxChildren != 10 || php.Version != version("8.4") {
		t.Errorf("%+v", php)
	}
	p.wantAudit(fmt.Sprintf("admin | site.apply | Change the PHP limits of a.example | %s | queued as job %d", clientIP, changed.Job.ID))
	p.finish(store.JobSucceeded, "")
	// A warning, which does not stop anything.
	wantText(t, "warning", p.get(path), "10 processes of 1024 MB each can use 10240 MB, more than the 1475 MB that a site can have (75% of the memory of this server)")

	// Another tab has changed the site meanwhile.
	res = p.submit(path, sent)
	if res.StatusCode != 409 || !strings.Contains(res.text(), "changed meanwhile") || res.form(path).Get("version") != p.version() {
		t.Errorf("stale: %d %s", res.StatusCode, res.text())
	}
	sent = p.get(path).form(path)
	sent.Set("version", "1")
	sent.Set("memory_mb", "128")
	if res = p.submit(path, sent); !strings.Contains(res.errorAt("memory_mb"), "Your form had: 128") {
		t.Errorf("stale: %q", res.errorAt("memory_mb"))
	}
	sent.Set("memory_mb", " ")
	if res = p.submit(path, sent); res.errorAt("memory_mb") != "Your form had nothing here." {
		t.Errorf("stale, without a value: %q", res.errorAt("memory_mb"))
	}
	sent.Set("memory_mb", "128")

	// While a job runs, nothing can be changed.
	first := p.get(path).form(path)
	first.Set("memory_mb", "128")
	p.submit(path, first)
	page = p.get(path)
	if f := page.form(path); len(f) != 0 {
		t.Errorf("can be edited: %v", f)
	}
	sent.Set("version", p.version())
	sent.Set("upload_mb", "777")
	res = p.submit(path, sent)
	if res.StatusCode != 409 || !strings.Contains(res.text(), "nothing was saved") {
		t.Errorf("working: %d %s", res.StatusCode, res.text())
	}
	if got := res.form(path); got.Get("upload_mb") != "777" || got.Get("memory_mb") != "128" {
		t.Errorf("working: what was typed is gone: %v", got)
	}
}

func TestTheMemoryWarningIsAboutWhatIsTyped(t *testing.T) {
	p := phpPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/php"
	sent := p.get(path).form(path)
	sent.Set("memory_mb", "4096")
	sent.Set("upload_mb", "0")
	res := p.submit(path, sent)
	if res.StatusCode != 422 {
		t.Fatalf("%d", res.StatusCode)
	}
	wantText(t, "with a wrong field", res, "5 processes of 4096 MB each can use 20480 MB")

	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpSiteStatus {
			return p.siteState(req), nil
		}
		return api.ServerStatus{}, nil
	})
	wantText(t, "unknown memory", p.get(path), "could not be checked")
}

func TestASettingsFormKeepsWhatWasTyped(t *testing.T) {
	p := phpPanel(t)
	p.createSite("domain", "a.example") // its job waits
	site := p.site()
	path := sitePath(site) + "/settings"
	res := p.post(path, "version", p.version(), "kind", "php", "php", "8.5", "public_dir", "typed/dir", "aliases", "typed.example", "enabled", "on")
	if res.StatusCode != 409 {
		t.Fatalf("working: %d", res.StatusCode)
	}
	if got := res.form(path); got.Get("public_dir") != "typed/dir" || got.Get("aliases") != "typed.example" || got.Get("php") != "8.5" {
		t.Errorf("working: %v", got)
	}

	// A deletion that has begun locks the site.
	p.finish(store.JobSucceeded, "")
	p.post(sitePath(site)+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
	p.finish(store.JobFailed, "half way")
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpSiteStatus:
			return api.SiteState{Exists: true, Deleting: true}, nil
		case api.OpServerStatus:
			return api.ServerStatus{MemoryMB: 1967}, nil
		}
		return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
	})
	res = p.post(path, "version", p.version(), "kind", "php", "php", "8.4", "public_dir", "typed/dir")
	if res.StatusCode != 409 || res.inputs().Get("public_dir") != "typed/dir" {
		t.Errorf("locked settings: %d %v", res.StatusCode, res.inputs())
	}
	res = p.post(sitePath(site)+"/php", "version", p.version(), "memory_mb", "999")
	if res.StatusCode != 409 || res.inputs().Get("memory_mb") != "999" {
		t.Errorf("locked PHP tab: %d %v", res.StatusCode, res.inputs())
	}
}

func TestRepairPHP(t *testing.T) {
	p := phpPanel(t)
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		return api.PHPList{
			Versions: []ident.PHPVersion{version("8.4"), version("8.5")},
			Broken:   []ident.PHPVersion{version("8.3"), version("8.4")},
		}, nil
	})
	page := p.get("/php")
	for v, repair := range map[string]bool{"8.3": true, "8.4": true, "8.5": false} {
		if got := strings.Contains(page.text(), "PHP "+v+" is not complete. Packages are missing or half installed. Repair : PHP "+v); got != repair || strings.Contains(page.row(v), "Not complete") != repair {
			t.Errorf("%s: %s", v, page.text())
		}
	}
	if form := page.form("/php/install"); !slices.Equal(form["repair"], []string{"1", "1"}) || !slices.Contains(form["php"], "8.4") || strings.Contains(page.row("8.3"), "Install :") || strings.Contains(page.row("8.4"), "/php/extensions/") {
		t.Errorf("%v %s", form, page.text())
	}
	res := p.post("/php/install", "php", "8.4", "repair", "1")
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 303 || jobs[0].Op != api.OpPHPInstall || jobs[0].Title != "Repair PHP 8.4" {
		t.Errorf("%d %+v", res.StatusCode, jobs[0])
	}
}

func TestPHPTabIsOnlyForPHP(t *testing.T) {
	p := phpPanel(t)
	site := p.activeSite("a.example", "kind", "static")
	if res := p.get(sitePath(site)); strings.Contains(res.body, `href="`+sitePath(site)+`/php"`) {
		t.Errorf("a static site has the tab: %s", res.body)
	}
	if res := p.get(sitePath(site) + "/php"); res.StatusCode != 404 {
		t.Errorf("%d", res.StatusCode)
	}
	if res := p.post(sitePath(site)+"/php", "version", p.version()); res.StatusCode != 404 {
		t.Errorf("%d", res.StatusCode)
	}
}

func TestSitesWarnAboutAnUnsupportedPHP(t *testing.T) {
	p := phpPanel(t)
	old := p.activeSite("old.example", "php", "8.1")
	soon := p.activeSite("soon.example", "php", "8.2")
	p.wantRow(old, "PHP", "End of life", "PHP itself has not supported it since 31 Dec 2025")
	wantText(t, "the tab PHP", p.get(sitePath(old)+"/php"), "End of life", "PHP itself has not supported it since 31 Dec 2025")
	list := p.get("/sites")
	if n := strings.Count(list.text(), "end of life"); n != 1 {
		t.Errorf("%d warnings in the list: %s", n, list.text())
	}
	if row := p.overviewRow(soon, "PHP"); row == "" || strings.Contains(row, "End of life") || !strings.Contains(row, "Support ends soon") {
		t.Errorf("warns too early: %s", row)
	}
	// The last day of support is one with fixes.
	p.time = time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return p.time }
	if unsupported(version("8.2"), p.time) {
		t.Error("warns on the last day")
	}
	if !unsupported(version("8.2"), p.time.Add(2*time.Hour)) {
		t.Error("does not warn after the last day")
	}
}

func TestPHPExtensions(t *testing.T) {
	p := phpPanel(t)
	p.activeSite("b.example", "php", "8.4")
	p.activeSite("a.example", "php", "8.4")
	p.activeSite("other.example", "php", "8.5")
	page := p.get("/php")
	// 8.4 has imagick, and what is known of 8.1 is not enough to change anything.
	changes := func(page response) map[string]string {
		found := map[string]string{}
		for _, what := range []string{"add", "remove"} {
			for form := range page.forms("/php/extensions/" + what) {
				fields := map[string]string{}
				for n := range form.Descendants() {
					fields[attr(n, "name")] = attr(n, "value")
				}
				found[fields["php"]+" "+what] = strings.TrimSpace(found[fields["php"]+" "+what] + " " + fields["extension"])
			}
		}
		return found
	}
	if got, want := changes(page), map[string]string{"8.5 add": "apcu gmp imagick ldap mongodb pgsql soap", "8.4 add": "apcu gmp ldap mongodb pgsql soap", "8.4 remove": "imagick"}; !reflect.DeepEqual(got, want) {
		t.Errorf("to change: %v", got)
	}
	wantText(t, "page", page, "Remove : imagick, PHP 8.4", "Add : soap, PHP 8.5", "A new version begins without the extensions")

	jobs := p.jobs()
	question := p.post("/php/extensions/add", "php", "8.4", "extension", "soap")
	wantText(t, "question", question, "Add the extension", "adds the extension soap to PHP 8.4. soap: Talks to web services", "SSH sessions: a.example and b.example.", "restarted one after the other", "cron jobs, programs and SSH sessions")
	if !strings.Contains(question.body, "<li><strong>soap:</strong> Talks to web services") {
		t.Error("what the extension is does not stand out as a point")
	}
	if strings.Contains(question.text(), "other.example") || strings.Contains(question.text(), "accept uploads") || p.jobs() != jobs {
		t.Errorf("%d jobs: %s", p.jobs(), question.text())
	}
	res := p.confirm(question)
	job, payload := lastJobOf(t, p)
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpPHPExtensionAdd || payload != `{"Version":"8.4","Extension":"soap"}` || job.Title != "Add the extension soap to PHP 8.4" {
		t.Fatalf("%d %+v %s", res.StatusCode, job, payload)
	}
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	page = p.get("/php")
	wantText(t, "while it runs", page, "Add the extension soap to PHP 8.4: this job has not ended yet. Show progress", "PHP 8.4 Changing its extensions")
	if got := changes(page); len(got) != 1 || got["8.5 add"] == "" {
		t.Errorf("to change: %v", got)
	}
	for _, path := range []string{"/php/extensions/add", "/php/extensions/remove", "/php/install"} {
		if res := p.post(path, "php", "8.4", "extension", "gmp"); res.StatusCode != 409 || !strings.Contains(res.text(), "has not ended yet") {
			t.Errorf("%s, a second job: %d", path, res.StatusCode)
		}
	}
	if err := p.Store.FinishJob(t.Context(), job.ID, store.JobSucceeded, "", p.time); err != nil {
		t.Fatal(err)
	}
	wantText(t, "job", p.get(fmt.Sprintf("/jobs/%d", job.ID)), "Go to the page PHP")

	wantText(t, "what uploads mean", p.post("/php/extensions/add", "php", "8.5", "extension", "imagick"), "other.example", "accepts uploads", "PDF")
	wantText(t, "without sites", p.post("/php/extensions/add", "php", "8.2", "extension", "gmp"), "No site uses PHP 8.2 right now")

	question = p.post("/php/extensions/remove", "php", "8.4", "extension", "imagick")
	wantText(t, "removal", question, "Remove the extension", "removes the extension imagick from PHP 8.4", "from then on: a.example and b.example.", "lose it", "show errors")
	p.confirm(question)
	if job, payload := lastJobOf(t, p); job.Op != api.OpPHPExtensionRemove || payload != `{"Version":"8.4","Extension":"imagick"}` || job.Title != "Remove the extension imagick from PHP 8.4" {
		t.Errorf("%+v %s", job, payload)
	}

	for _, fields := range [][]string{{"php", "8.5", "extension", "xdebug"}, {"php", "8.5"}, {"php", "8.5", "extension", "soap php8.5-xdebug"}, {"php", "9.0", "extension", "soap"}} {
		for _, path := range []string{"/php/extensions/add", "/php/extensions/remove"} {
			if res := p.post(path, fields...); res.StatusCode != 400 {
				t.Errorf("%s %q: %d", path, fields, res.StatusCode)
			}
		}
	}
}

func lastJobOf(t *testing.T, p *panel) (store.Job, string) {
	t.Helper()
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return jobs[0], string(jobs[0].Payload)
}

// Each one says what it is for.
func TestEveryExtensionIsDescribed(t *testing.T) {
	for _, extension := range ident.PHPExtensions() {
		if text := texts.InEnglish(aboutExtension[extension.String()]); !strings.HasSuffix(text, ".") {
			t.Errorf("%s: %q", extension, text)
		}
	}
	if len(aboutExtension) != len(ident.PHPExtensions()) {
		t.Error("one is described that cannot be added")
	}
}

// phpServer has the page show what a server has.
func phpServer(t *testing.T, list *api.PHPList) *panel {
	t.Helper()
	p := phpPanel(t)
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpPHPList:
			if list == nil {
				return nil, fmt.Errorf("hang up")
			}
			return *list, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		}
		return nil, nil
	})
	return p
}

func TestWhatPeopleHaveToKnowAboutGhostscript(t *testing.T) {
	list := &api.PHPList{Versions: []ident.PHPVersion{version("8.6")}, Extensions: map[string][]string{"8.6": {"mysql"}}, GhostscriptKnown: true}
	p := phpServer(t, list)
	const without, with = "It cannot read PDF files here", "Ghostscript is installed on this server"
	add := func() response { return p.post("/php/extensions/add", "php", "8.6", "extension", "imagick") }
	for _, tt := range []struct {
		there     bool
		want, not string
	}{{false, without, with}, {true, with, without}} {
		p.mu.Lock() // the agent of the test answers with it
		list.Ghostscript = tt.there
		p.mu.Unlock()
		if text := add().text(); !strings.Contains(text, tt.want) || strings.Contains(text, tt.not) {
			t.Errorf("%v: %s", tt.there, text)
		}
		if row := p.get("/php").row("8.6"); strings.Contains(row, with) != tt.there || strings.Contains(row, "Warning: 1 extension: imagick") {
			t.Errorf("%v: %s", tt.there, row)
		}
	}
	p.mu.Lock()
	list.Extensions["8.6"] = []string{"imagick"}
	p.mu.Unlock()
	wantText(t, "a version that has it", p.get("/php").element("php-8.6"), "Warning: 1 extension: imagick : PHP 8.6")
	p.mu.Lock()
	list.Ghostscript, list.GhostscriptKnown = false, false
	p.mu.Unlock()
	const unknown = "It is not known whether Ghostscript is on this server. If it is, ImageMagick runs it"
	row := p.get("/php").row("8.6")
	if question := add().text(); !strings.Contains(question, unknown) || strings.Contains(question, without) || !strings.Contains(row, "Warning: 1 extension: imagick") || !strings.Contains(row, unknown) {
		t.Errorf("not known: %s, %s", question, row)
	}
	// It is about no other extension.
	if strings.Count(row, "Ghostscript") != 1 || strings.Count(row, "Security holes") != 1 {
		t.Errorf("%s", row)
	}
	p = phpServer(t, nil)
	if res := add(); res.StatusCode != 503 {
		t.Errorf("not known: %d %s", res.StatusCode, res.text())
	}
	if res := p.post("/php/extensions/add", "php", "8.6", "extension", "soap"); res.StatusCode != 200 {
		t.Errorf("for another one nobody has to know it: %d", res.StatusCode)
	}
}

func TestSitesThatHaveNotStartedAgain(t *testing.T) {
	list := &api.PHPList{Versions: []ident.PHPVersion{version("8.4"), version("8.6")}, Extensions: map[string][]string{"8.6": {"soap"}, "8.4": {"soap"}},
		Outdated: map[string][]string{"8.6": {"a.example", "b.example"}}}
	p := phpServer(t, list)
	const text = "Not all sites with PHP 8.6 use its extensions yet: a.example and b.example."
	wantText(t, "page", p.get("/php"), text, "Restart their PHP on the page Server")
	if strings.Contains(p.get("/php").text(), "sites with PHP 8.4 use") {
		t.Error("the other version")
	}
	// The job itself restarts them.
	p.confirm(p.post("/php/extensions/add", "php", "8.6", "extension", "gmp"))
	if strings.Contains(p.get("/php").text(), "Not all sites") {
		t.Error("said while a job is at it")
	}
	p.finish(store.JobInterrupted, "")
	job, _ := lastJobOf(t, p)
	wantText(t, "interrupted", p.get(fmt.Sprintf("/jobs/%d", job.ID)), "Check the result", "some sites may not have been restarted", "the page PHP names them")
	// A stopped agent that can still answer ends it as failed.
	p.confirm(p.post("/php/extensions/add", "php", "8.6", "extension", "gmp"))
	p.finish(store.JobFailed, "the operation failed")
	job, _ = lastJobOf(t, p)
	wantText(t, "failed", p.get(fmt.Sprintf("/jobs/%d", job.ID)), "some sites may not have been restarted")
	for _, start := range []func(){
		func() { p.post("/php/install", "php", "8.3") },
		func() { p.confirm(p.post("/php/extensions/remove", "php", "8.6", "extension", "soap")) },
	} {
		start()
		p.finish(store.JobInterrupted, "")
		job, _ = lastJobOf(t, p)
		if res := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(res.text(), "Check the result") || strings.Contains(res.text(), "may not have been restarted") {
			t.Errorf("%s: %s", job.Title, res.text())
		}
	}
}

// What the tab says about PHP on the server.
const (
	phpInForce    = "Settings in force PHP of this site runs with what is saved here."
	phpMissing    = "Missing The server does not have this site."
	phpDown       = "Does not run PHP of this site does not run, so the site shows only errors. The page Server can start it."
	phpFailed     = "Not certain The last job of this site failed or was interrupted."
	phpChanged    = "Not certain Something of this site is not as the panel left it, or needs you. The overview says what."
	phpNotKnown   = "Not known The server agent could not check this. The reason is in the log of the panel. So it is not known whether PHP of this site runs with what is saved here."
	phpNotRunning = "Not certain The server does not say that PHP of this site runs."
	phpOtherJob   = "Not certain A job of this site has not ended yet, and it is about something else than its settings."
	phpOff        = "Turned off The site is disabled, so its PHP does not run."
	phpWaits      = "Settings not in force yet A job of this site has not ended yet. What was saved counts once it has."
	phpOthers     = "Other settings in force The server still has: Processes: 7."
	phpApply      = " The overview of the site applies the settings of the panel again."
)

// Everything that is known is said, the worst first, and "Settings in force" is only there if there is nothing.
func TestWhetherTheLimitsAreInForce(t *testing.T) {
	p := phpPanel(t)
	site := p.activeSite("a.example", "php", "8.4")
	path := sitePath(site) + "/php"
	var state api.SiteState
	var record *api.SiteSpec
	var fails []string
	another, last := domain("b.example"), domain("c.example")
	locked, runs := false, api.ServiceRuns
	answer := func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch {
		case slices.Contains(fails, op):
			return nil, rpc.Failed("no", nil)
		case op == api.OpServiceList:
			return api.ServiceList{Services: []api.ServiceState{{ServiceRef: api.ServiceRef{Name: api.ServiceNginx}, State: api.ServiceRuns}, {ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &another}, State: api.ServiceFailed},
				{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: runs}, {ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &last}, State: api.ServiceStopped}}}, nil
		case op == api.OpSiteCheck && locked:
			return api.SiteCheck{Sites: []api.CheckedSite{}}, nil // the server has lost it
		case op == api.OpSiteStatus:
			return state, nil
		case op == api.OpSiteList && record == nil:
			return api.SiteList{Sites: []api.SiteRecord{}}, nil
		case op == api.OpSiteList:
			return api.SiteList{Sites: []api.SiteRecord{{Spec: *record}}}, nil
		}
		return nil, nil
	}
	// look compares the whole row. Each change begins with a server on which all is well.
	look := func(name string, change func(), wants ...string) {
		t.Helper()
		copied, php := site.Spec, *site.Spec.PHP
		copied.PHP = &php
		state, record, fails, locked, runs = api.SiteState{Exists: true}, &copied, nil, false, api.ServiceRuns
		change()
		p.setAgent(answer)
		text := p.get(path).text()
		_, row, _ := strings.Cut(text, " On the server ")
		row, _, _ = strings.Cut(row, " Limits Memory limit (MB)")
		if want := strings.Join(wants, " "); row != want {
			t.Errorf("%s:\n%s\nwant\n%s", name, row, want)
		}
	}
	look("in order", func() {}, phpInForce)

	some := []string{"x"}
	for name, change := range map[string]func(){ // nil for what says nothing about PHP and its limits
		"Exists": func() { state.Exists = false }, "Busy": func() { state.Busy = true }, "Deleting": func() { state.Deleting = true },
		"Drift": func() { state.Drift = some }, "ByHand": func() { state.ByHand = some }, "Attention": func() { state.Attention = "x" },
		"OfServer": nil, "Applied": nil, "Empty": nil, "Warnings": nil,
	} {
		if _, ok := reflect.TypeFor[api.SiteState]().FieldByName(name); !ok {
			t.Errorf("there is no %s any more", name)
		}
		if change != nil {
			look(name, change, phpChanged)
		}
	}
	if n := reflect.TypeFor[api.SiteState]().NumField(); n != 10 {
		t.Errorf("api.SiteState has %d fields: what does the page say if the new one is bad?", n)
	}
	for _, op := range []string{api.OpSiteList, api.OpSiteStatus, api.OpServiceList} {
		look("no "+op, func() { fails = []string{op} }, phpNotKnown)
	}
	others, drift := func() { record.PHP.MaxChildren = 7 }, func() { state.Drift = some }
	for _, state := range []string{api.ServiceStopped, api.ServiceFailed, api.ServiceOff, api.ServiceMissing} {
		look(state, func() { runs = state }, phpDown)
		look(state+", others", func() { runs = state; others() }, phpDown, phpOthers+phpApply)
		look(state+", changed", func() { runs = state; drift() }, phpDown, phpChanged)
		look(state+", no state", func() { runs = state; fails = []string{api.OpSiteStatus} }, phpDown, phpNotKnown)
		look(state+", no list", func() { runs = state; fails = []string{api.OpSiteList} }, phpDown, phpNotKnown)
		look(state+", off", func() { runs = state; record.Enabled = false }, phpOff)
	}
	look("starting", func() { runs = api.ServiceStarting }, phpNotRunning)
	look("not listed", func() { runs = "" }, phpNotRunning)
	look("others, no state", func() { others(); fails = []string{api.OpSiteStatus} }, phpOthers+phpApply, phpNotKnown)
	look("others, nothing else", func() { others(); fails = []string{api.OpSiteStatus, api.OpServiceList} }, phpOthers+phpApply, phpNotKnown)
	look("others, changed", func() { others(); drift() }, phpOthers+phpApply, phpChanged)
	look("others, off", func() { others(); record.Enabled = false }, phpOthers+phpApply, phpOff)
	look("off, changed", func() { record.Enabled = false; drift() }, phpChanged, phpOff)
	look("off, in no list", func() { record.Enabled, runs = false, "" }, phpOff)
	look("gone", func() { record, locked, runs, state.Exists = nil, true, "", false }, phpMissing)
	look("not in the list", func() { record = nil }, phpChanged)
	look("without PHP", func() { record.PHP = nil }, "None yet The site has no PHP on the server yet. Its overview applies the settings of the panel.")
	look("more than one", func() {
		record.PHP.Version, record.PHP.MemoryMB, record.PHP.MaxChildren = version("8.3"), 128, 7
	}, "Other settings in force The server still has: PHP 8.3, Memory limit (MB): 128 and Processes: 7."+phpApply)
	for _, limit := range phpLimits {
		look(limit.name, func() { *limit.value(record.PHP)-- }, fmt.Sprintf("Other settings in force The server still has: %s: %d.%s", texts.InEnglish(limit.label), *limit.value(site.Spec.PHP)-1, phpApply))
	}

	form := p.get(path).form(path)
	form.Set("upload_mb", "65")
	if res := p.submit(path, form); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	look("waits for a change", func() {}, "Other settings in force The server still has: Largest upload (MB): 64.", phpWaits)
	site = p.site()
	look("waits", func() {}, phpWaits)
	look("waits, no list", func() { fails = []string{api.OpSiteList} }, phpNotKnown, phpWaits)
	look("waits, others", others, phpOthers, phpWaits)
	look("waits, down", func() { runs = api.ServiceFailed }, phpDown, phpWaits)
	look("waits, down, others", func() { runs = api.ServiceStopped; others() }, phpDown, phpOthers, phpWaits)
	look("waits, changed", drift, phpChanged, phpWaits)
	look("waits, without PHP", func() { record.PHP = nil }, "None yet The site has no PHP on the server yet.", phpWaits)
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	site = p.site()
	look("runs, PHP restarts", func() { runs = api.ServiceStopped; state.Busy = true }, phpWaits)
	look("runs, others", others, phpOthers, phpWaits)
	if err := p.Store.FinishJob(t.Context(), site.Job.ID, store.JobFailed, "no", p.time); err != nil {
		t.Fatal(err)
	}
	site = p.site()
	look("failed", func() {}, phpFailed)
	look("failed, no state", func() { fails = []string{api.OpSiteStatus} }, phpFailed, phpNotKnown)
	look("failed, others", others, phpOthers+phpApply, phpFailed)
	look("failed, down", func() { runs = api.ServiceFailed }, phpDown, phpFailed)
	look("failed, all of it", func() { runs = api.ServiceFailed; others(); drift(); fails = []string{api.OpSiteStatus} }, phpDown, phpOthers+phpApply, phpFailed, phpNotKnown)
	look("lost, others", func() { others(); locked = true }, phpOthers, phpFailed)
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, site.Version(), "Delete it", 0, p.time); err != nil {
		t.Fatal(err)
	}
	site = p.site()
	look("is deleted", func() {}, phpOtherJob)
	look("is deleted, down", func() { runs = api.ServiceFailed }, phpDown, phpOtherJob)
}

// A site that is about to be created is not missing.
func TestPHPOfASiteThatIsNotThereYet(t *testing.T) {
	p := phpPanel(t)
	p.createSite("domain", "a.example", "php", "8.4")
	p.setAgent(lost(func(string) (any, error) { return nil, nil }))
	path := sitePath(p.site()) + "/php"
	if text := p.get(path).text(); !strings.Contains(text, "On the server "+phpWaits) || strings.Contains(text, phpMissing) {
		t.Error(text)
	}
	p.finish(store.JobFailed, "no")
	wantText(t, "failed", p.get(path), "On the server "+phpMissing+" "+phpFailed)
}

func TestTheColorsOfPHP(t *testing.T) {
	site := store.Site{Spec: api.SiteSpec{Domain: domain("a.example"), Enabled: true, PHP: &api.PHPSpec{}}, Job: store.Job{NewJob: store.NewJob{Op: api.OpSiteApply}, Status: store.JobSucceeded}}
	well := phpFacts{Site: site, Record: &site.Spec, State: &api.SiteState{Exists: true}, Service: api.ServiceRuns}
	for class, change := range map[string]func(facts *phpFacts){
		"status-green":     func(*phpFacts) {},
		"status-red":       func(f *phpFacts) { f.Service = api.ServiceFailed },
		"status-orange":    func(f *phpFacts) { f.State = &api.SiteState{} },
		"status-secondary": func(f *phpFacts) { f.Errors = []error{errors.New("x")} },
		"status-blue":      func(f *phpFacts) { f.Site.Job.Status = store.JobQueued },
	} {
		facts := well
		change(&facts)
		if states := phpStates(facts); len(states) != 1 || states[0].Class != class {
			t.Errorf("%+v, want %s", states, class)
		}
	}
}

func TestTheTabSaysUntilWhenAVersionIsSupported(t *testing.T) {
	p := phpPanel(t)
	for _, tt := range []struct{ version, want string }{
		{"8.1", "PHP 8.1 End of life PHP itself has not supported it since 31 Dec 2025. Change to a newer version."},
		{"8.2", "PHP 8.2 Support ends soon After 31 Dec 2026 PHP itself no longer supports it. Change to a newer version before that."},
		{"8.4", "PHP 8.4 Security support until 31 Dec 2028 Change"},
	} {
		site := p.activeSite("a"+strings.ReplaceAll(tt.version, ".", "-")+".example", "php", tt.version)
		wantText(t, tt.version, p.get(sitePath(site)+"/php"), tt.want)
	}
}

// The last day of support is one with fixes, as on the page PHP.
func TestTheLastDayOfSupport(t *testing.T) {
	last := version("8.2").EOL()
	for at, want := range map[time.Time]string{
		last.AddDate(0, -soonMonths, -1): "", last.AddDate(0, -soonMonths, 0): "Support ends soon", last: "Support ends soon", last.Add(day - time.Second): "Support ends soon", last.Add(day): "End of life",
	} {
		got := ""
		if label := phpSupport(version("8.2"), at).Label; label != nil {
			got = texts.InEnglish(label)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", at, got, want)
		}
	}
}

func TestThePHPTabInAnotherLanguage(t *testing.T) {
	for name, tt := range map[string]struct {
		version string
		change  func(p *panel, answers map[string]any)
	}{
		"in order":  {"8.4", func(*panel, map[string]any) {}},
		"over":      {"8.1", func(_ *panel, answers map[string]any) { answers[api.OpServerStatus] = api.ServerStatus{} }},
		"ends soon": {"8.2", func(p *panel, _ map[string]any) { p.requestPHP("upload_mb", "65") }},
		"failed":    {"8.4", func(p *panel, _ map[string]any) { p.requestPHP("upload_mb", "65"); p.finish(store.JobFailed, "no") }},
		"no answer": {"8.4", func(_ *panel, answers map[string]any) { answers[api.OpSiteList] = rpc.Failed("no", nil) }},
		"gone": {"8.4", func(_ *panel, answers map[string]any) {
			answers[api.OpSiteList] = api.SiteList{Sites: []api.SiteRecord{}}
		}},
		"changed": {"8.4", func(_ *panel, answers map[string]any) {
			answers[api.OpSiteStatus] = api.SiteState{Exists: true, Drift: []string{"x"}}
		}},
		"others": {"8.4", func(p *panel, answers map[string]any) {
			answers[api.OpSiteList] = p.recordWith(func(spec *api.SiteSpec) { spec.PHP.MemoryMB = 1; spec.PHP.Version = version("8.3") })
		}},
		"without PHP": {"8.4", func(p *panel, answers map[string]any) {
			answers[api.OpSiteList] = p.recordWith(func(spec *api.SiteSpec) { spec.PHP = nil })
		}},
		"down": {"8.4", func(p *panel, answers map[string]any) { answers[api.OpServiceList] = p.servicesWith(api.ServiceFailed) }},
		"starting": {"8.4", func(p *panel, answers map[string]any) {
			answers[api.OpServiceList] = p.servicesWith(api.ServiceStarting)
		}},
		"waits, others": {"8.4", func(p *panel, answers map[string]any) {
			p.requestPHP("upload_mb", "65")
			answers[api.OpSiteList] = p.recordWith(func(spec *api.SiteSpec) { spec.PHP.MemoryMB = 1 })
		}},
		"off on a server": {"8.4", func(p *panel, answers map[string]any) {
			answers[api.OpSiteList] = p.recordWith(func(spec *api.SiteSpec) { spec.Enabled = false })
		}},
	} {
		p := phpPanel(t)
		tab := sitePath(p.activeSite("a.example", "php", tt.version)) + "/php"
		answers := map[string]any{api.OpServerStatus: api.ServerStatus{MemoryMB: 1967}, api.OpSiteStatus: api.SiteState{Exists: true}, api.OpServiceList: p.servicesWith(api.ServiceRuns)}
		tt.change(p, answers)
		p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
			if err, ok := answers[op].(error); ok {
				return nil, err
			}
			return answers[op], nil
		})
		p.speaks(anotherLanguage(t))
		limits := []string{"version", p.version(), "memory_mb", "4096", "upload_mb", "64", "max_exec", "60", "input_vars", "3000", "max_children"}
		for i, page := range []response{p.get(tab), p.post(tab, append(slices.Clone(limits), "5")...), p.post(tab, append(slices.Clone(limits), "1")...), p.post(tab, append(slices.Clone(limits), "many")...),
			p.post(tab, "version", "99", "input_vars", "1")} {
			if page.isQuestion() || page.StatusCode == 303 {
				continue // that page has tests of its own
			}
			if found := englishOn(page, "Change the PHP limits of a.example", "a.example", "PHP", "many", "no"); len(found) > 0 {
				t.Errorf("%s, %d: %d, in English: %q", name, i, page.StatusCode, found)
			}
		}
	}
}

// recordWith is what the server has of the only site, with one change.
func (p *panel) recordWith(change func(spec *api.SiteSpec)) api.SiteList {
	p.t.Helper()
	spec := p.site().Spec
	php := *spec.PHP
	spec.PHP = &php
	change(&spec)
	return api.SiteList{Sites: []api.SiteRecord{{Spec: spec}}}
}

// servicesWith is the PHP of the only site in a state.
func (p *panel) servicesWith(state string) api.ServiceList {
	p.t.Helper()
	domain := p.site().Spec.Domain
	return api.ServiceList{Services: []api.ServiceState{{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &domain}, State: state}}}
}

// requestPHP changes a limit of the only site, for which a job waits then.
func (p *panel) requestPHP(field, value string) {
	p.t.Helper()
	path := sitePath(p.site()) + "/php"
	form := p.get(path).form(path)
	form.Set(field, value)
	if res := p.submit(path, form); res.StatusCode != 303 {
		p.t.Fatalf("%d %s", res.StatusCode, res.text())
	}
}

// lost is what an agent says about a site that is gone from the server, but answers the rest itself.
func lost(answer func(op string) (any, error)) func(string, json.RawMessage, rpc.Progress) (any, error) {
	return func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
		}
		if op == api.OpSiteList {
			return api.SiteList{Sites: []api.SiteRecord{}}, nil
		}
		return answer(op)
	}
}

// asksForChanges reports whether a page asks which files somebody has changed by hand, which its forms write again.
func (r response) asksForChanges(site store.Site) bool {
	for n := range r.nodes() {
		if attr(n, "hx-get") == sitePath(site)+"/changed-by-hand" {
			return true
		}
	}
	return false
}

func TestWhatThePHPTabOffers(t *testing.T) {
	p := phpPanel(t)
	site := p.activeSite("a.example", "php", "8.4")
	tab := sitePath(site) + "/php"
	page := p.get(tab)
	wantText(t, "as it comes", page, "This restarts PHP of the site. Requests that it is answering have up to 10 seconds to end.", "The most memory that one request may use. From 64 to 4096.")
	if !page.asksForChanges(site) || !belowHeader(t, page).hasLink(sitePath(site)+"/settings") {
		t.Error("no way to the settings, or nobody hears of changes by hand")
	}
	p.setAgent(lost(func(string) (any, error) { return nil, nil }))
	page = p.get(tab)
	wantText(t, "lost", page, "The server does not have this site any more, so nothing about it can be changed.", "On the server "+phpMissing)
	if fields := page.form(tab); len(fields) > 0 {
		t.Errorf("can be used for a site that is lost: %v", fields)
	}
}
