package api

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on the databases of sites. A database has one user. The agent acts
// only on those that it has created for the site that the request names. It gives
// the name of a database or a user only once on a server, whatever the kind, so only
// a creation has to say one.
const (
	// OpDBCreate takes a DBCreate and returns a DBSecret. It fails with a
	// conflict if the database or the user exists, unless an earlier creation of
	// exactly this was interrupted, and with rpc.CodeNoServer if only the server is missing
	// that OpDBInstall brings. The answer is secret, so this must never go through the job queue.
	OpDBCreate = "db.create"

	// OpDBDrop takes a DBDrop. It deletes the database and its user. Dropping
	// what does not exist succeeds. If the name belongs to a database that was
	// created later than the one meant, it fails with a conflict: that has other
	// data, which nobody has asked to delete.
	OpDBDrop = "db.drop"

	// OpDBResetPassword takes a DBReset and returns a DBSecret. It fails with a conflict
	// if the database or its password is not the one meant any more, so that a request
	// that is repeated changes nothing. Like OpDBCreate it must never go through the job
	// queue.
	OpDBResetPassword = "db.reset_password"

	// OpDBList takes a SiteRef and returns a DBList.
	OpDBList = "db.list"

	// OpDBRemote takes a DBRemote. It fails with a conflict if the database is not the one meant any more, if there is no password
	// yet, or if the firewall is off.
	OpDBRemote = "db.remote"

	// OpDBOutside takes a DBOutsideOf and returns a DBOutside.
	OpDBOutside = "db.outside"

	// OpDBRemotePassword takes a DBReset, whose Passwords are those of the RemoteAccess, and returns a DBSecret: the password for
	// whoever comes from other addresses. The first one is asked for before OpDBRemote opens the database, and opens nothing by
	// itself. Like OpDBResetPassword it must never go through the job queue.
	OpDBRemotePassword = "db.remote_password"
)

// DBSecretTimeout is how long the panel waits for the answer of an operation
// that returns a password, once the agent has begun it. The agent has to be done
// well within that: nobody would have a password that it changed later.
const DBSecretTimeout = 20 * time.Second

// MaxSiteDatabases is how many databases a site can have, of all kinds together. They share the connections of the site,
// so whoever could make any number of them would leave too few for the one that counts. A restore
// brings back more if there were more.
const MaxSiteDatabases = 20

// DatabaseKind is the server that a database is on. The zero value is MariaDB.
type DatabaseKind string

const (
	MariaDB    DatabaseKind = ""
	PostgreSQL DatabaseKind = "postgresql"
)

func (k DatabaseKind) String() string {
	if k == PostgreSQL {
		return "PostgreSQL"
	}
	return "MariaDB"
}

// UnmarshalText refuses a kind that there is not.
func (k *DatabaseKind) UnmarshalText(text []byte) error {
	switch kind := DatabaseKind(text); kind {
	case MariaDB, PostgreSQL:
		*k = kind
		return nil
	}
	return fmt.Errorf("there is no kind of database %q", text)
}

// CheckName refuses a name that a server of this kind keeps for itself, for a database or a user. ident.DBName has
// refused those of MariaDB already.
func (k DatabaseKind) CheckName(name ident.DBName) error {
	if k != PostgreSQL {
		return nil
	}
	switch s := name.String(); {
	case s == "postgres", s == "template0", s == "template1", s == "none", strings.HasPrefix(s, "pg_"):
		return &ident.Invalid{What: "database name", Input: strconv.Quote(s), Reason: &ident.Broken{Rule: "this name is reserved by the database server"}}
	}
	return nil
}

// DBCreate asks for a database and the user that may use it.
type DBCreate struct {
	Site       ident.Domain
	Name, User ident.DBName
	Kind       DatabaseKind `json:",omitempty"`
}

// Check returns what is wrong with it by itself, or nil.
func (r DBCreate) Check() error {
	if err := r.Kind.CheckName(r.Name); err != nil {
		return err
	}
	return r.Kind.CheckName(r.User)
}

// DBReset names one password of one database of a site.
type DBReset struct {
	Site      ident.Domain
	Name      ident.DBName
	ID        string // Database.ID
	Passwords int    // Database.Passwords
}

// DBDrop names one database of a site, and not another one that gets its name later.
type DBDrop struct {
	Site ident.Domain
	Name ident.DBName
	ID   string // Database.ID
}

// DBOutsideOf names the server of a database: each site has a PostgreSQL of its own.
type DBOutsideOf struct {
	Site ident.Domain
	Kind DatabaseKind `json:",omitempty"`
}

// DBOutside is what somebody has to know before a database is opened to other addresses.
type DBOutside struct {
	// Others are accounts that somebody has made on the server and that can sign in from other addresses once MariaDB listens for
	// them, such as "admin@%". In PostgreSQL there are none, because the panel names everybody who gets in.
	Others []string
	// Restart: MariaDB, or the PostgreSQL of the site, has to be restarted before anybody gets in from other addresses.
	Restart bool
}

