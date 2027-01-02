package agent

import (
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// The value comes from a test of PostgreSQL itself: the password "pencil" of RFC 7677, with its salt.
func TestScramVerifier(t *testing.T) {
	got, err := scramWith("pencil", []byte{0x5b, 0x6d, 0x99, 0x68, 0x9d, 0x12, 0x35, 0x8e, 0xec, 0xa0, 0x4b, 0x14, 0x12, 0x36, 0xfa, 0x81})
	if want := "SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$WG5d8oPm3OtcPnkdi4Uo7BkeZkBFzpcXkuLmtbsT4qY=:wfPLwcE6nTWhTAmQ7tl2KeoiWGPlZqQxSrmfPwDl2dU="; err != nil || got != want {
		t.Errorf("%s, %v\nwant %s", got, err, want)
	}
	one, _ := scramVerifier("x")
	other, _ := scramVerifier("x")
	if one == other {
		t.Error("the salt is always the same")
	}
}

func TestADatabaseInPostgres(t *testing.T) {
	s, p := pgSites(t)
	password := s.mustCreatePG("a.test", "shop", "clerk")
	s.wantPG("after the creation", "shop", "clerk")
	for _, c := range s.Calls() {
		if text := c.Path + strings.Join(c.Args, " ") + strings.Join(c.Env, " ") + c.Stdin; strings.Contains(text, password) {
			t.Errorf("the password is in %s", text)
		}
	}
	s.nowhere(t, password)
	if said := s.statements(); changes(said) {
		t.Errorf("MariaDB was changed: %s", said)
	}

	// Another password: whoever is connected is out, and the database stays as it is.
	p().databases["shop"].size, p().databases["shop"].open = 9000000, true // somebody has let everybody in
	before := p().roles["clerk"].password
	p().ended = nil
	reset := s.dbReset(t, "a.test", "shop")
	s.reset()
	if _, err := s.resetDatabasePassword(t.Context(), reset, quiet); err != nil {
		t.Fatal(err)
	}
	if p().roles["clerk"].password == before || !slices.Equal(p().ended, []string{"clerk"}) || p().databases["shop"].size != 9000000 || !p().databases["shop"].open {
		t.Errorf("%+v, ended %q, %+v", p().roles["clerk"], p().ended, p().databases["shop"])
	}
	for _, line := range s.lines() {
		if strings.HasPrefix(line, systemctl) || strings.HasPrefix(line, nftProgram) {
			t.Errorf("for a new password it runs %q", line)
		}
	}
	again := p().roles["clerk"].password
	_, err := s.resetDatabasePassword(t.Context(), reset, quiet)
	wantCode(t, "the same request again", err, rpc.CodeConflict, "was asked for since this page was opened")
	if p().roles["clerk"].password != again {
		t.Error("the same request has set another password")
	}

	// The connections are those of the site alone.
	s.createDB(t, "a.test", "old", "old")
	s.mustCreatePG("b.test", "other", "other")
	s.mustCreatePG("a.test", "blog", "blog")
	list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet)
	if err != nil || len(list.Databases) != 3 || list.PostgresConnections != 97 || list.Connections != 75 || list.NextConnections != 75 || list.Silent || list.PostgresSilent || list.NotInstalled != nil {
		t.Errorf("%+v, %v", list, err)
	}
	for _, db := range list.Databases {
		if want := map[string]int64{"shop": 9000000, "blog": 7000000}[db.Name.String()]; db.Size != want || db.Missing {
			t.Errorf("the list has %+v", db)
		}
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	if p().databases["shop"] != nil || p().roles["clerk"] != nil || p().databases["blog"] == nil {
		t.Errorf("after the deletion: %v, %v", p().databases, p().roles)
	}
	s.mustDo(s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet))
	other := s.postgres.server(staticSite(t, "b.test").User.String())
	if left := slices.Collect(maps.Keys(other.databases)); !slices.Equal(left, []string{"other"}) {
		t.Errorf("the other site has %q", left)
	}
	s.wantInstance("of the other site", staticSite(t, "b.test"))
}

