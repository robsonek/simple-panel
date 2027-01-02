package agent

import (
	"cmp"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// fakeMariaDB remembers which databases and users there are.
type fakeMariaDB struct {
	databases, users map[string]bool
	sizes            map[string]int
	// fail makes the statements from the first line with this prefix on fail.
	fail string
	// answer is the error then, if it is not that of a wrong password.
	answer string
	// prepared is what XA RECOVER prints.
	prepared string
}

var quotedName = regexp.MustCompile("`([^`]+)`")

func (m *fakeMariaDB) run(statements string) (string, error) {
	var out strings.Builder
	for line := range strings.Lines(statements) {
		line = strings.TrimSpace(line)
		if m.fail != "" && strings.HasPrefix(line, m.fail) {
			if m.answer != "" {
				return "", errors.New(m.answer)
			}
			// Like MariaDB, it repeats what it was told.
			return "", errors.New("ERROR 1045 (28000) at line 3: near '" + statements + "'")
		}
		var name string
		if found := quotedName.FindStringSubmatch(line); found != nil {
			name = found[1]
		}
		switch {
		case strings.HasPrefix(line, "XA RECOVER"):
			out.WriteString(m.prepared)
		case strings.HasPrefix(line, "SELECT 'database'"):
			literals := regexp.MustCompile(`= '([a-z0-9_]+)'`).FindAllStringSubmatch(line, -1)
			if m.databases[literals[0][1]] {
				out.WriteString("database\n")
			}
			if len(literals) > 1 && m.users[literals[1][1]] {
				out.WriteString("user\n")
			}
		case strings.HasPrefix(line, "SELECT s.schema_name"):
			for _, literal := range regexp.MustCompile(`'([a-z0-9_]+)'`).FindAllStringSubmatch(line, -1) {
				if name := literal[1]; m.databases[name] {
					fmt.Fprintf(&out, "%s\t%d\n", name, m.sizes[name])
				}
			}
		case strings.HasPrefix(line, "CREATE DATABASE"):
			m.databases[name] = true
		case strings.HasPrefix(line, "CREATE USER"):
			m.users[name] = true
		case strings.HasPrefix(line, "DROP DATABASE"):
			delete(m.databases, name)
		case strings.HasPrefix(line, "DROP USER"):
			delete(m.users, name)
		}
	}
	return out.String(), nil
}

// dbServer is a server with MariaDB and the sites a.test and b.test.
func dbServer(t *testing.T) (*server, *fakeMariaDB) {
	t.Helper()
	s := newServer(t)
	m := &fakeMariaDB{databases: map[string]bool{}, users: map[string]bool{}}
	s.mariadb = m.run
	s.apply(staticSite(t, "a.test"))
	s.apply(staticSite(t, "b.test"))
	s.reset()
	return s, m
}

func dbName(t *testing.T, s string) ident.DBName {
	t.Helper()
	n, err := ident.ParseDBName(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newDB(t *testing.T, site, name, user string) api.DBCreate {
	return api.DBCreate{Site: domain(t, site), Name: dbName(t, name), User: dbName(t, user)}
}

// dbReset asks for another password for the database that has the name now.
func (s *server) dbReset(t *testing.T, site, name string) api.DBReset {
	t.Helper()
	dbs, err := s.loadDatabases()
	if err != nil {
		t.Fatal(err)
	}
	db := dbs.Databases[name]
	return api.DBReset{Site: domain(t, site), Name: dbName(t, name), ID: cmp.Or(db.ID, "unknown"), Passwords: db.Passwords}
}

// dbDrop asks for the deletion of the database that has the name now.
func (s *server) dbDrop(t *testing.T, site, name string) api.DBDrop {
	t.Helper()
	dbs, err := s.loadDatabases()
	if err != nil {
		t.Fatal(err)
	}
	return api.DBDrop{Site: domain(t, site), Name: dbName(t, name), ID: cmp.Or(dbs.Databases[name].ID, "unknown")}
}

// withoutIDs returns the databases without their IDs, which must all be different.
func withoutIDs(t *testing.T, list []api.Database) []api.Database {
	t.Helper()
	seen := map[string]bool{"": true}
	list = slices.Clone(list)
	for i, db := range list {
		if seen[db.ID] {
			t.Errorf("%s has the ID %q", db.Name, db.ID)
		}
		seen[db.ID], list[i].ID = true, ""
	}
	return list
}

func quiet(string) {}

func (s *server) createDB(t *testing.T, site, name, user string) string {
	t.Helper()
	secret, err := s.createDatabase(t.Context(), newDB(t, site, name, user), quiet)
	if err != nil {
		t.Fatal(err)
	}
	return secret.Password
}

func (s *server) databasesOf(t *testing.T, site string) []api.Database {
	t.Helper()
	list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, site)}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	return list.Databases
}

// statements returns everything that was sent to MariaDB since the last reset.
func (s *server) statements() string {
	var b strings.Builder
	for _, c := range s.Calls() {
		if c.Path == mariadbClient {
			b.WriteString(c.Stdin)
		}
	}
	return b.String()
}

// changes reports whether anything but queries was sent to MariaDB.
func changes(statements string) bool {
	return regexp.MustCompile(`(?m)^(CREATE|ALTER|GRANT|DROP|KILL)`).MatchString(statements)
}

func passwordHash(password string) string {
	once := sha1.Sum([]byte(password))
	return fmt.Sprintf("*%X", sha1.Sum(once[:]))
}

// nowhere checks that no file of the server holds the text.
func (s *server) nowhere(t *testing.T, text string) {
	t.Helper()
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), text) {
			t.Errorf("%s holds the password", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func wantCode(t *testing.T, name string, err error, code, message string) {
	t.Helper()
	var reported *rpc.Error
	if !errors.As(err, &reported) || reported.Code != code || !strings.Contains(reported.Message, message) {
		t.Errorf("%s: error %v, want %s with %q", name, err, code, message)
	}
}

func TestCreateDatabase(t *testing.T) {
	s, _ := dbServer(t)
	var progress []string
	secret, err := s.createDatabase(t.Context(), newDB(t, "a.test", "wp_site", "wp_user"), func(m string) { progress = append(progress, m) })
	if err != nil {
		t.Fatal(err)
	}
	password := secret.Password
	if !regexp.MustCompile(`^[A-Za-z0-9]{32}$`).MatchString(password) {
		t.Fatalf("password %q", password)
	}
	// The panel tells by this whether the operation has begun.
	if len(progress) == 0 {
		t.Error("no progress")
	}
	for _, c := range s.Calls() {
		want := []string{"--no-defaults", "--batch", "--skip-column-names", "--protocol=socket", "--default-character-set=utf8mb4", "--binary-mode"}
		if c.Path != mariadbClient || !slices.Equal(c.Args, want) || len(c.Env) > 0 || c.As != nil {
			t.Errorf("call %+v", c)
		}
	}
	sent := s.statements()
	// MariaDB gets the hash only, so no log of its can have the password.
	if strings.Contains(sent, password) || strings.Contains(strings.Join(progress, " "), password) {
		t.Error("the password was sent or reported")
	}
	hash := "IDENTIFIED BY PASSWORD '" + passwordHash(password) + "'"
	for _, want := range []string{
		"CREATE DATABASE IF NOT EXISTS `wp_site` CHARACTER SET utf8mb4;\n",
		"CREATE USER IF NOT EXISTS `wp_user`@`localhost` " + hash + ", `wp_user`@`127.0.0.1` " + hash + ";\n",
		"ALTER USER `wp_user`@`localhost` " + hash + ", `wp_user`@`127.0.0.1` " + hash + " WITH MAX_USER_CONNECTIONS 75;\n",
		// Unescaped, _ would stand for any character, as in wpxsite.
		"GRANT ALL PRIVILEGES ON `wp\\_site`.* TO `wp_user`@`localhost`, `wp_user`@`127.0.0.1`;\n",
	} {
		if !strings.Contains(sent, want) {
			t.Errorf("no %q in\n%s", want, sent)
		}
	}
	if strings.Contains(sent, "GRANT OPTION") || strings.Contains(sent, "*.*") || strings.Count(sent, "GRANT") != 1 {
		t.Errorf("more privileges than on the database:\n%s", sent)
	}
	s.nowhere(t, password)
	if wrong, err := s.checkOwner(databasesPath, 0o600, 0, 0); wrong != "" || err != nil {
		t.Errorf("record: %s %v", wrong, err)
	}
	want := []api.Database{{Name: dbName(t, "wp_site"), User: dbName(t, "wp_user"), Passwords: 1}}
	if got := withoutIDs(t, s.databasesOf(t, "a.test")); !slices.Equal(got, want) {
		t.Errorf("list %+v", got)
	}

	if other := s.createDB(t, "b.test", "other", "other"); other == password {
		t.Error("the same password twice")
	}
}

func TestDatabasesThatAreNotTheSites(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	m.databases["manual"], m.users["admin2"] = true, true
	record := s.read(databasesPath)

	gone := domain(t, "gone.test")
	create := func(site, name, user string) error {
		s.reset()
		_, err := s.createDatabase(t.Context(), newDB(t, site, name, user), quiet)
		if changes(s.statements()) {
			t.Errorf("create %s %s %s: MariaDB was changed:\n%s", site, name, user, s.statements())
		}
		return err
	}
	reset := func(site, name string) error {
		s.reset()
		_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, site, name), quiet)
		if changes(s.statements()) {
			t.Errorf("reset %s %s: MariaDB was changed", site, name)
		}
		return err
	}
	drop := func(site, name string) error {
		s.reset()
		_, err := s.dropDatabase(t.Context(), s.dbDrop(t, site, name), quiet)
		if changes(s.statements()) {
			t.Errorf("drop %s %s: MariaDB was changed", site, name)
		}
		return err
	}
	for name, tt := range map[string]struct {
		err     error
		message string
	}{
		"create over a database": {create("a.test", "manual", "new"), "database manual already exists"},
		"create over a user":     {create("a.test", "new", "admin2"), "user admin2 already exists"},
		"create again":           {create("a.test", "shop", "shop"), "new password"},
		"name of another site":   {create("b.test", "shop", "new"), "database shop already exists"},
		"user of another site":   {create("b.test", "new", "shop"), "user shop already exists"},
		"own user twice":         {create("a.test", "new", "shop"), "user shop already exists"},
		"no such site":           {create(gone.String(), "new", "new"), "does not exist"},
		"reset an unknown one":   {reset("a.test", "manual"), "no database manual"},
		"reset another's":        {reset("b.test", "shop"), "no database shop"},
		"drop another's":         {drop("b.test", "shop"), "no database shop"},
	} {
		wantCode(t, name, tt.err, rpc.CodeConflict, tt.message)
	}
	if got := s.read(databasesPath); got != record {
		t.Errorf("the record changed:\n%s", got)
	}
	// What is already gone is as dropping wants it. That somebody else has one with this name changes nothing.
	for _, name := range []string{"never", "manual"} {
		if err := drop("a.test", name); err != nil || !m.databases["manual"] {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A site whose deletion has begun gets nothing new.
	if err := s.mark("a.test", markDelete); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "create while deleting", create("a.test", "new", "new"), rpc.CodeConflict, "being deleted")
	wantCode(t, "reset while deleting", reset("a.test", "shop"), rpc.CodeConflict, "being deleted")
}

func TestInterruptedDatabaseOperationsCanBeRepeated(t *testing.T) {
	for _, step := range []string{"CREATE DATABASE", "CREATE USER", "ALTER USER", "GRANT", "KILL"} {
		for _, again := range []string{"create", "reset"} {
			s, m := dbServer(t)
			m.fail = step
			_, err := s.createDatabase(t.Context(), newDB(t, "a.test", "shop", "shop"), quiet)
			wantCode(t, step, err, rpc.CodeFailed, "")
			// MariaDB's message repeats the statements, which have the hash.
			var reported *rpc.Error
			if errors.As(err, &reported) {
				if text := fmt.Sprint(reported.Message, " ", reported.Unwrap()); strings.Contains(text, "IDENTIFIED") || !strings.Contains(text, "ERROR 1045") {
					t.Errorf("%s: the error says %s", step, text)
				}
			}
			if got := s.databasesOf(t, "a.test"); len(got) != 1 || !got[0].Unfinished {
				t.Errorf("%s: list %+v", step, got)
			}
			m.fail = ""
			if again == "create" {
				s.createDB(t, "a.test", "shop", "shop")
			} else if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
				t.Fatal(step, err)
			}
			if got := s.databasesOf(t, "a.test"); len(got) != 1 || got[0].Unfinished || !m.databases["shop"] || !m.users["shop"] {
				t.Errorf("%s, then %s: %+v", step, again, got)
			}
		}
	}

	for _, step := range []string{"DROP USER", "KILL", "DROP DATABASE"} {
		s, m := dbServer(t)
		s.createDB(t, "a.test", "shop", "shop")
		m.fail = step
		_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
		wantCode(t, step, err, rpc.CodeFailed, "")
		if len(s.databasesOf(t, "a.test")) != 1 {
			t.Errorf("%s: forgotten too early", step)
		}
		m.fail = ""
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
			t.Fatal(step, err)
		}
		if len(s.databasesOf(t, "a.test")) != 0 || len(m.databases) != 0 || len(m.users) != 0 {
			t.Errorf("%s: left %v %v", step, m.databases, m.users)
		}
	}
}

