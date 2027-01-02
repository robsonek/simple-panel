package web

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// serverless has an agent that installs a server with db.install, which the jobs of the test stand for, and answers as the real one
// until then.
func serverless(t *testing.T, kind api.DatabaseKind) *dbPanel {
	t.Helper()
	p := newDBPanel(t)
	p.absent = []api.DatabaseKind{kind}
	p.answer = func(rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if slices.Contains(p.absent, kind) {
			return nil, &rpc.Error{Code: rpc.CodeNoServer, Message: kind.String() + " is not installed on this server"}
		}
		return api.DBSecret{Password: dbPassword}, nil
	}
	return p
}

func TestTheServerIsInstalledFirst(t *testing.T) {
	for _, kind := range []api.DatabaseKind{api.MariaDB} {
		p := serverless(t, kind)
		server, value := kind.String(), strings.ToLower(kind.String())
		_, path, page := p.open("a.example", "kind", "static")
		wantText(t, server, page, "Not installed yet: the next page asks about it.")
		if strings.Contains(page.text(), "Through SSH") {
			t.Errorf("%s: the card Through SSH is there", server)
		}
		form := page.form(path)
		if form.Get("kind") != "mariadb" {
			t.Errorf("%s: chosen at first: %q", server, form.Get("kind"))
		}
		form.Set("kind", value)
		form.Set("new_name", "books")
		form.Set("new_user", "clerk")
		jobs := p.jobs()
		question := p.submit(path, form)
		wantText(t, server, question, "Install "+server+" There is no "+server+" on this server yet. The panel installs version 12.3 from the repository of the "+server+" project.",
			"Then go back to the tab Databases and create the database books there. Install "+server+" Cancel")
		if !question.isQuestion() || strings.Contains(question.text(), "code") || p.jobs() != jobs {
			t.Fatalf("%s: %d %s", server, question.StatusCode, question.text())
		}
		if strings.Contains(p.log.String(), "no password") || strings.Contains(strings.Join(p.audited(), "\n"), "db.create") {
			t.Errorf("%s: a question is no failure: %s %s", server, p.log.String(), p.audited())
		}
		cancel := ""
		for n := range question.nodes() {
			if href := attr(n, "href"); n.Data == "a" && strings.HasPrefix(href, path) {
				cancel, _, _ = strings.Cut(href, "#")
			}
		}
		if got := p.get(cancel).form(path); got.Get("kind") != value || got.Get("new_name") != "books" || got.Get("new_user") != "clerk" {
			t.Errorf("%s: after Cancel the form has %v", server, got)
		}

		answer := question.form(path)
		res := p.submit(path, answer)
		recent, err := p.Store.RecentJobs(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		job := recent[0]
		jobPath := fmt.Sprintf("/jobs/%d", job.ID)
		want := fmt.Sprintf(`{"Kind":%q,"For":{"Site":"a.example","Name":"books","User":"clerk"}}`, string(kind))
		if !res.redirectsTo(jobPath) || job.Op != api.OpDBInstall || string(job.Payload) != want || job.Title != "Install "+server {
			t.Fatalf("%s: %d %+v %s", server, res.StatusCode, job, job.Payload)
		}
		if again := p.submit(path, answer); !strings.HasPrefix(again.Header.Get("Location"), jobPath) || p.jobs() != jobs+1 {
			t.Errorf("%s: the same once more: %d, %d jobs", server, again.StatusCode, p.jobs()-jobs)
		}
		page = p.get(path)
		wantText(t, server, page, "It is being installed right now.")
		if !page.hasLink(jobPath+"?site=1") || strings.Contains(page.text(), "the next page") {
			t.Errorf("%s: while it is installed: %s", server, page.text())
		}

		// It fails, and the tab offers it again.
		p.finish(store.JobFailed, "no room")
		page = p.get(path)
		wantText(t, server, page, "Not installed: the last attempt failed or was interrupted.")
		if !page.hasLink(jobPath) {
			t.Errorf("%s: no way to the job that has failed", server)
		}
		back := p.backFrom(jobPath, path, "Go to the tab Databases of a.example")
		if got := p.get(back).form(path); got.Get("kind") != value || got.Get("new_name") != "books" || got.Get("new_user") != "clerk" {
			t.Errorf("%s: after a failure the form has %v", server, got)
		}
		p.submit(path, p.submit(path, p.get(back).form(path)).form(path))
		p.finish(store.JobSucceeded, "")
		p.agentHas(func() { p.absent = nil })
		recent, err = p.Store.RecentJobs(t.Context(), 1)
		if err != nil || recent[0].ID == job.ID {
			t.Fatal("it was not tried again", err)
		}
		page = p.get(p.backFrom(fmt.Sprintf("/jobs/%d", recent[0].ID), path, "Create the database books"))
		if strings.Contains(page.text(), "Not installed") || len(page.alerts("danger")) > 0 {
			t.Errorf("%s: after the installation: %s", server, page.text())
		}
		made := p.submit(path, page.form(path))
		wantText(t, server, made, "The database was created", "Password "+dbPassword, "Database books", "User clerk", "Host "+hostOf(kind), "Port "+portOf(kind))
		p.noSecret()

		// An old question, whose server is there by now, creates the database, and installs nothing.
		if jobs = p.jobs(); !strings.Contains(p.submit(path, answer).text(), "The database was created") || p.jobs() != jobs {
			t.Errorf("%s: an old question", server)
		}
	}
}

// backFrom follows the button on the page of a job, to the form of a tab.
func (p *dbPanel) backFrom(job, path, button string) string {
	p.t.Helper()
	page := p.get(job)
	wantText(p.t, job, page, button)
	for n := range page.nodes() {
		if href := attr(n, "href"); n.Data == "a" && strings.HasPrefix(href, path+"?") {
			if back, anchor, _ := strings.Cut(href, "#"); anchor == "add" {
				return back
			}
		}
	}
	p.t.Fatalf("no way back from %s: %s", job, page.body)
	return ""
}

// What the address has is only in the form, and only if somebody could type it there.
func TestAnAddressOnlyFillsInTheForm(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "blog")
	for query, want := range map[string]string{
		"kind=mariadb&new_name=books&new_user=clerk":    "mariadb books clerk",
		"kind=mysql&new_name=books&new_user=clerk":      "mariadb a_example a_example",
		"kind=mariadb&new_name=<b>&new_user=clerk":      "mariadb a_example a_example",
		"kind=mariadb&new_name=books":                   "mariadb a_example a_example",
		"kind=mariadb&new_name=blog&new_user=clerk":     "mariadb a_example a_example", // it is there by now
		"kind=mariadb&new_name=books&new_user=clerk&x=": "mariadb books clerk",
	} {
		page := p.get(path + "?" + strings.ReplaceAll(query, "<b>", "%3Cb%3E"))
		form := page.form(path)
		got := form.Get("kind") + " " + form.Get("new_name") + " " + form.Get("new_user")
		if open := slices.Contains(page.open(), "add"); got != want || open != strings.Contains(want, "books") && page.StatusCode == 200 {
			t.Errorf("%s: %s, unfolded: %v", query, got, open)
		}
	}
	if len(p.asked()) > 0 {
		t.Errorf("asked %q", p.asked())
	}
}