// What somebody has made by hand stays, also if he is faster than the panel.
func TestWhatSomebodyHasMadeInPostgresStays(t *testing.T) {
	s, p := pgSites(t)
	s.mustCreatePG("a.test", "first", "first")
	p().databases["manual"] = &pgDatabase{owner: "admin"}
	p().roles["admin"] = &pgRole{objects: true}
	record := s.read(databasesPath)
	for _, test := range []struct{ name, user, says string }{{"manual", "fresh", "the database manual already exists"}, {"fresh", "admin", "the user admin already exists"}} {
		_, err := s.createPG("a.test", test.name, test.user)
		wantCode(t, test.name, err, rpc.CodeConflict, test.says)
	}
	// The panel has none with this name, so the one that is meant is gone.
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "manual"), quiet); err != nil || p().databases["manual"] == nil {
		t.Errorf("a deletion: %v, %v", err, p().databases)
	}
	if s.read(databasesPath) != record {
		t.Errorf("the record has %s", s.read(databasesPath))
	}
	// Somebody makes one between the look of the panel and its work.
	p().before = func(statement string) error {
		if strings.HasPrefix(statement, `CREATE ROLE "clerk"`) {
			p().before, p().databases["shop"] = nil, &pgDatabase{owner: "admin"}
		}
		return nil
	}
	if _, err := s.createPG("a.test", "shop", "clerk"); err == nil {
		t.Error("no error")
	}
	_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
	wantCode(t, "a new password", err, rpc.CodeConflict, "has a database shop by now that the panel has not made")
	for _, name := range []string{"shop", "first"} {
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet); err != nil {
			t.Errorf("the entry of the panel cannot go: %v", err)
		}
	}
	if left := slices.Sorted(maps.Keys(p().databases)); !slices.Equal(left, []string{"manual", "shop"}) {
		t.Errorf("there are %q", left)
	}
	s.wantInstance("with databases of somebody else", phpSite(t, "a.test"))
}

// The last entry goes, and with it everything only if all of it is from the panel. An entry that was never complete can have the name of a
// database that somebody has made meanwhile, and the message of the panel has promised to leave that alone.
func TestTheLastEntryTakesOnlyWhatIsOfThePanel(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *pgServer) // while the entry is not complete
		keeps  bool
	}{
		"nothing is there yet":              {func(*pgServer) {}, false},
		"its own one, which was cut off":    {func(p *pgServer) { p.roles["clerk"] = &pgRole{}; p.databases["shop"] = &pgDatabase{owner: "clerk"} }, false},
		"one of somebody else":              {func(p *pgServer) { p.databases["shop"] = &pgDatabase{owner: "admin"} }, true},
		"another one of somebody else":      {func(p *pgServer) { p.databases["manual"] = &pgDatabase{owner: "admin"} }, true},
		"tables in the one that is a given": {func(p *pgServer) { p.byHand = 1 }, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, p := pgSites(t)
			s.before = func(line string) {
				if strings.Contains(line, "/bin/psql") { // by now its data are made
					p().before = func(statement string) error {
						if strings.HasPrefix(statement, `CREATE ROLE "clerk"`) {
							return errors.New("gone")
						}
						return nil
					}
				}
			}
			if _, err := s.createPG("a.test", "shop", "clerk"); err == nil {
				t.Fatal("no error")
			}
			s.before, p().before = nil, nil
			tt.change(p())
			there := maps.Clone(p().databases)
			if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
				t.Fatal(err)
			}
			user := phpSite(t, "a.test").User.String()
			if left := len(s.leftOfPostgres(user)) > 0; left != tt.keeps {
				t.Errorf("PostgreSQL is there: %t", left)
			}
			if tt.keeps && !maps.Equal(p().databases, there) {
				t.Errorf("there is %v, and before %v", p().databases, there)
			}
			if strings.Contains(s.read(databasesPath), `"shop"`) {
				t.Errorf("the entry is still there: %s", s.read(databasesPath))
			}
		})
	}
}