// A site can prepare a transaction and leave. No end of a connection ends that. Somebody copies the
// command into a shell, so nothing of what the site has chosen may be in it as it is.
func TestATransactionThatWasLeftIsNamed(t *testing.T) {
	const want = `sudo mariadb -e "XA ROLLBACK X'24286964295c0a27',X'62',7; XA ROLLBACK X'78',X'',1"`
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	m.fail, m.answer = "DROP DATABASE", "ERROR 1205 (HY000) at line 4"
	m.prepared = "7\t8\t1\t$(id)" + `\\\n` + "'b\n1\t1\t0\tx\n"
	_, database := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	site := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet)
	for what, err := range map[string]error{"the database": database, "the site": site} {
		wantCode(t, what, err, rpc.CodeFailed, want)
		if err == nil || strings.Contains(err.Error(), "$(") {
			t.Errorf("%s: %v", what, err)
		}
	}
	m.prepared = strings.Repeat("1\t1\t0\tx\n", 9)
	_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	if wantCode(t, "many", err, rpc.CodeFailed, "MariaDB has 9 of them"); strings.Count(err.Error(), "XA ROLLBACK") != 3 {
		t.Errorf("many: %v", err)
	}
	// One that the panel cannot read hides none of the others, and is not in the command, which would end
	// there: MariaDB takes no number for the format beyond these.
	m.prepared = "4294967296\t1\t0\tx\n-1\t1\t0\tx\n2147483647\t1\t0\ty\n2147483648\t1\t0\tx\n"
	_, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	wantCode(t, "unusual numbers", err, rpc.CodeFailed, `sudo mariadb -e "XA ROLLBACK X'79',X'',2147483647"`)
	wantCode(t, "unusual numbers", err, rpc.CodeFailed, "MariaDB has 4 of them")
	wantCode(t, "unusual numbers", err, rpc.CodeFailed, "The panel cannot read the ID of 3")
	m.prepared = "-1\t1\t0\tx\n"
	_, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	if wantCode(t, "only an unusual one", err, rpc.CodeFailed, "The panel cannot read the ID of 1"); strings.Contains(err.Error(), "sudo") {
		t.Errorf("only an unusual one: %v", err)
	}
	for _, answer := range []string{"", "1\t9\t0\t$(id)\n", "$(id)\n"} { // none, and what makes no sense
		m.prepared = answer
		_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
		if wantCode(t, answer, err, rpc.CodeFailed, "still holds a lock"); strings.Contains(err.Error(), "sudo") || strings.Contains(err.Error(), "$(") {
			t.Errorf("%q: %v", answer, err)
		}
	}
	m.fail = ""
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Error(err)
	}
}

