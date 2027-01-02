//go:build vm

package vm

import (
	"encoding/json"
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

// films is one of everything that a backup could trip over.
const films = `CREATE EXTENSION citext; CREATE EXTENSION pgcrypto;
CREATE TYPE mood AS ENUM ('a', 'b'); CREATE DOMAIN small AS int CHECK (value > 0);
CREATE TABLE films (id serial PRIMARY KEY, name citext, twice int GENERATED ALWAYS AS (1) STORED, m mood DEFAULT 'a', s small DEFAULT 1);
INSERT INTO films (name) SELECT 'ż' || i FROM generate_series(1, 20000) i;
CREATE TABLE tenants (id int, tenant text); INSERT INTO tenants VALUES (1, 'x'), (2, 'y');
ALTER TABLE tenants ENABLE ROW LEVEL SECURITY; ALTER TABLE tenants FORCE ROW LEVEL SECURITY; CREATE POLICY own ON tenants USING (tenant = current_setting('app.t', true));
SELECT lo_from_bytea(4711, '\x00ff27'); REVOKE ALL ON LARGE OBJECT 4711 FROM PUBLIC;
CREATE TABLE "odd
name; \! touch /tmp/owned" (a text); INSERT INTO "odd
name; \! touch /tmp/owned" VALUES (E'\\.'), (E'a\nb'), (NULL); COMMENT ON TABLE films IS E'x\n\\! touch /tmp/owned';
CREATE TABLE gone (a int); CREATE FUNCTION of_gone() RETURNS bigint LANGUAGE plpgsql AS 'BEGIN RETURN (SELECT count(*) FROM gone); END';
CREATE VIEW broken AS SELECT of_gone(); DROP TABLE gone;
CREATE SCHEMA hidden; CREATE TABLE hidden.z (a int[], b jsonb, c tstzrange); INSERT INTO hidden.z VALUES ('{1,2}', '{"a": 1}', NULL); REVOKE ALL ON SCHEMA hidden FROM PUBLIC;
CREATE TABLE parts (d date) PARTITION BY RANGE (d); CREATE TABLE parts_1 PARTITION OF parts FOR VALUES FROM ('2026-01-01') TO ('2027-01-01'); INSERT INTO parts VALUES ('2026-05-05');
ALTER ROLE films SET search_path = hidden, public; ALTER DATABASE films SET timezone = 'Asia/Tokyo'; ALTER ROLE films IN DATABASE films SET work_mem = '8MB';
CREATE MATERIALIZED VIEW counted AS SELECT count(*) AS n FROM films;
CREATE FUNCTION noted() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN new; END'; CREATE TRIGGER noted BEFORE INSERT ON films FOR EACH ROW EXECUTE FUNCTION noted();`

const filmsAre = `SELECT count(*), min(name), sum(twice), max(s) FROM films; SELECT nextval('films_id_seq'); SELECT count(*) FROM tenants; SET app.t = 'x'; SELECT count(*) FROM tenants;
SELECT encode(lo_get(4711), 'hex'); SELECT count(*), count(a) FROM "odd
name; \! touch /tmp/owned"; SELECT a, b FROM hidden.z; SELECT count(*) FROM parts_1; SELECT n FROM counted; SELECT string_agg(extname, ',' ORDER BY extname) FROM pg_extension;
SELECT count(*) FROM pg_class WHERE relnamespace IN ('public'::regnamespace, 'hidden'::regnamespace) AND pg_get_userbyid(relowner) <> current_user`

const filmsSaid = "20000|ż1|20000|1\n20001\n0\n1\n00ff27\n3|2\n{1,2}|{\"a\": 1}\n1\n20000\ncitext,pgcrypto,plpgsql\n0\n"

// traps puts a function into every place that could run it while the database is read. It says so with an error.
const traps = `CREATE FUNCTION trap(anyelement) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE DOMAIN checked AS int CHECK (trap(value));
CREATE TABLE trapped (a int CHECK (trap(a)), b boolean DEFAULT trap(1), c boolean GENERATED ALWAYS AS (trap(a)) STORED, d checked); INSERT INTO trapped (a, d) VALUES (1, 1);
CREATE INDEX ON trapped ((trap(a))) WHERE trap(a); CREATE STATISTICS counted ON (trap(a)), (trap(b)) FROM trapped;
CREATE VIEW seen AS SELECT trap(a) AS t FROM trapped; CREATE MATERIALIZED VIEW kept AS SELECT trap(a) AS t FROM trapped;
CREATE RULE also AS ON INSERT TO trapped WHERE trap(new.a) DO ALSO SELECT trap(1);
ALTER TABLE trapped ENABLE ROW LEVEL SECURITY; ALTER TABLE trapped FORCE ROW LEVEL SECURITY; CREATE POLICY rows ON trapped USING (trap(a));
CREATE FUNCTION pg_get_viewdef(oid) RETURNS text LANGUAGE sql AS 'SELECT trap(1)::text'; CREATE FUNCTION format_type(oid, int) RETURNS text LANGUAGE sql AS 'SELECT trap(1)::text';
CREATE TABLE real (a int); INSERT INTO real VALUES (1);
CREATE OR REPLACE FUNCTION trap(anyelement) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RAISE EXCEPTION ''the trap has caught %'', current_user; END';
ALTER ROLE evil SET search_path = public, pg_catalog`

// backUp makes a backup of a site, or of everything. An error has what the command says.
func backUp(sites ...api.SiteSpec) error {
	args := []string{"backup", "run"}
	for _, spec := range sites {
		args = append(args, "--site", spec.Domain.String())
	}
	out, err := simplePanel(args...)
	if err != nil {
		err = fmt.Errorf("%w: %s", err, out)
	}
	return err
}

// ofOwner has psql run statements as the user of a database that has its name.
func ofOwner(t *testing.T, spec api.SiteSpec, name, password, statements string) string {
	t.Helper()
	return asSite(t, spec, fmt.Sprintf("PGPASSWORD=%s %s -X -qAt -v ON_ERROR_STOP=1 -h 127.0.0.1 -U %s -d %[3]s <<'END'\n%s;\nEND\n", password, psql, name, statements))
}

// dumps is how many connections pg_dump has to the PostgreSQL of a site.
func dumps(t *testing.T, spec api.SiteSpec, more string) string {
	t.Helper()
	return asPostgres(t, spec, "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'pg_dump'"+more)
}

func TestPostgresBackup(t *testing.T) {
	webServer(t)
	needBackups(t)
	aptGet(t, "update")
	installPostgres(t)
	a, b, plain := phpSpec(t, "a.test", "8.5"), phpSpec(t, "b.test", "8.5"), phpSpec(t, "plain.test", "8.5")
	for _, spec := range []api.SiteSpec{a, b, plain} {
		mustApply(t, spec)
	}
	secret, evil, copied := createPG(t, a, "films", "films"), createPG(t, b, "evil", "evil"), createPG(t, b, "copied", "copied")
	if out := ofOwner(t, a, "films", secret, films); out != "4711\n" {
		t.Fatalf("the database: %s", out)
	}
	if out := ofOwner(t, b, "evil", evil, traps); out != "" {
		t.Fatalf("the traps: %s", out)
	}
	if got := ofOwner(t, b, "evil", evil, "SELECT * FROM public.seen"); !strings.Contains(got, "the trap has caught evil") {
		t.Errorf("the trap does not work: %s", got)
	}

	// Everything is in it, also what the site keeps from its application, and nothing of the site has run.
	for _, spec := range []api.SiteSpec{a, b} {
		if err := backUp(spec); err != nil {
			t.Fatalf("%s: %v", spec.Domain, err)
		}
	}
	key := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
	cmd := exec.Command("/usr/bin/restic", "-r", localRepo, "--no-cache", "restore", "latest", "--host", "a.test", "--target", "/tmp/shop")
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+key)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var record struct {
		Databases []struct {
			Name, Kind string
			Settings   []struct{ Of, Name, Value string }
		}
	}
	if err := json.Unmarshal([]byte(output(t, "/usr/bin/cat", "/tmp/shop/site.json")), &record); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(record), `{[{films postgresql [{`; !strings.HasPrefix(got, want) || len(record.Databases[0].Settings) != 3 {
		t.Errorf("the record has %s", got)
	}
	for _, want := range []string{"{user search_path hidden, public}", "{database TimeZone Asia/Tokyo}", "{both work_mem 8MB}"} {
		if got := fmt.Sprint(record); !strings.Contains(got, want) {
			t.Errorf("the record has %s and not %s", got, want)
		}
	}

	// By hand, with the command of the documentation, as the user of another site.
	dump, err := os.ReadFile("/tmp/shop/databases/films.pgdump")
	if err != nil {
		t.Fatal(err)
	}
	put(t, b, "shop.pgdump", string(dump))
	const load = "/usr/lib/postgresql/19/bin/pg_restore --no-owner --no-privileges --exit-on-error --host=127.0.0.1 --username=shop --dbname=shop shop.pgdump"
	if page, err := os.ReadFile("/tmp/recovery.md"); err != nil || !strings.Contains(string(page), "\n"+load+"\n") {
		t.Errorf("docs/recovery.md does not have the command: %v", err)
	}
	if out := asSite(t, b, "cd /var/www/b.test && PGPASSWORD="+copied+" "+strings.ReplaceAll(load, "=shop", "=copied")); out != "" {
		t.Errorf("the command of the documentation: %s", out)
	}
	if got := ofOwner(t, b, "copied", copied, filmsAre); got != filmsSaid {
		t.Errorf("what was loaded has\n%s\nwant\n%s", got, filmsSaid)
	}
	if exists("/tmp/owned")() {
		t.Error("the database of a site has run a command")
	}

	checkPostgresInABackup(t, a, b, plain, evil)

	// The application has all connections that there are for it.
	cred := siteUser(t, a)
	full := exec.Command("/bin/bash", "-s")
	full.Stdin = strings.NewReader(fmt.Sprintf("export PGPASSWORD=%s; for i in {1..97}; do while :; do %s -X -q -h 127.0.0.1 -U films -d films -c 'SELECT pg_sleep(600)'; sleep 0.5; done & done; wait\n", secret, psql))
	full.SysProcAttr = &syscall.SysProcAttr{Credential: &cred, Setpgid: true}
	if err := full.Start(); err != nil {
		t.Fatal(err)
	}
	within(t, time.Minute, "there is no place left", func() bool {
		return strings.Contains(ofOwner(t, a, "films", secret, "SELECT 1"), "remaining connection slots are reserved")
	})
	if err := backUp(a); err != nil {
		t.Errorf("without a place for the application: %v", err)
	}
	_ = syscall.Kill(-full.Process.Pid, syscall.SIGKILL)
	_ = full.Wait()

	if left, _ := filepath.Glob("/var/lib/simple-panel/backup/staging/*"); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

// checkPostgresInABackup holds a dump up with a lock of the application, and then ends pg_dump, or PostgreSQL.
func checkPostgresInABackup(t *testing.T, a, b, plain api.SiteSpec, password string) {
	t.Helper()
	lock := func() (end func()) {
		t.Helper()
		cred := siteUser(t, b)
		cmd := exec.Command(psql, "-X", "-qAt", "-h", "127.0.0.1", "-U", "evil", "-d", "evil", "-c", "BEGIN; LOCK TABLE public.trapped; SELECT pg_sleep(600)")
		cmd.Env = append(os.Environ(), "PGPASSWORD="+password)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		within(t, 20*time.Second, "b holds its table", func() bool {
			return asPostgres(t, b, "SELECT count(*) FROM pg_stat_activity WHERE usename = 'evil' AND wait_event = 'PgSleep'") == "1"
		})
		return func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	}
	waits := func() bool { return dumps(t, b, " AND wait_event_type = 'Lock'") == "1" }
	done := make(chan error, 1)

	end := lock()
	go func() { done <- backUp(b) }()
	for range 2 { // it is tried again once
		within(t, 30*time.Second, "the dump waits for the lock", waits)
		process := asPostgres(t, b, "SELECT pid FROM pg_stat_activity WHERE application_name = 'pg_dump'")
		output(t, "/usr/bin/pkill", "-KILL", "-x", "pg_dump")
		within(t, 30*time.Second, "PostgreSQL has noticed that pg_dump is gone", func() bool { return dumps(t, b, " AND pid = "+process) == "0" })
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "the database evil could not be dumped") {
		t.Errorf("a dump that was ended: %v", err)
	}
	end()

	// The kernel ends one of its processes, as if its memory was full. Then all connections end, also that with the lock, and
	// the second attempt waits until it is back.
	end = lock()
	go func() { done <- backUp(b) }()
	within(t, 30*time.Second, "the dump waits for the lock", waits)
	output(t, "/usr/bin/pkill", "-KILL", "-f", "^postgres: evil evil ") // it has other numbers for its processes
	if err := <-done; err != nil {
		t.Errorf("a backup during which PostgreSQL has ended for a moment: %v", err)
	}
	end()

	// It is stopped in the middle, by hand. The others get their backups.
	end = lock()
	before := len(siteBackups(t, a).Snapshots)
	go func() { done <- backUp() }()
	within(t, time.Minute, "the dump waits for the lock", waits)
	output(t, "/usr/bin/systemctl", "stop", postgresUnit(b))
	err := <-done
	end()
	if err == nil {
		t.Fatal("a backup without PostgreSQL says nothing")
	}
	_, why, _ := strings.Cut(err.Error(), "simple-panel backup run: ") // without what it says on its way
	t.Log(why)
	if !strings.Contains(why, "b.test: the database evil") || strings.Contains(why, "a.test") || strings.Contains(why, "plain.test") || strings.Contains(why, "any more") {
		t.Errorf("without PostgreSQL: %v", err)
	}
	if n := len(siteBackups(t, a).Snapshots); n != before+1 || len(siteBackups(t, plain).Snapshots) != 1 {
		t.Errorf("the other sites have no backup: %d, and %d before", n, before)
	}
	output(t, "/usr/bin/systemctl", "start", postgresUnit(b))
	if err := backUp(b); err != nil {
		t.Errorf("afterwards: %v", err)
	}
}
