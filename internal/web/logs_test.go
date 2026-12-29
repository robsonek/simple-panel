package web

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// logPanel is a sitesPanel whose agent has logs.
type logPanel struct {
	*panel
	tail  api.LogTail
	err   error
	asked api.LogQuery
}

func newLogPanel(t *testing.T) *logPanel {
	t.Helper()
	p := &logPanel{panel: sitesPanel(t), tail: api.LogTail{AllRead: true}}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpLogsTail:
			if err := json.Unmarshal(req, &p.asked); err != nil {
				return nil, err
			}
			return p.tail, p.err
		}
		return nil, nil
	})
	return p
}

func (p *logPanel) onServer(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func (p *logPanel) query() api.LogQuery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked
}

func logText(text string) api.LogTail {
	return api.LogTail{AllRead: true, Parts: []api.LogPart{{Lines: strings.Count(text, "\n"), Text: []byte(text)}}}
}

func TestLogsTabOfEveryKindOfSite(t *testing.T) {
	for _, fields := range [][]string{
		{"kind", "static"},
		{"kind", "php"},
		{"kind", "proxy", "proxy", "http://127.0.0.1:3000"},
	} {
		p := newLogPanel(t)
		site := p.activeSite("a.example", fields...)
		path := sitePath(site) + "/logs"
		p.onServer(func() { p.tail = logText("one\ntwo\n") })
		page := p.get(path)
		if page.StatusCode != 200 {
			t.Fatalf("%v: %d", fields, page.StatusCode)
		}
		if overview := p.get(sitePath(site)); !strings.Contains(overview.body, `href="`+path+`"`) {
			t.Errorf("%v: no tab", fields)
		}
		if got, want := p.query(), (api.LogQuery{Site: site.Spec.Domain, Kind: api.LogAccess, Lines: 200}); got != want {
			t.Errorf("%v: asked for %+v, want %+v", fields, got, want)
		}
		wantText(t, "page", page, "one two", "2 lines", "/var/log/simple-panel/sites/a.example")
		if php := fields[1] == "php"; strings.Contains(page.body, `value="php"`) != php {
			t.Errorf("%v: the log of PHP is offered: %v", fields, !php)
		}
	}
}

func TestLogQueryOfAPage(t *testing.T) {
	p := newLogPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/logs"
	for query, want := range map[string]api.LogQuery{
		"kind=error&lines=2000&contains=a+%3Cb%3E%26": {Kind: api.LogError, Lines: 2000, Contains: "a <b>&"},
		"kind=php&lines=100":                          {Kind: api.LogPHP, Lines: 100},
		"kind=cron":                                   {Kind: api.LogCron, Lines: 200},
		"kind=../x&lines=1000000":                     {Kind: api.LogAccess, Lines: 200},
		"lines=-1":                                    {Kind: api.LogAccess, Lines: 200},
	} {
		page := p.get(path + "?" + query)
		want.Site = site.Spec.Domain
		if got := p.query(); got != want || page.StatusCode != 200 {
			t.Errorf("%s: %d, asked for %+v, want %+v", query, page.StatusCode, got, want)
		}
		// The page refreshes exactly what it shows.
		poll := ""
		for n := range page.nodes() {
			if attr(n, "id") == "log" {
				poll = attr(n, "hx-get")
			}
		}
		address, err := url.Parse(poll)
		if err != nil || address.Path != path+"/view" {
			t.Fatalf("%s: refreshed from %q", query, poll)
		}
		p.onServer(func() { p.asked = api.LogQuery{} })
		if res := p.get(poll, "HX-Request", "true"); res.StatusCode != 200 || strings.Contains(res.body, "<html") || p.query() != want {
			t.Errorf("%s: the refresh %s asks for %+v", query, poll, p.query())
		}
		if form := page.form(path); form.Get("contains") != want.Contains || form.Get("kind") != want.Kind || form.Get("lines") != fmt.Sprint(want.Lines) {
			t.Errorf("%s: the form has %v", query, form)
		}
	}
	p.onServer(func() { p.asked = api.LogQuery{} })
	res := p.get(path + "?contains=" + url.QueryEscape(strings.Repeat("ż", 201)))
	if res.StatusCode != 422 || res.errorAt("contains") == "" || p.query() != (api.LogQuery{}) {
		t.Errorf("a long filter: %d %q", res.StatusCode, res.errorAt("contains"))
	}
	if res := p.get(path + "?contains=" + url.QueryEscape(strings.Repeat("ż", 200))); res.StatusCode != 200 {
		t.Errorf("the longest filter: %d", res.StatusCode)
	}
	wantText(t, "hint", p.get(path), "Upper and lower case differ.")
}