// A deletion can wait in the queue while the database is deleted by another one and
// created again. The new one has other data, which nobody has asked to delete.
func TestOldDeletionLeavesTheNewDatabaseAlone(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "clerk")
	first := s.dbDrop(t, "a.test", "shop")
	waiting := first
	if _, err := s.dropDatabase(t.Context(), first, quiet); err != nil {
		t.Fatal(err)
	}
	if _, err := s.dropDatabase(t.Context(), waiting, quiet); err != nil {
		t.Errorf("while there is none: %v", err)
	}
	s.createDB(t, "a.test", "shop", "clerk")
	s.reset()
	_, err := s.dropDatabase(t.Context(), waiting, quiet)
	wantCode(t, "an old deletion", err, rpc.CodeConflict, "created again")
	if changes(s.statements()) || !m.databases["shop"] || !m.users["clerk"] {
		t.Errorf("MariaDB was changed: %s", s.statements())
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil || m.databases["shop"] {
		t.Errorf("a new deletion: %v", err)
	}

	s.createDB(t, "a.test", "shop", "clerk")
	_, err = s.dropDatabase(t.Context(), api.DBDrop{Site: first.Site, Name: first.Name}, quiet)
	wantCode(t, "a deletion that does not say which one it means", err, rpc.CodeInvalid, "the ID is missing")
}

