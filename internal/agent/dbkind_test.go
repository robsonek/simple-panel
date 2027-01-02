package agent

import (
	"maps"
	"net/netip"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// withBooks adds the database books of PostgreSQL to the record, with the user reader, as if it was created for a.test and opened to
// another address.
func (s *server) withBooks() {
	s.t.Helper()
	s.record(func(dbs databases) {
		dbs.Databases["books"] = database{Site: domain(s.t, "a.test"), User: dbName(s.t, "reader"), Kind: api.PostgreSQL, ID: "id-books", Complete: true, Passwords: 1,
			Remote: &remoteAccess{From: theseNetworks("198.51.100.99"), Hash: "x", Passwords: 1}}
	})
}

// books returns this database as the record has it now.
func (s *server) books() database {
	s.t.Helper()
	dbs, err := s.loadDatabases()
	if err != nil {
		s.t.Fatal(err)
	}
	return dbs.Databases["books"]
}

func TestTheKindInTheRecord(t *testing.T) {
	s, m := dbServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	if text := s.read(databasesPath); strings.Contains(text, "Kind") {
		t.Errorf("one of MariaDB has a kind: %s", text)
	}
	s.withBooks()
	dbs, err := s.loadDatabases()
	if err != nil || dbs.Databases["shop"].Kind != api.MariaDB || dbs.Databases["books"].Kind != api.PostgreSQL {
		t.Errorf("%+v, %v", dbs, err)
	}
	for kind, name := range map[api.DatabaseKind]string{api.MariaDB: "shop", api.PostgreSQL: "books"} {
		some := dbs.ofKind(kind)
		if got := slices.Collect(maps.Keys(some.Databases)); !slices.Equal(got, []string{name}) {
			t.Errorf("of %s: %q", kind, got)
		}
		if err := s.saveDatabases(some); err == nil || len(dbs.Databases) != 2 || !strings.Contains(s.read(databasesPath), `"shop"`) || !strings.Contains(s.read(databasesPath), `"books"`) {
			t.Errorf("the record was written without those of the other kind: %v", err)
		}
	}
	m.sizes = map[string]int{"shop": 5}
	for _, fail := range []string{"", "SELECT"} {
		m.fail = fail
		shop := int64(5)
		if fail != "" {
			shop = -1
		}
		if all := s.databasesOf(t, "a.test"); len(all) != 2 || all[0].Kind != api.PostgreSQL || all[0].Size != -1 || all[0].Missing || all[1].Kind != api.MariaDB || all[1].Size != shop || all[1].Missing {
			t.Errorf("the list: %+v", all)
		}
	}
	s.write(databasesPath, strings.Replace(s.read(databasesPath), `"postgresql"`, `"mysql"`, 1))
	if _, err := s.loadDatabases(); err == nil {
		t.Error("a kind that there is not is accepted")
	}
}

// With a database of each kind, MariaDB never hears the name or the user of the one of PostgreSQL: it would not have it.
func TestWhatIsForMariaDBLeavesOutPostgres(t *testing.T) {
	s, m := remoteServer(t)
	site := domain(t, "a.test")
	s.reset()
	s.mustDo(s.settleRemote(t.Context(), quiet))
	calls := len(s.Calls())
	s.withBooks()
	if DatabasesListen(s.root) {
		t.Error("MariaDB is to listen for others because of PostgreSQL")
	}
	s.reset()
	s.mustDo(s.settleRemote(t.Context(), quiet))
	if got := s.Calls(); len(got) != calls {
		t.Errorf("the look has more to do than without the other database: %v", got)
	}
	books := s.books()

	asked := regexp.MustCompile(`books|reader`)
	step := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if said := s.statements(); asked.MatchString(said) {
			t.Errorf("%s: MariaDB was told\n%s", name, said)
		} else if strings.Contains(said, "CONNECTIONS 40") {
			t.Errorf("%s: the other database has a share of the connections\n%s", name, said)
		}
		if m.fw.LetsIn("198.51.100.99", 3306, "tcp") {
			t.Errorf("%s: the address of the other database reaches MariaDB", name)
		}
		if now := s.books(); now.ID != books.ID || now.Kind != books.Kind || now.Passwords != books.Passwords || !now.Remote.on() {
			t.Errorf("%s: the record has %+v", name, now)
		}
		s.reset()
	}

	s.mustOpen("shop", "203.0.113.9")
	if said := s.statements(); strings.Count(said, "MAX_USER_CONNECTIONS ") != strings.Count(said, "MAX_USER_CONNECTIONS 75") {
		t.Errorf("the other database has a share of the connections\n%s", said)
	}
	step("an access from other addresses", nil)
	s.createDB(t, "a.test", "blog", "blog")
	if said := s.statements(); !strings.Contains(said, "ALTER USER `blog`@`localhost`") || !strings.Contains(said, "WITH MAX_USER_CONNECTIONS 66") {
		t.Errorf("the connections are not shared by three: %s", said)
	}
	step("a new one", nil)
	s.ShareConnections(t.Context())
	if said := s.statements(); !strings.Contains(said, "WITH MAX_USER_CONNECTIONS 66") {
		t.Errorf("the connections are not shared by three: %s", said)
	}
	step("the shares of the connections", nil)

	// The regular look.
	s.mustDo(s.settleRemote(t.Context(), quiet))
	s.noteTroubles(t.Context())
	s.noteTroubles(t.Context())
	s.mu.Lock()
	looks := s.remoteLooks
	s.mu.Unlock()
	if len(looks.last)+len(looks.lasting) > 0 || looks.isUnknown {
		t.Errorf("the look has found %+v", looks)
	}
	step("the look", nil)

	list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: site}, quiet)
	if err != nil || len(list.Databases) != 3 || list.Connections != 66 || list.NextConnections != 50 || list.Silent {
		t.Fatalf("%+v, %v", list, err)
	}
	for _, db := range list.Databases {
		if isBooks := db.Name.String() == "books"; isBooks != (db.Kind == api.PostgreSQL) || isBooks && (db.Missing || db.Size != -1 || db.Remote != nil) {
			t.Errorf("the list has %+v", db)
		}
	}
	step("the list", nil)

	// An account of MariaDB that somebody else has made, although its name looks like one of the panel.
	m.others = "books-remote@%\n"
	if of, err := s.outsideDatabases(t.Context(), struct{}{}, quiet); err != nil || !slices.Equal(of.Others, []string{"books-remote@%"}) {
		t.Errorf("who can sign in from other addresses: %+v, %v", of, err)
	}
	m.others = ""
	step("who else can sign in", nil)

	// A directory of MariaDB with this name is of somebody else.
	before, err := s.countMariaDB(t.Context())
	s.mustDo(err)
	s.write(mariadbDir+"/books/a.ibd", strings.Repeat("x", 200_000))
	if of, err := s.countDatabases(t.Context(), site); err != nil || of != 0 {
		t.Errorf("the databases of the site in MariaDB take %d, %v", of, err)
	}
	if all, err := s.countMariaDB(t.Context()); err != nil || all < before+200_000 {
		t.Errorf("MariaDB takes %d, and %d before, %v", all, before, err)
	}
	step("the sizes", nil)

	// A backup says that it has not everything, and never that MariaDB has lost it.
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "the databases in PostgreSQL could not be dumped: PostgreSQL does not answer") {
		t.Errorf("the backup: %v", err)
	}
	step("a backup", nil)

	for name, err := range map[string]error{
		"a new password":       second(s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "books"), quiet)),
		"a password elsewhere": second(s.remotePassword("books")),
		"an access":            s.openTo("books", false, "203.0.113.10"),
		"no access":            s.openTo("books", false),
	} {
		if err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
			t.Errorf("%s: %v", name, err)
		}
		step(name, nil)
	}

	s.mustDo(s.closeAgain(t.Context()))
	if s.remoteIsOn("shop") {
		t.Error("the database of MariaDB is open")
	}
	step("closing all", nil)

	// MariaDB hears nothing of it at the end either.
	s.mustDo(s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet))
	if said := s.statements(); asked.MatchString(said) || s.books().ID != "" {
		t.Errorf("the deletion of the site: %+v, MariaDB was told\n%s", s.books(), said)
	}
}