func TestLogTextIsHarmless(t *testing.T) {
	p := newLogPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/logs"
	p.onServer(func() {
		p.tail = logText("<script>alert(1)</script> <div hx-get=\"/x\">\nred\x1b[31m\r\x00\xff\u202e end\nwindows\r\n")
	})
	for _, address := range []string{path, path + "/view"} {
		page := p.get(address)
		for _, want := range []string{"&lt;script&gt;alert(1)&lt;/script&gt; &lt;div hx-get=&#34;/x&#34;&gt;\n", "red␛[31m␍␀\ufffd⟨U&#43;202E⟩ end\nwindows\n"} {
			if !strings.Contains(page.body, want) {
				t.Errorf("%s lacks %q: %s", address, want, page.body)
			}
		}
		for _, forbidden := range []string{"<script>alert", "\x1b", "\x00", "\u202e", `<div hx-get="/x"`} {
			if strings.Contains(page.body, forbidden) {
				t.Errorf("%s has %q", address, forbidden)
			}
		}
	}
}

// A visitor writes the name of his browser into the log, and a site chooses what a job of its says. None of that may
// keep a page from the owner by looking like what the panel refuses to send.
func TestNobodyCanTakeAPageAway(t *testing.T) {
	p := newLogPanel(t)
	site := p.activeSite("a.example")
	hostile := "[a text without its language: x] " + regexp.MustCompile("[A-Z0-9]{8,}").ReplaceAllString(texts.Of("sites_list.title").String(), "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	job := p.createJob(hostile)
	p.finish(store.JobFailed, hostile)
	p.onServer(func() {
		p.tail = logText(`192.0.2.7 - - [23/Dec/2026:10:00:00 +0000] "GET / HTTP/2.0" 200 5 "-" "` + hostile + "\"\n")
	})
	look := func(path string) {
		t.Helper()
		if page := p.get(path); page.StatusCode != 200 || !strings.Contains(page.text(), hostile) {
			t.Errorf("%s: %d %s", path, page.StatusCode, page.text())
		}
	}
	look(sitePath(site) + "/logs")
	look(sitePath(site) + "/logs/view")
	look(fmt.Sprintf("/jobs/%d", job))
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		return api.SiteState{Exists: true, Attention: hostile}, nil
	})
	look(sitePath(site) + "/server")
}

func TestLogNotes(t *testing.T) {
	p := newLogPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site) + "/logs"
	wantText(t, "empty", p.get(path), "The log is empty")
	wantText(t, "no match", p.get(path+"?contains=x"), "No line contains this text")
	const signs = "Signs such as ␛ stand for control characters, which cannot be looked for."
	for query, there := range map[string]bool{"?contains=x": false, "": false, "?contains=" + url.QueryEscape("␛[31m"): true, "?contains=" + url.QueryEscape("a⟨U+200B⟩b"): true, "?contains=" + url.QueryEscape("\ufffd"): true, "?contains=" + url.QueryEscape("⟨a⟩"): false} {
		if text := p.get(path + query).text(); strings.Contains(text, signs) != there {
			t.Errorf("%s: %s", query, text)
		}
	}
	p.onServer(func() { p.tail = logText("this one is really there: ␛\n") })
	if text := p.get(path + "?contains=" + url.QueryEscape("␛")).text(); strings.Contains(text, signs) || !strings.Contains(text, "really there") {
		t.Errorf("found: %s", text)
	}
	p.onServer(func() { p.tail = api.LogTail{AllRead: true} })
	// A site can make a file of its own unreadable, and an earlier agent does not say whether that is so.
	p.onServer(func() { p.tail.AllRead = false })
	for query, not := range map[string]string{"": "The log is empty", "?contains=x": "No line contains this text"} {
		page := p.get(path + query)
		if wantText(t, "unreadable", page, "It is not known whether all of the log could be read, so this may not be all of it."); strings.Contains(page.text(), not) {
			t.Errorf("%s: %s", query, page.text())
		}
	}
	p.onServer(func() { p.tail = logText("x\n"); p.tail.Partial, p.tail.Shortened = true, true })
	wantText(t, "limits", p.get(path), "1 line", "Not all of the log was searched", "Older lines were left out")

	p.onServer(func() { p.err = rpc.Conflict("there is no site a.example on this server") })
	failed := p.get(path + "/view")
	wantText(t, "no site", failed, "There is no site a.example on this server.")
	// htmx then leaves the text on the page alone, and app.js stops.
	if failed.StatusCode != 502 {
		t.Errorf("a failed refresh: %d", failed.StatusCode)
	}
	p.onServer(func() { p.err = rpc.Failed("secret details", nil) })
	if failed = p.get(path); failed.StatusCode != 200 || strings.Contains(failed.body, "secret details") || !strings.Contains(failed.body, "data-failed") {
		t.Errorf("a failure: %s", failed.text())
	}
	// Nothing is logged in the audit log: this only reads.
	for _, line := range p.audited() {
		if strings.Contains(line, "logs") {
			t.Errorf("audit %q", line)
		}
	}
	if res := p.get("/sites/99/logs/view"); res.StatusCode != 404 {
		t.Errorf("no such site: %d", res.StatusCode)
	}
}