// Two that are missing would be the same ID. So neither a request nor the record can lack it.
func TestADatabaseAlwaysHasAnID(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	whole, drop, reset := s.read(databasesPath), s.dbDrop(t, "a.test", "shop"), s.dbReset(t, "a.test", "shop")
	drop.ID, reset.ID = "", ""
	for _, record := range []string{whole, regexp.MustCompile(` *"ID": "[^"]*",\n`).ReplaceAllString(whole, "")} {
		s.write(databasesPath, record)
		s.reset()
		_, err := s.dropDatabase(t.Context(), drop, quiet)
		wantError(t, err, rpc.CodeInvalid, "the ID is missing that says which database shop is meant")
		_, err = s.resetDatabasePassword(t.Context(), reset, quiet)
		wantError(t, err, rpc.CodeInvalid, "the ID is missing that says which database shop is meant")
		if s.read(databasesPath) != record || changes(s.statements()) || !m.databases["shop"] {
			t.Errorf("something was changed: %s", s.statements())
		}
	}
	// A record without one is damaged for everybody.
	if _, err := s.loadDatabases(); err == nil || !strings.Contains(err.Error(), "the database shop has no ID") {
		t.Errorf("%v", err)
	}
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err == nil || !m.databases["shop"] {
		t.Errorf("the site was deleted with a database that nobody can name: %v", err)
	}
	reserved := &restoreJournal{Site: domain(t, "a.test"), Reserved: []reservedDatabase{{Name: dbName(t, "shop")}}}
	if reserved.ownsDatabase(&restoredDatabase{Name: dbName(t, "shop")}, database{Site: domain(t, "a.test")}) {
		t.Error("a restore takes a database for the one that was not there")
	}
}

