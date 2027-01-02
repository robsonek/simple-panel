package web

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const dbPassword = "Sup3rSecretSup3rSecretSup3rSec12"

// dbPanel is a sitesPanel whose agent knows about databases.
type dbPanel struct {
	connections, next int // see api.DBList
	// The same about direct access.
	restart, firewallOff bool
	lets                 bool // the firewall lets in whatever no rule is about
	others               []string
	outside              func() // what happens before the agent answers about that
	*panel
	list   map[string][]api.Database // by domain
	silent bool
	// See api.DBList.
	postgresSilent      bool
	absent              []api.DatabaseKind
	postgresConnections int
	extensions          map[string][]string // see api.PHPList
	certificate         string
	postgresCertificate string
	certificateLater    bool
	// answer handles db.create and db.reset_password instead of returning
	// dbPassword.
	answer   func(progress rpc.Progress) (any, error)
	requests []string // "op request"
	// outsideOf is the last request about who else gets in.
	outsideOf string
}

func newDBPanel(t *testing.T) *dbPanel {
	t.Helper()
	p := &dbPanel{panel: sitesPanel(t), list: map[string][]api.Database{}}
	p.now = func() time.Time { return p.time }
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		switch op {
		case api.OpPHPList:
			p.mu.Lock()
			defer p.mu.Unlock()
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}, Extensions: p.extensions}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		}
		p.mu.Lock()
		answer := p.answer
		var ref api.SiteRef
		json.Unmarshal(req, &ref)
		list := api.DBList{Databases: p.list[ref.Domain.String()], Silent: p.silent, Certificate: p.certificate, CertificateLater: p.certificateLater, Connections: p.connections, NextConnections: p.next,
			PostgresSilent: p.postgresSilent, PostgresConnections: p.postgresConnections, NotInstalled: p.absent, PostgresCertificate: p.postgresCertificate, PostgresPort: 20007}
		if op == api.OpDBOutside {
			p.outsideOf = string(req)
			if p.outside != nil {
				p.outside()
			}
		}
		outside := api.DBOutside{Restart: p.restart, Others: p.others}
		firewall := api.FirewallStatus{Installed: true, Active: !p.firewallOff, Refuses: !p.lets}
		if op == api.OpDBRemotePassword || op == api.OpDBCreate || op == api.OpDBResetPassword || op == api.OpDBDrop {
			p.requests = append(p.requests, op+" "+string(req))
		}
		p.mu.Unlock()
		switch op {
		case api.OpDBList:
			return list, nil
		case api.OpFirewallStatus:
			return firewall, nil
		case api.OpDBOutside:
			return outside, nil
		case api.OpDBCreate, api.OpDBResetPassword, api.OpDBRemotePassword:
			if answer != nil {
				return answer(progress)
			}
			progress("Working")
			return api.DBSecret{Password: dbPassword}, nil
		}
		return nil, nil
	})
	return p
}

func (p *dbPanel) has(domain string, names ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, name := range names {
		p.list[domain] = append(p.list[domain], api.Database{Name: dbName(name), User: dbName(name + "_u"), ID: "id-" + name, Passwords: 3, Size: 49152})
	}
}

// withPostgres adds databases of PostgreSQL to a.example. The caller has the lock if it has to be had.
func (p *dbPanel) withPostgres(names ...string) {
	for _, name := range names {
		p.list["a.example"] = append(p.list["a.example"], api.Database{Name: dbName(name), User: dbName(name + "_u"), Kind: api.PostgreSQL, ID: "id-" + name, Passwords: 1, Size: 8 << 20})
	}
}

func (p *dbPanel) asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

func dbName(s string) ident.DBName {
	n, err := ident.ParseDBName(s)
	if err != nil {
		panic(err)
	}
	return n
}

// open returns the site and its Databases tab.
func (p *dbPanel) open(name string, fields ...string) (store.Site, string, response) {
	p.t.Helper()
	site := p.activeSite(name, fields...)
	path := sitePath(site) + "/databases"
	return site, path, p.get(path)
}

// noSecret checks that the panel has kept the password nowhere.
func (p *dbPanel) noSecret() {
	p.t.Helper()
	files, err := filepath.Glob(p.path + "*")
	if err != nil || len(files) == 0 {
		p.t.Fatal(files, err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			p.t.Fatal(err)
		}
		if strings.Contains(string(data), dbPassword) {
			p.t.Errorf("%s holds the password", file)
		}
	}
	for name, text := range map[string]string{"log": p.log.String(), "audit log": strings.Join(p.audited(), "\n")} {
		if strings.Contains(text, dbPassword) {
			p.t.Errorf("the %s has the password: %s", name, text)
		}
	}
}

func TestProposedDatabaseName(t *testing.T) {
	long := strings.Repeat("abcdefghij.", 5) + "pl"
	for _, tt := range []struct {
		domain string
		taken  []string
		want   string
	}{
		{"shop.example.com", nil, "shop_example_com"},
		{"my-shop.pl", nil, "my_shop_pl"},
		{"1a.test", nil, "db_1a_test"},
		{"żółw.pl", nil, "xn_w_uga1v8h_pl"},
		{long, nil, "abcdefghij_abcdefghij_abcdefghij_abcdefghij_abcd"},
		{"debian.sys.maint", nil, "db_debian_sys_maint"},
		{"pg.test", nil, "db_pg_test"}, // for PostgreSQL
		{"a.test", []string{"a_test"}, "a_test_2"},
		{"a.test", []string{"a_test", "a_test_2"}, "a_test_3"},
		{long, []string{"abcdefghij_abcdefghij_abcdefghij_abcdefghij_abcd"}, "abcdefghij_abcdefghij_abcdefghij_abcdefghij_ab_2"},
	} {
		got := proposeDBName(domain(tt.domain), tt.taken)
		if got != tt.want {
			t.Errorf("%s, taken %v: %q, want %q", tt.domain, tt.taken, got, tt.want)
		}
		if _, err := ident.ParseDBName(got); err != nil {
			t.Error(err)
		}
	}
}

// The report and the mails write sizes on their own, and the pages in English just as they do.
func TestSizesInEnglish(t *testing.T) {
	for size, want := range map[int64]string{
		-1: "Unknown", 0: "0 B", 1023: "1023 B", 1024: "1.0 KB", 49152: "48.0 KB",
		5 << 20: "5.0 MB", 3<<30 + 1<<29: "3.5 GB", 2 << 40: "2.0 TB",
	} {
		if page, report := texts.InEnglish(texts.Size(size)), status.Size(size); page != want || report != want {
			t.Errorf("%d: %q on a page and %q in the report, want %q", size, page, report, want)
		}
	}
}

