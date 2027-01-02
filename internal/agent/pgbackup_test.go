package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

func init() { postgresBack, postgresAgain = 300*time.Millisecond, 20*time.Millisecond }

// pgBackups is a server with backups and two sites: a.test has the database "films" in PostgreSQL and "shop" in MariaDB,
// and b.test has "other" in its own PostgreSQL. It returns what those of a.test and b.test have.
func pgBackups(t *testing.T) (s *server, r *fakeRestic, a, b *pgServer) {
	t.Helper()
	s = postgresServerOf(t)
	r = giveBackups(t, s, newMariaServer())
	s.write("/var/www/a.test/public/index.html", "one")
	s.apply(staticSite(t, "b.test"))
	s.createDB(t, "a.test", "shop", "shop")
	s.mustCreatePG("a.test", "films", "editor")
	s.mustCreatePG("b.test", "other", "other")
	a, b = s.postgres.server(phpSite(t, "a.test").User.String()), s.postgres.server(staticSite(t, "b.test").User.String())
	a.databases["films"].content = strings.Repeat("all of films", 100)
	b.databases["other"].content = "all of other"
	s.reset()
	return s, r, a, b
}

// newest returns the last backup of a site on the server.
func (f *fakeRestic) newest(t *testing.T, host string) (*fakeSnapshot, siteRecord) {
	t.Helper()
	var record siteRecord
	snapshots := f.repos[localAddress].snapshots
	for i := range slices.Backward(snapshots) {
		if snapshots[i].host == host {
			if err := json.Unmarshal([]byte(snapshots[i].files[sandboxRecord]), &record); err != nil {
				t.Fatal(err)
			}
			return &snapshots[i], record
		}
	}
	return nil, record
}

// inRecord returns a database of a backup.
func (r *siteRecord) inRecord(name string) databaseRecord {
	if i := slices.IndexFunc(r.Databases, func(db databaseRecord) bool { return db.Name.String() == name }); i >= 0 {
		return r.Databases[i]
	}
	return databaseRecord{}
}

func TestABackupOfADatabaseInPostgres(t *testing.T) {
	s, r, p, _ := pgBackups(t)
	p.roles["editor"].settings = []postgresSetting{{settingOfUser, "search_path", "app, public"}}
	p.databases["films"].settings = []postgresSetting{{settingOfDatabase, "TimeZone", "Europe/Warsaw"}, {settingOfBoth, "app.key", "a=b\nc|'d"}}
	s.backUp(t)
	snap, record := r.newest(t, "a.test")
	if snap == nil || snap.files["/databases/films.pgdump"] != "PGDMP"+p.databases["films"].content || snap.files["/databases/shop.sql"] == "" || len(snap.files) != 4 || len(record.Databases) != 2 {
		t.Fatalf("the backup has %+v, %+v", snap, record.Databases)
	}
	db := record.inRecord("films")
	if db.Kind != api.PostgreSQL || db.User.String() != "editor" || db.Hash != p.roles["editor"].password || db.Size != int64(len(snap.files["/databases/films.pgdump"])) || db.SHA256 == "" ||
		!slices.Equal(db.Settings, append(slices.Clone(p.roles["editor"].settings), p.databases["films"].settings...)) || !db.isWhole() {
		t.Errorf("the record has %+v", db)
	}
	if left, err := os.ReadDir(s.at(stagingDir)); err != nil || len(left) > 0 {
		t.Errorf("left: %v, %v", left, err)
	}
	for _, c := range s.Calls() {
		if text := c.Path + strings.Join(c.Args, " ") + strings.Join(c.Env, " ") + c.Stdin; strings.Contains(text, p.roles["editor"].password) || strings.Contains(text, "a=b") {
			t.Errorf("a secret is in %s", text)
		}
	}
	// A password that no backup can keep, and none at all.
	for _, password := range []string{"md5" + strings.Repeat("0", 32), ""} {
		p.roles["editor"].password = password
		s.backUp(t)
		_, record = r.newest(t, "a.test")
		if got := record.inRecord("films").Hash; !scramHash.MatchString(got) {
			t.Errorf("with the password %q the backup has %q", password, got)
		}
		if now, err := s.describePostgres(t.Context(), domain(t, "a.test"), db.Name, db.User); err != nil || !now.strange {
			t.Errorf("with the password %q: %+v, %v", password, now, err)
		}
	}
	// What nobody could restore is no backup.
	p.roles["editor"].password = db.Hash
	p.databases["films"].settings = []postgresSetting{{settingOfUser, "a; DROP TABLE x", "y"}}
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "the database films: somebody has made the setting \"a; DROP TABLE x\" for it or its user, which a backup cannot keep") {
		t.Errorf("with a setting that there cannot be: %v", err)
	}
	p.databases["films"].settings = []postgresSetting{{settingOfUser, "app.tenant.id", "7"}}
	s.backUp(t)
	if _, record = r.newest(t, "a.test"); !slices.Equal(record.inRecord("films").Settings[1:], p.databases["films"].settings) {
		t.Errorf("a setting with two dots: %+v", record.inRecord("films").Settings)
	}
}

