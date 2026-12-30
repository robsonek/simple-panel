package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	accounts    map[string]string            // hashes, by user@host
	users       map[string]string            // hashes; "" if nobody can log in
	grants      map[string]string            // databases, by user
	charsets    map[string]string

	failDump string
	cutDump  bool
	// fail makes a statement fail that has this in it.
	fail string
	// during is called before each statement.
	during func(statement string) error
	// moved is called after each table of a rename. If MariaDB stopped there, that would be
	// worse than what it promises.
	moved func()
	// asRoot are the statements that were run as root.
	asRoot []string
}

func newMariaServer() *mariaServer {
	return &mariaServer{accounts: map[string]string{}, tables: map[string]map[string]string{}, definitions: map[string]map[string]string{},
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
	accountNames = regexp.MustCompile("`([^`]+)`@`([^`]+)`")
	charsetNames = regexp.MustCompile(`CHARACTER SET (\w+) COLLATE (\w+)`)
)

func (m *mariaServer) run(input string) (string, error) {
	var out strings.Builder
	user, use := "root", ""
	for statement := range strings.SplitSeq(comment.ReplaceAllString(input, ""), ";\n") {
		statement = strings.TrimSpace(statement)
		if m.during != nil {
			if err := m.during(statement); err != nil {
				return out.String(), err
			}
		}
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
		case strings.HasPrefix(statement, "SELECT CONCAT('=', IFNULL(JSON_VALUE"):
			all := literal.FindAllStringSubmatch(statement, -1)
			if hash, ok := m.users[all[len(all)-1][1]]; ok {
				out.WriteString("=" + hash + "\n")
			}
		case strings.HasPrefix(statement, "SELECT Host, JSON_VALUE"):
			for _, account := range slices.Sorted(maps.Keys(m.accounts)) {
				if name, host, _ := strings.Cut(account, "@"); name == literal.FindAllStringSubmatch(statement, -1)[0][1] {
					out.WriteString(host + "\t" + m.accounts[account] + "\n")
				}
			}
		case strings.HasPrefix(statement, "SELECT (SELECT COUNT(*)"):
			fmt.Fprintln(&out, len(m.tables[about])+len(m.definitions[about]))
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
			} else if !strings.Contains(statement, "IF NOT EXISTS") {
				return out.String(), errors.New("ERROR 1007 (HY000) at line 1: Can't create database; database exists")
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
			} else if strings.HasPrefix(statement, "ALTER USER") {
				continue // that is about something else
			}
			// MariaDB creates those that do not exist, also if it reports the others.
			failed := false
			for _, account := range accountNames.FindAllStringSubmatch(statement, -1) {
				if _, exists := m.accounts[account[1]+"@"+account[2]]; exists && strings.HasPrefix(statement, "CREATE USER") {
					failed = failed || !strings.Contains(statement, "IF NOT EXISTS")
					continue
				}
				m.accounts[account[1]+"@"+account[2]], m.users[account[1]] = hash, hash
			}
			if failed {
				return out.String(), errors.New("ERROR 1396 (HY000) at line 1: Operation CREATE USER failed")
			}
		case strings.HasPrefix(statement, "DROP USER"):
			for _, account := range accountNames.FindAllStringSubmatch(statement, -1) {
				delete(m.accounts, account[1]+"@"+account[2])
				if !slices.ContainsFunc(slices.Collect(maps.Keys(m.accounts)), func(other string) bool { return strings.HasPrefix(other, account[1]+"@") }) {
					delete(m.users, account[1])
					delete(m.grants, account[1])
				}
			}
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
				if m.moved != nil {
					m.moved()
				}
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
		if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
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
// Until there is a new backup, the newest one is that of the state which was given up.
func TestARestoredSiteIsBackedUp(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	site := domain(t, "a.test")
	started := func() int {
		n := 0
		for _, line := range s.lines() {
			if strings.HasPrefix(line, systemdRun) && strings.Contains(line, " --no-block ") && strings.HasSuffix(line, " backup run --site=a.test") {
				n++
			}
		}
		s.reset()
		return n
	}
	s.reset()
	s.mustRestore(t, RestoreOptions{Site: site})
	if n := started(); n != 1 {
		t.Errorf("%d backups were started", n)
	}
	// Also if the site was deleted a moment ago.
	if err := s.RunBackup(t.Context(), site, api.BackupBeforeDeletion, quiet); err != nil {
		t.Fatal(err)
	}
	s.mustRestore(t, RestoreOptions{Site: site, WithoutBackup: true})
	if s.aboutToBeDeleted(site, s.now()) {
		t.Error("the backup of the restored site is left out")
	}
	s.reset()
	s.fail["backup run --site=a.test"] = "no room"
	var said []string
	if err := s.Restore(t.Context(), RestoreOptions{Site: site}, func(line string) { said = append(said, line) }); err != nil {
		t.Errorf("the restore fails with its backup: %v", err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "the site was restored, but no backup") || !strings.Contains(text, "sudo simple-panel backup run --site a.test") {
		t.Errorf("said %s", text)
	}
	delete(s.fail, "backup run --site=a.test")
	// This would be one for each site at the same time, and they are as in their newest backup.
	if err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	s.reset()
	if _, err := s.RestoreAll(t.Context(), "", quiet); err != nil {
		t.Fatal(err)
	}
	if n := started(); n != 0 {
		t.Errorf("%d backups were started for all sites", n)
	}
}

// There is nothing that could change places with the new files.
func TestRestoreNeedsTheDirectoryOfTheSite(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	site := domain(t, "a.test")
	home := s.at(siteHome(site))
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	before := s.snapshot()
	for _, o := range []RestoreOptions{{Site: site}, {Site: site, WithoutBackup: true}, {Site: site, Databases: true, WithoutBackup: true}} {
		err := s.Restore(t.Context(), o, quiet)
		wantError(t, err, rpc.CodeConflict, "sudo mkdir /var/www/a.test")
	}
	after := s.snapshot()
	delete(before, backupStatePath)
	delete(after, backupStatePath)
	if !maps.Equal(before, after) {
		t.Error("something was changed")
	}
	if j, err := s.loadJournal(site); err != nil || j != nil {
		t.Errorf("journal %+v, %v", j, err)
	}
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	s.apply(phpSite(t, "a.test"))
	s.mustRestore(t, RestoreOptions{Site: site})
	if got := s.read("/var/www/a.test/public/index.html"); got != "one" {
		t.Errorf("restored %q", got)
	}
}

// However late the directory goes away, the site must not stay in between two states.
func TestADirectoryThatGoesAwayDuringARestore(t *testing.T) {
	for at, back := range map[string]string{"Stopping the site for a moment": "", "Starting the site": "two"} {
		s, _, m := backupServer(t)
		s.backUp(t)
		site := domain(t, "a.test")
		s.write("/var/www/a.test/public/index.html", "two")
		m.tables["shop"] = map[string]string{"orders": "two"}
		err := s.Restore(t.Context(), RestoreOptions{Site: site, WithoutBackup: true}, func(line string) {
			if line == at {
				if err := os.RemoveAll(s.at(siteHome(site))); err != nil {
					t.Fatal(err)
				}
			}
		})
		if err == nil {
			t.Errorf("%s: no error", at)
		}
		if j, err := s.loadJournal(site); err != nil || j != nil {
			t.Errorf("%s: it goes on for ever: %+v, %v", at, j, err)
		}
		if got := m.tables["shop"]["orders"]; got != "two" {
			t.Errorf("%s: tables %q", at, got)
		}
		content, _ := os.ReadFile(s.at("/var/www/a.test/public/index.html"))
		if string(content) != back {
			t.Errorf("%s: the previous file is %q, want %q", at, content, back)
		}
		if state := s.status(phpSite(t, "a.test")); back == "" && !strings.Contains(state.Attention, "sudo mkdir /var/www/a.test") {
			t.Errorf("%s: %+v", at, state)
		}
	}
}

// The page recommends that to whoever must not lose what visitors do during a restore.
func TestADisabledSiteCanBeRestored(t *testing.T) {
	s, _, m := backupServer(t)
	s.backUp(t)
	spec, _, err := s.createdSite(domain(t, "a.test"))
	if err != nil {
		t.Fatal(err)
	}
	spec.Enabled = false
	s.apply(spec)
	s.write("/var/www/a.test/public/index.html", "two")
	m.tables["shop"] = map[string]string{"orders": "two"}
	s.reset()
	s.mustRestore(t, RestoreOptions{Site: spec.Domain})
	if got := s.read("/var/www/a.test/public/index.html"); got != "one" || m.tables["shop"]["orders"] != "one" {
		t.Errorf("file %q, tables %q", got, m.tables["shop"])
	}
	if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, "systemctl start "+fpmUnit(spec.User.String())) || !strings.Contains(s.read(vhostPath(spec.Domain)), "return 503") {
		t.Errorf("the site is enabled: %s", lines)
	}
	spec.Enabled = true
	s.apply(spec)
}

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
		s, r, m := changedShopWithBackups(t)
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

// The power fails right after files and tables have changed places, and the disk with the sites is
// mounted after the agent has started. Without the files, the tables must not go back either.
func TestUndoingWaitsForTheDiskWithTheSites(t *testing.T) {
	s, _, m := changedShopWithBackups(t)
	site := domain(t, "a.test")
	before := siteContent(t, s, m)
	s.killedAt(restartPHP, func() { s.Restore(t.Context(), RestoreOptions{Site: site, WithoutBackup: true}, quiet) })
	if got := s.read("/var/www/a.test/public/index.html"); got != "one" {
		t.Fatalf("killed too early: %q", got)
	}
	disk := s.at(webDir)
	if err := errors.Join(os.Rename(disk, disk+".disk"), os.Mkdir(disk, 0o755)); err != nil {
		t.Fatal(err)
	}
	if err := s.finishRestores(t.Context()); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Errorf("without the disk: %v", err)
	}
	if err := errors.Join(os.Remove(disk), os.Rename(disk+".disk", disk)); err != nil {
		t.Fatal(err)
	}
	if err := s.finishRestores(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after := siteContent(t, s, m); after != before {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}
}

// TestRestoreSurvivesACrash cuts a restore off before every single program that it
// runs. Afterwards the agent has to bring the site into one of the two states.
func TestRestoreSurvivesACrash(t *testing.T) {
	s, r, m := changedShopWithBackups(t)
	before := siteContent(t, s, m)
	var points crashes
	points.watch(t, s, r, m)
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if len(points) < 19 {
		t.Errorf("the restore has run only %d programs", len(points))
	}
	newState := ""
	for _, point := range points {
		s, _, m := point.start(t)
		if err := s.finishRestores(t.Context()); err != nil {
			t.Errorf("before %q: %v", point.line, err)
		}
		after := siteContent(t, s, m)
		if strings.Contains(after, "index.html: one") {
			if newState == "" {
				newState = after
			}
			if after != newState {
				t.Errorf("before %q: a mixture:\n%s", point.line, after)
			}
		} else if after != before {
			t.Errorf("before %q: before\n%s\nafter\n%s", point.line, before, after)
		}
		if state := s.status(phpSite(t, "a.test")); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("before %q: state %+v", point.line, state)
		}
	}
	if newState == "" {
		t.Error("no crash was so late that the restore counts")
	}
}

func TestInterruptedRestoreLocksTheSite(t *testing.T) {
	s, _, _ := backupServer(t)
	site := domain(t, "a.test")
	j := &restoreJournal{Site: site, Phase: phaseReplacing}
	if err := s.beginJournal(t.Context(), j, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err := s.applySite(t.Context(), phpSite(t, "a.test"), quiet)
	wantErr(t, err, rpc.CodeConflict)
	_, err = s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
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
	s, _, m := backupServer(t)
	spec := phpSite(t, "a.test")
	s.write("/etc/cron.d/.placeholder", "")
	s.mustApplyCron(spec, cronJob(t, 7, "0 3 * * *", "php artisan", true))
	s.backUp(t)
	hash := m.users["shop"]
	if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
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
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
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
		if err := s.DeleteSite(t.Context(), domain(t, name), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	var said []string
	if _, err := s.RestoreAll(t.Context(), "", func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	domains, err := s.siteDomains()
	if err != nil || fmt.Sprint(domains) != "[a.test b.test d.test]" {
		t.Errorf("sites %v, %v\n%s", domains, err, strings.Join(said, "\n"))
	}
	if !strings.Contains(strings.Join(said, "\n"), "2 sites were restored") {
		t.Errorf("said %q", said)
	}
	if err := s.DeleteSite(t.Context(), domain(t, "d.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	said = nil
	if _, err := s.RestoreAll(t.Context(), "", func(line string) { said = append(said, line) }); err != nil || !slices.Contains(said, "1 site was restored") {
		t.Errorf("one of them: %v, %q", err, said)
	}
}

func filtered(t *testing.T, dump string) string {
	t.Helper()
	return readAll(t, newDumpFilter(strings.NewReader(dump), "shop", "sp-new-shop", newCounter()))
}

func newCounter() *atomic.Int64 { return new(atomic.Int64) }

// A repository can have been written by somebody else, and a site chooses what its instance of Redis
// answers.
func TestALimitedBufferHasALimit(t *testing.T) {
	for name, fill := range map[string]func(b *limitedBuffer, text string) error{
		"io.Copy": func(b *limitedBuffer, text string) error {
			_, err := io.Copy(b, io.LimitReader(strings.NewReader(text), 1000)) // which has no WriteTo
			return err
		},
		"io.WriteString": func(b *limitedBuffer, text string) error { _, err := io.WriteString(b, text); return err },
	} {
		if err := fill(&limitedBuffer{limit: 10}, "0123456789"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := fill(&limitedBuffer{limit: 10}, "0123456789a"); err == nil {
			t.Errorf("%s: more than the limit fits", name)
		}
	}
}

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Somebody creates the site in the panel while PHP is installed for the restore. Whatever
// becomes of the restore, it is not its site.
func TestRestoreDoesNotUndoTheSiteOfSomebodyElse(t *testing.T) {
	for name, then := range map[string]func(*server) error{
		"it succeeds":  func(s *server) error { s.write("/usr/sbin/php-fpm8.3", ""); return nil },
		"it fails":     func(*server) error { return errors.New("apt has failed") },
		"it is killed": func(*server) error { panic(cutOff{}) },
	} {
		s, _, _ := backupServer(t)
		site := domain(t, "a.test")
		s.backUp(t)
		if err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
		if err := s.remove("/usr/sbin/php-fpm8.3"); err != nil {
			t.Fatal(err)
		}
		s.ensureRepo = func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error { return nil }
		s.install = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
			s.apply(staticSite(t, "a.test"))
			s.write("/var/www/a.test/public/index.html", "new")
			return then(s)
		}
		func() {
			defer func() {
				if v := recover(); v != nil && v != any(cutOff{}) {
					panic(v)
				}
			}()
			if err := s.Restore(t.Context(), RestoreOptions{Site: site}, quiet); err == nil {
				t.Errorf("%s: no error", name)
			}
		}()
		if err := s.finishRestores(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if ok, _ := s.exists("/var/www/a.test/public/index.html"); !ok {
			t.Errorf("%s: the new site is gone", name)
			continue
		}
		if state := s.status(staticSite(t, "a.test")); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("%s: state %+v", name, state)
		}
	}
}

// Until it is removed again, a site that a restore has begun to create belongs to that.
func TestNobodyChangesASiteThatARestoreCreates(t *testing.T) {
	s, _, _ := backupServer(t)
	if err := s.beginJournal(t.Context(), &restoreJournal{Site: domain(t, "a.test"), Phase: phasePreparing, Created: true}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err := s.applySite(t.Context(), phpSite(t, "a.test"), quiet)
	wantErr(t, err, rpc.CodeConflict)
}

// The client of MariaDB reads files if the server asks for that, and a dump can make it
// ask.
func TestAnImportCannotReadFilesOfRoot(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	s.reset()
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	imports := 0
	for _, c := range s.Calls() {
		if !strings.HasPrefix(c.Stdin, "SET SESSION AUTHORIZATION") {
			continue
		}
		imports++
		if !slices.Contains(c.Args, "--skip-local-infile") {
			t.Errorf("LOAD DATA LOCAL is possible: %q", c.Args)
		}
		if c.Path != bubblewrap || slices.Contains(c.Args, "/etc") || slices.Contains(c.Args, "/") || slices.Contains(c.Args, "/proc") {
			t.Errorf("it sees the files of the server: %s %q", c.Path, c.Args)
		}
	}
	if imports < 2 {
		t.Errorf("%d imports", imports)
	}
}

// changedShop is a server with a backup whose site has changed since.
func changedShop(t *testing.T) (*server, *mariaServer, string) {
	t.Helper()
	s, _, m := changedShopWithBackups(t)
	return s, m, siteContent(t, s, m)
}

var withChangedShop made

func changedShopWithBackups(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	return withChangedShop.start(t, func(t *testing.T) (*server, *fakeRestic, *mariaServer) {
		s, r, m := backupServer(t)
		s.backUp(t)
		s.write("/var/www/a.test/public/index.html", "two")
		m.tables["shop"] = map[string]string{"orders": "two", "added": "two"}
		m.definitions["shop"] = map[string]string{"PROCEDURE q": "shop"}
		return s, r, m
	})
}

const restartPHP = "/usr/bin/systemctl restart sp-fpm-"

// MariaDB refuses a view that root had made, or PHP did not start before either. That must
// not keep the site from coming back, nor from being repaired.
func TestUndoingGoesAsFarAsItCan(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*server, *mariaServer)
		reason  string
	}{
		"definitions": {func(s *server, m *mariaServer) { s.failOnce, m.fail = true, "CREATE PROCEDURE q" }, "sudo cat /var/lib/simple-panel/backup/kept/shop-20261223-100000.sql | mariadb --sandbox --binary-mode --skip-local-infile --force --user=shop --password shop"},
		"start":       {func(*server, *mariaServer) {}, "PHP-FPM does not start"},
	} {
		s, m, before := changedShop(t)
		s.fail[restartPHP] = "no"
		test.prepare(s, m)
		err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
		if err == nil || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("%s: error %v", name, err)
		}
		if journal, err := s.loadJournal(domain(t, "a.test")); journal != nil || err != nil {
			t.Errorf("%s: the restore does not end: %+v, %v", name, journal, err)
		}
		after := siteContent(t, s, m)
		if name == "definitions" {
			before = strings.Replace(before, "map[PROCEDURE q:shop]", "map[]", 1)
			kept, _ := filepath.Glob(s.at(backupVarDir + "/kept/*.sql"))
			if len(kept) != 1 || !strings.Contains(s.read(strings.TrimPrefix(kept[0], s.root)), "PROCEDURE q") {
				t.Errorf("the definitions are lost: %q", kept)
			}
		}
		if after != before {
			t.Errorf("%s: before\n%s\nafter\n%s", name, before, after)
		}
		if state := s.status(phpSite(t, "a.test")); !strings.Contains(state.Attention, test.reason) || !strings.Contains(state.Attention, "Apply the settings of the site again") {
			t.Errorf("%s: attention %q", name, state.Attention)
		}
		clear(s.fail)
		m.fail = ""
		s.apply(phpSite(t, "a.test"))
		if state := s.status(phpSite(t, "a.test")); len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("%s: after it was applied: %+v", name, state)
		}
		s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test")})
		if err := s.delete(phpSite(t, "a.test")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// interrupted is a server on which a restore was cut off right before PHP is started: the
// files and the database are those of the backup.
func interruptedRestore(t *testing.T) (*server, *mariaServer, string) {
	t.Helper()
	s, _, m := withInterruptedRestore.start(t, interruptRestore)
	return s, m, beforeInterruptedRestore[year2000()]
}

var (
	withInterruptedRestore   made
	beforeInterruptedRestore [2]string // what undoing has to bring back, see siteContent
)

func interruptRestore(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	s, r, m := changedShopWithBackups(t)
	beforeInterruptedRestore[year2000()] = siteContent(t, s, m)
	s.before = func(line string) {
		if strings.Contains(line, restartPHP) {
			panic(cutOff{})
		}
	}
	crash(func() { s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}) })
	s.before = nil
	afterCrash(s)
	if s.read("/var/www/a.test/public/index.html") != "one" || m.tables["shop"]["orders"] != "one" {
		t.Fatal("the restore was cut off too early")
	}
	return s, r, m
}

// crash reports whether f was cut off.
func crash(f func()) (cut bool) {
	defer func() {
		if v := recover(); v != nil {
			if _, cut = v.(cutOff); !cut {
				panic(v)
			}
		}
	}()
	f()
	return false
}

// afterCrash forgets what ends with a process.
func afterCrash(s *server) {
	s.busy = ident.Domain{}
}

// putBackAgain makes the agent finish and compares the site with what it was.
func putBackAgain(t *testing.T, name string, s *server, m *mariaServer, before string) {
	t.Helper()
	if err := s.finishRestores(t.Context()); err != nil {
		t.Errorf("%s: %v", name, err)
	}
	if journal, err := s.loadJournal(domain(t, "a.test")); journal != nil || err != nil {
		t.Errorf("%s: journal %+v, %v", name, journal, err)
	}
	if after := siteContent(t, s, m); after != before {
		t.Errorf("%s: before\n%s\nafter\n%s", name, before, after)
	}
	if state := s.status(phpSite(t, "a.test")); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("%s: state %+v", name, state)
	}
}

// A database that was deleted and created again since the restore is another one, although it has the name.
func TestUndoingLeavesADatabaseThatWasCreatedAgain(t *testing.T) {
	s, m, _ := interruptedRestore(t)
	dbs, err := s.loadDatabases()
	if err != nil {
		t.Fatal(err)
	}
	db := dbs.Databases["shop"]
	db.ID = "another"
	dbs.Databases["shop"] = db
	s.mustDo(s.saveDatabases(dbs))
	m.tables["shop"] = map[string]string{"orders": "of the new one"}
	if err := s.finishRestores(t.Context()); err == nil || !strings.Contains(err.Error(), "was created again, so it stays as it is") {
		t.Errorf("error %v", err)
	}
	if !maps.Equal(m.tables["shop"], map[string]string{"orders": "of the new one"}) {
		t.Errorf("the new one has %v", m.tables["shop"])
	}
}

// As long as not all tables are back, the site stays off: its older files would run on
// newer tables or the other way round. Whatever happens to the database meanwhile, the
// next attempt succeeds.
func TestUndoingWaitsForMariaDB(t *testing.T) {
	s, m, before := interruptedRestore(t)
	s.running[fpmUnit(ident.DeriveSiteUser(domain(t, "a.test")).String())+".service"] = true // as after a start of the server
	m.fail = "RENAME TABLE"
	for range 2 {
		if err := s.finishRestores(t.Context()); err == nil {
			t.Fatal("no error although the tables are not back")
		}
		if s.running[fpmUnit(ident.DeriveSiteUser(domain(t, "a.test")).String())+".service"] {
			t.Error("the site runs on a mixture")
		}
		if got := s.read("/var/www/a.test/public/index.html"); got != "two" {
			t.Errorf("the files are not back: %q", got)
		}
	}
	// Somebody was faster than the agent, for example over SSH.
	delete(m.tables["shop"], "orders")            // that the backup had
	m.tables["shop"]["added"] = "mixture"         // that also the previous database has
	m.tables["shop"]["fresh"] = "mixture"         // that nobody had
	m.definitions["shop"]["PROCEDURE q"] = "shop" // in the way
	m.fail = ""
	putBackAgain(t, "after changes", s, m, before)
}

// Until the undo is through, the panel says what is off and what may be in the way, also if
// the site is marked for another reason.
func TestThePanelSaysWhyASiteStaysOff(t *testing.T) {
	s, m, _ := interruptedRestore(t)
	m.fail = "RENAME TABLE"
	s.fail["systemctl stop sp-fpm-"] = "no"
	s.running[fpmUnit(ident.DeriveSiteUser(domain(t, "a.test")).String())+".service"] = true
	if err := s.finishRestores(t.Context()); err == nil {
		t.Fatal("no error although the tables are not back")
	}
	if kind, err := s.unfinished("a.test"); kind != markApply || err != nil {
		t.Fatalf("mark %q, %v", kind, err)
	}
	state := s.status(phpSite(t, "a.test"))
	for _, want := range []string{"files and tables are back", "static files", "sudo systemctl start mariadb"} {
		if !strings.Contains(state.Attention, want) {
			t.Errorf("%q is missing in %q", want, state.Attention)
		}
	}
	if strings.Contains(state.Attention, "Apply the settings of the site again") || !state.Exists {
		t.Errorf("state %+v", state)
	}
	// A deletion that has begun is the thing to finish.
	if err := s.mark("a.test", markDelete); err != nil {
		t.Fatal(err)
	}
	if state := s.status(phpSite(t, "a.test")); !state.Deleting || !strings.Contains(state.Attention, "Delete the site again") {
		t.Errorf("state %+v", state)
	}

	// A site that the restore creates has no previous files.
	s, _, _ = backupServer(t)
	if err := s.beginJournal(t.Context(), &restoreJournal{Site: domain(t, "new.test"), Phase: phasePreparing, Created: true}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if state := s.status(phpSite(t, "new.test")); state.Attention == "" || strings.Contains(state.Attention, "are back") {
		t.Errorf("attention %q", state.Attention)
	}
}

// What somebody has changed by hand goes with a restore, as its question says and the job for each file. If the restore fails after
// that, it stays gone, and all else is as before.
func TestARestoreThatFailsAfterItHasReplacedAFile(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	s.backUp(t)
	s.write("/var/www/a.test/public/index.html", "two")
	path := reloadSocketPath(spec.User.String())
	was := s.read(path)
	s.write(path, was+"# mine\n")
	s.before = func(line string) {
		if strings.HasSuffix(line, "sp-status-"+spec.User.String()+".socket") && s.read(path) == was { // after the files of the site
			s.before = nil
			s.failOnce, s.fail["sp-status-"+spec.User.String()+".socket"] = true, "no"
		}
	}
	var said []string
	err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain, Files: true, Databases: true, WithoutBackup: true}, func(line string) { said = append(said, line) })
	if err == nil || !strings.Contains(err.Error(), "The site is as it was before") {
		t.Fatalf("%v", err)
	}
	if !slices.Contains(said, "Replacing what somebody has changed by hand in "+path) || s.read(path) != was || s.read("/var/www/a.test/public/index.html") != "two" {
		t.Errorf("said %q, it has\n%s", said, s.read(path))
	}
	if state := s.status(spec); len(state.Drift)+len(state.ByHand) > 0 || state.Attention != "" {
		t.Errorf("%+v", state)
	}
}

// If root drops "sp-new-NAME" by hand before any table has moved, the tables in the present
// database are still the previous ones, although nothing waits in the other.
func TestUndoingKeepsTablesThatNeverMoved(t *testing.T) {
	for _, at := range []string{"CREATE DATABASE IF NOT EXISTS `sp-old-shop`", "RENAME TABLE"} {
		s, m, before := changedShop(t)
		m.during = func(statement string) error {
			if strings.HasPrefix(statement, at) {
				panic(cutOff{})
			}
			return nil
		}
		if !crash(func() { s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet) }) {
			t.Fatalf("%s: not cut off", at)
		}
		m.during = nil
		afterCrash(s)
		delete(m.tables, "sp-new-shop")
		delete(m.definitions, "sp-new-shop")
		delete(m.charsets, "sp-new-shop")
		putBackAgain(t, "before "+at, s, m, before)
	}
}

// Nothing waits in "sp-old-NAME" either if the database had no tables.
func TestUndoingEmptiesADatabaseThatWasEmpty(t *testing.T) {
	s, m, _ := changedShop(t)
	m.tables["shop"] = map[string]string{}
	before := siteContent(t, s, m)
	s.before = func(line string) {
		if strings.Contains(line, restartPHP) {
			panic(cutOff{})
		}
	}
	if !crash(func() { s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}) }) || len(m.tables["shop"]) == 0 {
		t.Fatal("cut off too early")
	}
	s.before = nil
	afterCrash(s)
	putBackAgain(t, "an empty database", s, m, before)
}

