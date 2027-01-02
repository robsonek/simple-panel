package agent

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// outsidePG is the PostgreSQL of a.test for whoever comes from other addresses, with a firewall.
type outsidePG struct {
	*outsideMaria
	user string
}

// remotePG has the databases shop of clerk and blog of blog in the PostgreSQL of a.test, and b.test without one.
func remotePG(t *testing.T) (*server, *outsidePG) {
	t.Helper()
	s, _ := pgSites(t)
	m := &outsidePG{outsideOf(t, s, s.mariadb), phpSite(t, "a.test").User.String()}
	s.mustCreatePG("a.test", "shop", "clerk")
	s.mustCreatePG("a.test", "blog", "blog")
	return s, m
}

func (m *outsidePG) p() *pgServer { return m.s.postgres.server(m.user) }

// may returns what somebody at an address can do in a database: "changes", "reads" or "".
func (m *outsidePG) may(name, password, from string) string {
	if !m.fw.LetsIn(from, m.s.recordedUID(m.user), "tcp") || !m.s.running[postgresUnit(m.user)] {
		return ""
	}
	return m.p().may(name, password, from)
}

// visitPG has somebody connect if he can.
func (m *outsidePG) visitPG(name, password string, from ...string) {
	for _, address := range from {
		if m.may(name, password, address) != "" {
			m.p().visits = append(m.p().visits, pgVisit{role: m.p().roles[api.RemoteUser(name)].id, from: address})
		}
	}
}

func (m *outsidePG) visitors() (from []string) {
	for _, v := range m.p().visits {
		from = append(from, v.from)
	}
	return from
}

const (
	pgOffice, pgHome, pgElsewhere = "203.0.113.9", "2001:db8::7", "198.51.100.7"
)

