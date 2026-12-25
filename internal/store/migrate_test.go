package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// openOld makes a database with the first migrations as they are now, as a program
// would have that knew no others, runs the statements in it, and opens it with the
// present program. Databases of development versions that had another 001_init.sql
// are not covered: they cannot be brought up to date.
func openOld(t *testing.T, migrationCount int, statements ...string) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "panel.db")
	makeOld(t, path, migrationCount, statements...)
	return openAt(t, path)
}

// makeOld is openOld without opening the database.
func makeOld(t *testing.T, path string, migrationCount int, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	old := fstest.MapFS{}
	for _, name := range names[:migrationCount] {
		data, err := fs.ReadFile(migrations, name)
		if err != nil {
			t.Fatal(err)
		}
		old[filepath.Base(name)] = &fstest.MapFile{Data: data}
	}
	if err := migrate(t.Context(), db, old); err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// oldSite returns a statement that adds a static site to a database that knows
// only the first migration.
func oldSite(t *testing.T, id int, domain, attention string) string {
	t.Helper()
	spec := string(mustJSON(t, staticSite(t, domain)))
	return fmt.Sprintf(`INSERT INTO sites (id, domain, spec, attention, created_at, updated_at) VALUES (%d, '%s', '%s', '%s', %d, %d);
		INSERT INTO site_names (name, site_id) VALUES ('%[2]s', %[1]d);`, id, domain, spec, attention, 1000, 2000)
}

// Every database begins with this schema. Change it by another migration.
func TestTheFirstMigrationIsFrozen(t *testing.T) {
	data, err := fs.ReadFile(migrations, "migrations/001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != "3d50b9d192b764088765b1ed607c14adfffe928dc6be4c2f05c9d6d066801f26" {
		t.Errorf("001_init.sql was changed (%s): databases that have applied it would never notice", got)
	}
}

func TestSitesOfAnOldDatabaseGetJobs(t *testing.T) {
	s := openOld(t, 1,
		"INSERT INTO users (id, login, password_hash, totp_secret, totp_last_step, created_at) VALUES (1, 'admin', 'x', x'00', 0, 0)",
		"INSERT INTO jobs (id, op, title, payload, actor_id, status, created_at) VALUES (4, 'php.install', 'Install PHP', '{}', 1, 'running', 0), (9, 'php.install', 'Install PHP', '{}', 1, 'succeeded', 0)",
		"INSERT INTO job_log (job_id, at, text) VALUES (9, 0, 'line')",
		"DELETE FROM jobs WHERE id = 9", // its ID must not come back
		oldSite(t, 3, "b.example", ""),
		oldSite(t, 5, "a.example", "nginx does not reload"),
		oldSite(t, 8, "gone.example", ""),
		"DELETE FROM sites WHERE id = 8",
		"INSERT INTO databases (site_id, name, username, created_at) VALUES (3, 'shop', 'shop', 0)",
		"INSERT INTO cron_jobs (site_id, schedule, command, created_at) VALUES (3, '* * * * *', 'true', 0)",
		"INSERT INTO ssh_keys (site_id, public_key, created_at) VALUES (5, 'ssh-ed25519 AAAA', 0)",
	)

	// This is what the panel does first.
	if n, err := s.InterruptRunningJobs(t.Context(), testTime); err != nil || n != 1 {
		t.Fatalf("InterruptRunningJobs = %d, %v, want 1", n, err)
	}
	sites, err := s.Sites(t.Context())
	if err != nil || len(sites) != 2 {
		t.Fatalf("Sites = %v, %v, want 2", sites, err)
	}
	a, b := sites[0], sites[1]
	if a.ID != 5 || a.Status() != SiteAttention || a.Job.Message != "nginx does not reload" || a.Spec.Domain != domain(t, "a.example") {
		t.Errorf("a.example = %+v", a)
	}
	if b.ID != 3 || b.Status() != SiteActive || b.Job.Message != "" {
		t.Errorf("b.example = %+v", b)
	}
	if a.Job.ID != 11 || b.Job.ID != 10 || a.Job.Op != api.OpSiteApply || !a.Job.FinishedAt.Equal(fromMillis(2000)) {
		t.Errorf("jobs of the sites: %+v and %+v", a.Job, b.Job)
	}
	for table, want := range map[string]int{"site_names": 2, "cron_jobs": 1, "ssh_keys": 1, "jobs": 3} {
		if n := s.count(t, table); n != want {
			t.Errorf("%d rows in %s, want %d", n, table, want)
		}
	}

	// The sites can be changed, and new ones get an ID that none ever had.
	if _, err := s.UpdateSite(t.Context(), a.ID, a.Version(), nil, "Apply", 1, testTime); err != nil {
		t.Error(err)
	}
	if site := createSite(t, s, "c.example"); site.ID != 9 {
		t.Errorf("the new site has ID %d, want 9", site.ID)
	}
	if _, err := s.db.Exec("DELETE FROM jobs WHERE id = 10"); err == nil {
		t.Error("the last job of a site can be deleted: foreign keys are off")
	}
	s.mustExec(t, "DELETE FROM sites WHERE id = 3")
	if n := s.count(t, "site_names"); n != 2 { // of a and c
		t.Errorf("%d names are left, want 2: they no longer belong to sites", n)
	}
}

func TestTheListOfDatabasesIsDropped(t *testing.T) {
	s := openOld(t, 2,
		siteWithJob(t, 1, "a.example"),
		"INSERT INTO databases (site_id, name, username, created_at) VALUES (1, 'shop', 'shop', 0)",
	)
	if sites, err := s.Sites(t.Context()); err != nil || len(sites) != 1 {
		t.Errorf("Sites = %v, %v", sites, err)
	}
	if _, err := s.db.Exec("SELECT * FROM databases"); err == nil {
		t.Error("the table is still there")
	}
}

// siteWithJob returns statements that add a static site and its job to a database
// that knows at least the second migration.
func siteWithJob(t *testing.T, id int, domain string) string {
	t.Helper()
	return fmt.Sprintf(`INSERT INTO jobs (id, op, title, payload, status, created_at) VALUES (%d, 'site.apply', 'Create', '{}', 'succeeded', 0);
		INSERT INTO sites (id, domain, spec, last_job_id, created_at, updated_at) VALUES (%[1]d, '%s', '%s', %[1]d, 0, 0);
		INSERT INTO site_names (name, site_id) VALUES ('%[2]s', %[1]d);`, id, domain, mustJSON(t, staticSite(t, domain)))
}

func TestSitesOfAnOldDatabaseCanHaveCronJobs(t *testing.T) {
	s := openOld(t, 3, siteWithJob(t, 1, "a.example"), siteWithJob(t, 2, "b.example"),
		"INSERT INTO cron_jobs (site_id, schedule, command, created_at) VALUES (1, '* * * * *', 'true', 0)")
	for _, id := range []int64{1, 2} {
		list, err := s.CronJobs(t.Context(), id)
		if err != nil || list.Version() != 0 || len(list.Jobs) != int(2-id) {
			t.Errorf("cron jobs of site %d: %+v, %v", id, list, err)
		}
		_, applying, err := s.AddCronJob(t.Context(), id, 0, cronJob(t, "backup"), "Change", 0, testTime)
		if err != nil {
			t.Fatal(err)
		}
		if list, err := s.CronJobs(t.Context(), id); err != nil || list.Version() != applying || len(list.Jobs) != int(3-id) {
			t.Errorf("after a change of site %d: %+v, %v", id, list, err)
		}
	}
	// A job applies the cron jobs of one site only.
	if _, err := s.db.Exec("UPDATE sites SET cron_job_id = (SELECT cron_job_id FROM sites WHERE id = 1) WHERE id = 2"); err == nil {
		t.Error("two sites share a job")
	}
}

// 0.1.2 had six migrations. Its jobs do not overlap, and what waits in the queue stays as it is.
func TestCronJobsOfAnOldDatabaseDoNotOverlap(t *testing.T) {
	const waiting = `{"Site":"a.example","User":"sp_a_example","Jobs":[{"ID":4,"Schedule":"@daily","Command":"backup","Enabled":true}],"Remove":[]}`
	s := openOld(t, 6, siteWithJob(t, 1, "a.example"),
		"INSERT INTO cron_jobs (id, site_id, schedule, command, enabled, created_at) VALUES (4, 1, '@daily', 'backup', 1, 0), (5, 1, '@hourly', 'report', 0, 0)",
		"INSERT INTO jobs (id, op, title, payload, status, created_at) VALUES (9, 'cron.apply', 'Change', '"+waiting+"', 'queued', 0)",
		"UPDATE sites SET cron_job_id = 9 WHERE id = 1")
	list := cronList(t, s, 1)
	if len(list.Jobs) != 2 || list.Version() != 9 || string(list.Apply.Payload) != waiting {
		t.Fatalf("%+v", list)
	}
	for i, want := range []api.CronJob{{ID: 4, Command: "backup", Enabled: true}, {ID: 5, Command: "report"}} {
		if got := list.Jobs[i]; got.ID != want.ID || got.Command != want.Command || got.Enabled != want.Enabled || got.Overlap {
			t.Errorf("%+v, want %+v", got, want)
		}
	}
	job := list.Jobs[0]
	job.Overlap = true
	if _, err := s.UpdateCronJob(t.Context(), 1, 9, job, "Change", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if got := cronList(t, s, 1).Jobs; !got[0].Overlap || got[1].Overlap {
		t.Errorf("after the change: %+v", got)
	}
}

func TestSSHKeysOfAnOldDatabaseGetNames(t *testing.T) {
	insert := func(id, site int, key string) string {
		return fmt.Sprintf("INSERT INTO ssh_keys (id, site_id, public_key, created_at) VALUES (%d, %d, '%s', 1000)", id, site, key)
	}
	one, two := sshKey(t, "", 1).Key.String(), sshKey(t, "", 2).Key.String()
	s := openOld(t, 4, siteWithJob(t, 1, "a.example"), siteWithJob(t, 2, "b.example"),
		insert(1, 1, one+" ola@home of Ola"), insert(3, 1, two), insert(4, 1, one+" the same again"),
		insert(5, 2, one+" "+strings.Repeat("ż", 70)))
	a, b := keyList(t, s, 1), keyList(t, s, 2)
	var got []string
	for _, key := range append(a.Keys, b.Keys...) {
		if err := ident.CheckSSHKeyName(key.Name); err != nil {
			t.Error(err)
		}
		got = append(got, fmt.Sprint(key.ID, " ", key.Name, " ", key.Key, " ", key.AddedAt.UnixMilli()))
	}
	if want := []string{"1 ola@home of Ola " + one + " 1000", "3 Key 3 " + two + " 1000", "5 " + strings.Repeat("ż", 64) + " " + one + " 1000"}; !slices.Equal(got, want) {
		t.Errorf("keys %q, want %q", got, want)
	}

	if _, err := s.AddSSHKey(t.Context(), 1, a.Version(), sshKey(t, "new", 3), "Change", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if keys := keyList(t, s, 1).Keys; len(keys) != 3 || keys[2].ID != 6 {
		t.Errorf("after another one: %+v", keys)
	}
}

func TestAnOldDatabaseWithoutSitesOpens(t *testing.T) {
	s := openOld(t, 1)
	if n, err := s.InterruptRunningJobs(t.Context(), testTime); err != nil || n != 0 {
		t.Errorf("InterruptRunningJobs = %d, %v", n, err)
	}
	createSite(t, s, "a.example")
}

func TestMigrationKeepsForeignKeysOn(t *testing.T) {
	s := openTemp(t)
	s.mustExec(t, "PRAGMA user_version = 0")
	broken := fstest.MapFS{"001_a.sql": {Data: []byte("INSERT INTO site_names (name, site_id) VALUES ('a.example', 7);")}}
	if err := migrate(t.Context(), s.db, broken); err == nil || !strings.Contains(err.Error(), "site_names refers to one of sites") {
		t.Errorf("error = %v, want one about the reference", err)
	}
	if n := s.count(t, "site_names"); n != 0 {
		t.Errorf("%d rows were left behind", n)
	}
	for range maxConns {
		c, err := s.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var on int
		if err := c.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&on); err != nil || on != 1 {
			t.Errorf("foreign_keys = %d, %v", on, err)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
