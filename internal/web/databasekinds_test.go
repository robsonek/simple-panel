package web

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

func TestTheTabWithBothKinds(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "blog")
	p.connections, p.next = 75, 75
	page := p.get(path)
	wantText(t, "only MariaDB", page, "blog MariaDB , User blog_u , 48.0 KB", "and: MariaDB localhost port 3306 , or the socket /run/mysqld/mysqld.sock Each user can have 75 connections at once.",
		"Kind MariaDB For WordPress and most PHP applications. PostgreSQL For applications that need it. Database name")
	if strings.Contains(page.text(), "5432") {
		t.Errorf("the port of PostgreSQL, which nobody uses: %s", page.text())
	}

	p.withPostgres("shop")
	p.postgresConnections = 97
	page = p.get(path)
	wantText(t, "both", page, "blog MariaDB , User blog_u , 48.0 KB New password : blog", "shop PostgreSQL , User shop_u , 8.0 MB New password : shop",
		"and: MariaDB localhost port 3306 , or the socket /run/mysqld/mysqld.sock PostgreSQL 127.0.0.1 port 5432 Connections at once: 75 for each user in MariaDB, 97 for all users together in PostgreSQL.")
	if got := page.form(path).Get("kind"); got != "mariadb" {
		t.Errorf("chosen at first: %q", got)
	}
	if form := page.form(path + "/delete"); !form.Has("database") || !strings.Contains(page.body, `value="shop id-shop"`) {
		t.Error("the one of PostgreSQL cannot be deleted")
	}
	// The same number is not the same limit.
	p.connections, p.postgresConnections = 50, 50
	wantText(t, "as many", p.get(path), "Connections at once: 50 for each user in MariaDB, 50 for all users together in PostgreSQL.")
	p.next = 33
	page = p.get(path)
	wantText(t, "fewer", page, "With one more database in MariaDB, each user of such a database of this site can only have 33 connections at once. Now it is 50.")
	if strings.Contains(page.text(), "one more database in PostgreSQL") {
		t.Errorf("nothing changes there: %s", page.text())
	}

	// Without one of MariaDB, nothing is said about that.
	p.agentHas(func() { p.list["a.example"] = nil; p.withPostgres("shop", "books") })
	page = p.get(path)
	wantText(t, "only PostgreSQL", page, "and: PostgreSQL 127.0.0.1 port 5432 All users of this site together can have 50 connections at once.")
	for _, text := range []string{"3306", "mysqld.sock"} {
		if strings.Contains(page.text(), text) {
			t.Errorf("only PostgreSQL: %q is there", text)
		}
	}

	// The same forms are for both.
	question := p.submit(path+"/password", page.form(path+"/password"))
	wantText(t, "a new password", question, "gives the user shop_u of the database shop of a.example a new password")
	wantText(t, "the new password", p.confirm(question), "Password "+dbPassword, "Database shop", "User shop_u", "Host 127.0.0.1", "Port 5432")
	p.agentHas(func() { p.list["a.example"][0].Missing = true })
	page = p.get(path)
	wantText(t, "missing", page, "PostgreSQL does not have it any more.")
	wantText(t, "a missing one", p.submit(path+"/password", page.form(path+"/password")), "because PostgreSQL does not have it, or not completely")
}