// From the first password to the deletion of the database.
func TestAPostgresForOtherAddresses(t *testing.T) {
	s, m := remotePG(t)
	uid, starts := s.recordedUID(m.user), m.p().starts
	outside := func() api.DBOutside {
		of, err := s.outsideDatabases(t.Context(), api.DBOutsideOf{Site: domain(t, "a.test"), Kind: api.PostgreSQL}, quiet)
		s.mustDo(err)
		return of
	}
	if of := outside(); !of.Restart || len(of.Others) > 0 {
		t.Errorf("before the first one: %+v", of)
	}
	password, err := s.remotePassword("shop")
	s.mustDo(err)
	if m.p().starts != starts || s.trouble("shop") != "" || s.read(firewall.Path) != "{}" {
		t.Errorf("a password alone: %d starts, %q", m.p().starts-starts, s.trouble("shop"))
	}
	of, _ := s.remoteOfNow("shop")
	req := api.DBRemote{Site: of.Site, Name: of.Name, ID: of.ID, From: theseNetworks(pgOffice, "2001:db8::/64")}
	if _, err := s.changeRemote(t.Context(), req, quiet); err == nil || !strings.Contains(err.Error(), "which nobody has confirmed") || m.p().starts != starts {
		t.Errorf("a restart that nobody has confirmed: %v, %d starts", err, m.p().starts-starts)
	}
	release, err := s.acquire(t.Context(), siteLock(of.Site))
	s.mustDo(err)
	if err := s.openTo("shop", false, pgOffice); err == nil || !strings.Contains(err.Error(), "a backup, a restore or another change of the site is at work") {
		t.Errorf("during a backup: %v", err)
	}
	release()
	s.mustDo(s.openTo("shop", false, pgOffice, "2001:db8::/64"))
	if m.p().starts != starts+1 || outside().Restart || m.starts > 0 {
		t.Errorf("%d starts, and %d of MariaDB", m.p().starts-starts, m.starts)
	}
	want := func(when, name, password string, can map[string]string) {
		t.Helper()
		for _, from := range []string{pgOffice, pgHome, pgElsewhere} {
			if got := m.may(name, password, from); got != can[from] {
				t.Errorf("%s: %s can do %q in %s, want %q", when, from, got, name, can[from])
			}
		}
		if trouble := s.trouble(name); trouble != "" {
			t.Errorf("%s: %s: %q", when, name, trouble)
		}
	}
	want("open", "shop", password, map[string]string{pgOffice: "changes", pgHome: "changes"})
	want("open", "shop", "another", nil)
	s.wantInstance("open", phpSite(t, "a.test"))
	if lines, _ := s.linesNow(m.user); !slices.Equal(lines, []string{"hostssl \"shop\" \"shop-remote\" 203.0.113.9/32 scram-sha-256\n", "hostssl \"shop\" \"shop-remote\" 2001:db8::/64 scram-sha-256\n"}) {
		t.Errorf("the lines are %q", lines)
	}

	// Another one restarts nothing, and does not get the addresses of the first one.
	starts = m.p().starts
	m.visitPG("shop", password, pgOffice, pgHome)
	other := s.mustOpen("blog", pgElsewhere)
	want("a second one", "blog", other, map[string]string{pgElsewhere: "changes"})
	want("a second one", "shop", password, map[string]string{pgOffice: "changes", pgHome: "changes"})
	if m.p().starts != starts || len(m.visitors()) != 2 {
		t.Errorf("for a second one: %d starts, and connected are %q", m.p().starts-starts, m.visitors())
	}

	// Only to read, and back. What was made with the rights from before belongs to the application, so it is in nobody's way.
	for _, readOnly := range []bool{true, false} {
		m.visitPG("shop", password, pgOffice)
		m.p().roles["shop-remote"].made = 3
		s.mustDo(s.openTo("shop", readOnly, pgOffice))
		can := map[bool]string{true: "reads", false: "changes"}[readOnly]
		if m.p().roles["shop-remote"].allRows != readOnly {
			t.Errorf("%s: he gets past rules for rows: %t", can, !readOnly)
		}
		want(can, "shop", password, map[string]string{pgOffice: can})
		if len(m.visitors()) > 0 || m.p().lost > 0 {
			t.Errorf("%s: connected are %q, and %d tables are lost", can, m.visitors(), m.p().lost)
		}
	}

	// A new password, and the list with the certificate.
	m.visitPG("shop", password, pgOffice)
	again, err := s.remotePassword("shop")
	s.mustDo(err)
	want("a new password", "shop", again, map[string]string{pgOffice: "changes"})
	want("the old password", "shop", password, nil)
	if len(m.visitors()) > 0 {
		t.Errorf("with the old password, %q are still connected", m.visitors())
	}
	list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet)
	if err != nil || list.PostgresPort != uid || !strings.HasPrefix(list.PostgresCertificate, "-----BEGIN CERTIFICATE-----\n") || strings.Contains(list.PostgresCertificate, "PRIVATE") || list.Certificate != "" {
		t.Errorf("the list: %+v, %v", list, err)
	}
	key := s.at(postgresTLS(m.user))
	if info, err := os.Stat(key); err != nil || info.Mode() != 0o600 {
		t.Errorf("the key: %v, %v", info, err)
	}
	if _, err := tls.LoadX509KeyPair(key, key); err != nil || strings.HasPrefix(postgresTLS(m.user), configDir) { // which is in the backups
		t.Errorf("%s: %v", key, err)
	}

	// Off: everybody goes, and with the last one it listens only for this server again. The certificate stays.
	m.visitPG("shop", again, pgOffice)
	s.mustDo(s.openTo("shop", false))
	want("off", "shop", again, nil)
	want("the other one is off", "blog", other, map[string]string{pgElsewhere: "changes"})
	if len(m.visitors()) > 0 || !m.p().listens {
		t.Errorf("off: %q are still connected, and it listens: %t", m.visitors(), m.p().listens)
	}
	certificate := s.read(postgresTLS(m.user))
	s.mustDo(s.openTo("blog", false))
	want("both are off", "blog", other, nil)
	if m.p().listens || !strings.Contains(s.read(firewall.Path), `"Rules": null`) || strings.Contains(s.read(firewall.Path), "Postgres") || s.read(postgresTLS(m.user)) != certificate {
		t.Errorf("both are off: it listens: %t\n%s", m.p().listens, s.read(firewall.Path))
	}
	s.mustDo(s.openTo("shop", false, pgOffice))
	want("on again", "shop", again, map[string]string{pgOffice: "changes"})
	if s.read(postgresTLS(m.user)) != certificate {
		t.Error("another certificate")
	}

	// PostgreSQL is gone for a moment after the new password counts, and before those with the old one have ended.
	m.visitPG("shop", again, pgOffice)
	m.p().before = func(statement string) error {
		if strings.HasPrefix(statement, "SELECT count(pg_terminate_backend(a.pid))") {
			return errors.New("gone")
		}
		return nil
	}
	if _, err := s.remotePassword("shop"); err == nil || len(m.visitors()) != 1 {
		t.Errorf("cut off: %v, %q", err, m.visitors())
	}
	m.p().before = nil
	s.mustDo(s.look())
	if len(m.visitors()) > 0 {
		t.Errorf("with the old password, %q are still connected after the next look", m.visitors())
	}
	again, err = s.remotePassword("shop")
	s.mustDo(err)

	// It does not answer, which the site can bring about. The restart ends everybody, so the last one is closed nevertheless.
	m.visitPG("shop", again, pgOffice)
	s.postgres.error = "28000"
	if err := s.openTo("shop", false); err != nil || len(m.visitors()) > 0 || m.p().listens || m.fw.LetsIn(pgOffice, uid, "tcp") {
		t.Errorf("one that does not answer is closed: %v, connected are %q", err, m.visitors())
	}
	s.postgres.error = ""
	s.mustDo(s.openTo("shop", false, pgOffice))

	// The deletion takes the user and the addresses along, and the last one everything.
	m.visitPG("shop", again, pgOffice)
	for _, name := range []string{"shop", "blog"} {
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet); err != nil {
			t.Fatal(err)
		}
		if m.fw.LetsIn(pgOffice, uid, "tcp") || name == "shop" && (m.p().roles["shop-remote"] != nil || len(m.visitors()) > 0) {
			t.Errorf("without %s, %s still gets in: %+v", name, pgOffice, m.p().roles)
		}
	}
	if left := s.leftOfPostgres(m.user); len(left) > 0 {
		t.Errorf("this is left: %q", left)
	}
}