// Both renames are cut off after every single table, and somebody creates tables with the
// names of those that are on their way.
func TestUndoingNeedsNoAtomicRename(t *testing.T) {
	s, r, m := changedShopWithBackups(t)
	m.tables["shop"]["third"] = "two"
	before := siteContent(t, s, m)
	s.fail[restartPHP], s.failOnce = "no", true
	var points []*image
	m.moved = func() { points = append(points, imageOf(t, s, r, m)) }
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet); err == nil {
		t.Fatal("no error")
	}
	if len(points) < 7 {
		t.Errorf("only %d tables have moved", len(points))
	}
	for n, point := range points {
		s, _, m := point.start(t)
		for table := range m.tables["sp-old-shop"] {
			if m.tables["shop"][table] == "" {
				m.tables["shop"][table] = "stray"
			}
		}
		putBackAgain(t, fmt.Sprintf("after %d tables", n+1), s, m, before)
	}
}

// TestUndoingSurvivesACrash cuts undoing off before every single program that it runs.
func TestUndoingSurvivesACrash(t *testing.T) {
	s, r, m := withInterruptedRestore.start(t, interruptRestore)
	var points crashes
	points.watch(t, s, r, m)
	if err := s.finishRestores(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(points) < 14 {
		t.Errorf("undoing has run only %d programs", len(points))
	}
	for _, point := range points {
		s, _, m := point.start(t)
		putBackAgain(t, "before "+point.line, s, m, beforeInterruptedRestore[year2000()])
	}
}

// The agent is restarted, or MariaDB goes, while a restore is being undone. That says
// nothing about the site.
func TestAnInterruptedUndoIsTriedAgain(t *testing.T) {
	for name, interrupt := range map[string]func(s *server, m *mariaServer, cancel func()){
		"cancelled during the definitions": func(_ *server, m *mariaServer, cancel func()) {
			m.during = func(statement string) error {
				if strings.HasPrefix(statement, "CREATE PROCEDURE q") {
					cancel()
					return errors.New("killed")
				}
				return nil
			}
		},
		"MariaDB goes during the definitions": func(_ *server, m *mariaServer, _ func()) {
			m.during = func(statement string) error {
				if strings.HasPrefix(statement, "CREATE PROCEDURE q") {
					return errors.New("ERROR 2013 (HY000) at line 5: Lost connection to server during query")
				}
				return nil
			}
		},
		"MariaDB shuts down during the definitions": func(_ *server, m *mariaServer, _ func()) {
			m.during = func(statement string) error {
				if strings.HasPrefix(statement, "CREATE PROCEDURE q") {
					return errors.New("ERROR 1053 (08S01) at line 5: Server shutdown in progress")
				}
				return nil
			}
		},
		"cancelled before the start": func(s *server, _ *mariaServer, cancel func()) {
			s.fail[restartPHP] = "killed"
			s.before = func(line string) {
				if strings.Contains(line, restartPHP) {
					cancel()
				}
			}
		},
		"the server shuts down": func(s *server, _ *mariaServer, _ func()) {
			s.fail[restartPHP], s.stopping = "Transaction is destructive", true
		},
	} {
		s, m, before := interruptedRestore(t)
		ctx, cancel := context.WithCancel(t.Context())
		interrupt(s, m, cancel)
		if err := s.finishRestores(ctx); err == nil {
			t.Errorf("%s: the undo counts as finished", name)
		}
		cancel()
		s.before, m.during, s.stopping = nil, nil, false
		clear(s.fail)
		putBackAgain(t, name, s, m, before)
	}
}

// PHP that did not stop is still in the directory that is about to be deleted.
func TestASiteThatDidNotStopIsRestartedAfterTheUndo(t *testing.T) {
	s, _, _ := interruptedRestore(t)
	s.fail["systemctl stop sp-fpm-"], s.failOnce = "no", true
	s.running[fpmUnit(ident.DeriveSiteUser(domain(t, "a.test")).String())+".service"] = true
	s.reset()
	if err := s.finishRestores(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, restartPHP) }) {
		t.Errorf("PHP was not restarted: %q", s.lines())
	}
	if state := s.status(phpSite(t, "a.test")); !strings.Contains(state.Attention, "did not stop") {
		t.Errorf("attention %q", state.Attention)
	}
}