// A server that does not answer is no trouble of the databases on the other one.
func TestOneServerThatDoesNotAnswer(t *testing.T) {
	const silent = " does not answer, so it is not known whether its databases are complete. The page Server says whether it runs, and can start it. Go to Server"
	for name, tt := range map[string]struct {
		mariadb, postgres bool
		says, not         []string
	}{
		"nobody":     {false, false, nil, []string{"does not answer", "size not known"}},
		"MariaDB":    {true, false, []string{"MariaDB" + silent, "shop PostgreSQL , User shop_u , 8.0 MB New password", "blog MariaDB , User blog_u , size not known"}, []string{"PostgreSQL" + silent}},
		"PostgreSQL": {false, true, []string{"PostgreSQL" + silent, "shop PostgreSQL , User shop_u , size not known", "blog MariaDB , User blog_u , 48.0 KB New password"}, []string{"MariaDB" + silent}},
		"both":       {true, true, []string{"MariaDB" + silent, "PostgreSQL" + silent}, []string{"48.0 KB", "8.0 MB"}},
	} {
		p := newDBPanel(t)
		_, path, _ := p.open("a.example", "kind", "static")
		p.has("a.example", "blog")
		p.withPostgres("shop")
		p.silent, p.postgresSilent = tt.mariadb, tt.postgres
		if tt.mariadb {
			p.list["a.example"][0].Size = -1
		}
		if tt.postgres {
			p.list["a.example"][1].Size = -1
		}
		page := p.get(path)
		wantText(t, name, page, tt.says...)
		row := p.overviewRow(p.site(), "Databases")
		for _, no := range tt.not {
			if strings.Contains(page.text(), no) || strings.Contains(row, strings.TrimSuffix(no, " Go to Server")) {
				t.Errorf("%s: it says %q: %s", name, no, row)
			}
		}
		for server, is := range map[string]bool{"MariaDB": tt.mariadb, "PostgreSQL": tt.postgres} {
			if strings.Contains(row, server+" does not answer") != is {
				t.Errorf("%s: the overview says %s", name, row)
			}
		}
		for i, server := range []string{"MariaDB", "PostgreSQL"} {
			form := url.Values{"version": {p.version()}, "name": {p.list["a.example"][i].Name.String()}, "id": {p.list["a.example"][i].ID}, "passwords": {fmt.Sprint(p.list["a.example"][i].Passwords)}}
			text := p.submit(path+"/password", form).text()
			if quiet := []bool{tt.mariadb, tt.postgres}[i]; strings.Contains(text, server+" does not answer right now") != quiet || strings.Count(text, "does not answer right now") > 1 {
				t.Errorf("%s: a new password in %s: %s", name, server, text)
			}
		}
	}
}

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

