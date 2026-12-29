package api

import (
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
	// ID tells it from any other one with this name, before or later. It is never empty. Those from before there were IDs all
	// have the same, so it says nothing without the name.
	ID        string
	Passwords int   // how many were asked for so far
	Size      int64 // of data and indexes in bytes, negative if it is not known
	// Missing: MariaDB does not have it any more. The user of a database may drop it, and
	// a new password creates it again, empty.
	Missing bool
	// Unfinished: its creation was interrupted. A new password finishes it.
	Unfinished bool
}