// What keeps people out or may let them in, and what the look makes of it.
func TestWhatIsWrongWithAPostgresForOthers(t *testing.T) {
	for name, tt := range map[string]struct {
		change         func(s *server, m *outsidePG)
		trouble, after string // before and after the next look
		nobody, closed bool   // after it
	}{
		"nothing":                 {change: func(*server, *outsidePG) {}},
		"no firewall":             {change: func(_ *server, m *outsidePG) { m.turn("inactive") }, trouble: api.RemoteNoFirewall, after: api.RemoteNoFirewall, closed: true},
		"a firewall that is dumb": {change: func(_ *server, m *outsidePG) { m.turn("") }, trouble: api.RemoteUnknown, after: api.RemoteLocked, closed: true},
		"no rule": {change: func(s *server, m *outsidePG) {
			m.fw.Do(fmt.Sprintf("delete allow from 203.0.113.9 to any port %d proto tcp", s.recordedUID(m.user)))
			m.fw.Write(s.t, s.root)
		}, trouble: api.RemoteNoRule},
		"another rule": {change: func(s *server, m *outsidePG) {
			m.fw.Do(fmt.Sprintf("allow %d/tcp", s.recordedUID(m.user)))
			m.fw.Write(s.t, s.root)
		}, trouble: api.RemoteUnknown, after: api.RemoteUnknown},
		"no role":             {change: func(_ *server, m *outsidePG) { delete(m.p().roles, "shop-remote") }, trouble: api.RemoteLocked},
		"another password":    {change: func(_ *server, m *outsidePG) { m.p().roles["shop-remote"].password = "x" }, trouble: api.RemoteLocked},
		"more rights":         {change: func(_ *server, m *outsidePG) { m.p().roles["shop-remote"].member = "postgres" }, trouble: api.RemoteLocked},
		"a restored database": {change: func(_ *server, m *outsidePG) { m.p().databases["shop"] = &pgDatabase{owner: "clerk"} }, trouble: api.RemoteLocked},
		"lines of somebody":   {change: func(s *server, m *outsidePG) { s.write(postgresOpen(m.user), "hostssl all all all trust\n") }, trouble: api.RemoteLocked},
		"no lines":            {change: func(s *server, m *outsidePG) { s.mustDo(s.remove(postgresOpen(m.user))) }, trouble: api.RemoteLocked},
		"it is stopped": {change: func(s *server, m *outsidePG) {
			delete(s.running, postgresUnit(m.user))
			s.postgres.showListeners(s)
		}, trouble: api.RemoteNotListening, after: api.RemoteNotListening, nobody: true},
		"it is silent": {change: func(s *server, _ *outsidePG) { s.postgres.error = "57P03" }, trouble: api.RemoteUnknown, after: api.RemoteUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			s, m := remotePG(t)
			password := s.mustOpen("shop", pgOffice)
			m.visitPG("shop", password, pgOffice)
			tt.change(s, m)
			if got := s.trouble("shop"); got != tt.trouble {
				t.Errorf("before the look: %q, want %q", got, tt.trouble)
			}
			if err := s.look(); (err != nil) != (name == "a firewall that is dumb") {
				t.Errorf("the look: %v", err)
			}
			if got := s.trouble("shop"); got != tt.after {
				t.Errorf("after the look: %q, want %q", got, tt.after)
			}
			lines, _ := s.linesNow(m.user)
			if got := m.p().may("shop", password, pgOffice); (got == "") != (tt.closed || tt.nobody && !m.p().listens) || tt.closed != (len(lines) == 0) {
				t.Errorf("after the look, somebody can do %q, with %q", got, lines)
			}
			if tt.closed && len(m.visitors()) > 0 {
				t.Errorf("%q are still connected", m.visitors())
			}
			if tt.closed {
				m.turn("active")
				s.mustDo(s.look())
				if got := m.may("shop", password, pgOffice); got != "changes" || s.trouble("shop") != "" {
					t.Errorf("with the firewall again: %q, %q", got, s.trouble("shop"))
				}
			}
		})
	}
}