func TestPostgresIsInstalledFirst(t *testing.T) {
	for _, kind := range []api.DatabaseKind{api.MariaDB, api.PostgreSQL} {
		p := serverless(t, kind)
		server, value := kind.String(), strings.ToLower(kind.String())
		_, path, page := p.open("a.example", "kind", "static")
		wantText(t, server, page, "Not installed yet: the next page asks about it.")
		if shows := strings.Contains(page.text(), "Through SSH"); shows != (kind != api.MariaDB) {
			t.Errorf("%s: the card Through SSH is there: %v", server, shows)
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
		wantText(t, server, question, "Install "+server+" There is no "+server+" on this server yet. The panel installs version "+map[api.DatabaseKind]string{api.MariaDB: "12.3", api.PostgreSQL: "19"}[kind]+" from the repository of the "+server+" project.",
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
		want := fmt.Sprintf(`{"Kind":%q,"For":{"Site":"a.example","Name":"books","User":"clerk"%s}}`, string(kind), map[bool]string{true: `,"Kind":"postgresql"`}[kind == api.PostgreSQL])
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

// A name that nobody can have is said before anything is installed.
func TestANameIsCheckedBeforeTheInstallation(t *testing.T) {
	p := serverless(t, api.PostgreSQL)
	_, path, page := p.open("a.example", "kind", "static")
	jobs := p.jobs()
	send := func(kind, name, user string) response {
		form := page.form(path)
		form.Set("kind", kind)
		form.Set("new_name", name)
		form.Set("new_user", user)
		return p.submit(path, form)
	}
	for field, names := range map[string][2]string{"new_name": {"pg_books", "clerk"}, "new_user": {"books", "postgres"}} {
		res := send("postgresql", names[0], names[1])
		if text := res.errorAt(field); res.StatusCode != 422 || !strings.Contains(text, "reserved") || res.form(path).Get("kind") != "postgresql" {
			t.Errorf("%s: %d %q %v", field, res.StatusCode, text, res.form(path))
		}
	}
	if asked := p.asked(); len(asked) > 0 {
		t.Errorf("asked %q", asked)
	}
	p.agentHas(func() { p.answer = answered(rpc.Conflict("the database books already exists")) })
	if res := send("postgresql", "books", "clerk"); res.StatusCode != 409 || !strings.Contains(res.errorAt("new_name"), "already exists") || res.form(path).Get("kind") != "postgresql" {
		t.Errorf("a name that is taken: %d %s", res.StatusCode, res.text())
	}
	if want := []string{`db.create {"Site":"a.example","Name":"books","User":"clerk","Kind":"postgresql"}`}; !reflect.DeepEqual(p.asked(), want) {
		t.Errorf("asked %q", p.asked())
	}
	for _, kind := range []string{"", "mysql"} {
		if res := send(kind, "books", "clerk"); res.StatusCode != 400 || !strings.Contains(res.text(), "Choose which kind of database it is to be.") {
			t.Errorf("the kind %q: %d %s", kind, res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("a job was added")
	}
}

// What the address has is only in the form, and only if somebody could type it there.
func TestAnAddressOnlyFillsInTheForm(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "blog")
	for query, want := range map[string]string{
		"kind=postgresql&new_name=books&new_user=clerk":    "postgresql books clerk",
		"kind=mysql&new_name=books&new_user=clerk":         "mariadb a_example a_example",
		"kind=postgresql&new_name=<b>&new_user=clerk":      "mariadb a_example a_example",
		"kind=postgresql&new_name=books":                   "mariadb a_example a_example",
		"kind=mariadb&new_name=blog&new_user=clerk":        "mariadb a_example a_example", // it is there by now
		"kind=postgresql&new_name=books&new_user=clerk&x=": "postgresql books clerk",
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
	p := serverless(t, api.PostgreSQL)
	other := p.activeSite("b.example", "kind", "static")
	_, path, page := p.open("a.example", "kind", "static")
	form := page.form(path)
	form.Set("kind", "postgresql")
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
		form.Set("kind", "postgresql")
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

// The first database of a site in PostgreSQL brings that, which can take longer than anybody waits. Each state says what to do.
func TestAPostgresThatIsNotReadyInTime(t *testing.T) {
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	form := page.form(path)
	form.Set("kind", "postgresql")
	form.Set("new_name", "books")
	form.Set("new_user", "clerk")
	// It is being made for the first database, which is in the list by then. What to do is above the list and in its row.
	p.agentHas(func() {
		p.list["a.example"] = []api.Database{{Name: dbName("books"), User: dbName("clerk"), Kind: api.PostgreSQL, ID: "x", Size: -1, Unfinished: true}}
		p.answer = answered(rpc.Conflict("PostgreSQL of this site is not ready yet. Ask again in a minute: a new password finishes the database, which is in the list already"))
	})
	late := p.submit(path, form)
	wantText(t, "late", late, "Ask again in a minute", "clerk , size not known Not complete Its creation did not come to its end. New password finishes it.")
	if late.StatusCode != 409 || strings.Contains(late.text(), "does not answer") || late.form(path).Get("new_name") == "books" {
		t.Errorf("late: %d, the form has %v: %s", late.StatusCode, late.form(path), late.text())
	}
	// A minute later.
	p.agentHas(func() { p.answer = nil })
	done := p.confirm(p.submit(path+"/password", p.get(path).form(path+"/password")))
	if !strings.Contains(done.body, dbPassword) {
		t.Errorf("a new password: %d %s", done.StatusCode, done.text())
	}
	// It does not run any more: its button is on the page Server.
	p.agentHas(func() { p.list["a.example"][0].Unfinished, p.postgresSilent = false, true })
	silent := p.get(path)
	wantText(t, "silent", silent, "PostgreSQL does not answer, so it is not known whether its databases are complete. The page Server says whether it runs, and can start it.")
	if !silent.hasLink("/server#services-title") {
		t.Error("nothing leads there")
	}
}

// filledPath is the tab of a site with a database in PostgreSQL in its form.
func filledPath(tab, name string) string {
	return tab + "?kind=postgresql&new_name=" + name + "&new_user=" + name + "#add"
}

// Whoever has chosen PostgreSQL and is told to try again must not find MariaDB chosen, and create the database there.
func TestTheFormKeepsTheKindAfterARefusal(t *testing.T) {
	keeps := func(name string, res response, path string, status int) {
		t.Helper()
		got := res.form(path)
		if fields := got.Get("kind") + " " + got.Get("new_name") + " " + got.Get("new_user"); res.StatusCode != status || fields != "postgresql books clerk" || !slices.Contains(res.open(), "add") {
			t.Errorf("%s: %d, the form has %q, unfolded %v", name, res.StatusCode, fields, res.open())
		}
	}
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	p.has("a.example", "blog")
	form := page.form(path)
	form.Set("kind", "postgresql")
	form.Set("new_name", "books")
	form.Set("new_user", "clerk")
	for name, tt := range map[string]struct {
		answer error
		status int
	}{
		"busy":                  {&rpc.Error{Code: rpc.CodeNotStarted, Message: "x"}, 503},
		"failed":                {rpc.Failed("cannot ask PostgreSQL, so nothing was created", nil), 502},
		"an exception for 5432": {rpc.Conflict("a.example may use another PostgreSQL of this server, at port 5432. Remove that exception first"), 409},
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
		p.list["a.example"] = append(p.list["a.example"], api.Database{Name: dbName("books"), User: dbName("clerk"), Kind: api.PostgreSQL, ID: "x"})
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
	p.bases = api.DBList{NotInstalled: []api.DatabaseKind{api.MariaDB, api.PostgreSQL}}
	if text := p.get(sitePath(p.site) + "/server").text(); !strings.HasPrefix(text, "In order ") {
		t.Errorf("the overview: %s", text)
	}
	page := p.get(sitePath(p.site) + "/databases")
	wantText(t, "the tab", page, "This site has no database.")
	if alerts := slices.Concat(page.alerts("warning"), page.alerts("danger")); len(alerts) > 0 || strings.Contains(page.body, "status-orange") {
		t.Errorf("the tab: %q", alerts)
	}
}

func TestTheHintAboutTheExtension(t *testing.T) {
	const hint = "PHP 8.4 does not have the extension pgsql yet, and without it PHP cannot connect to PostgreSQL. Add it on the page PHP"
	lacks, has := map[string][]string{"8.4": {"curl", "mysql"}}, map[string][]string{"8.4": {"curl", "pgsql"}}
	for name, tt := range map[string]struct {
		fields     []string
		postgres   bool
		extensions map[string][]string
		want       int
	}{
		"lacks it":              {[]string{"kind", "php"}, true, lacks, 1},
		"has it":                {[]string{"kind", "php"}, true, has, 0},
		"not known":             {[]string{"kind", "php"}, true, nil, 0},
		"only MariaDB":          {[]string{"kind", "php"}, false, lacks, 0},
		"a site without PHP":    {[]string{"kind", "static"}, true, lacks, 0},
		"an application behind": {[]string{"kind", "proxy", "proxy", "http://127.0.0.1:3000"}, true, lacks, 0},
	} {
		p := newDBPanel(t)
		_, path, _ := p.open("a.example", tt.fields...)
		p.has("a.example", "blog")
		if tt.postgres {
			p.withPostgres("books")
		}
		p.extensions = tt.extensions
		page := p.get(path)
		if got := strings.Count(page.text(), hint); got != tt.want || page.hasLink("/php#php-8.4") != (tt.want > 0) {
			t.Errorf("%s: %d times: %s", name, got, page.text())
		}
		if !tt.postgres {
			continue
		}
		// Beside the password it is there once as well.
		form := page.form(path)
		form.Set("kind", "postgresql")
		if got := strings.Count(p.submit(path, form).text(), hint); got != tt.want {
			t.Errorf("%s: %d times beside the password", name, got)
		}
		form.Set("kind", "mariadb")
		if got := strings.Count(p.submit(path, form).text(), hint); got != tt.want {
			t.Errorf("%s: %d times beside the password of another one", name, got)
		}
	}
}

// The question, the form and what is said about each kind, in a language that has only files.
func TestKindsInAnotherLanguage(t *testing.T) {
	p := serverless(t, api.PostgreSQL)
	_, path, page := p.open("a.example", "kind", "php")
	p.has("a.example", "blog")
	p.connections, p.postgresConnections = 75, 50
	p.extensions = map[string][]string{"8.4": {}}
	form := page.form(path)
	form.Set("kind", "postgresql")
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
	p.agentHas(func() { p.absent = nil; p.withPostgres("books"); p.postgresSilent, p.silent = true, true })
	pages["both, silent"] = p.get(path)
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
		`{"Kind":"postgresql"}`: "/server",
		`{"Kind":"postgresql","For":{"Site":"gone.example","Name":"books","User":"books","Kind":"postgresql"}}`: "/server",
		`{"Kind":"","For":{"Site":"a.example","Name":"books","User":"clerk"}}`:                                  sitePath(p.site()) + "/databases?kind=mariadb&new_name=books&new_user=clerk#add",
	} {
		result, err := p.resultOf(t.Context(), store.Job{NewJob: store.NewJob{Op: api.OpDBInstall, Payload: json.RawMessage(payload)}, Status: store.JobSucceeded}, nil)
		if err != nil || result.Path != want {
			t.Errorf("%s: %q, %v", payload, result.Path, err)
		}
	}
}

// What somebody gets for SSH is about the kinds that the site has, and no other one.
func TestThroughSSHHasTheKindsOfTheSite(t *testing.T) {
	const (
		mariadb, postgres           = "-L 3307:127.0.0.1:3306", "-L 5433:127.0.0.1:5432"
		dump, pgDump                = "mariadb-dump --single", "pg_dump --clean"
		workbench, pgAdmin          = "MySQL Workbench", "pgAdmin"
		ofMariaDB, ofPostgres, none = "Server 127.0.0.1 Copy Port 3306", "Server 127.0.0.1 Copy Port 5432", "on PostgreSQL can be used right now"
	)
	all := []string{mariadb, postgres, dump, pgDump, workbench, pgAdmin, ofMariaDB, ofPostgres, none}
	only, other := []string{mariadb, dump, workbench, ofMariaDB}, []string{postgres, pgDump, pgAdmin, ofPostgres}
	for name, tt := range map[string]struct {
		change func(p *dbPanel)
		want   []string
	}{
		"no database":            {func(*dbPanel) {}, only},
		"MariaDB":                {func(p *dbPanel) { p.has("a.example", "blog") }, only},
		"PostgreSQL":             {func(p *dbPanel) { p.withPostgres("shop") }, other},
		"both":                   {func(p *dbPanel) { p.has("a.example", "blog"); p.withPostgres("shop") }, slices.Concat(only, other)},
		"no database, no server": {func(p *dbPanel) { p.absent = []api.DatabaseKind{api.MariaDB} }, nil},
		"nobody knows the database": {func(p *dbPanel) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("no answer", nil) })
		}, slices.Concat(only, other)},
		"one that is not complete": {func(p *dbPanel) {
			p.withPostgres("shop")
			p.list["a.example"][0].Unfinished = true
		}, append(slices.Clone(other), none)},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDBPanel(t)
			_, path, _ := p.open("a.example", "kind", "static")
			tt.change(p)
			text := p.get(path).text()
			if got := strings.Contains(text, "Through SSH"); got != (tt.want != nil) {
				t.Errorf("the card is there: %t", got)
			}
			for _, part := range all {
				if got, want := strings.Contains(text, part), slices.Contains(tt.want, part); got != want {
					t.Errorf("%q is there: %t", part, got)
				}
			}
		})
	}
	p := newDBPanel(t)
	site, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "blog")
	p.withPostgres("shop")
	page := p.get(path)
	login := site.Spec.User.String() + "@example.com"
	wantText(t, "both", page, "A database program TablePlus, DBeaver, HeidiSQL, MySQL Workbench, pgAdmin Show",
		"MariaDB Server 127.0.0.1 Copy Port 3306 Copy Database blog Copy User blog_u Copy PostgreSQL Server 127.0.0.1 Copy Port 5432 Copy Database shop Copy User shop_u Copy Where",
		"ssh -N "+mariadb+" "+postgres+" "+login, "MariaDB 127.0.0.1 port 3307 PostgreSQL 127.0.0.1 port 5433",
		"PostgreSQL pg_dump --clean --if-exists --no-owner -h 127.0.0.1 -U USER DATABASE > dump.sql psql -h 127.0.0.1 -U USER DATABASE < dump.sql")
	seen := map[string]bool{}
	for n := range page.nodes() {
		if id := attr(n, "id"); id != "" && seen[id] {
			t.Errorf("two elements are %q", id)
		} else {
			seen[id] = true
		}
	}
}

// The application behind a proxy site runs outside of it, so nothing leads it from 5432 to the PostgreSQL of this site. A tunnel
// belongs to the user of the site, and so keeps that port.
func TestWhereAnApplicationFindsPostgres(t *testing.T) {
	const later = "After a restore on another server, PostgreSQL of this site has another port: enter that in the application then."
	for _, kind := range []string{"proxy", "static"} {
		p := newDBPanel(t)
		fields := []string{"kind", kind}
		port := "5432"
		if kind == "proxy" {
			fields, port = append(fields, "proxy", "http://127.0.0.1:3000"), "20007"
		}
		_, path, page := p.open("a.example", fields...)
		form := page.form(path)
		form.Set("kind", "postgresql")
		p.withPostgres("shop")
		p.has("a.example", "blog")
		made := p.submit(path, form)
		wantText(t, kind, made, "Host 127.0.0.1 Copy Port "+port+" Copy", "MariaDB localhost port 3306 ,", "PostgreSQL 127.0.0.1 port "+port+" ", "-L 5433:127.0.0.1:5432 ",
			"PostgreSQL Server 127.0.0.1 Copy Port 5432 Copy Database shop Copy")
		if strings.Contains(made.text(), later) != (kind == "proxy") {
			t.Errorf("%s: %s", kind, made.text())
		}
		// A new password for MariaDB has nothing to do with that.
		p.agentHas(func() { p.list["a.example"] = nil })
		p.has("a.example", "blog")
		if page := p.get(path); strings.Contains(page.text(), later) || strings.Contains(page.text(), "20007") {
			t.Errorf("%s, only MariaDB: %s", kind, page.text())
		}
	}

	// The agent falls silent right after it has made the password: then the page leaves out the port, and does not name a wrong one.
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	form := page.form(path)
	form.Set("kind", "postgresql")
	p.agentHas(func() {
		p.answer = func(rpc.Progress) (any, error) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("no answer", nil) })
			return api.DBSecret{Password: dbPassword}, nil
		}
	})
	made := p.submit(path, form)
	if card, _, _ := strings.Cut(made.text(), "The databases of the site could not be listed"); !strings.Contains(card, "Host 127.0.0.1 Copy") || strings.Contains(card, "Port") || !strings.Contains(card, dbPassword) {
		t.Errorf("without an answer: %s", card)
	}
}
