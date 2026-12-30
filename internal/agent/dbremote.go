package agent

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/bits"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// Somebody can sign in to a database from given addresses, without SSH. He gets a user of his own for that, with one account
// for each address, which demands encryption and can do nothing outside of the database. So the password of the application
// stays where it is, and MariaDB itself turns everybody else away.
//
// The record says who is to come in. Only remoteAccounts says who does, and everything here goes by its answer: if there is
// none, nothing is changed and nothing is claimed.
//
// An address that goes has its account locked and not deleted. A view or a trigger that somebody has made with it belongs to
// that account, and would fail in the application of the site without it. Only one that is in the way of another one is
// deleted, if nothing belongs to it: see inFrontOf.

// remoteSuffix makes the name of the user from that of the database. No database and no user of a site has a dash in its
// name, so it can never be that of another one.
const remoteSuffix = "-remote"

func remoteUser(database string) string { return database + remoteSuffix }

// remoteAccess is the part of the record about that. It stays when the access is turned off: the accounts are there, locked.
type remoteAccess struct {
	From      []netip.Prefix // nobody comes in without any
	ReadOnly  bool
	Hash      string // of the password
	Passwords int    // how many were asked for, see database.Passwords
	// Unfinished: MariaDB may not have all of it. Whoever has confirmed it was told so, and it is finished without him.
	Unfinished bool
}

func (r *remoteAccess) on() bool { return r != nil && len(r.From) > 0 }

// LetIntoDatabases allows OpDBRemote to let somebody in. Until the agent also has MariaDB listen for others and opens the port
// for them, it refuses: an update that does so would let somebody in whom nobody has confirmed for that.
func (a *Agent) LetIntoDatabases() { a.remoteAllowed = true }

var errRemoteNotYet = rpc.Conflict("this version of the panel cannot let anybody in to a database from other addresses yet, so nothing was changed")

// remoteAccount is an account of a remoteUser as MariaDB has it.
type remoteAccount struct {
	Host          string
	Locked, SSL   bool
	Reads, Writes bool // in the database, by the rights for all of it
	Most          int  // connections at once
	Hash          string
}

// remoteAccounts asks MariaDB for all accounts of the remoteUser of a database, whoever has made them. An answer that cannot
// be read, or that is cut off, is an error and never means that there is none.
func (a *Agent) remoteAccounts(ctx context.Context, name string) ([]remoteAccount, error) {
	const last = "that is all"
	property := func(of, without string) string {
		return "COALESCE(JSON_VALUE(p.Priv, '$." + of + "'), '" + without + "')"
	}
	// Whatever does more than read. With the right to pass rights on, nobody gets more than he has.
	const writes = "'Y' IN (d.Insert_priv, d.Update_priv, d.Delete_priv, d.Create_priv, d.Drop_priv, d.References_priv, d.Index_priv, d.Alter_priv, d.Create_tmp_table_priv, " +
		"d.Lock_tables_priv, d.Create_view_priv, d.Create_routine_priv, d.Alter_routine_priv, d.Execute_priv, d.Event_priv, d.Trigger_priv, d.Delete_history_priv)"
	out, err := a.runSQL(ctx, dbSetLockWait,
		"SELECT CONCAT_WS(' ', HEX(p.Host), "+property("account_locked", "0")+", "+property("ssl_type", "0")+", COALESCE(d.Select_priv = 'Y', 0), COALESCE("+writes+", 0), "+
			property("max_user_connections", "0")+", CONCAT('=', "+property("authentication_string", "")+")) FROM mysql.global_priv p"+
			" LEFT JOIN mysql.db d ON d.User = p.User AND d.Host = p.Host AND d.Db = "+sqlString(strings.Trim(grantPattern(name), "`"))+
			" WHERE p.User = "+sqlString(remoteUser(name))+" ORDER BY p.Host",
		"SELECT '"+last+"'")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if lines[len(lines)-1] != last {
		return nil, fmt.Errorf("MariaDB has not said all about the accounts of %s", remoteUser(name))
	}
	var accounts []remoteAccount
	for _, line := range lines[:len(lines)-1] {
		account, ok := parseRemoteAccount(line)
		if !ok { // the line can have a hash
			return nil, fmt.Errorf("MariaDB has said something about the accounts of %s that the panel cannot read", remoteUser(name))
		}
		accounts = append(accounts, account)
	}
	return accounts, nil
}

