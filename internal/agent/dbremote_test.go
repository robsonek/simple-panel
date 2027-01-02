package agent

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// outsideMaria is MariaDB for whoever comes from other addresses: its service, which reads at its start where to listen, and the
// accounts for that. All else goes to the MariaDB of the other tests.
type outsideMaria struct {
	s        *server
	rest     func(string) (string, error)
	accounts map[string]*outsideAccount // by user, all for "%"
	objects  map[string][]string        // what was made with them, by database: "trigger spy"
	others   string                     // accounts of somebody else
	kills    int
	visitors map[string][]string // by user, the addresses from which somebody is connected until his connection is ended. "admin" is of the owner
	ids      [][2]string         // user and address of each connection that was listed last
	slipped  bool                // somebody who was connected had all rights for a moment, although he is to have less
	ignores  string              // it does nothing for a statement that has this, and says no word
	cut      int                 // MariaDB is gone at the statement with this number, or never

	certified  bool         // it was started with the certificate of the panel
	shows      [2]time.Time // when the certificate that it shows begins and ends
	reads      int          // how often it was told to read that again
	refusesSSL bool         // it does not do that
	own        string       // the file of the owner, which it uses instead

	bound              string // where it listens, or "" if it does not run
	taken              bool   // another program has the port at another address, and nobody sees it before
	dead               bool   // it does not start at all
	starts, sinceReset int
	firewall           string // "active", "inactive", or "" if it gives no answer
	fw                 *firewalltest.Ufw
}

type outsideAccount struct {
	locked, ssl bool
	connected   bool
	hash        string
	most        int
	rights      map[string]string // by what they are for, such as "`a\_b`.*"
}

var (
	remoteName   = regexp.MustCompile("`([^`]+-remote)`@`%`")
	remoteGrant  = regexp.MustCompile("^GRANT (.*) ON (.*) TO ")
	remoteLimit  = regexp.MustCompile(` WITH MAX_USER_CONNECTIONS (\d+)`)
	stateQuery   = regexp.MustCompile(`WHERE User = '([^']+)'`)
	objectsQuery = regexp.MustCompile(`DEFINER = '([^']+)-remote@%'`)
)

// remoteServer has the files that the package of MariaDB brings, and the site a.test with the database shop.
func remoteServer(t *testing.T) (*server, *outsideMaria) {
	t.Helper()
	s, _, rest := backupServer(t)
	return s, outsideOf(t, s, rest.run)
}

