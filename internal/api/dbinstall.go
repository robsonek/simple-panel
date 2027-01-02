package api

// OpDBInstall takes a DBInstall. It installs the server for a kind of databases, which then stays. On a server that
// has it already, it puts right what is not as it should be.
const OpDBInstall = "db.install"

// DBInstall says for which kind.
type DBInstall struct {
	Kind DatabaseKind
	// For is the database that somebody wants to create afterwards, or nil. The agent does nothing with it: the page of the job
	// leads back to the form with it, unless its address has that of somebody else who waits for the same job, and the tab of its site says
	// if the installation has failed.
	For *DBCreate `json:",omitempty"`
}

// Source is where the updates of the server of this kind come from, in Update.Source.
func (k DatabaseKind) Source() string {
	if k == PostgreSQL {
		return SourcePostgreSQL
	}
	return SourceMariaDB
}
