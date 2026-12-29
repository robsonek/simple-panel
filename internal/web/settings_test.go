package web

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// unfolded reports whether the innermost part of a page that can be folded and has this field is open. A field that is in none
// is always to be seen.
func (r response) unfolded(field string) bool {
	for n := range r.nodes() {
		if attr(n, "name") != field {
			continue
		}
		for ; n != nil; n = n.Parent {
			if n.Data == "details" {
				return has(n, "open")
			}
		}
		return true
	}
	return false
}

// What is seldom changed is folded, and its line says how it is. Whatever is wrong or not as usual there is unfolded.
func TestWhatIsFoldedInTheFormsOfASite(t *testing.T) {
	p := sitesPanel(t)
	fresh, usual := p.get("/sites/new"), ident.DefaultPHP().String()
	wantText(t, "the usual case", fresh, "PHP "+usual+", and visitors see the directory public", "PHP "+usual+", and visitors see the directory current/public", "Visitors see the directory public")
	for _, field := range []string{"aliases", "php", "public_dir", "laravel_dir"} {
		if fresh.unfolded(field) {
			t.Errorf("a new site: %s is unfolded", field)
		}
	}
	for _, field := range []string{"domain", "kind", "proxy", "any_certificate"} {
		if !fresh.unfolded(field) {
			t.Errorf("a new site: %s is folded", field)
		}
	}
	if !strings.Contains(fresh.body, `<fieldset data-kinds="proxy"><p>The application behind a reverse proxy is no part of the site, so this does not restrict it.</p></fieldset>`) {
		t.Error("a reverse proxy: nothing about its application")
	}
	shown := func(page response) (lines []string) { // without the script
		for n := range page.nodes() {
			if n.Data == "span" && attr(n, "data-kinds") != "" && !has(n, "hidden") {
				lines = append(lines, attr(n, "data-kinds"))
			}
		}
		return lines
	}
	if lines := shown(fresh); !slices.Equal(lines, []string{"php wordpress"}) {
		t.Errorf("the line is for %q", lines)
	}
	for kind, want := range map[string]string{"php": "php wordpress", "wordpress": "php wordpress", "laravel": "laravel", "static": "static"} {
		if lines := shown(p.createSite("domain", "!", "kind", kind)); !slices.Equal(lines, []string{want}) {
			t.Errorf("%s: the line is for %q", kind, lines)
		}
	}
	for _, tt := range []struct {
		field, typed string
		fields       []string
	}{
		{"aliases", "x.example", []string{"domain", "!", "aliases", "x.example"}},
		{"aliases", "x y", []string{"domain", "a.example", "aliases", "x y"}},
		{"public_dir", "../x", []string{"domain", "a.example", "public_dir", "../x"}},
		{"public_dir", "web", []string{"domain", "!", "public_dir", "web"}},
		{"public_dir", "", []string{"domain", "!", "public_dir", ""}},
		{"laravel_dir", "public", []string{"domain", "!", "kind", "laravel", "laravel_dir", "public"}},
		{"php", "8.3", []string{"domain", "!", "php", "8.3"}},
	} {
		page := p.createSite(tt.fields...)
		if page.StatusCode != 422 || !page.unfolded(tt.field) || page.form("/sites").Get(tt.field) != tt.typed {
			t.Errorf("%q: %d, unfolded %v, %q", tt.fields, page.StatusCode, page.unfolded(tt.field), page.form("/sites").Get(tt.field))
		}
	}
	p.hasPHP()
	if page := p.get("/sites/new"); !page.unfolded("public_dir") || !strings.Contains(page.text(), "No PHP version is installed on this server.") || strings.Contains(page.text(), "PHP ,") {
		t.Errorf("without PHP: %s", page.text())
	}

	p.hasPHP("8.4", "8.5")
	site := p.activeSite("a.example")
	path := sitePath(site) + "/settings"
	page := p.get(path)
	for field, want := range map[string]bool{"aliases": true, "kind": false, "php": true, "public_dir": true, "enabled": true, "confirm_domain": false} {
		if page.unfolded(field) != want {
			t.Errorf("the settings: %s is unfolded: %v", field, !want)
		}
	}
	if page := p.change(page, path, "kind", "static", "aliases", "!"); !page.unfolded("kind") || page.form(path).Get("kind") != "static" {
		t.Error("another kind that was typed is folded")
	}
	if page := p.change(page, path, "kind", "x"); !page.unfolded("kind") || page.errorAt("kind") != "Choose what the site is." {
		t.Errorf("a wrong kind: %q", page.errorAt("kind"))
	}
	if page := p.change(page, sitePath(site)+"/delete", "confirm_domain", "b.example"); !page.unfolded("confirm_domain") || page.errorAt("confirm_domain") != "Enter a.example to delete this site." {
		t.Errorf("a wrong name: %q", page.errorAt("confirm_domain"))
	}
}

