package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// mariaServer is a MariaDB with content. It knows the statements that the agent uses,
// and lets nobody but root touch a database without a grant.
type mariaServer struct {
	tables      map[string]map[string]string // content, by database and table
	definitions map[string]map[string]string // their owners, by database and "PROCEDURE p"
	users       map[string]string            // hashes; "" if nobody can log in
	grants      map[string]string            // databases, by user
	charsets    map[string]string

	failDump string
	cutDump  bool
	// fail makes a statement fail that has this in it.
	fail string
	// asRoot are the statements that were run as root.
	asRoot []string
}

func newMariaServer() *mariaServer {
	return &mariaServer{tables: map[string]map[string]string{}, definitions: map[string]map[string]string{},
		users: map[string]string{}, grants: map[string]string{}, charsets: map[string]string{}}
}

func (m *mariaServer) dump(args []string) (string, error) {
	if m.failDump != "" {
		return "", errors.New(m.failDump)
	}
	name := args[slices.Index(args, "--")+1]
	var b strings.Builder
	b.WriteString("-- MariaDB dump\n")
	if !slices.Contains(args, "--no-data") {
		for _, table := range slices.Sorted(maps.Keys(m.tables[name])) {
			fmt.Fprintf(&b, "CREATE TABLE `%s` = '%s';\n", table, m.tables[name][table])
		}
	}
	if slices.Contains(args, "--routines") {
		for _, object := range slices.Sorted(maps.Keys(m.definitions[name])) {
			fmt.Fprintf(&b, "CREATE DEFINER=`%s`@`localhost` %s;\n", m.definitions[name][object], object)
		}
	}
	if !m.cutDump {
		b.WriteString("\n-- Dump completed on 2026-12-23\n")
	}
	return b.String(), nil
}

var (
	comment      = regexp.MustCompile(`(?m)^--.*\n`)
	rename       = regexp.MustCompile("`([^`]+)`\\.`([^`]+)` TO `([^`]+)`\\.`([^`]+)`")
	literal      = regexp.MustCompile(`= '([^']+)'`)
	hashLiteral  = regexp.MustCompile(`PASSWORD '([^']+)'`)
	charsetNames = regexp.MustCompile(`CHARACTER SET (\w+) COLLATE (\w+)`)
)