// MariaDBPort is where MariaDB listens. Who reaches it from outside is only a matter of the databases, and of no other rule of the panel.
const MariaDBPort = "3306"

// PostgreSQLPort is where PostgreSQL listens, for programs on this server.
const PostgreSQLPort = "5432"

// MaxRemoteAddresses is how many addresses and networks a database can be open to. Each is a rule of the firewall.
const MaxRemoteAddresses = 32

// DBRemote says to which addresses a database is open. It has all of it and not what changes.
type DBRemote struct {
	Site ident.Domain
	Name ident.DBName
	ID   string       // Database.ID
	Kind DatabaseKind `json:",omitempty"` // for the queue: only MariaDB is there for all sites. The agent goes by its record

	Off      bool           `json:",omitempty"` // or else only From
	From     []netip.Prefix `json:",omitempty"`
	ReadOnly bool           `json:",omitempty"` // whoever comes in can change nothing
	Restart  bool           `json:",omitempty"` // somebody has confirmed that the server is restarted if it has to be
}

// Check returns what is wrong with it by itself, or nil.
func (r DBRemote) Check() error {
	switch {
	case r.Off != (len(r.From) == 0): // a request that lacks something must do nothing
		return errors.New("it is missing to whom the database is to be open")
	case len(r.From) > MaxRemoteAddresses:
		return fmt.Errorf("a database can be open to at most %d addresses and networks", MaxRemoteAddresses)
	}
	return CheckFirewallNetworks(r.From)
}

// DBSecret is a password that the agent has made up. Nobody stores it.
type DBSecret struct{ Password string }

// DBList is the result of OpDBList.
type DBList struct {
	Databases []Database // sorted by name
	// Silent: MariaDB does not answer, so Size and Missing of its databases and what is said about the certificate are not known.
	Silent bool
	// Certificate is what a program at another address needs to check this server, as PEM, or "" if there is none, because no database of
	// the site is open to any or MariaDB shows another one.
	Certificate string
	// CertificateLater: MariaDB was started without any, so it shows the one of the panel only after its next start.
	CertificateLater bool
	// PostgresSilent: PostgreSQL does not answer, so Size and Missing of its databases are not known. It is only asked if the site has any.
	PostgresSilent bool
	// PostgresCertificate is as Certificate. PostgresPort is where the PostgreSQL of the site
	// listens, for whoever comes from another address and for an application on this server that runs outside of the site.
	PostgresCertificate string
	PostgresPort        int
	// Postgres: the site has a PostgreSQL of its own, also if none of the databases is in it.
	Postgres bool
	// NotInstalled are the kinds whose server does not come before somebody wants the first database of it.
	NotInstalled []DatabaseKind
	// PostgresConnections is how many connections all users of the site together can have to its PostgreSQL. They do not get fewer
	// with another database.
	PostgresConnections int
	// Connections is how many connections each user of the databases of MariaDB can have at once, and
	// NextConnections how many each could have if there was one more of them.
	Connections, NextConnections int
}

// Database is a database of a site.
type Database struct {
	Name, User ident.DBName
	Kind       DatabaseKind `json:",omitempty"`
	// ID tells it from any other one with this name, before or later. It is never empty.
	ID        string
	Passwords int   // how many were asked for so far
	Size      int64 // of data and indexes in bytes, negative if it is not known
	// Missing: its server does not have it any more. The user of a database may drop it, and
	// a new password creates it again, empty.
	Missing bool
	// Unfinished: its creation was interrupted. A new password finishes it.
	Unfinished bool
	// Remote is about the access from other addresses. It is nil if there never was one.
	Remote *RemoteAccess `json:",omitempty"`
}

// RemoteUser is who signs in to a database from other addresses. No database and no user of a site can have a dash in its name, so it
// is never one of those.
func RemoteUser(database string) string { return database + "-remote" }

// RemoteAccess is the access to a database from other addresses.
type RemoteAccess struct {
	From      []netip.Prefix // nobody without any
	ReadOnly  bool
	Passwords int    // how many were asked for so far
	Trouble   string `json:",omitempty"` // why nobody comes in although it is on, or ""
	Reason    string `json:",omitempty"` // for RemoteLocked: what is wrong, or "" if that is not known
}

// Values of RemoteAccess.Trouble.
const (
	RemoteNoFirewall   = "firewall" // it is off, or lets everybody in. As long as that is so, the account is locked
	RemoteNoRule       = "rule"     // it does not let in these addresses, although it is to
	RemoteNotListening = "mariadb"  // it does not listen for others, and only does once somebody has it restarted for that
	RemoteNoIPv6       = "ipv6"     // it has no rules for IPv6, so only addresses of IPv4 come in
	RemoteLocked       = "locked"   // the agent has locked the account, because it is not certain that all is as it should be
	RemoteUnknown      = "unknown"  // it is not certain whether the firewall lets them in
)