func parseRemoteAccount(line string) (account remoteAccount, ok bool) {
	fields := strings.Split(line, " ")
	if len(fields) != 7 || !strings.HasPrefix(fields[6], "=") {
		return account, false
	}
	host, err := hex.DecodeString(fields[0])
	ssl, noSSL := strconv.Atoi(fields[2])
	most, noMost := strconv.Atoi(fields[5])
	if err != nil || noSSL != nil || noMost != nil {
		return account, false
	}
	account = remoteAccount{Host: string(host), SSL: ssl > 0, Most: most, Hash: fields[6][1:]}
	for i, flag := range map[int]*bool{1: &account.Locked, 3: &account.Reads, 4: &account.Writes} {
		switch fields[i] {
		case "0":
		case "1":
			*flag = true
		default:
			return account, false
		}
	}
	return account, true
}

// remoteHosts returns the hosts of the accounts for an address or a network. For IPv4 they are exact. For IPv6, MariaDB only
// compares the address as a text, in its short form, so they are patterns for the whole groups of the network: each address of
// it fits one of them, and with a length that is no multiple of 16 or with many zeros others fit as well. The firewall is exact.
func remoteHosts(network netip.Prefix) []string {
	address := network.Addr()
	switch {
	case network.IsSingleIP():
		return []string{address.String()}
	case address.Is4():
		mask := ^uint32(0) << (32 - network.Bits())
		return []string{fmt.Sprintf("%s/%d.%d.%d.%d", address, byte(mask>>24), byte(mask>>16), byte(mask>>8), byte(mask))}
	}
	bytes := address.As16()
	var groups []string
	for i := range network.Bits() / 16 {
		groups = append(groups, strconv.FormatUint(uint64(bytes[2*i])<<8|uint64(bytes[2*i+1]), 16))
	}
	hosts := []string{strings.Join(groups, ":") + ":%"}
	// The short form has "::" in place of two groups or more that are zero.
	for i := 0; i < len(groups); i++ {
		end := i
		for end < len(groups) && groups[end] == "0" {
			end++
		}
		switch before := strings.Join(groups[:i], ":") + "::"; {
		case end == len(groups) && end > i: // and those behind them
			hosts = append(hosts, before+"%")
		case end > i+1:
			hosts = append(hosts, before+strings.Join(groups[end:], ":")+":%")
		}
		i = end
	}
	return hosts
}

// hostNetwork returns which addresses of IPv4 the host of an account is for, if that is all that it is for.
func hostNetwork(host string) (network netip.Prefix, ok bool) {
	base, mask, masked := strings.Cut(host, "/")
	address, err := netip.ParseAddr(base)
	if err != nil || !address.Is4() {
		return network, false
	}
	if !masked {
		return netip.PrefixFrom(address, 32), true
	}
	ones, err := netip.ParseAddr(mask)
	if err != nil || !ones.Is4() {
		return network, false
	}
	bytes := ones.As4()
	length := bits.OnesCount32(binary.BigEndian.Uint32(bytes[:]))
	network = netip.PrefixFrom(address, length)
	return network, remoteHosts(network)[0] == host
}

// withinNetwork reports whether the host of an account is only for addresses of a network, as far as MariaDB tells them apart.
func withinNetwork(host string, network netip.Prefix) bool {
	if of, ok := hostNetwork(host); ok {
		return network.Addr().Is4() && network.Bits() <= of.Bits() && network.Contains(of.Addr())
	}
	return slices.ContainsFunc(remoteHosts(network), func(wanted string) bool {
		groups, pattern := strings.CutSuffix(wanted, "%")
		return host == wanted || pattern && strings.HasPrefix(host, groups)
	})
}

// inFrontOf reports whether MariaDB takes an account with this host for somebody of the network, although it has one for just
// that. It takes one account for each connection, and does not look for another one if that is locked. For IPv6, a narrower
// pattern comes first. For IPv4, all hosts count as exact, and the one that is later in the alphabet comes first.
func inFrontOf(host string, network netip.Prefix) bool {
	of, ok := hostNetwork(host)
	return ok && network.Addr().Is4() && of.Bits() < network.Bits() && of.Contains(network.Addr()) && host > remoteHosts(network)[0]
}