func second[T any](_ T, err error) error { return err }

func (s *server) remoteIsOn(name string) bool {
	_, remote := s.remoteOfNow(name)
	return remote.on()
}

func TestANameIsThereOnlyOnce(t *testing.T) {
	s, _ := dbServer(t)
	s.createDB(t, "a.test", "shop", "clerk")
	_, err := s.createPG("a.test", "new", "new")
	wantCode(t, "before there is one", err, rpc.CodeNoServer, "PostgreSQL is not installed on this server")
	// Nobody installs a server for a name that he does not get.
	_, err = s.createPG("a.test", "shop", "new")
	wantCode(t, "a database that MariaDB has", err, rpc.CodeConflict, "the database shop already exists")
	_, err = s.createPG("b.test", "new", "clerk")
	wantCode(t, "a user that MariaDB has", err, rpc.CodeConflict, "the user clerk already exists")
	_, err = s.createPG("a.test", "pg_new", "new")
	wantCode(t, "a name that PostgreSQL keeps for itself", err, rpc.CodeInvalid, "reserved")
	s.withBooks()
	s.record(func(dbs databases) { // whose creation was cut off
		dbs.Databases["half"] = database{Site: domain(t, "a.test"), User: dbName(t, "half"), Kind: api.PostgreSQL, ID: "id-half"}
	})
	record := s.read(databasesPath)
	s.reset()
	for _, test := range []struct {
		kind             api.DatabaseKind
		name, user, says string
	}{
		{api.MariaDB, "books", "new", "the database books already exists"},
		{api.MariaDB, "books", "reader", "the database books already exists"},
		{api.MariaDB, "new", "reader", "the user reader already exists"},
		{api.MariaDB, "half", "half", "the database half already exists"},
		{api.PostgreSQL, "shop", "new", "the database shop already exists"},
		{api.PostgreSQL, "shop", "clerk", "the database shop already exists"},
		{api.PostgreSQL, "new", "clerk", "the user clerk already exists"},
		{api.PostgreSQL, "books", "reader", "the database books already exists"},
	} {
		req := newDB(t, "a.test", test.name, test.user)
		req.Kind = test.kind
		_, err := s.createDatabase(t.Context(), req, quiet)
		wantCode(t, test.kind.String()+" "+test.name+" "+test.user, err, rpc.CodeConflict, test.says)
	}
	req := newDB(t, "a.test", "postgres", "new")
	req.Kind = api.PostgreSQL
	_, err = s.createDatabase(t.Context(), req, quiet)
	wantCode(t, "a reserved name", err, rpc.CodeInvalid, "reserved")
	if s.read(databasesPath) != record || s.statements() != "" {
		t.Errorf("something was done: %s\n%s", s.statements(), s.read(databasesPath))
	}
}

