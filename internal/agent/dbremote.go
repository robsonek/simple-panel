package agent

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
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
// MariaDB takes one account for each connection, and does not look for another if that is locked. The rights for the database it
// looks up again, by the user and the address, and takes any row that fits: also one of an account that is locked, or was taken
// for nobody. So no two accounts that the panel makes for such a user overlap, and all that are for anybody who is let in have the
// same rights, also one that somebody has made on the server: see hosts, going and letting.
//
// A view or a trigger that somebody has made with an account belongs to it, and would fail in the application of the site
// without it. So the account of an address that goes stays, locked, if something belongs to it. If it is in the way of somebody
// who is to come in, the request is refused. To turn the access off always works: that only locks.
//
// What somebody has locked on the server stays so, until somebody confirms here that it is opened.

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
	// Opening are the hosts of the accounts that let somebody in once that is done, and Going those of the accounts that are
	// deleted for it, if nothing belongs to them. They are only there with Unfinished. All others are locked and stay so:
	// somebody may have done that on the server.
	Opening, Going []string `json:",omitempty"`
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
// be read is an error and never means that there is none.
func (a *Agent) remoteAccounts(ctx context.Context, name string) ([]remoteAccount, error) {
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
			" WHERE p.User = "+sqlString(remoteUser(name))+" ORDER BY p.Host")
	if err != nil {
		return nil, err
	}
	var accounts []remoteAccount
	for line := range strings.Lines(out) {
		account, ok := parseRemoteAccount(strings.TrimSpace(line))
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
// compares the address as a text, in its short form, so they are patterns for the whole groups of the network. Each address of
// it fits one of them. Others fit as well in two cases: if the length is no multiple of 16, where the pattern is that of the
// larger network (a /56 has that of its /48), and if two groups or more in a row are zero ("2001::5:%" is for 2001:0:0:5::/64,
// and 2001:0:0:0:0:0:5:6 fits it). They still need the password, and the firewall is exact.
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

// hostPart returns which addresses the host of an account is for, if that is all that it is for.
func hostPart(host string) (part netip.Prefix, ok bool) {
	if part, ok = hostNetwork(host); ok {
		return part, true
	}
	groups, pattern := strings.CutSuffix(host, "%")
	if !pattern {
		address, err := netip.ParseAddr(host)
		return netip.PrefixFrom(address, 128), err == nil && address.Is6() && address.String() == host
	}
	groups, zeros := strings.CutSuffix(groups, "::")
	groups = strings.TrimSuffix(groups, ":")
	length := 16 * (strings.Count(groups, ":") + 1)
	if zeros { // of two groups or more
		length += 16
	}
	address, err := netip.ParseAddr(groups + "::")
	if err != nil || length > 112 {
		return part, false
	}
	part = netip.PrefixFrom(address, length)
	return part, slices.Contains(remoteHosts(part), host)
}

// covers reports whether an account with the host wide is for everybody whom one with host is for. Both are from remoteHosts.
func covers(wide, host string) bool {
	if of, ok := hostNetwork(wide); ok {
		part, ok := hostNetwork(host)
		return ok && of.Bits() <= part.Bits() && of.Contains(part.Addr())
	}
	groups, pattern := strings.CutSuffix(wide, "%")
	return wide == host || pattern && strings.HasPrefix(host, groups)
}

// overlap reports whether there can be an address for which accounts with both hosts are. If that cannot be told, it says so too:
// somebody can have made one for a name, and only the DNS knows its addresses.
func overlap(host, other string) bool {
	if host == "localhost" || other == "localhost" { // which nobody can let in
		return host == other
	}
	of, ok := hostNetwork(host)
	if and, too := hostNetwork(other); ok && too {
		return of.Overlaps(and)
	}
	start, pattern := strings.CutSuffix(host, "%")
	begin, too := strings.CutSuffix(other, "%")
	if strings.Trim(start+begin, "0123456789abcdef:.") != "" {
		return !strings.Contains(start, "/") && !strings.Contains(begin, "/") || !strings.Contains(start+begin, ":")
	}
	return host == other || pattern && strings.HasPrefix(begin, start) || too && strings.HasPrefix(start, begin)
}

// inFront reports whether MariaDB takes an account with this host, and not the one with own, for an address that both are for.
// Exact hosts come first, those with a mask among them, from the end of the alphabet on, and then the longest pattern. Only an
// account that somebody has made on the server overlaps with one of the panel, and only for these it matters.
func inFront(host, own string) bool {
	switch pattern, too := strings.ContainsAny(host, "%_"), strings.HasSuffix(own, "%"); {
	case pattern != too:
		return too
	case pattern:
		return len(host) > len(own)
	}
	return host > own
}

// hosts returns the hosts of the accounts for everybody who is let in, none of which overlap: an address within a network that
// is let in as well has none of its own.
func (r *remoteAccess) hosts() (hosts []string) {
	var all []string
	for _, network := range r.From {
		all = append(all, remoteHosts(network)...)
	}
	for _, host := range all {
		if !slices.Contains(hosts, host) && !slices.ContainsFunc(all, func(wide string) bool { return wide != host && covers(wide, host) }) {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

func (r *remoteAccess) wants(host string) bool { return slices.Contains(r.hosts(), host) }

// tooMuch reports whether an account lets somebody in to whom r does not allow that, or not in this way.
func (r *remoteAccess) tooMuch(account remoteAccount) bool {
	// The rights of one that is locked can count for somebody who comes in by another one.
	return r.ReadOnly && account.Writes && account.overlaps(r.hosts()) || !account.Locked && (!r.wants(account.Host) || !account.SSL || account.Hash != r.Hash)
}

// may reports whether an account has the rights for what whoever comes in is to do, and no others.
func (account remoteAccount) may(readOnly bool) bool {
	return account.Reads && account.Writes != readOnly
}

// works reports whether whoever MariaDB takes an account for comes in, and can do what he is to.
func (account remoteAccount) works(readOnly bool) bool {
	return !account.Locked && account.Reads && (readOnly || account.Writes)
}

// staysOut returns which addresses of a network that is let in do not come in, or cannot do what they are to, by the accounts
// that MariaDB has. This decides for the list and for a request alike. It is only a part of the network if somebody has made and
// locked an account for that on the server.
func (r *remoteAccess) staysOut(network netip.Prefix, accounts []remoteAccount) (out []netip.Prefix) {
	for _, needed := range remoteHosts(network) {
		for _, host := range r.hosts() {
			if !covers(host, needed) {
				continue
			}
			if !slices.ContainsFunc(accounts, func(account remoteAccount) bool { return account.Host == host && account.works(r.ReadOnly) }) {
				return []netip.Prefix{network}
			}
			for _, account := range accounts {
				if account.Host == host || account.works(r.ReadOnly) || !overlap(account.Host, needed) || !inFront(account.Host, host) {
					continue
				}
				switch part, ok := hostPart(account.Host); {
				case ok && !part.Overlaps(network):
				case !ok || part.Bits() <= network.Bits():
					return []netip.Prefix{network}
				case !slices.Contains(out, part):
					out = append(out, part)
				}
			}
		}
	}
	return out
}

// out returns who of r does not come in.
func (r *remoteAccess) out(accounts []remoteAccount) (networks []netip.Prefix) {
	for _, network := range r.From {
		for _, part := range r.staysOut(network, accounts) {
			if !slices.Contains(networks, part) {
				networks = append(networks, part)
			}
		}
	}
	return networks
}

// has reports whether somebody has confirmed that a network comes in.
func (r *remoteAccess) has(network netip.Prefix) bool {
	return slices.ContainsFunc(r.From, func(present netip.Prefix) bool {
		return present.Bits() <= network.Bits() && present.Contains(network.Addr())
	})
}

// comingIn returns the hosts of the accounts that let somebody in, or are to once what is unfinished is done.
func (r *remoteAccess) comingIn(accounts []remoteAccount) (hosts []string) {
	if r.Unfinished {
		return r.Opening
	}
	for _, account := range accounts {
		if r.wants(account.Host) && account.works(r.ReadOnly) {
			hosts = append(hosts, account.Host)
		}
	}
	return hosts
}

// foreign reports whether somebody has made and locked an account on the server that is for nobody whom r lets in.
func (r *remoteAccess) foreign(account remoteAccount) bool {
	return account.Locked && !r.wants(account.Host) && !slices.Contains(r.Going, account.Host)
}

// opening returns the hosts of the accounts that are to be open for next, which comes after r. opens says that somebody has
// confirmed that all of next come in. Otherwise only those do who come in now.
func (r *remoteAccess) opening(next *remoteAccess, opens bool, accounts []remoteAccount) (hosts []string) {
	before := r.comingIn(accounts)
	for _, host := range next.hosts() {
		if opens || slices.ContainsFunc(before, func(wide string) bool {
			return covers(wide, host) && !slices.ContainsFunc(accounts, func(account remoteAccount) bool {
				return r.foreign(account) && covers(account.Host, host) && inFront(account.Host, wide)
			})
		}) {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// going returns the hosts of the accounts that next has no use for. Without a confirmation, one that somebody has made and
// locked on the server to keep an address out is not among them. letsIn is one of these that would no longer do that, or "".
func (r *remoteAccess) going(next *remoteAccess, opens bool, accounts []remoteAccount) (hosts []string, letsIn string) {
	before := r.comingIn(accounts)
	for _, account := range accounts {
		switch {
		case next.wants(account.Host):
		case opens || !r.foreign(account):
			hosts = append(hosts, account.Host)
		case slices.ContainsFunc(next.Opening, func(host string) bool {
			return overlap(account.Host, host) && !inFront(account.Host, host) &&
				slices.ContainsFunc(before, func(wide string) bool { return covers(wide, host) && inFront(account.Host, wide) })
		}):
			letsIn = account.Host
		}
	}
	return hosts, letsIn
}

func (account remoteAccount) overlaps(hosts []string) bool {
	return slices.ContainsFunc(hosts, func(host string) bool { return overlap(account.Host, host) })
}

// withoutRights returns the hosts of the accounts that are open and do not let anybody in for want of rights. Somebody has kept him
// out in this way, so before they get the rights that all have, they are locked, like others that somebody has locked.
func (r *remoteAccess) withoutRights(accounts []remoteAccount) (hosts []string) {
	for _, account := range accounts {
		if r.wants(account.Host) && !account.Locked && !account.works(r.ReadOnly) {
			hosts = append(hosts, account.Host)
		}
	}
	return hosts
}

// remoteAccountsOf writes the accounts of a remoteUser with these hosts for SQL. suffix follows each.
func remoteAccountsOf(name string, hosts []string, suffix string) string {
	var all []string
	for _, host := range hosts {
		all = append(all, quoteName(remoteUser(name))+"@"+quoteName(host)+suffix)
	}
	return strings.Join(all, ", ")
}

// closing returns the statements that lock whoever is not to come in, or not in this way, and those in also, and end all
// connections then.
func (r *remoteAccess) closing(name string, also []string, accounts []remoteAccount, throwOut bool) (statements []string) {
	var lock []string
	for _, account := range accounts {
		if r.tooMuch(account) || !account.Locked && slices.Contains(also, account.Host) {
			lock = append(lock, account.Host)
		}
	}
	if len(lock) > 0 {
		statements = append(statements, "ALTER USER IF EXISTS "+remoteAccountsOf(name, lock, "")+" ACCOUNT LOCK")
	}
	if len(lock) > 0 || throwOut {
		statements = append(statements, "KILL CONNECTION USER "+quoteName(remoteUser(name)))
	}
	return statements
}

// letting returns the statements that let in by the accounts in open, and nobody else, and give the same rights to all accounts that
// are for anybody who is let in. An account is locked until it has everything that it is to have.
func (r *remoteAccess) letting(name string, open []string, each int, accounts []remoteAccount) (statements []string) {
	var create, unlock, rights []string
	for _, host := range open {
		if !slices.ContainsFunc(accounts, func(account remoteAccount) bool { return account.Host == host }) {
			create = append(create, host)
		}
	}
	unlock, rights = slices.Clone(create), slices.Clone(create)
	for _, account := range accounts {
		if slices.Contains(open, account.Host) && (account.Locked || r.tooMuch(account)) {
			unlock = append(unlock, account.Host)
		}
		if !account.may(r.ReadOnly) && account.overlaps(r.hosts()) {
			rights = append(rights, account.Host)
		}
	}
	of := func(hosts []string, suffix string) string { return remoteAccountsOf(name, hosts, suffix) }
	identified, limits := " IDENTIFIED BY PASSWORD "+sqlString(r.Hash), " WITH MAX_USER_CONNECTIONS "+strconv.Itoa(connectionsOf(open, each, accounts))
	if len(create) > 0 {
		statements = append(statements, "CREATE USER IF NOT EXISTS "+of(create, identified)+" REQUIRE SSL"+limits+" ACCOUNT LOCK")
	}
	if len(rights) > 0 {
		on, to := " ON "+grantPattern(name)+".*", of(rights, "")
		reading := "GRANT SELECT, SHOW VIEW" + on + " TO " + to
		if r.ReadOnly {
			// MariaDB refuses to take rights away from an account that has none.
			statements = append(statements, reading, "REVOKE ALL PRIVILEGES"+on+" FROM "+to, reading)
		} else {
			statements = append(statements, "GRANT ALL PRIVILEGES"+on+" TO "+to)
		}
	}
	if len(unlock) > 0 {
		statements = append(statements, "ALTER USER "+of(unlock, identified)+" REQUIRE SSL"+limits+" ACCOUNT UNLOCK")
	}
	return append(statements, limiting(name, open, each, slices.DeleteFunc(slices.Clone(accounts), func(account remoteAccount) bool { return slices.Contains(unlock, account.Host) }))...)
}

// connectionsOf returns how many connections each account that is open can have, or will be. They share those that one user can
// have, because MariaDB counts them for each account.
func connectionsOf(open []string, each int, accounts []remoteAccount) int {
	total := len(open)
	for _, account := range accounts {
		if !account.Locked && !slices.Contains(open, account.Host) {
			total++
		}
	}
	return max(1, each/max(1, total))
}

// limiting returns the statement that gives each account that is open its part of the connections.
func limiting(name string, open []string, each int, accounts []remoteAccount) []string {
	var hosts []string
	most := connectionsOf(open, each, accounts)
	for _, account := range accounts {
		if !account.Locked && account.Most != most {
			hosts = append(hosts, account.Host)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	return []string{"ALTER USER IF EXISTS " + remoteAccountsOf(name, hosts, "") + " WITH MAX_USER_CONNECTIONS " + strconv.Itoa(most)}
}

// right reports whether nothing is to be done.
func (r *remoteAccess) right(name string, open []string, each int, accounts []remoteAccount) bool {
	return len(r.closing(name, nil, accounts, false))+len(r.letting(name, open, each, accounts)) == 0
}

// remoteObject is something in a database that belongs to an account of its remoteUser, and does not work without its rights.
type remoteObject struct{ Host, Kind, Name string }

func (a *Agent) remoteObjects(ctx context.Context, name string) (objects []remoteObject, err error) {
	var all []string
	for _, of := range []struct{ kind, name, table, schema string }{
		{"view", "TABLE_NAME", "VIEWS", "TABLE_SCHEMA"}, {"trigger", "TRIGGER_NAME", "TRIGGERS", "TRIGGER_SCHEMA"},
		{"routine", "ROUTINE_NAME", "ROUTINES", "ROUTINE_SCHEMA"}, {"event", "EVENT_NAME", "EVENTS", "EVENT_SCHEMA"},
	} {
		all = append(all, fmt.Sprintf("SELECT CONCAT_WS(' ', '%s', HEX(DEFINER), HEX(%s)) FROM information_schema.%s WHERE %s = %s", of.kind, of.name, of.table, of.schema, sqlString(name)))
	}
	out, err := a.runSQL(ctx, dbSetLockWait, all...)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, errors.New("MariaDB has said something about the views and routines of a database that the panel cannot read")
		}
		owner, noOwner := hex.DecodeString(fields[1])
		object, noObject := hex.DecodeString(fields[2])
		if noOwner != nil || noObject != nil {
			return nil, errors.Join(noOwner, noObject)
		}
		if host, ok := strings.CutPrefix(string(owner), remoteUser(name)+"@"); ok {
			objects = append(objects, remoteObject{host, fields[0], string(object)})
		}
	}
	return objects, nil
}

// bringRemote brings MariaDB to what the record of a database says, looks whether it is so, and returns the accounts. open are
// the hosts of the accounts that are to let somebody in, and going those of the ones that are deleted, unless something belongs
// to them. throwOut: also ends all connections, as after something that was cut off, which may have locked an account and no more.
func (a *Agent) bringRemote(ctx context.Context, dbs databases, name string, open, going []string, throwOut bool) (accounts []remoteAccount, err error) {
	db := dbs.Databases[name]
	r, each := db.Remote, connectionsEach(dbs.shares(db.Site))
	if accounts, err = a.remoteAccounts(ctx, name); err != nil {
		return nil, err
	}
	run := func(statements []string) error {
		if len(statements) == 0 {
			return nil
		}
		if _, err := a.runSQL(ctx, dbSetLockWait, statements...); err != nil {
			return err
		}
		accounts, err = a.remoteAccounts(ctx, name)
		return err
	}
	if err := run(r.closing(name, r.withoutRights(accounts), accounts, throwOut)); err != nil {
		return nil, err
	}
	// By now they are locked and nobody is connected with them, so nothing new can belong to them.
	needless, err := a.needless(ctx, name, going, accounts)
	if err != nil {
		return nil, err
	}
	if len(needless) > 0 {
		if err := run([]string{"DROP USER IF EXISTS " + remoteAccountsOf(name, needless, "")}); err != nil {
			return nil, err
		}
	}
	if err := run(r.letting(name, open, each, accounts)); err != nil {
		return nil, err
	}
	if !r.right(name, open, each, accounts) {
		return nil, fmt.Errorf("the accounts of %s are not as MariaDB was told", remoteUser(name))
	}
	return accounts, nil
}

// needless returns those of the hosts that have an account to which nothing belongs.
func (a *Agent) needless(ctx context.Context, name string, hosts []string, accounts []remoteAccount) (needless []string, err error) {
	for _, account := range accounts {
		if slices.Contains(hosts, account.Host) {
			needless = append(needless, account.Host)
		}
	}
	if len(needless) == 0 {
		return nil, nil
	}
	objects, err := a.remoteObjects(ctx, name)
	return slices.DeleteFunc(needless, func(host string) bool {
		return slices.ContainsFunc(objects, func(o remoteObject) bool { return o.Host == host })
	}), err
}

// finishRemote does that for what somebody has just asked for, which is in the record as Unfinished.
func (a *Agent) finishRemote(ctx context.Context, dbs databases, name string, throwOut bool) ([]remoteAccount, error) {
	db := dbs.Databases[name]
	accounts, err := a.bringRemote(ctx, dbs, name, db.Remote.Opening, db.Remote.Going, throwOut)
	if err != nil {
		return nil, err
	}
	done := *db.Remote
	done.Unfinished, done.Opening, done.Going = false, nil, nil
	db.Remote = &done
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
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
	before := db.Remote
	if before == nil {
		before = &remoteAccess{}
	}
	if before.Passwords != req.Passwords {
		return none, rpc.Conflict(fmt.Sprintf("a new password for the access to the database %s was asked for since this page was opened, so nothing was changed now; load the page again if you need another one", name))
	}
	accounts, err := a.remoteAccounts(ctx, name)
	if err != nil {
		return none, rpc.Failed("cannot ask MariaDB, so nothing was changed", err)
	}
	if db.Remote == nil && len(accounts) > 0 { // without a record, the panel has made none
		return none, rpc.Conflict(fmt.Sprintf("MariaDB has a user %s already, which the panel has not created, so nothing was changed. Delete it on the server first", remoteUser(name)))
	}
	password, next := newPassword(), *before
	next.Hash, next.Passwords, next.Unfinished = nativeHash(password), next.Passwords+1, true
	next.Opening = before.opening(&next, false, accounts) // Going stays as it is
	db.Remote = &next
	dbs.Databases[name] = db
	if err := a.saveDatabases(dbs); err != nil {
		return none, rpc.Failed("the panel cannot write its record of the databases, so the password was not changed", err)
	}
	if _, err := a.finishRemote(ctx, dbs, name, before.Unfinished); err != nil {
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
	before, next := db.Remote, *db.Remote
	next.From, next.Unfinished = slices.Clone(req.From), true
	note := func() error {
		db.Remote = &next
		dbs.Databases[name] = db
		if err := a.saveDatabases(dbs); err != nil {
			return rpc.Failed("the panel cannot write its record of the databases, so nothing was changed", err)
		}
		return nil
	}
	if req.Off { // this is noted also if MariaDB does not answer, and nobody comes in again once it does
		p("Closing the database " + name + " for other addresses")
		next.Opening, next.Going = nil, nil
		if err := note(); err != nil {
			return none, err
		}
		if _, err := a.finishRemote(ctx, dbs, name, true); err != nil {
			return none, rpc.Failed(fmt.Sprintf("MariaDB did not finish, so somebody may still get in to the database %s from other addresses. "+remoteGoesOn, name), err)
		}
		return none, nil
	}
	if !req.Opens {
		if before.ReadOnly && !req.ReadOnly {
			return none, rpc.Conflict(fmt.Sprintf("this would let whoever comes in change the database %s, which nobody has confirmed, so nothing was changed; load the page again", name))
		}
		for _, network := range req.From {
			if !before.has(network) {
				return none, rpc.Conflict(fmt.Sprintf("this would let in %s to the database %s, which nobody has confirmed, so nothing was changed; load the page again", shortNetwork(network), name))
			}
		}
	}
	accounts, err := a.remoteAccounts(ctx, name)
	if err != nil {
		return none, rpc.Failed("cannot ask MariaDB, so nothing was changed", err)
	}
	next.ReadOnly = req.ReadOnly
	var letsIn string
	next.Opening = before.opening(&next, req.Opens, accounts)
	if next.Going, letsIn = before.going(&next, req.Opens, accounts); letsIn != "" {
		return none, rpc.Conflict(fmt.Sprintf("this would let in %s to the database %s, which somebody has locked on the server and nobody has confirmed, so nothing was changed; load the page again", letsIn, name))
	}
	if err := a.breaksNothing(ctx, name, &next, accounts); err != nil {
		return none, err
	}
	p("Letting in to the database " + name + " only the addresses that were asked for")
	if err := note(); err != nil {
		return none, err
	}
	if accounts, err = a.finishRemote(ctx, dbs, name, before.Unfinished); err != nil {
		return none, rpc.Failed(fmt.Sprintf("MariaDB did not finish, so it is not certain who gets in to the database %s from other addresses. "+remoteGoesOn, name), err)
	}
	return none, keptOut(name, &next, accounts, req.Opens, p)
}

// remoteGoesOn says what becomes of something that was noted and not finished.
const remoteGoesOn = "The panel goes on with it by itself in a few minutes"

// breaksNothing refuses what something in the database would not survive that was made from outside: that its account goes, because
// it is in the way of somebody who comes in, or that whoever comes in only reads.
func (a *Agent) breaksNothing(ctx context.Context, name string, next *remoteAccess, accounts []remoteAccount) error {
	var going, loses []string
	for _, account := range accounts {
		if !account.overlaps(next.hosts()) {
			continue // it goes on as it is
		}
		if slices.Contains(next.Going, account.Host) {
			going = append(going, account.Host)
		}
		if next.ReadOnly && account.Writes {
			loses = append(loses, account.Host)
		}
	}
	if len(going)+len(loses) == 0 {
		return nil
	}
	objects, err := a.remoteObjects(ctx, name)
	if err != nil {
		return rpc.Failed("it cannot be told what in the database was made from outside, so nothing was changed", err)
	}
	of := func(hosts []string) string {
		return objectNames(slices.DeleteFunc(slices.Clone(objects), func(o remoteObject) bool { return !slices.Contains(hosts, o.Host) }))
	}
	const instead = "Delete that or create it again as the user of the application first, or leave the access from other addresses turned off. Nothing was changed"
	if names := of(loses); names != "" {
		return rpc.Conflict(fmt.Sprintf("whoever comes in cannot be made to only read, because something in the database %s that was made from outside needs the other rights: %s. %s", name, names, instead))
	}
	if names := of(going); names != "" {
		return rpc.Conflict(fmt.Sprintf("the account for %s would be replaced by one for other addresses. What was made with it in the database %s would stop working: %s. %s", addressesOf(going, objects), name, names, instead))
	}
	return nil
}

// addressesOf says for which addresses those of the accounts are to which something belongs.
func addressesOf(hosts []string, objects []remoteObject) string {
	var names []string
	for _, host := range hosts {
		if !slices.ContainsFunc(objects, func(o remoteObject) bool { return o.Host == host }) {
			continue
		}
		if part, ok := hostPart(host); ok {
			host = shortNetwork(part)
		}
		names = append(names, host)
	}
	return strings.Join(names, " and ")
}

// objectNames names some of them. Whoever comes in has chosen the names.
func objectNames(objects []remoteObject) string {
	const some = 3
	var names []string
	for _, o := range objects[:min(some, len(objects))] {
		names = append(names, fmt.Sprintf("the %s %q", o.Kind, o.Name))
	}
	if more := len(objects) - some; more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}
	return strings.Join(names, ", ")
}

// keptOut says who of those who are let in does not come in.
func keptOut(name string, r *remoteAccess, accounts []remoteAccount, opens bool, p rpc.Progress) error {
	var out []string
	for _, network := range r.out(accounts) {
		out = append(out, shortNetwork(network))
	}
	switch who := strings.Join(out, ", "); {
	case len(out) == 0:
	case opens:
		return rpc.Conflict(fmt.Sprintf("these do not come in to the database %s, all others do: %s. Something was made from outside in the meantime; ask for it again to see what", name, who))
	default:
		p("Somebody has locked these on the server, so they do not come in to the database " + name + ": " + who)
	}
	return nil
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
	said.Unknown, said.Out = false, r.out(accounts)
	said.Others = slices.ContainsFunc(accounts, r.tooMuch)
	return said
}