// wants reports whether an account is to let somebody in. One from before that is for a part of a network has to, or MariaDB
// would take it and turn that part away.
func (r *remoteAccess) wants(host string) bool {
	return slices.Contains(r.hosts(), host) || slices.ContainsFunc(r.From, func(network netip.Prefix) bool { return withinNetwork(host, network) })
}

// inTheWay returns the hosts of accounts that keep somebody of r out because MariaDB takes them first.
func (r *remoteAccess) inTheWay(accounts []remoteAccount) (hosts []string) {
	for _, account := range accounts {
		if !r.wants(account.Host) && slices.ContainsFunc(r.From, func(network netip.Prefix) bool { return inFrontOf(account.Host, network) }) {
			hosts = append(hosts, account.Host)
		}
	}
	return hosts
}

func (r *remoteAccess) hosts() (hosts []string) {
	for _, network := range r.From {
		for _, host := range remoteHosts(network) {
			if !slices.Contains(hosts, host) { // two networks can have the same pattern
				hosts = append(hosts, host)
			}
		}
	}
	return hosts
}

// remoteMost is how many connections each account can have if the user can have each: MariaDB counts them by account.
func (r *remoteAccess) most(each int) int { return max(1, each/max(1, len(r.hosts()))) }

// tooMuch reports whether an account lets somebody in to whom r does not allow that, or not in this way.
func (r *remoteAccess) tooMuch(account remoteAccount) bool {
	return !account.Locked && (!r.wants(account.Host) || !account.SSL || account.Hash != r.Hash || r.ReadOnly && account.Writes)
}

// tooLittle reports whether an account that r wants does less than it says.
func (r *remoteAccess) tooLittle(account remoteAccount) bool {
	return account.Locked || !account.Reads || !r.ReadOnly && !account.Writes
}

// comesIn reports whether everybody of a network comes in already, so that it opens nothing to let him in. It goes by what
// MariaDB has: an account that somebody has locked there does not count.
func (r *remoteAccess) comesIn(network netip.Prefix, readOnly bool, accounts []remoteAccount) bool {
	return r != nil && slices.ContainsFunc(r.From, func(present netip.Prefix) bool {
		return present.Bits() <= network.Bits() && present.Contains(network.Addr()) && r.works(present, readOnly, accounts)
	})
}

func (r *remoteAccess) works(network netip.Prefix, readOnly bool, accounts []remoteAccount) bool {
	if slices.ContainsFunc(accounts, func(account remoteAccount) bool {
		return !r.wants(account.Host) && inFrontOf(account.Host, network)
	}) {
		return false
	}
	return !slices.ContainsFunc(remoteHosts(network), func(host string) bool {
		return !slices.ContainsFunc(accounts, func(account remoteAccount) bool {
			return account.Host == host && !account.Locked && account.Reads && (readOnly || account.Writes)
		})
	})
}

// out returns those of r.From who do not come in, or cannot do what they are to.
func (r *remoteAccess) out(accounts []remoteAccount) (networks []netip.Prefix) {
	for _, network := range r.From {
		if !r.works(network, r.ReadOnly, accounts) {
			networks = append(networks, network)
		}
	}
	return networks
}