func outsideOf(t *testing.T, s *server, rest func(string) (string, error)) *outsideMaria {
	t.Helper()
	old := testDelay
	testDelay = 0
	t.Cleanup(func() { testDelay = old })
	m := &outsideMaria{s: s, rest: rest, accounts: map[string]*outsideAccount{}, objects: map[string][]string{}, visitors: map[string][]string{}, firewall: "active"}
	s.mariadb = m.run
	m.fw = withFirewall(t, s).fw
	ufw := s.ufw
	s.ufw = func(args []string) (sysrun.Result, error) {
		if m.firewall == "" {
			return sysrun.Result{}, errors.New("no answer")
		}
		return ufw(args)
	}
	iptables := s.iptables
	s.iptables = func(ipv6 bool, chain string) string {
		if m.firewall == "" {
			return "iptables: no answer"
		}
		return iptables(ipv6, chain)
	}
	s.write(mariadbProgram, "")
	s.write("/etc/group", s.read("/etc/group")+"mysql:x:104:\n")
	s.livesAt("198.51.100.7")
	s.write("/etc/mysql/mariadb.conf.d/50-server.cnf", "[mariadbd]\nbind-address = 127.0.0.1\n")
	s.write("/etc/mysql/debian.cnf", "[client]\nuser = root\n")
	if err := os.Chmod(s.at("/etc/mysql/debian.cnf"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.hasSettings()
	s.before = func(line string) {
		switch {
		case strings.HasSuffix(line, "systemctl reset-failed "+mariadbService):
			m.sinceReset = 0
		case strings.HasSuffix(line, "systemctl restart "+mariadbService):
			m.start()
		}
	}
	m.listen("127.0.0.1")
	return m
}

// start does what a restart of the service does. systemd refuses the sixth one until it has forgotten the others.
func (m *outsideMaria) start() {
	m.starts++
	m.sinceReset++
	bind := ""
	m.certified = false
	files, _ := filepath.Glob(m.s.at("/etc/mysql/mariadb.conf.d/*.cnf"))
	for _, path := range files {
		if info, err := os.Stat(path); err != nil || path == m.s.at(MariaDBCertificate) && info.Mode() != 0o640 {
			continue // it leaves out what it cannot read
		}
		data, _ := os.ReadFile(path)
		m.certified = m.certified || strings.Contains(string(data), "\nssl_cert = "+MariaDBCertificate+"\n")
		if found := regexp.MustCompile(`(?m)^bind-address = (\S+)$`).FindSubmatch(data); found != nil {
			bind = string(found[1])
		}
	}
	delete(m.s.fail, "restart "+mariadbService)
	delete(m.s.states, mariadbService)
	if m.dead || m.taken && bind == "*" || m.sinceReset > 5 || m.readCertificate() != nil {
		m.s.fail["restart "+mariadbService] = "Job for mariadb.service failed"
		bind = ""
	}
	m.listen(bind)
}

// readCertificate does what a start and FLUSH SSL do. MariaDB needs the file that its configuration names, and otherwise makes a certificate
// itself each time.
func (m *outsideMaria) readCertificate() error {
	if !m.certified {
		m.reads++
		now := time.Now().Add(time.Duration(m.reads) * time.Second)
		m.shows = [2]time.Time{now, now.Add(certificateLife)}
		return nil
	}
	info, err := os.Stat(m.s.at(MariaDBCertificate))
	if err != nil || info.Mode() != 0o640 {
		return fmt.Errorf("MariaDB cannot read its certificate: %v, %w", info, err)
	}
	pair, err := tls.LoadX509KeyPair(m.s.at(MariaDBCertificate), m.s.at(MariaDBCertificate))
	if err == nil {
		m.shows = [2]time.Time{pair.Leaf.NotBefore, pair.Leaf.NotAfter}
	}
	return err
}

func (m *outsideMaria) listen(bind string) {
	m.bound = bind
	clear(m.visitors)
	m.s.running[mariadbService] = bind != ""
	if bind == "" {
		m.s.states[mariadbService] = "failed failed"
		m.ports()
		return
	}
	delete(m.s.states, mariadbService)
	m.ports(map[string]string{"127.0.0.1": sshd.Loopback, "*": "00000000"}[bind] + " mariadbd 700")
}

// turn has the firewall be on or off, or give no answer.
func (m *outsideMaria) turn(firewall string) {
	if m.firewall = firewall; firewall == "active" {
		m.fw.Do("--force enable")
	} else if firewall == "inactive" {
		m.fw.Do("disable")
	}
	m.fw.Write(m.s.t, m.s.root)
}

// ports makes these listen at port 3306: "ADDRESS PROGRAM PID".
func (m *outsideMaria) ports(all ...string) {
	m.s.t.Helper()
	table := "  sl  local_address\n"
	for i, listener := range all {
		fields := strings.Fields(listener)
		table += fmt.Sprintf("  %d: %s:0CEA 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 %d 1\n", i, fields[0], 3300+i)
		m.s.write("/proc/"+fields[2]+"/comm", fields[1]+"\n")
		m.s.link(fmt.Sprintf("socket:[%d]", 3300+i), "/proc/"+fields[2]+"/fd/3")
	}
	m.s.write("/proc/net/tcp", table)
	m.s.write("/proc/net/tcp6", "  sl  local_address\n")
}

func (m *outsideMaria) run(input string) (string, error) {
	if strings.Contains(input, "SET SESSION AUTHORIZATION") { // an import, which is one thing
		return m.rest(input)
	}
	var out strings.Builder
	for statement := range strings.SplitSeq(strings.TrimSuffix(input, ";\n"), ";\n") {
		if m.cut--; m.bound == "" || m.cut == 0 {
			return out.String(), errors.New("ERROR 2002 (HY000): Can't connect to local server")
		}
		answer, err := m.one(statement)
		if out.WriteString(answer); err != nil {
			return out.String(), err
		}
	}
	return out.String(), nil
}

func (m *outsideMaria) one(statement string) (string, error) {
	if m.ignores != "" && strings.Contains(statement, m.ignores) {
		return "", nil
	}
	switch {
	case statement == "SELECT COALESCE(@@ssl_cert, '')" && m.own != "":
		return m.own, nil
	case statement == "SELECT COALESCE(@@ssl_cert, '')":
		return map[bool]string{true: MariaDBCertificate}[m.certified] + "\n", nil
	case strings.HasPrefix(statement, "SHOW GLOBAL STATUS LIKE 'Ssl_server_not_"): // as 12.3 prints it
		return fmt.Sprintf("Ssl_server_not_after\t%s\nSsl_server_not_before\t%s\n", m.shows[1].UTC().Format("Jan _2 15:04:05 2006 GMT"), m.shows[0].UTC().Format("Jan _2 15:04:05 2006 GMT")), nil
	case statement == "FLUSH SSL":
		if m.refusesSSL || m.readCertificate() != nil {
			return "", errors.New("ERROR 1105 (HY000) at line 1: Failed to refresh SSL, error: Unable to get certificate")
		}
		return "", nil
	case statement == outsideConnections:
		m.ids = nil
		out := ""
		for _, user := range slices.Sorted(maps.Keys(m.visitors)) {
			for _, from := range m.visitors[user] {
				m.ids = append(m.ids, [2]string{user, from})
				out += strconv.Itoa(len(m.ids)) + "\n"
			}
		}
		return out, nil
	case regexp.MustCompile(`^KILL CONNECTION \d+$`).MatchString(statement):
		id, _ := strconv.Atoi(strings.TrimPrefix(statement, "KILL CONNECTION "))
		user, from := m.ids[id-1][0], m.ids[id-1][1]
		if !slices.Contains(m.visitors[user], from) {
			return "", fmt.Errorf("ERROR 1094 (HY000) at line 1: Unknown thread id: %d", id)
		}
		if user != "admin" || !m.fw.LetsIn(from, 3306, "tcp") { // the program of the owner connects again at once, wherever the port lets it in
			m.visitors[user] = slices.DeleteFunc(m.visitors[user], func(other string) bool { return other == from })
		}
		return "", nil
	case strings.HasPrefix(statement, "SELECT CONCAT(User, '@', Host)"):
		out := m.others
		for user, account := range m.accounts {
			if !account.locked {
				out += user + "@%\n"
			}
		}
		return out, nil
	case strings.HasPrefix(statement, "SELECT CONCAT(COUNT(*)"):
		of := m.objects[objectsQuery.FindStringSubmatch(statement)[1]]
		return fmt.Sprintf("%d %s\n", len(of), strings.Join(of, ", ")), nil
	case !strings.Contains(statement, "-remote"):
		return m.rest(statement + ";\n")
	case strings.HasPrefix(statement, "KILL CONNECTION USER "):
		m.kills++
		user := strings.Trim(strings.TrimPrefix(statement, "KILL CONNECTION USER "), "`")
		if delete(m.visitors, user); m.accounts[user] != nil {
			m.accounts[user].connected = false
		}
		return "", nil
	case strings.HasPrefix(statement, "SELECT COALESCE(JSON_VALUE(Priv, '$.account_locked')"):
		account := m.accounts[stateQuery.FindStringSubmatch(statement)[1]]
		if account == nil {
			return "", nil
		}
		return map[bool]string{true: "1\n", false: "0\n"}[account.locked], nil
	case strings.HasPrefix(statement, "SHOW GRANTS FOR "): // as 12.3 prints it, and the client writes each backslash twice
		name := remoteName.FindStringSubmatch(statement)[1]
		account := m.accounts[name]
		if account == nil {
			return "", errors.New("ERROR 1141 (42000) at line 1: There is no such grant defined")
		}
		out := "GRANT USAGE ON *.* TO `" + name + "`@`%` IDENTIFIED BY PASSWORD '" + account.hash + "'"
		if account.ssl {
			out += " REQUIRE SSL"
		}
		out += fmt.Sprintf(" WITH MAX_USER_CONNECTIONS %d\n", account.most)
		for _, on := range slices.Sorted(maps.Keys(account.rights)) {
			out += "GRANT " + account.rights[on] + " ON " + on + " TO `" + name + "`@`%`\n"
		}
		return strings.ReplaceAll(out, `\`, `\\`), nil
	}
	for _, name := range remoteName.FindAllStringSubmatch(statement, -1) {
		account := m.accounts[name[1]]
		if strings.HasPrefix(statement, "REVOKE ALL PRIVILEGES, GRANT OPTION FROM ") && account != nil {
			clear(account.rights)
			continue
		}
		if grant := remoteGrant.FindStringSubmatch(statement); grant != nil {
			if account == nil {
				return "", errors.New("ERROR 1133 (28000) at line 1: Can't find any matching row")
			}
			m.slipped = m.slipped || account.connected
			account.rights[grant[2]] = grant[1]
			continue
		}
		switch {
		case strings.HasPrefix(statement, "DROP USER"):
			delete(m.accounts, name[1])
			continue
		case account == nil && strings.HasPrefix(statement, "ALTER USER IF EXISTS"), account != nil && strings.HasPrefix(statement, "CREATE USER"):
			continue
		case account == nil && strings.HasPrefix(statement, "ALTER USER"):
			return "", errors.New("ERROR 1396 (HY000) at line 1: Operation ALTER USER failed")
		case account == nil:
			account = &outsideAccount{rights: map[string]string{}}
			m.accounts[name[1]] = account
		}
		if found := hashLiteral.FindStringSubmatch(statement); found != nil {
			account.hash = found[1]
		}
		if found := remoteLimit.FindStringSubmatch(statement); found != nil {
			account.most, _ = strconv.Atoi(found[1])
		}
		account.ssl = account.ssl || strings.Contains(statement, " REQUIRE SSL")
		account.locked = (account.locked || strings.HasSuffix(statement, " ACCOUNT LOCK")) && !strings.HasSuffix(statement, " ACCOUNT UNLOCK")
		account.connected = account.connected || !account.locked // his program connects at once
	}
	if strings.Contains(statement, "`localhost`") { // the limits of all users of a site
		return m.rest(remoteName.ReplaceAllString(statement, "`nobody`@`%`") + ";\n")
	}
	return "", nil
}

// comesIn returns what somebody can do with this password in which databases: "shop: changes".
func (m *outsideMaria) comesIn(database, password string, ssl bool) string {
	account := m.accounts[database+"-remote"]
	if account == nil || account.locked || account.ssl && !ssl || account.hash != nativeHash(password) {
		return ""
	}
	var can []string
	for on, rights := range account.rights {
		can = append(can, strings.NewReplacer(`\`, "", "`", "", ".*", "").Replace(on)+": "+map[bool]string{true: "changes", false: "reads"}[rights == "ALL PRIVILEGES"])
	}
	slices.Sort(can)
	return cmp.Or(strings.Join(can, ", "), "nothing")
}

// visit has somebody with the password connect to a database from each of these addresses from which that is possible.
func (m *outsideMaria) visit(database, password string, from ...string) {
	for _, address := range from {
		if user := database + "-remote"; m.comesIn(database, password, true) != "" && m.fw.LetsIn(address, 3306, "tcp") && !slices.Contains(m.visitors[user], address) {
			m.visitors[user] = append(m.visitors[user], address)
		}
	}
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

func (s *server) remoteOfNow(name string) (api.DBReset, *remoteAccess) {
	s.t.Helper()
	dbs, err := s.loadDatabases()
	if err != nil {
		s.t.Fatal(err)
	}
	db := dbs.Databases[name]
	req := api.DBReset{Site: db.Site, Name: dbName(s.t, name), ID: cmp.Or(db.ID, "unknown")}
	if db.Remote != nil {
		req.Passwords = db.Remote.Passwords
	}
	return req, db.Remote
}

func (s *server) remotePassword(name string) (string, error) {
	req, _ := s.remoteOfNow(name)
	secret, err := s.resetRemotePassword(s.t.Context(), req, quiet)
	return secret.Password, err
}

// record changes the record alone, as if the agent had ended right after that.
func (s *server) record(change func(databases)) {
	s.t.Helper()
	dbs, err := s.loadDatabases()
	if err != nil {
		s.t.Fatal(err)
	}
	change(dbs)
	s.mustDo(s.saveDatabases(dbs))
}

// openTo opens a database to these addresses, or closes it without any.
func (s *server) openTo(name string, readOnly bool, from ...string) error {
	of, _ := s.remoteOfNow(name)
	_, err := s.changeRemote(s.t.Context(), api.DBRemote{Site: of.Site, Name: of.Name, ID: of.ID, Off: len(from) == 0, From: ident.Shortest(theseNetworks(from...)), ReadOnly: readOnly, Restart: true}, quiet)
	return err
}

func (s *server) mustOpen(name string, from ...string) (password string) {
	s.t.Helper()
	password, err := s.remotePassword(name)
	if err = errors.Join(err, s.openTo(name, false, from...)); err != nil {
		s.t.Fatal(err)
	}
	return password
}

// look is what KeepRemote does every minute.
func (s *server) look() error { return s.settleRemote(s.t.Context(), quiet) }

func (s *server) trouble(name string) string {
	s.t.Helper()
	trouble, _ := s.whyClosed(name)
	return trouble
}

func (s *server) whyClosed(name string) (trouble, reason string) {
	s.t.Helper()
	for _, db := range s.databasesOf(s.t, "a.test") {
		if db.Name.String() == name && db.Remote != nil {
			return db.Remote.Trouble, db.Remote.Reason
		}
	}
	return "no access", ""
}

// From the first password to the deletion of the database.
func TestADatabaseForOtherAddresses(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "a_b", "a_b")
	s.createDB(t, "a.test", "axb", "axb")                   // the _ in a GRANT would let the first one into this
	s.context = func(ctx context.Context, cmd sysrun.Cmd) { // each of these holds up all other changes
		if _, limited := ctx.Deadline(); !limited && strings.HasSuffix(cmd.Path, "/mariadb") {
			t.Errorf("no limit for %v", cmd.Args)
		}
	}
	wantCode(t, "without a password", s.openTo("a_b", false, "203.0.113.9"), rpc.CodeConflict, "there is no password yet")
	password, err := s.remotePassword("a_b")
	if err != nil || len(password) < 32 || m.comesIn("a_b", password, true) != "" || m.starts > 0 {
		t.Fatalf("the first password opens something: %v, %+v", err, m.accounts)
	}
	of, _ := s.remoteOfNow("a_b")
	_, err = s.changeRemote(t.Context(), api.DBRemote{Site: of.Site, Name: of.Name, ID: of.ID, From: theseNetworks("203.0.113.9")}, quiet)
	if wantCode(t, "nobody has confirmed the restart", err, rpc.CodeConflict, "MariaDB has to be restarted for this"); m.starts > 0 {
		t.Error("it was restarted")
	}
	if err := s.openTo("a_b", false, "203.0.113.9", "2001:db8::/64"); err != nil {
		t.Fatal(err)
	}
	if got := m.comesIn("a_b", password, true); got != "a_b: changes" || m.comesIn("a_b", password, false) != "" || m.bound != "*" || m.starts != 1 || s.trouble("a_b") != "" {
		t.Errorf("open: %q, MariaDB listens at %q after %d starts, trouble %q", got, m.bound, m.starts, s.trouble("a_b"))
	}

	// One address more ends no connection, one less does. The second database takes no restart.
	m.kills = 0
	if err := s.openTo("a_b", false, "203.0.113.9", "2001:db8::/64", "198.51.100.0/24"); err != nil || m.kills > 0 {
		t.Errorf("wider: %v, %d", err, m.kills)
	}
	if err := s.openTo("a_b", false, "198.51.100.0/24"); err != nil || m.kills == 0 {
		t.Errorf("narrower: %v, %d", err, m.kills)
	}
	s.mustOpen("axb", "203.0.113.9")
	if m.starts != 1 {
		t.Errorf("%d starts", m.starts)
	}

	// Only reading, unless something needs the other rights.
	m.objects["a_b"] = []string{"trigger spy", "view sales"}
	wantCode(t, "a trigger", s.openTo("a_b", true, "198.51.100.0/24"), rpc.CodeConflict, "needs the other rights: trigger spy, view sales. Delete it")
	delete(m.objects, "a_b")
	if err := s.openTo("a_b", true, "198.51.100.0/24"); err != nil || m.comesIn("a_b", password, true) != "a_b: reads" {
		t.Errorf("only reading: %v, %q", err, m.comesIn("a_b", password, true))
	}
	m.kills = 0
	fresh, err := s.remotePassword("a_b")
	if err != nil || m.comesIn("a_b", password, true) != "" || m.comesIn("a_b", fresh, true) != "a_b: reads" || m.kills == 0 {
		t.Errorf("a new password: %v", err)
	}

	// Off, and MariaDB is not restarted for that. After the last one, it listens only here from its next start on.
	if err := s.openTo("a_b", false); err != nil || m.comesIn("a_b", fresh, true) != "" || !strings.Contains(s.read(MariaDBConf), "= *") {
		t.Errorf("one of two is off: %v", err)
	}
	if err := s.openTo("axb", false); err != nil || strings.Contains(s.read(MariaDBConf), "= *") || m.starts != 1 {
		t.Errorf("both are off: %v, %d starts", err, m.starts)
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "a_b"), quiet); err != nil || m.accounts["a_b-remote"] != nil {
		t.Errorf("deleted: %v, %+v", err, m.accounts)
	}
}

// ufw leaves open connections alone, so whoever is taken off a list has to be thrown out, wherever the operation breaks off.
func TestWhoeverIsTakenOffTheListIsThrownOut(t *testing.T) {
	for _, off := range []bool{false, true} {
		for cut := range 25 { // MariaDB gives no answer from this statement on
			s, m := remoteServer(t)
			password := s.mustOpen("shop", "203.0.113.9", "198.51.100.7")
			m.visit("shop", password, "203.0.113.9", "198.51.100.7")
			m.visitors["admin"] = []string{"203.0.113.9"} // with an account that the owner has made
			if len(m.visitors["shop-remote"]) != 2 {
				t.Fatal("nobody is connected")
			}
			stays := []string{"198.51.100.7"}
			if off {
				stays = nil
			}
			m.cut = cut
			err := s.openTo("shop", false, stays...)
			m.cut = 0
			if off && len(s.databasesOf(t, "a.test")[0].Remote.From) > 0 {
				t.Errorf("cut at %d: to turn it off always works: %v", cut, err)
			}
			if err := s.look(); err != nil {
				t.Fatal(err)
			}
			_, now := s.remoteOfNow("shop")
			if gone := !slices.Contains(now.From, netip.MustParsePrefix("203.0.113.9/32")); gone && (slices.Contains(m.visitors["shop-remote"], "203.0.113.9") || len(m.visitors["admin"]) > 0) || !gone && err == nil {
				t.Errorf("off %t, cut at %d: %v, open to %v, and connected are %q", off, cut, err, now.From, m.visitors)
			}
		}
	}
}

// Whoever waits for the lock gets it as soon as the operation gives it back, and can have it for half an hour. By then the record and what
// it closes are the same, so the operation must not need it once more.
func TestNobodyGetsTheLockBeforeSomebodyIsOut(t *testing.T) {
	for name, tt := range map[string]struct {
		do    func(s *server) error
		stays []string // connected to blog, which is only closed for the address of shop
	}{
		"off":      {func(s *server) error { return s.openTo("shop", false) }, nil},
		"narrower": {func(s *server) error { return s.openTo("shop", false, "198.51.100.7") }, nil},
		"reads":    {func(s *server) error { return s.openTo("shop", true, "198.51.100.7", "203.0.113.9") }, []string{"203.0.113.9"}},
		"password": {func(s *server) error { _, err := s.remotePassword("shop"); return err }, []string{"203.0.113.9"}},
		"deletion": {func(s *server) error {
			_, err := s.dropDatabase(s.t.Context(), s.dbDrop(s.t, "a.test", "shop"), quiet)
			return err
		}, nil},
		"restart": {func(s *server) error {
			return s.noteRemote(s.t.Context(), func(dbs databases) { dbs.Databases["shop"] = dbs.Databases["shop"].openTo(nil, false) })
		}, nil},
	} {
		s, m := remoteServer(t)
		s.createDB(t, "a.test", "blog", "blog")
		password, of := s.mustOpen("shop", "203.0.113.9", "198.51.100.7"), s.mustOpen("blog", "192.0.2.1")
		m.visit("shop", password, "203.0.113.9")
		m.visit("blog", of, "203.0.113.9") // the firewall cannot tell them apart
		if len(m.visitors["shop-remote"])+len(m.visitors["blog-remote"]) != 2 {
			t.Fatal("nobody is connected")
		}
		// From the moment at which the record is written, whoever asks for the lock finds that somebody else has it.
		write, release := s.Agent.write, func() {}
		s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
			if path == s.at(databasesPath) {
				s.Agent.write = write
				_ = os.Remove(s.at(changeLock)) // which is there if the operation has it. That is its own from now on
				var err error
				if release, err = s.acquire(t.Context(), changeLock); err != nil {
					t.Error(err)
				}
			}
			return write(path, data, mode, uid, gid)
		}
		if err := tt.do(s); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(m.visitors["shop-remote"]) > 0 || !slices.Equal(m.visitors["blog-remote"], tt.stays) {
			t.Errorf("%s: connected are %q", name, m.visitors)
		}
		release()
	}
}

// If only the firewall has not finished, the restart was not in vain: the look opens the port, and nothing is taken back.
func TestTheFirstAccessWhileTheFirewallIsBusy(t *testing.T) {
	s, m := remoteServer(t)
	password, err := s.remotePassword("shop")
	if err != nil {
		t.Fatal(err)
	}
	m.fw.Disturb = func([]string) error { return errors.New("busy") }
	wantCode(t, "ufw is busy", s.openTo("shop", false, "203.0.113.9"), rpc.CodeFailed, "not all of this is done yet, and the panel tries again within a minute")
	if m.bound != "*" || m.starts != 1 || m.comesIn("shop", password, true) != "" {
		t.Errorf("MariaDB at %s after %d starts, he can %q", m.bound, m.starts, m.comesIn("shop", password, true))
	}
	m.fw.Disturb = nil
	if err := s.look(); err != nil || m.comesIn("shop", password, true) == "" || m.starts != 1 {
		t.Errorf("a minute later: %v, he can %q", err, m.comesIn("shop", password, true))
	}
}

// A connection can end by itself between the list and its end, and MariaDB calls that an error. The others end nevertheless.
func TestAConnectionThatHasEndedByItself(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9", "198.51.100.7")
	m.visitors["admin"], m.visitors["boss"] = []string{"203.0.113.9"}, []string{"203.0.113.9"}
	run := s.mariadb
	s.mariadb = func(statements string) (string, error) {
		if strings.HasPrefix(statements, "KILL CONNECTION 1") || strings.Contains(statements, ";\nKILL CONNECTION 1") {
			delete(m.visitors, "admin")
		}
		return run(statements)
	}
	if err := s.openTo("shop", false, "198.51.100.7"); err != nil || len(m.visitors["admin"])+len(m.visitors["boss"]) > 0 {
		t.Errorf("%v, connected are %q", err, m.visitors)
	}
	if kind, err := s.unfinished(goingMarker); err != nil || kind != "" {
		t.Errorf("the marker: %q, %v", kind, err)
	}
}

// The regular look ends no connection, and neither does an address more.
func TestNobodyIsThrownOutWithoutAReason(t *testing.T) {
	s, m := remoteServer(t)
	password := s.mustOpen("shop", "203.0.113.9")
	m.visit("shop", password, "203.0.113.9")
	m.visitors["boss"] = []string{"203.0.113.9"}
	if err := errors.Join(s.look(), s.openTo("shop", false, "203.0.113.9", "198.51.100.7"), s.look()); err != nil || len(m.visitors["boss"])+len(m.visitors["shop-remote"]) != 2 {
		t.Errorf("%v, connected are %q", err, m.visitors)
	}
}

// If two reasons hold, the row says the one that keeps out more.
func TestTheReasonThatKeepsOutMore(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "blog", "blog")
	s.mustOpen("shop", "203.0.113.9")
	s.mustOpen("blog", "203.0.113.9", "2001:db8::/64")
	m.fw.NoIPv6 = true
	m.fw.Write(t, s.root)
	if err := s.look(); err != nil {
		t.Fatal(err)
	}
	m.listen("127.0.0.1") // somebody has restarted it with another file
	if shop, blog := s.trouble("shop"), s.trouble("blog"); shop != api.RemoteNotListening || blog != api.RemoteNotListening {
		t.Errorf("shop %q, blog %q", shop, blog)
	}
	m.turn("inactive")
	if shop, blog := s.trouble("shop"), s.trouble("blog"); shop != api.RemoteNoFirewall || blog != api.RemoteNoFirewall {
		t.Errorf("and without the firewall: shop %q, blog %q", shop, blog)
	}
}

