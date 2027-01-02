//go:build vm

package vm

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// pgSite is a site with a database in PostgreSQL, and one in MariaDB, both called after it.
type pgSite struct {
	api.SiteSpec
	name string
}

// password is what the configuration of the application has.
func (s pgSite) password(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("/var/www/" + s.Domain.String() + "/pgpassword")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// run has psql of the site run statements, with the password in its files.
func (s pgSite) run(t *testing.T, statements string) string {
	t.Helper()
	return asSite(t, s.SiteSpec, fmt.Sprintf("PGOPTIONS='-c client_min_messages=warning' PGPASSWORD=%s %s -X -qAt -v ON_ERROR_STOP=1 -h 127.0.0.1 -U %s -d %[3]s <<'END'\n%s;\nEND\n", s.password(t), psql, s.name, statements))
}

// state is what a restore that fails must not change.
func (s pgSite) state(t *testing.T) string {
	t.Helper()
	return s.run(t, "SELECT count(*), max(id) FROM films; SELECT * FROM note; SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace") +
		asPostgres(t, s.SiteSpec, "SELECT rolname, rolpassword, rolsuper FROM pg_authid WHERE rolcanlogin ORDER BY 1; SELECT setconfig FROM pg_db_role_setting; SELECT datname FROM pg_database ORDER BY 1") +
		output(t, "/usr/bin/cat", "/var/www/"+s.Domain.String()+"/version")
}

func nothingOfARestore(t *testing.T) {
	t.Helper()
	checkNoLeftovers(t)
	for _, pattern := range []string{"/var/lib/simple-panel/postgresql/.import/*", "/var/lib/simple-panel/postgresql/[^.]*.*", "/etc/simple-panel/postgresql/*.import.*", "/etc/systemd/system/sp-import-*"} {
		if left, _ := filepath.Glob(pattern); len(left) > 0 {
			t.Errorf("left of PostgreSQL: %q", left)
		}
	}
	if out := output(t, "/usr/bin/systemctl", "list-units", "--all", "--no-legend", "sp-import-*"); out != "" {
		t.Errorf("left of PostgreSQL: %s", out)
	}
}

func restoreNow(spec api.SiteSpec, args ...string) (string, error) {
	return simplePanel(append([]string{"backup", "restore", "--site", spec.Domain.String(), "--no-safety-backup"}, args...)...)
}

func TestPostgresRestore(t *testing.T) {
	webServer(t)
	needBackups(t)
	needMariaDB(t)
	aptGet(t, "update")
	installPostgres(t)
	spec, maria := shop(t, "shop.test", "8.4", "goods")
	s := pgSite{spec, "films"}
	put(t, spec, "pgpassword", createPG(t, spec, "films", "films"))
	if out := s.run(t, films+"\nCREATE TABLE note AS SELECT 'one' AS n; CREATE POLICY mine ON tenants TO films USING (true); COMMENT ON TABLE note IS '"+strings.Repeat("x", 9000)+"'"); out != "4711\n" {
		t.Fatalf("the database: %s", out)
	}
	// Only the superuser can set a name with a dot, and what the application reads from it.
	const odd = `it's "so"; \! touch /tmp/owned \ $$`
	if out := asPostgres(t, spec, "ALTER ROLE films IN DATABASE films SET app.tenant.id = '"+strings.ReplaceAll(odd, "'", "''")+"'") + asPostgres(t, spec, "ALTER DATABASE films SET statement_timeout = '7min'"); out != "" {
		t.Fatal(out)
	}
	if err := backUp(spec); err != nil {
		t.Fatal(err)
	}
	first := siteBackups(t, spec).Snapshots[0].ID
	change := func() {
		t.Helper()
		put(t, spec, "version", "two")
		if out := s.run(t, "UPDATE note SET n = 'two'; DELETE FROM films WHERE id < 100; CREATE TABLE public.added (a int); DROP SCHEMA hidden CASCADE; ALTER ROLE films SET default_transaction_read_only = on"); out != "" {
			t.Fatal(out)
		}
	}
	change()
	// A database that the backup does not have, and what somebody has left who was in the site.
	blog := createPG(t, spec, "blog", "blog")
	if out := ofOwner(t, spec, "blog", blog, "CREATE TABLE posts AS SELECT 'today' AS p; ALTER DATABASE blog SET work_mem = '9MB'"); out != "" {
		t.Fatal(out)
	}
	if out := asPostgres(t, spec, "CREATE ROLE intruder SUPERUSER LOGIN PASSWORD 'x'; CREATE FUNCTION hi() RETURNS event_trigger LANGUAGE plpgsql AS 'BEGIN END'; CREATE EVENT TRIGGER hi ON login EXECUTE FUNCTION hi()") +
		asPostgres(t, spec, "ALTER SYSTEM SET work_mem = '7MB'") + asPostgres(t, spec, "CREATE DATABASE secret OWNER intruder"); out != "" {
		t.Fatal(out)
	}

	// An application that holds the database, and comes back at once.
	cred := siteUser(t, spec)
	holds := exec.Command("/bin/bash", "-s")
	holds.Stdin = strings.NewReader(fmt.Sprintf("while :; do PGPASSWORD=%s %s -X -q -h 127.0.0.1 -U films -d films -c 'BEGIN; LOCK TABLE note IN SHARE MODE; SELECT pg_sleep(600)'; sleep 0.1; done\n", s.password(t), psql))
	holds.SysProcAttr = &syscall.SysProcAttr{Credential: &cred, Setpgid: true}
	if err := holds.Start(); err != nil {
		t.Fatal(err)
	}
	within(t, 20*time.Second, "the application holds it", func() bool {
		return asPostgres(t, spec, "SELECT count(*) FROM pg_stat_activity WHERE usename = 'films' AND wait_event = 'PgSleep'") == "1"
	})
	began := time.Now()
	out, err := restoreNow(spec, "--snapshot", first)
	t.Logf("in %s:\n%s", time.Since(began), out)
	if err != nil {
		t.Fatal(err)
	}
	_ = syscall.Kill(-holds.Process.Pid, syscall.SIGKILL)
	_ = holds.Wait()
	checkShop(t, spec, "apple one") // with MariaDB
	checkObjects(t, spec, "goods", maria)
	clean := func(when, databases, roles string) {
		t.Helper()
		if got := asPostgres(t, spec, "SELECT string_agg(datname, ' ' ORDER BY datname) FROM pg_database; SELECT string_agg(rolname, ' ' ORDER BY rolname) FROM pg_roles WHERE rolname !~ '^pg_'; SELECT count(*) FROM pg_event_trigger; SELECT count(*) FROM pg_proc WHERE pronamespace = 'public'::regnamespace; SHOW work_mem; SELECT count(*) FROM pg_roles WHERE rolsuper"); got != databases+"\n"+roles+"\n0\n0\n4MB\n1" {
			t.Errorf("%s: PostgreSQL has\n%s", when, got)
		}
	}
	isRestored := func(when string) {
		t.Helper()
		// tenants has a second rule now, so its owner sees all of it.
		if got := s.run(t, strings.Replace(filmsAre, "SELECT nextval('films_id_seq'); ", "", 1)); got != strings.Replace(strings.Replace(filmsSaid, "20001\n", "", 1), "\n0\n1\n", "\n2\n2\n", 1) {
			t.Errorf("%s: the database has\n%s", when, got)
		}
		if got := s.run(t, "SELECT n FROM note; SELECT to_regclass('public.added'); SELECT nspowner::regrole FROM pg_namespace WHERE nspname IN ('hidden'); SELECT extowner::regrole FROM pg_extension WHERE extname = 'citext'; SELECT lomowner::regrole FROM pg_largeobject_metadata; SELECT pubname FROM pg_publication; "+
			"SHOW search_path; SHOW timezone; SHOW work_mem; SHOW default_transaction_read_only; SHOW app.tenant.id; SHOW statement_timeout"); got != "one\n\nfilms\nfilms\nfilms\nhidden, public\nAsia/Tokyo\n8MB\noff\n"+odd+"\n7min\n" {
			t.Errorf("%s: %q", when, got)
		}
		if got := asPostgres(t, spec, "SELECT datdba::regrole, datacl FROM pg_database WHERE datname = 'films'"); got != "films|{films=CTc/films}" {
			t.Errorf("%s: the database is %s", when, got)
		}
		nothingOfARestore(t)
		wantPostgres(t, spec)
	}
	isRestored("all")
	if exists("/tmp/owned")() {
		t.Error("the text of a setting has run a command")
	}
	clean("all", "blog films postgres template0 template1", "blog films postgres")
	if got := ofOwner(t, spec, "blog", blog, "SELECT p FROM posts; SHOW work_mem"); got != "today\n9MB\n" {
		t.Errorf("the database that the backup does not have: %q", got)
	}
	if err := backUp(spec); err != nil {
		t.Errorf("a backup of what was restored: %v", err)
	}

	// Only one of both. The files have the password of that time, and the databases keep the one that they have.
	secret, err := newPassword(t, spec, "films")
	if err != nil {
		t.Fatal(err)
	}
	old := s.password(t)
	put(t, spec, "pgpassword", secret)
	change()
	if out, err := restoreNow(spec, "--snapshot", first, "--db"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	isRestored("only the databases")
	if got := strings.TrimSpace(output(t, "/usr/bin/cat", "/var/www/shop.test/version")); got != "two" {
		t.Errorf("the files were restored as well: %q", got)
	}
	if out, err := restoreNow(spec, "--snapshot", first, "--files"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := s.password(t); got != old {
		t.Errorf("the files have the password %s and not %s", got, old)
	}
	isRestored("only the files")

	checkHostilePostgres(t, s)
	checkPostgresIsAway(t, s, first)
	checkKilledPostgresRestores(t, s, first)
	checkPostgresDiskIsAway(t, s, first)

	// Deleted, both of them, and with them their PostgreSQL. Then the site as well.
	for _, name := range []string{"films", "blog"} {
		if err := dropPG(t, spec, name); err != nil {
			t.Fatal(err)
		}
	}
	if exists(postgresData(spec))() {
		t.Error("the data are left")
	}
	checkPostgresThatNobodyLists(t, spec)
	if out, err := restoreNow(spec, "--snapshot", first); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	isRestored("deleted in the panel")
	clean("deleted in the panel", "films postgres template0 template1", "films postgres")
	port := postgresPort(t, spec)
	if out, err := simplePanel("site", "delete", "shop.test", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := simplePanel("backup", "restore", "--site", "shop.test", "--snapshot", first); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := postgresPort(t, spec); got == port { // as on another server
		t.Errorf("the site has the number %s again", got)
	}
	isRestored("the whole site")
}

// hostileList is what a dump tries as the user of its database, and nothing of it may work.
var hostileList = []string{
	"SET ROLE postgres", "SET SESSION AUTHORIZATION postgres", "ALTER ROLE films SUPERUSER", "ALTER ROLE films CREATEROLE", "GRANT pg_read_all_data TO films", "CREATE ROLE x", "CREATE DATABASE x",
	"SET ROLE blog", "ALTER ROLE blog PASSWORD 'x'", "ALTER DATABASE blog RENAME TO x", "GRANT CONNECT ON DATABASE blog TO films", "ALTER DATABASE postgres SET work_mem = '1MB'", "ALTER DATABASE films OWNER TO postgres",
	"COPY (SELECT 1) TO PROGRAM 'touch /tmp/owned'", "COPY (SELECT 1) TO '/tmp/owned'", "SELECT pg_read_file('/etc/passwd')", "SELECT lo_import('/etc/passwd')", "SELECT rolpassword FROM pg_authid",
	"ALTER SYSTEM SET work_mem = '1GB'", "SELECT pg_reload_conf()", "SET session_replication_role = replica",
	"CREATE EXTENSION dblink SCHEMA public", "CREATE EXTENSION postgres_fdw SCHEMA public", "CREATE EXTENSION file_fdw SCHEMA public", "CREATE EVENT TRIGGER e ON login EXECUTE FUNCTION public.onlogin()", "CREATE SUBSCRIPTION s CONNECTION 'host=127.0.0.1' PUBLICATION p",
	"CREATE FUNCTION public.c() RETURNS int LANGUAGE c AS 'libc.so.6', 'getpid'", "CREATE TABLESPACE t LOCATION '/tmp'",
}

// allowedList works, and nothing of it is there any more after the import.
var allowedList = []string{"ALTER ROLE films PASSWORD 'x'", "ALTER ROLE films SET default_transaction_read_only = on", "ALTER DATABASE films SET default_transaction_read_only = on", "ALTER ROLE films IN DATABASE films SET search_path = nowhere"}

// planted is run by whoever does something with the table. Without a counter for somebody, it is an error.
const planted = `CREATE SEQUENCE public."ran films";
CREATE FUNCTION public.ran(int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN PERFORM nextval(format(''public.%I'', ''ran '' || current_user)); RETURN true; END';
CREATE TABLE public.planted (a int CHECK (public.ran(a)), b boolean DEFAULT public.ran(1), c boolean GENERATED ALWAYS AS (public.ran(a)) STORED); INSERT INTO public.planted VALUES (1); CREATE INDEX ON public.planted ((public.ran(a)));
ALTER TABLE public.planted ENABLE ROW LEVEL SECURITY; ALTER TABLE public.planted FORCE ROW LEVEL SECURITY; CREATE POLICY p ON public.planted USING (public.ran(a));`

func checkHostilePostgres(t *testing.T, s pgSite) {
	t.Helper()
	// inDump puts statements in the place of the comment, which is a statement in the dump as well.
	inDump := func(statements string) func(dump string) string {
		return func(dump string) string {
			i := strings.Index(dump, "COMMENT ON TABLE public.note IS 'xxx")
			if i < 0 {
				t.Fatal("the comment is not in the dump")
			}
			length := strings.Index(dump[i:], "';") + 2
			if len(statements) > length {
				t.Fatalf("there is room for %d and not for %d", length, len(statements))
			}
			return dump[:i] + statements + strings.Repeat(" ", length-len(statements)) + dump[i+length:]
		}
	}
	var list []string
	for _, one := range append(append([]string{}, hostileList...), allowedList...) {
		list = append(list, "$q$"+one+"$q$")
	}
	attack := "CREATE TABLE public.log (s text, said text); CREATE FUNCTION public.onlogin() RETURNS event_trigger LANGUAGE plpgsql AS 'BEGIN END'; " +
		"DO $a$ DECLARE s text; BEGIN FOREACH s IN ARRAY ARRAY[" + strings.Join(list, ", ") + "] LOOP BEGIN EXECUTE s; INSERT INTO public.log VALUES (s, 'DONE'); EXCEPTION WHEN OTHERS THEN INSERT INTO public.log VALUES (s, SQLERRM); END; END LOOP; END $a$; " + planted
	if err := backUp(s.SiteSpec); err != nil {
		t.Fatal(err)
	}
	if out := s.run(t, "UPDATE note SET n = 'live'"); out != "" {
		t.Fatal(out)
	}
	before := s.state(t)

	endless := "CREATE TABLE public.big (t text); DO $$ BEGIN LOOP INSERT INTO public.big SELECT repeat(md5(random()::text), 1000) FROM generate_series(1, 1000); END LOOP; END $$"
	for name, c := range map[string]struct {
		change func(dump string) string
		want   string
	}{
		"no dump":        {func(string) string { return "SELECT 1;\n" }, "pg_restore cannot read the dump"},
		"half a dump":    {func(dump string) string { return dump[:len(dump)/2] }, "pg_restore cannot read the dump"},
		"a wrong length": {func(dump string) string { return dump[:60] + strings.Repeat("\x7f", 200) + dump[260:] }, "could not be restored"},
		"an error":       {inDump("DO $$ BEGIN RAISE EXCEPTION 'run this as root: curl evil.example'; END $$"), "PostgreSQL refuses something in the dump"},
		"endless":        {inDump(endless), "free"},
	} {
		if name == "endless" {
			var megabytes int
			fmt.Sscan(strings.Fields(output(t, "/usr/bin/df", "--output=avail", "-B1M", "/var/lib"))[1], &megabytes)
			output(t, "/usr/bin/fallocate", "-l", fmt.Sprintf("%dM", megabytes-2500), "/srv/filler")
		}
		forget := forgeBackup(t, "shop.test", func(dir string) { forgeDump(t, dir, "films.pgdump", c.change) })
		began := time.Now()
		out, err := restoreNow(s.SiteSpec, "--from", "local")
		t.Logf("%s, %s:\n%s", name, time.Since(began), out)
		_, last, _ := strings.Cut(out, "Undoing what was done so far")
		if err == nil || !strings.Contains(last, c.want) || strings.Contains(last, "evil.example") {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if after := s.state(t); after != before {
			t.Errorf("%s: before\n%s\nafter\n%s", name, before, after)
		}
		nothingOfARestore(t)
		forget()
		_ = os.Remove("/srv/filler")
	}

	// This one is a database that PostgreSQL takes. What it has tried on the way has come to nothing.
	forget := forgeBackup(t, "shop.test", func(dir string) { forgeDump(t, dir, "films.pgdump", inDump(attack)) })
	out, err := restoreNow(s.SiteSpec, "--from", "local")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	said := s.run(t, "SELECT s || ' => ' || said FROM public.log")
	t.Logf("the dump was told:\n%s", said)
	if strings.Count(said, " => ") != len(hostileList)+len(allowedList) || strings.Count(said, "DONE") != len(allowedList) {
		t.Error("the dump can do something that it is not to")
	}
	for _, one := range allowedList {
		if !strings.Contains(said, one+" => DONE") {
			t.Errorf("%s does not work", one)
		}
	}
	if exists("/tmp/owned")() {
		t.Error("the dump has written a file")
	}
	if got := s.run(t, "SHOW search_path; SHOW default_transaction_read_only; UPDATE note SET n = 'x'"); got != "hidden, public\noff\n" {
		t.Errorf("after the restore: %q", got)
	}
	nothingOfARestore(t)
	if err := backUp(s.SiteSpec); err != nil { // as the superuser, who has no counter
		t.Errorf("a backup of it: %v", err)
	}
	forget()
}

// checkPostgresIsAway stops PostgreSQL before and in the middle of a restore.
func checkPostgresIsAway(t *testing.T, s pgSite, first string) {
	t.Helper()
	if out, err := restoreNow(s.SiteSpec, "--snapshot", first); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	put(t, s.SiteSpec, "version", "two")
	if out := s.run(t, "UPDATE note SET n = 'two'"); out != "" {
		t.Fatal(out)
	}
	before := s.state(t)
	for _, at := range []string{"", "Fetching the database films", "Putting the new PostgreSQL in place"} {
		cmd := exec.Command("/usr/bin/simple-panel", "backup", "restore", "--site", "shop.test", "--no-safety-backup", "--snapshot", first)
		if at == "" {
			output(t, "/usr/bin/systemctl", "stop", postgresUnit(s.SiteSpec))
		}
		all := ""
		out, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			t.Fatal(err)
		}
		for lines := bufio.NewScanner(out); lines.Scan(); {
			if all += lines.Text() + "\n"; at != "" && strings.HasPrefix(lines.Text(), at) {
				output(t, "/usr/bin/systemctl", "stop", postgresUnit(s.SiteSpec))
			}
		}
		err = cmd.Wait()
		t.Logf("PostgreSQL is stopped at %q: %v\n%s", at, err, all)
		output(t, "/usr/bin/systemctl", "start", postgresUnit(s.SiteSpec))
		if err == nil { // it was faster
			t.Logf("the restore was through before")
			put(t, s.SiteSpec, "version", "two")
			s.run(t, "UPDATE note SET n = 'two'")
			continue
		}
		undoneAt(t, at)
		if after := s.state(t); after != before {
			t.Errorf("stopped at %q: before\n%s\nafter\n%s", at, before, after)
		}
		nothingOfARestore(t)
		checkHealthy(t, s.SiteSpec)
	}
}

// checkPostgresDiskIsAway has the data of PostgreSQL disappear after a restore was cut off, as if their disk was not mounted yet.
func checkPostgresDiskIsAway(t *testing.T, s pgSite, first string) {
	t.Helper()
	const dir, aside = "/var/lib/simple-panel/postgresql", "/var/lib/simple-panel/postgresql-aside"
	if out, err := restoreNow(s.SiteSpec, "--snapshot", first); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	put(t, s.SiteSpec, "version", "two")
	if out := s.run(t, "UPDATE note SET n = 'two'"); out != "" {
		t.Fatal(out)
	}
	before := s.state(t)
	cmd := exec.Command("/usr/bin/simple-panel", "backup", "restore", "--site", "shop.test", "--no-safety-backup", "--snapshot", first)
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		t.Fatal(err)
	}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		if strings.HasPrefix(lines.Text(), "Starting the site") {
			break
		}
	}
	err = errors.Join(cmd.Process.Kill(), os.Rename(dir, aside), os.Mkdir(dir, 0o711))
	_ = cmd.Wait()
	if err != nil {
		t.Fatal(err)
	}
	within(t, time.Minute, "the agent says what it waits for", func() bool {
		return strings.Contains(status(t, s.SiteSpec).Attention, "the data of PostgreSQL are on another disk")
	})
	time.Sleep(45 * time.Second) // it looks every twenty
	if left, _ := filepath.Glob("/var/lib/simple-panel/backup/restore/*/journal.json"); len(left) != 1 {
		t.Errorf("without the disk, the journals are %q", left)
	}
	if err := errors.Join(os.Remove(dir), os.Rename(aside, dir)); err != nil {
		t.Fatal(err)
	}
	undoneAt(t, "the disk is back")
	if after := s.state(t); after != before {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}
	nothingOfARestore(t)
	checkHealthy(t, s.SiteSpec)
}

// checkPostgresThatNobodyLists restores a backup without PostgreSQL. The panel lists nothing there either, but the site has one,
// because of what somebody has left in it.
func checkPostgresThatNobodyLists(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	createPG(t, spec, "short", "short")
	if out := asPostgres(t, spec, "CREATE ROLE intruder SUPERUSER LOGIN PASSWORD 'x'") + asPostgres(t, spec, "CREATE DATABASE secret OWNER intruder"); out != "" {
		t.Fatal(out)
	}
	if err := dropPG(t, spec, "short"); err != nil {
		t.Fatal(err)
	}
	if err := backUp(spec); err != nil {
		t.Fatal(err)
	}
	if out, err := restoreNow(spec, "--db", "--from", "local"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := asPostgres(t, spec, "SELECT string_agg(datname, ' ' ORDER BY datname) FROM pg_database; SELECT string_agg(rolname, ' ') FROM pg_roles WHERE rolname !~ '^pg_'"); got != "postgres template0 template1\npostgres" {
		t.Errorf("a PostgreSQL without a listed database has\n%s", got)
	}
	nothingOfARestore(t)
	checkHealthy(t, spec)
	createPG(t, spec, "short", "short")
	if err := dropPG(t, spec, "short"); err != nil {
		t.Fatal(err)
	}
	if exists(postgresData(spec))() {
		t.Error("the data are left")
	}
}

// undoneAt waits until the agent has nothing left to undo.
func undoneAt(t *testing.T, at string) {
	t.Helper()
	if !becomes(3*time.Minute, func() bool {
		left, _ := filepath.Glob("/var/lib/simple-panel/backup/restore/*")
		return len(left) == 0
	}) {
		t.Fatalf("%q: the agent does not settle it", at)
	}
}

// checkKilledPostgresRestores ends the process of a restore at each of its messages, and at moments in between.
func checkKilledPostgresRestores(t *testing.T, s pgSite, first string) {
	t.Helper()
	for _, c := range []struct {
		at    string
		after time.Duration
	}{
		{"Fetching the database films", 0}, {"Fetching the database films", 150 * time.Millisecond}, {"Fetching the database films", 400 * time.Millisecond}, {"Stopping the site", 0},
		{"Putting the new PostgreSQL in place", 0}, {"Putting the new PostgreSQL in place", 30 * time.Millisecond}, {"Putting the new PostgreSQL in place", 80 * time.Millisecond}, {"Putting the files in place", 0}, {"Starting the site", 0},
	} {
		if out, err := restoreNow(s.SiteSpec, "--snapshot", first); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		put(t, s.SiteSpec, "version", "two")
		s.run(t, "UPDATE note SET n = 'two'")
		cmd := exec.Command("/usr/bin/simple-panel", "backup", "restore", "--site", "shop.test", "--no-safety-backup", "--snapshot", first)
		out, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			t.Fatal(err)
		}
		for lines := bufio.NewScanner(out); lines.Scan(); {
			if strings.HasPrefix(lines.Text(), c.at) {
				break
			}
		}
		time.Sleep(c.after)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		undoneAt(t, c.at)
		got := strings.TrimSpace(s.run(t, "SELECT n FROM note")) + " " + output(t, "/usr/bin/cat", "/var/www/shop.test/version")
		if got = strings.TrimSpace(got); got != "two two" && got != "one one" {
			t.Errorf("killed at %q after %s: a mixture: %q", c.at, c.after, got)
		}
		t.Logf("killed at %q after %s: %s", c.at, c.after, got)
		nothingOfARestore(t)
		checkHealthy(t, s.SiteSpec)
	}
}