// The addresses of both are of no account for each other, because each has a port of its own.
func TestTheAddressesOfTheOtherKindDoNotCount(t *testing.T) {
	s, _ := remoteServer(t)
	s.withBooks()
	s.record(func(dbs databases) { dbs.Databases["books"].Remote.From = theseNetworks("0.0.0.0/1") })
	s.mustOpen("shop", "128.0.0.0/1")
}

// The limit is for all databases of a site, whatever their kind, and the connections to MariaDB are only for its own.
func TestBothKindsCountForTheLimitOfASite(t *testing.T) {
	s, _ := dbServer(t)
	s.record(func(dbs databases) {
		for i := range api.MaxSiteDatabases - 1 {
			name := "db" + string(rune('a'+i))
			dbs.Databases[name] = database{Site: domain(t, "a.test"), User: dbName(t, name), Kind: api.PostgreSQL, ID: name, Complete: true}
		}
	})
	s.createDB(t, "a.test", "last", "last")
	if said := s.statements(); !strings.Contains(said, "WITH MAX_USER_CONNECTIONS 75") || strings.Contains(said, "ALTER USER IF EXISTS") {
		t.Errorf("MariaDB was told %s", said)
	}
	s.reset()
	s.ShareConnections(t.Context())
	if said := s.statements(); said != "" {
		t.Errorf("a start of the agent shares the connections: %s", said)
	}
	_, err := s.createDatabase(t.Context(), newDB(t, "a.test", "more", "more"), quiet)
	wantCode(t, "one more", err, rpc.CodeConflict, "20 at most")
}

