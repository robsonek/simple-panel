package agent

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// Somebody on the server can lock an account, add one or change it. What lets in more goes, and what he has locked stays so.
func TestAccountsThatWereChangedOnTheServer(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	password := s.letIn("shop", "203.0.113.9", "198.51.100.0/24")
	accounts := m.accounts["shop-remote"]
	const exact, network = "203.0.113.9", "198.51.100.0/255.255.255.0"
	in := func(address string) bool { return m.signIn(address, "shop-remote", password, true) != nil }
	list := func() api.RemoteAccess { return *s.databasesOf(t, "a.test")[0].Remote }
	if got := list(); got.Others || len(got.Out) != 0 || got.Unknown || got.Unfinished || len(got.From) != 2 {
		t.Errorf("all is well: %+v", got)
	}

	accounts["%"] = &outsideAccount{hash: nativeHash("x"), rights: map[string]string{"shop": "rw"}}
	accounts[exact].locked = true
	accounts[network].ssl = false
	m.connect("192.0.2.1", "shop-remote", "x")
	if got := list(); !got.Others || !slices.Equal(got.Out, theseNetworks(exact)) {
		t.Errorf("changed: %+v", got)
	}
	if !s.repairRemote(t.Context()) {
		t.Error("the repair has failed")
	}
	if in(exact) || !in("198.51.100.7") || m.signIn("198.51.100.7", "shop-remote", password, false) != nil || m.signIn("192.0.2.1", "shop-remote", "x", true) != nil || len(m.open) > 0 {
		t.Errorf("after the repair: %+v, %+v", accounts, m.open)
	}
	if got := list(); got.Others || len(got.Out) != 1 {
		t.Errorf("after the repair: %+v", got)
	}

	// Whoever comes in can give himself another password. That of the record counts.
	accounts[network].hash = nativeHash("mine")
	s.repairRemote(t.Context())
	if !in("198.51.100.7") {
		t.Error("the password of the record does not count")
	}

	// To let him in again opens something, and has to be confirmed.
	req := s.remoteRequest("shop", theseNetworks(exact, "198.51.100.0/24")...)
	req.Opens = false
	_, err := s.setRemote(t.Context(), req, quiet)
	wantCode(t, "a locked one", err, rpc.CodeConflict, "203.0.113.9")
	if s.letIn("shop", exact); in(exact) || len(list().Out) != 0 { // with another password
		t.Errorf("confirmed: %+v", list())
	}

	// A record without a password lets nobody in, and is not taken for one without access.
	s.write(databasesPath, regexp.MustCompile(`"Hash": "[^"]+"`).ReplaceAllString(s.read(databasesPath), `"Hash": ""`))
	if s.repairRemote(t.Context()) {
		t.Error("a damaged record was taken for a good one")
	}
}

// A deletion that has broken off after the accounts were gone brings no access back, whoever keeps the database.
func TestADeletionTakesTheAccessFirst(t *testing.T) {
	for _, unfinished := range []bool{false, true} {
		for cut := 1; ; cut++ {
			s, m := remoteServer(t)
			s.createDB(t, "a.test", "shop", "shop")
			password := s.letIn("shop", "203.0.113.9")
			if unfinished { // the agent would go on with that
				dbs, _ := s.loadDatabases()
				dbs.Databases["shop"].Remote.Unfinished = true
				if err := s.saveDatabases(dbs); err != nil {
					t.Fatal(err)
				}
			}
			m.connect("203.0.113.9", "shop-remote", password)
			m.cut = cut
			_, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet)
			if err == nil && m.cut > 0 {
				if len(m.accounts["shop-remote"]) != 0 || len(m.open) != 0 {
					t.Errorf("left: %v %v", m.accounts, m.open)
				}
				break
			}
			m.cut = 0
			list := s.databasesOf(t, "a.test")
			if len(list) == 1 && list[0].Remote != nil && len(list[0].Remote.From) > 0 {
				if m.signIn("203.0.113.9", "shop-remote", password, true) == nil {
					t.Errorf("cut %d: it says that somebody comes in, and nobody does", cut)
				}
				continue // nothing has begun
			}
			s.repairRemote(t.Context())
			if m.signIn("203.0.113.9", "shop-remote", password, true) != nil || len(m.open) != 0 {
				t.Errorf("cut %d: somebody comes in", cut)
			}
		}
	}
}

