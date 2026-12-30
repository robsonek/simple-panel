package ident

import (
	"fmt"
	"regexp"
	"strings"
)

// MaxDBName is the length of the longest DBName.
const MaxDBName = 48

var dbNamePattern = regexp.MustCompile(fmt.Sprintf(`^[a-z][a-z0-9_]{0,%d}$`, MaxDBName-1))

// DBName is the name of a MariaDB database or database user. It is safe to use
// as an SQL identifier and never names a system schema or a built-in account.
type DBName struct{ name string }

func ParseDBName(s string) (DBName, error) {
	if !dbNamePattern.MatchString(s) {
		return DBName{}, invalid("database name", s, "use up to %d lower-case letters from a to z, digits or _, starting with a letter", MaxDBName)
	}
	switch s {
	case "mysql", "sys", "information_schema", "performance_schema",
		"root", "public", "mariadb", "debian_sys_maint":
		return DBName{}, invalid("database name", s, "this name is reserved by the database server")
	}
	return DBName{s}, nil
}

// maxGrant is how long the name of a database can be in a GRANT, where each _ needs a sign before it.
const maxGrant = 64

// CheckNewDatabase refuses a name with which MariaDB would create a database, but give nobody any rights to it.
func CheckNewDatabase(n DBName) error {
	if len(n.name)+strings.Count(n.name, "_") > maxGrant {
		return invalid("database name", n.name, "it has too many _ for its length, leave some of them out")
	}
	return nil
}

func (n DBName) String() string { return n.name }

func (n DBName) MarshalJSON() ([]byte, error) { return marshalString("database name", n.name) }

func (n *DBName) UnmarshalJSON(data []byte) error {
	return unmarshalString(n, data, ParseDBName)
}
