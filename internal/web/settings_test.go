package web

import (
	"encoding/json"
	"errors"
	"fmt"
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
	for n := range fresh.nodes() {
		if n.Data == "details" && attr(n, "class") == "fold" && !has(n, "data-as-loaded") { // see app.js
			t.Error("a line stays folded although something in it is not as usual any more")
		}
	}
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
	differs := func(page response) (found, differs bool) {
		for n := range page.nodes() {
			if attr(n, "id") == "kind" && n.Data == "details" {
				return has(n, "data-as-loaded"), has(n, "data-differs")
			}
		}
		return false, false
	}
	if found, differs := differs(page); !found || differs {
		t.Errorf("the kind of the site: %t, %t", found, differs)
	}
	if found, differs := differs(p.change(page, path, "kind", "static", "aliases", "!")); !found || !differs {
		t.Errorf("another kind, above which the line says the one of the site: %t, %t", found, differs)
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

// Turning a site off is for an emergency: it happens at once, and what stops with it stands beside the box.
func TestASiteIsTurnedOffWithoutAQuestion(t *testing.T) {
	p := sitesPanel(t)
	for name, tt := range map[string]struct {
		fields []string
		says   string
	}{
		"php.example":     {nil, "and PHP, the cron jobs and the programs of the site stop. Saving does that without another question. SSH goes on: its keys still let people in."},
		"wp.example":      {[]string{"kind", "wordpress"}, "and PHP, the cron jobs and the programs of the site stop."},
		"laravel.example": {[]string{"kind", "laravel"}, "and PHP, the cron jobs and the programs of the site stop."},
		"static.example":  {[]string{"kind", "static"}, "status 503), and the cron jobs of the site stop. Saving does that without another question. SSH goes on:"},
		"proxy.example":   {[]string{"kind", "proxy", "proxy", "http://127.0.0.1:3000"}, "status 503), and the cron jobs of the site stop. Saving does that without another question. The application goes on, and so does SSH:"},
	} {
		site := p.activeSite(name, tt.fields...)
		path := sitePath(site) + "/settings"
		page := p.get(path)
		wantText(t, name, page, "The site is enabled Without the tick, every request gets an error (", tt.says)
		if !strings.Contains(page.body, `href="`+sitePath(site)+`/ssh">its keys</a>`) {
			t.Errorf("%s: no link to the keys", name)
		}
		res := p.change(page, path, "enabled", "-")
		off, err := p.Store.SiteByID(t.Context(), site.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := site.Spec
		want.Enabled = false
		if res.StatusCode != 303 || !reflect.DeepEqual(off.Spec, want) {
			t.Errorf("%s: %d %+v %s", name, res.StatusCode, off.Spec, res.text())
		}
		p.finish(store.JobSucceeded, "")
	}
}

// If the form does more than that, all of it is in the question, and the answer counts only for what was read. To turn the site
// off never adds a code.
func TestTheQuestionBeforeASiteIsTurnedOffWithSomethingElse(t *testing.T) {
	p := sitesPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/settings"
	page := p.get(path)
	question := p.change(page, path, "enabled", "-", "aliases", "")
	wantText(t, "the question", question, "This changes a.example: No longer its names: www.a.example.", " Disabled: every request is answered with status 503. The PHP and the cron jobs of the site stop. Its programs have 30 seconds to finish what they are doing, and what takes longer is cut off. Its files stay. SSH goes on: its keys still let people in, and open sessions and tunnels to MariaDB go on. If somebody has broken in, also delete the keys on the tab SSH.")
	if question.inputs().Has(codeField) {
		t.Error("it takes a code")
	}
	form := question.form(path)
	form.Set("public_dir", "")
	if res := p.submit(path, form); res.StatusCode != 409 || !res.inputs().Has(codeField) || !strings.Contains(res.text(), "What this does has changed since you have read it.") || !strings.Contains(res.text(), "Everybody can see what is in /var/www/a.example,") {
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
		wantText(t, "without PHP", p.change(p.get(path), path, "enabled", "-", "aliases", ""), says)
	}
}

// Whatever the server says, whatever it keeps closed, and also if it says nothing: a site can be turned off.
func TestNothingKeepsASiteFromBeingTurnedOff(t *testing.T) {
	network := closedExcept([]string{"25"})
	fail := func(p *networkPanel) {
		p.applied, p.byHand = nil, nil
		for _, op := range []string{api.OpSiteStatus, api.OpSiteList, api.OpSiteCheck, api.OpSiteNetwork, api.OpServerStatus, api.OpPHPList} {
			p.fails[op] = errors.New("hang up")
		}
	}
	for name, tt := range map[string]struct {
		wants api.NetworkSpec
		there func(p *networkPanel) // while the agent waits
		last  string                // the operation of the last job, which has failed
		hangs bool
	}{
		"in order":                      {wants: api.NetworkSpec{Closed: true}},
		"silent":                        {wants: api.NetworkSpec{Closed: true}, there: fail},
		"hanging":                       {wants: api.NetworkSpec{Closed: true}, hangs: true},
		"an open network":               {},
		"exceptions":                    {wants: network},
		"open here, closed there":       {there: func(p *networkPanel) { p.applied.Network = api.NetworkSpec{Closed: true} }},
		"exceptions here, closed there": {wants: network, there: func(p *networkPanel) { p.applied.Network = api.NetworkSpec{Closed: true} }},
		"a password there":              {wants: network, there: func(p *networkPanel) { p.applied.Access = withPassword("eve") }},
		"by hand":                       {wants: network, there: func(p *networkPanel) { p.byHand = []string{"/etc/x.conf"} }},
		"the last job failed":           {wants: network, last: api.OpSiteApply},
		"the last job failed, silent":   {wants: network, last: api.OpSiteApply, there: fail},
		"the last job failed, hanging":  {wants: network, last: api.OpSiteApply, hangs: true},
		"the deletion failed":           {wants: network, last: api.OpSiteDelete},
		"the deletion failed, silent":   {wants: network, last: api.OpSiteDelete, there: fail},
		"the deletion failed, hanging":  {wants: network, last: api.OpSiteDelete, hangs: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newNetworkPanel(t, "kind", "php")
			p.set(tt.wants)
			if tt.last != "" {
				lastJobFailed(t, p.panel, tt.last)
			}
			if tt.there != nil {
				p.agentHas(func() { tt.there(p) })
			}
			settings := sitePath(p.site()) + "/settings"
			page, before, jobs := p.panel.get(settings), p.site().Spec, p.jobs()
			if tt.hangs {
				p.agentTimeout = 50 * time.Millisecond
				end := make(chan struct{})
				t.Cleanup(func() { close(end) })
				p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { <-end; return nil, nil })
			}
			form := page.form(settings)
			if form.Del("enabled"); form.Get("version") == "" {
				t.Fatalf("no form: %s", page.text())
			}
			res := p.submit(settings, form)
			before.Enabled = false
			if silent := strings.HasPrefix(name, "the deletion failed, silent"); page.inputs().Has("kind") == silent || strings.Contains(page.text(), "You can still turn the site off.") != silent {
				t.Errorf("the form: %s", page.text())
			}
			if res.StatusCode != 303 || !reflect.DeepEqual(p.site().Spec, before) || p.jobs() != jobs+1 {
				t.Errorf("%d, %d jobs, %+v: %s", res.StatusCode, p.jobs()-jobs, p.site().Spec, res.text())
			}
			if job := p.site().Job; job.Op != api.OpSiteApply {
				t.Errorf("the job is %s", job.Op)
			}
		})
	}
}

// With something else in the form there is a question, but the network is no reason for a code in it.
func TestTheNetworkIsNoReasonForACodeToTurnASiteOff(t *testing.T) {
	for name, there := range map[string]func(p *networkPanel){
		"closed there": func(p *networkPanel) { p.applied.Network = api.NetworkSpec{Closed: true} },
		"not known": func(p *networkPanel) {
			p.fails[api.OpSiteNetwork], p.fails[api.OpSiteList] = errors.New("hang up"), errors.New("hang up")
		},
	} {
		p := newNetworkPanel(t, "kind", "php")
		p.agentHas(func() { there(p) })
		settings := sitePath(p.site()) + "/settings"
		if on := p.change(p.panel.get(settings), settings, "aliases", ""); !on.inputs().Has(codeField) {
			t.Errorf("%s: it opens the network without a code: %s", name, on.text())
		}
		if res := p.panel.agree(p.change(p.panel.get(settings), settings, "aliases", "", "enabled", "-")); res.StatusCode != 303 || p.site().Spec.Enabled || !p.noWider() {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// Nobody was asked about the network when a site is turned off, so what the server refuses it stays refused until somebody
// enables the site, or says that he means the network.
func TestNothingOpensTheNetworkOfASiteThatIsOffWithoutAWord(t *testing.T) {
	p := newNetworkPanel(t, "kind", "php") // open in the panel
	p.agentHas(func() { p.applied.Network = api.NetworkSpec{Closed: true} })
	path := sitePath(p.site())
	off := func(when string, res response) {
		t.Helper()
		if res.StatusCode != 303 || p.site().Spec.Enabled || !p.noWider() {
			t.Fatalf("%s: %d, no wider network: %t, %s", when, res.StatusCode, p.noWider(), res.text())
		}
	}
	off("the switch", p.panel.change(p.panel.get(path+"/settings"), path+"/settings", "enabled", "-"))
	p.finish(store.JobFailed, "no")
	off("tried again", p.post(path+"/apply", "version", p.version()))
	p.done()
	off("other settings of PHP", p.panel.change(p.panel.get(path+"/php"), path+"/php", "memory_mb", "300"))
	p.done()
	off("the access", p.panel.change(p.panel.get(path+"/access"), path+"/access", "http3", "on"))
	p.done()
	if !p.applied.Network.Closed {
		t.Fatal("the server has opened it")
	}
	wantText(t, "the tab", p.get(p.path), "On the server: closed, without exceptions.", "In the panel: open.")

	// All settings, on purpose. This says what it opens.
	const says = "On the server, the network of the site is closed, without exceptions. This opens it"
	if res := p.confirm(p.post(path+"/apply", "version", p.version())); res.StatusCode != 303 || p.noWider() {
		t.Errorf("applied again: %d, no wider network: %t", res.StatusCode, p.noWider())
	}
	p.done()
	if p.applied.Network.Closed {
		t.Error("it is still closed")
	}
	// The tab is about nothing else.
	p.set(api.NetworkSpec{Closed: true})
	if res := p.confirm(p.change(p.panel.get(p.path), p.path+"/allow-port", "port", "3000")); res.StatusCode != 303 || p.noWider() {
		t.Errorf("a port: %d, no wider network: %t", res.StatusCode, p.noWider())
	}
	p.done()
	if res := p.confirm(p.post(p.path+"/open", "version", p.version())); res.StatusCode != 303 || p.noWider() {
		t.Errorf("everything: %d, no wider network: %t", res.StatusCode, p.noWider())
	}
	p.done()

	p.agentHas(func() { p.applied.Network = api.NetworkSpec{Closed: true} })
	question := p.panel.change(p.panel.get(path+"/settings"), path+"/settings", "enabled", "on")
	wantText(t, "enabled", question, says)
	if res := p.confirm(question); res.StatusCode != 303 || p.noWider() {
		t.Errorf("enabled: %d, no wider network: %t", res.StatusCode, p.noWider())
	}
}

// lastJobFailed gives the only site a job of this operation that has failed.
func lastJobFailed(t *testing.T, p *panel, op string) {
	t.Helper()
	site := p.site()
	var err error
	if op == api.OpSiteDelete {
		_, err = p.Store.DeleteSite(t.Context(), site.ID, site.Version(), "Delete", 0, p.time)
	} else {
		_, err = p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(*api.SiteSpec) {}, "Apply", 0, p.time)
	}
	if err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobFailed, "it did not work")
	if got := p.site(); got.Status() != store.SiteAttention || got.Job.Op != op {
		t.Fatalf("%s after %s", got.Status(), got.Job.Op)
	}
}

// What cannot work is not tried: a form of before, a job on its way, and a site of which a part is deleted already.
func TestWhenASiteCannotBeTurnedOff(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *networkPanel)
		says   string
	}{
		"half deleted": {func(p *networkPanel) {
			lastJobFailed(t, p.panel, api.OpSiteDelete)
			p.agentHas(func() { p.deleting = true })
		}, "delet"},
		"a job is on its way": {func(p *networkPanel) { p.requestNetwork(api.NetworkSpec{Closed: true}) }, ""},
	} {
		p := newNetworkPanel(t, "kind", "php")
		settings := sitePath(p.site()) + "/settings"
		form := p.panel.get(settings).form(settings)
		tt.change(p)
		form.Set("version", p.version())
		form.Del("enabled")
		jobs := p.jobs()
		if res := p.submit(settings, form); res.StatusCode != 409 || !strings.Contains(res.text(), tt.says) || p.jobs() != jobs || !p.site().Spec.Enabled {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// Whoever enables a site reads what it is and what it reaches, because nobody was asked about that while it was off.
func TestWhatASiteIsOnceItIsEnabled(t *testing.T) {
	for name, tt := range map[string]struct {
		fields  []string
		network api.NetworkSpec
		says    []string
	}{
		"PHP": {[]string{"kind", "php", "public_dir", "web"}, api.NetworkSpec{Closed: true}, []string{"What it is then: PHP application. Its visitors see what is in /var/www/a.example/web.", "Its names then: a.example and www.a.example."}},
		"a proxy with an open network": {[]string{"kind", "proxy", "proxy", "http://127.0.0.1:3000"}, api.NetworkSpec{},
			[]string{"are passed on to http://127.0.0.1:3000", "Its names then: a.example and www.a.example.", "it reaches everything on this server and in its private networks then"}},
		"exceptions": {[]string{"kind", "static"}, closedExcept([]string{"25"}), []string{"What it is then: Static files.", "it also reaches port 25 of this server then."}},
	} {
		p := newNetworkPanel(t, tt.fields...)
		p.set(tt.network)
		settings := sitePath(p.site()) + "/settings"
		if res := p.panel.change(p.panel.get(settings), settings, "enabled", "-"); res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", name, res.StatusCode, res.text())
		}
		p.done()
		question := p.change(p.panel.get(settings), settings, "enabled", "on")
		wantText(t, name, question, append(tt.says, "It is enabled: visitors reach it again", "enter a new code")...)
		if tt.network.Closed && strings.Contains(question.text(), "it reaches everything") {
			t.Errorf("%s: %s", name, question.text())
		}
		if strings.Count(question.text(), "are passed on to") > 1 {
			t.Errorf("%s says it twice: %s", name, question.text())
		}
		// The server alone has it off, and it keeps the network closed.
		if res := p.confirm(question); res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", name, res.StatusCode, res.text())
		}
		p.done()
		p.agentHas(func() { p.applied.Enabled, p.applied.Network = false, api.NetworkSpec{Closed: true} })
		if again := p.post(sitePath(p.site())+"/apply", "version", p.version()); !again.inputs().Has(codeField) || !strings.Contains(again.text(), "Its names then: a.example and www.a.example.") {
			t.Errorf("%s, off on the server: %s", name, again.text())
		}
		p.agentHas(func() { p.applied.Network = tt.network })
		if again := p.post(sitePath(p.site())+"/apply", "version", p.version()); strings.Contains(again.text(), "it reaches everything on this server") == tt.network.Closed {
			t.Errorf("%s, off on the server, with the same network: %s", name, again.text())
		}
	}
}

// The server can have other settings than the panel, which the form then brings as well.
func TestAChangeSaysWhatItInterruptsOnTheServer(t *testing.T) {
	p := newNetworkPanel(t, "kind", "php") // PHP 8.4 in the panel
	p.set(api.NetworkSpec{Closed: true})
	settings := sitePath(p.site()) + "/settings"
	ask := func(fields ...string) response { return p.change(p.panel.get(settings), settings, fields...) }
	const also = "The server has other settings than the panel now, so this also happens:"
	if text := ask("aliases", "").text(); strings.Contains(text, "PHP") && strings.Contains(text, "restarts") || strings.Contains(text, also) || !strings.Contains(text, "No longer its names: www.a.example.") {
		t.Errorf("both have the same: %s", text)
	}
	p.agentHas(func() { p.applied.PHP.Version = version("8.3"); p.fails[api.OpProgramsStatus] = errors.New("hang up") })
	const restarts = "PHP 8.4 instead of 8.3: PHP of the site restarts."
	question := ask("aliases", "")
	wantText(t, "a name that goes", question, "No longer its names: www.a.example.", also+" "+restarts, "Its programs restart as well, if it has any:")
	if question.inputs().Has(codeField) {
		t.Error("it takes a code")
	}
	// Nothing is changed in the form, and the job does it nevertheless.
	wantText(t, "saved as it is", ask(), also+" "+restarts)
	if text := ask("aliases", "", "enabled", "-").text(); strings.Contains(text, "restart") || !strings.Contains(text, "PHP: 8.4 instead of 8.3.") {
		t.Errorf("turned off as well: %s", text)
	}
	p.agentHas(func() { p.applied.Enabled = false })
	if text := ask("aliases", "").text(); strings.Contains(text, "PHP of the site restarts") {
		t.Errorf("it is off on the server: %s", text)
	}

	p.agentHas(func() { p.fails[api.OpSiteList] = errors.New("hang up") })
	wantText(t, "an agent that does not answer", ask("aliases", "", "enabled", "-"), "No longer its names: www.a.example.", "So it is not known what the server has now.")
}

// What a site that was turned off does not reach any more is named before it is enabled, and the panel never asks for less.
func TestAnApplicationThatTheServerKeepsClosed(t *testing.T) {
	p := newNetworkPanel(t, "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	p.set(api.NetworkSpec{Closed: true})
	settings := sitePath(p.site()) + "/settings"
	if res := p.panel.change(p.panel.get(settings), settings, "enabled", "-"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode, res.text())
	}
	p.done()
	p.agentHas(func() { p.applied.Network.NoTarget = true })
	wantText(t, "the tab", p.get(p.path), "On the server: closed, without exceptions; the site itself does not reach its application.", "In the panel: closed, without exceptions.", "While the site is off, a change under Settings")
	question := p.panel.change(p.panel.get(settings), settings, "enabled", "on")
	wantText(t, "enabled", question, "The server refuses the site now what the settings of the panel allow: the application behind it, at http://127.0.0.1:3000.", "enter a new code")
}

// The server can have another version of PHP than the panel: then each form about the network brings that of the panel as well,
// and so does whoever takes the site over.
func TestAnotherVersionOnTheServerRestartsPrograms(t *testing.T) {
	const says = "Its programs restart as well, if it has any:"
	p := newNetworkPanel(t, "kind", "php")
	p.agentHas(func() {
		p.applied.PHP.Version = version("8.3")
		p.fails[api.OpProgramsStatus] = errors.New("hang up")
	})
	wantText(t, "to close the network", p.post(p.path+"/close", "version", p.version()), "PHP of the site restarts.", says)

	taken := sitesPanel(t)
	there := api.SiteSpec{Domain: domain("old.example"), User: ident.DeriveSiteUser(domain("old.example")), Kind: api.KindPHP, PHP: new(defaultLimits), Enabled: true}
	there.PHP.Version = version("8.3")
	taken.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpSiteStatus:
			return api.SiteState{Exists: true}, nil
		case api.OpSiteList:
			return api.SiteList{Sites: []api.SiteRecord{{Spec: there}}, Unsettled: []ident.Domain{there.Domain}}, nil
		case api.OpProgramsStatus:
			return nil, errors.New("hang up")
		}
		return nil, nil
	})
	wantText(t, "to take it over", taken.createSite("domain", "old.example", "kind", "php", "php", "8.4"), "The server has a site old.example already", says)
}

