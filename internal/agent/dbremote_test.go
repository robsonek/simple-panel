package agent

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// outsideMaria has the accounts for other addresses as MariaDB has them, and lets somebody sign in as MariaDB does. All else
// goes to the MariaDB of the other tests.
type outsideMaria struct {
	t        *testing.T
	accounts map[string]map[string]*outsideAccount // by user and host
	owners   []string                              // hosts of accounts to which a view belongs
	open     []outsideConnection
	rest     func(string) (string, error)

	// cut ends the connection before the statement with this number, or after it if done is set. 0 is never.
	cut    int
	done   bool
	silent bool                // it does not answer at all
	answer func(string) string // changes what it says about accounts
}

type outsideAccount struct {
	locked, ssl bool
	hash        string
	most        int
	rights      map[string]string // "r" or "rw", by the pattern of the databases
}

type outsideConnection struct{ address, user, password string }

var (
	statementRight = regexp.MustCompile("^(GRANT|REVOKE) (ALL PRIVILEGES|SELECT, SHOW VIEW) ON `([^`]+)`\\.\\* (?:TO|FROM) (.*)$")
	statementMost  = regexp.MustCompile(` WITH MAX_USER_CONNECTIONS (\d+)`)
)

func (m *outsideMaria) run(input string) (string, error) {
	if strings.Contains(input, "SET SESSION AUTHORIZATION") { // an import, which is one thing
		return m.rest(input)
	}
	var out strings.Builder
	for statement := range strings.SplitSeq(strings.TrimSuffix(input, ";\n"), ";\n") {
		if m.silent {
			return out.String(), errors.New("ERROR 2002 (HY000): Can't connect to local server")
		}
		if m.cut--; m.cut == 0 && !m.done {
			return out.String(), errors.New("ERROR 2013 (HY000) at line 1: Lost connection")
		}
		answer, err := m.one(statement)
		out.WriteString(answer)
		if err != nil {
			return out.String(), err
		}
		if m.cut == 0 && m.done {
			return out.String(), errors.New("ERROR 2013 (HY000) at line 1: Lost connection")
		}
	}
	return out.String(), nil
}

func (m *outsideMaria) one(statement string) (string, error) {
	if strings.HasPrefix(statement, "SELECT 'that is all'") {
		return m.said("that is all\n"), nil
	}
	if !strings.Contains(statement, remoteSuffix) && !strings.HasPrefix(statement, "SELECT HEX(DEFINER)") {
		return m.rest(statement + ";\n")
	}
	if strings.HasPrefix(statement, "SELECT HEX(DEFINER)") {
		var out strings.Builder
		for _, host := range m.owners {
			fmt.Fprintf(&out, "%X\n", "shop"+remoteSuffix+"@"+host)
		}
		return out.String(), nil
	}
	if strings.HasPrefix(statement, "SELECT CONCAT_WS") {
		return m.said(m.list(statement)), nil
	}
	if user, ok := strings.CutPrefix(statement, "KILL CONNECTION USER "); ok {
		m.kill(strings.Trim(user, "`"))
		return "", nil
	}
	names := accountNames.FindAllStringSubmatch(statement, -1)
	if len(names) == 0 {
		m.t.Fatalf("MariaDB does not know this: %s", statement)
	}
	if found := statementRight.FindStringSubmatch(statement); found != nil {
		for _, name := range names {
			account := m.accounts[name[1]][name[2]]
			if account == nil {
				return "", errors.New("ERROR 1133 (28000) at line 1: Can't find any matching row")
			}
			switch _, has := account.rights[found[3]]; {
			case found[1] == "REVOKE" && !has:
				return "", errors.New("ERROR 1141 (42000) at line 1: There is no such grant defined")
			case found[1] == "REVOKE":
				delete(account.rights, found[3])
			case found[2] == "ALL PRIVILEGES":
				account.rights[found[3]] = "rw"
			case !has:
				account.rights[found[3]] = "r"
			}
		}
		return "", nil
	}
	verb, _, _ := strings.Cut(statement, " USER ")
	for _, name := range names {
		account := m.accounts[name[1]][name[2]]
		switch exists := account != nil; {
		case verb == "DROP":
			delete(m.accounts[name[1]], name[2])
			continue
		case verb == "ALTER" && !exists && strings.Contains(statement, "IF EXISTS"), verb == "CREATE" && exists && strings.Contains(statement, "IF NOT EXISTS"):
			continue
		case verb == "ALTER" && exists:
		case verb == "CREATE" && !exists:
			account = &outsideAccount{rights: map[string]string{}}
			if m.accounts[name[1]] == nil {
				m.accounts[name[1]] = map[string]*outsideAccount{}
			}
			m.accounts[name[1]][name[2]] = account
		default:
			return "", errors.New("ERROR 1396 (HY000) at line 1: Operation " + verb + " USER failed")
		}
		if found := hashLiteral.FindStringSubmatch(statement); found != nil {
			account.hash = found[1]
		}
		if found := statementMost.FindStringSubmatch(statement); found != nil {
			account.most, _ = strconv.Atoi(found[1])
		}
		account.ssl = account.ssl || strings.Contains(statement, " REQUIRE SSL")
		account.locked = (account.locked || strings.HasSuffix(statement, " ACCOUNT LOCK")) && !strings.HasSuffix(statement, " ACCOUNT UNLOCK")
	}
	return "", nil
}