func (m *mariaServer) run(input string) (string, error) {
	var out strings.Builder
	user, use := "root", ""
	for statement := range strings.SplitSeq(comment.ReplaceAllString(input, ""), ";\n") {
		statement = strings.TrimSpace(statement)
		if m.fail != "" && strings.Contains(statement, m.fail) {
			return out.String(), errors.New("ERROR 1234 (HY000) at line 1")
		}
		var quoted []string
		for _, found := range quotedName.FindAllStringSubmatch(statement, -1) {
			quoted = append(quoted, strings.ReplaceAll(found[1], `\_`, "_"))
		}
		about := ""
		if found := literal.FindStringSubmatch(statement); found != nil {
			about = found[1]
		}
		if user == "root" {
			m.asRoot = append(m.asRoot, statement)
		} else if own := strings.HasPrefix(statement, "CREATE TABLE") || strings.HasPrefix(statement, "CREATE PROCEDURE") || strings.HasPrefix(statement, "USE ") ||
			statement == ""; !own {
			return "", fmt.Errorf("ERROR 1044 (42000) at line 1: %s may not %s", user, statement)
		}
		switch {
		case strings.HasPrefix(statement, "SET SESSION AUTHORIZATION"):
			if _, ok := m.users[quoted[0]]; !ok || user != "root" {
				return "", errors.New("ERROR 1449 (HY000) at line 1")
			}
			user = quoted[0]
		case strings.HasPrefix(statement, "USE"):
			if use = quoted[0]; user != "root" && m.grants[user] != use {
				return "", errors.New("ERROR 1044 (42000) at line 1: Access denied")
			}
		case strings.HasPrefix(statement, "SELECT 'database'"):
			if m.tables[about] != nil {
				out.WriteString("database\n")
			}
			if all := literal.FindAllStringSubmatch(statement, -1); len(all) > 1 {
				if _, ok := m.users[all[1][1]]; ok {
					out.WriteString("user\n")
				}
			}
		case strings.HasPrefix(statement, "SELECT default_character_set_name"):
			if m.tables[about] != nil {
				out.WriteString(m.charsets[about] + "\n")
			}
		case strings.HasPrefix(statement, "SELECT JSON_VALUE"):
			if all := literal.FindAllStringSubmatch(statement, -1); m.users[all[1][1]] != "" {
				out.WriteString(m.users[all[1][1]] + "\n")
			}
		case strings.HasPrefix(statement, "SELECT COUNT(*)"):
			out.WriteString("0\n")
		case strings.HasPrefix(statement, "SELECT HEX(table_name)") && strings.HasSuffix(statement, "<> 'VIEW'"):
			for _, table := range slices.Sorted(maps.Keys(m.tables[about])) {
				out.WriteString(hex.EncodeToString([]byte(table)) + "\n")
			}
		case strings.HasPrefix(statement, "SELECT routine_type"):
			all := literal.FindAllStringSubmatch(statement, -1)
			for _, object := range slices.Sorted(maps.Keys(m.definitions[all[len(all)-1][1]])) {
				kind, name, _ := strings.Cut(object, " ")
				out.WriteString(kind + "\t" + hex.EncodeToString([]byte(name)) + "\n")
			}
		case strings.HasPrefix(statement, "CREATE DATABASE"):
			if m.tables[quoted[0]] == nil {
				m.tables[quoted[0]], m.definitions[quoted[0]] = map[string]string{}, map[string]string{}
				m.charsets[quoted[0]] = "utf8mb4 utf8mb4_uca1400_ai_ci"
			}
			fallthrough
		case strings.HasPrefix(statement, "ALTER DATABASE"):
			if found := charsetNames.FindStringSubmatch(statement); found != nil {
				m.charsets[quoted[0]] = found[1] + " " + found[2]
			}
		case strings.HasPrefix(statement, "DROP DATABASE"):
			delete(m.tables, quoted[0])
			delete(m.definitions, quoted[0])
			delete(m.charsets, quoted[0])
		case strings.HasPrefix(statement, "CREATE USER"), strings.HasPrefix(statement, "ALTER USER"):
			hash := ""
			if found := hashLiteral.FindStringSubmatch(statement); found != nil {
				hash = found[1]
			}
			if _, ok := m.users[quoted[0]]; !ok || !strings.Contains(statement, "IF NOT EXISTS") {
				m.users[quoted[0]] = hash
			}
		case strings.HasPrefix(statement, "DROP USER"):
			delete(m.users, quoted[0])
			delete(m.grants, quoted[0])
		case strings.HasPrefix(statement, "GRANT"):
			m.grants[quoted[1]] = quoted[0]
		case strings.HasPrefix(statement, "RENAME TABLE"):
			for _, move := range rename.FindAllStringSubmatch(statement, -1) {
				from, to := m.tables[move[1]], m.tables[move[3]]
				if _, there := to[move[4]]; there || from == nil || to == nil {
					return "", fmt.Errorf("ERROR 1050 (42S01) at line 1: %s", statement)
				}
				to[move[4]] = from[move[2]]
				delete(from, move[2])
			}
		case strings.HasPrefix(statement, "CREATE TABLE"):
			m.tables[use][quoted[0]] = about
		case strings.HasPrefix(statement, "CREATE PROCEDURE"):
			m.definitions[use][strings.TrimPrefix(statement, "CREATE ")] = user
		case strings.HasPrefix(statement, "DROP PROCEDURE"):
			delete(m.definitions[quoted[0]], "PROCEDURE "+quoted[1])
		}
	}
	return out.String(), nil
}

// siteContent is everything of a site that a restore replaces.
func siteContent(t *testing.T, s *server, m *mariaServer) string {
	t.Helper()
	var b strings.Builder
	filepath.WalkDir(s.at("/var/www"), func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			data, _ := os.ReadFile(path)
			fmt.Fprintf(&b, "%s: %s\n", strings.TrimPrefix(path, s.root), data)
		}
		return nil
	})
	fmt.Fprintf(&b, "%v\n%v\n%v\n%v\n", m.tables, m.definitions, m.users, m.charsets)
	return b.String()
}

func (s *server) mustRestore(t *testing.T, o RestoreOptions) {
	t.Helper()
	if err := s.Restore(t.Context(), o, quiet); err != nil {
		t.Fatal(err)
	}
}