// If it cannot be noted, or MariaDB does not say which accounts there are, nothing of it is done.
func TestADeletionThatCannotCloseTheAccess(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	password := s.letIn("shop", "203.0.113.9")
	refused := func(name string) {
		t.Helper()
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err == nil || changes(s.statements()) || len(s.databasesOf(t, "a.test")) != 1 {
			t.Errorf("%s: %v: %s", name, err, s.statements())
		}
	}
	s.reset()
	restore := s.readOnly()
	refused("nothing can be noted")
	restore()
	m.answer = func(string) string { return "" }
	refused("half of an answer")
	m.answer, m.silent = nil, true
	refused("no answer")
	m.silent = false
	if m.signIn("203.0.113.9", "shop-remote", password, true) == nil {
		t.Error("the access has ended")
	}
}

// What has failed is finished some minutes later, and without any access nobody is asked.
func TestTheAgentFinishesAnAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, m := remoteServer(t)
		s.createDB(t, "a.test", "shop", "shop")
		s.reset()
		go s.KeepRemote(t.Context())
		time.Sleep(24 * time.Hour)
		if sent := s.statements(); sent != "" {
			t.Errorf("without an access: %s", sent)
		}
		password := s.letIn("shop", "203.0.113.9", "198.51.100.24")
		m.cut = 5
		if _, err := s.setRemote(t.Context(), s.remoteRequest("shop", theseNetworks("203.0.113.9")...), quiet); err == nil {
			t.Fatal("it was not cut off")
		} else {
			wantCode(t, "cut off", err, rpc.CodeFailed, "The panel goes on with it by itself")
		}
		time.Sleep(renewAgain + time.Second)
		if m.signIn("198.51.100.24", "shop-remote", password, true) != nil || m.signIn("203.0.113.9", "shop-remote", password, true) == nil {
			t.Errorf("not finished: %+v", m.accounts)
		}
	})
}

// remoteModel is who is to come in, as those who have asked know it.
type remoteModel struct {
	from     []netip.Prefix
	readOnly bool
	password string // "" if nobody knows it
}

// The addresses that TestRandomRemoteAccess tries, one for each part of the networks that it uses.
var (
	triedNetworks  = theseNetworks("203.0.113.9", "198.51.100.0/24", "198.51.100.24", "10.0.0.0/8", "2001:db8:1:2::/64", "2001:db8:1::/64", "2001:db8:1::/48", "2001:db8:1:2::5", "192.0.96.0/19", "192.0.100.5")
	triedAddresses = []string{"203.0.113.9", "198.51.100.24", "198.51.100.7", "10.1.2.3", "2001:db8:1:2::5", "2001:db8:1:2:a::1", "2001:db8:1::9", "2001:db8:1:0:7:7:7:7", "2001:db8:1:f::1",
		"192.0.100.5", "192.0.97.1", "192.0.2.1", "2001:db8:9::1", "127.0.0.1", "::1"}
)

func (r remoteModel) lets(address string) bool {
	return slices.ContainsFunc(r.from, func(network netip.Prefix) bool { return network.Contains(netip.MustParseAddr(address)) })
}

func (r remoteModel) opens(than remoteModel) bool {
	return slices.ContainsFunc(triedAddresses, func(address string) bool {
		return r.lets(address) && (!than.lets(address) || than.readOnly && !r.readOnly)
	})
}

// fits says what MariaDB does otherwise than a model, or "".
func (m *outsideMaria) fits(name string, r remoteModel, known []string) string {
	for _, address := range triedAddresses {
		for _, password := range known {
			account := m.signIn(address, remoteUser(name), password, true)
			want := r.lets(address) && (password == r.password || password == anyPassword)
			switch {
			case (account != nil) != want:
				return fmt.Sprintf("%s comes in: %t", address, account != nil)
			case account == nil:
			case len(account.rights) != 1 || account.rights[name] != map[bool]string{true: "r", false: "rw"}[r.readOnly]:
				return fmt.Sprintf("%s may do %v", address, account.rights)
			case m.signIn(address, remoteUser(name), password, false) != nil:
				return address + " comes in without encryption"
			}
		}
	}
	return ""
}

// fitsBut reports whether nobody comes in who is not to, although somebody may be kept out.
func (m *outsideMaria) fitsBut(name string, r remoteModel, known []string) bool {
	return !slices.ContainsFunc(triedAddresses, func(address string) bool {
		return slices.ContainsFunc(known, func(password string) bool {
			return m.signIn(address, remoteUser(name), password, true) != nil && (!r.lets(address) || password != r.password && password != anyPassword)
		})
	})
}