// A restore of the databases brings back those in the backup, and nothing that MariaDB is told is about one of PostgreSQL. Here
// those were never finished, so there is nothing to take over.
func TestARestoreLeavesOutPostgres(t *testing.T) {
	s, _, m := backupServer(t)
	s.backUp(t)
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	s.withBooks()
	s.record(func(dbs databases) {
		books := dbs.Databases["books"]
		books.Complete = false
		dbs.Databases["books"] = books
	})
	books := s.books()
	s.record(func(dbs databases) {
		dbs.Databases["films"] = database{Site: books.Site, User: dbName(t, "films"), Kind: api.PostgreSQL, ID: "id-films"}
	})
	s.reset()
	s.mustRestore(t, RestoreOptions{Site: books.Site, Databases: true, WithoutBackup: true})
	said := s.statements()
	if regexp.MustCompile(`books|reader|films`).MatchString(said) || strings.Contains(said, "ALTER USER IF EXISTS") || !strings.Contains(said, "WITH MAX_USER_CONNECTIONS 75") {
		t.Errorf("MariaDB was told %s", said)
	}
	dbs, err := s.loadDatabases()
	if err != nil || len(dbs.Databases) != 3 || !reflect.DeepEqual(dbs.Databases["books"], books) || !dbs.Databases["shop"].Complete || dbs.Databases["shop"].Kind != api.MariaDB || m.tables["shop"]["orders"] != "one" {
		t.Errorf("%+v, %v, %v", dbs, m.tables, err)
	}
}

// A restore never puts the content or the password of a database into one of another kind that has its name by now.
func TestARestoreKeepsTheKindsApart(t *testing.T) {
	s, _, m := backupServer(t)
	site := domain(t, "a.test")
	s.backUp(t)
	s.write("/var/www/a.test/public/index.html", "two")
	s.record(func(dbs databases) {
		db := dbs.Databases["shop"]
		db.Kind = api.PostgreSQL
		dbs.Databases["shop"] = db
	})
	before, record := siteContent(t, s, m), s.read(databasesPath)
	err := s.Restore(t.Context(), RestoreOptions{Site: site, Databases: true, WithoutBackup: true}, quiet)
	wantCode(t, "the databases", err, rpc.CodeConflict, "the database shop is one of PostgreSQL now and was one of MariaDB in the backup")
	if siteContent(t, s, m) != before || s.read(databasesPath) != record {
		t.Error("something was changed")
	}
	users := maps.Clone(m.users)
	s.mustRestore(t, RestoreOptions{Site: site, Files: true, WithoutBackup: true})
	if s.read("/var/www/a.test/public/index.html") != "one" || !maps.Equal(m.users, users) || s.read(databasesPath) != record {
		t.Errorf("after the files: %v, %s", m.users, s.read(databasesPath))
	}

	// One of PostgreSQL in the backup is not made in MariaDB instead.
	s.mustDo(os.Remove(s.at(databasesPath)))
	s.reset()
	wanted := []databaseRecord{{Name: dbName(t, "books"), User: dbName(t, "reader"), Kind: api.PostgreSQL}}
	_, err = s.checkDatabaseNames(t.Context(), wanted, site)
	s.mustDo(err)
	if said := s.statements(); said != "" {
		t.Errorf("MariaDB was told %s", said)
	}
	kept := &siteRecord{Version: recordVersion, SiteRecord: api.SiteRecord{Spec: phpSite(t, "a.test"), CronJobs: []api.CronJob{}, SSHKeys: []api.SSHKey{}},
		Databases: []databaseRecord{{Name: dbName(t, "pg_shop"), User: dbName(t, "shop"), Hash: nativeHash("x"), Charset: "utf8mb4", Collation: "utf8mb4_bin"}}}
	s.mustDo(s.checkRecord(kept, site))
	verifier, err := scramVerifier("x")
	s.mustDo(err)
	kept.Databases[0].Kind, kept.Databases[0].Hash, kept.Databases[0].Charset, kept.Databases[0].Collation = api.PostgreSQL, verifier, "", ""
	if err := s.checkRecord(kept, site); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("a name that PostgreSQL keeps for itself: %v", err)
	}
}

// The page of the firewall names the sites whose databases the port is open for.
func TestTheFirewallNamesTheSitesOfMariaDB(t *testing.T) {
	s, _ := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	s.withBooks()
	s.record(func(dbs databases) {
		db := dbs.Databases["books"]
		db.Site = domain(t, "b.test")
		dbs.Databases["books"] = db
	})
	status, err := s.firewallStatus(t.Context(), struct{}{}, quiet)
	if err != nil || len(status.DatabaseSites) != 1 || status.DatabaseSites[0].String() != "a.test" || !slices.Equal(status.Databases, []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32")}) {
		t.Errorf("%+v, %v", status, err)
	}
}