// planRemote returns the statements that bring the accounts to what r says. Whoever is not to come in is locked first, and
// thrown out. mayOpen: also what lets somebody in who does not come in now. left says that something of this is missing
// without it. An account is locked until it has everything that it is to have.
func planRemote(name string, r *remoteAccess, most int, accounts []remoteAccount, mayOpen, throwOut bool) (statements []string, left bool) {
	var lock, create, mend, limit []string
	for _, account := range accounts {
		tooMuch, tooLittle := r.tooMuch(account), r.tooLittle(account)
		wanted := r.wants(account.Host)
		if tooMuch {
			lock, throwOut = append(lock, account.Host), true
		}
		switch {
		case !wanted:
		case tooLittle && !mayOpen:
			left = true
		case tooMuch || tooLittle:
			mend = append(mend, account.Host)
		case account.Most != most:
			limit = append(limit, account.Host)
		}
	}
	for _, host := range r.hosts() {
		switch missing := !slices.ContainsFunc(accounts, func(account remoteAccount) bool { return account.Host == host }); {
		case missing && mayOpen:
			create, mend = append(create, host), append(mend, host)
		case missing:
			left = true
		}
	}
	of := func(hosts []string, suffix string) string { return remoteAccountsOf(name, hosts, suffix) }
	identified := " IDENTIFIED BY PASSWORD " + sqlString(r.Hash)
	limits := " WITH MAX_USER_CONNECTIONS " + strconv.Itoa(most)
	if len(lock) > 0 {
		statements = append(statements, "ALTER USER IF EXISTS "+of(lock, "")+" ACCOUNT LOCK")
	}
	if throwOut {
		statements = append(statements, "KILL CONNECTION USER "+quoteName(remoteUser(name)))
	}
	if len(create) > 0 {
		statements = append(statements, "CREATE USER IF NOT EXISTS "+of(create, identified)+" REQUIRE SSL"+limits+" ACCOUNT LOCK")
	}
	if len(mend) > 0 {
		on, to := " ON "+grantPattern(name)+".*", of(mend, "")
		reading := "GRANT SELECT, SHOW VIEW" + on + " TO " + to
		if r.ReadOnly {
			// MariaDB refuses to take rights away from an account that has none.
			statements = append(statements, reading, "REVOKE ALL PRIVILEGES"+on+" FROM "+to, reading)
		} else {
			statements = append(statements, "GRANT ALL PRIVILEGES"+on+" TO "+to)
		}
		statements = append(statements, "ALTER USER "+of(mend, identified)+" REQUIRE SSL"+limits+" ACCOUNT UNLOCK")
	}
	if len(limit) > 0 {
		statements = append(statements, "ALTER USER IF EXISTS "+of(limit, "")+limits)
	}
	return statements, left
}

// remoteOwners returns the hosts of the accounts of a remoteUser to which something in the database belongs. It fails without it.
func (a *Agent) remoteOwners(ctx context.Context, name string) (hosts []string, err error) {
	from := func(table, schema string) string {
		return "SELECT HEX(DEFINER) FROM information_schema." + table + " WHERE " + schema + " = " + sqlString(name)
	}
	encoded, err := a.names(ctx, strings.Join([]string{from("VIEWS", "TABLE_SCHEMA"), from("TRIGGERS", "TRIGGER_SCHEMA"), from("ROUTINES", "ROUTINE_SCHEMA"), from("EVENTS", "EVENT_SCHEMA")}, " UNION "))
	for _, owner := range encoded {
		if host, ok := strings.CutPrefix(owner, remoteUser(name)+"@"); ok {
			hosts = append(hosts, host)
		}
	}
	return hosts, err
}

// bringRemote brings MariaDB to what the record of a database says, looks whether it is so, and returns the accounts. throwOut:
// also ends all connections, as after something that was cut off, which may have locked an account and no more.
func (a *Agent) bringRemote(ctx context.Context, dbs databases, name string, mayOpen, throwOut bool) (accounts []remoteAccount, err error) {
	db := dbs.Databases[name]
	most := db.Remote.most(connectionsEach(dbs.shares(db.Site)))
	if accounts, err = a.remoteAccounts(ctx, name); err != nil {
		return nil, err
	}
	statements, _ := planRemote(name, db.Remote, most, accounts, mayOpen, throwOut)
	if len(statements) == 0 && len(db.Remote.inTheWay(accounts)) == 0 {
		return accounts, nil
	}
	if len(statements) > 0 {
		if _, err := a.runSQL(ctx, dbSetLockWait, statements...); err != nil {
			return nil, err
		}
	}
	// By now these are locked and nobody is connected with them, so nothing new can belong to them.
	if inTheWay := db.Remote.inTheWay(accounts); len(inTheWay) > 0 && mayOpen {
		owners, err := a.remoteOwners(ctx, name)
		if err != nil {
			return nil, err
		}
		if inTheWay = slices.DeleteFunc(inTheWay, func(host string) bool { return slices.Contains(owners, host) }); len(inTheWay) > 0 {
			if _, err := a.runSQL(ctx, dbSetLockWait, "DROP USER IF EXISTS "+remoteAccountsOf(name, inTheWay, "")); err != nil {
				return nil, err
			}
		}
	}
	if accounts, err = a.remoteAccounts(ctx, name); err != nil {
		return nil, err
	}
	if statements, _ := planRemote(name, db.Remote, most, accounts, mayOpen, false); len(statements) > 0 {
		return nil, fmt.Errorf("the accounts of %s are not as MariaDB was told", remoteUser(name))
	}
	return accounts, nil
}