// A warning is only about what is still so at the next look, and not about a site that is being restored.
func TestWhatTheServerSaysOfDirectAccess(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "blog", "blog")
	look := func(when string, unknown bool, names ...string) {
		t.Helper()
		_ = s.look()
		s.noteTroubles(t.Context())
		status, found := s.machine(), []string{}
		for _, one := range status.Databases {
			found = append(found, fmt.Sprintf("%s %s %t", one.Site, one.Name, one.Open))
		}
		if !slices.Equal(found, append([]string{}, names...)) || status.DatabasesUnknown != unknown {
			t.Errorf("%s: %q, not known: %t", when, found, status.DatabasesUnknown)
		}
	}
	if !s.machine().DatabasesUnknown {
		t.Error("nobody has looked, and it is known")
	}
	look("nobody has any", false)
	s.mustOpen("shop", "203.0.113.9")
	s.mustOpen("blog", "2001:db8::/64")
	look("on", false)
	m.turn("inactive")
	look("off at one look", false)
	look("and at the next one", false, "a.test blog false", "a.test shop false")
	m.turn("active")
	look("on again", false)
	m.fw.NoIPv6 = true
	m.fw.Write(t, s.root)
	look("without IPv6", false)
	look("which only one of them needs", false, "a.test blog false")
	m.fw.NoIPv6 = false
	m.fw.Write(t, s.root)
	look("with IPv6", false)

	m.accounts["shop-remote"].locked = false
	s.record(func(dbs databases) { dbs.Databases["shop"] = dbs.Databases["shop"].openTo(nil, false) })
	run := s.mariadb
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "ACCOUNT LOCK") {
			return "", errors.New("no")
		}
		return run(statements)
	}
	look("it cannot be closed", false)
	look("and still not", false, "a.test shop true")
	s.mariadb = func(string) (string, error) { return "", errors.New("no answer") }
	look("no answer once", false, "a.test shop true") // and so it may still be
	look("no answer twice", true, "a.test shop true")
	s.mariadb = run
	look("closed", false)

	s.mustDo(os.MkdirAll(s.at(restoreDir), 0o700))
	s.mustDo(s.beginJournal(t.Context(), &restoreJournal{Site: domain(t, "a.test"), Phase: phaseReplacing}, nil, nil, nil))
	look("a restore", false)
	look("which takes long", false)

	// The next agent knows nothing of before. What it sees at once is only a trouble if it stays.
	s.mustDo(s.finishRestores(t.Context()))
	m.turn("inactive")
	s.remoteLooks = remoteLooks{}
	look("another agent", true)
	look("at its second look", false, "a.test blog false")
}