func TestCronLogsHaveTheirCommands(t *testing.T) {
	p := newLogPanel(t)
	site := p.activeSite("a.example")
	schedule, _ := ident.ParseCronExpr("@daily")
	job, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, api.CronJob{Schedule: schedule, Command: "backup <all>\u202e", Enabled: true}, "Add", 0, p.time)
	if err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	p.onServer(func() {
		p.tail = api.LogTail{Parts: []api.LogPart{{Job: job.ID, Lines: 1, Text: []byte("done\n")}, {Job: 999, Lines: 1, Text: []byte("other\n")}}}
	})
	page := p.get(sitePath(site) + "/logs?kind=cron")
	wantText(t, "cron", page, "backup <all>⟨U+202E⟩", "done", "Job 999", "other", "last run")
}

// The page loads the log again every five seconds as long as it is open.
func TestTheLogDoesNotKeepTheSessionAlive(t *testing.T) {
	p := newLogPanel(t)
	p.onServer(func() { p.tail = logText("one\n") })
	for n := range p.get(sitePath(p.activeSite("a.example")) + "/logs").nodes() {
		if attr(n, "id") == "log" {
			p.wantSessionToEnd(attr(n, "hx-get"))
			return
		}
	}
	t.Error("the page has no log")
}

// The script finds the box and the log by their IDs.
func TestTheScriptFindsWhatRefreshesTheLog(t *testing.T) {
	p := newLogPanel(t)
	p.createSite("domain", "a.example")
	p.finish(store.JobSucceeded, "")
	page := p.get(sitePath(p.site()) + "/logs")
	script, err := os.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for id, tag := range map[string]string{"log": "div", "log-auto": "input", "log-state": "span"} {
		if !strings.Contains(string(script), `document.getElementById("`+id+`")`) {
			t.Errorf("the script does not look for %s", id)
		}
		found := ""
		for n := range page.nodes() {
			if attr(n, "id") == id {
				found += n.Data
			}
		}
		if found != tag {
			t.Errorf("the ID %s belongs to %q, want one %s", id, found, tag)
		}
	}
	for n := range page.nodes() {
		if attr(n, "id") == "log-auto" && attr(n, "type") != "checkbox" {
			t.Error("the script cannot see whether the box is checked")
		}
	}
}

func TestWrongIDsAreFound(t *testing.T) {
	for body, want := range map[string]int{
		`<html><body><p id="a"></p><label for="a"></label></body></html>`:                                0,
		`<html><body><p id="a"></p><p id="a"></p></body></html>`:                                         1,
		`<html><body><label for="b"></label><p aria-describedby="b c" hx-target="#d"></p></body></html>`: 4,
		`<html><body><p id="a"></p><p hx-include="closest form, #a" hx-target="this"></p></body></html>`: 0,
		`<p id="a"></p><p aria-labelledby="b"></p>`:                                                      0,
	} {
		if got := wrongIDs(response{body: body}); len(got) != want {
			t.Errorf("%s: %q", body, got)
		}
	}
}