func TestDatabasesTab(t *testing.T) {
	for _, fields := range [][]string{
		{"kind", "static"},
		{"kind", "php"},
		{"kind", "proxy", "proxy", "http://127.0.0.1:3000"},
	} {
		p := newDBPanel(t)
		site, path, page := p.open("a.example", fields...)
		if page.StatusCode != 200 {
			t.Fatalf("%v: %d", fields, page.StatusCode)
		}
		if overview := p.get(sitePath(site)); !strings.Contains(overview.body, `href="`+path+`"`) {
			t.Errorf("%v: no tab", fields)
		}
		wantText(t, "empty", page, "This site has no database", "SSH",
			"mariadb-dump --single-transaction --routines --events -u USER -p DATABASE > dump.sql")
		for n := range page.nodes() {
			if id := attr(n, "id"); (id == "new_name" || id == "new_user") && attr(n, "maxlength") != fmt.Sprint(ident.MaxDBName) {
				t.Errorf("%s: maxlength %q", id, attr(n, "maxlength"))
			}
		}
		form := page.form(path)
		if form.Get("new_name") != "a_example" || form.Get("new_user") != "a_example" {
			t.Errorf("proposed %v", form)
		}

		p.has("a.example", "shop", "a_example")
		p.has("b.example", "secret_of_b")
		page = p.get(path)
		wantText(t, "list", page, "shop MariaDB , User shop_u , 48.0 KB New password : shop", "a_example MariaDB , User a_example_u , 48.0 KB", "and: MariaDB localhost port 3306 , or the socket /run/mysqld/mysqld.sock")
		if strings.Contains(page.body, "secret_of_b") {
			t.Error("another site's database is listed")
		}
		if got := page.form(path).Get("new_name"); got != "a_example_2" {
			t.Errorf("proposed %q", got)
		}
	}
}

func TestCreateADatabase(t *testing.T) {
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	jobs := p.jobs()
	form := page.form(path)
	form.Set("new_name", "shop")
	form.Set("new_user", "clerk")
	res := p.submit(path, form)
	if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %q %s", res.StatusCode, res.Header.Get("Cache-Control"), res.text())
	}
	if n := strings.Count(res.body, dbPassword); n != 1 {
		t.Errorf("the password is on the page %d times", n)
	}
	wantText(t, "password", res, "Host localhost", "Port 3306", "Database shop", "User clerk", "Password "+dbPassword, "does not store")
	if strings.Contains(res.body, "hx-get") {
		t.Error("the page would load again by itself")
	}
	want := []string{`db.create {"Site":"a.example","Name":"shop","User":"clerk"}`}
	if got := p.asked(); !reflect.DeepEqual(got, want) {
		t.Errorf("asked %q", got)
	}
	p.wantAudit("admin | db.create | a.example shop | " + clientIP + " | ok")
	if p.jobs() != jobs {
		t.Error("a job was added")
	}
	p.noSecret()
	if strings.Contains(p.get(path).body, dbPassword) {
		t.Error("the password is shown again")
	}
}

func TestDatabaseFormsThatAreRefused(t *testing.T) {
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	create := func(fields ...string) response {
		form := page.form(path)
		for pair := range slices.Chunk(fields, 2) {
			form.Set(pair[0], pair[1])
		}
		return p.submit(path, form)
	}

	res := create("new_name", "Shop!", "new_user", "root")
	if res.StatusCode != 422 || !strings.Contains(res.errorAt("new_name"), "lower-case") || !strings.Contains(res.errorAt("new_user"), "reserved") {
		t.Errorf("%d %q %q", res.StatusCode, res.errorAt("new_name"), res.errorAt("new_user"))
	}
	res = create("version", "999")
	if res.StatusCode != 409 {
		t.Errorf("an old form: %d", res.StatusCode)
	}
	wantText(t, "old form", res, "changed meanwhile")
	if res := p.post(path+"/password", "version", page.form(path).Get("version"), "name", "../x"); res.StatusCode != 422 {
		t.Errorf("a bad name: %d", res.StatusCode)
	}
	if got := p.asked(); len(got) != 0 {
		t.Fatalf("asked %q", got)
	}

	p.has("a.example", "shop")
	for _, tt := range []struct {
		name   string
		answer func(rpc.Progress) (any, error)
		status int
		text   string
		audit  string
	}{
		{"conflict", func(rpc.Progress) (any, error) { return nil, rpc.Conflict("the database a_example already exists") },
			409, "The database a_example already exists.", "refused"},
		{"failure", func(rpc.Progress) (any, error) { return nil, rpc.Failed("MariaDB did not set up the database", nil) },
			502, "MariaDB did not set up the database.", "failed"},
		{"busy", func(rpc.Progress) (any, error) {
			return nil, &rpc.Error{Code: rpc.CodeNotStarted, Message: "the client left before the operation started"}
		}, 503, "busy with another change", "agent busy"},
		// That there was no progress does not prove that nothing has begun.
		{"silent", func(rpc.Progress) (any, error) { time.Sleep(time.Second); return nil, nil },
			502, "not known whether", "unknown"},
		{"no answer", func(progress rpc.Progress) (any, error) {
			progress("Creating")
			time.Sleep(time.Second)
			return nil, nil
		}, 502, "not known whether", "unknown"},
		{"agent died", func(rpc.Progress) (any, error) { return nil, fmt.Errorf("gone") },
			502, "not known whether", "unknown"},
	} {
		p.databaseTimeout = 300 * time.Millisecond
		p.mu.Lock()
		p.answer = tt.answer
		p.mu.Unlock()
		res := create()
		if res.StatusCode != tt.status || !strings.Contains(res.text(), tt.text) {
			t.Errorf("%s: %d %s", tt.name, res.StatusCode, res.text())
		}
		p.wantAudit("admin | db.create | a.example a_example | " + clientIP + " | " + tt.audit)
		if res := p.confirm(p.submit(path+"/password", p.get(path).form(path+"/password"))); res.StatusCode != tt.status {
			t.Errorf("%s, new password: %d", tt.name, res.StatusCode)
		}
		p.wantAudit("admin | db.reset_password | a.example shop | " + clientIP + " | " + tt.audit)
	}

	p.Agent = rpc.NewClient("/nonexistent")
	res = create()
	if res.StatusCode != 503 || !strings.Contains(res.text(), "nothing was changed") {
		t.Errorf("no agent: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | db.create | a.example a_example | " + clientIP + " | not sent")
}

func TestNewDatabasePassword(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	form := p.get(path).form(path + "/password")
	question := p.submit(path+"/password", form)
	wantText(t, "the question", question, "gives the user shop_u of the database shop of a.example a new password", "cut off until they get the new one")
	if got := p.asked(); len(got) > 0 {
		t.Fatalf("without a code the agent was asked for %q", got)
	}
	res := p.confirm(question)
	if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	wantText(t, "password", res, "Database shop", "User shop_u", "Password "+dbPassword, "does not store")
	want := []string{`db.reset_password {"Site":"a.example","Name":"shop","ID":"id-shop","Passwords":3}`}
	if got := p.asked(); !reflect.DeepEqual(got, want) {
		t.Errorf("asked %q", got)
	}
	p.wantAudit("admin | db.reset_password | a.example shop | " + clientIP + " | ok")
	p.noSecret()

	// The question from before must not confirm another change of the password.
	p.mu.Lock()
	p.list["a.example"][0].Passwords++
	present := slices.Clone(p.list["a.example"])
	p.mu.Unlock()
	if res := p.confirm(question); res.StatusCode != 409 || strings.Contains(res.body, dbPassword) || len(p.asked()) != 1 {
		t.Errorf("an old question: %d %s", res.StatusCode, res.text())
	}

	// Without the list afterwards, the password is still shown.
	done := false
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		switch {
		case op == api.OpDBResetPassword:
			done = true
			return api.DBSecret{Password: dbPassword}, nil
		case op == api.OpDBList && !done:
			return api.DBList{Databases: present}, nil
		}
		return nil, rpc.Failed("no", nil)
	})
	res = p.confirm(p.submit(path+"/password", p.get(path).form(path+"/password")))
	wantText(t, "without the list", res, "Database shop", "User shop_u", "Password "+dbPassword, "could not be listed")
}