// Root did not want to wait for the undo and has begun to delete the site.
func TestUndoingLeavesADeletionAlone(t *testing.T) {
	s, _, _ := interruptedRestore(t)
	if err := s.mark("a.test", markDelete); err != nil {
		t.Fatal(err)
	}
	s.reset()
	if err := s.finishRestores(t.Context()); err != nil {
		t.Error(err)
	}
	if kind, err := s.unfinished("a.test"); kind != markDelete || err != nil {
		t.Errorf("mark %q, %v", kind, err)
	}
	if lines := s.lines(); len(lines) > 0 {
		t.Errorf("programs: %q", lines)
	}
	if err := s.delete(phpSite(t, "a.test")); err != nil {
		t.Error(err)
	}
	if left, _ := filepath.Glob(s.at(restoreDir + "/*")); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

// The previous tables are the ones that visitors have filled. Nothing drops them silently.
func TestDeletionTellsWhereTheTablesAre(t *testing.T) {
	s, m, _ := interruptedRestore(t)
	m.fail = "RENAME TABLE"
	site := domain(t, "a.test")
	if err := s.DeleteSite(t.Context(), site, DeleteOptions{}, quiet); err == nil || !strings.Contains(err.Error(), "--without-backup") {
		t.Errorf("deletion with a backup of a mixture: %v", err)
	}
	err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet)
	if err == nil || !strings.Contains(err.Error(), "sp-old-shop") || !strings.Contains(err.Error(), "mariadb-dump") {
		t.Errorf("deletion without a backup: %v", err)
	}
	if m.tables["sp-old-shop"]["orders"] != "two" {
		t.Error("the tables are gone")
	}
	if err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true, DropPreviousTables: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if len(m.tables) > 0 || len(m.users) > 0 {
		t.Errorf("left: %v %v", m.tables, m.users)
	}
	for _, dir := range []string{restoreDir, filesParent} {
		if left, _ := filepath.Glob(s.at(dir + "/*")); len(left) > 0 {
			t.Errorf("left: %q", left)
		}
	}
	if err := s.finishRestores(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestADeletedDatabaseComesBackAlone(t *testing.T) {
	s, _, m := backupServer(t)
	s.backUp(t)
	hash := m.users["shop"]
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Databases: true})
	if m.tables["shop"]["orders"] != "one" || m.users["shop"] != hash || m.grants["shop"] != "shop" {
		t.Errorf("%v %v %v", m.tables, m.users, m.grants)
	}
}