func TestRestore(t *testing.T) {
	for _, test := range []struct {
		name             string
		files, databases bool
		wantFile         string
		wantTable        string
		oldPassword      bool
	}{
		{"both", true, true, "one", "one", true},
		{"neither means both", false, false, "one", "one", true},
		{"files", true, false, "one", "two", true},
		{"databases", false, true, "two", "one", false},
	} {
		s, r, m := backupServer(t)
		site := domain(t, "a.test")
		s.backUp(t)
		old := m.users["shop"]
		s.write("/var/www/a.test/public/index.html", "two")
		s.write("/var/www/a.test/public/added.html", "two")
		m.tables["shop"] = map[string]string{"orders": "two", "added": "two"}
		m.definitions["shop"] = map[string]string{"PROCEDURE q": "shop"}
		if _, err := s.resetDatabasePassword(t.Context(), dbRef(t, "a.test", "shop"), quiet); err != nil {
			t.Fatal(err)
		}
		changed := m.users["shop"]
		s.reset()
		m.asRoot = nil

		s.mustRestore(t, RestoreOptions{Site: site, Files: test.files, Databases: test.databases})

		if got := s.read("/var/www/a.test/public/index.html"); got != test.wantFile {
			t.Errorf("%s: file %q", test.name, got)
		}
		if ok, _ := s.exists("/var/www/a.test/public/added.html"); ok == (test.wantFile == "one") {
			t.Errorf("%s: a file that was added since: %v", test.name, ok)
		}
		if got := m.tables["shop"]; got["orders"] != test.wantTable || (got["added"] == "") != (test.wantTable == "one") {
			t.Errorf("%s: tables %q", test.name, got)
		}
		wantDefinition := map[string]string{"one": "PROCEDURE p", "two": "PROCEDURE q"}[test.wantTable]
		if got := m.definitions["shop"]; len(got) != 1 || got[wantDefinition] != "shop" {
			t.Errorf("%s: definitions %q", test.name, got)
		}
		if want := map[bool]string{true: old, false: changed}[test.oldPassword]; m.users["shop"] != want {
			t.Errorf("%s: hash %s, want %s", test.name, m.users["shop"], want)
		}
		// The present state was saved first.
		snaps := r.repos[localAddress].snapshots
		if last := snaps[len(snaps)-1]; last.Reason != api.BackupBeforeRestore || last.files["/files/public/index.html"] != "two" {
			t.Errorf("%s: last snapshot %+v", test.name, last)
		}
		// Nothing of a dump was run as root, and nothing is left.
		for _, statement := range m.asRoot {
			if strings.HasPrefix(statement, "CREATE TABLE") || strings.HasPrefix(statement, "CREATE PROCEDURE") {
				t.Errorf("%s: root has run %s", test.name, statement)
			}
		}
		if len(m.tables) != 1 || len(m.users) != 1 {
			t.Errorf("%s: left: %v, %v", test.name, slices.Collect(maps.Keys(m.tables)), slices.Collect(maps.Keys(m.users)))
		}
		for _, dir := range []string{restoreDir, filesParent} {
			if left, _ := filepath.Glob(s.at(dir + "/*")); len(left) > 0 {
				t.Errorf("%s: left: %q", test.name, left)
			}
		}
		if state := s.status(phpSite(t, "a.test")); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("%s: state %+v", test.name, state)
		}
	}
}