// A form in which nothing is changed asks nothing, and applies the settings as before.
func TestSettingsWithoutAChange(t *testing.T) {
	p := sitesPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/settings"
	if res := p.change(p.get(path), path); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// What has to be read before a site is turned off, and what does not end with it. The answer counts only for what was read.
func TestTheQuestionBeforeASiteIsTurnedOff(t *testing.T) {
	p := sitesPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/settings"
	page := p.get(path)
	question := p.change(page, path, "enabled", "-")
	wantText(t, "the question", question, "This changes a.example: Disabled: every request is answered with status 503. The PHP and the cron jobs of the site stop. Its programs have 30 seconds to finish what they are doing, and what takes longer is cut off. Its files stay. SSH goes on: its keys still let people in, and open sessions and tunnels to MariaDB go on. If somebody has broken in, also delete the keys on the tab SSH.")
	if question.inputs().Has(codeField) {
		t.Error("it takes a code")
	}
	form := question.form(path)
	form.Set("aliases", "")
	if res := p.submit(path, form); res.StatusCode != 409 || !strings.Contains(res.text(), "What this does has changed since you have read it.") || !strings.Contains(res.text(), "No longer its names: www.a.example.") {
		t.Errorf("something else than what was read: %d %s", res.StatusCode, res.text())
	}
	form = question.form(path)
	form.Set("public_dir", "")
	if res := p.submit(path, form); res.StatusCode != 409 || !res.inputs().Has(codeField) || !strings.Contains(res.text(), "Everybody can see what is in /var/www/a.example,") {
		t.Errorf("something that opens the site: %d %s", res.StatusCode, res.text())
	}
	if !p.site().Spec.Enabled {
		t.Error("it is off already")
	}
	if res := p.agree(question); res.StatusCode != 303 || p.site().Spec.Enabled {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	static, proxy := p.activeSite("b.example", "kind", "static"), p.activeSite("c.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	for site, says := range map[int64]string{static.ID: "The cron jobs of the site stop. Its files stay. SSH goes on:", proxy.ID: "The cron jobs of the site stop. Its files stay, and the application at http://127.0.0.1:3000 goes on. SSH goes on:"} {
		path := fmt.Sprintf("/sites/%d/settings", site)
		wantText(t, "without PHP", p.change(p.get(path), path, "enabled", "-"), says)
	}
}

// The tab where the version is changed says why that is needed.
func TestTheSettingsSayThatAVersionIsOld(t *testing.T) {
	p := phpPanel(t)
	old, fine := p.activeSite("old.example", "php", "8.1"), p.activeSite("fine.example", "php", "8.4")
	const says = "PHP 8.1 has had no security fixes since 31 Dec 2025. Choose a newer one."
	if wantText(t, "old", p.get(sitePath(old)+"/settings"), says); strings.Contains(p.get(sitePath(fine)+"/settings").text(), "no security fixes") {
		t.Error("a version with fixes is said to have none")
	}
}

// The two pages with the form of a site come from the files, after every mistake as well.
func TestTheFormsOfASiteInAnotherLanguage(t *testing.T) {
	english := anotherLanguage(t)
	refused := 0
	for name, change := range map[string]func(p *calmSite){
		"in order": func(*calmSite) {},
		"no agent": func(p *calmSite) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.ErrNotConnected })
		},
		"no PHP":     func(p *calmSite) { p.silence[api.OpPHPList] = rpc.Failed("no", nil) },
		"no rules":   func(p *calmSite) { p.status.NetworkProblem = "The kernel has no nf_tables" },
		"by hand":    func(p *calmSite) { p.state.ByHand = []string{"/etc/x"} },
		"missing":    func(p *calmSite) { p.state, p.broken["shop.example"] = api.SiteState{}, "gone" },
		"old PHP":    func(p *calmSite) { p.time = time.Date(2029, 1, 2, 0, 0, 0, 0, time.UTC); p.signIn() },
		"a job runs": func(p *calmSite) { p.applies() },
		"a deletion has failed": func(p *calmSite) {
			if _, err := p.Store.DeleteSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobFailed, "no")
			p.silence[api.OpSiteStatus] = rpc.Failed("no", nil)
		},
	} {
		p := newCalmSite(t)
		change(p)
		path := sitePath(p.site)
		pages := map[string]response{"settings": p.get(path + "/settings"), "new": p.get("/sites/new"), "by hand": p.get(path + "/changed-by-hand")}
		version := pages["settings"].form(path + "/settings").Get("version")
		if version == "" { // the form cannot be used now
			version = pages["settings"].inputs().Get("version")
		}
		p.pages = loadPages(p.static, english)
		for what, address := range map[string]string{"settings": path + "/settings", "new": "/sites/new", "by hand": path + "/changed-by-hand"} {
			pages[what] = p.get(address)
		}
		if www := p.get("/sites/new/www?domain=a.example&www=on"); www.StatusCode == 200 {
			pages["www"] = www
		}
		for _, fields := range [][]string{
			{"kind", "x"}, {"aliases", "! x"}, {"aliases", "other.example"}, {"php", ""}, {"php", "7.1"}, {"public_dir", "../x"}, {"kind", "laravel", "laravel_dir", "../x"},
			{"kind", "proxy", "proxy", "x"}, {"kind", "static", "version", "1", "any_certificate", "on"}, {"kind", "proxy", "version", "1", "proxy", "x", "any_certificate", "on"},
			{"version", "1", "aliases", "x.example", "php", "7.1"}, {"kind", "static"}, {"version", "1"},
		} {
			form := []string{"aliases", "", "kind", "php", "php", "8.4", "public_dir", "public", "enabled", "on", "version", version}
			for i := 0; i < len(fields); i += 2 {
				if at := slices.Index(form, fields[i]); at >= 0 {
					form[at+1] = fields[i+1]
				} else {
					form = append(form, fields[i:i+2]...)
				}
			}
			for what, address := range map[string]string{"settings ": path + "/settings", "new ": "/sites"} {
				if page := p.post(address, append(slices.Clone(form), "domain", "new.example")...); page.StatusCode != 303 && page.StatusCode < 500 && !page.isQuestion() {
					refused++
					pages[what+strings.Join(fields, " ")] = page
				}
			}
		}
		for _, form := range [][]string{{"confirm_domain", "x"}, {"confirm_domain", "x", "version", "1"}} {
			if page := p.post(path+"/delete", append(form, "version", version)...); page.StatusCode != 303 && !page.isQuestion() && strings.Contains(page.body, `class="back"`) {
				refused++
				pages["delete "+strings.Join(form, " ")] = page
			}
		}
		for what, page := range pages {
			if strings.Contains(page.body, `class="back"`) {
				page = siteContent(page)
			}
			values := []string{"shop.example", "www.shop.example", "a.example", "www.a.example", "example.com", "shop.example.com", "http", "other.example", "x.example", "/etc/x", "no", "SSH", "The kernel has no nf_tables", "index.php", "DNS", "www.new.example", "new.example", networkCommand}
			found := slices.DeleteFunc(englishOn(page, values...), func(text string) bool { // what package ident says is English in every language
				return strings.HasPrefix(text, "Invalid ") || strings.Contains(text, "is required") || strings.Contains(text, "is not allowed") || strings.Contains(text, "not a version")
			})
			if len(found) > 0 {
				t.Errorf("%s, %s, in English: %q", name, what, found)
			}
		}
	}
	if refused < 80 {
		t.Errorf("only %d answers to a form", refused)
	}
}

