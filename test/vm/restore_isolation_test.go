//go:build vm

package vm

import (
	"os"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Each response comes from both a file and MariaDB. Restoring one shop must
// leave the other online with its newer data and its own database credentials.
func TestRestoreLeavesTheOtherShopRunning(t *testing.T) {
	webServer(t)
	needBackups(t)
	a, passwordA := shop(t, "a.test", "8.4", "shopa")
	b, passwordB := shop(t, "b.test", "8.4", "shopb")
	for _, spec := range []api.SiteSpec{a, b} {
		if err := os.Chmod("/var/www/"+spec.Domain.String()+"/config.php", 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(t, "backup", "run")
	snapshots := siteBackups(t, a).Snapshots
	if len(snapshots) != 1 || snapshots[0].Place != api.BackupLocal {
		t.Fatal("expected one local backup of a.test")
	}
	changeShop(t, a, "shopa", passwordA)
	put(t, b, "version", "three")
	if out := shopClient(t, b, "shopb", passwordB, "CALL add_fruit('orange');"); out != "" {
		t.Fatal(out)
	}
	const current = "apple,orange three"
	checkShop(t, b, current)
	failures := probe(t, "http://b.test/", current)
	_, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{
		Site: a.Domain, Place: api.BackupLocal, Snapshot: snapshots[0].ID, Files: true, Databases: true,
	})
	if n := failures(); n != 0 {
		t.Errorf("%d requests to b.test failed during the restore of a.test", n)
	}
	if err != nil {
		t.Fatal(err)
	}
	checkShop(t, a, "apple one")
	checkShop(t, b, current)
	for _, spec := range []api.SiteSpec{a, b} {
		cred := siteUser(t, spec)
		checkOwner(t, "/var/www/"+spec.Domain.String()+"/config.php", cred.Uid, cred.Gid, 0o600)
	}
	checkNoLeftovers(t)
}
