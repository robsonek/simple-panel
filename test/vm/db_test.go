//go:build vm

package vm

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// sql runs statements as root.
func sql(t *testing.T, statements string) string {
	t.Helper()
	return strings.TrimSpace(output(t, "/usr/bin/mariadb", "--batch", "--skip-column-names", "-e", statements))
}

// logEverything turns on the logs of MariaDB that could get a password.
func logEverything(t *testing.T) {
	t.Helper()
	output(t, "/usr/bin/install", "-d", "-o", "mysql", "-g", "adm", "/var/log/mysql")
	const conf = "[mariadbd]\ngeneral_log = 1\ngeneral_log_file = /var/log/mysql/general.log\nlog_bin = /var/log/mysql/binary\n"
	if err := os.WriteFile("/etc/mysql/mariadb.conf.d/99-sp-test.cnf", []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "restart", "mariadb.service")
}

// allCookies sends every cookie back, also a secure one over http: the panel of
// this test has no nginx before it.
type allCookies struct{ cookies map[string]*http.Cookie }

func (j *allCookies) SetCookies(_ *url.URL, cookies []*http.Cookie) {
	for _, c := range cookies {
		j.cookies[c.Name] = &http.Cookie{Name: c.Name, Value: c.Value}
	}
}

func (j *allCookies) Cookies(*url.URL) []*http.Cookie {
	var all []*http.Cookie
	for _, c := range j.cookies {
		all = append(all, c)
	}
	return all
}

// signedInPanel starts the agent and the panel and returns a signed-in browser.
func signedInPanel(t *testing.T) *browser {
	t.Helper()
	needRules(t)
	const listen = "127.0.0.1:18080"
	if err := devMain(listen); err != nil {
		t.Fatal(err)
	}
	b := &browser{base: "http://" + listen, Client: &http.Client{
		Timeout:       time.Minute,
		Jar:           &allCookies{map[string]*http.Cookie{}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	totp := b.createAccount(t, setupLink(t), "admin")
	b.signIn(t, "admin", totp)
	return b
}

// versionOn reads the version of the site from a form of a page.
func versionOn(t *testing.T, page answer) string {
	t.Helper()
	m := regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(page.body)
	if m == nil {
		t.Fatalf("no version: %d %s", page.status, page.body)
	}
	return m[1]
}

// newPasswordForm finds which database the button for a new password of wp_site is about.
var newPasswordForm = regexp.MustCompile(`name="name" value="wp_site">\s*<input type="hidden" name="id" value="([^"]+)">\s*<input type="hidden" name="passwords" value="(\d+)">`)

// passwordOn reads the password that a page shows.
func passwordOn(t *testing.T, page answer) string {
	t.Helper()
	m := regexp.MustCompile(`<code class="copyable" id="made-password">([A-Za-z0-9]{32})</code>`).FindStringSubmatch(page.body)
	if page.status != 200 || m == nil || page.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("no password: %d %s", page.status, page.body)
	}
	return m[1]
}

// newDatabase has the tab of a site create a database, whose server is there, and returns the password.
func (b *browser) newDatabase(t *testing.T, tab, kind, name string) string {
	t.Helper()
	return passwordOn(t, b.post(t, tab, url.Values{"version": {versionOn(t, b.get(t, tab))}, "kind": {kind}, "new_name": {name}, "new_user": {name}}))
}

// watchProcesses collects the arguments and environments of every process that
// it sees until stop is called.
func watchProcesses() (stop func() string) {
	done := make(chan struct{})
	seen := map[string]bool{}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			for _, pattern := range []string{"/proc/[0-9]*/cmdline", "/proc/[0-9]*/environ"} {
				paths, _ := filepath.Glob(pattern)
				for _, path := range paths {
					if data, err := os.ReadFile(path); err == nil {
						seen[strings.ReplaceAll(string(data), "\x00", " ")] = true
					}
				}
			}
		}
	})
	return func() string {
		close(done)
		wg.Wait()
		var all strings.Builder
		for s := range seen {
			all.WriteString(s + "\n")
		}
		return all.String()
	}
}