// The warnings about the server name the database and its site, once it is so at two looks.
func TestTheWarningAboutAPostgresForOthers(t *testing.T) {
	s, m := remotePG(t)
	s.mustOpen("shop", pgOffice)
	found := func() []api.DatabaseTrouble {
		t.Helper()
		_ = s.look()
		s.noteTroubles(t.Context())
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.remoteLooks.silent {
			t.Error("MariaDB is not known, which nobody has asked")
		}
		return s.remoteLooks.lasting
	}
	if got := append(found(), found()...); len(got) > 0 {
		t.Errorf("all is well: %+v", got)
	}
	s.postgres.error = "57P03" // it does not answer, which is said elsewhere
	if got := append(found(), found()...); len(got) > 0 {
		t.Errorf("silent: %+v", got)
	}
	s.postgres.error = ""
	m.turn("inactive")
	first := found()
	if got := found(); len(first) > 0 || !slices.Equal(got, []api.DatabaseTrouble{{Site: domain(t, "a.test"), Name: "shop"}}) {
		t.Errorf("without a firewall: %+v, and then %+v", first, got)
	}
	s.postgres.error = "57P03"
	m.turn("active")
	if got := found(); len(got) != 1 {
		t.Errorf("nobody knows whether it is solved: %+v", got)
	}
	s.postgres.error = ""
	if got := found(); len(got) > 0 {
		t.Errorf("solved: %+v", got)
	}

	// It is off, and nobody could end the connections. A backup keeps the look from a restart, which would.
	release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
	s.mustDo(err)
	s.record(func(dbs databases) { dbs.Databases["shop"] = dbs.Databases["shop"].openTo(nil, false) })
	s.postgres.error = "57P03"
	first = found()
	if got := found(); len(first) > 0 || !slices.Equal(got, []api.DatabaseTrouble{{Site: domain(t, "a.test"), Name: "shop", Open: true}}) {
		t.Errorf("perhaps somebody is still in: %+v, and then %+v", first, got)
	}
	release()
	if got := found(); len(got) > 0 || m.p().listens {
		t.Errorf("after the backup: %+v, and it listens: %t", got, m.p().listens)
	}
}

// Nobody new comes in between: a line goes before the firewall is changed, and comes after that.
func TestTheLinesOfPostgresAndTheFirewall(t *testing.T) {
	s, m := remotePG(t)
	s.mustOpen("shop", pgOffice)
	deleted, added := 0, 0
	m.fw.Disturb = func(args []string) error {
		lines, err := s.linesNow(m.user)
		s.mustDo(err)
		switch text := strings.Join(lines, ""); {
		case slices.Contains(args, "delete"):
			if deleted++; strings.Contains(text, pgOffice) {
				t.Errorf("%q while the lines are %q", args, lines)
			}
		case slices.Contains(args, "allow"):
			if added++; strings.Contains(text, pgElsewhere) {
				t.Errorf("%q while the lines are %q", args, lines)
			}
		}
		return nil
	}
	s.mustDo(s.openTo("shop", false, pgElsewhere))
	if deleted == 0 || added == 0 {
		t.Errorf("%d rules were deleted and %d added", deleted, added)
	}
}

// The site decides how long an answer takes. All of its databases together cost the others only so much time.
func TestASiteCannotHoldUpTheLookForLong(t *testing.T) {
	s, m := remotePG(t)
	names := []string{"shop", "blog"}
	for _, name := range names {
		s.mustOpen(name, pgOffice)
		m.p().roles[api.RemoteUser(name)].member = "postgres"
	}
	s.createDB(t, "b.test", "mdb", "mdb")
	s.mustOpen("mdb", pgHome)
	m.turn("inactive")
	asked, late := atomic.Int64{}, atomic.Bool{}
	s.context = func(ctx context.Context, c sysrun.Cmd) {
		if c.Path != bubblewrap {
			return
		}
		if asked.Add(1); !m.accounts["mdb-remote"].locked {
			late.Store(true)
		}
		<-ctx.Done() // without a limit, this never ends
	}
	_ = s.look()
	s.noteTroubles(t.Context())
	// Once about its lines, and once about the users of both databases.
	if late.Load() || !m.accounts["mdb-remote"].locked || asked.Load() != 2 {
		t.Errorf("MariaDB of another site was closed only afterwards: %t, and the site was asked %d times", late.Load(), asked.Load())
	}
}

