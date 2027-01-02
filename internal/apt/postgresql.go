package apt

// Everything that depends on who the packages of PostgreSQL come from is in this file.

// PostgreSQLMajor is the version that the panel installs and updates, supported until November 2031. The next one
// comes only with a version of the panel that has tried it: its server cannot read the data of this one.
const PostgreSQLMajor = "19"

// PostgreSQL is the repository of the project itself. It has every major version, and hundreds of packages
// besides, of which nothing else ever gets here.
var PostgreSQL = Repo{
	Name:         "postgresql",
	Program:      "PostgreSQL",
	URI:          "https://apt.postgresql.org/pub/repos/apt/",
	Suite:        "trixie-pgdg",
	Components:   []string{"main"},
	KeyURL:       "https://www.postgresql.org/media/keys/ACCC4CF8.asc",
	Fingerprints: []string{"B97B0AFCAA1A47F044F244A07FCC7D46ACCC4CF8"},
	Origin:       "apt.postgresql.org",
	Packages:     PostgreSQLPackages(),
}

// PostgreSQLPackages are the server, which comes first, and what it needs of its own repository. Never the
// package "postgresql", which goes to the next major version by itself. libpq5 is there as well on a server
// whose PHP has the extension pgsql, and comes from here from then on.
func PostgreSQLPackages() []string {
	return []string{"postgresql-" + PostgreSQLMajor, "postgresql-client-" + PostgreSQLMajor, "postgresql-common", "postgresql-client-common", "libpq5"}
}