// Whatever is asked for in whatever order, and wherever it is cut off, those come in who were let in, and nobody else. This
// asks the accounts of MariaDB, and never the record.
func TestRandomRemoteAccess(t *testing.T) {
	done := map[string]int{}
	randomtest.Each(t, 20, 4, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 175))
		s, _, rest := backupServer(t)
		m := &outsideMaria{t: t, accounts: map[string]map[string]*outsideAccount{}, rest: rest.run}
		s.mariadb = m.run
		s.LetIntoDatabases()
		s.backUp(t)
		const name = "shop"
		present, unsure := true, false
		var now remoteModel
		known := []string{"never", anyPassword}
		for step := range 40 {
			// Without anybody who comes in, nobody can tell which password counts after one that has failed.
			if present && (unsure || len(m.accounts[remoteUser(name)]) == 0 && random.IntN(4) > 0) {
				secret, err := s.resetRemotePassword(t.Context(), s.remotePasswordOf(name), quiet)
				if err != nil {
					t.Fatal(err)
				}
				now.password = secret.Password
				known = append(known, secret.Password)
				unsure = false
			}
			was, wanted := now, now
			what := []string{"on", "on", "on", "off", "password", "password", "delete", "restore", "again", "repair"}[random.IntN(10)]
			var history []outsideConnection
			m.open = nil
			for _, address := range triedAddresses {
				m.connect(address, remoteUser(name), was.password)
			}
			history = append(history, m.open...)
			if account := random.IntN(len(triedNetworks)); random.IntN(8) == 0 && len(m.open) > 0 { // somebody makes a view
				if host := remoteHosts(triedNetworks[account])[0]; m.accounts[remoteUser(name)][host] != nil && !m.accounts[remoteUser(name)][host].locked {
					m.objects = append(m.objects, remoteObject{host, "view", "v"})
				}
			}
			if m.cut = 0; random.IntN(3) == 0 && what != "restore" {
				m.cut, m.done = 1+random.IntN(14), random.IntN(2) == 0
			}
			confirmed := true
			var err error
			switch what {
			case "on":
				wanted.from, wanted.readOnly = nil, random.IntN(3) == 0
				for _, i := range random.Perm(len(triedNetworks))[:1+random.IntN(3)] {
					wanted.from = append(wanted.from, triedNetworks[i])
				}
				req := s.remoteRequest(name, wanted.from...)
				req.ReadOnly = wanted.readOnly
				confirmed = random.IntN(3) > 0
				req.Opens = confirmed
				_, err = s.setRemote(t.Context(), req, quiet)
			case "off":
				wanted.from = nil
				_, err = s.setRemote(t.Context(), s.remoteRequest(name), quiet)
			case "password":
				var secret api.DBSecret
				secret, err = s.resetRemotePassword(t.Context(), s.remotePasswordOf(name), quiet)
				if wanted.password = secret.Password; err == nil {
					known = append(known, secret.Password)
				}
			case "delete":
				wanted = remoteModel{}
				if _, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet); err == nil {
					present, m.objects = false, nil
				}
			case "again":
				if m.cut = 0; !present {
					s.createDB(t, "a.test", name, name)
					present = true
				}
			case "restore":
				err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true}, quiet)
				if err != nil {
					t.Fatalf("seed %d step %d: %v", seed, step, err)
				}
				present = true
			case "repair":
				s.repairRemote(t.Context())
			}
			m.cut = 0
			at := fmt.Sprintf("seed %d, step %d, %s from %v to %v: %v", seed, step, what, was, wanted, err)
			if what == "on" && !confirmed && err == nil && wanted.opens(was) {
				t.Fatalf("%s: nobody has confirmed that", at)
			}
			if reported, ok := errors.AsType[*rpc.Error](err); ok && strings.Contains(reported.Message, "nobody has confirmed") && (confirmed || !wanted.opens(was)) {
				t.Fatalf("%s: a needless question", at)
			}
			reported, _ := errors.AsType[*rpc.Error](err)
			if reported != nil && strings.Contains(reported.Message, "whose access has ended, but to which something still belongs") {
				// All others come in, and nobody else, also not after the next look.
				if len(m.objects) == 0 || !s.repairRemote(t.Context()) || !m.fitsBut(name, wanted, known) {
					t.Fatalf("%s: %q", at, m.objects)
				}
				if _, err := s.setRemote(t.Context(), s.remoteRequest(name), quiet); err != nil { // so that the walk can go on
					t.Fatal(at, err)
				}
				now = wanted
				now.from = nil
				what += ", blocked"
			} else if err == nil {
				if now = wanted; m.fits(name, now, known) != "" {
					t.Fatalf("%s: %s", at, m.fits(name, now, known))
				}
			} else {
				// Before anybody goes on with it, nobody is in who was in neither.
				for _, address := range triedAddresses {
					for _, password := range known {
						if m.signIn(address, remoteUser(name), password, true) != nil && !was.lets(address) && !wanted.lets(address) {
							t.Fatalf("%s: %s comes in", at, address)
						}
					}
				}
				if !s.repairRemote(t.Context()) {
					t.Fatalf("%s: not repaired", at)
				}
				switch before, after := m.fits(name, was, known), m.fits(name, wanted, known); {
				case before == "":
				case after == "":
					now = wanted
				case len(m.objects) > 0 && m.fitsBut(name, wanted, known): // the same as above, after a cut
					if _, err := s.setRemote(t.Context(), s.remoteRequest(name), quiet); err != nil {
						t.Fatal(at, err)
					}
					now = wanted
					now.from = nil
				default:
					t.Fatalf("%s: neither as before (%s) nor as asked for (%s)", at, before, after)
				}
				unsure = what == "password" && len(now.from) == 0
				if what == "delete" && present { // somebody keeps it, without the access, but that has its password still
					now.password = was.password
					if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", name), quiet); err != nil {
						t.Fatalf("%s: %v", at, err)
					}
				}
			}
			for _, o := range m.objects {
				host := o.Host
				if m.accounts[remoteUser(name)][host] == nil && len(m.accounts[remoteUser(name)]) > 0 {
					t.Fatalf("%s: a view belongs to %s, which is gone", at, host)
				}
			}
			for _, c := range m.open {
				if m.signIn(c.address, c.user, c.password, true) == nil {
					t.Fatalf("%s: %s is still connected", at, c.address)
				}
			}
			if what == "restore" && len(history) > 0 && slices.ContainsFunc(m.open, func(outsideConnection) bool { return !was.lets(m.open[0].address) }) {
				t.Fatalf("%s: wrong connections", at)
			}
			done[what+map[bool]string{true: "", false: ", failed"}[err == nil]]++
		}
	})
	t.Logf("%v", done)
}