// remoteAccountsOf writes the accounts of a remoteUser with these hosts for SQL. suffix follows each.
func remoteAccountsOf(name string, hosts []string, suffix string) string {
	var all []string
	for _, host := range hosts {
		all = append(all, quoteName(remoteUser(name))+"@"+quoteName(host)+suffix)
	}
	return strings.Join(all, ", ")
}

// finishRemote does that for what somebody has just asked for, which is in the record as Unfinished. after says that what was
// asked for before that was not finished either.
func (a *Agent) finishRemote(ctx context.Context, dbs databases, name string, mayOpen, after bool) ([]remoteAccount, error) {
	accounts, err := a.bringRemote(ctx, dbs, name, mayOpen, after)
	if err != nil {
		a.pokeRemote()
		return nil, err
	}
	db := dbs.Databases[name]
	done := *db.Remote
	done.Unfinished = false
	db.Remote = &done
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		a.pokeRemote()
		return nil, err
	}
	a.shareConnections(ctx, dbs, db.Site)
	return accounts, nil
}

// remoteOf returns the database that a request about the access from outside means.
func (a *Agent) remoteOf(dbs databases, site ident.Domain, name ident.DBName, id string) (database, error) {
	switch db, ok := dbs.Databases[name.String()]; {
	case id == "":
		return db, withoutID(name)
	case !ok || db.Site != site:
		return db, noDatabase(site, name)
	case db.ID != id:
		return db, rpc.Conflict(fmt.Sprintf("the database %s was deleted and created again since this was asked for, so nothing was changed; load the page again", name))
	default:
		return db, nil
	}
}

// notOthers refuses to take over accounts that the panel has not made. Without a record it has none.
func (a *Agent) notOthers(ctx context.Context, name string) error {
	accounts, err := a.remoteAccounts(ctx, name)
	if err != nil {
		return rpc.Failed("cannot ask MariaDB, so nothing was changed", err)
	}
	if len(accounts) > 0 {
		return rpc.Conflict(fmt.Sprintf("MariaDB has a user %s already, which the panel has not created, so nothing was changed. Delete it on the server first", remoteUser(name)))
	}
	return nil
}

// resetRemotePassword implements api.OpDBRemotePassword.
func (a *Agent) resetRemotePassword(ctx context.Context, req api.DBReset, p rpc.Progress) (api.DBSecret, error) {
	p("Setting a new password")
	ctx, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	var none api.DBSecret
	if !a.remoteAllowed {
		return none, errRemoteNotYet
	}
	if err := a.checkSite(ctx, req.Site); err != nil {
		return none, err
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	name := req.Name.String()
	db, err := a.remoteOf(dbs, req.Site, req.Name, req.ID)
	if err != nil {
		return none, err
	}
	if !db.Complete {
		return none, rpc.Conflict(fmt.Sprintf("the database %s was not completely created, give it a new password first", name))
	}
	var next remoteAccess
	if db.Remote != nil {
		next = *db.Remote
	} else if err := a.notOthers(ctx, name); err != nil {
		return none, err
	}
	if next.Passwords != req.Passwords {
		return none, rpc.Conflict(fmt.Sprintf("a new password for the access to the database %s was asked for since this page was opened, so nothing was changed now; load the page again if you need another one", name))
	}
	// What was not finished before is finished with it. Otherwise it lets nobody in whom somebody has locked out on the server.
	mayOpen := next.Unfinished
	password := newPassword()
	next.Hash, next.Passwords, next.Unfinished = nativeHash(password), next.Passwords+1, true
	db.Remote = &next
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so the password was not changed", err)
	}
	if _, err := a.finishRemote(ctx, dbs, name, mayOpen, mayOpen); err != nil {
		return none, rpc.Failed("MariaDB did not finish, so the old password may no longer work, ask for a new one again", err)
	}
	return api.DBSecret{Password: password}, nil
}