// Whatever fails, and wherever it is cut off, the site is as it was afterwards.
func TestFailedRestoreLeavesTheSiteAsItWas(t *testing.T) {
	const newPool = "/usr/bin/systemctl restart sp-fpm-"
	for name, prepare := range map[string]func(*server, *fakeRestic, *mariaServer){
		"the repository does not answer": func(_ *server, r *fakeRestic, _ *mariaServer) { r.fail["dump "+localAddress] = "Fatal: broken pack" },
		"the dump is damaged": func(_ *server, r *fakeRestic, _ *mariaServer) {
			r.repos[localAddress].snapshots[0].files["/databases/shop.sql"] = "CREATE TABLE `orders` = 'evil';\n\n-- Dump completed"
		},
		"the dump wants more than its database": func(_ *server, r *fakeRestic, _ *mariaServer) {
			r.repos[localAddress].snapshots[0].files["/databases/shop.sql"] = "DROP DATABASE `shop`;\n\n-- Dump completed"
		},
		"the import fails":            func(_ *server, _ *fakeRestic, m *mariaServer) { m.fail = "CREATE TABLE `orders`" },
		"the files cannot be written": func(s *server, _ *fakeRestic, _ *mariaServer) { s.fail["fsop extract"] = "fsop: disk full" },
		"the site does not stop":      func(s *server, _ *fakeRestic, _ *mariaServer) { s.fail["systemctl stop sp-fpm-"] = "no" },
		"the tables cannot move":      func(_ *server, _ *fakeRestic, m *mariaServer) { m.fail = "`sp-new-shop`.`orders` TO" },
		"the routines are refused":    func(_ *server, _ *fakeRestic, m *mariaServer) { m.fail = "CREATE PROCEDURE p" },
		"PHP does not start":          func(s *server, _ *fakeRestic, _ *mariaServer) { s.fail[newPool] = "no" },
	} {
		s, r, m := backupServer(t)
		s.backUp(t)
		s.write("/var/www/a.test/public/index.html", "two")
		m.tables["shop"] = map[string]string{"orders": "two", "added": "two"}
		m.definitions["shop"] = map[string]string{"PROCEDURE q": "shop"}
		before := siteContent(t, s, m)
		prepare(s, r, m)
		s.failOnce = true // or it could not be undone
		err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet)
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if !strings.Contains(err.Error(), "as it was before") && !strings.Contains(err.Error(), "nothing was restored") {
			// MariaDB keeps failing, so it could not be undone at once.
			if m.fail == "" || !strings.Contains(err.Error(), "again all the time") {
				t.Errorf("%s: %v", name, err)
			}
			m.fail = ""
			if err := s.finishRestores(t.Context()); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		if after := siteContent(t, s, m); after != before {
			t.Errorf("%s: before\n%s\nafter\n%s", name, before, after)
		}
		if journal, err := s.loadJournal(domain(t, "a.test")); journal != nil || err != nil {
			t.Errorf("%s: journal %+v, %v", name, journal, err)
		}
	}
}

// cutOff makes the restore stop as if its process was killed, before the program with
// this command line runs for the nth time.
type cutOff struct{}

// TestRestoreSurvivesACrash cuts a restore off before every single program that it
// runs. Afterwards the agent has to bring the site into one of the two states.
func TestRestoreSurvivesACrash(t *testing.T) {
	newState := ""
	for n := 1; ; n++ {
		s, _, m := backupServer(t)
		s.backUp(t)
		s.write("/var/www/a.test/public/index.html", "two")
		m.tables["shop"] = map[string]string{"orders": "two", "added": "two"}
		m.definitions["shop"] = map[string]string{"PROCEDURE q": "shop"}
		before := siteContent(t, s, m)
		calls, last := 0, ""
		s.before = func(line string) {
			// restic runs next to the program that reads what it writes, so that one
			// is enough.
			if strings.Contains(line, resticProgram) {
				return
			}
			if calls++; calls == n {
				last = line
				panic(cutOff{})
			}
		}
		done := func() (done bool) {
			defer func() {
				if v := recover(); v != nil {
					if _, ok := v.(cutOff); !ok {
						panic(v)
					}
				}
			}()
			s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
			return true
		}()
		s.before = nil
		if done {
			if n < 20 {
				t.Errorf("the restore has run only %d programs", n)
			}
			return
		}
		// What ends with the process.
		s.restoring = ident.Domain{}
		s.busy = ident.Domain{}

		if err := s.finishRestores(t.Context()); err != nil {
			t.Errorf("before %q: %v", last, err)
		}
		after := siteContent(t, s, m)
		if strings.Contains(after, "index.html: one") {
			if newState == "" {
				newState = after
			}
			if withoutHash(after) != withoutHash(newState) {
				t.Errorf("before %q: a mixture:\n%s", last, after)
			}
		} else if after != before {
			t.Errorf("before %q: before\n%s\nafter\n%s", last, before, after)
		}
		if state := s.status(phpSite(t, "a.test")); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("before %q: state %+v", last, state)
		}
	}
}

// withoutHash leaves out passwords, which every server makes up anew.
func withoutHash(content string) string {
	return regexp.MustCompile(`\*[0-9A-F]{40}`).ReplaceAllString(content, "HASH")
}