func TestPostgresThatDoesNotAnswer(t *testing.T) {
	s, p := pgSites(t)
	unit := postgresUnit(phpSite(t, "a.test").User.String())
	s.mustCreatePG("a.test", "shop", "clerk")
	s.createDB(t, "a.test", "old", "old")
	site := api.SiteRef{Domain: domain(t, "a.test")}
	look := func(when string, want func(list api.DBList, shop, old api.Database) bool) {
		t.Helper()
		list, err := s.listDatabases(t.Context(), site, quiet)
		if err != nil || len(list.Databases) != 2 || !want(list, list.Databases[1], list.Databases[0]) {
			t.Errorf("%s: %+v, %v", when, list, err)
		}
	}
	p().sizeless = true
	look("without the sizes", func(list api.DBList, shop, _ api.Database) bool {
		return !list.PostgresSilent && shop.Size == -1 && !shop.Missing
	})
	p().sizeless = false
	record, password := s.read(databasesPath), p().roles["clerk"].password
	delete(s.running, unit)
	s.postgres.broken = map[string]bool{unit: true} // so nobody can start it either
	look("stopped", func(list api.DBList, shop, old api.Database) bool {
		return list.PostgresSilent && !list.Silent && shop.Size == -1 && !shop.Missing && old.Size >= 0 && !old.Missing
	})
	_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
	wantCode(t, "a new password", err, rpc.CodeFailed, "does not answer, so nothing was changed. See why on the server: sudo journalctl -u "+unit)
	_, err = s.createPG("a.test", "more", "more")
	wantCode(t, "a creation", err, rpc.CodeFailed, "cannot ask PostgreSQL, so nothing was created")
	_, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	wantCode(t, "a deletion", err, rpc.CodeFailed, "does not answer, so nothing was deleted: it can have databases that the panel does not know")
	if s.read(databasesPath) != record || p().roles["clerk"].password != password || p().databases["shop"] == nil {
		t.Error("something was changed")
	}
	// The other site and what MariaDB has go on.
	s.mustCreatePG("b.test", "theirs", "theirs")
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "old"), quiet); err != nil {
		t.Errorf("a new password in MariaDB: %v", err)
	}

	// It answers, and does not have it any more. A new password makes it again, empty.
	s.running[unit], s.postgres.broken = true, nil
	delete(p().databases, "shop")
	delete(p().roles, "clerk")
	look("lost", func(list api.DBList, shop, _ api.Database) bool {
		return !list.PostgresSilent && shop.Missing && shop.Size == -1
	})
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
		t.Error(err)
	}
	s.wantPG("made again", "shop", "clerk")

	// The site can have it say anything.
	p().databases["shop"].size = -5
	look("a strange size", func(_ api.DBList, shop, _ api.Database) bool { return shop.Size == -1 && !shop.Missing })

	// It never runs again, and somebody does what the message says.
	delete(s.running, unit)
	s.mustDo(os.Rename(s.at(postgresData(phpSite(t, "a.test").User.String())), s.at("/away")))
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Error(err)
	}
	if left := s.leftOfPostgres(phpSite(t, "a.test").User.String()); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

// MariaDB does not answer, and nobody who wants PostgreSQL waits for it.
func TestPostgresWithoutMariaDB(t *testing.T) {
	s, _ := pgSites(t)
	s.mariadb = func(string) (string, error) { return "", errors.New("no answer") }
	s.mustCreatePG("a.test", "shop", "clerk")
	s.wantPG("without MariaDB", "shop", "clerk")
	_, err := s.createDatabase(t.Context(), newDB(t, "a.test", "more", "more"), quiet)
	wantCode(t, "one in MariaDB", err, rpc.CodeFailed, "cannot ask MariaDB, so nothing was created")
}