// checkNoTrace looks for the passwords in everything that the server keeps.
func checkNoTrace(t *testing.T, passwords []string) {
	t.Helper()
	sql(t, "FLUSH LOGS")
	output(t, "/usr/bin/journalctl", "--sync")
	journal := output(t, "/usr/bin/journalctl", "--no-pager", "--all", "--output=export")
	places := map[string]string{"journal": journal}
	// The panel database is below /var/lib/simple-panel, the binary and general
	// logs of MariaDB are below /var/log/mysql.
	for _, root := range []string{"/var/log", "/etc/simple-panel", "/var/lib/simple-panel", "/var/lib/mysql"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // it has gone meanwhile
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			places[path] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, password := range passwords {
		for place, text := range places {
			if strings.Contains(text, password) {
				t.Errorf("%s holds a password", place)
			}
		}
	}
	// The logs that were looked at are the ones that are written.
	for path, text := range map[string]string{
		"/var/log/mysql/general.log":           "GRANT ALL PRIVILEGES ON `wp\\_site`.*",
		"/var/lib/simple-panel/panel/panel.db": "admin",
		"/etc/simple-panel/databases.json":     "wp_site",
	} {
		if !strings.Contains(places[path]+places[path+"-wal"], text) {
			t.Errorf("%s lacks %q, so the search proves nothing", path, text)
		}
	}
	binary := ""
	for path, text := range places {
		if strings.HasPrefix(path, "/var/log/mysql/binary.0") {
			binary += text
		}
	}
	if !strings.Contains(binary, "wp_site") {
		t.Error("no binary log with the statements")
	}
}

// client runs the mariadb client as the user of a site, which is how its
// programs and, later, its SSH sessions connect. how is "socket" or "tcp".
func client(t *testing.T, spec api.SiteSpec, how, user, password, statements string) string {
	t.Helper()
	args := "--protocol=socket"
	if how == "tcp" {
		args = "--protocol=tcp -h 127.0.0.1 --skip-ssl" // no warning about a certificate
	}
	return asSite(t, spec, "export MYSQL_PWD="+password+"\nmariadb --no-defaults "+args+" -u "+user+
		" --batch --skip-column-names <<'SQL'\n"+statements+"\nSQL\n")
}

func databaseNames(t *testing.T, spec api.SiteSpec) []string {
	t.Helper()
	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, db := range list.Databases {
		names = append(names, db.Name.String())
	}
	return names
}

// idOf returns the ID of a database that a site has now.
func idOf(t *testing.T, spec api.SiteSpec, name string) string {
	t.Helper()
	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	for _, db := range list.Databases {
		if db.Name.String() == name {
			return db.ID
		}
	}
	t.Fatalf("%s has no database %s", spec.Domain, name)
	return ""
}

func TestDatabases(t *testing.T) {
	needWebBase(t)
	logEverything(t)
	b := signedInPanel(t)

	// The first site is made through the panel, which makes its databases.
	a := b.post(t, "/sites", url.Values{"domain": {"one.test"}, "kind": {"php"}, "php": {"8.4"}, "public_dir": {"public"}})
	if a.status != http.StatusSeeOther {
		t.Fatalf("new site: %d %s", a.status, a.body)
	}
	within(t, time.Minute, "the site is created", func() bool { return strings.Contains(b.get(t, "/sites/1").body, ">Active</span>") })
	one := phpSpec(t, "one.test", "8.4")
	two := phpSpec(t, "two.test", "8.4")
	mustApply(t, two)

	stopWatching := watchProcesses()
	const tab = "/sites/1/databases"
	create := func(name string) string {
		t.Helper()
		return b.newDatabase(t, tab, "mariadb", name)
	}
	first := create("wp_site")
	spare := create("wp_spare")
	page := b.get(t, tab)
	form := newPasswordForm.FindStringSubmatch(page.body)
	if form == nil {
		t.Fatalf("no form for a new password: %s", page.body)
	}
	question := b.post(t, tab+"/password", url.Values{"version": {versionOn(t, page)}, "name": {"wp_site"}, "id": {form[1]}, "passwords": {form[2]}})
	password := passwordOn(t, b.confirm(t, tab+"/password", question, "gives the user wp_site of the database wp_site of one.test a new password"))
	// The second site, whose database differs where the first has a _.
	other, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{
		Site: two.Domain, Name: parse(t, ident.ParseDBName, "wpxsite"), User: parse(t, ident.ParseDBName, "wpxsite"),
	})
	if err != nil {
		t.Fatal(err)
	}
	processes := stopWatching()
	passwords := []string{first, spare, password, other.Password}
	for _, p := range passwords {
		if strings.Contains(processes, p) {
			t.Error("a password was in the process list")
		}
	}
	if !strings.Contains(processes, "/usr/bin/mariadb --no-defaults") {
		t.Error("the client was never seen, so the process list proves nothing")
	}
	checkNoTrace(t, passwords)

	// Each user has its database, over the socket and over 127.0.0.1.
	sql(t, "CREATE TABLE wpxsite.secret (word TEXT); INSERT INTO wpxsite.secret VALUES ('of two')")
	for _, how := range []string{"socket", "tcp"} {
		out := client(t, one, how, "wp_site", password, "SHOW DATABASES;")
		if strings.TrimSpace(out) != "information_schema\nwp_site" {
			t.Errorf("%s: the first site sees %q", how, out)
		}
		out = client(t, one, how, "wp_site", password,
			"CREATE TABLE IF NOT EXISTS wp_site.t (n INT); INSERT INTO wp_site.t VALUES (1); SELECT COUNT(*) > 0 FROM wp_site.t;")
		if strings.TrimSpace(out) != "1" {
			t.Errorf("%s: its own database: %q", how, out)
		}
		for _, statement := range []string{
			"SELECT word FROM wpxsite.secret;",
			"USE wpxsite;",
			"CREATE DATABASE wpzsite;", // _ in a grant would allow it
			"SELECT User FROM mysql.global_priv;",
			"GRANT SELECT ON wp_site.* TO wpxsite@localhost;",
			"CREATE USER more@localhost;",
			"SET GLOBAL general_log = 0;",
		} {
			if out := client(t, one, how, "wp_site", password, statement); !strings.Contains(out, "ERROR") || !strings.Contains(out, "denied") {
				t.Errorf("%s: %s gave %q", how, statement, out)
			}
		}
		if out := client(t, two, how, "wpxsite", other.Password, "SELECT * FROM wp_site.t;"); !strings.Contains(out, "denied") {
			t.Errorf("%s: the second site reads the first: %q", how, out)
		}
		if out := client(t, one, how, "wp_site", first, "SELECT 1;"); !strings.Contains(out, "Access denied") {
			t.Errorf("%s: the old password works: %q", how, out)
		}
	}
	if grants := sql(t, "SHOW GRANTS FOR wp_site@localhost; SHOW GRANTS FOR wp_site@'127.0.0.1'"); strings.Count(grants, "\n") != 3 || strings.Contains(grants, "GRANT OPTION") {
		t.Errorf("grants %q", grants)
	}
	if charset := sql(t, "SELECT default_character_set_name FROM information_schema.schemata WHERE schema_name = 'wp_site'"); charset != "utf8mb4" {
		t.Errorf("character set %q", charset)
	}

	// Nobody from elsewhere reaches MariaDB.
	outsideNetwork(t)
	if !reaches(clientIP(2), serverIP, 80) {
		t.Error("the network outside reaches nothing")
	}
	if reaches(clientIP(2), serverIP, 3306) || reaches("fd00:5::2", serverIPv6, 3306) {
		t.Error("MariaDB is reachable from outside")
	}

	// One site cannot take all connections of MariaDB. PDO in PHP, as programs do.
	put(t, one, "public/limit.php", `<?php
		$open = [];
		try {
			while (count($open) < 100) {
				$host = count($open) % 2 ? '127.0.0.1' : 'localhost';
				$open[] = new PDO("mysql:host=$host;dbname=wp_site", 'wp_site', '`+password+`');
			}
		} catch (PDOException $e) {
			echo count($open), ' ', $e->getCode(), "\n";
		}
		foreach (['localhost', '127.0.0.1'] as $host) {
			try {
				new PDO("mysql:host=$host", 'wp_site', '`+password+`');
				echo "$host let in\n";
			} catch (PDOException $e) {
				echo "$host ", $e->getCode(), "\n";
			}
		}
		new PDO('mysql:host=localhost;dbname=wpxsite', 'wpxsite', '`+other.Password+`');
		echo 'the other site connects';`)
	var limit string
	eventually(t, "PHP answers", func() bool {
		a, err := request("http://one.test/limit.php", nil)
		limit = a.body
		return err == nil && a.status == 200
	})
	if want := "75 1226\nlocalhost 1226\n127.0.0.1 1226\nthe other site connects"; limit != want {
		t.Errorf("connections: %q, want %q", limit, want)
	}

	// With many databases, they share what one site can have. Nothing else about them changes.
	limits := func() string {
		return sql(t, "SELECT DISTINCT User, Host, max_user_connections FROM mysql.user WHERE User LIKE 'wp%' ORDER BY 1, 2")
	}
	for _, name := range []string{"wp_3", "wp_4"} {
		if _, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: one.Domain, Name: parse(t, ident.ParseDBName, name), User: parse(t, ident.ParseDBName, name)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := limits(); strings.Count(got, "\t50") != 8 || strings.Count(got, "wpxsite\t127.0.0.1\t75") != 1 || strings.Count(got, "\n") != 9 {
		t.Errorf("limits with four databases:\n%s", got)
	}
	for _, how := range []string{"socket", "tcp"} {
		if out := client(t, one, how, "wp_site", password, "SELECT 1;"); strings.TrimSpace(out) != "1" {
			t.Errorf("%s: the password from before: %q", how, out)
		}
	}
	if out := get(t, "http://one.test/limit.php").body; !strings.HasPrefix(out, "50 1226\n") {
		t.Errorf("connections with four databases: %q", out)
	}
	for _, name := range []string{"wp_3", "wp_4"} {
		if _, err := call[any](t, api.OpDBDrop, api.DBDrop{Site: one.Domain, Name: parse(t, ident.ParseDBName, name), ID: idOf(t, one, name)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := limits(); strings.Count(got, "\t75") != 6 {
		t.Errorf("limits with two databases again:\n%s", got)
	}

	// What somebody else has made is left alone.
	sql(t, "CREATE DATABASE manual; CREATE USER byhand@localhost")
	for op, req := range map[string]any{
		api.OpDBCreate:        api.DBCreate{Site: one.Domain, Name: parse(t, ident.ParseDBName, "manual"), User: parse(t, ident.ParseDBName, "fresh")},
		api.OpDBResetPassword: api.DBReset{Site: one.Domain, Name: parse(t, ident.ParseDBName, "wpxsite"), ID: "unknown"},
	} {
		if _, err := call[any](t, op, req); err == nil || !strings.Contains(err.Error(), "conflict: ") {
			t.Errorf("%s: %v", op, err)
		}
	}
	if _, err := call[any](t, api.OpDBCreate, api.DBCreate{Site: one.Domain, Name: parse(t, ident.ParseDBName, "fresh"), User: parse(t, ident.ParseDBName, "byhand")}); err == nil {
		t.Error("a user that existed was taken over")
	}
	// The panel has none with this name, so there is nothing for it to delete.
	if _, err := call[any](t, api.OpDBDrop, api.DBDrop{Site: one.Domain, Name: parse(t, ident.ParseDBName, "manual"), ID: "unknown"}); err != nil {
		t.Error(err)
	}
	if out := sql(t, "SHOW DATABASES LIKE 'manual'"); !strings.Contains(out, "manual") {
		t.Errorf("the database of somebody else is gone: %q", out)
	}
	if _, err := call[any](t, api.OpDBDrop, api.DBDrop{Site: two.Domain, Name: parse(t, ident.ParseDBName, "wp_site"), ID: idOf(t, one, "wp_site")}); err == nil {
		t.Error("another site dropped the database")
	}

	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: one.Domain})
	if err != nil || len(list.Databases) != 2 || list.Databases[0].Name.String() != "wp_site" || list.Databases[0].Size <= 0 || list.Databases[1].Size != 0 {
		t.Errorf("list %+v %v", list, err)
	}

	// A deleted database takes its connections with it, also one that holds a
	// lock on a table and would make DROP DATABASE wait.
	sql(t, "CREATE TABLE wp_spare.t (n INT)")
	held := make(chan string)
	go func() {
		held <- client(t, one, "socket", "wp_spare", spare, "BEGIN; SELECT * FROM wp_spare.t; SELECT SLEEP(300);")
	}()
	eventually(t, "the connection holds its lock", func() bool {
		return sql(t, "SELECT COUNT(*) FROM information_schema.processlist WHERE user = 'wp_spare' AND info LIKE '%SLEEP%'") == "1"
	})
	start := time.Now()
	if _, err := call[any](t, api.OpDBDrop, api.DBDrop{Site: one.Domain, Name: parse(t, ident.ParseDBName, "wp_spare"), ID: idOf(t, one, "wp_spare")}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the deletion took %v", d)
	}
	select {
	case out := <-held:
		if !strings.Contains(out, "ERROR") {
			t.Errorf("the connection ended with %q", out)
		}
	case <-time.After(10 * time.Second):
		t.Error("the connection lives on")
	}

	// A deleted site takes its databases and users along, and no others.
	mustDelete(t, one)
	if left := sql(t, "SELECT schema_name FROM information_schema.schemata WHERE schema_name LIKE 'wp%' ORDER BY 1; SELECT DISTINCT User FROM mysql.global_priv WHERE User LIKE 'wp%' ORDER BY 1"); left != "wpxsite\nwpxsite" {
		t.Errorf("after deleting the site: %q", left)
	}
	if names := databaseNames(t, one); len(names) != 0 {
		t.Errorf("still recorded: %v", names)
	}
	record, err := os.ReadFile("/etc/simple-panel/databases.json")
	if err != nil || bytes.Contains(record, []byte("wp_s")) || !bytes.Contains(record, []byte("wpxsite")) {
		t.Errorf("record %s %v", record, err)
	}
	if out := client(t, two, "tcp", "wpxsite", other.Password, "SELECT word FROM wpxsite.secret;"); strings.TrimSpace(out) != "of two" {
		t.Errorf("the other site: %q", out)
	}
	if out, err := exec.Command("/usr/bin/mariadb", "-e", "USE manual").CombinedOutput(); err != nil {
		t.Errorf("the database made by hand: %s %v", out, err)
	}
}

// resetOf is the request of the page for a new password.
func resetOf(t *testing.T, site api.SiteSpec, name ident.DBName) api.DBReset {
	t.Helper()
	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: site.Domain})
	if err != nil {
		t.Fatal(err)
	}
	for _, db := range list.Databases {
		if db.Name == name && !db.Missing && !list.Silent {
			return api.DBReset{Site: site.Domain, Name: name, ID: db.ID, Passwords: db.Passwords}
		}
	}
	t.Fatalf("no database %s in %+v", name, list)
	return api.DBReset{}
}