func TestDropDatabase(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "clerk")
	s.reset()
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	// Nobody can come back, and whoever is connected is thrown out, before the
	// name is free again.
	want := []string{
		"DROP USER IF EXISTS `clerk`@`localhost`, `clerk`@`127.0.0.1`;",
		"KILL CONNECTION USER `clerk`;",
		"DROP DATABASE IF EXISTS `shop`;",
	}
	sent := s.statements()
	last := -1
	for _, statement := range want {
		i := strings.Index(sent, statement)
		if i <= last {
			t.Errorf("%q is missing or out of order in\n%s", statement, sent)
		}
		last = i
	}
	if len(m.databases)+len(m.users) != 0 || len(s.databasesOf(t, "a.test")) != 0 {
		t.Errorf("left %v %v", m.databases, m.users)
	}
}

func TestListDatabases(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "zeta", "zeta")
	s.createDB(t, "a.test", "alpha", "one")
	s.createDB(t, "b.test", "other", "other")
	m.sizes = map[string]int{"zeta": 49152}
	s.reset()
	want := []api.Database{
		{Name: dbName(t, "alpha"), User: dbName(t, "one"), Passwords: 1},
		{Name: dbName(t, "zeta"), User: dbName(t, "zeta"), Passwords: 1, Size: 49152},
	}
	if got := withoutIDs(t, s.databasesOf(t, "a.test")); !slices.Equal(got, want) {
		t.Errorf("list %+v", got)
	}
	if sent := s.statements(); strings.Contains(sent, "other") {
		t.Errorf("asked about another site: %s", sent)
	}
	// The user of a database may drop it.
	delete(m.databases, "zeta")
	want[1].Size, want[1].Missing = -1, true
	if got := withoutIDs(t, s.databasesOf(t, "a.test")); !slices.Equal(got, want) {
		t.Errorf("without one: %+v", got)
	}
	want[1].Missing = false
	// Without MariaDB the panel still knows which databases there are.
	m.fail = "SELECT"
	want[0].Size, want[1].Size = -1, -1
	if got := withoutIDs(t, s.databasesOf(t, "a.test")); !slices.Equal(got, want) {
		t.Errorf("without MariaDB: %+v", got)
	}
}

func TestDeletingASiteDeletesItsDatabases(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	s.createDB(t, "a.test", "blog", "blog")
	s.createDB(t, "b.test", "other", "other")

	// MariaDB does not answer: the site stays until it does.
	m.fail = "DROP"
	spec := staticSite(t, "a.test")
	wantCode(t, "without MariaDB", s.delete(spec), rpc.CodeFailed, "delete the site again")
	if got := s.databasesOf(t, "a.test"); len(got) != 2 {
		t.Errorf("forgotten: %+v", got)
	}
	m.fail = ""

	var order []string
	s.before = func(line string) {
		switch {
		case strings.HasPrefix(line, mariadbClient):
			order = append(order, "database")
		case strings.HasPrefix(line, "/usr/bin/rm "):
			order = append(order, "files")
		}
	}
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	// The databases go while the files are still there, for a last backup.
	if want := []string{"database", "files"}; !slices.Equal(slices.Compact(order), want) {
		t.Errorf("order %v", order)
	}
	if !maps.Equal(m.databases, map[string]bool{"other": true}) || !maps.Equal(m.users, map[string]bool{"other": true}) {
		t.Errorf("left %v %v", m.databases, m.users)
	}
	if len(s.databasesOf(t, "a.test")) != 0 || len(s.databasesOf(t, "b.test")) != 1 {
		t.Error("the record is wrong")
	}

	// A site without databases does not need MariaDB.
	s.reset()
	s.mariadb = func(string) (string, error) { return "", errors.New("MariaDB was asked") }
	s.apply(staticSite(t, "c.test"))
	if err := s.delete(staticSite(t, "c.test")); err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(s.Calls(), func(c sysruntest.Call) bool { return c.Path == mariadbClient }); i >= 0 {
		t.Error("MariaDB was asked")
	}
}