// Only the site that wanted the server hears that its installation has failed, and everybody that there is one right now.
func TestAnInstallationForAnotherSite(t *testing.T) {
	p := serverless(t, api.MariaDB)
	other := p.activeSite("b.example", "kind", "static")
	_, path, page := p.open("a.example", "kind", "static")
	form := page.form(path)
	p.submit(path, p.submit(path, form).form(path))
	of := func() string { return p.get(sitePath(other) + "/databases").text() }
	if text := of(); !strings.Contains(text, "It is being installed right now.") {
		t.Errorf("while it is installed: %s", text)
	}
	p.finish(store.JobInterrupted, "")
	if text := of(); !strings.Contains(text, "Not installed yet: the next page asks") {
		t.Errorf("after it was interrupted: %s", text)
	}
	// Both want it at once, and have read the question before one of them answers. There is one installation.
	jobs, paths := p.jobs(), []string{path, sitePath(other) + "/databases"}
	var questions []url.Values
	for _, at := range paths {
		form := p.get(at).form(at)
		questions = append(questions, p.submit(at, form).form(at))
	}
	first, second := p.submit(paths[0], questions[0]), p.submit(paths[1], questions[1])
	shared, ownWay := first.Header.Get("Location"), second.Header.Get("Location")
	if first.StatusCode != 303 || second.StatusCode != 303 || !strings.HasPrefix(ownWay, shared+"?") || p.jobs() != jobs+1 {
		t.Errorf("two at once: %d to %q, %d to %q, %d jobs", first.StatusCode, shared, second.StatusCode, ownWay, p.jobs()-jobs)
	}
	// Each gets back to his own form. The page asks for its progress until the end, and keeps the way.
	progress := ""
	for n := range p.get(ownWay).nodes() {
		progress += attr(n, "hx-get")
	}
	tabLink := ""
	for n := range p.get(paths[1]).nodes() {
		if href := attr(n, "href"); strings.HasPrefix(href, "/jobs/") {
			tabLink = href
		}
	}
	p.finish(store.JobSucceeded, "")
	for from, want := range map[string]string{
		shared:   filledPath(paths[0], "a_example") + " Create the database a_example",
		ownWay:   filledPath(paths[1], "b_example") + " Create the database b_example",
		progress: filledPath(paths[1], "b_example") + " Create the database b_example",
		tabLink:  paths[1] + " Go to the tab Databases of b.example",
		shared + "?site=99&kind=mariadb&new_name=x&new_user=x":                                    "/server Go to the page Server", // deleted since
		shared + "?kind=mariadb&new_name=%3Cb&new_user=x&site=" + strings.Split(paths[1], "/")[2]: paths[1] + " Go to the tab Databases of b.example",
		shared + "?site=" + strings.Split(paths[0], "/")[2]:                                       filledPath(paths[0], "a_example") + " Create the database a_example",
		shared + "?site=//x.test&kind=mariadb&new_name=x&new_user":                                filledPath(paths[0], "a_example") + " Create the database a_example",
	} {
		page, got := p.get(from), ""
		for n := range page.nodes() {
			if n.Data == "a" && attr(n, "class") == "btn btn-primary" {
				got = attr(n, "href")
			}
		}
		to, label, _ := strings.Cut(want, " ")
		if got != to || !strings.Contains(page.text(), label) {
			t.Errorf("from %s to %q, want %s", from, got, want)
		}
	}
	p.submit(paths[0], questions[0]) // the server of the test is still not there
	p.finish(store.JobFailed, "")
	// What a later version has asked for, and this one cannot read, takes no page away.
	if _, err := p.Queue.Enqueue(t.Context(), api.OpDBInstall, map[string]string{"Kind": "another"}, store.NewTitle("x", ""), 0); err != nil {
		t.Fatal(err)
	}
	if page := p.get(path); page.StatusCode != 200 {
		t.Errorf("a job that nobody can read: %d", page.StatusCode)
	}
	p.has("a.example", "blog")
	if page := p.get(path); !slices.Contains(page.open(), "add") || !strings.Contains(page.text(), "failed or was interrupted") {
		t.Errorf("the site itself: %s", page.text())
	}
	// After a day it is no news any more, and stands in nobody's way.
	p.time = p.time.Add(24 * time.Hour)
	p.signIn()
	if page := p.get(path); slices.Contains(page.open(), "add") || !strings.Contains(page.text(), "Not installed yet") {
		t.Errorf("a day later, unfolded: %v, %s", page.open(), page.text())
	}
}