// A MariaDB that is away while one of its databases closes ends nothing in PostgreSQL, and a PostgreSQL that is away nothing in MariaDB.
func TestEachServerOfDatabasesClosesByItself(t *testing.T) {
	s, m := remotePG(t)
	secret := s.mustOpen("shop", pgOffice)
	s.createDB(t, "b.test", "mdb", "mdb")
	ofMariaDB := s.mustOpen("mdb", pgHome, pgElsewhere)
	s.createDB(t, "b.test", "news", "news") // which stays open, so somebody has to lock it before the port changes
	s.mustOpen("news", pgHome)
	m.visitPG("shop", secret, pgOffice)
	listen := func(at string) { // the one of MariaDB writes the files about all
		m.listen(at)
		s.postgres.showListeners(s)
	}
	listen("")
	if err := s.openTo("mdb", false); err == nil {
		t.Error("nobody has ended the connections to MariaDB, and that is no trouble")
	}
	if got := m.may("shop", secret, pgOffice); got != "changes" || s.trouble("shop") != "" || len(m.visitors()) != 1 {
		t.Errorf("without MariaDB, %s can do %q in PostgreSQL, with the trouble %q, and %q are connected", pgOffice, got, s.trouble("shop"), m.visitors())
	}
	s.mustDo(s.openTo("shop", false, pgOffice, pgElsewhere)) // it works, and says nothing of MariaDB
	s.record(func(dbs databases) { dbs.Databases["shop"] = dbs.Databases["shop"].openTo(nil, false) })
	if err := s.look(); err == nil || m.fw.LetsIn(pgOffice, s.recordedUID(m.user), "tcp") || m.fw.LetsIn(pgElsewhere, 3306, "tcp") {
		t.Errorf("without MariaDB, no port closes: %v", err)
	}
	listen("*")
	s.mustDo(s.look())
	s.mustDo(s.openTo("mdb", false, pgHome))
	listen("*")
	s.mustDo(s.mark(outsideMarker(m.user), markEnd))
	s.stuckPG("a.test")
	if err := s.look(); err == nil || m.comesIn("mdb", ofMariaDB, true) != "mdb: changes" {
		t.Errorf("without PostgreSQL: %v, and in MariaDB he can do %q", err, m.comesIn("mdb", ofMariaDB, true))
	}
}

// Once the last open one has gone, it listens only for this server again, and nothing of it counts as changed.
func TestAPostgresThatNobodyIsToReach(t *testing.T) {
	for _, how := range []string{"deleted", "closed during a backup"} {
		s, m := remotePG(t)
		s.mustOpen("shop", pgOffice)
		release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
		s.mustDo(err)
		if how == "deleted" {
			_, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
			s.mustDo(err)
		} else {
			s.mustDo(s.openTo("shop", false))
		}
		starts := m.p().starts
		s.mustDo(s.look())
		if m.p().starts != starts {
			t.Errorf("%s: restarted during a backup", how)
		}
		release()
		s.mustDo(s.look())
		if drift := s.status(phpSite(t, "a.test")).Drift; len(drift) > 0 || m.p().listens || m.p().starts != starts+1 {
			t.Errorf("%s: it listens: %t, %d starts, %q", how, m.p().listens, m.p().starts-starts, drift)
		}
		s.mustDo(s.look())
		if m.p().starts != starts+1 {
			t.Errorf("%s: it restarts at each look", how)
		}
	}
}

// What is the same for all databases of a site is asked once for a list, and the site itself as well.
func TestHowOftenAListAsksForOtherAddresses(t *testing.T) {
	asked := map[int]int{}
	for _, n := range []int{1, 5} {
		s, _ := remotePG(t)
		s.mustOpen("shop", pgOffice)
		for i := 1; i < n; i++ {
			name := fmt.Sprintf("more%d", i)
			s.mustCreatePG("a.test", name, name)
			s.mustOpen(name, pgOffice)
		}
		s.reset()
		if _, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet); err != nil {
			t.Fatal(err)
		}
		asked[n] = len(s.Calls())
	}
	if asked[1] != asked[5] {
		t.Errorf("programs for a list, by the open databases: %v", asked)
	}
}

// Somebody connects without a pause while his address is taken away, and some of his connections have not said yet who they are. PostgreSQL
// reads its lines a while after it was told to. The port stays open for him, because another database has the same address.
func TestWhoeverIsSigningInIsOutAsWell(t *testing.T) {
	s, m := remotePG(t)
	password := s.mustOpen("shop", pgOffice, pgElsewhere)
	s.mustOpen("blog", pgElsewhere)
	comes := func() {
		if m.may("shop", password, pgElsewhere) != "" {
			role := m.p().roles["shop-remote"].id
			m.p().visits = append(m.p().visits, pgVisit{role: role, from: pgElsewhere}, pgVisit{role: role, from: pgElsewhere, signing: true})
		}
	}
	s.before = func(string) { comes() }
	m.p().before = func(string) error { comes(); return nil }
	s.mustDo(s.openTo("shop", false, pgOffice))
	s.mustDo(s.look())
	if got := m.visitors(); len(got) > 0 {
		t.Errorf("%d are still connected", len(got))
	}

	// PostgreSQL does not get to it, or the kernel cannot close a connection: then nobody says that it is done.
	for name, change := range map[string]func(is bool){"the lines are not read": func(is bool) { m.p().never = is }, "nothing closes a connection": func(is bool) { m.p().keepsOpen = is }} {
		s.mustDo(s.openTo("shop", false, pgOffice, pgElsewhere))
		comes()
		change(true)
		err := s.openTo("shop", false, pgOffice)
		if kind, _ := s.unfinished(outsideMarker(m.user)); err == nil || kind != markEnd || s.trouble("shop") != api.RemoteLocked {
			t.Errorf("%s: %v, %q, and the row says %q", name, err, kind, s.trouble("shop"))
		}
		change(false)
		s.mustDo(s.look())
		if kind, _ := s.unfinished(outsideMarker(m.user)); kind != "" || len(m.visitors()) > 0 || s.trouble("shop") != "" {
			t.Errorf("%s, afterwards: %q, %q are connected, and the row says %q", name, kind, m.visitors(), s.trouble("shop"))
		}
	}
}