// Only the site whose PostgreSQL has trouble goes without a backup, and that says why.
func TestABackupWithoutPostgresSaysSo(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(s *server, p *pgServer)
		want   string
	}{
		"it does not run": {func(s *server, _ *pgServer) { delete(s.running, postgresUnit(phpSite(s.t, "a.test").User.String())) }, "the databases in PostgreSQL could not be dumped: PostgreSQL does not answer"},
		"it ends": {func(_ *server, p *pgServer) {
			p.dumping = func(string) error { return errors.New("server closed the connection unexpectedly") }
		}, "server closed the connection unexpectedly"},
		"it has no memory": {func(_ *server, p *pgServer) { p.dumping = func(string) error { return errors.New("out of memory") } }, "out of memory"},
		"it says nothing":  {func(_ *server, p *pgServer) { p.empty = true }, "the dump is not complete"},
		"it refuses":       {func(_ *server, p *pgServer) { p.before = func(string) error { return errors.New("no") } }, "PostgreSQL refuses a statement: 57P01"},
		"it has too many tables": {func(_ *server, p *pgServer) {
			p.dumping = func(string) error {
				return errors.New("query failed: ERROR:  out of shared memory\n" + strings.Repeat("a table, ", 1000))
			}
		}, "max_locks_per_transaction = 256 into /etc/simple-panel/postgresql/own.conf"},
	} {
		t.Run(name, func(t *testing.T) {
			s, r, p, _ := pgBackups(t)
			c.breaks(s, p)
			err := s.RunBackups(t.Context(), quiet)
			if err == nil || !strings.Contains(err.Error(), "a.test: the database") || strings.Contains(err.Error(), "b.test") || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "any more") {
				t.Errorf("%v\nwant %q", err, c.want)
			}
			if got := hosts(r.repos[localAddress]); !slices.Equal(got, []string{"b.test", panelHost}) {
				t.Errorf("backups of %q", got)
			}
			if site := s.backups(t, "a.test").Places[0].Site; site == nil || !strings.Contains(site.Error, c.want) {
				t.Errorf("the page says %+v", site)
			}
			if left, err := os.ReadDir(s.at(stagingDir)); err != nil || len(left) > 0 {
				t.Errorf("left: %v, %v", left, err)
			}
		})
	}
}

// If its memory is full, the kernel ends one of its processes, and it is back after a moment. A table can change as well.
func TestADumpOfPostgresIsTriedAgain(t *testing.T) {
	s, r, p, _ := pgBackups(t)
	unit := postgresUnit(phpSite(t, "a.test").User.String())
	p.dumping = func(string) error {
		p.dumping = nil
		delete(s.running, unit)
		return errors.New("server closed the connection unexpectedly")
	}
	asked := 0
	s.before = func(line string) {
		if !s.running[unit] && strings.Contains(line, "/bin/psql") {
			if asked++; asked == 3 {
				s.running[unit] = true
			}
		}
	}
	s.backUp(t)
	if snap, _ := r.newest(t, "a.test"); snap == nil || snap.files["/databases/films.pgdump"] != "PGDMP"+p.databases["films"].content {
		t.Errorf("the backup has %+v", snap)
	}

	// Deleted in the middle, it is not in the backup, and nobody is told that it is lost.
	s.before = nil
	s.mustCreatePG("a.test", "blog", "blog")
	p.dumping = func(name string) error {
		if name != "films" {
			return nil
		}
		p.dumping = nil
		_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "films"), quiet)
		return errors.Join(err, errors.New("terminating connection"))
	}
	s.backUp(t)
	if snap, record := r.newest(t, "a.test"); len(record.Databases) != 2 || record.inRecord("blog").Hash == "" || snap.files["/databases/films.pgdump"] != "" {
		t.Errorf("after a deletion meanwhile: %+v", record.Databases)
	}
}