func TestRestoreTellsWhichPlaceIsSilent(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	s.backUp(t)
	r.fail["cat "+remote] = "Fatal: the network is down"
	var said []string
	tell := func(line string) { said = append(said, line) }
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, tell); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "Warning") || !strings.Contains(text, "newer backup") || !strings.Contains(text, "the network is down") {
		t.Errorf("said %s", text)
	}
	said = nil
	_, err := s.RestoreAll(t.Context(), "", tell)
	if err == nil || !strings.Contains(err.Error(), "the remote repository") {
		t.Errorf("restore --all: %v", err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "Warning: the remote repository") {
		t.Errorf("said %s", text)
	}
}

// Deleting the previous files of a large site takes long. Others must not wait for it.
func TestRestoreFreesTheServerBeforeItCleansUp(t *testing.T) {
	s, _, _ := changedShop(t)
	cleaned, synced := false, false
	s.before = func(line string) {
		j, err := s.loadJournal(domain(t, "a.test"))
		if err != nil || j == nil {
			return
		}
		if strings.Contains(line, "/usr/bin/sync") && j.Phase == phaseReplacing && s.read("/var/www/a.test/public/index.html") == "one" {
			synced = true
		}
		if !strings.HasPrefix(line, "/usr/bin/rm") || j.Phase != phaseDone {
			return
		}
		cleaned = true
		if !synced {
			t.Error("the exchange may not be on the disk yet, and the previous files go")
		}
		release, err := s.acquireWithin(t.Context(), changeLock, time.Millisecond)
		if err != nil {
			t.Errorf("the cleanup keeps others waiting: %v", err)
			return
		}
		release()
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if !cleaned {
		t.Error("nothing was cleaned up")
	}
}

// If something else changes the server at the end of a restore, nobody waits for that: it has worked, and the agent deletes the
// previous files later.
func TestTheEndOfARestoreDoesNotWait(t *testing.T) {
	inBubble(t, "another one has the lock", func(t *testing.T) {
		s, _, _ := changedShop(t)
		site := domain(t, "a.test")
		var release func()
		write := s.Agent.write
		s.Agent.write = func(path string, data []byte, mode os.FileMode, uid, gid int) error {
			if release == nil && filepath.Base(path) == journalFile && strings.Contains(string(data), `"`+phaseDone+`"`) {
				// The restore has the lock itself at this moment. With another file in its place, it is taken as soon as that ends.
				err := os.Remove(s.at(changeLock))
				if err == nil {
					release, err = s.acquire(t.Context(), changeLock)
				}
				if err != nil {
					t.Error(err)
				}
			}
			return write(path, data, mode, uid, gid)
		}
		began := time.Now()
		s.mustRestore(t, RestoreOptions{Site: site, WithoutBackup: true})
		if waited := time.Since(began); release == nil || waited > time.Minute {
			t.Fatalf("it has waited for %s", waited)
		}
		check := func(when string, left bool) {
			t.Helper()
			if there, err := s.exists(newFiles(site)); err != nil || there != left {
				t.Errorf("%s, the previous files are there: %t, %v", when, there, err)
			}
			state, err := s.loadBackupState()
			if last := state.Restores[site.String()]; err != nil || last.Ended.IsZero() || last.Error != "" {
				t.Errorf("%s, the owner reads %+v, %v", when, last, err)
			}
			if got := s.read("/var/www/a.test/public/index.html"); got != "one" {
				t.Errorf("%s, the site has %q", when, got)
			}
		}
		check("at the end", true)
		release()
		s.mustDo(s.finishRestores(t.Context()))
		check("later", false)
		if j, err := s.loadJournal(site); j != nil || err != nil {
			t.Errorf("the journal is left: %v", err)
		}
	})
}

// A proxy that could not start afterwards is refused at once, with the reason, instead of
// being restored and undone.
// What a new server refuses a new site, a site from a backup has had all the time.
func TestARestoredSiteKeepsItsTarget(t *testing.T) {
	s, _, _ := backupServer(t)
	s.write(reservedPorts, "\n")
	spec := proxySite(t, "app.test", "http://127.0.0.1:40000")
	s.apply(spec)
	s.backUp(t)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	s.write(portRange, "32768\t60999\n")
	if _, err := s.applySite(t.Context(), spec, quiet); err == nil {
		t.Error("a new site got such a target")
	}
	s.mustRestore(t, RestoreOptions{Site: spec.Domain})
	if state := s.status(spec); !state.Exists || len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "port 40000") {
		t.Errorf("state %+v", state)
	}
	if got := s.read(reservedPorts); got != "40000\n" {
		t.Errorf("reserved %q", got)
	}
}