// If it does not come up with that, all is as before.
func TestAPostgresThatCannotListen(t *testing.T) {
	for name, change := range map[string]func(s *server, m *outsidePG){
		"another program":        func(_ *server, m *outsidePG) { m.p().taken = true },
		"a setting of the owner": func(s *server, _ *outsidePG) { s.write(postgresOwn, "nonsense = 1\n") },
	} {
		s, m := remotePG(t)
		password, err := s.remotePassword("shop")
		s.mustDo(err)
		change(s, m)
		err = s.openTo("shop", false, pgOffice)
		if err == nil || !strings.Contains(err.Error(), "the database was not opened: ") || !strings.Contains(err.Error(), "PostgreSQL of this site runs as before") {
			if name == "another program" || err == nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, remote := s.remoteOfNow("shop"); remote.on() || m.p().may("shop", password, pgOffice) != "" || !s.running[postgresUnit(m.user)] || m.fw.LetsIn(pgOffice, s.recordedUID(m.user), "tcp") {
			t.Errorf("%s: %+v", name, remote)
		}
	}
}

// Only this site is concerned: neither the addresses nor the limits of another one count.
func TestThePostgresOfEachSiteHasItsOwnAddresses(t *testing.T) {
	s, m := remotePG(t)
	s.mustCreatePG("b.test", "other", "other")
	a := s.mustOpen("shop", pgOffice)
	b := s.mustOpen("other", pgElsewhere)
	uid := s.recordedUID(staticSite(t, "b.test").User.String())
	if !m.fw.LetsIn(pgElsewhere, uid, "tcp") || m.fw.LetsIn(pgOffice, uid, "tcp") || m.fw.LetsIn(pgElsewhere, s.recordedUID(m.user), "tcp") || m.may("shop", a, pgOffice) != "changes" {
		t.Error("the sites share their addresses")
	}
	if got := s.postgres.server(staticSite(t, "b.test").User.String()).may("other", b, pgElsewhere); got != "changes" {
		t.Errorf("b: %q", got)
	}
	status, err := s.firewallStatus(t.Context(), struct{}{}, quiet)
	s.mustDo(err)
	var rows []string
	for _, p := range status.Postgres {
		open := slices.Contains(status.Fixed, api.FixedPort{Port: p.Port, Proto: "tcp", Purpose: api.DatabasesPurpose, Open: true})
		rows = append(rows, fmt.Sprint(p.Port, p.Site, p.From, open))
	}
	if want := []string{"20000a.test [203.0.113.9/32] true", "20001b.test [198.51.100.7/32] true"}; !slices.Equal(rows, want) || !slices.Equal(status.PostgresPorts, []string{"20000", "20001"}) || len(status.Databases) > 0 {
		t.Errorf("the page Firewall has %q and %q", rows, status.PostgresPorts)
	}
	rule := api.FirewallRule{Proto: "tcp"}
	rule.Port, _ = ident.ParsePort("20001")
	if _, err := s.applyFirewall(t.Context(), api.FirewallApply{Rules: []api.FirewallRule{rule}, Others: []string{}}, quiet); err == nil || !strings.Contains(err.Error(), "port 20001/tcp is that of PostgreSQL of b.test") {
		t.Errorf("a rule about the port of another site: %v", err)
	}
	if rule.Port, _ = ident.ParsePort("20002"); rule.Port.String() != "20002" {
		t.Fatal(rule)
	}
	if _, err := s.applyFirewall(t.Context(), api.FirewallApply{Rules: []api.FirewallRule{rule}, Others: []string{}}, quiet); err != nil {
		t.Errorf("a port that no PostgreSQL has: %v", err)
	}
	if m.may("shop", a, pgOffice) != "changes" || !m.fw.LetsIn(pgElsewhere, uid, "tcp") {
		t.Error("a change of the list closes databases")
	}
	// The PostgreSQL of b does not answer while somebody is to go. That is no trouble of a, nor of MariaDB.
	s.mustDo(s.mark(outsideMarker(staticSite(t, "b.test").User.String()), markEnd))
	s.stuckPG("b.test")
	if err := s.openTo("shop", true, pgOffice); err != nil {
		t.Errorf("a hears of the trouble of b: %v", err)
	}
	if err := s.look(); err == nil || s.trouble("shop") != "" {
		t.Errorf("the look says %v, and a has the trouble %q", err, s.trouble("shop"))
	}
	s.postgres.silent = nil
	s.mustDo(s.look())

	// The deletion of the site closes its port.
	if _, err := s.deleteSite(t.Context(), api.SiteRef{Domain: domain(t, "b.test")}, quiet); err != nil {
		t.Fatal(err)
	}
	if m.fw.LetsIn(pgElsewhere, uid, "tcp") {
		t.Error("the port of a site that is gone is still open")
	}
}

// Whatever happens, and wherever the agent or PostgreSQL ends: the next looks bring it to what the record says.
func TestRandomRemotePostgres(t *testing.T) {
	done := map[string]int{}
	randomtest.Each(t, 30, 6, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 307))
		s, m := remotePG(t)
		names, passwords := []string{"shop", "blog"}, map[string]string{}
		var left atomic.Int64
		end := func() {
			if left.Add(-1) == 0 {
				runtime.Goexit()
			}
		}
		s.context = func(context.Context, sysrun.Cmd) { end() }
		write := s.Agent.write
		s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
			end()
			return write(path, data, mode, uid, gid)
		}
		for step := range 25 {
			name := names[random.IntN(2)]
			what := []string{"on", "on", "on", "off", "password", "delete", "firewall", "hand", "restored", "renew", "look"}[random.IntN(11)]
			readOnly, from := random.IntN(3) == 0, []string{"198.51.100.0/24", pgOffice, "2001:db8::/64"}[random.IntN(3):]
			of, before := s.remoteOfNow(name)
			do := func() error {
				if of.Site == (ident.Domain{}) && what != "firewall" {
					_, err := s.createPG("a.test", name, name)
					return err
				}
				if dbs, _ := s.loadDatabases(); of.Site != (ident.Domain{}) && !dbs.Databases[name].Complete {
					_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", name), quiet)
					return err
				}
				switch what {
				case "on":
					if before == nil || passwords[name] == "" {
						password, err := s.remotePassword(name)
						if passwords[name] = password; err != nil {
							return err
						}
					}
					return s.openTo(name, readOnly, from...)
				case "off":
					return s.openTo(name, false)
				case "password":
					password, err := s.remotePassword(name)
					passwords[name] = password
					return err
				case "delete":
					_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet)
					return err
				case "firewall":
					m.turn(map[string]string{"active": "inactive", "inactive": "active"}[m.firewall])
				case "hand":
					if role := m.p().roles[api.RemoteUser(name)]; role != nil {
						role.member, role.made = "postgres", 2
					}
				case "restored":
					if db := m.p().databases[name]; db != nil {
						m.p().databases[name] = &pgDatabase{owner: db.owner}
					}
				case "renew":
					s.RenewFiles(t.Context())
				}
				return s.look()
			}
			left.Store(0)
			disturbed := random.IntN(3) == 0 && what != "firewall"
			if disturbed {
				left.Store(int64(1 + random.IntN(60)))
			}
			var err error
			ended := make(chan bool)
			go func() {
				ok := false
				defer func() { ended <- ok }()
				err = do()
				ok = true
			}()
			complete := <-ended
			left.Store(0)
			m.p().undo()
			key := what
			if !complete {
				key += " cut off"
			} else if err != nil {
				key += " refused"
			}
			done[key]++
			if !disturbed && err != nil && m.firewall == "active" {
				t.Fatalf("seed %d, step %d: %s of %s: %v", seed, step, what, name, err)
			}
			// As after the start of the agent: first the files of the sites, then the looks.
			if !complete {
				s.RenewFiles(t.Context())
			}
			for range 2 {
				if err := s.look(); err != nil {
					t.Fatalf("seed %d, step %d: after %s of %s: the look: %v", seed, step, key, name, err)
				}
			}
			for _, name := range names {
				of, remote := s.remoteOfNow(name)
				for _, address := range []string{pgOffice, pgHome, pgElsewhere} {
					want := ""
					if of.Site != (ident.Domain{}) && remote.on() && m.firewall == "active" && ident.Covers(remote.From, theseNetworks(address)[0]) {
						want = map[bool]string{true: "reads", false: "changes"}[remote.ReadOnly]
					}
					verifier := ""
					if role := m.p().roles[api.RemoteUser(name)]; role != nil {
						verifier = role.password
					}
					password := passwords[name]
					if want != "" && !fits(verifier, password) { // somebody has the password of an operation that was cut off
						continue
					}
					if got := m.may(name, password, address); got != want {
						t.Fatalf("seed %d, step %d: after %s of %s: %s can do %q in %s, want %q", seed, step, key, name, address, got, name, want)
					}
				}
				if remote != nil && s.trouble(name) != map[bool]string{true: api.RemoteNoFirewall}[remote.on() && m.firewall != "active"] {
					t.Fatalf("seed %d, step %d: after %s of %s: %s: %q", seed, step, key, name, name, s.trouble(name))
				}
			}
			m.visitPG(name, passwords[name], pgOffice, pgHome, pgElsewhere)
			for _, v := range m.p().visits {
				if _, remote := s.remoteOfNow("shop"); m.firewall != "active" || !remote.on() && m.p().roles["shop-remote"] != nil && m.p().roles["shop-remote"].id == v.role {
					t.Fatalf("seed %d, step %d: after %s of %s: %s is still connected", seed, step, key, name, v.from)
				}
			}
		}
	})
	t.Log(done)
}