// filledPath is the tab of a site with a database in its form.
func filledPath(tab, name string) string {
	return tab + "?kind=mariadb&new_name=" + name + "&new_user=" + name + "#add"
}

// Whoever is told to try again finds the form as he has sent it.
func TestTheFormKeepsTheKindAfterARefusal(t *testing.T) {
	keeps := func(name string, res response, path string, status int) {
		t.Helper()
		got := res.form(path)
		if fields := got.Get("kind") + " " + got.Get("new_name") + " " + got.Get("new_user"); res.StatusCode != status || fields != "mariadb books clerk" || !slices.Contains(res.open(), "add") {
			t.Errorf("%s: %d, the form has %q, unfolded %v", name, res.StatusCode, fields, res.open())
		}
	}
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	p.has("a.example", "blog")
	form := page.form(path)
	form.Set("new_name", "books")
	form.Set("new_user", "clerk")
	for name, tt := range map[string]struct {
		answer error
		status int
	}{
		"busy":                  {&rpc.Error{Code: rpc.CodeNotStarted, Message: "x"}, 503},
		"failed":                {rpc.Failed("cannot ask MariaDB, so nothing was created", nil), 502},
		"full":                  {rpc.Conflict("a.example has 20 databases"), 409},
		"nobody knows":          {fmt.Errorf("gone"), 502},
		"the name is taken":     {rpc.Conflict("the database books already exists"), 409},
		"a name it cannot have": {rpc.Invalid("x"), 409},
	} {
		p.agentHas(func() { p.answer = answered(tt.answer) })
		keeps(name, p.submit(path, form), path, tt.status)
	}
	old := maps.Clone(form)
	old.Set("version", "999")
	keeps("the site was changed meanwhile", p.submit(path, old), path, 409)
	if got := p.post(path+"/password", "version", "999", "name", "blog"); len(got.open()) > 0 || got.form(path).Get("kind") != "mariadb" {
		t.Errorf("another form that was refused fills this one in: %v", got.form(path))
	}
	// It was created, although nobody has heard so.
	p.agentHas(func() {
		p.answer = answered(fmt.Errorf("gone"))
		p.list["a.example"] = append(p.list["a.example"], api.Database{Name: dbName("books"), User: dbName("clerk"), ID: "x"})
	})
	if got := p.submit(path, form).form(path); got.Get("new_name") != "a_example" {
		t.Errorf("the form still has a name that is taken: %v", got)
	}
	p.Agent = rpc.NewClient("/nonexistent")
	keeps("no agent", p.submit(path, form), path, 503)
}