func TestRestoredDatabasesShareTheConnectionsOfTheSite(t *testing.T) {
	s, _, m := backupServer(t)
	spec := phpSite(t, "a.test")
	s.createDB(t, "a.test", "blog", "blog")
	s.createDB(t, "a.test", "wiki", "wiki")
	hash := m.users["blog"]
	s.backUp(t)
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	m.asRoot = nil
	s.mustRestore(t, RestoreOptions{Site: spec.Domain})
	last := ""
	for _, statement := range m.asRoot {
		if strings.Contains(statement, "MAX_USER_CONNECTIONS") {
			last = statement
		}
	}
	for _, want := range []string{"`blog`", "`shop`", "`wiki`", "MAX_USER_CONNECTIONS 66"} {
		if !strings.Contains(last, want) {
			t.Errorf("the limits end with %q, without %s", last, want)
		}
	}
	if m.users["blog"] != hash {
		t.Errorf("the password %q became %q", hash, m.users["blog"])
	}
}

// The order of a certificate takes minutes. The site is back before that, and others can work.
func TestARestoredSiteGetsItsCertificateInTheEnd(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := leSite(t, "le.test")
	s.lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no answer") }
	s.apply(spec)
	s.backUp(t)
	restore := func() (asked int) {
		s.lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
			asked++
			release, err := s.acquireWithin(t.Context(), changeLock, time.Second)
			if err != nil {
				t.Error("nothing else can change the server")
			} else {
				release()
			}
			if got := s.backups(t, "le.test").LastRestore; got == nil || got.Ended.IsZero() || got.Error != "" {
				t.Errorf("the restore: %+v", got)
			}
			return nil, errors.New("no answer")
		}
		s.mustRestore(t, RestoreOptions{Site: spec.Domain})
		return asked
	}
	if asked := restore(); asked > 0 {
		t.Error("a site that was here has asked for a certificate")
	}
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if asked := restore(); asked == 0 {
		t.Error("nobody has asked for a certificate")
	}
}