func TestAnUnfinishedDatabaseSaysSo(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	p.mu.Lock()
	p.list["a.example"][0].Unfinished, p.list["a.example"][0].Size = true, -1
	p.mu.Unlock()
	wantText(t, "list", p.get(path), "shop_u , size not known Not complete Its creation did not come to its end. New password finishes it.")
	// Its user has dropped it, or MariaDB does not answer.
	p.mu.Lock()
	p.list["a.example"][0].Unfinished, p.list["a.example"][0].Missing = false, true
	p.mu.Unlock()
	wantText(t, "missing", p.get(path), "Missing MariaDB does not have it any more. New password creates it again, empty, and its data comes back from a backup .")
	p.mu.Lock()
	p.silent = true
	p.mu.Unlock()
	wantText(t, "silent", p.get(path), "MariaDB does not answer, so it is not known whether its databases are complete.", "Go to Server")
}

// A database can be created after somebody has read what the deletion of the site deletes.
func TestDeletionOfASiteNamesAllDatabases(t *testing.T) {
	p := newDBPanel(t)
	site := p.activeSite("a.example", "kind", "static")
	p.has("a.example", "shop")
	action := sitePath(site) + "/delete"
	form := p.get(sitePath(site) + "/settings").form(action)
	form.Set("confirm_domain", "a.example")
	asked := p.submit(action, form)
	wantText(t, "the question", asked, "enter a new code", "its database shop with its user")
	p.has("a.example", "blog")
	jobs := p.jobs()
	form = asked.form(action)
	form.Set(codeField, p.code())
	res := p.submit(action, form)
	if res.StatusCode != 409 || p.jobs() != jobs || !strings.Contains(res.text(), "What this does has changed since you have read it.") || !strings.Contains(res.text(), "shop and blog") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if res := p.confirm(p.deletion(site)); res.StatusCode != 303 {
		t.Errorf("after reading it again: %d %s", res.StatusCode, res.text())
	}
}