// An application can hold a lock on a table for as long as it likes. Nobody else waits for that.
func TestADumpThatWaitsForALockOfTheSite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, _, p := pgBackups(t)
		s.hang = func(line string) bool {
			return strings.Contains(line, pgDump) && strings.HasSuffix(line, "--dbname=films")
		}
		began := time.Now()
		err := s.RunBackups(t.Context(), quiet)
		if err == nil || !strings.Contains(err.Error(), "a.test: the database films could not be dumped: nothing came for 10m0s; does the site hold a lock on a table?") || strings.Contains(err.Error(), "b.test") {
			t.Errorf("%v", err)
		}
		// Two attempts, and the time of each can begin anew with what came at its start.
		if took := time.Since(began); took < 2*stallLimit || took > 4*stallLimit+time.Minute {
			t.Errorf("it took %s", took)
		}
		if snap, _ := r.newest(t, "b.test"); snap == nil || snap.files["/databases/other.pgdump"] != "PGDMP"+p.databases["other"].content || count(r.repos[localAddress], "a.test") != 0 {
			t.Errorf("backups of %q", hosts(r.repos[localAddress]))
		}
	})
}

func TestADatabaseThatPostgresHasLost(t *testing.T) {
	s, r, p, _ := pgBackups(t)
	delete(p.databases, "films")
	const lost = "PostgreSQL does not have the database films any more"
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err == nil || !strings.Contains(err.Error(), lost) || strings.Contains(err.Error(), "MariaDB") {
		t.Errorf("%v", err)
	}
	if snap, record := r.newest(t, "a.test"); snap == nil || len(record.Databases) != 1 || !slices.Contains(snap.tags, lackingTag) {
		t.Errorf("the backup has %+v", record.Databases)
	}
	both := incomplete(lostDatabases{api.PostgreSQL: {"films"}, api.MariaDB: {"shop", "blog"}}, 0)
	if both == nil || !strings.HasSuffix(both.Error(), ": MariaDB does not have the database shop, blog any more, and "+lost) {
		t.Errorf("%v", both)
	}
}

// Whoever restarts or updates MariaDB does not wait for a backup of PostgreSQL alone, and the other way round.
func TestABackupOfPostgresLeavesMariaDBAlone(t *testing.T) {
	s, _, a, p := pgBackups(t)
	p.dumping = func(string) error {
		release, err := s.acquireWithin(t.Context(), databaseLock, lockPoll)
		if err != nil {
			t.Errorf("nobody can restart MariaDB: %v", err)
			return nil
		}
		release()
		return nil
	}
	a.dumping = p.dumping // this site has one in MariaDB as well, which is dumped first
	dump := s.mariadbDump
	s.mariadbDump = func(args []string) (string, error) {
		if release, err := s.acquireWithin(t.Context(), databaseLock, lockPoll); err == nil {
			release()
			t.Error("somebody can restart MariaDB while it is dumped")
		}
		return dump(args)
	}
	s.mustDo(errors.Join(s.RunBackup(t.Context(), domain(t, "b.test"), "", quiet), s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet)))
	delete(p.databases, "other") // lost, and that is no reason either
	if err := s.RunBackup(t.Context(), domain(t, "b.test"), "", quiet); err == nil || !strings.Contains(err.Error(), "any more") {
		t.Errorf("%v", err)
	}
}