func TestRestoreOfAProxyNeedsANameServer(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := proxySite(t, "name.test", "http://app.example.com")
	s.apply(spec)
	s.backUp(t)
	s.write("/etc/resolv.conf", "nameserver 169.254.169.254\n")
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	refused := func(when string) {
		t.Helper()
		before := s.snapshot()
		s.reset()
		err := s.Restore(t.Context(), RestoreOptions{Site: spec.Domain}, quiet)
		wantErr(t, err, rpc.CodeConflict)
		if err == nil || !strings.Contains(err.Error(), "resolv.conf") {
			t.Errorf("%s: error %v", when, err)
		}
		if slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, " backup ") }) || !maps.Equal(before, s.snapshot()) {
			t.Errorf("%s: something was done", when)
		}
	}
	refused("a site that is here")
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	refused("a site that is not here")
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\n")
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	s.mustRestore(t, RestoreOptions{Site: spec.Domain})
	if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("state %+v", state)
	}
}

// Sites are restored with everything that this version keeps about them, and one that it
// does not accept any more does not stop the others.
func TestRestoreAllWithWhatIsNew(t *testing.T) {
	s, r, _ := backupServer(t)
	locked := staticSite(t, "locked.test")
	locked.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: someHash}
	named, metadata := proxySite(t, "name.test", "http://app.example.com"), proxySite(t, "old.test", "http://[fd00:ec2::1]:80")
	for _, spec := range []api.SiteSpec{locked, named, metadata} {
		s.apply(spec)
	}
	s.backUp(t)
	// One that the panel does not accept.
	changed := 0
	for _, snap := range r.repos[localAddress].snapshots {
		if record := snap.files[sandboxRecord]; snap.host == "old.test" {
			snap.files[sandboxRecord] = strings.ReplaceAll(record, "fd00:ec2::1]", "fd00:ec2::254]")
			if snap.files[sandboxRecord] != record {
				changed++
			}
		}
	}
	if changed != 1 {
		t.Fatalf("%d records were changed", changed)
	}
	want := map[string]string{}
	for _, spec := range []api.SiteSpec{locked, named} {
		want[vhostPath(spec.Domain)] = s.read(vhostPath(spec.Domain))
	}
	for _, spec := range []api.SiteSpec{locked, named, metadata} {
		if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(s.at(passwordDir)); err != nil { // somebody has deleted it
		t.Fatal(err)
	}
	_, err := s.RestoreAll(t.Context(), "", quiet)
	if err == nil || !strings.Contains(err.Error(), "not restored: old.test.") {
		t.Errorf("error %v", err)
	}
	for path, content := range want {
		if got := s.read(path); got != content || !strings.Contains(got, "limit_conn site_requests ") {
			t.Errorf("%s:\n%s", path, got)
		}
	}
	if got := s.read(passwordPath(locked.Domain)); got != "bob:"+someHash+"\n" {
		t.Errorf("password file %q", got)
	}
	for _, spec := range []api.SiteSpec{locked, named} {
		if state := s.status(spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("%s: %+v", spec.Domain, state)
		}
	}
}