// Two questions for the same name are open. The server comes, and both are answered: one creates the database, and the other one hears that.
func TestTwoQuestionsForOneDatabase(t *testing.T) {
	p := serverless(t, api.MariaDB)
	_, path, page := p.open("a.example", "kind", "static")
	question := p.submit(path, page.form(path)).form(path)
	p.agentHas(func() { p.absent = nil })
	wantText(t, "the first one", p.submit(path, question), "Password "+dbPassword)
	p.agentHas(func() {
		p.answer = answered(rpc.Conflict("the database a_example already exists, give it a new password if you do not have it"))
	})
	if res := p.submit(path, question); res.StatusCode != 409 || !strings.Contains(res.errorAt("new_name"), "already exists") || strings.Contains(res.body, dbPassword) {
		t.Errorf("the second one: %d %s", res.StatusCode, res.text())
	}
}

// That a server is not there yet is nothing to look at, and that it does not answer is.
func TestASiteWithoutAServerForDatabasesIsCalm(t *testing.T) {
	p := newCalmSite(t)
	p.bases = api.DBList{NotInstalled: []api.DatabaseKind{api.MariaDB}}
	if text := p.get(sitePath(p.site) + "/server").text(); !strings.HasPrefix(text, "In order ") {
		t.Errorf("the overview: %s", text)
	}
	page := p.get(sitePath(p.site) + "/databases")
	wantText(t, "the tab", page, "This site has no database.")
	if alerts := slices.Concat(page.alerts("warning"), page.alerts("danger")); len(alerts) > 0 || strings.Contains(page.body, "status-orange") {
		t.Errorf("the tab: %q", alerts)
	}
}

// The question, the form and what is said about each kind, in a language that has only files.
func TestKindsInAnotherLanguage(t *testing.T) {
	p := serverless(t, api.MariaDB)
	_, path, page := p.open("a.example", "kind", "php")
	p.has("a.example", "blog")
	p.connections = 75
	form := page.form(path)
	p.speaks(anotherLanguage(t))
	question := p.submit(path, form)
	pages := map[string]response{"absent": p.get(path), "the question": question}
	bad := page.form(path)
	bad.Set("kind", "x")
	pages["no kind"] = p.submit(path, bad)
	job := p.submit(path, question.form(path)).Header.Get("Location")
	pages["installed now"], pages["the job"] = p.get(path), p.get(job)
	p.finish(store.JobFailed, "")
	pages["failed"], pages["the job has failed"] = p.get(path), p.get(job)
	p.agentHas(func() { p.absent, p.silent = nil, true })
	pages["silent"] = p.get(path)
	pages["created"] = p.submit(path, form)
	for name, page := range pages {
		if found := englishOn(page, "a.example", "a_example", "blog_u", "blog", "books_u", "books", "localhost", "PHP", "SSH", "SFTP", "KB", "MB", "admin", dbPassword); len(found) > 0 {
			t.Errorf("%s: %d, in English: %q", name, page.StatusCode, found)
		}
	}
}

// A request from before the installation that somebody else has named has no site to go back to.
func TestWhereAnInstallationLeads(t *testing.T) {
	p := newDBPanel(t)
	p.activeSite("a.example", "kind", "static")
	for payload, want := range map[string]string{
		`{"Kind":""}`: "/server",
		`{"Kind":"","For":{"Site":"gone.example","Name":"books","User":"books"}}`: "/server",
		`{"Kind":"","For":{"Site":"a.example","Name":"books","User":"clerk"}}`:    sitePath(p.site()) + "/databases?kind=mariadb&new_name=books&new_user=clerk#add",
	} {
		result, err := p.resultOf(t.Context(), store.Job{NewJob: store.NewJob{Op: api.OpDBInstall, Payload: json.RawMessage(payload)}, Status: store.JobSucceeded}, nil)
		if err != nil || result.Path != want {
			t.Errorf("%s: %q, %v", payload, result.Path, err)
		}
	}
}