// A site decides how long its PostgreSQL takes for an answer, and how many databases it asks for. Whoever wants to change
// something on the server does not wait for that.
func TestABackupDoesNotHoldUpTheServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p, _ := pgBackups(t)
		patience, back := postgresPatience, postgresBack
		defer func() { postgresPatience, postgresBack = patience, back }()
		postgresPatience, postgresBack = 5*time.Second, 30*time.Second
		for i := range 12 {
			s.mustCreatePG("a.test", fmt.Sprintf("more%d", i), fmt.Sprintf("more%d", i))
		}
		held := time.Duration(0)
		p.before = func(statement string) error {
			time.Sleep(4 * time.Second)
			if ok, err := s.isHeld(changeLock); err != nil {
				t.Error(err)
			} else if ok {
				held += 4 * time.Second
			}
			return nil
		}
		s.context = func(ctx context.Context, c sysrun.Cmd) {
			if deadline, ok := ctx.Deadline(); ok && strings.Contains(strings.Join(c.Args, " "), "/bin/psql") && time.Until(deadline) > 2*postgresPatience {
				t.Errorf("a question may take %s", time.Until(deadline))
			}
		}
		if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err == nil || !strings.Contains(err.Error(), "PostgreSQL does not answer in time") {
			t.Errorf("%v", err)
		}
		if held > 4*postgresPatience {
			t.Errorf("changeLock was held for %s", held)
		}
	})
}

// The first database of a site was late, and nobody has finished it. The rest of the site is backed up at once.
func TestABackupDoesNotWaitForADatabaseThatWasNeverFinished(t *testing.T) {
	s, r, _, _ := pgBackups(t)
	s.record(func(dbs databases) {
		db := dbs.Databases["other"]
		db.Complete = false
		dbs.Databases["other"] = db
	})
	unit := postgresUnit(staticSite(t, "b.test").User.String())
	delete(s.running, unit)
	s.reset()
	s.mustDo(s.RunBackup(t.Context(), domain(t, "b.test"), "", quiet))
	for _, line := range s.lines() {
		if strings.Contains(line, "/bin/psql") {
			t.Errorf("it asks PostgreSQL: %s", line)
		}
	}
	if snap, record := r.newest(t, "b.test"); snap == nil || len(record.Databases) != 0 {
		t.Errorf("the backup has %+v", record.Databases)
	}
}

// What a place for backups says about a database is only taken if PostgreSQL could have said it.
func TestACraftedRecordOfPostgres(t *testing.T) {
	good, err := scramVerifier("x")
	if err != nil {
		t.Fatal(err)
	}
	set := func(of, name, value string) []postgresSetting { return []postgresSetting{{of, name, value}} }
	for _, db := range []databaseRecord{{Hash: good}, {Hash: good, Settings: set("user", "search_path", "a, \"b c\"")}, {Hash: good, Settings: set("both", "app.tenant.id", "'")}} {
		if db.Kind = api.PostgreSQL; !db.isWhole() {
			t.Errorf("%+v is refused", db)
		}
	}
	for _, db := range []databaseRecord{
		{Hash: ""}, {Hash: nativeHash("x")}, {Hash: good + "'"}, {Hash: "x" + good}, {Hash: good + "\n"}, {Hash: "md5" + strings.Repeat("0", 32)},
		{Hash: good, Charset: "utf8mb4"}, {Hash: good, Collation: "x"},
		{Hash: good, Settings: set("all", "search_path", "x")}, {Hash: good, Settings: set("user", "search path", "x")}, {Hash: good, Settings: set("user", "", "x")},
		{Hash: good, Settings: set("user", "a'", "x")}, {Hash: good, Settings: set("user", "a..c", "x")}, {Hash: good, Settings: set("user", "a", "\x00")},
		{Hash: good, Settings: slices.Repeat(set("user", "a", "x"), maxPostgresSettings+1)},
	} {
		if db.Kind = api.PostgreSQL; db.isWhole() {
			t.Errorf("%+v is accepted", db)
		}
	}
	for _, db := range []databaseRecord{{Hash: good, Charset: "utf8mb4", Collation: "utf8mb4_bin"}, {Hash: nativeHash("x"), Charset: "utf8mb4", Collation: "utf8mb4_bin", Settings: set("user", "a", "x")}} {
		if db.isWhole() {
			t.Errorf("MariaDB gets %+v", db)
		}
	}
}

// The time that the PostgreSQL of a site has for its answers is its own.
func TestASlowMariaDBIsNotTakenForASilentPostgres(t *testing.T) {
	s, _, _, _ := pgBackups(t)
	s.createDB(t, "a.test", "aaa", "aaa") // before those in PostgreSQL
	s.before = func(line string) {
		if strings.Contains(line, "/mariadb ") || strings.HasSuffix(line, "/mariadb") {
			time.Sleep(2*postgresPatience + 50*time.Millisecond)
		}
	}
	s.mustDo(s.RunBackups(t.Context(), quiet))
}