// A site that keeps a lock on its own table cannot keep its password from being
// changed.
func TestNewPasswordWhileTheSiteHoldsALock(t *testing.T) {
	webServer(t)
	site := phpSpec(t, "lock.test", "8.4")
	mustApply(t, site)
	name := parse(t, ident.ParseDBName, "shop")
	old, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: site.Domain, Name: name, User: name})
	if err != nil {
		t.Fatal(err)
	}
	sql(t, "CREATE TABLE shop.t (n INT)")
	held := make(chan string)
	go func() {
		held <- client(t, site, "socket", "shop", old.Password, "USE shop; LOCK TABLES t WRITE; SELECT SLEEP(300);")
	}()
	eventually(t, "the lock is held", func() bool {
		return sql(t, "SELECT COUNT(*) FROM information_schema.processlist WHERE user = 'shop' AND info LIKE '%SLEEP%'") == "1"
	})
	request := resetOf(t, site, name)
	start := time.Now()
	fresh, err := call[api.DBSecret](t, api.OpDBResetPassword, request)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the change took %v", d)
	}
	if _, err := call[api.DBSecret](t, api.OpDBResetPassword, request); err == nil || !strings.Contains(err.Error(), "was asked for since this page was opened") {
		t.Errorf("the same request again: %v", err)
	}
	select {
	case out := <-held:
		if !strings.Contains(out, "ERROR") {
			t.Errorf("the connection ended with %q", out)
		}
	case <-time.After(10 * time.Second):
		t.Error("the connection with the old password lives on")
	}
	if out := client(t, site, "socket", "shop", old.Password, "SELECT 1;"); !strings.Contains(out, "Access denied") {
		t.Errorf("the old password: %q", out)
	}
	if out := client(t, site, "socket", "shop", fresh.Password, "SELECT 1;"); strings.TrimSpace(out) != "1" {
		t.Errorf("the new password: %q", out)
	}

	// The export that the panel suggests has the routines and events too.
	out := client(t, site, "socket", "shop", fresh.Password,
		"USE shop; CREATE FUNCTION two() RETURNS INT DETERMINISTIC RETURN 2; CREATE EVENT daily ON SCHEDULE EVERY 1 DAY DO DELETE FROM t;")
	if out != "" {
		t.Fatalf("routine and event: %q", out)
	}
	dump := asSite(t, site, "export MYSQL_PWD="+fresh.Password+"\nmariadb-dump --no-defaults --single-transaction --routines --events -u shop shop")
	for _, want := range []string{"CREATE TABLE `t`", "FUNCTION `two`", "EVENT `daily`", "Dump completed"} {
		if !strings.Contains(dump, want) {
			t.Errorf("the dump lacks %q: %s", want, dump)
		}
	}
}

// While a command of root changes the server, a new password has to wait. If the
// panel gives up meanwhile, the password must not change later: nobody would have
// the new one.
func TestNewPasswordThatWasGivenUp(t *testing.T) {
	webServer(t)
	site := phpSpec(t, "late.test", "8.4")
	mustApply(t, site)
	name := parse(t, ident.ParseDBName, "late")
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: site.Domain, Name: name, User: name})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile("/run/simple-panel-agent.lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := call[api.DBSecret](t, api.OpDBResetPassword, resetOf(t, site, name), giveUpEnv+"=1s"); err == nil || !strings.Contains(err.Error(), rpc.CodeNotStarted) {
		t.Errorf("the request that was taken back: %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if out := client(t, site, "socket", "late", secret.Password, "SELECT 1;"); strings.TrimSpace(out) != "1" {
		t.Errorf("the password has changed although the agent said that nothing was started: %q", out)
	}
	if fresh, err := call[api.DBSecret](t, api.OpDBResetPassword, resetOf(t, site, name), giveUpEnv+"=10s"); err != nil || fresh.Password == "" {
		t.Errorf("the next request: %v", err)
	}
}
