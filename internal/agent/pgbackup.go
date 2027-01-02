package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// A dump of a database in PostgreSQL is made by pg_dump as the superuser of the site's own PostgreSQL, so nothing is left out,
// also what the site keeps from its application with rules for rows. Whatever answers there is from the site: pg_dump runs
// with its rights in a sandbox, and root only writes what comes out of it into a file.

const (
	pgDump = postgresPrograms + "/bin/pg_dump"

	// maxPostgresSettings is how many settings a backup keeps of a database and its user. Nobody has as many.
	maxPostgresSettings = 200
)

// Replaced by tests.
var (
	// postgresBack is how long a backup waits for a PostgreSQL that does not answer, and postgresAgain how often it asks. If its
	// memory was full, it is back after a second.
	postgresBack  = 30 * time.Second
	postgresAgain = time.Second
)

// postgresSetting is what somebody has set for good with ALTER ROLE or ALTER DATABASE, so that each new connection has it.
type postgresSetting struct {
	Of          string // one of the constants below
	Name, Value string
}

const (
	settingOfUser     = "user"     // in every database
	settingOfDatabase = "database" // for everybody
	settingOfBoth     = "both"     // for the user in this database
)

var (
	scramHash           = regexp.MustCompile(`^SCRAM-SHA-256\$[0-9]{1,10}:[A-Za-z0-9+/=]{1,344}\$[A-Za-z0-9+/]{43}=:[A-Za-z0-9+/]{43}=$`)
	postgresSettingName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]{0,62}(\.[A-Za-z_][A-Za-z0-9_$]{0,62})*$`)
)

func (s postgresSetting) isWhole() bool {
	return slices.Contains([]string{settingOfUser, settingOfDatabase, settingOfBoth}, s.Of) && postgresSettingName.MatchString(s.Name) && !strings.Contains(s.Value, "\x00")
}

// isWhole reports whether a record has all that the server of a database needs to make it again, and nothing that it could
// not have said.
func (db *databaseRecord) isWhole() bool {
	if db.Kind == api.PostgreSQL {
		return db.Charset == "" && db.Collation == "" && scramHash.MatchString(db.Hash) && len(db.Settings) <= maxPostgresSettings && // all of them are made alike
			!slices.ContainsFunc(db.Settings, func(s postgresSetting) bool { return !s.isWhole() })
	}
	return charsetName.MatchString(db.Charset) && charsetName.MatchString(db.Collation) && passwordHashSQL.MatchString(db.Hash) && len(db.Settings) == 0
}

// describePostgres is describeDatabase for a database in PostgreSQL. With errDatabaseMissing, only what is about its user is known.
func (a *Agent) describePostgres(ctx context.Context, site ident.Domain, name, user ident.DBName) (databaseRecord, error) {
	db := databaseRecord{Name: name, User: user, Kind: api.PostgreSQL}
	of, err := a.postgresOfSite(site)
	if err != nil {
		return db, err
	}
	out, err := a.postgresSQL(ctx, of, postgresPatience, fmt.Sprintf("SELECT json_build_object("+
		"'Database', EXISTS (SELECT FROM pg_database WHERE datname = %[1]s), 'Hash', (SELECT rolpassword FROM pg_authid WHERE rolname = %[2]s), "+
		"'Settings', (SELECT json_agg(json_build_object('Of', CASE WHEN s.setrole = 0 THEN 'database' WHEN s.setdatabase = 0 THEN 'user' ELSE 'both' END, 'Name', split_part(c, '=', 1), 'Value', substr(c, strpos(c, '=') + 1)))"+
		" FROM pg_db_role_setting s LEFT JOIN pg_database d ON d.oid = s.setdatabase LEFT JOIN pg_roles r ON r.oid = s.setrole, unnest(s.setconfig) c"+
		" WHERE (d.datname = %[1]s OR s.setdatabase = 0 AND r.rolname = %[2]s) AND (r.rolname = %[2]s OR s.setrole = 0 AND d.datname = %[1]s)))", pgString(name.String()), pgString(user.String())))
	if err != nil {
		return db, err
	}
	var said struct {
		Database bool
		Hash     string
		Settings []postgresSetting
	}
	if err := json.Unmarshal([]byte(out), &said); err != nil {
		return db, errors.New("PostgreSQL does not say what it has")
	}
	if db.Hash, db.Settings = said.Hash, said.Settings; !scramHash.MatchString(db.Hash) {
		// As with MariaDB: the user has given himself a password of another kind, or none.
		slog.Warn("the user of a database has no password that a backup can keep", "database", name.String())
		if db.Hash, err = scramVerifier(rand.Text()); err != nil {
			return db, err
		}
		db.strange = true
	}
	if !said.Database {
		return db, errDatabaseMissing
	}
	// Or nobody could restore the backup. PostgreSQL itself takes no other names.
	if i := slices.IndexFunc(db.Settings, func(s postgresSetting) bool { return !s.isWhole() }); i >= 0 {
		return db, fmt.Errorf("somebody has made the setting %q for it or its user, which a backup cannot keep", db.Settings[i].Name)
	}
	if len(db.Settings) > maxPostgresSettings {
		return db, fmt.Errorf("it and its user have %d settings, and a backup keeps %d", len(db.Settings), maxPostgresSettings)
	}
	return db, nil
}

func (a *Agent) postgresOfSite(site ident.Domain) (postgresOf, error) {
	spec, uid, err := a.createdSite(site)
	return postgresOf{spec.User.String(), uid}, err
}

// awaitPostgres waits until the PostgreSQL of a site answers, but no longer than postgresBack.
func (a *Agent) awaitPostgres(ctx context.Context, site ident.Domain) error {
	of, err := a.postgresOfSite(site)
	if err != nil {
		return err
	}
	for began := time.Now(); ; {
		_, err := a.postgresSQL(ctx, of, postgresPatience, "SELECT 1")
		if err == nil || ctx.Err() != nil || time.Since(began) >= postgresBack {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(postgresAgain):
		}
	}
}

// dumpPostgres is dumpDatabase for a database in PostgreSQL. The dump is in the format "custom" of pg_dump, which has no
// commands for a shell, as a script for psql can have.
func (a *Agent) dumpPostgres(ctx context.Context, site ident.Domain, db *databaseRecord, path string, leaves func(total uint64) uint64) error {
	of, err := a.postgresOfSite(site)
	if err != nil {
		return err
	}
	// It reads everything in one transaction, and only ends without an error once it has written all of it.
	dump := besidePostgres(of, slices.Concat([]string{pgDump, "--format=custom", "--compress=0"}, connectionOf(postgresData(of.user), of.uid, "postgres", db.Name.String()))...)
	dump.Env = postgresNotices
	err = a.writeDump(ctx, db, path, leaves, dump, "")
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && strings.Contains(exit.Stderr, "out of shared memory") {
		return errors.New("it has more tables than PostgreSQL can lock at once. Put the line max_locks_per_transaction = 256 into " + postgresOwn + ", and restart PostgreSQL of the site on the page Server")
	}
	return err
}

// postgresNotices is for a program that can be ended while PostgreSQL works or waits for it, for example for a lock that the
// application holds: PostgreSQL then notices that.
var postgresNotices = []string{"PGCONNECT_TIMEOUT=10", "PGOPTIONS=-c client_connection_check_interval=10000"}

// connectionOf are the options of a program that connects to the PostgreSQL of a site over its socket in this directory.
func connectionOf(dir string, uid int, user, database string) []string {
	return []string{"--no-password", "--host=" + dir, fmt.Sprintf("--port=%d", portOf(uid)), "--username=" + user, "--dbname=" + database}
}