// The site can hold a lock on its database for as long as it likes, so a new
// password must not need one.
func TestNewPasswordDoesNotWaitForTheDatabase(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "clerk")
	reset := func() string {
		t.Helper()
		s.reset()
		if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
			t.Fatal(err)
		}
		return s.statements()
	}
	sent := reset()
	if strings.Contains(sent, "CREATE DATABASE") {
		t.Errorf("waits for the database:\n%s", sent)
	}
	// Whoever is connected with the old password is thrown out.
	if alter, kill := strings.Index(sent, "ALTER USER `clerk`"), strings.Index(sent, "KILL CONNECTION USER `clerk`;"); alter < 0 || kill < alter {
		t.Errorf("connections stay:\n%s", sent)
	}
	// Root dropped it by hand: it comes back, after the accounts.
	delete(m.databases, "shop")
	sent = reset()
	if alter, create := strings.Index(sent, "ALTER USER"), strings.Index(sent, "CREATE DATABASE IF NOT EXISTS `shop`"); alter < 0 || create < alter || !m.databases["shop"] {
		t.Errorf("not recreated after the accounts:\n%s", sent)
	}
}

func TestFailedNewPasswordSaysWhatToDo(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	for _, step := range []string{"ALTER USER", "GRANT", "KILL"} {
		m.fail = step
		_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
		wantCode(t, step, err, rpc.CodeFailed, "the old password may no longer work, ask for a new one again")
	}
	m.fail = "SELECT"
	_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
	wantCode(t, "before any change", err, rpc.CodeFailed, "nothing was changed")
}

// deadlines records how long each run of a program may take.
type deadlines struct {
	sysrun.Runner
	at []time.Time
}

func (d *deadlines) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if c.Path == mariadbClient {
		at, _ := ctx.Deadline()
		d.at = append(d.at, at)
	}
	return d.Runner.Run(ctx, c)
}

// A password must not change after the panel has stopped waiting for it, and a
// large database takes its time to go.
func TestTimeLimitsOfDatabaseOperations(t *testing.T) {
	// The wait for the lock, the client, and the statement that the server may
	// still be at when the client is gone.
	if total := dbChangeWait + dbSetTimeout + dbSetLockWait; total >= api.DBSecretTimeout {
		t.Errorf("a password may change after %v, the panel waits %v", total, api.DBSecretTimeout)
	}
	s, _ := dbServer(t)
	d := &deadlines{Runner: s}
	s.run = d
	check := func(name string, within func(time.Duration) bool, lockWait string) {
		t.Helper()
		if len(d.at) == 0 {
			t.Fatal(name, ": MariaDB was not asked")
		}
		for _, at := range d.at {
			// One limit for the whole operation, not for each run.
			if !at.Equal(d.at[0]) || !within(time.Until(at)) {
				t.Errorf("%s: limits %v", name, d.at)
			}
		}
		if sent := s.statements(); strings.Count(sent, "SET SESSION lock_wait_timeout = "+lockWait+";") != len(d.at) {
			t.Errorf("%s: %s", name, sent)
		}
		d.at = nil
		s.reset()
		s.run = d
		d.Runner = s
	}
	short := func(left time.Duration) bool { return left > 0 && left <= dbSetTimeout }
	s.reset()
	s.run = d
	s.createDB(t, "a.test", "shop", "shop")
	check("create", short, "4")
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	check("reset", short, "4")
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	check("drop", func(left time.Duration) bool { return left > 3*time.Minute }, "30")
}

// Sizes of many tables take long to add up. The list, with all that can be done
// from it, must not wait for that.
func TestListWithoutSizesThatTakeTooLong(t *testing.T) {
	s, _ := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	s.hang = func(line string) bool { return strings.HasPrefix(line, mariadbClient) }
	synctest.Test(t, func(t *testing.T) { // with a clock that only runs while everybody waits
		// As long as the panel waits for a page.
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		start := time.Now()
		list, err := s.listDatabases(ctx, api.SiteRef{Domain: domain(t, "a.test")}, quiet)
		if err != nil || len(list.Databases) != 1 || list.Databases[0].Size != -1 {
			t.Errorf("list %+v, %v", list, err)
		}
		if d := time.Since(start); d > 1500*time.Millisecond {
			t.Errorf("took %v", d)
		}
	})
}