// The link of a page to the deletion leads to something that is there, and the form is open as soon as nothing else can be done.
func TestTheWayToTheDeletion(t *testing.T) {
	p := newCalmSite(t)
	settings := sitePath(p.site) + "/settings"
	deletion := func(page response) *html.Node {
		for n := range page.nodes() {
			if attr(n, "id") == "delete" {
				return n
			}
		}
		t.Fatal("the link leads to nothing")
		return nil
	}
	if n := deletion(p.get(settings)); n.Data != "details" || has(n, "open") { // app.js unfolds it, see unfold
		t.Errorf("%s, open: %v", n.Data, has(n, "open"))
	}
	p.state, p.broken["shop.example"] = api.SiteState{}, "gone"
	if page := p.get(sitePath(p.site) + "/server"); !page.hasLink(settings + "#delete") {
		t.Error("the overview does not lead there")
	}
	page := p.get(settings)
	if n := deletion(page); !has(n, "open") {
		t.Error("folded, although nothing else can be done")
	}
	wantText(t, "missing", page, "The server does not have this site, so this only removes it from the panel. The next page says what goes with it.")
	question := p.deletion(p.site)
	wantText(t, "the question", question, "The server does not have shop.example, so this only removes it from the panel, with 1 cron job, 1 SSH key, 1 program and the settings of its Redis that are listed here. No backup is made.")
}

