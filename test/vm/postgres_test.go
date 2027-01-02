//go:build vm

package vm

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	postgresBin   = "/usr/lib/postgresql/19/bin/"
	psql          = postgresBin + "psql"
	postgresState = "/var/lib/sp-test-postgres" // from before a restart of the server, with the password of a
)

func postgresUnit(spec api.SiteSpec) string {
	return "sp-postgresql-" + spec.User.String() + ".service"
}
func postgresData(spec api.SiteSpec) string {
	return "/var/lib/simple-panel/postgresql/" + spec.User.String()
}

// postgresPort is the one that the instance of a site has.
func postgresPort(t *testing.T, spec api.SiteSpec) string {
	t.Helper()
	return fmt.Sprint(credential(t, spec.User.String()).Uid)
}

// overSocket is the command of a site that runs a statement as the superuser of its PostgreSQL.
func overSocket(t *testing.T, spec api.SiteSpec, statement string) string {
	t.Helper()
	return fmt.Sprintf("PGCONNECT_TIMEOUT=10 %s -X -qAt -v ON_ERROR_STOP=1 -h %s -p %s -U postgres -d postgres -c %s 2>&1", psql, postgresData(spec), postgresPort(t, spec), quoted(statement))
}

// asPostgres runs a statement as the superuser of the PostgreSQL of a site.
func asPostgres(t *testing.T, spec api.SiteSpec, statement string) string {
	t.Helper()
	return strings.TrimSpace(asUser(credential(t, spec.User.String()), overSocket(t, spec, statement)))
}

func installPostgres(t *testing.T) {
	t.Helper()
	needRules(t)
	if _, err := call[struct{}](t, api.OpDBInstall, api.DBInstall{Kind: api.PostgreSQL}); err != nil {
		t.Fatal(err)
	}
}

func askPG(t *testing.T, spec api.SiteSpec, name, user string) (string, error) {
	t.Helper()
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: parse(t, ident.ParseDBName, name), User: parse(t, ident.ParseDBName, user), Kind: api.PostgreSQL})
	return secret.Password, err
}

func createPG(t *testing.T, spec api.SiteSpec, name, user string) string {
	t.Helper()
	password, err := askPG(t, spec, name, user)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return password
}

// listed returns a database as the list of its site has it.
func listed(t *testing.T, spec api.SiteSpec, name string) api.Database {
	t.Helper()
	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: spec.Domain})
	if err != nil || list.PostgresSilent {
		t.Errorf("the list: %+v, %v", list, err)
	}
	i := slices.IndexFunc(list.Databases, func(db api.Database) bool { return db.Name.String() == name })
	if i < 0 {
		t.Fatalf("%s is not in the list: %+v", name, list)
	}
	return list.Databases[i]
}

func newPassword(t *testing.T, spec api.SiteSpec, name string) (string, error) {
	t.Helper()
	db := listed(t, spec, name)
	secret, err := call[api.DBSecret](t, api.OpDBResetPassword, api.DBReset{Site: spec.Domain, Name: db.Name, ID: db.ID, Passwords: db.Passwords})
	return secret.Password, err
}

func dropPG(t *testing.T, spec api.SiteSpec, name string) error {
	t.Helper()
	db := listed(t, spec, name)
	_, err := call[struct{}](t, api.OpDBDrop, api.DBDrop{Site: spec.Domain, Name: db.Name, ID: db.ID})
	return err
}