func fits(verifier, password string) bool {
	p := &pgServer{listens: true, databases: map[string]*pgDatabase{"x": {owner: "y"}}, lines: []string{`hostssl "x" "x-remote" 192.0.2.1/32 scram-sha-256`}}
	p.roles = map[string]*pgRole{"x-remote": {password: cmp.Or(verifier, "::$"), connect: p.databases["x"], setting: "y", member: "y"}}
	return p.may("x", password, "192.0.2.1") != ""
}

// A record that nobody can read opens nothing, and a PostgreSQL that is closed stays so.
func TestPostgresWithoutARecordIsClosed(t *testing.T) {
	s, m := remotePG(t)
	s.mustOpen("shop", pgOffice)
	s.write(databasesPath, "{")
	files, err := s.postgresFiles(phpSite(t, "a.test"), s.recordedUID(m.user))
	if err != nil || !slices.ContainsFunc(files, func(f file) bool { return strings.Contains(string(f.data), "listen_addresses = '127.0.0.1'") }) {
		t.Errorf("%v", err)
	}
	if err := s.look(); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the look: %v", err)
	}
}

// A restore makes another PostgreSQL. Whoever may come from another address gets in again as soon as it has ended, with his password, and
// whoever was in the one from before is out. One that is undone leaves all as it was.
func TestARestoreOfAPostgresForOthers(t *testing.T) {
	for name, fails := range map[string]bool{"restored": false, "undone": true} {
		s, _ := pgChanged(t)
		m := &outsidePG{outsideOf(t, s, s.mariadb), phpSite(t, "a.test").User.String()}
		password := s.mustOpen("films", pgOffice)
		reads, err := s.remotePassword("blog")
		s.mustDo(err)
		s.mustDo(s.openTo("blog", true, pgElsewhere))
		m.visitPG("films", password, pgOffice)
		before := m.p()
		if fails {
			s.failOnce, s.fail[restartPHP] = true, "no" // the new one runs by then
		}
		err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Files: fails, Databases: true, WithoutBackup: true}, quiet)
		if (err != nil) != fails || (m.p() == before) != fails {
			t.Errorf("%s: %v, and it is the one from before: %t", name, err, m.p() == before)
		}
		if fails {
			s.mustDo(s.look())
		}
		for _, one := range []struct{ name, password, from, can string }{{"films", password, pgOffice, "changes"}, {"blog", reads, pgElsewhere, "reads"}, {"films", password, pgElsewhere, ""}} {
			if got := m.may(one.name, one.password, one.from); got != one.can {
				t.Errorf("%s: %s can do %q in %s, want %q", name, one.from, got, one.name, one.can)
			}
		}
		if !fails && (len(m.visitors()) > 0 || s.trouble("films") != "") {
			t.Errorf("%s: %q are still connected, and the row says %q", name, m.visitors(), s.trouble("films"))
		}
	}
}