func TestInterruptedRestoreLocksTheSite(t *testing.T) {
	s, _, _ := backupServer(t)
	site := domain(t, "a.test")
	j := &restoreJournal{Site: site, Phase: phaseReplacing}
	if err := s.beginJournal(j); err != nil {
		t.Fatal(err)
	}
	_, err := s.applySite(t.Context(), phpSite(t, "a.test"), quiet)
	wantErr(t, err, rpc.CodeConflict)
	_, err = s.resetDatabasePassword(t.Context(), dbRef(t, "a.test", "shop"), quiet)
	wantErr(t, err, rpc.CodeConflict)
	if list, err := s.listSites(t.Context(), api.SiteListQuery{}, quiet); err != nil || len(list.Sites) != 0 {
		t.Errorf("list = %+v, %v", list, err)
	}
	if state := s.status(phpSite(t, "a.test")); state.Attention == "" {
		t.Error("nothing says that a restore was cut off")
	}
	if err := s.finishRestores(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.apply(phpSite(t, "a.test"))
}

func TestRestoreOfADeletedSite(t *testing.T) {
	s, r, m := backupServer(t)
	spec := phpSite(t, "a.test")
	s.write("/etc/cron.d/.placeholder", "")
	s.mustApplyCron(spec, cronJob(t, 7, "0 3 * * *", "php artisan", true))
	s.backUp(t)
	hash := m.users["shop"]
	if err := s.DeleteSite(t.Context(), spec.Domain, true, quiet); err != nil {
		t.Fatal(err)
	}
	if len(m.tables) > 0 || len(m.users) > 0 {
		t.Fatalf("left: %v %v", m.tables, m.users)
	}
	if list := s.backups(t, ""); len(list.Deleted) != 1 || list.Deleted[0].Domain != spec.Domain {
		t.Errorf("deleted = %+v", list.Deleted)
	}
	wantErr(t, s.Restore(t.Context(), RestoreOptions{Site: spec.Domain, Files: true}, quiet), rpc.CodeConflict)

	// A failure at the end leaves nothing.
	m.fail = "CREATE PROCEDURE p"
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, quiet); err == nil {
		t.Fatal("no error")
	}
	m.fail = ""
	if accts, _ := s.loadAccounts(); len(accts.Users) > 0 || len(m.tables) > 0 || len(m.users) > 0 {
		t.Errorf("left: %v %v %v", accts.Users, m.tables, m.users)
	}

	s.mustRestore(t, RestoreOptions{Site: spec.Domain})
	if got := s.read("/var/www/a.test/public/index.html"); got != "one" {
		t.Errorf("file %q", got)
	}
	if m.tables["shop"]["orders"] != "one" || m.users["shop"] != hash || m.grants["shop"] != "shop" {
		t.Errorf("database: %v %v %v", m.tables, m.users, m.grants)
	}
	list, err := s.listSites(t.Context(), api.SiteListQuery{}, quiet)
	if err != nil || len(list.Sites) != 1 || len(list.Sites[0].CronJobs) != 1 || list.Sites[0].CronJobs[0].ID != 7 {
		t.Errorf("sites = %+v, %v", list, err)
	}
	if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("state = %+v", state)
	}
	_ = r
}

func TestRestoreRefusesForeignThings(t *testing.T) {
	s, r, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	s.backUp(t)
	var other string
	for _, snap := range r.repos[localAddress].snapshots {
		if snap.host == "b.test" {
			other = snap.ID
		}
	}
	// The ID of a snapshot of another site.
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Snapshot: other}, quiet)
	wantErr(t, err, rpc.CodeConflict)
	// A database that is now that of another site.
	if _, err := s.dropDatabase(t.Context(), dbRef(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	s.createDB(t, "b.test", "shop", "shop")
	err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet)
	wantErr(t, err, rpc.CodeConflict)
	// Requests that no form can send.
	for _, req := range []api.BackupRestore{
		{Place: api.BackupLocal, Snapshot: strings.Repeat("a", 64)},
		{Place: "elsewhere", Snapshot: strings.Repeat("a", 64), Files: true},
		{Place: api.BackupLocal, Snapshot: "latest", Files: true},
		{Place: api.BackupLocal, Snapshot: "--help" + strings.Repeat("a", 58), Files: true},
	} {
		req.Site = domain(t, "a.test")
		_, err := s.restoreBackup(t.Context(), req, quiet)
		wantErr(t, err, rpc.CodeInvalid)
	}
}

func TestRestoreFromThePanel(t *testing.T) {
	s, _, _ := backupServer(t)
	s.reset()
	var said []string
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == systemdRun {
			return sysrun.Result{Stdout: "Fetching the files\nThe site was restored\n"}, nil
		}
		return s.handle(c)
	}
	_, err := s.restoreBackup(t.Context(), api.BackupRestore{Site: domain(t, "a.test"), Place: api.BackupLocal, Snapshot: strings.Repeat("ab", 32), Files: true, Databases: true},
		func(line string) { said = append(said, line) })
	if err != nil || !slices.Equal(said, []string{"Fetching the files", "The site was restored"}) {
		t.Errorf("said %q, %v", said, err)
	}
	golden(t, "backup-restore.args", []byte(strings.ReplaceAll(s.lines()[len(s.lines())-1], " --", "\n--")+"\n"))
}

