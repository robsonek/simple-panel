package ident

import (
	"fmt"
	"regexp"
)

// MaxDBName is the length of the longest DBName.
const MaxDBName = 48

var dbNamePattern = regexp.MustCompile(fmt.Sprintf(`^[a-z][a-z0-9_]{0,%d}$`, MaxDBName-1))

// DBName is the name of a MariaDB database or database user. It is safe to use
// as an SQL identifier and never names a system schema or a built-in account.
type DBName struct{ name string }

func ParseDBName(s string) (DBName, error) {
	if !dbNamePattern.MatchString(s) {
		return DBName{}, invalid("database name", s, fmt.Sprintf("use up to %d lower-case letters, digits or _, starting with a letter", MaxDBName))
	}
	switch s {
	case "mysql", "sys", "information_schema", "performance_schema",
		"root", "public", "mariadb", "debian_sys_maint":
		return DBName{}, invalid("database name", s, "this name is reserved by the database server")
	}
	return DBName{s}, nil
}

func (n DBName) String() string { return n.name }

func (n DBName) MarshalJSON() ([]byte, error) { return marshalString("database name", n.name) }

func (n *DBName) UnmarshalJSON(data []byte) error {
	return unmarshalString(n, data, ParseDBName)
}