// Another version of PHP restarts programs too, and a site that is off has nothing that could restart.
func TestWhatAnotherVersionOfPHPInterrupts(t *testing.T) {
	p := newProgramsPanel(t)
	silent := false
	asked := 0
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4"), version("8.5")}}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpProgramsStatus:
			if asked++; silent {
				return nil, errors.New("hang up")
			}
			return api.ProgramsStatus{Programs: slices.Clone(p.state)}, nil
		}
		return nil, nil
	})
	path := sitePath(p.activeSite("a.example", "php", "8.4")) + "/settings"
	program := func(name string, change func(one *api.ProgramStatus)) api.ProgramStatus {
		one := p.aProgram(name, "php worker.php")
		one.Enabled = true
		change(&one)
		return one
	}
	const restarts = "PHP 8.5 instead of 8.4: PHP of the site restarts."
	other := func(fields ...string) response {
		return p.change(p.get(path), path, append([]string{"php", "8.5"}, fields...)...)
	}
	if question := other(); strings.Contains(question.text(), "programs restart") {
		t.Errorf("without a program: %s", question.text())
	} else {
		wantText(t, "without a program", question, restarts)
	}
	p.onServer(program("queue", func(*api.ProgramStatus) {}), program("mail", func(*api.ProgramStatus) {}),
		program("node", func(one *api.ProgramStatus) { one.Apart = true }), program("resting", func(one *api.ProgramStatus) { one.Enabled = false }))
	question := other()
	wantText(t, "with programs", question, restarts, "Its programs restart as well: queue and mail, each once it has finished what it is doing, or after the time that it has for that.")
	if text := question.text(); strings.Contains(text, "node") || strings.Contains(text, "resting") || question.inputs().Has(codeField) {
		t.Errorf("with programs: %s", text)
	}
	p.tell(func() { silent = true })
	wantText(t, "not known", other(), restarts, "Its programs restart as well, if it has any: each once")
	if text := other("enabled", "-").text(); !strings.Contains(text, "PHP: 8.5 instead of 8.4.") || strings.Contains(text, "restart") {
		t.Errorf("turned off as well: %s", text)
	}

	wantText(t, "without PHP", p.change(p.get(path), path, "kind", "static"), "It becomes Static files instead of PHP application.", "PHP of the site stops: requests that it is answering can be cut off.")
	if res := p.change(p.get(path), path, "enabled", "-"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	p.tell(func() { asked = 0 })
	for _, fields := range [][]string{{}, {"enabled", "on"}} {
		if text := other(fields...).text(); !strings.Contains(text, "PHP: 8.5 instead of 8.4.") || strings.Contains(text, "restart") {
			t.Errorf("a site that is off, %q: %s", fields, text)
		}
	}
	if asked != 0 {
		t.Errorf("the programs of a site that is off were asked for %d times", asked)
	}
	if text := p.change(p.get(path), path, "kind", "static").text(); strings.Contains(text, "PHP of the site stops") {
		t.Errorf("a site that is off: %s", text)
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