func TestDumpFilter(t *testing.T) {
	long := strings.Repeat("x", 200_000)
	const in = "-- a comment\n" +
		"INSERT INTO `t` VALUES ('CREATE DEFINER=`a`@`b` in a value');\n" +
		"/*!50003 CREATE*/ /*!50017 DEFINER=`shop`@`localhost`*/ /*!50003 TRIGGER t\n" +
		"CREATE DEFINER=`sh``op`@`%` PROCEDURE `p`()\n" +
		"/*!50106 CREATE*/ /*!50117 DEFINER=`shop`@`localhost`*/ /*!50106 EVENT `e`\n" +
		"/*!50013 DEFINER=`shop`@`localhost` SQL SECURITY DEFINER */\n" +
		"ALTER DATABASE `shop` CHARACTER SET latin1;\n" +
		"  CREATE DEFINER=`in`@`side` stays\n"
	const want = "-- a comment\n" +
		"INSERT INTO `t` VALUES ('CREATE DEFINER=`a`@`b` in a value');\n" +
		"/*!50003 CREATE*/ /*!50017*/ /*!50003 TRIGGER t\n" +
		"CREATE PROCEDURE `p`()\n" +
		"/*!50106 CREATE*/ /*!50117*/ /*!50106 EVENT `e`\n" +
		"/*!50013 SQL SECURITY DEFINER */\n" +
		"ALTER DATABASE `sp-new-shop` CHARACTER SET latin1;\n" +
		"  CREATE DEFINER=`in`@`side` stays\n"
	if got := filtered(t, in+long+"\n"+in); got != want+long+"\n"+want {
		t.Errorf("filtered: %.900s", got)
	}
	if got := filtered(t, "no line break"); got != "no line break" {
		t.Errorf("filtered: %q", got)
	}
}

func TestRestoreAll(t *testing.T) {
	s, r, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	s.apply(staticSite(t, "c.test"))
	s.apply(staticSite(t, "d.test"))
	s.backUp(t)
	// c.test was deleted on purpose, a.test and d.test are gone with the old server.
	if err := s.RunBackup(t.Context(), domain(t, "c.test"), api.BackupBeforeDeletion, quiet); err != nil {
		t.Fatal(err)
	}
	r.repos[localAddress].snapshots[len(r.repos[localAddress].snapshots)-1].Time = s.now().Add(1)
	for _, name := range []string{"a.test", "c.test", "d.test"} {
		if err := s.DeleteSite(t.Context(), domain(t, name), true, quiet); err != nil {
			t.Fatal(err)
		}
	}
	var said []string
	if err := s.RestoreAll(t.Context(), "", func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	domains, err := s.siteDomains()
	if err != nil || fmt.Sprint(domains) != "[a.test b.test d.test]" {
		t.Errorf("sites %v, %v\n%s", domains, err, strings.Join(said, "\n"))
	}
	if !strings.Contains(strings.Join(said, "\n"), "2 sites were restored") {
		t.Errorf("said %q", said)
	}
}

func filtered(t *testing.T, dump string) string {
	t.Helper()
	return readAll(t, newDumpFilter(strings.NewReader(dump), "shop", "sp-new-shop", newCounter()))
}

func newCounter() *atomic.Int64 { return new(atomic.Int64) }

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Somebody creates the site in the panel while PHP is installed for the restore.
func TestRestoreDoesNotUndoTheSiteOfSomebodyElse(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	s.backUp(t)
	if err := s.DeleteSite(t.Context(), spec.Domain, true, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.remove("/usr/sbin/php-fpm8.3"); err != nil {
		t.Fatal(err)
	}
	s.ensureRepo = func(context.Context, sysrun.Runner, apt.Repo, rpc.Progress) error { return nil }
	s.install = func(context.Context, sysrun.Runner, rpc.Progress, ...string) error {
		s.write("/usr/sbin/php-fpm8.3", "")
		s.apply(spec)
		s.write("/var/www/a.test/public/index.html", "new")
		return nil
	}
	if err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, quiet); err == nil || !strings.Contains(err.Error(), "created in the meantime") {
		t.Errorf("error = %v", err)
	}
	if got := s.read("/var/www/a.test/public/index.html"); got != "new" {
		t.Errorf("file %q", got)
	}
}