// Sites reach MariaDB once it is installed, and nobody else at its port before. Each database waits for that.
func TestSitesReachMariaDBOnceItIsInstalled(t *testing.T) {
	const open = "ip daddr 127.0.0.1 tcp dport 3306 accept\n"
	s := newServer(t)
	s.withoutMariaDB()
	s.apply(staticSite(t, "a.test"))
	s.mustDo(s.ensureNetwork(t.Context()))
	if rules := s.read(networkRules); strings.Contains(rules, "3306") {
		t.Errorf("without MariaDB:\n%s", rules)
	}
	// A record that nobody can read opens nothing, and keeps no site from its rules.
	s.write(databasesPath, "{")
	s.mustDo(s.ensureNetwork(t.Context()))
	s.mustDo(s.remove(databasesPath))

	s.fail["nft -c"] = "no"
	wantError(t, s.wantsMariaDB(), rpc.CodeFailed, "MariaDB is installed, but the rules for what sites reach in the network do not let them reach it yet")
	delete(s.fail, "nft -c")
	s.mustDo(s.wantsMariaDB())
	if !strings.Contains(s.read(networkRules), open) {
		t.Errorf("with MariaDB:\n%s", s.read(networkRules))
	}
	s.mustDo(s.remove(MariaDBConf)) // the record says it as well
	s.write(databasesPath, `{"Databases": {"shop": {"Site": "a.test", "User": "shop", "ID": "x", "Complete": true}}}`)
	s.mustDo(s.ensureNetwork(t.Context()))
	if !strings.Contains(s.read(networkRules), open) {
		t.Error("a mark that is lost closes the databases of the sites")
	}
}

// Somebody has given the user of a database another one.
func TestAUserWithRightsElsewhere(t *testing.T) {
	s, p := pgSites(t)
	s.mustCreatePG("a.test", "shop", "clerk")
	p().databases["byhand"] = &pgDatabase{owner: "clerk"}
	_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
	wantCode(t, "a deletion", err, rpc.CodeFailed, "the database shop is deleted, but its user clerk still owns something in another database")
	p().databases["byhand"].owner = "postgres"
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil || p().roles["clerk"] != nil || p().databases["byhand"] == nil {
		t.Errorf("after that: %v, %v", err, p().roles)
	}
}

// The record of another site is damaged, so no new rules can be made. Those that are there let the site in already.
func TestANewPasswordNeedsNoNewRules(t *testing.T) {
	s, _ := pgSites(t)
	s.mustCreatePG("a.test", "shop", "clerk")
	s.createDB(t, "a.test", "old", "old")
	s.write(specDir+"/b.test.json", "{")
	s.reset()
	for _, name := range []string{"shop", "old"} {
		if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", name), quiet); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	s.mustCreatePG("a.test", "more", "more")
	for _, c := range s.Calls() {
		if c.Path == nftProgram {
			t.Errorf("it asks nft %q", c.Args)
		}
	}
	// A first database has to wait for them.
	_, err := s.createPG("b.test", "theirs", "theirs")
	if err == nil {
		t.Error("a database without rules")
	}
}

// The deletion of the last database was cut off once PostgreSQL was stopped. Whoever repeats it has it start again, because it
// has to say what is in it.
func TestADeletionOfTheLastDatabaseThatIsCutOff(t *testing.T) {
	s, _ := pgSites(t)
	s.mustCreatePG("a.test", "shop", "clerk")
	user := phpSite(t, "a.test").User.String()
	s.fail["/usr/bin/systemctl disable "+postgresUnit(user)] = "no"
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err == nil || s.running[postgresUnit(user)] {
		t.Fatalf("it was not cut off: %v", err)
	}
	clear(s.fail)
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil || len(s.leftOfPostgres(user)) > 0 {
		t.Errorf("once more: %v, %q", err, s.leftOfPostgres(user))
	}
}