// Loading the answer again sends the same request again, and the password that was just
// copied must go on to work. The request can also be older than the database.
func TestNewPasswordIsOnlyForTheOneMeant(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	first := s.dbReset(t, "a.test", "shop")
	if _, err := s.resetDatabasePassword(t.Context(), first, quiet); err != nil {
		t.Fatal(err)
	}
	s.reset()
	refused := func(what string, req api.DBReset, want string) {
		t.Helper()
		_, err := s.resetDatabasePassword(t.Context(), req, quiet)
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.Contains(reported.Message, want) || strings.Contains(s.statements(), "ALTER USER") {
			t.Errorf("%s: %v", what, err)
		}
	}
	refused("the same request again", first, "was asked for since this page was opened")
	other := s.dbReset(t, "a.test", "shop")
	other.ID = "earlier"
	refused("another creation", other, "deleted and created again")
	// A database that somebody has dropped comes back with the next password.
	delete(m.databases, "shop")
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil || !m.databases["shop"] {
		t.Errorf("%v, databases %v", err, m.databases)
	}
}

// readOnly keeps the agent from writing records until restore is called.
func (s *server) readOnly() (restore func()) {
	s.t.Helper()
	set := func(mode os.FileMode) {
		if err := os.Chmod(s.at(configDir), mode); err != nil {
			s.t.Error(err)
		}
	}
	info, err := os.Stat(s.at(configDir))
	if err != nil {
		s.t.Fatal(err)
	}
	set(0o500)
	return func() { set(info.Mode().Perm()) }
}

// Whoever loads the answer again sends the same request. The password that he has just
// copied must go on to work, whatever could not be written.
func TestNewPasswordIsRecordedBeforeItIsSet(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	request := s.dbReset(t, "a.test", "shop")
	changed := func() bool { return strings.Contains(s.statements(), "ALTER USER") }

	restore := s.readOnly()
	s.reset()
	_, err := s.resetDatabasePassword(t.Context(), request, quiet)
	restore()
	wantCode(t, "not recorded", err, rpc.CodeFailed, "so the password was not changed")
	if changed() {
		t.Error("a password was set that the record does not know")
	}

	// Nothing can be written any more as soon as MariaDB has the new one.
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "ALTER USER") {
			restore = s.readOnly()
		}
		return m.run(statements)
	}
	secret, err := s.resetDatabasePassword(t.Context(), request, quiet)
	restore()
	if err != nil || secret.Password == "" {
		t.Fatalf("%+v, %v", secret, err)
	}
	s.mariadb = m.run
	s.reset()
	if _, err := s.resetDatabasePassword(t.Context(), request, quiet); err == nil || changed() {
		t.Errorf("the same request has set another password: %v", err)
	}

	// Also if it is not known whether MariaDB has it.
	request = s.dbReset(t, "a.test", "shop")
	m.fail = "KILL"
	_, err = s.resetDatabasePassword(t.Context(), request, quiet)
	wantCode(t, "cut off", err, rpc.CodeFailed, "the old password may no longer work, ask for a new one again")
	m.fail = ""
	s.reset()
	if _, err := s.resetDatabasePassword(t.Context(), request, quiet); err == nil || changed() {
		t.Errorf("the request that has failed runs again: %v", err)
	}
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
		t.Errorf("a new request: %v", err)
	}
}

// Nobody has seen the password of a new database if the record of it failed.
func TestDatabaseThatCouldNotBeRecorded(t *testing.T) {
	s, m := dbServer(t)
	restore := func() {}
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "ALTER USER") {
			restore = s.readOnly()
		}
		return m.run(statements)
	}
	_, err := s.createDatabase(t.Context(), newDB(t, "a.test", "shop", "shop"), quiet)
	restore()
	wantCode(t, "create", err, rpc.CodeFailed, "a new password finishes that")
	if got := s.databasesOf(t, "a.test"); len(got) != 1 || !got[0].Unfinished {
		t.Errorf("list %+v", got)
	}
	s.mariadb = m.run
	if secret, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil || secret.Password == "" {
		t.Errorf("%v", err)
	}
	if got := s.databasesOf(t, "a.test"); len(got) != 1 || got[0].Unfinished {
		t.Errorf("list %+v", got)
	}

	// A deletion that could not be recorded is repeated.
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "DROP DATABASE") {
			restore = s.readOnly()
		}
		return m.run(statements)
	}
	_, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	restore()
	wantCode(t, "drop", err, rpc.CodeFailed, "")
	s.mariadb = m.run
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil || len(s.databasesOf(t, "a.test")) != 0 {
		t.Errorf("again: %v", err)
	}
}