// setRemote implements api.OpDBRemote.
func (a *Agent) setRemote(ctx context.Context, req api.DBRemote, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := req.Check(); err != nil {
		return none, rpc.Invalid(err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	if !req.Off { // whoever wants to close it can do so in any state
		if !a.remoteAllowed {
			return none, errRemoteNotYet
		}
		if err := a.checkSite(ctx, req.Site); err != nil {
			return none, err
		}
	}
	dbs, err := a.loadDatabases()
	if err != nil {
		return none, err
	}
	name := req.Name.String()
	db, err := a.remoteOf(dbs, req.Site, req.Name, req.ID)
	if err != nil {
		return none, err
	}
	switch {
	case req.Off && db.Remote == nil:
		return none, nil // it never was on
	case !req.Off && !db.Complete:
		return none, rpc.Conflict(fmt.Sprintf("the database %s was not completely created, give it a new password first", name))
	case !req.Off && (db.Remote == nil || db.Remote.Hash == ""):
		return none, rpc.Conflict(fmt.Sprintf("there is no password yet for the access to the database %s from other addresses, ask for one first", name))
	}
	accounts, err := a.remoteAccounts(ctx, name)
	if err != nil {
		return none, rpc.Failed("cannot ask MariaDB, so nothing was changed", err)
	}
	if !req.Opens {
		for _, network := range req.From {
			if !db.Remote.comesIn(network, req.ReadOnly, accounts) {
				return none, rpc.Conflict(fmt.Sprintf("this would let in %s to the database %s, or let it do more than now, which nobody has confirmed, so nothing was changed; load the page again", shortNetwork(network), name))
			}
		}
	}
	before, next := db.Remote.Unfinished, *db.Remote
	next.From, next.ReadOnly, next.Unfinished = slices.Clone(req.From), req.ReadOnly, true
	if req.Off {
		p("Closing the database " + name + " for other addresses")
		next.ReadOnly = db.Remote.ReadOnly
	} else {
		p("Letting in to the database " + name + " only the addresses that were asked for")
	}
	db.Remote = &next
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so nothing was changed", err)
	}
	if accounts, err = a.finishRemote(ctx, dbs, name, true, before); err != nil {
		return none, rpc.Failed(fmt.Sprintf("MariaDB did not finish, so it is not certain who gets in to the database %s from other addresses. The panel goes on with it by itself in a few minutes", name), err)
	}
	if out := next.out(accounts); len(out) > 0 {
		// Only somebody who has a view, a trigger or a routine made with a wider network than now can have that.
		return none, rpc.Conflict(fmt.Sprintf("the others come in to the database %s, but %s does not: MariaDB takes him for %s, whose access has ended, but to which a view, a trigger or a routine of the database still belongs. Create that again as the user of the application, or let in the whole network",
			name, shortNetwork(out[0]), strings.Join(next.inTheWay(accounts), ", ")))
	}
	return none, nil
}

// remoteTimeout is for one database with all of its addresses. The caller may have changeLock.
const remoteTimeout = time.Minute

// shortNetwork writes a single address without its length.
func shortNetwork(network netip.Prefix) string {
	if network.IsSingleIP() {
		return network.Addr().String()
	}
	return network.String()
}

// describeRemote says for the list how the access is, by what MariaDB has.
func (a *Agent) describeRemote(ctx context.Context, name string, r *remoteAccess, silent bool) *api.RemoteAccess {
	if r == nil {
		return nil
	}
	said := &api.RemoteAccess{From: r.From, ReadOnly: r.ReadOnly, Passwords: r.Passwords, Unfinished: r.Unfinished, Unknown: true}
	if silent {
		return said
	}
	accounts, err := a.remoteAccounts(ctx, name)
	if err != nil {
		slog.Warn("cannot tell who comes in to a database from other addresses", "database", name, "error", err)
		return said
	}
	said.Unknown = false
	said.Out = r.out(accounts)
	said.Others = slices.ContainsFunc(accounts, r.tooMuch)
	return said
}
