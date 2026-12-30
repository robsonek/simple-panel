package agent

import (
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"os"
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

	if s.letIn("shop", exact); in(exact) || len(list().Out) != 0 { // with another password
		t.Errorf("confirmed: %+v", list())
	}

	// The rights of an account that is locked can count for the others, see signIn.
	req := s.remoteRequest("shop", theseNetworks("198.51.100.0/24")...)
	req.ReadOnly = true
	if _, err := s.setRemote(t.Context(), req, quiet); err != nil {
		t.Fatal(err)
	}
	m.connect("198.51.100.7", "shop-remote", anyPassword)
	accounts["198.51.100.24"] = &outsideAccount{locked: true, rights: map[string]string{"shop": "rw"}}
	kills := len(m.open)
	if got := list(); !got.Others || kills != 1 {
		t.Errorf("one that is locked, with other rights: %+v, %d", got, kills)
	}
	m.open[0].password = "what he had" // so he cannot come back
	if s.repairRemote(t.Context()); len(m.open) != 0 || list().Others || m.signIn("198.51.100.7", "shop-remote", anyPassword, true).rights["shop"] != "r" {
		t.Errorf("he can write as long as he is connected: %+v, %+v", m.open, list())
	}

	// MariaDB says no word if it has not done something.
	m.ignores = " ACCOUNT LOCK"
	if _, err := s.setRemote(t.Context(), s.remoteRequest("shop"), quiet); err == nil || !list().Unfinished {
		t.Errorf("nobody has looked whether it is so: %v", err)
	}
	m.ignores = ""
	s.repairRemote(t.Context())
	if s.letIn("shop", exact); !in(exact) && len(list().Out) > 0 {
		t.Errorf("after that: %+v", list())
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

// The second attempt gives the other databases of the site their connections back, although the first one has closed the access.
func TestADeletionThatBreaksOffGivesTheConnectionsBack(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	s.createDB(t, "a.test", "blog", "blog")
	s.letIn("shop", "203.0.113.9")
	m.cut = 9
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err == nil {
		t.Fatal("it was not cut off")
	}
	s.reset()
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	if sent := s.statements(); !strings.Contains(sent, "ALTER USER IF EXISTS `blog`@`localhost`, `blog`@`127.0.0.1` WITH MAX_USER_CONNECTIONS 75") {
		t.Errorf("the other database was told nothing: %s", sent)
	}
}

// A repair locks accounts for a moment that are to stay open. If it is cut off, the next one opens them again, but not while
// a restore moves the tables.
func TestARepairThatIsCutOff(t *testing.T) {
	for cut := 1; ; cut++ {
		s, m := remoteServer(t)
		s.createDB(t, "a.test", "shop", "shop")
		password := s.letIn("shop", "203.0.113.9")
		in := func() bool { return m.signIn("203.0.113.9", "shop-remote", password, true) != nil }
		m.accounts["shop-remote"]["203.0.113.9"].ssl = false // somebody has changed that on the server
		m.cut = cut
		done := s.repairRemote(t.Context())
		if done && m.cut > 0 {
			break
		}
		m.cut = 0
		if !in() {
			if err := os.MkdirAll(s.at(restoreDir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := s.beginJournal(t.Context(), &restoreJournal{Site: domain(t, "a.test"), Phase: phaseReplacing}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if s.repairRemote(t.Context()); in() {
				t.Errorf("cut %d: somebody was let in during a restore", cut)
			}
			if err := os.RemoveAll(s.at(journalDir(domain(t, "a.test")))); err != nil {
				t.Fatal(err)
			}
		}
		if !s.repairRemote(t.Context()) || !in() || m.signIn("203.0.113.9", "shop-remote", password, false) != nil {
			t.Errorf("cut %d: not repaired: %+v", cut, m.accounts)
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
	s.halfAnswers = true
	refused("half of an answer")
	s.halfAnswers, m.answer = false, func(a string) string { return strings.Replace(a, " 0 1 ", " ? 1 ", 1) }
	refused("an answer that makes no sense")
	m.answer, m.silent = nil, true
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err == nil {
		t.Error("deleted without an answer")
	}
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
		synctest.Wait() // or it could still be at it
		if m.signIn("198.51.100.24", "shop-remote", password, true) != nil || m.signIn("203.0.113.9", "shop-remote", password, true) == nil {
			t.Errorf("not finished: %+v", m.accounts)
		}
	})
}

// remoteModel is who is to come in, as those who have asked know it.
type remoteModel struct {
	from     []netip.Prefix
	readOnly bool
	password string          // "" if nobody knows it
	out      map[string]bool // the tried addresses that somebody has locked on the server
}

// The addresses that TestRandomRemoteAccess tries, one for each part of the networks that it uses.
var (
	triedNetworks = theseNetworks("203.0.113.9", "198.51.100.0/24", "198.51.100.24", "10.0.0.0/8", "2001:db8:1:2::/64", "2001:db8:1::/64", "2001:db8:1::/48", "2001:db8:1:2::5", "192.0.96.0/19", "192.0.100.5",
		"192.0.96.0/20", "192.0.0.0/16", "198.51.100.0/25")
	triedAddresses = []string{"203.0.113.9", "198.51.100.24", "198.51.100.7", "10.1.2.3", "2001:db8:1:2::5", "2001:db8:1:2:a::1", "2001:db8:1::9", "2001:db8:1:0:7:7:7:7", "2001:db8:1:f::1",
		"192.0.100.5", "192.0.97.1", "192.0.120.1", "192.0.2.1", "198.51.100.200", "2001:db8:9::1", "127.0.0.1", "::1"}
)

// lets reports whether somebody has confirmed that an address comes in.
func (r remoteModel) lets(address string) bool {
	return slices.ContainsFunc(r.from, func(network netip.Prefix) bool { return network.Contains(netip.MustParseAddr(address)) })
}

func (r remoteModel) in(address string) bool { return r.lets(address) && !r.out[address] }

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
			want := r.in(address) && (password == r.password || password == anyPassword)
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

// belongs reports whether something belongs to an account that is also for somebody whom r lets in. replaced leaves out those that
// r needs itself.
func (m *outsideMaria) belongs(r remoteModel, replaced bool) bool {
	own := (&remoteAccess{From: r.from}).hosts()
	return slices.ContainsFunc(m.objects, func(o remoteObject) bool {
		return (!replaced || !slices.Contains(own, o.Host)) && slices.ContainsFunc(triedAddresses, func(address string) bool { return r.lets(address) && hostMatches(o.Host, address) })
	})
}

// rule says which accounts break the rule: no two that the panel has made are for the same address, and all for somebody who is let
// in have the same rights. byHand has the hosts of those that somebody has made on the server.
func (m *outsideMaria) rule(name string, r remoteModel, byHand map[string]bool) string {
	for _, address := range triedAddresses {
		own, rights := "", ""
		for host, account := range m.accounts[remoteUser(name)] {
			if !hostMatches(host, address) {
				continue
			}
			if !byHand[host] {
				if own != "" {
					return fmt.Sprintf("%s has two accounts: %s and %s", address, own, host)
				}
				own = host
			}
			if has := cmp.Or(account.rights[name], "none"); r.lets(address) {
				if rights != "" && has != rights {
					return fmt.Sprintf("the accounts for %s have the rights %s and %s", address, rights, has)
				}
				rights = has
			}
		}
	}
	return ""
}

// wouldComeIn reports whether somebody who is locked out would come in if the accounts for next were there in place of those for was:
// MariaDB takes the account for 192.0.96.0/20 before a locked one for 192.0.100.5, but not that for 192.0.0.0/16.
func (m *outsideMaria) wouldComeIn(user string, was, next remoteModel) bool {
	then := outsideMaria{t: m.t, accounts: map[string]map[string]*outsideAccount{user: maps.Clone(m.accounts[user])}}
	for _, host := range (&remoteAccess{From: was.from}).hosts() {
		delete(then.accounts[user], host)
	}
	for _, host := range (&remoteAccess{From: next.from}).hosts() {
		if then.accounts[user][host] == nil {
			then.accounts[user][host] = &outsideAccount{}
		}
	}
	return slices.ContainsFunc(triedAddresses, func(address string) bool {
		return next.lets(address) && was.out[address] && then.signIn(address, user, anyPassword, true) != nil
	})
}

// narrower returns some of the tried networks that are within others.
func narrower(random *rand.Rand, from []netip.Prefix) (parts []netip.Prefix) {
	of := remoteAccess{From: from}
	for _, i := range random.Perm(len(triedNetworks)) {
		if network := triedNetworks[i]; of.has(network) && (len(parts) == 0 || random.IntN(3) == 0) {
			parts = append(parts, network)
		}
	}
	return parts
}

// listed says what the list says otherwise than MariaDB does, or "".
func (m *outsideMaria) listed(s *server, name string) string {
	dbs, err := s.loadDatabases()
	if err != nil {
		return err.Error()
	}
	list := s.describeRemote(s.t.Context(), name, dbs.Databases[name].Remote, false)
	if list == nil {
		return ""
	}
	for _, address := range triedAddresses {
		has := func(networks []netip.Prefix) bool {
			return slices.ContainsFunc(networks, func(network netip.Prefix) bool { return network.Contains(netip.MustParseAddr(address)) })
		}
		// If the account for a network is locked, a part of it can come in by one of its own nevertheless.
		in := m.signIn(address, remoteUser(name), anyPassword, true) != nil
		if in && !has(list.From) || !in && has(list.From) && !has(list.Out) || in && has(list.Out) && !slices.ContainsFunc(triedAddresses, func(other string) bool {
			return m.signIn(other, remoteUser(name), anyPassword, true) == nil && slices.ContainsFunc(list.Out, func(network netip.Prefix) bool {
				return network.Contains(netip.MustParseAddr(address)) && network.Contains(netip.MustParseAddr(other))
			})
		}) {
			return fmt.Sprintf("%s comes in: %t, but the list has %v without %v", address, in, list.From, list.Out)
		}
	}
	if list.Others || list.Unknown || list.Unfinished {
		return fmt.Sprintf("the list says %+v", list)
	}
	return ""
}

// connections says whether all accounts that are open can have more connections together than one user.
func (m *outsideMaria) connections(name string) string {
	open, sum := 0, 0
	for _, account := range m.accounts[remoteUser(name)] {
		if !account.locked {
			open, sum = open+1, sum+account.most
		}
	}
	if sum > max(open, maxDBConnections) {
		return fmt.Sprintf("%d accounts can have %d connections", open, sum)
	}
	return ""
}

// Whatever is asked for in whatever order, and wherever it is cut off, those come in who were let in, and nobody else. This
// asks the accounts of MariaDB, and never the record. What somebody locks on the server stays locked.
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
		user := remoteUser(name)
		present, unsure := true, false
		now := remoteModel{out: map[string]bool{}}
		known := []string{"never", anyPassword}
		byHand := map[string]bool{}
		must := func(err error) {
			if err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
		}
		// narrow has somebody ask for less before the agent has gone on with what was cut off.
		narrow := func(at, what string, was, wanted remoteModel) *remoteModel {
			dbs, err := s.loadDatabases()
			must(err)
			r := dbs.Databases[name].Remote
			if what != "on" && what != "password" || !r.on() || random.IntN(2) == 0 {
				return nil
			}
			now := was
			if r.Unfinished {
				now = wanted
			}
			now.from = narrower(random, r.From)
			req := s.remoteRequest(name, now.from...)
			req.Opens, req.ReadOnly = false, r.ReadOnly
			if _, err := s.setRemote(t.Context(), req, quiet); err != nil {
				if reported, ok := errors.AsType[*rpc.Error](err); !ok || reported.Code != rpc.CodeConflict {
					t.Fatalf("%s, then only %v: %v", at, now.from, err)
				}
				return nil
			}
			if wrong := m.fits(name, now, known); wrong != "" {
				t.Fatalf("%s, then only %v: %s", at, now.from, wrong)
			}
			return &now
		}
		for step := range 40 {
			// Without anybody who comes in, nobody can tell which password counts after one that has failed.
			if present && (unsure || len(m.accounts[user]) == 0 && random.IntN(4) > 0) {
				secret, err := s.resetRemotePassword(t.Context(), s.remotePasswordOf(name), quiet)
				must(err)
				now.password, unsure = secret.Password, false
				known = append(known, secret.Password)
			}
			m.open = nil
			for _, address := range triedAddresses {
				m.connect(address, user, anyPassword)
			}
			by := ""
			shut := func() {
				for _, address := range triedAddresses {
					if now.in(address) && m.signIn(address, user, anyPassword, true) == nil {
						now.out[address] = true
					}
				}
			}
			switch open := slices.Sorted(maps.Keys(m.accounts[user])); { // somebody does something, on the server or from outside
			case len(m.open) == 0:
			case random.IntN(6) == 0:
				host := open[random.IntN(len(open))]
				if account := m.accounts[user][host]; !account.locked {
					account.locked, by = true, " after a lock of "+host
					shut()
				}
			case random.IntN(8) == 0:
				byHand["%"] = true
				m.accounts[user]["%"] = &outsideAccount{hash: nativeHash("x"), rights: map[string]string{name: "rw"}}
				if !s.repairRemote(t.Context()) || m.signIn("192.0.2.1", user, "x", true) != nil || m.signIn("192.0.3.1", user, "x", true) != nil {
					t.Fatalf("seed %d, step %d: an account that somebody has added lets him in", seed, step)
				}
			case random.IntN(8) == 0: // the same without a lock
				host := open[random.IntN(len(open))]
				if account := m.accounts[user][host]; !account.locked {
					account.rights, by = map[string]string{}, " after "+host+" has lost its rights"
					if !now.readOnly && random.IntN(2) == 0 {
						account.rights[name] = "r"
					}
					if !s.repairRemote(t.Context()) {
						t.Fatalf("seed %d, step %d: not repaired%s", seed, step, by)
					}
					shut()
				}
			case random.IntN(6) == 0 && len(now.from) > 0: // to keep out a part of those who come in
				host := remoteHosts(narrower(random, now.from)[0])[0]
				if by = " after a lock of the part " + host; m.accounts[user][host] == nil {
					m.accounts[user][host] = &outsideAccount{locked: true, rights: map[string]string{name: []string{"r", "rw"}[random.IntN(2)]}}
					byHand[host] = true
					if !s.repairRemote(t.Context()) { // until then its rights can count, see signIn
						t.Fatalf("seed %d, step %d: not repaired%s", seed, step, by)
					}
					shut()
				}
			case random.IntN(8) == 0:
				if host := open[random.IntN(len(open))]; !m.accounts[user][host].locked {
					m.objects = append(m.objects, remoteObject{host, []string{"view", "trigger", "routine", "event"}[random.IntN(4)], "v"})
				}
			}
			was, wanted := now, now
			wanted.out = maps.Clone(now.out)
			what := []string{"on", "on", "on", "off", "password", "password", "delete", "restore", "again", "repair"}[random.IntN(10)]
			if m.cut = 0; random.IntN(3) == 0 {
				m.cut, m.done = 1+random.IntN(20), random.IntN(2) == 0
			}
			confirmed, said := true, ""
			var err error
			switch what {
			case "on":
				wanted.from, wanted.readOnly = nil, random.IntN(3) == 0
				for _, i := range random.Perm(len(triedNetworks))[:1+random.IntN(3)] {
					wanted.from = append(wanted.from, triedNetworks[i])
				}
				if len(was.from) > 0 && random.IntN(3) == 0 {
					wanted.from, wanted.readOnly = narrower(random, was.from), was.readOnly
				}
				req := s.remoteRequest(name, wanted.from...)
				req.ReadOnly = wanted.readOnly
				if confirmed = random.IntN(3) > 0; confirmed {
					clear(wanted.out)
				}
				req.Opens = confirmed
				_, err = s.setRemote(t.Context(), req, func(line string) { said += line })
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
				wanted.from, wanted.password = nil, ""
				if _, err = s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet); err == nil {
					present, m.objects = false, nil
				}
			case "again":
				if m.cut = 0; !present {
					s.createDB(t, "a.test", name, name)
					present = true
				}
			case "restore":
				for left := m.cut; ; left = 0 { // a cut can come at any time, and the agent undoes it
					m.cut = left
					err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true}, quiet)
					m.cut = 0
					must(s.finishRestores(t.Context()))
					if err == nil || left == 0 {
						break
					}
				}
				must(err)
				present = true
			case "repair":
				if !s.repairRemote(t.Context()) {
					if m.cut = 0; !s.repairRemote(t.Context()) {
						t.Fatalf("seed %d, step %d: not repaired", seed, step)
					}
				}
			}
			m.cut = 0
			at := fmt.Sprintf("seed %d, step %d, %s%s from %v to %v, confirmed %t: %v", seed, step, what, by, was, wanted, confirmed, err)
			if what == "on" && !confirmed && err == nil && wanted.opens(was) {
				t.Fatalf("%s: nobody has confirmed that", at)
			}
			reported, _ := errors.AsType[*rpc.Error](err)
			switch {
			case reported != nil && strings.Contains(reported.Message, "somebody has locked on the server and nobody has confirmed"):
				if confirmed || !m.wouldComeIn(user, was, wanted) || m.fits(name, was, known) != "" {
					t.Fatalf("%s: a needless question", at)
				}
				what += ", locked"
			case reported != nil && strings.Contains(reported.Message, "nobody has confirmed") && (confirmed || !wanted.opens(was)):
				t.Fatalf("%s: a needless question", at)
			case reported != nil && strings.Contains(reported.Message, "cannot be made to only read"):
				if !wanted.readOnly || !m.belongs(wanted, false) || m.fits(name, was, known) != "" {
					t.Fatalf("%s: %q", at, m.objects)
				}
				what += ", refused"
			case reported != nil && strings.Contains(reported.Message, " would stop working: "):
				if !m.belongs(wanted, true) || m.fits(name, was, known) != "" {
					t.Fatalf("%s: %q", at, m.objects)
				}
				what += ", belongs to somebody"
			case err == nil:
				if now = wanted; m.fits(name, now, known) != "" {
					t.Fatalf("%s: %s", at, m.fits(name, now, known))
				}
				if out := slices.ContainsFunc(triedAddresses, func(address string) bool { return now.lets(address) && now.out[address] }); what == "on" && out != strings.Contains(said, "Somebody has locked these on the server") {
					t.Fatalf("%s: somebody stays out: %t, but it says %q", at, out, said)
				}
			case !present && reported != nil && reported.Code == rpc.CodeConflict:
				what += ", nothing there"
			case reported != nil && strings.Contains(reported.Message, "there is no password yet") && was.password == "":
				what += ", no password"
			case reported != nil && reported.Code == rpc.CodeConflict && !strings.Contains(reported.Message, "nobody has confirmed"):
				t.Fatalf("%s: refused for no reason that the walk knows", at)
			default:
				// Before anybody goes on with it, nobody is in who was in neither.
				for _, address := range triedAddresses {
					for _, password := range known {
						if m.signIn(address, user, password, true) != nil && !was.in(address) && !wanted.in(address) {
							t.Fatalf("%s: %s comes in", at, address)
						}
					}
				}
				if rest := narrow(at, what, was, wanted); rest != nil {
					now = *rest
					what += ", then narrower"
					break
				}
				if !s.repairRemote(t.Context()) {
					t.Fatalf("%s: not repaired", at)
				}
				unsure = what == "password" && !slices.ContainsFunc(triedAddresses, was.in)
				switch before, after := m.fits(name, was, known), m.fits(name, wanted, known); {
				case what == "off": // is noted first
					if now = wanted; after != "" {
						t.Fatalf("%s: %s", at, after)
					}
				case before == "" && after == "" && present && (what == "on" || what == "delete"): // nobody can tell, because all of them are locked
					_, err := s.setRemote(t.Context(), s.remoteRequest(name), quiet)
					must(err)
					now = wanted
					now.from = nil
				case before == "":
				case after == "":
					now = wanted
				default:
					t.Fatalf("%s: neither as before (%s) nor as asked for (%s)", at, before, after)
				}
				if what == "delete" && present { // somebody keeps it, without the access, but that has its password still
					now.password = was.password
					_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", name), quiet)
					must(err)
				}
			}
			maps.DeleteFunc(byHand, func(host string, _ bool) bool { // what is wanted or made again is the panel's
				return m.accounts[user][host] == nil || slices.Contains((&remoteAccess{From: now.from}).hosts(), host)
			})
			if wrong := cmp.Or(m.listed(s, name), m.connections(name), m.rule(name, now, byHand)); wrong != "" {
				t.Fatalf("%s: %s", at, wrong)
			}
			for _, o := range m.objects {
				if m.accounts[user][o.Host] == nil {
					t.Fatalf("%s: a %s belongs to %s, which is gone", at, o.Kind, o.Host)
				}
			}
			for _, c := range m.open {
				if m.signIn(c.address, c.user, c.password, true) == nil && by == "" {
					t.Fatalf("%s: %s is still connected", at, c.address)
				}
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
		if strings.HasPrefix(statements, "RENAME TABLE") && (kills == 0 || m.signIn("203.0.113.9", "shop-remote", anyPassword, true) != nil) {
			t.Error("the tables move while somebody can come in from another address")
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