// The question before a deletion names all that is lost, and what cannot be told is said to go if it is there.
func TestTheQuestionBeforeADeletionNamesEverything(t *testing.T) {
	const has = "This deletes the site shop.example with all files in /var/www/shop.example, its logs, its system user and its database shop with its user. It has 1 cron job and 1 SSH key, which go as well, and so do its certificates."
	const redis, programs = "Its Redis goes with all of its data, which is in no backup.", "Its programs go as well, and what they do not finish within 30 seconds is cut off."
	const any = "Its cron jobs, programs, SSH keys, Redis and certificates go as well, also a certificate that you have uploaded, whose key you cannot get back from the panel."
	for name, tt := range map[string]struct {
		change func(p *calmSite)
		says   string
	}{
		"as usual":     {func(*calmSite) {}, has + " " + redis + " " + programs + " A last backup is made first."},
		"uploaded":     {func(p *calmSite) { p.tls.Uploaded = p.tls.Certificate }, has + " One of them is the certificate that you have uploaded: you cannot get it or its key back from the panel. " + redis},
		"not told":     {func(p *calmSite) { p.silence[api.OpCronStatus] = rpc.Failed("no", nil) }, "with its user. " + any + " A last backup is made first."},
		"no lists":     {func(p *calmSite) { p.silence[api.OpDBList] = rpc.Failed("no", nil) }, "its logs and its system user. Any databases it has are deleted too, but they cannot be listed right now. It has 1 cron job"},
		"backups gone": {func(p *calmSite) { p.silence[api.OpBackupList] = rpc.Failed("no", nil) }, "How long that backup is kept is not known right now."},
	} {
		p := newCalmSite(t)
		tt.change(p)
		question := p.deletion(p.site)
		if wantText(t, name, question, tt.says); !question.inputs().Has(codeField) {
			t.Errorf("%s: no code", name)
		}
	}
}