func TestARestoreEndsConnectionsFromOtherAddresses(t *testing.T) {
	s, _, rest := backupServer(t)
	kills := 0
	m := &outsideMaria{t: t, accounts: map[string]map[string]*outsideAccount{}}
	m.rest = func(statements string) (string, error) {
		if strings.HasPrefix(statements, "RENAME TABLE") && kills == 0 {
			t.Error("the tables move while somebody is connected from another address")
		}
		return rest.run(statements)
	}
	s.mariadb = func(statements string) (string, error) {
		kills += strings.Count(statements, "KILL CONNECTION USER `shop-remote`")
		return m.run(statements)
	}
	s.LetIntoDatabases()
	s.backUp(t)
	password := s.letIn("shop", "203.0.113.9")
	kills = 0
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Databases: true})
	if kills == 0 || m.signIn("203.0.113.9", "shop-remote", password, true) == nil {
		t.Errorf("%d times, %+v", kills, m.accounts)
	}
	// The way back ends them as well.
	kills, rest.during = 0, func(statement string) error {
		if strings.HasPrefix(statement, "RENAME TABLE") {
			rest.during = nil
			return errors.New("ERROR 1234 (HY000)")
		}
		return nil
	}
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true}, quiet); err == nil || kills < 2 {
		t.Errorf("undone: %d times, %v", kills, err)
	}
	// A database that comes back is not open to those from before.
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Databases: true})
	if got := s.databasesOf(t, "a.test"); len(got) != 1 || got[0].Remote != nil || len(m.accounts["shop-remote"]) != 0 {
		t.Errorf("after a deletion: %+v %v", got, m.accounts)
	}
	if strings.Contains(s.read(databasesPath), hex.EncodeToString([]byte(password))) {
		t.Error("the record has the password")
	}
}