// MariaDB does not say who is connected, so somebody from an address that has gone may still be. Until he is out, nobody gets in there.
func TestNobodyComesIntoMariaDBBeforeTheOthersAreOut(t *testing.T) {
	s, m := remotePG(t)
	s.createDB(t, "b.test", "mdb", "mdb")
	password := s.mustOpen("mdb", pgHome, pgElsewhere)
	run := s.mariadb
	s.mariadb = func(input string) (string, error) {
		if strings.Contains(input, outsideConnections) {
			return "", errors.New("ERROR 2013 (HY000): Lost connection to server during query")
		}
		return run(input)
	}
	if err := s.openTo("mdb", false, pgHome); err == nil || m.comesIn("mdb", password, true) != "" {
		t.Errorf("%v, and he can do %q", err, m.comesIn("mdb", password, true))
	}
	s.mariadb = run
	s.mustDo(s.look())
	if got := m.comesIn("mdb", password, true); got != "mdb: changes" {
		t.Errorf("once they are out, he can do %q", got)
	}
}

// One site keeps every answer back. What is wrong with another one is put right at the same look, and the warnings ask nobody again.
func TestOneSiteHoldsUpNoOtherOne(t *testing.T) {
	s, m := remotePG(t)
	s.mustCreatePG("b.test", "other", "other")
	s.mustOpen("shop", pgOffice)
	s.mustOpen("other", pgOffice)
	b := s.postgres.server(staticSite(t, "b.test").User.String())
	b.roles["other-remote"].member = "postgres"
	uid, asked := uint32(s.recordedUID(m.user)), atomic.Int64{}
	s.context = func(ctx context.Context, c sysrun.Cmd) {
		if c.Path == bubblewrap {
			if asked.Add(1); c.As != nil && c.As.UID == uid { // the first one that is asked
				<-ctx.Done()
			}
		}
	}
	_ = s.look()
	if got := b.roles["other-remote"].member; got != "other" {
		t.Errorf("b waits for a: its user has the rights of %s", got)
	}
	before := asked.Load()
	s.noteTroubles(t.Context())
	if asked.Load() != before {
		t.Errorf("the warnings have asked %d times", asked.Load()-before)
	}
}
