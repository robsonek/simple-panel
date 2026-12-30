package api

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on the MariaDB databases of sites. A database has one user. The
// agent acts only on those that it has created for the site that the request
// names.
const (
	// OpDBCreate takes a DBCreate and returns a DBSecret. It fails with a
	// conflict if the database or the user exists, unless an earlier creation of
	// exactly this was interrupted. The answer is secret, so this must never go
	// through the job queue.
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

	// OpDBRemote takes a DBRemote. It fails with a conflict if the database is not the one meant any more, if there is no
	// password yet, or if more get in than now and the request does not say that somebody has confirmed it.
	OpDBRemote = "db.remote"

	// OpDBRemotePassword takes a DBReset, whose Passwords are those of the RemoteAccess, and returns a DBSecret: the password for
	// whoever comes in from other addresses. The first one is asked for before OpDBRemote lets somebody in, and opens nothing by
	// itself. Like OpDBResetPassword it never runs twice, and must never go through the job queue.
	OpDBRemotePassword = "db.remote_password"
)

// DBSecretTimeout is how long the panel waits for the answer of an operation
// that returns a password, once the agent has begun it. The agent has to be done
// well within that: nobody would have a password that it changed later.
const DBSecretTimeout = 20 * time.Second

// MaxSiteDatabases is how many databases a site can have. They share the connections of the site,
// so whoever could make any number of them would leave too few for the one that counts. A restore
// brings back more if there were more.
const MaxSiteDatabases = 20

// DBCreate asks for a database and the user that may use it.
type DBCreate struct {
	Site       ident.Domain
	Name, User ident.DBName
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

// MaxRemoteAddresses is how many addresses and networks can reach one database: each is an account and a rule of the firewall,
// and they share the connections that one user can have.
const MaxRemoteAddresses = 32

// DBRemote says from where a database can be reached without SSH, by a user of its own. It has all of it and not what changes.
type DBRemote struct {
	Site ident.Domain
	Name ident.DBName
	ID   string // Database.ID

	Off      bool           `json:",omitempty"` // or else only From
	From     []netip.Prefix `json:",omitempty"`
	ReadOnly bool           `json:",omitempty"` // they can change nothing

	// Opens says that somebody has confirmed that more get in than now, or can do more. Otherwise nothing is changed if that is so.
	Opens bool `json:",omitempty"`
}

// Check returns what is wrong with it by itself, or nil.
func (r DBRemote) Check() error {
	if r.Off != (len(r.From) == 0) { // a request that lacks something must do nothing
		return errors.New("it is missing who can reach the database")
	}
	return CheckRemoteAddresses(r.From)
}

// CheckRemoteAddresses checks the addresses that are to reach a database. Those of the server for itself are refused: all sites
// have them.
func CheckRemoteAddresses(networks []netip.Prefix) error {
	if len(networks) > MaxRemoteAddresses {
		return fmt.Errorf("a database can be open to at most %d addresses and networks", MaxRemoteAddresses)
	}
	for i, network := range networks {
		if err := ident.CheckNetwork(network); err != nil {
			return err
		}
		switch {
		case slices.Contains(networks[:i], network):
			return errors.New("an address is there twice")
		case network.Overlaps(loopback4) || network.Overlaps(loopback6):
			return fmt.Errorf("%s is this server itself, whose programs reach the database without that", network)
		case network.Addr().Is6() && network.Bits() < 48 && network.Bits()%16 != 0: // it would let in all of a much larger one
			return fmt.Errorf("MariaDB cannot tell %s from a larger network. Enter it as several networks with the length 48", network)
		}
	}
	if family := ident.CoveredFamily(networks); family != "" {
		return fmt.Errorf("this is everybody with an %s address, and a database cannot be open to everybody", family)
	}
	return nil
}

// DBSecret is a password that the agent has made up. Nobody stores it.
type DBSecret struct{ Password string }

// DBList is the result of OpDBList.
type DBList struct {
	Databases []Database // sorted by name
	// Silent: MariaDB does not answer, so Size and Missing are not known.
	Silent bool
	// Connections is how many connections each user of these databases can have at once, and
	// NextConnections how many each could have if there was one more database.
	Connections, NextConnections int
}

// Database is a database of a site.
type Database struct {
	Name, User ident.DBName
	// ID tells it from any other one with this name, before or later. It is never empty.
	ID        string
	Passwords int   // how many were asked for so far
	Size      int64 // of data and indexes in bytes, negative if it is not known
	// Missing: MariaDB does not have it any more. The user of a database may drop it, and
	// a new password creates it again, empty.
	Missing bool
	// Unfinished: its creation was interrupted. A new password finishes it.
	Unfinished bool
	// Remote is about who comes in from other addresses. It is nil if nobody ever did.
	Remote *RemoteAccess `json:",omitempty"`
}

// RemoteAccess is who comes in to a database from other addresses.
type RemoteAccess struct {
	From      []netip.Prefix // nobody without any
	ReadOnly  bool
	Passwords int // how many were asked for so far
	// Unfinished: MariaDB may not have all of it yet. The agent goes on with it.
	Unfinished bool
	// Unknown: MariaDB has not said how it is, so Out and Others say nothing.
	Unknown bool
	// Out are those of From that do not come in, or cannot do what they are to, because somebody has changed that on the server.
	Out []netip.Prefix
	// Others: an account that the panel does not know, or that is not as it should be, lets somebody in. The agent locks it.
	Others bool
}