// Whoever compares two reports takes a warning for solved that is neither there nor among what is not known. That must only be so if the last
// answer was that all is well, in whatever order the answers come, and whenever the agent starts again.
func TestNoWarningIsSolvedWithoutAnAnswer(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	answers := s.mariadb
	s.mustDo(os.MkdirAll(s.at(restoreDir), 0o700))
	restoring := false
	// look has the server be in one of these states, and returns what a report has then.
	look := func(state byte) (found string) {
		t.Helper()
		if (state == 'r') != restoring {
			if restoring = !restoring; restoring {
				s.mustDo(s.beginJournal(t.Context(), &restoreJournal{Site: domain(t, "a.test"), Phase: phaseReplacing}, nil, nil, nil))
			} else {
				s.mustDo(os.RemoveAll(s.at(journalDir(domain(t, "a.test")))))
			}
		}
		s.mariadb, m.accounts["shop-remote"].locked = answers, state != '+'
		switch state {
		case '|':
			s.remoteLooks = remoteLooks{} // another agent, which has not looked yet
		case '?':
			s.mariadb = func(string) (string, error) { return "", errors.New("no answer") }
			fallthrough
		default:
			s.noteTroubles(t.Context())
		}
		status := s.machine()
		if found = "."; len(status.Databases) > 0 {
			found = "!"
		}
		if status.DatabasesUnknown {
			found += "?"
		}
		return found
	}
	// + well, - nobody gets in, ? no answer, r the site is being restored, | the agent starts. Then . nothing, ! the warning, ? not known.
	for states, want := range map[string]string{
		"++": ". .", "+-": ". .", "+--": ". . !", "+--+": ". . ! .", "+-+-": ". . . .", "+?+": ". . .", "+??": ". . .?", "+??+": ". . .? .",
		"+--?": ". . ! !", "+--??": ". . ! ! !?", "+--?-": ". . ! ! !", "+--?+": ". . ! ! .", "+--??+": ". . ! ! !? .", "+-?-": ". . . !",
		"+--r": ". . ! !", "+--rrr": ". . ! ! ! !", "+--r-": ". . ! ! !", "+--r+": ". . ! ! .", "+rr": ". . .", "+-rr": ". . . .", "+-r-": ". . . !",
		"|+": ".? .", "|-": ".? .?", "|--": ".? .? !", "|?": ".? .?", "|?+": ".? .? .", "|-?-": ".? .? .? !", "|?-": ".? .? .?", "|?--": ".? .? .? !", "|r": ".? .?", "|rr+": ".? .? .? .", "|r--": ".? .? .? !",
	} {
		s.remoteLooks = remoteLooks{done: true}
		var found []string
		for i := range len(states) {
			found = append(found, look(states[i]))
		}
		if got := strings.Join(found, " "); got != want {
			t.Errorf("%s: %s, want %s", states, got, want)
		}
	}
	kinds, length, all := "+-?r|", 5, 3125
	if testing.Short() {
		length, all = 4, 625
	}
	for number := range all {
		s.remoteLooks = remoteLooks{done: true}
		states, told, well := "", false, true
		for range length {
			state := kinds[number%len(kinds)]
			number /= len(kinds)
			states += string(state)
			found := look(state)
			if state == '+' || state == '-' {
				well = state == '+'
			}
			if told && !well && found == "." {
				t.Fatalf("%s: the warning is solved, and nobody has said so", states)
			}
			if well && state == '+' && found != "." {
				t.Fatalf("%s: all is well, and the report has %s", states, found)
			}
			told = strings.HasPrefix(found, "!") || told && !well
		}
	}
}

// "Off" is only said if MariaDB says the same.
func TestAnAccessThatIsNotOffYet(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	s.record(func(dbs databases) { dbs.Databases["shop"] = dbs.Databases["shop"].openTo(nil, false) })
	if trouble := s.trouble("shop"); trouble != api.RemoteUnknown {
		t.Errorf("the account is still open: %q", trouble)
	}
	if err := s.look(); err != nil || s.trouble("shop") != "" {
		t.Errorf("a minute later: %v, %q", err, s.trouble("shop"))
	}
	run := s.mariadb
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "CONCAT(User, '@', Host)") {
			return "", errors.New("no answer")
		}
		return run(statements)
	}
	if trouble := s.trouble("shop"); trouble != api.RemoteUnknown {
		t.Errorf("no answer: %q, MariaDB at %s", trouble, m.bound)
	}
}

// Only the look opens an account, once it is certain of the port. A new password does not.
func TestANewPasswordOpensNothingByItself(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9", "198.51.100.7")
	m.fw.Disturb = func([]string) error { return errors.New("busy") }
	if err := s.openTo("shop", false, "203.0.113.9"); err == nil || !m.fw.LetsIn("198.51.100.7", 3306, "tcp") {
		t.Fatalf("ufw is not busy: %v", err)
	}
	password, err := s.remotePassword("shop")
	if err != nil || m.comesIn("shop", password, true) != "" || s.trouble("shop") != api.RemoteLocked {
		t.Errorf("%v, he %q, trouble %q", err, m.comesIn("shop", password, true), s.trouble("shop"))
	}
	m.fw.Disturb = nil
	if err := s.look(); err != nil || m.comesIn("shop", password, true) != "shop: changes" {
		t.Errorf("a minute later: %v, he %q", err, m.comesIn("shop", password, true))
	}
	if files, err := filepath.Glob("*.go"); err != nil {
		t.Error(err)
	} else {
		var unlock []string
		for _, name := range files {
			if text, err := os.ReadFile(name); err != nil {
				t.Error(err)
			} else if !strings.HasSuffix(name, "_test.go") && strings.Contains(string(text), "ACCOUNT UNLOCK") {
				unlock = append(unlock, name+": "+strconv.Itoa(strings.Count(string(text), "ACCOUNT UNLOCK")))
			}
		}
		if !slices.Equal(unlock, []string{"dbremote.go: 1"}) {
			t.Errorf("accounts are opened in %q", unlock)
		}
	}
}