// quoted is a word for a shell.
func quoted(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// inPG is the command of a site that runs a statement. to is what psql connects to, such as "user=shop dbname=shop".
func inPG(to, password, statement string) string {
	return fmt.Sprintf("PGPASSWORD=%s PGCONNECT_TIMEOUT=10 %s -X -qAt -v ON_ERROR_STOP=1 -c %s %s 2>&1", quoted(password), psql, quoted(statement), quoted("host=127.0.0.1 port=5432 "+to))
}

// wantPostgres looks at the PostgreSQL of a site as the panel wants it.
func wantPostgres(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	port := postgresPort(t, spec)
	for what, tt := range map[string][2]string{
		"the settings": {"SELECT concat_ws(' ', split_part(current_setting('server_version'), '.', 1), current_setting('listen_addresses'), current_setting('port'), current_setting('max_connections'), current_setting('shared_buffers'), current_setting('jit'), " +
			"current_setting('log_min_messages'), current_setting('data_checksums'), current_setting('temp_file_limit'))", "19 127.0.0.1 " + port + " 100 32MB off fatal on 5GB"},
		"the order of names": {"SELECT concat_ws(' ', datlocprovider, datlocale, pg_encoding_to_char(encoding)) FROM pg_database WHERE datname = 'template0'", "i und UTF8"},
		"wrong lines":        {"SELECT (SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL) + (SELECT count(*) FROM pg_ident_file_mappings WHERE error IS NOT NULL)", "0"},
	} {
		if got := asPostgres(t, spec, tt[0]); got != tt[1] {
			t.Errorf("%s: %s: %q, want %q", spec.Domain, what, got, tt[1])
		}
	}
	if out := output(t, "/usr/bin/ss", "-Hltn", "sport = :"+port); strings.Count(out, "\n") != 1 || !strings.Contains(out, "127.0.0.1:"+port) {
		t.Errorf("%s: it listens at %q", spec.Domain, out)
	}
	unit := postgresUnit(spec)
	for name, want := range map[string]string{"User": spec.User.String(), "OOMPolicy": "continue", "UnitFileState": "enabled", "ActiveState": "active", "Slice": "sp-site-" + spec.User.String() + ".slice", "PrivatePIDs": "yes"} {
		if got := property(t, unit, name); got != want {
			t.Errorf("%s: %s is %q, want %q", spec.Domain, name, got, want)
		}
	}
	state, err := call[api.SiteState](t, api.OpSiteStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil || strings.Contains(strings.ToLower(strings.Join(state.Drift, " ")), "postgres") {
		t.Errorf("the state of %s: %q, %v", spec.Domain, state.Drift, err)
	}
	eventually(t, "the rules are known to have "+spec.Domain.String()+" with its PostgreSQL", func() bool { return networkOf(t, spec).Rules == api.NetworkRulesLoaded })
}

// asked asks the PostgreSQL of a site again and again until the returned function is called, which says how long the slowest
// answer took and what went wrong.
func asked(t *testing.T, spec api.SiteSpec, to, password string) func() (slowest time.Duration, answers int, wrong string) {
	t.Helper()
	cred, command := credential(t, spec.User.String()), inPG(to, password, "SELECT 'in'")
	end, done := make(chan struct{}), make(chan struct{})
	var slowest time.Duration
	answers, wrong := 0, ""
	go func() {
		defer close(done)
		for {
			select {
			case <-end:
				return
			case <-time.After(100 * time.Millisecond):
			}
			began := time.Now()
			if out := strings.TrimSpace(asUser(cred, command)); out != "in" {
				wrong = out
			}
			answers++
			slowest = max(slowest, time.Since(began))
		}
	}()
	return func() (time.Duration, int, string) { close(end); <-done; return slowest, answers, wrong }
}

func TestPostgresInstall(t *testing.T) {
	webServer(t)
	aptGet(t, "update")
	// PHP of a site uses the same library, which comes from Debian first.
	aptGet(t, "install", "-y", "--no-install-recommends", "php8.4-pgsql")
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo extension_loaded("pdo_pgsql") ? "pgsql " . PGSQL_LIBPQ_VERSION : "none"; ?>`)
	page := func() string { t.Helper(); return strings.TrimSpace(get(t, "http://a.test/").body) }
	t.Logf("before, PHP says %q", page())
	files := func() string {
		return output(t, "/usr/bin/find", "/etc/simple-panel", "/etc/systemd/system", "-type", "f", "-printf", "%p %s %u %m\n")
	}
	ofSite, before := files(), output(t, "/usr/bin/dpkg-query", "-W", "-f=${Package}\n")
	if _, err := askPG(t, spec, "early", "early"); err == nil || !strings.Contains(err.Error(), "PostgreSQL is not installed on this server") {
		t.Errorf("without the packages: %v", err)
	}

	installPostgres(t)
	for name := range strings.Lines(output(t, "/usr/bin/dpkg-query", "-W", "-f=${Package}\n")) {
		name = strings.TrimSpace(name)
		if strings.Contains(before, name+"\n") {
			continue
		}
		if fromThere := candidateFrom(t, name, apt.PostgreSQL); fromThere != slices.Contains(apt.PostgreSQLPackages(), name) {
			t.Errorf("%s is from the repository of PostgreSQL: %v", name, fromThere)
		}
	}
	for _, never := range []string{"postgresql", "postgresql-18", "postgresql-19-jit", "pgbouncer"} {
		if candidateFrom(t, never, apt.PostgreSQL) {
			t.Errorf("apt would take %s from there", never)
		}
	}
	// The package of the panel does this after each installation: PHP that runs still has the library from before.
	output(t, "/usr/bin/simple-panel", "hook", "refresh")
	if major, _, _ := strings.Cut(version(t, "libpq5"), "."); !strings.HasPrefix(page(), "pgsql "+major) {
		t.Errorf("PHP says %q, with libpq5 %s", page(), version(t, "libpq5"))
	}
	// Nothing runs, and a site without a database there has nothing of it.
	if out, _ := exec.Command("/usr/bin/pgrep", "-a", "postgres").Output(); len(out) > 0 || files() != ofSite || exists("/var/lib/postgresql/19")() {
		t.Errorf("the packages have brought more than programs: %s\n%s\nbefore:\n%s", out, files(), ofSite)
	}
	installPostgres(t) // once more
}

// Whatever a site does with its PostgreSQL, another one neither sees it nor notices.
func TestPostgresOfTwoSites(t *testing.T) {
	webServer(t)
	stopDailyApt(t)
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	a, b := phpSpec(t, "a.test", "8.5"), phpSpec(t, "b.test", "8.5")
	if data, err := os.ReadFile(postgresState); err == nil { // the server has restarted since
		secrets := strings.Fields(string(data))
		for i, spec := range []api.SiteSpec{a, b} {
			eventually(t, "PostgreSQL answers after the restart of the server", func() bool { return asPostgres(t, spec, "SELECT 1") == "1" })
			wantPostgres(t, spec)
			name := []string{"shopa", "shopb"}[i]
			if out := strings.TrimSpace(php(t, spec, inPG("user="+name+" dbname="+name, secrets[i], "SELECT count(*) FROM kept"))); out != "1" {
				t.Errorf("after the restart, %s says %q", spec.Domain, out)
			}
			if state := output(t, postgresBin+"pg_controldata", postgresData(spec)); !strings.Contains(state, "in production") {
				t.Errorf("after the restart: %s", state)
			}
		}
		checkPostgresLost(t, a)
		return
	}
	aptGet(t, "update")
	aptGet(t, "install", "-y", "--no-install-recommends", "php8.5-pgsql", "nftables")
	key, public := newKey(t, "ola")
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		put(t, spec, "public/shell.php", shell)
		applyKeys(t, spec, public)
	}
	installPostgres(t)
	put(t, a, "reach.sh", "exec 3<>/dev/tcp/127.0.0.1/5432 && echo open\n")
	closed := func(when string, spec api.SiteSpec) {
		t.Helper()
		if got := php(t, spec, "bash /var/www/a.test/reach.sh; exec 3<>/dev/tcp/127.0.0.1/5432 && echo open"); strings.Contains(got, "open") {
			t.Errorf("%s the port is open: %q", when, got)
		}
	}
	closed("without a database", a)

	// Names that are words of SQL or of pg_hba.conf are names like others.
	passwords := map[string]string{}
	for _, name := range []string{"shopa", "all", "replication", "order"} {
		began := time.Now()
		passwords[name] = createPG(t, a, name, name)
		t.Logf("%s was created in %s", name, time.Since(began))
	}
	closed("as long as only another site has a database", b)
	passwords["shopb"] = createPG(t, b, "shopb", "shopb")
	const marker = "canary-of-b"
	if out := php(t, b, inPG("user=shopb dbname=shopb", passwords["shopb"], "CREATE TABLE t (v text); INSERT INTO t VALUES ('"+marker+"')")); out != "" {
		t.Fatalf("the database of b: %s", out)
	}
	wantPostgres(t, a)
	wantPostgres(t, b)
	if db := listed(t, a, "shopa"); db.Size < 1_000_000 || db.Missing || db.Unfinished {
		t.Errorf("the list has %+v", db)
	}

	// An application gets in, with the extension of PHP.
	put(t, a, "public/app.php", `<?php $db = new PDO("pgsql:host=127.0.0.1;dbname=shopa", "shopa", "`+passwords["shopa"]+`");
$db->exec("CREATE TABLE IF NOT EXISTS visits (n int)"); $db->exec("INSERT INTO visits VALUES (1)"); echo "visits ", $db->query("SELECT count(*) FROM visits")->fetchColumn();`)
	if got := get(t, "http://a.test/app.php").body; got != "visits 1" {
		t.Errorf("the application says %q", got)
	}

	own, superuser := "user=shopa dbname=shopa", "user=postgres dbname=postgres host="+postgresData(a)+" port="+postgresPort(t, a)
	const denied = "permission denied"
	bind := func(port string) string {
		return "python3 -c " + quoted("import socket; s = socket.socket(); s.bind(('127.0.0.1', "+port+")); print('ha' + 's it')") + " 2>&1"
	}
	commands := [][2]string{
		{inPG(own, passwords["shopa"], "SELECT current_user || ' in ' || current_database() || ' at ' || current_setting('port')"), "shopa in shopa at " + postgresPort(t, a)},
		{inPG("user=all dbname=all", passwords["all"], "SELECT current_user"), "all"},
		{inPG("user=replication dbname=replication", passwords["replication"], "SELECT current_user"), "replication"},
		{inPG("user=order dbname=order", passwords["order"], "SELECT current_database()"), "order"},
		{inPG("user=all dbname=shopa", passwords["all"], "SELECT 1"), denied},
		// The other site: not by its name, its port, its socket or its files.
		{inPG("user=shopb dbname=shopb", passwords["shopb"], "SELECT 1"), "password authentication failed"},
		{inPG("user=shopb dbname=shopb port="+postgresPort(t, b), passwords["shopb"], "SELECT 1"), "Connection refused"},
		{inPG("user=shopb dbname=shopb host="+serverIP+" port="+postgresPort(t, b), passwords["shopb"], "SELECT 1"), "Connection refused"},
		{inPG("user=shopb dbname=shopb host="+postgresData(b)+" port="+postgresPort(t, b), passwords["shopb"], "SELECT 1"), "Permission denied"},
		{"ls " + postgresData(b) + " 2>&1", "Permission denied"},
		{"cat /etc/simple-panel/postgresql/" + b.User.String() + ".hba 2>&1", "cat: "},
		{inPG(own+" host=::1", passwords["shopa"], "SELECT 1"), "Connection refused"},
		// Nobody is the superuser over the network, and the user of a database is not him either.
		{inPG("user=postgres dbname=postgres", passwords["shopa"], "SELECT 1"), "password authentication failed"},
		{inPG(own, passwords["shopa"], "COPY (SELECT 1) TO PROGRAM 'id'"), denied},
		{inPG(own, passwords["shopa"], "CREATE ROLE x"), denied},
		// Who is the superuser has no more than the site, and not even its programs and files.
		{inPG(superuser, "", "SELECT current_user"), "postgres"},
		{inPG(superuser, "", "CREATE TEMP TABLE c (t text); COPY c FROM PROGRAM 'id; cat /etc/passwd'; SELECT t FROM c"), "ERROR"},
		{inPG(superuser, "", "SELECT pg_ls_dir('"+postgresData(b)+"')"), "Permission denied"},
		{inPG(superuser, "", "SELECT pg_read_file('/etc/shadow')"), "Permission denied"},
		{inPG(superuser, "", "SELECT pg_read_file('/var/www/a.test/public/shell.php')"), "ermission denied"},
		// Only PostgreSQL itself has a port.
		{bind(postgresPort(t, a)), "not permitted"}, {bind(postgresPort(t, b)), "not permitted"}, {bind("5432"), "not permitted"},
		// Everything in its own.
		{inPG(own, passwords["shopa"], "CREATE EXTENSION IF NOT EXISTS citext; CREATE SCHEMA more; CREATE TABLE more.t (a citext); DROP SCHEMA more CASCADE; ALTER DATABASE shopa SET work_mem = '8MB'; SELECT 'everything'"), "everything"},
	}
	var script strings.Builder
	for i, c := range commands {
		fmt.Fprintf(&script, "echo '== %d ='; %s\n", i, c[0])
	}
	script.WriteString("echo '== end ='\n")
	put(t, a, "ask.sh", script.String())
	ola := visitorOf{t, clientIP(2), a, key}
	for where, run := range map[string]func(command string) string{
		"PHP": func(command string) string { return php(t, a, command) },
		"a cron job": func(command string) string {
			applyCron(t, a, cronJobSpec(t, 1, never, command))
			return string(runNow(t, a, 1).Output)
		},
		"SSH": func(command string) string { out, _ := ola.run(command); return out },
		"a program": func(command string) string {
			mustSetPrograms(t, a, []string{"ask 1 " + command + "; sleep 1000"})
			eventually(t, "the program has asked all", func() bool { return strings.Contains(read(t, programLog(a, "ask")), "== end =") })
			if after := property(t, programUnit(a, "ask"), "After"); !strings.Contains(after, postgresUnit(a)) {
				t.Errorf("a program does not wait for PostgreSQL: %s", after)
			}
			return read(t, programLog(a, "ask"))
		},
	} {
		out := run("bash /var/www/a.test/ask.sh")
		for i, c := range commands {
			_, said, ok := strings.Cut(out, fmt.Sprintf("== %d =\n", i))
			if said, _, _ = strings.Cut(said, "== "); !ok || !strings.Contains(said, c[1]) {
				t.Errorf("%s: %s: %q, want %q", where, c[0], said, c[1])
			}
		}
		if strings.Contains(out, marker) || strings.Contains(out, "has it") {
			t.Errorf("%s has more than it should: %s", where, out)
		}
	}
	mustSetPrograms(t, a, nil, "ask")
	if _, err := askPG(t, b, "shopa", "other"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a name that another site has: %v", err)
	}

	checkPostgresThroughSSH(t, ola, b, passwords["shopa"], passwords["shopb"])
	checkPostgresIsHurt(t, a, b, passwords["shopa"], passwords["shopb"])
	checkPostgresUpdate(t, a, b)
	checkPostgresStops(t, a, b, passwords["shopb"])
	checkPostgresOnThePage(t, a, b)

	// A new password ends what is connected with the old one.
	old := passwords["shopb"]
	sleeper := exec.Command(psql, "-X", "-qAt", "-h", "127.0.0.1", "-p", postgresPort(t, b), "-U", "shopb", "-d", "shopb", "-c", "SELECT pg_sleep(600)")
	sleeper.Env = append(os.Environ(), "PGPASSWORD="+old)
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill() })
	eventually(t, "somebody is connected", func() bool {
		return asPostgres(t, b, "SELECT count(*) FROM pg_stat_activity WHERE query LIKE '%pg_sleep(600)' AND pid <> pg_backend_pid()") == "1"
	})
	secret, err := newPassword(t, b, "shopb")
	if err != nil {
		t.Fatal(err)
	}
	if err := sleeper.Wait(); err == nil {
		t.Error("the connection with the old password goes on")
	}
	if got := php(t, b, inPG("user=shopb dbname=shopb", old, "SELECT 1")); !strings.Contains(got, "password authentication failed") {
		t.Errorf("the old password: %q", got)
	}
	if got := strings.TrimSpace(php(t, b, inPG("user=shopb dbname=shopb", secret, "SELECT v FROM t"))); got != marker {
		t.Errorf("the new password: %q", got)
	}

	checkPostgresGoes(t, a, passwords["shopa"])

	// Somebody allows b the port of its own PostgreSQL as well, which is in the rules twice then. They load, and b still gets in.
	mustApply(t, allowing(t, b, postgresPort(t, b)))
	if got := strings.TrimSpace(php(t, b, inPG("user=shopb dbname=shopb", secret, "SELECT 'in'"))); got != "in" || strings.Count(read(t, "/etc/simple-panel/network.nft"), "ports { "+postgresPort(t, b)+" . "+postgresPort(t, b)+" }") != 2 {
		t.Errorf("with its own port as an exception: %q", got)
	}

	// A site that is disabled or changed keeps it, and the server restarts.
	off := b
	off.Enabled = false
	mustApply(t, off)
	if got := asPostgres(t, b, "SELECT 1"); got != "1" {
		t.Errorf("of a disabled site: %q", got)
	}
	mustApply(t, b)
	secretOfA := createPG(t, a, "shopa", "shopa")
	for i, spec := range []api.SiteSpec{a, b} {
		name := []string{"shopa", "shopb"}[i]
		if out := php(t, spec, inPG("user="+name+" dbname="+name, []string{secretOfA, secret}[i], "CREATE TABLE kept (a int); INSERT INTO kept VALUES (1)")); out != "" {
			t.Errorf("%s: %s", spec.Domain, out)
		}
	}
	if err := os.WriteFile(postgresState, []byte(secretOfA+" "+secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rebootFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// checkPostgresThroughSSH looks at what the tab Databases says under "Through SSH": a tunnel leads to the PostgreSQL of this site alone,
// and a session can export and import.
func checkPostgresThroughSSH(t *testing.T, ola visitorOf, b api.SiteSpec, ofA, ofB string) {
	t.Helper()
	through := func(port int, target, to, password string) string {
		t.Helper()
		defer ola.tunnel(port, target)()
		cmd := exec.Command("/usr/sbin/ip", "netns", "exec", outside, psql, "-X", "-qAt", "-c", "SELECT current_user || ' at ' || current_setting('port')", fmt.Sprintf("host=127.0.0.1 port=%d connect_timeout=10 %s", port, to))
		cmd.Env = append(os.Environ(), "PGPASSWORD="+password)
		out, _ := cmd.CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	const own, other = "user=shopa dbname=shopa", "user=shopb dbname=shopb"
	if got := through(5433, "127.0.0.1:5432", own, ofA); got != "shopa at "+postgresPort(t, ola.spec) {
		t.Errorf("the database through a tunnel: %q", got)
	}
	if got := through(5434, "127.0.0.1:5432", other, ofB); !strings.Contains(got, "password authentication failed") {
		t.Errorf("the database of another site through a tunnel: %q", got)
	}
	for i, target := range []string{"127.0.0.1:" + postgresPort(t, b), "127.0.0.1:" + postgresPort(t, ola.spec), serverIP + ":5432", "localhost:5432", "[::1]:5432"} {
		if got := through(5440+i, target, other, ofB); !strings.Contains(got, "server closed the connection unexpectedly") {
			t.Errorf("a tunnel to %s: %q", target, got)
		}
	}
	command := "export PGPASSWORD=" + quoted(ofA) + "; pg_dump --clean --if-exists --no-owner -h 127.0.0.1 -U shopa shopa > dump.sql && " +
		"psql -h 127.0.0.1 -U shopa -qc 'DROP TABLE visits; CREATE TABLE later (n int)' shopa && psql -v ON_ERROR_STOP=1 -h 127.0.0.1 -U shopa shopa < dump.sql >/dev/null && " +
		"psql -h 127.0.0.1 -U shopa -Atc 'SELECT count(*) > 0 FROM visits' shopa; rm dump.sql"
	if out, code := ola.run(command); code != 0 || strings.TrimSpace(out) != "t" {
		t.Errorf("an export and an import in a session: %d %q", code, out)
	}
}

// holder opens connections without ever saying who it is, and keeps them. It says how many it has got.
const holder = `
import socket,sys,time
held=[]
for i in range(300):
    try: c=socket.create_connection(("127.0.0.1",5432),3)
    except OSError: break
    held.append(c)
print("holds %d" % len(held), flush=True)
time.sleep(1000)
`

// greedy wants more memory than the server has.
const greedy = "SET work_mem='1TB'; SET hash_mem_multiplier=1000; SET max_parallel_workers_per_gather=0; " +
	"SELECT count(*) FROM (SELECT i, repeat('x',200)||i t FROM generate_series(1,12000000) i ORDER BY 2 DESC OFFSET 1) q"

// checkPostgresIsHurt has a take everything of its own PostgreSQL, one thing after the other, while b is asked all the time.
func checkPostgresIsHurt(t *testing.T, a, b api.SiteSpec, ofA, ofB string) {
	t.Helper()
	const own = "user=shopa dbname=shopa"
	cred := credential(t, a.User.String())
	in := func(statement string) string { return strings.TrimSpace(asUser(cred, inPG(own, ofA, statement))) }
	// during runs do, while b is asked, and then a has to come back.
	during := func(what string, do func()) {
		t.Helper()
		end := asked(t, b, "user=shopb dbname=shopb", ofB)
		began := time.Now()
		do()
		time.Sleep(2*time.Second - time.Since(began)) // some of it is over before b has answered often enough
		slowest, answers, wrong := end()
		t.Logf("%s: b has answered %d times, the slowest took %s", what, answers, slowest)
		if wrong != "" || answers < 5 || slowest > 5*time.Second {
			t.Errorf("%s: b answers %d times, the slowest took %s, and once it said %q", what, answers, slowest, wrong)
		}
		if !becomes(time.Minute, func() bool { return in("SELECT 'in'") == "in" }) {
			t.Errorf("%s: a does not come back: %s", what, in("SELECT 'in'"))
		}
	}
	during("locks", func() {
		out := in("DO $$ DECLARE i bigint := 0; bad int := 0; BEGIN LOOP i := i+1; BEGIN PERFORM pg_advisory_lock(i); EXCEPTION WHEN OTHERS THEN bad := bad+1; END; EXIT WHEN bad > 200; END LOOP; PERFORM pg_sleep(3); END $$; SELECT 'had them'")
		if !strings.Contains(out, "had them") {
			t.Errorf("a has not taken all locks: %s", out)
		}
	})
	during("connections", func() {
		out := &lockedBuffer{}
		cmd := exec.Command("/usr/bin/python3", "-c", holder)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		within(t, time.Minute, "a holds what it can", func() bool { return strings.Contains(out.String(), "holds ") })
		t.Logf("a %s connections, and then says %q", strings.TrimSpace(out.String()), in("SELECT 1"))
		time.Sleep(2 * time.Second)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	during("a query that wants too much memory", func() {
		if out := in(greedy); !strings.Contains(out, "out of memory") {
			t.Errorf("it says %s", out)
		}
	})
	pid := property(t, postgresUnit(a), "MainPID")
	during("many of them", func() {
		var all sync.WaitGroup
		for range 14 {
			all.Go(func() { asUser(cred, inPG(own, ofA, greedy)) })
		}
		all.Wait()
	})
	events := read(t, "/sys/fs/cgroup"+property(t, postgresUnit(a), "ControlGroup")+"/memory.events")
	t.Logf("PID %s, then %s: %s", pid, property(t, postgresUnit(a), "MainPID"), strings.Join(strings.Fields(events), " "))
	during("its journal", func() {
		began := time.Now()
		script := `import socket,struct,time
m=struct.pack("!I",196608)+b"user\0nobody\0database\0shop\0\0"; e=time.time()+5
while time.time()<e:
    c=socket.create_connection(("127.0.0.1",5432),2); c.sendall(struct.pack("!I",len(m)+4)+m); c.close()`
		asUser(cred, "python3 -c "+quoted(script)+" 2>&1")
		if lines := strings.Count(output(t, "/usr/bin/journalctl", "--quiet", "--no-pager", "--unit", postgresUnit(a), "--since", fmt.Sprintf("@%d", began.Unix())), "\n"); lines > 250 {
			t.Errorf("a site can fill the journal: %d lines", lines)
		}
	})
	// It is killed, and damaged. Nobody waits for it, and it comes back by itself.
	during("a PostgreSQL that is killed again and again", func() {
		for range 3 {
			asUser(cred, "pkill -KILL -u "+a.User.String()+" postgres")
			time.Sleep(1500 * time.Millisecond)
		}
	})
}

// checkPostgresUpdate has a new version of the package come. It restarts nothing, and the refresh one site after the other.
func checkPostgresUpdate(t *testing.T, a, b api.SiteSpec) {
	t.Helper()
	pids := func() [2]string {
		return [2]string{property(t, postgresUnit(a), "MainPID"), property(t, postgresUnit(b), "MainPID")}
	}
	before := pids()
	aptGet(t, "install", "-y", "--reinstall", "postgresql-19")
	if pids() != before {
		t.Errorf("the package has restarted them: %v, then %v", before, pids())
	}
	// A backup of a is at work.
	lock := exec.Command("/usr/bin/flock", "--no-fork", "/run/simple-panel-site-"+a.User.String()+".lock", "/usr/bin/sleep", "1000")
	if err := lock.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Process.Kill() })
	time.Sleep(time.Second)
	out := output(t, "/usr/bin/simple-panel", "hook", "refresh")
	t.Logf("the refresh says: %s", out)
	if now := pids(); now[0] != before[0] || now[1] == before[1] {
		t.Errorf("with a backup of a at work: %v, then %v", before, now)
	}
	_ = lock.Process.Kill()
	_ = lock.Wait()
	output(t, "/usr/bin/simple-panel", "hook", "refresh")
	if now := pids(); now[0] == before[0] {
		t.Errorf("once it has ended: %v, then %v", before, now)
	}
	wantPostgres(t, a)
	wantPostgres(t, b)
}

// checkPostgresStops looks how it ends: in order, and if one process does not react at all, after half a minute.
func checkPostgresStops(t *testing.T, a, b api.SiteSpec, ofB string) {
	t.Helper()
	took := took(func() { output(t, "/usr/bin/systemctl", "stop", postgresUnit(a)) })
	if state := output(t, postgresBin+"pg_controldata", postgresData(a)); !strings.Contains(state, "shut down\n") || took > 5*time.Second {
		t.Errorf("after a stop of %s: %s", took, state)
	}
	if got := php(t, a, "python3 -c "+quoted("import socket; s = socket.socket(); s.bind(('127.0.0.1', "+postgresPort(t, a)+"))")+" 2>&1"); !strings.Contains(got, "not permitted") {
		t.Errorf("while PostgreSQL does not run, its port: %q", got)
	}
	mustApply(t, a) // starts it again
	wantPostgres(t, a)
	go func() { asPostgres(t, a, "SELECT pg_sleep(600)") }()
	query := "SELECT pid FROM pg_stat_activity WHERE query LIKE '%pg_sleep(600)' AND pid <> pg_backend_pid()"
	eventually(t, "the query runs", func() bool { return asPostgres(t, a, query) != "" })
	stuck := 0 // its number outside of the namespace
	for line := range strings.Lines(output(t, "/usr/bin/pgrep", "-a", "-u", a.User.String(), "postgres")) {
		if strings.Contains(line, "SELECT") {
			stuck, _ = strconv.Atoi(strings.Fields(line)[0])
		}
	}
	if stuck == 0 {
		t.Fatal("no process for the query")
	}
	// systemd wakes up what it ends, so this has it stop again at once.
	go func() {
		for syscall.Kill(stuck, syscall.SIGSTOP) == nil {
			time.Sleep(time.Millisecond)
		}
	}()
	time.Sleep(100 * time.Millisecond)
	end := asked(t, b, "user=shopb dbname=shopb", ofB)
	began := time.Now()
	mustApply(t, b) // the lock of the server is free
	other := time.Since(began)
	output(t, "/usr/bin/systemctl", "restart", postgresUnit(a))
	if all := time.Since(began); all > 35*time.Second || other > 15*time.Second {
		t.Errorf("a restart with a process that does not react took %s, and a change of b meanwhile %s", all, other)
	} else {
		t.Logf("a restart with a process that does not react took %s", all)
	}
	if _, _, wrong := end(); wrong != "" {
		t.Errorf("b says %q", wrong)
	}
	eventually(t, "it runs again", func() bool { return asPostgres(t, a, "SELECT 1") == "1" })
}

// checkPostgresOnThePage restarts that of a as the page Server does.
func checkPostgresOnThePage(t *testing.T, a, b api.SiteSpec) {
	t.Helper()
	pid, other := property(t, postgresUnit(a), "MainPID"), property(t, postgresUnit(b), "MainPID")
	if _, err := call[struct{}](t, api.OpServiceRestart, api.ServiceRef{Name: api.ServicePostgreSQL, Site: &a.Domain}); err != nil {
		t.Errorf("restart: %v", err)
	}
	if property(t, postgresUnit(a), "MainPID") == pid || property(t, postgresUnit(b), "MainPID") != other {
		t.Error("the restart is not that of a alone")
	}
	kb, processes := 0, strings.Fields(output(t, "/usr/bin/pgrep", "-u", a.User.String(), "postgres"))
	for _, pid := range processes {
		for line := range strings.Lines(string(readOptional("/proc/" + pid + "/smaps_rollup"))) {
			if size, ok := strings.CutPrefix(line, "Pss:"); ok {
				n, _ := strconv.Atoi(strings.Fields(size)[0])
				kb += n
			}
		}
	}
	// The question before the installation says 20.
	if t.Logf("at rest it takes %d MB in %d processes", kb/1024, len(processes)); kb > 25<<10 || len(processes) > 5 {
		t.Errorf("at rest it takes %d KB in %d processes", kb, len(processes))
	}
	services, err := call[api.ServiceList](t, api.OpServiceList, struct{}{})
	runs := 0
	for _, one := range services.Services {
		if one.Name == api.ServicePostgreSQL && one.State == api.ServiceRuns && !one.Disabled {
			runs++
		}
	}
	if err != nil || runs != 2 {
		t.Errorf("the services: %+v, %v", services, err)
	}
}

// checkPostgresGoes deletes the databases of a, and with the last one all of it, but not as long as somebody has others there.
func checkPostgresGoes(t *testing.T, a api.SiteSpec, password string) {
	t.Helper()
	asPostgres(t, a, "CREATE DATABASE byhand")
	for _, name := range []string{"all", "replication", "order", "shopa"} {
		if err := dropPG(t, a, name); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	}
	if got := asPostgres(t, a, "SELECT string_agg(datname, ' ' ORDER BY datname) FROM pg_database"); got != "byhand postgres template0 template1" {
		t.Errorf("what somebody has made by hand: %q", got)
	}
	createPG(t, a, "shopa", "shopa")
	asPostgres(t, a, "DROP DATABASE byhand")
	if err := dropPG(t, a, "shopa"); err != nil {
		t.Errorf("drop the last one: %v", err)
	}
	mustApply(t, a) // which makes the rules anew: nobody does that by himself here, because there was no setup
	left := output(t, "/usr/bin/find", "/etc/simple-panel", "/etc/systemd/system", "/var/lib/simple-panel/postgresql", "/var/lib/simple-panel/unfinished", "-name", "*"+a.User.String()+"*")
	if strings.Contains(left, "postgresql") || strings.Contains(read(t, "/etc/simple-panel/network.nft"), "postgresql { "+postgresPort(t, a)) {
		t.Errorf("something is left: %s", left)
	}
	if got := php(t, a, inPG("user=shopa dbname=shopa", password, "SELECT 1")); !strings.Contains(got, "Connection refused") {
		t.Errorf("without a database: %q", got)
	}
}

// checkPostgresLost takes the data away. Nobody takes an empty one for them, and all goes on once they are back.
func checkPostgresLost(t *testing.T, a api.SiteSpec) {
	t.Helper()
	output(t, "/usr/bin/systemctl", "stop", postgresUnit(a))
	away := "/root/data-of-a"
	output(t, "/usr/bin/mv", postgresData(a), away)
	output(t, "/usr/bin/systemctl", "start", "--no-block", postgresUnit(a)) // as the start of a server without their disk
	mustApply(t, a)
	state, err := call[api.SiteState](t, api.OpSiteStatus, api.SiteRef{Domain: a.Domain})
	if err != nil || !strings.Contains(strings.Join(state.Drift, " "), "the data of PostgreSQL are missing") || exists(postgresData(a))() {
		t.Errorf("without the data: %q, %v", state.Drift, err)
	}
	if _, err := askPG(t, a, "second", "second"); err == nil || !strings.Contains(err.Error(), "If they are on another disk, mount it") || exists(postgresData(a))() {
		t.Errorf("a new database without the data: %v", err)
	}
	output(t, "/usr/bin/mv", away, postgresData(a))
	within(t, 90*time.Second, "it goes on by itself once they are back", func() bool { return asPostgres(t, a, "SELECT 1") == "1" })
	if _, err := askPG(t, a, "second", "second"); err != nil {
		t.Errorf("with the data: %v", err)
	}
	wantPostgres(t, a)
	if got := asPostgres(t, a, "SELECT count(*) FROM pg_database WHERE datname IN ('shopa', 'second')"); got != "2" {
		t.Errorf("the databases: %q", got)
	}
	if _, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: a.Domain}); err == nil {
		t.Error("a site was deleted although there can be no last backup of its database in PostgreSQL yet")
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
