//go:build vm

package vm

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Each response comes from both a file and MariaDB. Restoring one shop must
// leave the other online with its newer data and its own database credentials.
func TestRestoreLeavesTheOtherShopRunning(t *testing.T) {
	agent := webServer(t)
	needBackups(t)
	a, passwordA := shop(t, "a.test", "8.4", "shopa")
	b, passwordB := shop(t, "b.test", "8.4", "shopb")
	saved := writePrivateFiles(t, a)
	original := writePrivateFiles(t, b)
	for _, spec := range []api.SiteSpec{a, b} {
		mustSetRedis(t, spec, []string{"main 64"})
		wantInRedis(t, "before backup", spec, "main", "OK", "SET", "queue", "old")
		if err := os.Chmod("/var/www/"+spec.Domain.String()+"/config.php", 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(t, "backup", "run")
	// Verify every stored pack before selecting just one shop to restore.
	checkOwner(t, localKey, 0, 0, 0o600)
	checkOwner(t, localRepo, 0, 0, os.ModeDir|0o700)
	output(t, "/usr/bin/restic", "--repo", localRepo, "--password-file", localKey, "--no-cache", "check", "--read-data")
	snapshots := siteBackups(t, a).Snapshots
	if len(snapshots) != 1 || snapshots[0].Place != api.BackupLocal {
		t.Fatal("expected one local backup of a.test")
	}
	other := siteBackups(t, b).Snapshots
	if len(other) != 1 || other[0].Place != api.BackupLocal || other[0].ID == snapshots[0].ID {
		t.Fatal("expected a separate backup of b.test")
	}
	changed := writePrivateFiles(t, a)
	kept := writePrivateFiles(t, b)
	for _, spec := range []api.SiteSpec{a, b} {
		wantInRedis(t, "after backup", spec, "main", "OK", "SET", "queue", spec.Domain.String())
	}
	changeShop(t, a, "shopa", passwordA)
	put(t, b, "version", "three")
	if out := shopClient(t, b, "shopb", passwordB, "CALL add_fruit('orange');"); out != "" {
		t.Fatal(out)
	}
	const current = "apple,orange three"
	checkShop(t, b, current)
	// A mismatched selection must leave both shops untouched.
	_, refused := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{
		Site: a.Domain, Place: other[0].Place, Snapshot: other[0].ID, Files: true, Databases: true,
	})
	if refused == nil || !strings.Contains(refused.Error(), "there is no backup") {
		t.Fatal("expected the agent to reject the other shop's snapshot")
	}
	changed.check(t, a)
	kept.check(t, b)
	checkShop(t, a, "apple,pear two")
	checkShop(t, b, current)
	for _, spec := range []api.SiteSpec{a, b} {
		wantInRedis(t, "after refusal", spec, "main", spec.Domain.String(), "GET", "queue")
	}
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
	privateFiles{env: saved.env}.check(t, a)
	kept.check(t, b)
	wantInRedis(t, "after restore", a, "main", "0", "DBSIZE")
	wantInRedis(t, "after restore", b, "main", "b.test", "GET", "queue")
	checkNoLeftovers(t)

	// Look for the test secrets in logs and in responses that the panel can display.
	secrets := map[string]string{
		"database A": passwordA, "database B": passwordB,
		"backup key": strings.TrimSpace(string(readOptional(localKey))),
	}
	for name, files := range map[string]privateFiles{"saved": saved, "original": original, "changed": changed, "kept": kept} {
		secrets[name+" environment"] = strings.TrimPrefix(files.env, "SHOP_KEY=")
		secrets[name+" session"] = files.session
		secrets[name+" upload"] = files.upload
	}
	checkRecoveryTraces(t, secrets)
	for _, spec := range []api.SiteSpec{a, b} {
		databases, err := call[json.RawMessage](t, api.OpDBList, api.SiteRef{Domain: spec.Domain})
		if err != nil {
			t.Fatal(err)
		}
		backups, err := call[json.RawMessage](t, api.OpBackupList, api.BackupQuery{Site: &spec.Domain})
		if err != nil {
			t.Fatal(err)
		}
		for label, value := range secrets {
			if strings.Contains(string(databases), value) || strings.Contains(string(backups), value) || strings.Contains(agent.logged(), value) {
				t.Errorf("agent log or list response contains %s", label)
			}
		}
	}
}