// The firewall has one list for all databases, so together they must not open the port to everybody, nor without any limit.
func TestTheAddressesOfAllDatabasesTogether(t *testing.T) {
	s, m := remoteServer(t)
	names := []string{"shop", "blog", "wiki", "news"}
	for i, name := range names {
		if i > 0 {
			s.createDB(t, "a.test", name, name)
		}
		if _, err := s.remotePassword(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.openTo("shop", false, "0.0.0.0/1"); err != nil {
		t.Fatal(err)
	}
	record := s.read(databasesPath)
	wantCode(t, "two halves", s.openTo("blog", false, "128.0.0.0/1"), rpc.CodeConflict, "this lets in everybody, so nothing was changed")
	if s.read(databasesPath) != record || m.fw.LetsIn("203.0.113.9", 3306, "tcp") {
		t.Error("something was changed")
	}
	many := func(from int) (all []string) {
		for i := range api.MaxRemoteAddresses {
			all = append(all, fmt.Sprintf("203.0.113.%d", 64*from+2*i)) // none of them side by side
		}
		return all
	}
	for i, name := range names[:3] {
		if err := s.openTo(name, false, many(i)...); err != nil {
			t.Fatal(err)
		}
	}
	wantCode(t, "too many", s.openTo("news", false, many(3)...), rpc.CodeConflict, "at most 100 addresses and networks, and with these there are 128")
	if err := s.openTo("news", false, many(0)...); err != nil { // the same ones count once
		t.Error(err)
	}
}

// Nobody gets in to a database that is gone, also if the firewall has refused to open it before.
func TestADeletionTakesTheAddressesAlong(t *testing.T) {
	s, m := remoteServer(t)
	m.fw.Disturb = func([]string) error { return errors.New("busy") }
	if _, err := s.remotePassword("shop"); err != nil {
		t.Fatal(err)
	}
	if err := s.openTo("shop", false, "203.0.113.9"); err == nil || !strings.Contains(s.read(firewall.Path), "203.0.113.9") {
		t.Fatalf("ufw is not busy: %v", err)
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	m.fw.Disturb = nil
	if err := s.look(); err != nil || strings.Contains(s.read(firewall.Path), "203.0.113.9") || m.fw.LetsIn("203.0.113.9", 3306, "tcp") {
		t.Errorf("%v, %s", err, s.read(firewall.Path))
	}
}

// Somebody can hold up a deletion, for example with a table that he has locked. The port is closed by then, and everybody is out.
func TestADeletionThatIsHeldUpHasClosedThePort(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "blog", "blog")
	shop, blog := s.mustOpen("shop", "203.0.113.9"), s.mustOpen("blog", "192.0.2.1")
	m.visit("shop", shop, "203.0.113.9")
	m.visit("blog", blog, "203.0.113.9", "192.0.2.1") // the firewall cannot tell the databases apart
	if len(m.visitors["shop-remote"]) != 1 || len(m.visitors["blog-remote"]) != 2 {
		t.Fatalf("connected are %q", m.visitors)
	}
	run := s.mariadb
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "DROP DATABASE") {
			return "", errors.New("ERROR 1205 (HY000): Lock wait timeout exceeded")
		}
		return run(statements)
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err == nil {
		t.Fatal("nobody holds it up")
	}
	if len(m.visitors["shop-remote"])+len(m.visitors["blog-remote"]) > 0 || m.fw.LetsIn("203.0.113.9", 3306, "tcp") {
		t.Errorf("connected are %q, and the port lets him in: %t", m.visitors, m.fw.LetsIn("203.0.113.9", 3306, "tcp"))
	}
	if !m.fw.LetsIn("192.0.2.1", 3306, "tcp") || m.comesIn("blog", blog, true) == "" || m.comesIn("shop", shop, true) != "" {
		t.Error("whoever may use the other database does not come in again, or somebody the one that is deleted")
	}
	s.mariadb = run
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil || m.accounts["shop-remote"] != nil {
		t.Errorf("once more: %v", err)
	}
	if dbs, err := s.loadDatabases(); err != nil || len(dbs.Databases) != 1 || !dbs.Databases["blog"].Remote.on() {
		t.Errorf("the record: %v, %+v", err, dbs)
	}
}

// What is about something else, or lacks something, changes nothing.
func TestRequestsForOtherAddressesThatAreRefused(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	record := s.read(databasesPath)
	of, _ := s.remoteOfNow("shop")
	good := api.DBRemote{Site: of.Site, Name: of.Name, ID: of.ID, From: theseNetworks("198.51.100.24"), Restart: true}
	for name, change := range map[string]func(*api.DBRemote){
		"another site":   func(r *api.DBRemote) { r.Site = domain(t, "b.test") },
		"an earlier one": func(r *api.DBRemote) { r.ID = "earlier" },
		"no ID":          func(r *api.DBRemote) { r.ID = "" },
		"nobody":         func(r *api.DBRemote) { r.From = nil },
		"both":           func(r *api.DBRemote) { r.Off = true },
		"twice":          func(r *api.DBRemote) { r.From = theseNetworks("192.0.2.1", "192.0.2.1") },
		"everybody":      func(r *api.DBRemote) { r.From = theseNetworks("0.0.0.0/1", "128.0.0.0/1") },
	} {
		req := good
		change(&req)
		if _, err := s.changeRemote(t.Context(), req, quiet); err == nil || s.read(databasesPath) != record {
			t.Errorf("%s: %v", name, err)
		}
	}
	of.Passwords--
	_, err := s.resetRemotePassword(t.Context(), of, quiet)
	wantCode(t, "the same password twice", err, rpc.CodeConflict, "was asked for since")
	m.rest = func(string) (string, error) { return "", nil } // an answer that is missing is no "none"
	s.mariadb = func(statements string) (string, error) {
		if strings.Contains(statements, "COUNT(*)") {
			return "", nil
		}
		return m.run(statements)
	}
	wantCode(t, "no answer about triggers", s.openTo("shop", true, "203.0.113.9"), rpc.CodeFailed, "it cannot be told what in the database was made")
}

// Without the firewall everybody would reach MariaDB, so nobody comes in until it is on again.
func TestDatabasesOnlyOpenWithTheFirewall(t *testing.T) {
	s, m := remoteServer(t)
	password, err := s.remotePassword("shop")
	if err != nil {
		t.Fatal(err)
	}
	m.turn("inactive")
	wantCode(t, "off", s.openTo("shop", false, "203.0.113.9"), rpc.CodeConflict, "the firewall is off")
	m.turn("")
	wantCode(t, "not known", s.openTo("shop", false, "203.0.113.9"), rpc.CodeFailed, "it cannot be told whether the firewall is on")
	m.turn("active")
	if err := s.openTo("shop", false, "203.0.113.9"); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ firewall, can, trouble string }{
		{"inactive", "", api.RemoteNoFirewall}, {"", "", api.RemoteLocked}, {"active", "shop: changes", ""}, {"", "", api.RemoteLocked}, {"active", "shop: changes", ""},
	} {
		m.turn(step.firewall)
		if err := s.look(); (err != nil) != (step.firewall == "") || m.comesIn("shop", password, true) != step.can || s.trouble("shop") != step.trouble {
			t.Errorf("the firewall is %q: %v, he %q, trouble %q", step.firewall, err, m.comesIn("shop", password, true), s.trouble("shop"))
		}
	}
	for _, policy := range []string{"ACCEPT", "", "DROP"} { // one that lets everybody in is as good as none
		m.fw.Policy = policy
		m.fw.Write(t, s.root)
		if err := s.look(); (err == nil) != (policy == "DROP") || (m.comesIn("shop", password, true) != "") != (policy == "DROP") {
			t.Errorf("the firewall does %q by itself: %v, he %q", policy, err, m.comesIn("shop", password, true))
		}
	}
	m.turn("")
	if fresh, err := s.remotePassword("shop"); err != nil || m.comesIn("shop", fresh, true) != "" || m.comesIn("shop", password, true) != "" {
		t.Errorf("a new password while the firewall is not known: %v", err)
	}
	m.turn("inactive")
	if fresh, err := s.remotePassword("shop"); err != nil || m.comesIn("shop", fresh, true) != "" {
		t.Errorf("a new password opens it: %v", err)
	}
	if err := s.openTo("shop", false); err != nil {
		t.Errorf("to turn it off always works: %v", err)
	}
}

// The rules are all there, but the panel itself has locked the account, because it is not certain of something. The row must not say that
// the access is on.
func TestTheRowSaysThatThePanelHasLockedIt(t *testing.T) {
	restore := func(s *server, phase string) {
		s.mustDo(os.MkdirAll(s.at(restoreDir), 0o700))
		s.mustDo(s.beginJournal(t.Context(), &restoreJournal{Site: domain(t, "a.test"), Phase: phase}, nil, nil, nil))
	}
	for name, tt := range map[string]struct {
		breaks, repairs func(s *server, m *outsideMaria)
		reason          string
		fine            bool // for the look
	}{
		"sshd_config": {func(s *server, _ *outsideMaria) { s.fail["sshd -T"] = "line 3: Bad configuration option" }, func(s *server, _ *outsideMaria) { delete(s.fail, "sshd -T") },
			"cannot read the configuration of the SSH server", false},
		"the list of the firewall": {func(s *server, _ *outsideMaria) { s.write(firewall.Path, "{") }, func(s *server, _ *outsideMaria) { s.write(firewall.Path, "{}") }, firewall.Path, false},
		"off at the next start": {func(s *server, m *outsideMaria) { m.fw.Enabled = false; m.fw.Write(t, s.root) }, func(s *server, m *outsideMaria) { m.fw.Enabled = true; m.fw.Write(t, s.root) },
			"the firewall is not as the panel wants it", false},
		"a restore": {func(s *server, _ *outsideMaria) { restore(s, phaseReplacing) }, func(s *server, _ *outsideMaria) { s.mustDo(s.finishRestores(t.Context())) }, "a restore of a.test has not ended", true},
	} {
		s, m := remoteServer(t)
		password := s.mustOpen("shop", "203.0.113.9")
		if trouble, reason := s.whyClosed("shop"); trouble != "" || reason != "" {
			t.Errorf("%s: before %q, %q", name, trouble, reason)
		}
		tt.breaks(s, m)
		if err := s.look(); (err == nil) != tt.fine || m.comesIn("shop", password, true) != "" {
			t.Errorf("%s: %v, he %q", name, err, m.comesIn("shop", password, true))
		}
		if trouble, reason := s.whyClosed("shop"); trouble != api.RemoteLocked || !strings.Contains(reason, tt.reason) {
			t.Errorf("%s: %q, %q", name, trouble, reason)
		}
		tt.repairs(s, m)
		if err := s.look(); err != nil || m.comesIn("shop", password, true) == "" {
			t.Errorf("%s: repaired %v", name, err)
		}
		if trouble, reason := s.whyClosed("shop"); trouble != "" || reason != "" {
			t.Errorf("%s: repaired %q, %q", name, trouble, reason)
		}
		// Somebody has locked it since the last look, or MariaDB does not say.
		m.accounts["shop-remote"].locked = true
		if trouble, reason := s.whyClosed("shop"); trouble != api.RemoteLocked || reason != "" {
			t.Errorf("%s: locked by somebody %q, %q", name, trouble, reason)
		}
		m.bound = ""
		if trouble := s.trouble("shop"); trouble != api.RemoteUnknown {
			t.Errorf("%s: MariaDB says nothing: %q", name, trouble)
		}
	}
}

// Without rules for IPv6 only those with an address of IPv4 get in, and that does not change by itself.
func TestDatabasesWithoutRulesForIPv6(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "blog", "blog")
	s.mustOpen("shop", "203.0.113.9")
	s.mustOpen("blog", "203.0.113.9", "2001:db8::/64")
	m.fw.NoIPv6 = true
	m.fw.Write(t, s.root)
	if err := s.look(); err != nil || s.trouble("shop") != "" || s.trouble("blog") != api.RemoteNoIPv6 {
		t.Errorf("%v, shop %q, blog %q", err, s.trouble("shop"), s.trouble("blog"))
	}
}

// The account belongs to the panel, whatever somebody does to it on the server.
func TestTheAccountIsPutRight(t *testing.T) {
	s, m := remoteServer(t)
	password := s.mustOpen("shop", "203.0.113.9")
	for name, change := range map[string]func(*outsideAccount){
		"locked":         func(a *outsideAccount) { a.locked = true },
		"no encryption":  func(a *outsideAccount) { a.ssl = false },
		"no rights":      func(a *outsideAccount) { clear(a.rights) },
		"another one":    func(a *outsideAccount) { a.rights["`blog`.*"] = "SELECT" },
		"one table":      func(a *outsideAccount) { a.rights["`blog`.`users`"] = "SELECT" },
		"everything":     func(a *outsideAccount) { a.rights["*.*"] = "FILE" },
		"other password": func(a *outsideAccount) { a.hash = nativeHash("x") },
		"other limit":    func(a *outsideAccount) { a.most = 1 },
		"gone":           func(*outsideAccount) { delete(m.accounts, "shop-remote") },
	} {
		change(m.accounts["shop-remote"])
		err := s.look()
		if account := m.accounts["shop-remote"]; err != nil || m.comesIn("shop", password, true) != "shop: changes" || !account.ssl || account.most != 75 {
			t.Errorf("%s: %v, %+v", name, err, account)
		}
	}
	m.kills = 0
	if s.reset(); s.look() != nil || m.kills > 0 || changes(s.statements()) {
		t.Errorf("a look at one that is right changes something: %s", s.statements())
	}
	s.createDB(t, "a.test", "blog", "blog") // three share the connections of the site now
	if account := m.accounts["shop-remote"]; account.most != 66 || account.locked {
		t.Errorf("another database: %+v", account)
	}
}