// A session of the panel alone can create databases, and each takes connections from the others.
func TestASiteCannotHaveAnyNumberOfDatabases(t *testing.T) {
	s, _ := dbServer(t)
	for i := range api.MaxSiteDatabases {
		name := fmt.Sprintf("db%d", i)
		s.createDB(t, "a.test", name, name)
	}
	req := api.DBCreate{Site: domain(t, "a.test"), Name: dbName(t, "more"), User: dbName(t, "more")}
	s.reset()
	_, err := s.createDatabase(t.Context(), req, quiet)
	wantError(t, err, rpc.CodeConflict, "20 at most")
	if sql := s.statements(); strings.Contains(sql, "CREATE") {
		t.Errorf("something was created: %s", sql)
	}
	s.createDB(t, "b.test", "more", "more")
	if n := connectionsEach(api.MaxSiteDatabases); n < 10 {
		t.Errorf("%d connections are left for each", n)
	}
}

// One site with many databases must not use up the connections of all.
func TestTheDatabasesOfASiteShareItsConnections(t *testing.T) {
	limits := func(t *testing.T, s *server) map[string]string {
		t.Helper()
		got := map[string]string{}
		for _, line := range strings.Split(s.statements(), "\n") {
			if _, n, ok := strings.Cut(line, "WITH MAX_USER_CONNECTIONS "); ok {
				for _, name := range quotedName.FindAllStringSubmatch(line, -1) {
					got[name[1]] = strings.TrimSuffix(n, ";")
				}
			}
		}
		delete(got, "localhost")
		delete(got, "127.0.0.1")
		return got
	}
	want := func(t *testing.T, s *server, step string, want map[string]string) {
		t.Helper()
		if got := limits(t, s); !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", step, got, want)
		}
		s.reset()
	}
	s, _ := dbServer(t)
	s.createDB(t, "b.test", "other", "other")
	s.reset()
	s.createDB(t, "a.test", "one", "one")
	want(t, s, "the first", map[string]string{"one": "75"})
	s.createDB(t, "a.test", "two", "two")
	want(t, s, "the second", map[string]string{"two": "75"})
	if list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet); err != nil || list.Connections != 75 || list.NextConnections != 66 {
		t.Errorf("list %+v, %v", list, err)
	}
	s.reset()
	s.createDB(t, "a.test", "three", "three")
	want(t, s, "the third", map[string]string{"one": "66", "two": "66", "three": "66"})
	s.createDB(t, "a.test", "four", "four")
	want(t, s, "the fourth", map[string]string{"one": "50", "two": "50", "three": "50", "four": "50"})
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "one"), quiet); err != nil {
		t.Fatal(err)
	}
	want(t, s, "a new password", map[string]string{"one": "50", "two": "50", "three": "50", "four": "50"})
	s.ShareConnections(t.Context())
	want(t, s, "a start of the agent", map[string]string{"one": "50", "two": "50", "three": "50", "four": "50"})
	for _, name := range []string{"four", "three"} {
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet); err != nil {
			t.Fatal(err)
		}
	}
	want(t, s, "two are left", map[string]string{"one": "75", "two": "75", "three": "66"}) // which is gone since
	s.ShareConnections(t.Context())
	if got := s.statements(); got != "" {
		t.Errorf("a start of the agent without a site with many databases: %s", got)
	}
	for n, each := range map[int]int{0: 75, 1: 75, 2: 75, 3: 66, 6: 33, 200: 1, 1000: 1} {
		if got := connectionsEach(n); got != each {
			t.Errorf("%d databases: %d connections each, want %d", n, got, each)
		}
	}
}

// Whoever has asked for a password gets it, whatever becomes of the limits of the others.
func TestANewDatabaseDoesNotDependOnTheOthers(t *testing.T) {
	s, m := dbServer(t)
	for _, name := range []string{"one", "two"} {
		s.createDB(t, "a.test", name, name)
	}
	m.fail = "ALTER USER IF EXISTS"
	if password := s.createDB(t, "a.test", "three", "three"); password == "" {
		t.Error("no password")
	}
}
