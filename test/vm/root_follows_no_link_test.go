//go:build vm

package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// A site can plant a symlink inside the tree and the Redis data that it owns. When root
// later deletes or restores the site, it must remove the site's own tree without following
// those links, so files of root outside the site survive, and a restored link never lets
// the site read what root holds behind it.
func TestRootFollowsNoSiteLinkThroughDeleteOrRestore(t *testing.T) {
	webServer(t)
	needSandbox(t)
	needBackups(t)

	// Canaries of root. If any operation follows a site link, one of these is deleted or changed.
	keepFile := "/root/sp-keep"
	keepDir := "/root/sp-keepdir"
	if err := os.WriteFile(keepFile, []byte("KEEP"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keepDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepDir, "canary"), []byte("CANARY"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(keepFile); os.RemoveAll(keepDir) })
	survives := func(stage string) {
		t.Helper()
		if data, err := os.ReadFile(keepFile); err != nil || string(data) != "KEEP" {
			t.Errorf("%s: %s is gone or changed (%q, %v)", stage, keepFile, data, err)
		}
		if data, err := os.ReadFile(filepath.Join(keepDir, "canary")); err != nil || string(data) != "CANARY" {
			t.Errorf("%s: %s/canary is gone or changed (%q, %v)", stage, keepDir, data, err)
		}
	}

	// plantLinks fills the site's own tree and its Redis data with links that point at root.
	plantLinks := func(spec api.SiteSpec) {
		user := spec.User.String()
		home := "/var/www/" + spec.Domain.String()
		redisData := "/var/lib/simple-panel/redis/" + user + "-main"
		asSite(t, spec, strings.Join([]string{
			"cd " + home,
			"ln -sf " + keepFile + " evil-file",
			"ln -sf " + keepDir + " evil-dir",
			"mkdir -p deep/deeper",
			"ln -sf " + keepDir + " deep/deeper/evil-dir",
			"ln -sf /etc/shadow steal-shadow",
			"ln -sf / steal-root",
			"ln -sf " + keepFile + " " + redisData + "/evil-file",
			"ln -sf " + keepDir + " " + redisData + "/evil-dir",
			"true",
		}, "\n"))
	}

	// A deletion. removeSite runs removeRedis and then rm -rf on the home, after killAll.
	del, _ := shop(t, "del.test", "8.4", "deldb")
	mustSetRedis(t, del, []string{"main 32"})
	plantLinks(del)
	if _, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: del.Domain}); err != nil {
		t.Errorf("delete del.test: %v", err)
	}
	survives("after delete")
	if _, err := os.Lstat("/var/www/del.test"); err == nil {
		t.Errorf("del.test was not deleted, so the delete over the links did not really run")
	}

	// A restore. The current tree (with the planted links) becomes the old one and is
	// removed; the Redis data is emptied and dropped; the dumps are re-imported.
	res, _ := shop(t, "res.test", "8.4", "resdb")
	mustSetRedis(t, res, []string{"main 32"})
	wantInRedis(t, "before backup", res, "main", "OK", "SET", "k", "v")
	put(t, res, "public/marker", "restored-clean")
	mustRun(t, "backup", "run")
	snaps := siteBackups(t, res).Snapshots
	if len(snaps) == 0 {
		t.Fatal("no backup of res.test")
	}
	plantLinks(res)
	put(t, res, "public/marker", "dirty-before-restore")
	if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{
		Site: res.Domain, Place: snaps[0].Place, Snapshot: snaps[0].ID, Files: true, Databases: true,
	}); err != nil {
		t.Errorf("restore res.test: %v", err)
	}
	survives("after restore")

	// steal-shadow was planted after the backup, so a files restore leaves it gone. If it
	// became a real file, restic would have inlined /etc/shadow; the read is done with the
	// site's own rights, so a restored link never leads the site to what root holds.
	shadow := "/var/www/res.test/steal-shadow"
	if info, err := os.Lstat(shadow); err == nil && info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("%s is no longer a link (%v): restic may have inlined /etc/shadow", shadow, info.Mode())
	}
	if _, err := os.Lstat(shadow); err == nil {
		if read := asSite(t, res, "cat "+shadow+" 2>&1 | head -c 40"); strings.Contains(read, "root:") {
			t.Errorf("the site read /etc/shadow through a restored link: %q", read)
		}
	}
	if data, err := os.ReadFile("/var/www/res.test/public/marker"); err != nil || string(data) != "restored-clean" {
		t.Errorf("res.test was not restored to the clean backup (marker %q, %v), so the restore over the links did not really run", data, err)
	}
	survives("final")
}