func (m *outsideMaria) said(answer string) string {
	if m.answer != nil {
		return m.answer(answer)
	}
	return answer
}

func (m *outsideMaria) list(statement string) string {
	var out strings.Builder
	all := regexp.MustCompile(`d\.Db = '([^']+)' WHERE p\.User = '([^']+)'`).FindStringSubmatch(statement)
	pattern, user := strings.ReplaceAll(all[1], `\\`, `\`), all[2]
	flag := map[bool]string{true: "1", false: "0"}
	for _, host := range slices.Sorted(maps.Keys(m.accounts[user])) {
		account := m.accounts[user][host]
		rights := account.rights[pattern]
		fmt.Fprintf(&out, "%X %s %s %s %s %d =%s\n", host, flag[account.locked], flag[account.ssl], flag[rights != ""], flag[rights == "rw"], account.most, account.hash)
	}
	return out.String()
}

// kill ends all connections of a user. A program connects again at once, if it can.
func (m *outsideMaria) kill(user string) {
	before := m.open
	m.open = slices.DeleteFunc(slices.Clone(m.open), func(c outsideConnection) bool { return c.user == user })
	for _, c := range before {
		if c.user == user {
			m.connect(c.address, c.user, c.password)
		}
	}
}

func (m *outsideMaria) connect(address, user, password string) {
	if m.signIn(address, user, password, true) != nil {
		m.open = append(m.open, outsideConnection{address, user, password})
	}
}

// like is LIKE of MariaDB, for hosts and for databases in a grant.
func like(text, pattern string) bool {
	var b strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\' && i+1 < len(pattern):
			i++
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		case c == '%':
			b.WriteString(".*")
		case c == '_':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	return regexp.MustCompile("^" + b.String() + "$").MatchString(text)
}

func hostMatches(host, address string) bool {
	if base, mask, ok := strings.Cut(host, "/"); ok {
		number := func(s string) uint32 {
			a, err := netip.ParseAddr(s)
			if err != nil || !a.Is4() {
				return 0
			}
			b := a.As4()
			return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
		}
		return !strings.Contains(address, ":") && number(address)&number(mask) == number(base)
	}
	// Whoever comes from the server itself counts as localhost as well.
	return like(address, host) || (address == "127.0.0.1" || address == "::1") && like("localhost", host)
}

// anyPassword is the right one, for whoever does not know it.
const anyPassword = ""

// signIn returns the account with which somebody gets in, or nil.
func (m *outsideMaria) signIn(address, user, password string, ssl bool) *outsideAccount {
	for _, host := range slices.SortedFunc(maps.Keys(m.accounts[user]), func(a, b string) int {
		// The exact ones first, also those with a mask, from the end of the alphabet on. Then the narrowest pattern.
		wild := strings.Count(a, "%")
		return cmp.Or(wild-strings.Count(b, "%"), wild*(len(b)-len(a)), cmp.Compare(b, a))
	}) {
		if account := m.accounts[user][host]; hostMatches(host, address) {
			if account.locked || account.ssl && !ssl || password != anyPassword && account.hash != nativeHash(password) {
				return nil // MariaDB does not look for another one
			}
			return account
		}
	}
	return nil
}

func remoteServer(t *testing.T) (*server, *outsideMaria) {
	t.Helper()
	s, rest := dbServer(t)
	m := &outsideMaria{t: t, accounts: map[string]map[string]*outsideAccount{}, rest: rest.run}
	s.mariadb = m.run
	s.LetIntoDatabases()
	return s, m
}

func theseNetworks(texts ...string) (all []netip.Prefix) {
	for _, text := range texts {
		network, err := ident.ParseNetwork(text)
		if err != nil {
			panic(err)
		}
		all = append(all, network)
	}
	return all
}

func (s *server) remotePasswordOf(name string) api.DBReset {
	dbs, err := s.loadDatabases()
	if err != nil {
		s.t.Fatal(err)
	}
	db := dbs.Databases[name]
	req := api.DBReset{Site: db.Site, Name: dbName(s.t, name), ID: cmp.Or(db.ID, "unknown")}
	if db.Remote != nil {
		req.Passwords = db.Remote.Passwords
	}
	return req
}

// remoteRequest is about the database that has the name now.
func (s *server) remoteRequest(name string, from ...netip.Prefix) api.DBRemote {
	of := s.remotePasswordOf(name)
	return api.DBRemote{Site: of.Site, Name: of.Name, ID: of.ID, Off: len(from) == 0, From: from, Opens: len(from) > 0}
}

func (s *server) letIn(name string, from ...string) (password string) {
	s.t.Helper()
	secret, err := s.resetRemotePassword(s.t.Context(), s.remotePasswordOf(name), quiet)
	if err == nil {
		_, err = s.setRemote(s.t.Context(), s.remoteRequest(name, theseNetworks(from...)...), quiet)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return secret.Password
}

// Whatever a database is called, its user for other addresses gets into no other one, and is nobody else's.
func TestAnAccessIsForOneDatabase(t *testing.T) {
	long := strings.Repeat("a", ident.MaxDBName)
	all := []string{"a_b", "axb", "a", "a_", "a__b", long, long[1:], long[2:] + "_", "remote", "a_remote", "sp_new"}
	s, m := remoteServer(t)
	passwords := map[string]string{}
	for _, name := range all {
		s.createDB(t, "a.test", name, name+"_"[:min(1, ident.MaxDBName-len(name))])
	}
	for _, name := range all {
		passwords[name] = s.letIn(name, "203.0.113.9")
	}
	for _, name := range all {
		for user, password := range passwords {
			account := m.signIn("203.0.113.9", remoteUser(user), password, true)
			if account == nil || len(account.rights) != 1 {
				t.Fatalf("%s: %+v", user, account)
			}
			for pattern := range account.rights {
				if got := like(name, pattern); got != (user == name) {
					t.Errorf("the user for %s gets into %s: %t", user, name, got)
				}
			}
		}
	}
	for _, name := range []string{"shop-remote", "sp-new-shop"} {
		if _, err := ident.ParseDBName(name); err == nil {
			t.Errorf("a database can be called %s", name)
		}
	}
}

// Every address of a network fits one of its hosts, as MariaDB compares them.
func TestTheHostsOfANetwork(t *testing.T) {
	for network, want := range map[string]string{
		"203.0.113.9": "203.0.113.9", "198.51.100.0/24": "198.51.100.0/255.255.255.0", "10.0.0.0/9": "10.0.0.0/255.128.0.0",
		"2001:db8:1:2::/64": "2001:db8:1:2:%", "2001:db8:1::/64": "2001:db8:1:0:% 2001:db8:1::%", "2001:db8::5": "2001:db8::5",
		"2001:db8:1:ff00::/56": "2001:db8:1:%", "2001:0:0:5::/64": "2001:0:0:5:% 2001::5:%", "2001::/16": "2001:%",
	} {
		if got := strings.Join(remoteHosts(theseNetworks(network)[0]), " "); got != want {
			t.Errorf("%s: %s, want %s", network, got, want)
		}
	}
	random := rand.New(rand.NewPCG(1, 2))
	group := func() uint16 { return []uint16{0, 0, 0, 1, 0xff, 0x1000, uint16(random.Uint32())}[random.IntN(7)] }
	for range 20000 {
		var bytes [16]byte
		set := func(from int) {
			for i := from; i < 8; i++ {
				g := group()
				bytes[2*i], bytes[2*i+1] = byte(g>>8), byte(g)
			}
		}
		set(0)
		bytes[0] = 0x20 // the internet
		bits := 16 + random.IntN(113)
		network := netip.PrefixFrom(netip.AddrFrom16(bytes), bits).Masked()
		inside := network.Addr().As16()
		set((bits + 15) / 16)
		for i := (bits + 15) / 16 * 2; i < 16; i++ {
			inside[i] = bytes[i]
		}
		address := netip.AddrFrom16(inside).String()
		if hosts := remoteHosts(network); len(hosts) > 4 || !slices.ContainsFunc(hosts, func(host string) bool { return like(address, host) }) {
			t.Fatalf("%s of %s fits none of %q", address, network, hosts)
		}
	}
}

// What nobody has confirmed, or is about something else by now, changes nothing.
func TestRequestsForAnAccessThatAreRefused(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	s.createDB(t, "b.test", "blog", "blog")
	from := theseNetworks("203.0.113.9")
	on := func(change func(*api.DBRemote)) func() error {
		return func() error {
			req := s.remoteRequest("shop", from...)
			change(&req)
			_, err := s.setRemote(t.Context(), req, quiet)
			return err
		}
	}
	password := func(change func(*api.DBReset)) func() error {
		return func() error {
			req := s.remotePasswordOf("shop")
			change(&req)
			_, err := s.resetRemotePassword(t.Context(), req, quiet)
			return err
		}
	}
	refused := func(name, code, message string, do func() error) {
		t.Helper()
		s.reset()
		before := s.read(databasesPath)
		wantCode(t, name, do(), code, message)
		if changes(s.statements()) || s.read(databasesPath) != before {
			t.Errorf("%s: something was changed: %s", name, s.statements())
		}
	}
	refused("without a password", rpc.CodeConflict, "no password yet", on(func(*api.DBRemote) {}))
	m.accounts["shop-remote"] = map[string]*outsideAccount{"%": {hash: nativeHash("x"), rights: map[string]string{}}}
	refused("an account of somebody else", rpc.CodeConflict, "which the panel has not created", password(func(*api.DBReset) {}))
	delete(m.accounts, "shop-remote")
	m.silent = true
	refused("the first password, without an answer", rpc.CodeFailed, "so nothing was changed", password(func(*api.DBReset) {}))
	m.silent, m.answer = false, func(string) string { return "" }
	refused("the first password, with half of an answer", rpc.CodeFailed, "so nothing was changed", password(func(*api.DBReset) {}))
	m.answer = nil

	old := s.remotePasswordOf("shop")
	s.letIn("shop", "203.0.113.9")
	from = theseNetworks("203.0.113.9", "198.51.100.24")
	for name, change := range map[string]func(*api.DBRemote){
		"another site":     func(r *api.DBRemote) { r.Site = domain(t, "b.test") },
		"another database": func(r *api.DBRemote) { r.ID = "earlier" },
		"nobody confirmed": func(r *api.DBRemote) { r.Opens = false },
	} {
		refused(name, rpc.CodeConflict, "", on(change))
	}
	refused("no ID", rpc.CodeInvalid, "", on(func(r *api.DBRemote) { r.ID = "" }))
	refused("neither", rpc.CodeInvalid, "it is missing who", on(func(r *api.DBRemote) { r.From = nil }))
	refused("both", rpc.CodeInvalid, "it is missing who", on(func(r *api.DBRemote) { r.Off = true }))
	refused("this server", rpc.CodeInvalid, "this server itself", on(func(r *api.DBRemote) { r.From = theseNetworks("127.0.0.1") }))
	refused("the same password twice", rpc.CodeConflict, "was asked for since", password(func(r *api.DBReset) { r.Passwords = old.Passwords }))
	refused("a password for an earlier one", rpc.CodeConflict, "created again", password(func(r *api.DBReset) { r.ID = "earlier" }))
	for _, said := range []func(string) string{
		func(string) string { return "" },
		func(a string) string { return strings.Replace(a, " 0 1 ", " ? 1 ", 1) },
		func(a string) string { return strings.TrimSuffix(a, "that is all\n") },
	} {
		m.answer = said
		refused("half of an answer", rpc.CodeFailed, "cannot ask MariaDB, so nothing was changed", on(func(*api.DBRemote) {}))
	}
	m.answer = nil
	restore := s.readOnly()
	refused("nothing can be noted", rpc.CodeFailed, "so nothing was changed", on(func(*api.DBRemote) {}))
	refused("no password can be noted", rpc.CodeFailed, "so the password was not changed", password(func(*api.DBReset) {}))
	restore()
	m.silent = true
	refused("no answer", rpc.CodeFailed, "cannot ask MariaDB, so nothing was changed", on(func(*api.DBRemote) {}))
	if got := s.databasesOf(t, "a.test")[0].Remote; got == nil || !got.Unknown || len(got.From) != 1 {
		t.Errorf("the list without an answer: %+v", got)
	}
	m.silent = false

	// Until the port is opened as well, nobody is let in, but whoever wants to close it can.
	s.remoteAllowed = false
	refused("not yet", rpc.CodeConflict, "cannot let anybody in to a database", on(func(*api.DBRemote) {}))
	refused("no password yet", rpc.CodeConflict, "cannot let anybody in to a database", password(func(*api.DBReset) {}))
	if _, err := s.setRemote(t.Context(), s.remoteRequest("shop"), quiet); err != nil {
		t.Error(err)
	}
	if _, err := s.setRemote(t.Context(), s.remoteRequest("blog"), quiet); err != nil || len(m.accounts["blog-remote"]) > 0 {
		t.Errorf("one that never was on: %v", err)
	}
}

// MariaDB takes the account for 192.0.96.0/19 for somebody at 192.0.100.5 also if that is locked and he has one of his own.
func TestAnAccountThatIsInTheWay(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	s.letIn("shop", "192.0.96.0/19")
	password := s.letIn("shop", "192.0.100.5")
	if m.signIn("192.0.100.5", "shop-remote", password, true) == nil || m.signIn("192.0.97.1", "shop-remote", password, true) != nil {
		t.Errorf("from a network to an address of it: %+v", m.accounts)
	}
	s.letIn("shop", "192.0.96.0/19")
	m.owners = []string{"192.0.96.0/255.255.224.0"} // a view belongs to it now
	_, err := s.setRemote(t.Context(), s.remoteRequest("shop", theseNetworks("192.0.100.5", "203.0.113.9")...), quiet)
	wantCode(t, "with a view", err, rpc.CodeConflict, "192.0.100.5 does not: MariaDB takes him for 192.0.96.0/255.255.224.0")
	if got := s.databasesOf(t, "a.test")[0].Remote; !slices.Equal(got.Out, theseNetworks("192.0.100.5")) || got.Others || len(m.accounts["shop-remote"]) != 3 {
		t.Errorf("with a view: %+v", got)
	}
}

// One with many addresses must not get more connections than one user, and takes from those of its site alone.
func TestConnectionsFromOtherAddresses(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	s.createDB(t, "a.test", "blog", "blog")
	want := func(step string, each int, most ...int) {
		t.Helper()
		var got []int
		for _, account := range m.accounts["shop-remote"] {
			if !account.locked {
				got = append(got, account.most)
			}
		}
		list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet)
		if !slices.Equal(got, most) || err != nil || list.Connections != each {
			t.Errorf("%s: %v for each address and %d for the others, want %v and %d", step, got, list.Connections, most, each)
		}
	}
	want("nobody", 75)
	s.letIn("shop", "203.0.113.9")
	want("one", 66, 66)
	s.letIn("shop", "203.0.113.9", "198.51.100.24", "192.0.2.1")
	want("three", 66, 22, 22, 22)
	if sent := s.statements(); !strings.Contains(sent, "ALTER USER IF EXISTS `blog`@`localhost`, `blog`@`127.0.0.1`, `shop`@`localhost`, `shop`@`127.0.0.1` WITH MAX_USER_CONNECTIONS 66") {
		t.Errorf("the others were told nothing: %s", sent)
	}
	s.createDB(t, "a.test", "third", "third")
	want("another database", 50, 16, 16, 16)
	if _, err := s.setRemote(t.Context(), s.remoteRequest("shop"), quiet); err != nil {
		t.Fatal(err)
	}
	want("off", 66)
}

// The password is in no answer but one, in no file and in nothing that MariaDB gets.
func TestThePasswordForOtherAddressesIsNowhere(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "shop", "shop")
	var said []string
	for cut := range 12 {
		m.cut = cut
		secret, err := s.resetRemotePassword(t.Context(), s.remotePasswordOf("shop"), func(line string) { said = append(said, line) })
		if err != nil {
			if text := fmt.Sprintf("%v %v", err, errors.Unwrap(err)); strings.Contains(text, "IDENTIFIED") || regexp.MustCompile(`\*[0-9A-F]{8}`).MatchString(text) {
				t.Errorf("the error has the hash: %s", text)
			}
			continue
		}
		s.nowhere(t, secret.Password)
		if strings.Contains(s.statements(), secret.Password) || strings.Contains(strings.Join(said, " "), secret.Password) {
			t.Error("the password was sent or reported")
		}
	}
	if len(said) == 0 {
		t.Error("nobody can tell whether it has begun")
	}
}