func TestDatabasesOfAWorkingSite(t *testing.T) {
	p := newDBPanel(t)
	p.has("a.example", "shop")
	p.createSite("domain", "a.example", "kind", "static")
	path := sitePath(p.site()) + "/databases"
	page := p.get(path)
	wantText(t, "tab", page, "cannot be changed until")
	for _, action := range []string{path, path + "/password", path + "/delete"} {
		if fields := page.form(action); len(fields) != 0 {
			t.Errorf("%s can be used: %v", action, fields)
		}
		res := p.post(action, "version", p.version(), "kind", "mariadb", "new_name", "x", "new_user", "x", "name", "shop", "database", "shop id-shop", "confirm_name", "shop", codeField, p.code())
		if res.StatusCode != 409 || !strings.Contains(res.text(), "has not ended yet") {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
	}
	if got := p.asked(); len(got) != 0 {
		t.Errorf("asked %q", got)
	}
}

func TestDeleteADatabase(t *testing.T) {
	p := newDBPanel(t)
	site, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop", "blog")
	page := p.get(path)
	if form := page.form(path + "/delete"); form.Get("database") != "shop id-shop" || !form.Has("confirm_name") || form.Has(codeField) {
		t.Fatalf("form %v", form)
	}
	jobs := p.jobs()
	send := func(name, typed, code string) response {
		return p.post(path+"/delete", "version", p.version(), "database", name+" id-"+name, "confirm_name", typed, codeField, code)
	}
	unused := p.code()
	for _, tt := range []struct {
		name, typed, code string
		status            int
		want              string
	}{
		{"shop", "", unused, 422, "Enter shop to delete"},
		{"shop", "blog", unused, 422, "Enter shop to delete"},
		{"other", "other", unused, 422, "has no such database"},
		{"shop", "shop", "", 200, "This deletes the database shop of a.example with all its data, and its user shop_u. Whatever still uses it shows errors from then on. "},
		{"shop", "shop", "000000", 422, "Wrong code"},
	} {
		if res := send(tt.name, tt.typed, tt.code); res.StatusCode != tt.status || !strings.Contains(res.text(), tt.want) {
			t.Errorf("%+v: %d %s", tt, res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs || len(p.asked()) != 0 {
		t.Fatal("deleted without a confirmation")
	}

	res := send("shop", " shop ", unused)
	recent, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	job := recent[0]
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpDBDrop || string(job.Payload) != `{"Site":"a.example","Name":"shop","ID":"id-shop"}` ||
		job.Title != "Delete the database shop of a.example" {
		t.Fatalf("%d %+v", res.StatusCode, job)
	}
	p.wantAudit(fmt.Sprintf("admin | db.drop | %s | %s | queued as job %d", job.Title, clientIP, job.ID))
	if p.site().Version() != site.Version() || p.site().Status() != store.SiteActive {
		t.Error("the site changed")
	}
	p.finish(store.JobSucceeded, "")
	if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+path+`"`) {
		t.Errorf("no way back: %s", done.text())
	}
}

// The page can be older than the database that has the name by now.
func TestDeletingADatabaseThatWasCreatedAgain(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	form := p.get(path).form(path + "/delete")
	form.Set("confirm_name", "shop")
	p.mu.Lock()
	p.list["a.example"][0].ID = "another"
	p.mu.Unlock()
	jobs := p.jobs()
	unused := p.code()
	for _, code := range []string{"", unused} {
		form.Set(codeField, code)
		if res := p.submit(path+"/delete", form); res.StatusCode != 422 || !strings.Contains(res.text(), "created again since you have opened the page") {
			t.Errorf("%d %s", res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("a job was added")
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
}

func TestDeletingASiteListsItsDatabases(t *testing.T) {
	p := newDBPanel(t)
	site, _, _ := p.open("a.example", "kind", "static")
	if page := p.deletion(site); strings.Contains(page.text(), "its database") {
		t.Errorf("without databases: %s", page.text())
	}
	p.has("a.example", "shop", "blog", "wiki")
	const want = "its system user and its databases shop, blog and wiki with their users. Its certificates go as well. There are no backups"
	wantText(t, "the question", p.deletion(site), want)

	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpDBList {
			return nil, rpc.Failed("no", nil)
		}
		return nil, nil
	})
	wantText(t, "unknown", p.deletion(site), "Any databases it has are deleted too, but they cannot be listed right now.")
}

func TestATakenDatabaseNameStaysInTheForm(t *testing.T) {
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	p.has("a.example", "shop_2")
	for _, tt := range []struct{ message, field, other string }{
		{"the database shop already exists", "new_name", "shop_3"},
		{"the database shop already exists, give it a new password if you do not have it", "new_name", "shop_3"},
		{"the user clerk already exists", "new_user", "clerk_2"},
	} {
		p.mu.Lock()
		p.answer = func(progress rpc.Progress) (any, error) {
			progress("Working")
			return nil, rpc.Conflict(tt.message)
		}
		p.mu.Unlock()
		form := page.form(path)
		form.Set("new_name", "shop")
		form.Set("new_user", "clerk")
		res := p.submit(path, form)
		if got := res.form(path); res.StatusCode != 409 || got.Get("new_name") != "shop" || got.Get("new_user") != "clerk" {
			t.Errorf("%s: %d %v", tt.message, res.StatusCode, got)
		}
		text := res.errorAt(tt.field)
		if !strings.Contains(text, tt.message[4:]) || !strings.Contains(text, "Free to try: "+tt.other+".") {
			t.Errorf("%s: at the field %q", tt.message, text)
		}
	}
}

// The agent has the full time from when it begins, which can be at the last moment.
// Otherwise a password would change after the page has said that the outcome is
// unknown.
func TestAnAgentThatBeginsLateIsWaitedFor(t *testing.T) {
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	p.databaseTimeout = 500 * time.Millisecond
	p.mu.Lock()
	p.answer = func(progress rpc.Progress) (any, error) {
		time.Sleep(350 * time.Millisecond)
		progress("Working")
		time.Sleep(350 * time.Millisecond)
		return api.DBSecret{Password: dbPassword}, nil
	}
	p.mu.Unlock()
	res := p.submit(path, page.form(path))
	wantText(t, "after a wait", res, "Password "+dbPassword)
}

// With many databases the main one can run out of connections, so the tab says how many it has.
func TestTheTabTellsTheConnections(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.connections, p.next = 75, 75
	if text := p.get(path).text(); strings.Contains(text, "connections at once") {
		t.Errorf("without a database: %s", text)
	}
	p.has("a.example", "shop", "blog")
	page := p.get(path)
	wantText(t, "two databases", page, "Each user can have 75 connections at once")
	if strings.Contains(page.text(), "one more database") {
		t.Errorf("one more changes nothing: %s", page.text())
	}
	p.next = 66
	wantText(t, "before the third", p.get(path), "With one more database in MariaDB, each user of such a database of this site can only have 66 connections at once. Now it is 75.")
}

// change is for what the agent says about the only database of a.example.
func (p *dbPanel) change(change func(db *api.Database)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(&p.list["a.example"][0])
}

func (p *dbPanel) agentHas(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// A database without a remark is one with which nothing is wrong. So each field of the answer that can be bad has one.
func TestWhatIsWrongWithADatabaseIsSaid(t *testing.T) {
	type bad struct {
		change func(p *dbPanel)
		says   string // nothing if the field only tells which database it is
	}
	db := func(change func(db *api.Database), says string) bad {
		return bad{func(p *dbPanel) { p.change(change) }, says}
	}
	for of, fields := range map[reflect.Type]map[string]bad{
		reflect.TypeFor[api.DBList](): {
			"Databases":   {func(p *dbPanel) { p.list["a.example"] = nil }, "This site has no database."},
			"Silent":      {func(p *dbPanel) { p.silent = true }, "MariaDB does not answer, so it is not known"},
			"Certificate": {}, "PostgresCertificate": {}, "PostgresPort": {},
			"Postgres": {}, // for the question before a restore
			"CertificateLater": {func(p *dbPanel) {
				p.list["a.example"][0].Remote, p.certificateLater = &api.RemoteAccess{From: networks("203.0.113.9")}, true
			}, "CA certificate Available after the next restart of MariaDB"},
			"PostgresSilent":      {func(p *dbPanel) { p.postgresSilent = true }, "PostgreSQL does not answer, so it is not known"},
			"PostgresConnections": {func(p *dbPanel) { p.withPostgres("books"); p.postgresConnections = 1 }, "1 for all users together in PostgreSQL."},
			"NotInstalled":        {func(p *dbPanel) { p.absent = []api.DatabaseKind{api.PostgreSQL} }, "Not installed yet: the next page asks about it."},
			"Connections":         {func(p *dbPanel) { p.connections = 1 }, "Each user can have 1 connection at once."},
			"NextConnections":     {func(p *dbPanel) { p.connections, p.next = 2, 1 }, "can only have 1 connection at once. Now it is 2."},
		},
		reflect.TypeFor[api.Database](): {
			"Name": {}, "User": {}, "Kind": {}, "ID": {}, "Passwords": {},
			"Remote": db(func(db *api.Database) {
				db.Remote = &api.RemoteAccess{From: networks("203.0.113.9"), Trouble: api.RemoteNoFirewall}
			}, "The firewall is off or lets everybody in."),
			"Size":       db(func(db *api.Database) { db.Size = -1 }, "size not known"),
			"Missing":    db(func(db *api.Database) { db.Missing = true }, "Missing MariaDB does not have it any more."),
			"Unfinished": db(func(db *api.Database) { db.Unfinished = true }, "Not complete Its creation did not come to its end."),
		},
	} {
		for i := range of.NumField() {
			field, ok := fields[of.Field(i).Name]
			if !ok {
				t.Errorf("what does the page say if %s of %s is bad?", of.Field(i).Name, of)
			}
			if field.change == nil {
				continue
			}
			p := newDBPanel(t)
			_, path, _ := p.open("a.example", "kind", "static")
			p.has("a.example", "shop")
			p.connections, p.next = 75, 75
			if text := p.get(path).text(); strings.Contains(text, field.says) {
				t.Errorf("%s: said without a reason: %s", of.Field(i).Name, text)
			}
			field.change(p)
			wantText(t, of.Field(i).Name, p.get(path), field.says)
		}
	}
}

// Only the server knows that there is none.
func TestNoDatabaseNeedsAnAnswer(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.Agent = rpc.NewClient("/nonexistent")
	page := p.get(path)
	wantText(t, "without an answer", page, "The panel cannot reach its agent, the service that manages this server. The databases of the site could not be listed.")
	if strings.Contains(page.text(), "no database") {
		t.Errorf("%s", page.text())
	}
}

func TestADeletionThatWaitsIsShown(t *testing.T) {
	p := newDBPanel(t)
	other := p.activeSite("b.example", "kind", "static")
	p.has("b.example", "shop")
	site, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop", "blog")
	p.confirm(p.post(path+"/delete", "version", fmt.Sprint(site.Version()), "database", "shop id-shop", "confirm_name", "shop"))
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	job := jobs[0]
	page := p.get(path)
	wantText(t, "waiting", page, "shop MariaDB , User shop_u , 48.0 KB Being deleted Show progress : shop blog")
	if !strings.Contains(page.body, fmt.Sprintf(`href="/jobs/%d"`, job.ID)) {
		t.Error("no way to the job")
	}
	if form := page.form(path + "/password"); form.Get("name") != "blog" || strings.Count(page.body, path+"/password") != 1 {
		t.Errorf("a new password for %v", form)
	}
	if form := page.form(path + "/delete"); form.Get("database") != "blog id-blog" || strings.Contains(page.body, "shop id-shop") {
		t.Errorf("deleted again: %v", form)
	}
	if text := p.get(sitePath(other) + "/databases").text(); strings.Contains(text, "Being deleted") {
		t.Error("the deletion belongs to another site")
	}
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	wantText(t, "running", p.get(path), "Being deleted")
	if err := p.Store.FinishJob(t.Context(), job.ID, store.JobFailed, "MariaDB says no", p.time); err != nil {
		t.Fatal(err)
	}
	page = p.get(path)
	const failed = "Not deleted The last deletion failed or was interrupted. Its user may be gone, and programs are refused then. Delete it again, or choose New password to keep it."
	wantText(t, "failed", page, "shop MariaDB , User shop_u , 48.0 KB "+failed+" New password : shop blog MariaDB , User blog_u , 48.0 KB New password : blog")
	if strings.Contains(page.text(), "Being deleted") || !belowHeader(t, page).hasLink(fmt.Sprintf("/jobs/%d", job.ID)) {
		t.Errorf("failed: %s", page.text())
	}

	p.change(func(db *api.Database) { db.Missing = true })
	wantText(t, "failed and missing", p.get(path), "Missing MariaDB does not have it any more.", failed)
	p.change(func(db *api.Database) { db.Missing = false })

	// The last one counts.
	p.confirm(p.post(path+"/delete", "version", fmt.Sprint(site.Version()), "database", "shop id-shop", "confirm_name", "shop"))
	if text := p.get(path).text(); !strings.Contains(text, "Being deleted Show progress : shop") || strings.Contains(text, failed) {
		t.Errorf("once more: %s", text)
	}
	p.finish(store.JobFailed, "")

	// A later deletion of another one, which is refused, hides nothing.
	p.confirm(p.post(path+"/delete", "version", fmt.Sprint(site.Version()), "database", "blog id-blog", "confirm_name", "blog"))
	wantText(t, "both", p.get(path), failed, "Being deleted Show progress : blog")
	p.finish(store.JobInterrupted, "")
	if n := strings.Count(p.get(path).text(), failed); n != 2 {
		t.Errorf("%d of 2 have not been deleted: %s", n, p.get(path).text())
	}

	// A new password brings the user back.
	reset := func(name string) {
		form := url.Values{"version": {fmt.Sprint(site.Version())}, "name": {name}, "id": {"id-" + name}, "passwords": {"3"}}
		p.confirm(p.submit(path+"/password", form))
	}
	p.agentHas(func() { p.answer = answered(rpc.Failed("no", nil)) })
	reset("shop")
	p.agentHas(func() { p.answer = nil })
	reset("blog")
	wantText(t, "a new password that failed", p.get(path), "shop MariaDB , User shop_u , 48.0 KB "+failed)
	reset("shop")
	wantText(t, "repaired", p.get(path), "shop MariaDB , User shop_u , 48.0 KB New password : shop blog MariaDB , User blog_u , 48.0 KB New password : blog")
}

// Somebody can have opened the tab before the deletion was asked for.
func TestNothingElseHappensToADatabaseThatIsBeingDeleted(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	page := p.get(path)
	question := p.submit(path+"/password", page.form(path+"/password"))
	form := page.form(path + "/delete")
	form.Set("confirm_name", "shop")
	p.confirm(p.submit(path+"/delete", form))
	jobs := p.jobs()
	unused := p.code()
	confirmed := question.form(path + "/password")
	confirmed.Set(codeField, unused)
	const waits = "The deletion of the database shop was asked for already and has not ended yet, so nothing was done now. Show progress"
	for name, res := range map[string]response{
		"a new password": p.submit(path+"/password", page.form(path+"/password")), "a confirmed one": p.submit(path+"/password", confirmed), "a second deletion": p.submit(path+"/delete", form),
	} {
		if res.StatusCode != 409 || res.isQuestion() {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
		wantText(t, name, res, waits)
	}
	if p.jobs() != jobs || len(p.asked()) > 0 {
		t.Errorf("%d jobs, asked %q", p.jobs(), p.asked())
	}
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil {
		t.Errorf("the code is used up: %v", err)
	}
}

// One that was created again has the same name and can have as many passwords. The agent gets the ID that was confirmed.
func TestANewPasswordIsForTheDatabaseOfTheForm(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	form := p.get(path).form(path + "/password")
	question := p.submit(path+"/password", form)
	p.change(func(db *api.Database) { db.ID = "another" })
	for name, res := range map[string]response{"the form": p.submit(path+"/password", form), "the question": p.confirm(question)} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "it was deleted and created again. So nothing was changed now.") || strings.Contains(res.body, dbPassword) {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	if got := p.asked(); len(got) > 0 {
		t.Errorf("asked %q", got)
	}
}

func TestTheColorsOfDatabases(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	for class, change := range map[string]func(db *api.Database){
		"status-red":    func(db *api.Database) { db.Missing, db.Unfinished = true, false },
		"status-orange": func(db *api.Database) { db.Missing, db.Unfinished = false, true },
	} {
		p.change(change)
		var classes []string
		for n := range belowHeader(t, p.get(path)).nodes() {
			if c, ok := strings.CutPrefix(attr(n, "class"), "status "); ok {
				classes = append(classes, c)
			}
		}
		if !slices.Equal(classes, []string{class}) {
			t.Errorf("%q, want %q", classes, class)
		}
	}
	p.change(func(db *api.Database) { db.Missing, db.Unfinished = false, false })
	p.confirm(p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"))
	p.finish(store.JobFailed, "")
	if page := p.get(path); !strings.Contains(page.body, `<span class="status status-orange"><span class="status-dot" aria-hidden="true"></span>Not deleted</span>`) {
		t.Errorf("not deleted: %s", page.text())
	}
}

// What is seldom needed is folded, but not if it is the only thing to do or has a mistake in it.
func TestWhatIsUnfoldedOnTheDatabasesTab(t *testing.T) {
	p := newDBPanel(t)
	_, path, page := p.open("a.example", "kind", "static")
	want := func(name string, page response, wants ...string) {
		t.Helper()
		var open []string
		for n := range page.nodes() {
			if n.Data == "details" && has(n, "open") {
				open = append(open, attr(n, "id"))
			}
		}
		if !slices.Equal(open, wants) {
			t.Errorf("%s: %q is open, want %q", name, open, wants)
		}
	}
	want("without a database", page, "add")
	p.has("a.example", "shop")
	want("with one", p.get(path))
	want("a bad name", p.post(path, "version", p.version(), "kind", "mariadb", "new_name", "!", "new_user", "x"), "add")
	want("not deleted", p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "x"), "delete")

	p.agentHas(func() { p.list["a.example"] = nil })
	res := p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop")
	wantText(t, "nothing to delete", res, "The site has no such database.")
	want("nothing to delete", res, "add")
	p.has("a.example", "blog", "shop", "wiki")
	res = p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "blog")
	if form := res.form(path + "/delete"); form.Get("database") != "shop id-shop" {
		t.Errorf("another one is chosen after a mistake: %v", form)
	}
	p.Agent = rpc.NewClient("/nonexistent")
	want("not known", p.get(path))
}

func TestAsManyDatabasesAsASiteCanHave(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	for i := range api.MaxSiteDatabases - 1 {
		p.has("a.example", fmt.Sprintf("db_%d", i))
	}
	const full = "A site can have 20 databases at most. Delete one to add another."
	if page := p.get(path); !page.form(path).Has("new_name") || strings.Contains(page.text(), full) {
		t.Error("another one does not fit")
	}
	p.has("a.example", "last")
	page := p.get(path)
	wantText(t, "full", page, full)
	defer func() {
		// A restore can bring more.
		p.has("a.example", "more", "even_more")
		page := p.get(path)
		wantText(t, "more than that", page, "This site has 22 databases. Another one can be added once it has fewer than 20.")
		if strings.Contains(page.text(), "at most") || strings.Contains(page.body, `name="new_name"`) {
			t.Errorf("more than that: %s", page.text())
		}
	}()
	if strings.Contains(page.body, `name="new_name"`) {
		t.Error("the form is still there")
	}
}

func TestTheQuestionBeforeANewDatabasePassword(t *testing.T) {
	const usual = "This gives the user shop_u of the database shop of a.example a new password, which the next page shows once. Whoever has it can read and change everything in the database. Programs with the present password are cut off until they get the new one."
	const silent = " MariaDB does not answer right now, so it is not known whether it still has this database. If not, this creates it again, empty."
	const empty = "This creates the database shop of a.example, empty, because MariaDB does not have it, or not completely. Its user shop_u gets a new password, which the next page shows once."
	for name, tt := range map[string]struct {
		change func(p *dbPanel)
		want   string
	}{
		"usual":      {func(*dbPanel) {}, usual + " To confirm this"},
		"silent":     {func(p *dbPanel) { p.silent = true }, usual + silent},
		"missing":    {func(p *dbPanel) { p.change(func(db *api.Database) { db.Missing = true }) }, empty},
		"unfinished": {func(p *dbPanel) { p.change(func(db *api.Database) { db.Unfinished = true }) }, empty},
	} {
		p := newDBPanel(t)
		_, path, _ := p.open("a.example", "kind", "static")
		p.has("a.example", "shop")
		tt.change(p)
		wantText(t, name, p.submit(path+"/password", p.get(path).form(path+"/password")), tt.want)
	}
}

// The tab in a language that has only files, in each state and after each form.
func TestTheDatabasesTabInAnotherLanguage(t *testing.T) {
	refused := 0
	for name, change := range map[string]func(p *dbPanel){
		"none":       func(p *dbPanel) { p.list["a.example"] = nil },
		"some":       func(p *dbPanel) { p.has("a.example", "blog"); p.connections, p.next = 75, 66 },
		"unfinished": func(p *dbPanel) { p.change(func(db *api.Database) { db.Unfinished, db.Size = true, -1 }) },
		"missing":    func(p *dbPanel) { p.change(func(db *api.Database) { db.Missing, db.Size = true, -1 }) },
		"silent":     func(p *dbPanel) { p.silent = true },
		"no agent":   func(p *dbPanel) { p.Agent = rpc.NewClient("/nonexistent") },
		"full": func(p *dbPanel) {
			for i := range api.MaxSiteDatabases {
				p.has("a.example", fmt.Sprintf("db_%d", i))
			}
		},
		"with a key": func(p *dbPanel) {
			if _, err := p.Store.AddSSHKey(t.Context(), p.site().ID, 0, numberedKey(t, 1), "Add", 0, p.time); err != nil {
				t.Fatal(err)
			}
		},
		"a deletion waits": func(p *dbPanel) {
			path := sitePath(p.site()) + "/databases"
			p.confirm(p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"))
		},
		"busy":        func(p *dbPanel) { p.answer = answered(&rpc.Error{Code: rpc.CodeNotStarted}) },
		"taken":       func(p *dbPanel) { p.answer = answered(rpc.Conflict("the database a_example already exists")) },
		"no password": func(p *dbPanel) { p.answer = answered(fmt.Errorf("gone")) },
	} {
		p := newDBPanel(t)
		_, path, _ := p.open("a.example", "kind", "static")
		p.has("a.example", "shop")
		change(p)
		p.speaks(anotherLanguage(t))
		version := p.version()
		pages := []response{p.get(path)}
		for _, form := range [][]string{
			{""}, {"", "kind", "mariadb", "new_name", "!", "new_user", "!"}, {"", "kind", "mariadb", "new_name", "a_example", "new_user", "a_example"}, {"", "version", "99"},
			{"/password"}, {"/password", "name", "shop"}, {"/password", "name", "shop", "id", "id-shop", "passwords", "3"}, {"/password", "name", "shop", "id", "x", "passwords", "3"},
			{"/password", "name", "gone", "id", "x", "passwords", "3"}, {"/delete"}, {"/delete", "database", "shop id-shop"}, {"/delete", "database", "shop x"}, {"/delete", "database", "gone x"},
			{"/delete", "version", "99"},
		} {
			page := p.post(path+form[0], append(slices.Clone(form[1:]), "version", version)...) // the first version counts
			if page.isQuestion() {
				if form[0] != "/password" {
					continue
				}
				if page = p.confirm(page); page.isQuestion() {
					t.Fatalf("%s: %s", name, page.text())
				}
			}
			refused++
			pages = append(pages, page)
		}
		for _, page := range pages {
			// What the agent says is English in every language.
			values := []string{"gone", "shop_u", "shop", "blog_u", "blog", "a_example_2", "a_example", "localhost", "MariaDB", "PHP", "SSH", "SFTP", "KB", "db_", "a.example", dbPassword,
				"The database a_example already exists."}
			if found := englishOn(page, values...); len(found) > 0 {
				t.Errorf("%s: %d, in English: %q", name, page.StatusCode, found)
			}
		}
	}
	if refused < 100 {
		t.Errorf("only %d forms were answered", refused)
	}
}

func answered(err error) func(rpc.Progress) (any, error) {
	return func(rpc.Progress) (any, error) { return nil, err }
}

// Two things can be true at once, and neither hides the other: what is wrong with a database, a deletion that waits, MariaDB
// that does not answer, and a list that nobody has.
func TestStatesOfDatabasesTogether(t *testing.T) {
	const silent, deleted = "MariaDB does not answer, so it is not known", "Being deleted Show progress : shop"
	for name, bad := range map[string]struct {
		change       func(db *api.Database)
		label, about string // about is what to do, which nobody needs for one that goes
	}{
		"in order":     {func(*api.Database) {}, "", ""},
		"missing":      {func(db *api.Database) { db.Missing, db.Size = true, -1 }, "Missing", "MariaDB does not have it any more."},
		"not complete": {func(db *api.Database) { db.Unfinished, db.Size = true, -1 }, "Not complete", "Its creation did not come to its end."},
	} {
		for _, waits := range []bool{false, true} {
			for _, quiet := range []bool{false, true} {
				p := newDBPanel(t)
				_, path, _ := p.open("a.example", "kind", "static")
				p.has("a.example", "shop")
				if waits {
					p.confirm(p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"))
				}
				p.change(bad.change)
				p.agentHas(func() { p.silent = quiet })
				page := p.get(path)
				text := page.text()
				for want, there := range map[string]bool{
					bad.about: !waits || bad.about == "", silent: quiet, deleted: waits, "New password : shop": !waits, "Delete a database": !waits,
					"Missing": bad.label == "Missing", "Not complete": bad.label == "Not complete", "This site has no database": false,
				} {
					if strings.Contains(text, want) != there {
						t.Errorf("%s, a deletion waits: %v, silent: %v: %q is there: %v\n%s", name, waits, quiet, want, !there, text)
					}
				}
				p.Agent = rpc.NewClient("/nonexistent")
				if text := p.get(path).text(); !strings.Contains(text, "could not be listed") || strings.Contains(text, "no database") || strings.Contains(text, "shop_u") {
					t.Errorf("%s: without a list: %s", name, text)
				}
			}
		}
	}
}

// belowHeader is a page of a site from its first card on, without the links of the tabs, and what stands above that about a form.
func belowHeader(t *testing.T, page response) response {
	t.Helper()
	_, content, ok := strings.Cut(page.body, `<section class="card`)
	if !ok {
		t.Errorf("no page of a site: %d %s", page.StatusCode, page.text())
	}
	for n := range page.nodes() {
		if has(n, "data-notice") || attr(n, "class") == "alert alert-success" {
			content += "<p>" + n.FirstChild.Data + "</p>"
		}
	}
	return response{body: `<section class="card` + content}
}

// copied returns what each button of a page copies.
func copied(t *testing.T, page response) (texts []string) {
	t.Helper()
	byID := map[string]string{}
	for n := range page.nodes() {
		if id := attr(n, "id"); id != "" && n.FirstChild != nil && n.FirstChild.Type == html.TextNode {
			byID[id] = n.FirstChild.Data
		}
	}
	for n := range page.nodes() {
		if id := attr(n, "data-copy"); id != "" {
			texts = append(texts, byID[id])
		}
	}
	return texts
}

func (r response) hasLink(to string) bool {
	for n := range r.nodes() {
		if n.Data == "a" && attr(n, "href") == to {
			return true
		}
	}
	return false
}

// What somebody copies from the tab, and where it leads.
func TestWhatTheDatabasesTabLeadsTo(t *testing.T) {
	p := newDBPanel(t)
	site, path, page := p.open("a.example", "kind", "static")
	login := site.Spec.User.String() + "@example.com"
	ssh := []string{"example.com", "22", site.Spec.User.String(), "127.0.0.1", "3306"}
	tunnel := "ssh -N -L 3307:127.0.0.1:3306 " + login
	if got := copied(t, page); !slices.Equal(got, append(slices.Clone(ssh), tunnel)) {
		t.Errorf("copied: %q", got)
	}
	wantText(t, "a dump", page, "Log in with ssh "+login+" and run one of these there.", "-u USER -p DATABASE > dump.sql mariadb -u USER -p DATABASE < dump.sql")
	if !belowHeader(t, page).hasLink(sitePath(site) + "/ssh") {
		t.Error("no way to the tab SSH")
	}
	made := p.submit(path, page.form(path))
	if got := copied(t, made); !slices.Equal(got, slices.Concat([]string{dbPassword, "a_example", "a_example", "localhost", "3306"}, ssh, []string{tunnel})) {
		t.Errorf("after a creation: %q", got)
	}
	p.has("a.example", "shop")
	p.change(func(db *api.Database) { db.Missing = true })
	p.agentHas(func() { p.silent = true })
	if page = p.get(path); !belowHeader(t, page).hasLink(sitePath(site)+"/backups") || !page.hasLink("/server#services-title") {
		t.Error("no way to the backups or to the services")
	}

	// The server has lost the site.
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpSiteCheck:
			return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
		case api.OpDBList:
			return api.DBList{Databases: []api.Database{{Name: dbName("shop"), User: dbName("shop"), ID: "1"}}}, nil
		}
		return nil, nil
	})
	page = p.get(path)
	wantText(t, "locked", page, "The server does not have this site any more, so nothing about it can be changed.")
	for _, action := range []string{path, path + "/password", path + "/delete"} {
		if fields := page.form(action); len(fields) != 0 {
			t.Errorf("%s can be used: %v", action, fields)
		}
	}
}

// A program gets what it asks for of each database whose user can sign in, and of no other one.
func TestTheValuesForADatabaseProgram(t *testing.T) {
	p := newDBPanel(t)
	site, path, page := p.open("a.example", "kind", "static")
	of := func(page response) []string {
		values := copied(t, page)
		return values[5 : len(values)-1] // without those of the server, and the command
	}
	const none = "3306 Copy This site has no database. Where to enter the values for SSH"
	wantText(t, "none", page, "Through SSH", none)
	if got := of(page); len(got) != 0 {
		t.Errorf("without a database: %q", got)
	}
	p.has("a.example", "shop", "blog")
	page = p.get(path)
	if got := of(page); !slices.Equal(got, []string{"shop", "shop_u", "blog", "blog_u"}) {
		t.Errorf("two databases: %q", got)
	}
	if strings.Count(page.body, `id="name-shop"`) != 1 || strings.Count(page.body, `data-copy="user-blog"`) != 1 {
		t.Error("the buttons do not tell the databases apart")
	}
	wantText(t, "rows", page, "A database program TablePlus, DBeaver, HeidiSQL, MySQL Workbench Show", "Key Your private key: the file without .pub",
		"Another program Through a command that keeps running Show", "Export or import As a file, on the server Show")

	for name, change := range map[string]func(*api.Database){
		"missing":      func(db *api.Database) { db.Missing = true },
		"not complete": func(db *api.Database) { db.Unfinished = true },
	} {
		p.change(func(db *api.Database) { db.Missing, db.Unfinished = false, false })
		p.change(change) // of shop
		if got := of(p.get(path)); !slices.Equal(got, []string{"blog", "blog_u"}) {
			t.Errorf("%s: %q", name, got)
		}
	}
	p.change(func(db *api.Database) { db.Missing, db.Unfinished = false, false })
	const noneUsable = "No database of this site on MariaDB can be used right now. The list above says why."
	if text := p.get(path).text(); strings.Contains(text, noneUsable) {
		t.Error("no database can be used, although two can")
	}
	p.confirm(p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"))
	page = p.get(path)
	if got := of(page); !slices.Equal(got, []string{"blog", "blog_u"}) {
		t.Errorf("being deleted: %q", got)
	}
	p.finish(store.JobFailed, "")
	page = p.get(path)
	if got := of(page); !slices.Equal(got, []string{"blog", "blog_u"}) {
		t.Errorf("not deleted, perhaps without its user: %q", got)
	}
	p.confirm(p.post(path+"/delete", "version", p.version(), "database", "blog id-blog", "confirm_name", "blog"))
	page = p.get(path)
	if got := of(page); len(got) != 0 || strings.Contains(page.text(), "This site has no database") {
		t.Errorf("none can be used: %q", got)
	}
	wantText(t, "none can be used", page, noneUsable)

	// Without JavaScript, a button would do nothing.
	buttons := 0
	for n := range page.nodes() {
		if has(n, "data-copy") {
			if buttons++; !has(n, "hidden") || !has(n, "data-js") {
				t.Errorf("without JavaScript, a button is there that copies %s", attr(n, "data-copy"))
			}
		}
	}
	if buttons != 6 {
		t.Errorf("%d buttons", buttons)
	}

	// Nobody says that there is no database if the server has not answered.
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("no", nil) })
	if page = p.get(sitePath(site) + "/databases"); strings.Contains(page.text(), "This site has no database") || !slices.Equal(of(page), []string{"127.0.0.1", "5432"}) {
		t.Errorf("without an answer: %s", page.text())
	}
}

// A new password of another database, whose name only begins in the same way, repairs nothing.
func TestAFailedDeletionIsOfOneDatabase(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop", "shop_2")
	p.confirm(p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"))
	p.finish(store.JobFailed, "")
	p.confirm(p.post(path+"/password", "version", p.version(), "name", "shop_2", "id", "id-shop_2", "passwords", "3"))
	if text := p.get(path).text(); strings.Count(text, "Not deleted") != 1 {
		t.Error(text)
	}
}

// Only a new password after the deletion brings the user back.
func TestANewPasswordBeforeADeletionRepairsNothing(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	p.confirm(p.submit(path+"/password", p.get(path).form(path+"/password")))
	p.confirm(p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"))
	job, err := p.startOldest()
	if err == nil { // the audit log goes by the clock of this computer, and not by that of the panel here
		err = p.Store.FinishJob(t.Context(), job.ID, store.JobFailed, "", time.Now().Add(time.Hour))
	}
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, "after it", p.get(path), "Not deleted The last deletion failed or was interrupted.")
}

// The panel knows its jobs, also if the agent does not answer.
func TestADeletionIsNotQueuedTwiceWithoutTheAgent(t *testing.T) {
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.has("a.example", "shop", "blog")
	question := p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop")
	p.confirm(p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"))
	jobs := p.jobs()
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("no", nil) })
	const waits = "The deletion of the database shop was asked for already and has not ended yet, so nothing was done now."
	for name, res := range map[string]response{
		"the form":       p.post(path+"/delete", "version", p.version(), "database", "shop id-shop", "confirm_name", "shop"),
		"the question":   p.confirm(question),
		"a new password": p.post(path+"/password", "version", p.version(), "name", "shop", "id", "id-shop", "passwords", "3"),
	} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), waits) {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("it was queued twice")
	}
	// Another one can still be deleted: the agent decides once it answers.
	if res := p.confirm(p.post(path+"/delete", "version", p.version(), "database", "blog id-blog", "confirm_name", "blog")); res.StatusCode != 303 || p.jobs() != jobs+1 {
		t.Errorf("another one: %d", res.StatusCode)
	}
}
