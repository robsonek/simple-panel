//go:build vm

package vm

import (
	"fmt"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// Read both local accounts without collecting their authentication strings.
// The two shops use the same name for the account and for its schema.
func shopGrants(t *testing.T, name string) string {
	t.Helper()
	hosts := sql(t, fmt.Sprintf("SELECT Host FROM mysql.global_priv WHERE User='%s' ORDER BY Host", name))
	if hosts != "127.0.0.1\nlocalhost" {
		t.Fatalf("unexpected account hosts for %s: %q", name, hosts)
	}
	scope := sql(t, fmt.Sprintf(`SELECT Host, Db, Grant_priv FROM mysql.db WHERE User='%s' ORDER BY Host, Db`, name))
	if scope != "127.0.0.1\t"+name+"\tN\nlocalhost\t"+name+"\tN" {
		t.Fatalf("unexpected database grants for %s: %q", name, scope)
	}
	const grantee = `SUBSTRING_INDEX(GRANTEE, '@', 1) = QUOTE('%s')`
	if sql(t, fmt.Sprintf("SELECT PRIVILEGE_TYPE FROM information_schema.USER_PRIVILEGES WHERE "+grantee+" AND PRIVILEGE_TYPE <> 'USAGE'", name)) != "" {
		t.Fatalf("%s has global privileges", name)
	}
	grants := sql(t, fmt.Sprintf("SELECT GRANTEE, TABLE_SCHEMA, PRIVILEGE_TYPE FROM information_schema.SCHEMA_PRIVILEGES WHERE "+grantee+" ORDER BY 1, 2, 3", name))
	if grants == "" {
		t.Fatalf("missing schema privileges for %s", name)
	}
	return grants
}

func TestDatabaseGrantsAfterRestore(t *testing.T) {
	webServer(t)
	needBackups(t)
	a, password := shop(t, "a.test", "8.4", "shopa")
	b, other := shop(t, "b.test", "8.4", "shopb")
	grantsA, grantsB := shopGrants(t, "shopa"), shopGrants(t, "shopb")
	mustRun(t, "backup", "run")
	snapshots := siteBackups(t, a).Snapshots
	if len(snapshots) != 1 {
		t.Fatal("expected a single backup")
	}
	changeShop(t, b, "shopb", other)
	checkOther := func() {
		t.Helper()
		if shopGrants(t, "shopb") != grantsB {
			t.Error("grants of the second shop changed")
		}
		checkShop(t, b, "apple,pear two")
	}

	name := parse(t, ident.ParseDBName, "shopa")
	rotated, err := call[api.DBSecret](t, api.OpDBResetPassword, resetOf(t, a, name))
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Password == password || shopGrants(t, "shopa") != grantsA {
		t.Fatal("expected a different password with the same grants")
	}
	checkObjects(t, a, "shopa", rotated.Password)
	checkOther()

	drop := api.DBDrop{Site: a.Domain, Name: name, ID: idOf(t, a, "shopa")}
	if _, err := call[struct{}](t, api.OpDBDrop, drop); err != nil {
		t.Fatal(err)
	}
	if sql(t, "SELECT Host FROM mysql.global_priv WHERE User='shopa'; SELECT Host FROM mysql.db WHERE User='shopa'; SHOW DATABASES LIKE 'shopa'") != "" {
		t.Fatal("accounts, grants or schema remained after dropping the database")
	}
	checkOther()

	snap := snapshots[0]
	if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{
		Site: a.Domain, Place: snap.Place, Snapshot: snap.ID, Files: true, Databases: true,
	}); err != nil {
		t.Fatal(err)
	}
	checkNoLeftovers(t)
	if shopGrants(t, "shopa") != grantsA {
		t.Error("restored database grants differ from the original ones")
	}
	// Restoring the files also restores the password in the application configuration.
	checkObjects(t, a, "shopa", password)
	checkShop(t, a, "apple one")
	checkOther()
}