// While a restore moves the tables, nobody comes in from other addresses, also if it was cut off and the agent looks before it goes on
// with that. Afterwards all is as before.
func TestARestoreKeepsOtherAddressesOut(t *testing.T) {
	for cut := range 60 {
		s, m := remoteServer(t)
		password := s.mustOpen("shop", "203.0.113.9")
		s.backUp(t)
		rest, moved := m.rest, false
		m.rest = func(statement string) (string, error) {
			if strings.HasPrefix(statement, "RENAME TABLE") {
				if moved = true; m.comesIn("shop", password, true) != "" {
					t.Errorf("cut %d: the tables move while somebody can come in", cut)
				}
			}
			return rest(statement)
		}
		m.cut = cut
		_ = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true}, quiet)
		m.cut = 0
		if err := errors.Join(s.finishRestores(t.Context()), s.look()); err != nil || m.comesIn("shop", password, true) != "shop: changes" {
			t.Errorf("cut %d: afterwards %v, he %q", cut, err, m.comesIn("shop", password, true))
		}
		if cut == 0 && !moved {
			t.Error("no table was moved")
		}
	}

	// The restore was killed, and the agent looks before it has undone it.
	s, m := remoteServer(t)
	password := s.mustOpen("shop", "203.0.113.9")
	if err := os.MkdirAll(s.at(restoreDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.beginJournal(t.Context(), &restoreJournal{Site: domain(t, "a.test"), Phase: phaseReplacing}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.look(); err != nil || m.comesIn("shop", password, true) != "" {
		t.Errorf("a restore was killed: %v, he %q", err, m.comesIn("shop", password, true))
	}
}

// While MariaDB is restarted, which can take minutes, everything else can be changed, but nothing else can need MariaDB.
func TestNobodyWaitsForARestartOfMariaDB(t *testing.T) {
	s, m := remoteServer(t)
	restart, seen := s.before, 0
	s.before = func(line string) {
		if strings.HasSuffix(line, "systemctl restart "+mariadbService) {
			for path, want := range map[string]bool{changeLock: false, databaseLock: true} {
				if held, err := s.isHeld(path); err != nil || held != want {
					t.Errorf("restart %d: %s is held: %t, %v", seen, path, held, err)
				}
			}
			seen++
		}
		restart(line)
	}
	for _, m.taken = range []bool{true, false} { // the first time it goes back
		if _, err := s.remotePassword("shop"); err != nil {
			t.Fatal(err)
		}
		of, _ := s.remoteOfNow("shop")
		_, err := s.changeRemote(t.Context(), api.DBRemote{Site: of.Site, Name: of.Name, ID: of.ID, From: theseNetworks("203.0.113.9"), Restart: true}, func(text string) {
			if text == "Restarting "+mariadbService {
				if err := s.look(); err != nil {
					t.Errorf("the look meanwhile: %v", err)
				}
			}
		})
		if (err != nil) != m.taken || m.bound != map[bool]string{true: "127.0.0.1", false: "*"}[m.taken] {
			t.Errorf("taken: %t: %v, it listens at %q", m.taken, err, m.bound)
		}
	}
	if seen != 3 {
		t.Errorf("%d restarts", seen)
	}
}

// MariaDB does not say what an account can do. It is locked nevertheless.
func TestAnAccountOfWhichNothingIsKnown(t *testing.T) {
	s, m := remoteServer(t)
	password := s.mustOpen("shop", "203.0.113.9")
	m.turn("inactive")
	s.mariadb = func(input string) (string, error) {
		if strings.Contains(input, "SHOW GRANTS") {
			return "", errors.New("ERROR 1205 (HY000): Lock wait timeout exceeded")
		}
		return m.run(input)
	}
	if err := s.look(); err == nil || m.comesIn("shop", password, true) != "" {
		t.Errorf("%v, he %q", err, m.comesIn("shop", password, true))
	}
}

// An account that somebody has made himself stays as it is.
func TestAnAccountOfTheOwner(t *testing.T) {
	s, m := remoteServer(t)
	m.accounts["shop-remote"] = &outsideAccount{hash: nativeHash("mine"), rights: map[string]string{"*.*": "ALL PRIVILEGES"}}
	_, err := s.remotePassword("shop")
	wantCode(t, "his account", err, rpc.CodeConflict, "somebody has made an account shop-remote@% in MariaDB")
	if _, r := s.remoteOfNow("shop"); r != nil || m.comesIn("shop", "mine", false) == "" {
		t.Errorf("it was changed, or noted: %+v", r)
	}
	delete(m.accounts, "shop-remote")
	m.bound = ""
	_, err = s.remotePassword("shop")
	wantCode(t, "no answer", err, rpc.CodeFailed, "MariaDB does not say which accounts it has")
}

// The agent has ended before it has restarted MariaDB. Nobody gets in, which the list says, and the same request goes on with it.
func TestMariaDBThatWasNotRestarted(t *testing.T) {
	s, m := remoteServer(t)
	password, err := s.remotePassword("shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.noteRemote(t.Context(), func(dbs databases) {
		dbs.Databases["shop"] = dbs.Databases["shop"].openTo(theseNetworks("203.0.113.9"), false)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.look(); err != nil || m.bound != "127.0.0.1" || m.starts > 0 || s.trouble("shop") != api.RemoteNotListening {
		t.Errorf("%v, it listens at %q, trouble %q", err, m.bound, s.trouble("shop"))
	}
	if err := s.openTo("shop", false, "203.0.113.9"); err != nil || m.bound != "*" || m.comesIn("shop", password, true) == "" || s.trouble("shop") != "" {
		t.Errorf("once more: %v, it listens at %q, trouble %q", err, m.bound, s.trouble("shop"))
	}
}

// A deletion that does not succeed leaves nobody in, and MariaDB is asked whether it has done what it was told.
func TestWhatMariaDBDoesNotDo(t *testing.T) {
	s, m := remoteServer(t)
	password := s.mustOpen("shop", "203.0.113.9")
	rest := m.rest
	m.rest = func(statement string) (string, error) {
		if strings.HasPrefix(statement, "DROP DATABASE") {
			return "", errors.New("ERROR 1205 (HY000): Lock wait timeout exceeded")
		}
		return rest(statement)
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err == nil {
		t.Fatal("it was deleted")
	}
	if err := s.look(); err != nil || m.comesIn("shop", password, true) != "" {
		t.Errorf("after a deletion that has failed: %v, he %q", err, m.comesIn("shop", password, true))
	}
	m.ignores = " ACCOUNT UNLOCK"
	if err := s.openTo("shop", false, "203.0.113.9"); err == nil || !strings.Contains(err.Error(), "the account shop-remote is not as MariaDB was told") {
		t.Errorf("nobody has looked: %v", err)
	}
}

// A deletion fails once, after it has noted that nobody comes from outside any more. The other database gets all of its share nevertheless.
func TestTheSharesAfterADeletionThatHasFailed(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "blog", "blog")
	rest, fails, share := m.rest, false, ""
	m.rest = func(statement string) (string, error) {
		if fails && strings.HasPrefix(statement, "DROP DATABASE") {
			return "", errors.New("ERROR 1205 (HY000): Lock wait timeout exceeded")
		}
		if _, n, ok := strings.Cut(statement, " WITH MAX_USER_CONNECTIONS "); ok && strings.Contains(statement, "`blog`@`localhost`") {
			share = strings.Trim(n, ";\n")
		}
		return rest(statement)
	}
	want := func(when string, n int) {
		t.Helper()
		if share != strconv.Itoa(connectionsEach(n)) {
			t.Errorf("%s: %q, want that of %d users", when, share, n)
		}
	}
	s.mustOpen("shop", "203.0.113.9")
	want("three users", 3)
	fails = true
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err == nil {
		t.Fatal("it was deleted")
	}
	fails = false
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	want("only one is left", 1)
}

// Whatever is in the way, MariaDB runs as before, and nobody is let in.
func TestMariaDBThatCannotListen(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*server, *outsideMaria)
		says   string
		starts int
	}{
		"another program":      {func(_ *server, m *outsideMaria) { m.ports(sshd.Loopback+" mariadbd 700", "0500000A mysqld 900") }, `another program listens at port 3306 of this server, which MariaDB needs at all addresses: "mysqld"`, 0},
		"one that nobody sees": {func(_ *server, m *outsideMaria) { m.taken = true }, "MariaDB runs as before", 2},
		"another file": {func(s *server, _ *outsideMaria) {
			s.write("/etc/mysql/mariadb.conf.d/99-mine.cnf", "[mariadbd]\nbind-address = 127.0.0.1\n")
		}, "Another file below /etc/mysql may have a line with bind-address", 1},
		"a mistake in it": {func(s *server, _ *outsideMaria) { s.fail["mariadbd --verbose --help"] = "unknown variable" }, "", 0},
		"packages":        {func(s *server, _ *outsideMaria) { s.held[packageLocks[0]] = true }, "packages are being installed", 0},
	} {
		s, m := remoteServer(t)
		password, err := s.remotePassword("shop")
		if err != nil {
			t.Fatal(err)
		}
		test.change(s, m)
		if err := s.openTo("shop", false, "203.0.113.9"); err == nil || !strings.Contains(err.Error(), test.says) {
			t.Errorf("%s: it says %v", name, err)
		}
		dbs, err := s.loadDatabases()
		if m.bound != "127.0.0.1" || m.starts != test.starts || err != nil || dbs.open() || strings.Contains(s.read(MariaDBConf), "= *") || m.comesIn("shop", password, true) != "" {
			t.Errorf("%s: it listens at %q after %d starts, %+v, %v", name, m.bound, m.starts, dbs, err)
		}
	}
}

// The regular look never starts MariaDB, whatever it was stopped by: the page Server has a button for that.
func TestTheLookDoesNotStartMariaDB(t *testing.T) {
	s, m := remoteServer(t)
	password := s.mustOpen("shop", "203.0.113.9")
	m.taken = true
	m.start()
	for range 3 {
		if err := s.look(); err == nil || m.starts != 2 {
			t.Errorf("%v, %d starts", err, m.starts)
		}
	}
	m.taken = false
	m.start()
	if err := s.look(); err != nil || m.bound != "*" || m.comesIn("shop", password, true) == "" || s.trouble("shop") != "" {
		t.Errorf("it runs again: %v, it listens at %q", err, m.bound)
	}
}

// MariaDB does not come back at all. The message says so, and the record that no database is open.
func TestMariaDBThatDoesNotComeBack(t *testing.T) {
	s, m := remoteServer(t)
	if _, err := s.remotePassword("shop"); err != nil {
		t.Fatal(err)
	}
	m.dead = true
	wantCode(t, "dead", s.openTo("shop", false, "203.0.113.9"), rpc.CodeFailed, "It is not certain that MariaDB runs as before")
	if _, r := s.remoteOfNow("shop"); r.on() || m.starts != 2 || strings.Contains(s.read(MariaDBConf), "= *") {
		t.Errorf("%+v after %d starts", r, m.starts)
	}
}

// On a server without any access nobody is asked, and the file of MariaDB is that of before.
func TestAServerWithoutAnyAccess(t *testing.T) {
	s, _ := remoteServer(t)
	s.reset()
	if err := s.look(); err != nil || len(s.Calls()) > 0 {
		t.Errorf("%v, %v", err, s.Calls())
	}
	file, err := MariaDBConfig(s.root)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(file); !strings.Contains(got, "\nbind-address = 127.0.0.1\n") || !strings.Contains(got, "\nmax_connections = 400\n") {
		t.Errorf("the file is\n%s", got)
	}
	s.write(databasesPath, "{")
	if got, err := MariaDBConfig(s.root); err != nil || string(got) != string(file) {
		t.Errorf("if nobody can read the record: %s", got)
	}
}

// The password is in one answer, and nowhere else.
func TestThePasswordForOtherAddresses(t *testing.T) {
	s, _ := remoteServer(t)
	s.reset()
	password := s.mustOpen("shop", "203.0.113.9")
	s.nowhere(t, password)
	if strings.Contains(s.statements(), password) {
		t.Error("MariaDB gets the password")
	}
	s.fail["mariadb --no-defaults"] = "ERROR 1064 (42000) at line 1: near '" + nativeHash(password) + "'"
	if _, err := s.remotePassword("shop"); err == nil || strings.Contains(fmt.Sprintf("%v %v", err, errors.Unwrap(err)), "*") {
		t.Errorf("the error has the hash: %v", err)
	}
}

func TestAccountsOfOthers(t *testing.T) {
	s, m := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	m.others = "admin@%\ngone-remote@%\n"
	all, err := s.outsideDatabases(t.Context(), api.DBOutsideOf{Site: domain(t, "a.test")}, quiet)
	if err != nil || !slices.Equal(all.Others, []string{"admin@%", "gone-remote@%"}) {
		t.Errorf("%+v, %v", all, err)
	}
	m.bound = ""
	_, err = s.outsideDatabases(t.Context(), api.DBOutsideOf{Site: domain(t, "a.test")}, quiet)
	wantCode(t, "no answer", err, rpc.CodeFailed, "MariaDB does not say who else")
}

// The panel says before a change whether MariaDB is restarted for it.
func TestWhetherMariaDBIsRestarted(t *testing.T) {
	s, m := remoteServer(t)
	want := func(when string, restart bool) {
		t.Helper()
		if all, err := s.outsideDatabases(t.Context(), api.DBOutsideOf{Site: domain(t, "a.test")}, quiet); err != nil || all.Restart != restart {
			t.Errorf("%s: %+v, %v", when, all, err)
		}
	}
	want("nothing is open", true)
	if _, err := s.remotePassword("shop"); err != nil {
		t.Fatal(err)
	}
	want("a password was made", true)
	s.mustOpen("shop", "203.0.113.9")
	want("one is open", false)
	if err := s.openTo("shop", false); err != nil {
		t.Fatal(err)
	}
	want("off, until its next start", false)
	m.start()
	want("after that", true)
}

// The port is open for exactly those who may reach any database, and rules of others stay. Whoever has to go is out before ufw begins, and
// nobody comes in before it has ended.
func TestThePortOfMariaDB(t *testing.T) {
	s, m := remoteServer(t)
	s.createDB(t, "a.test", "blog", "blog")
	m.fw.Do("allow 25/tcp")
	m.fw.Write(t, s.root)
	password, err := s.remotePassword("shop")
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	m.fw.Disturb = func(args []string) error {
		steps = append(steps, fmt.Sprintf("%s, he can: %q, MariaDB at %s", strings.Join(args, " "), m.comesIn("shop", password, true), m.bound))
		return nil
	}
	want := func(when string, reach, not []string, order ...string) {
		t.Helper()
		if !slices.Equal(steps, order) {
			t.Errorf("%s:\n%s", when, strings.Join(steps, "\n"))
		}
		steps = nil
		for i, from := range slices.Concat(reach, not) {
			if m.fw.LetsIn(from, 3306, "tcp") != (i < len(reach)) {
				t.Errorf("%s: %s gets in: %t", when, from, i >= len(reach))
			}
		}
		if !m.fw.LetsIn("203.0.113.77", 25, "tcp") || !m.fw.LetsIn("203.0.113.77", 443, "tcp") {
			t.Errorf("%s: %q", when, m.fw.Has())
		}
	}
	// shown is what the page about the firewall gets.
	shown := func(when string, sites []string, open bool, networks ...string) {
		t.Helper()
		status, err := s.firewallStatus(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		port := api.FixedPort{Port: "3306", Proto: "tcp", Purpose: api.DatabasesPurpose, Open: open}
		if fmt.Sprint(status.Databases) != fmt.Sprint(networks) || fmt.Sprint(status.DatabaseSites) != fmt.Sprint(sites) || slices.Contains(status.Fixed, port) != (len(networks) > 0) || len(status.Fixed) != 4+min(1, len(networks)) {
			t.Errorf("%s: %+v", when, status)
		}
	}
	shown("closed", nil, false)
	if err := s.openTo("shop", false, "203.0.113.9"); err != nil {
		t.Fatal(err)
	}
	shown("open", []string{"a.test"}, true, "203.0.113.9/32")
	on, off := &remoteAccess{From: []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32")}}, &remoteAccess{Passwords: 1}
	all := databases{Databases: map[string]database{"a": {Site: domain(t, "b.test"), Remote: on}, "b": {Site: domain(t, "a.test"), Remote: on}, "c": {Site: domain(t, "a.test"), Remote: on},
		"d": {Site: domain(t, "c.test"), Remote: off}, "e": {Site: domain(t, "d.test")}}}
	if sites := all.openSites(); fmt.Sprint(sites) != "[a.test b.test]" {
		t.Errorf("open for %v", sites)
	}
	want("open", []string{"203.0.113.9"}, []string{"203.0.113.10", "2001:db8::1"}, "allow from 203.0.113.9 to any port 3306 proto tcp comment simple-panel: databases, he can: \"\", MariaDB at 127.0.0.1")
	s.mustOpen("blog", "203.0.113.9", "2001:db8::/64")
	steps = nil
	want("two", []string{"203.0.113.9", "2001:db8::1"}, []string{"203.0.113.10"})
	if err := s.openTo("shop", false); err != nil {
		t.Fatal(err)
	}
	want("one of two is off", []string{"203.0.113.9", "2001:db8::1"}, []string{"203.0.113.10"})
	if err := s.openTo("shop", false, "198.51.100.7"); err != nil {
		t.Fatal(err)
	}
	steps = nil
	if err := s.openTo("blog", false); err != nil {
		t.Fatal(err)
	}
	if steps = steps[:min(1, len(steps))]; len(steps) != 1 || !strings.HasPrefix(steps[0], "delete allow from") {
		t.Errorf("the other one is off: %q", steps)
	}
	steps = nil
	want("only the first one", []string{"198.51.100.7"}, []string{"203.0.113.9", "2001:db8::1"})

	// ufw does nothing. The account is locked nevertheless, and the look closes the port later.
	could := ""
	m.fw.Disturb = func([]string) error {
		could = m.comesIn("shop", password, true)
		return errors.New("busy")
	}
	wantCode(t, "ufw is busy", s.openTo("shop", false), rpc.CodeFailed, "not all of this is done yet, and the panel tries again within a minute: ufw delete allow from 198.51.100.7 to any port 3306 proto tcp")
	if could != "" {
		t.Error("he was in while ufw was asked")
	}
	if strings.Contains(s.read(MariaDBConf), "= *") {
		t.Error("MariaDB is still to listen for others")
	}
	if m.comesIn("shop", password, true) != "" || !m.fw.LetsIn("198.51.100.7", 3306, "tcp") {
		t.Error("he still comes in, or ufw has done something")
	}
	if err := s.look(); err == nil {
		t.Error("ufw is still busy")
	}
	m.fw.Disturb = nil
	if err := s.look(); err != nil {
		t.Error(err)
	}
	want("closed later", nil, []string{"198.51.100.7"})

	// An address less: nobody is in while the port still lets in the one that goes.
	if err := s.openTo("shop", false, "198.51.100.7", "203.0.113.9"); err != nil {
		t.Fatal(err)
	}
	m.fw.Disturb = func([]string) error { could += m.comesIn("shop", password, true); return nil }
	if err := s.openTo("shop", false, "198.51.100.7"); err != nil || could != "" || m.comesIn("shop", password, true) == "" {
		t.Errorf("%v, he could %q meanwhile, and afterwards %q", err, could, m.comesIn("shop", password, true))
	}
	// The same if the agent ends right after the record, and the look goes on: the closed one is out first.
	s.record(func(dbs databases) { dbs.Databases["shop"] = dbs.Databases["shop"].openTo(nil, false) })
	if err := s.look(); err != nil || could != "" || m.fw.LetsIn("198.51.100.7", 3306, "tcp") {
		t.Errorf("closed by the look: %v, he could %q meanwhile", err, could)
	}
	if err := s.openTo("shop", false, "198.51.100.7"); err != nil {
		t.Fatal(err)
	}
	m.fw.Disturb = nil
	want("one less", []string{"198.51.100.7"}, []string{"203.0.113.9"})
	m.fw.Do("deny from 198.51.100.0/24")
	m.fw.Write(t, s.root)
	if trouble := s.trouble("shop"); trouble != api.RemoteUnknown {
		t.Errorf("a rule can keep him out: %q", trouble)
	}
	m.fw.Do("delete deny from 198.51.100.0/24")
	m.fw.Do("delete allow from 198.51.100.7 to any port 3306 proto tcp")
	m.fw.Write(t, s.root)
	if trouble := s.trouble("shop"); trouble != api.RemoteNoRule {
		t.Errorf("without the rule: %q", trouble)
	}
	shown("without the rule", []string{"a.test"}, false, "198.51.100.7/32")
	if err := s.look(); err != nil || s.trouble("shop") != "" { // it looks at ufw itself
		t.Errorf("a minute later: %v, %q", err, s.trouble("shop"))
	}

	// With the database, its addresses go.
	if err := s.openTo("shop", false, "198.51.100.7"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.look(); err != nil {
		t.Error(err)
	}
	want("deleted", nil, []string{"198.51.100.7"})
	if err := checkFirewallRules([]api.FirewallRule{rule(t, "3306", "tcp", "", "")}); err == nil {
		t.Error("the list of the panel can open MariaDB to everybody")
	}
}

// Whatever is asked for in whatever order, and wherever the agent ends: MariaDB runs, but for one place, the sites reach it, and only the
// account of a database that is on comes in, with the rights that were asked for, and only while the firewall is on.
func TestRandomRemoteAccess(t *testing.T) {
	done := map[string]int{}
	randomtest.Each(t, 40, 6, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 177))
		s, m := remoteServer(t)
		s.createDB(t, "a.test", "blog", "blog")
		s.backUp(t)
		m.fw.Do("allow 25/tcp") // of somebody else
		m.fw.Write(t, s.root)
		names := []string{"shop", "blog"}
		there := map[string]bool{"shop": true, "blog": true}
		passwords := map[string]string{}
		// The agent ends before the program that it starts next, or the file that it writes next.
		var left atomic.Int64 // a restore runs several programs at once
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
			what := []string{"on", "on", "on", "off", "password", "delete", "restore", "firewall", "port", "restart", "hand", "look"}[random.IntN(12)]
			readOnly, from := random.IntN(3) == 0, []string{"198.51.100.0/24", "203.0.113.9", "2001:db8::/64"}[random.IntN(3):]
			_, before := s.remoteOfNow(name)
			m.sinceReset = 0 // some time has passed
			do := func() error {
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
				case "restore":
					return s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true}, quiet)
				case "firewall":
					m.turn(map[string]string{"active": "inactive", "inactive": "active"}[m.firewall])
				case "port":
					m.taken = !m.taken && m.bound != "*"
				case "restart":
					m.start()
				case "hand":
					if account := m.accounts[name+"-remote"]; account != nil {
						account.locked, account.rights = !account.locked, map[string]string{"`blog`.*": "ALL PRIVILEGES", "`shop`.*": "SELECT"}
					}
				}
				return s.look()
			}
			if left.Store(0); what == "restore" { // several processes at once, none of which ends the agent
				m.cut = random.IntN(120) - 60
			} else if random.IntN(6) == 0 { // MariaDB gives no answer
				m.cut = 1 + random.IntN(25)
			} else if random.IntN(3) == 0 && what != "firewall" && what != "port" && what != "restart" && what != "hand" {
				left.Store(int64(1 + random.IntN(50)))
			}
			disturbed := m.cut > 0
			if busy := random.IntN(12); busy < 3 { // ufw fails once
				disturbed = true
				m.fw.Disturb = func([]string) error {
					if busy--; busy == -1 {
						return errors.New("busy")
					}
					return nil
				}
			}
			var err error
			ended, finished := true, make(chan struct{})
			go func() {
				defer close(finished)
				err = do()
				ended = false
			}()
			<-finished
			left.Store(0)
			m.cut, m.fw.Disturb = 0, nil
			at := fmt.Sprintf("seed %d, step %d, %s %s, ended %t: %v", seed, step, what, name, ended, err)
			dbs, loadErr := s.loadDatabases()
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			nobodyLeft := func(when string) {
				for _, from := range m.visitors["admin"] {
					if m.firewall == "active" && !ident.Covers(dbs.networks(), netip.PrefixFrom(netip.MustParseAddr(from), netip.MustParseAddr(from).BitLen())) {
						t.Fatalf("%s: %s somebody is still connected with an account of the owner from %s", at, when, from)
					}
				}
				for _, name := range names {
					for _, from := range m.visitors[name+"-remote"] {
						if db := dbs.Databases[name]; !db.Remote.on() || m.firewall != "active" || !ident.Covers(dbs.networks(), netip.PrefixFrom(netip.MustParseAddr(from), netip.MustParseAddr(from).BitLen())) {
							t.Fatalf("%s: %s somebody is still connected to %s from %s: %+v", at, when, name, from, db.Remote)
						}
					}
				}
			}
			// The one way in which MariaDB can stay down: another program has the port, and the agent has ended before it has started MariaDB
			// again after a restart that did not work, or before that restart, and somebody else has restarted it. The owner reads that it does
			// not run.
			if m.bound == "" && m.taken && (ended || dbs.open()) {
				m.taken = false
				m.start()
				done["down until somebody starts it"]++
			}
			if ended { // the next agent writes the files that differ
				if err := s.renewMariaDB(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			// An operation that has succeeded leaves nothing to the look: somebody else can have the lock for half an hour. Only a deletion
			// succeeds as well if ufw or MariaDB has failed while the port was being closed.
			if err == nil && !ended && (slices.Contains([]string{"on", "off", "password"}, what) || what == "delete" && !disturbed) {
				nobodyLeft("at once")
			}
			for range 2 { // and a minute later
				if err := errors.Join(s.finishRestores(t.Context()), s.look()); err != nil {
					t.Fatalf("%s: afterwards: %v", at, err)
				}
			}
			if dbs, loadErr = s.loadDatabases(); loadErr != nil {
				t.Fatal(loadErr)
			}
			if there[name] = there[name] || what == "restore"; what == "restore" && err == nil && !ended {
				there["shop"], there["blog"] = true, true
			}
			nobodyLeft("later") // before a new password throws out everybody
			for _, name := range names {
				if _, ok := dbs.Databases[name]; !ok {
					if there[name] = false; m.accounts[name+"-remote"] != nil {
						t.Fatalf("%s: the account of %s is left", at, name)
					}
				}
				r := dbs.Databases[name].Remote
				if r == nil {
					continue
				}
				if (ended || err != nil) && what != "look" || passwords[name] == "" { // nobody knows which password counts
					if password, err := s.remotePassword(name); err != nil {
						t.Fatalf("%s: a new password for %s: %v", at, name, err)
					} else {
						passwords[name] = password
					}
				}
				want := ""
				if r.on() && m.firewall == "active" {
					want = name + ": " + map[bool]string{true: "reads", false: "changes"}[r.ReadOnly]
				}
				if got := m.comesIn(name, passwords[name], true); got != want || m.comesIn(name, passwords[name], false) != "" {
					t.Fatalf("%s: whoever has the password of %s: %q, want %q: %+v", at, name, got, want, r)
				}
				m.visit(name, passwords[name], "203.0.113.9", "198.51.100.7", "2001:db8::7", "192.0.2.1")
			}
			if _, r := s.remoteOfNow(name); err == nil && !ended && (what == "on" && (!r.on() || r.ReadOnly != readOnly || !slices.Equal(r.From, theseNetworks(from...))) || what == "off" && r.on()) {
				t.Fatalf("%s: it is %+v", at, r)
			}
			if out, err := m.run("SELECT 1;\n"); m.bound == "" || err != nil {
				t.Fatalf("%s: the sites do not reach MariaDB: %q, %v", at, out, err)
			}
			if told := strings.Contains(s.read(MariaDBConf), "= *"); told != dbs.open() || what == "on" && err == nil && !ended && m.bound != "*" || m.slipped {
				t.Fatalf("%s: the file listens: %t, open %t, it does at %q, somebody had more rights: %t", at, told, dbs.open(), m.bound, m.slipped)
			}
			for _, from := range []string{"203.0.113.9", "198.51.100.7", "2001:db8::7", "192.0.2.1"} {
				if m.firewall == "active" && m.bound == "*" && m.fw.LetsIn(from, 3306, "tcp") && !slices.Contains(m.visitors["admin"], from) {
					m.visitors["admin"] = append(m.visitors["admin"], from)
				}
				may := slices.ContainsFunc(dbs.networks(), func(network netip.Prefix) bool { return network.Contains(netip.MustParseAddr(from)) })
				if m.fw.On && (m.fw.LetsIn(from, 3306, "tcp") != may || !m.fw.LetsIn(from, 25, "tcp") || !m.fw.LetsIn(from, 22, "tcp")) {
					t.Fatalf("%s: %s is to reach MariaDB: %t, and the firewall has %q", at, from, may, m.fw.Has())
				}
			}
			if err != nil {
				what += ", failed"
			}
			done[what+map[bool]string{true: ", ended"}[ended]]++
		}
	})
	t.Logf("%v", done)
}

// If nobody waits for the answer on a server with too much to do, everybody is thrown out for a minute. And ufw itself is only for changes: it can
// take half a minute there.
func TestTheFirewallHasTimeToAnswer(t *testing.T) {
	s, _ := remoteServer(t)
	s.mustOpen("shop", "203.0.113.9")
	asked := 0
	s.context = func(ctx context.Context, c sysrun.Cmd) {
		if c.Path != firewall.Program && !strings.Contains(c.Path, "tables") {
			return
		}
		if asked++; c.Path == firewall.Program {
			t.Errorf("the look runs ufw %q", c.Args)
		}
		if until, limited := ctx.Deadline(); limited && time.Until(until) < 25*time.Second {
			t.Errorf("%s %q has %v", c.Path, c.Args, time.Until(until))
		}
	}
	if err := s.look(); err != nil || asked == 0 {
		t.Errorf("%v, asked %d times", err, asked)
	}
}
