//go:build vm

package vm

import (
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The owner may have moved directories to a larger disk and left links. Sites, their three
// sandboxes, backups and restores work then as well, and still hide what they have to hide.
func TestBackupWithMovedDirectories(t *testing.T) {
	move := func(dir string) {
		t.Helper()
		target := "/data/" + strings.ReplaceAll(dir[1:], "/", "-")
		for _, d := range []string{dir, "/data"} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(dir, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"/home", "/root", "/srv", "/var/backups", "/var/log", "/var/lib/mysql", "/var/tmp"} {
		move(dir)
	}
	output(t, "/usr/bin/systemctl", "restart", "mariadb.service", "nginx.service")
	webServer(t)
	needSandbox(t)
	needCron(t)
	needBackups(t)
	outsideNetwork(t)
	key, public := newKey(t, "ola")

	spec, password := shop(t, "shop.test", "8.4", "shop")
	other := phpSpec(t, "other.test", "8.4")
	mustApply(t, other)
	put(t, other, "public/index.php", "<?php echo 'other';")
	put(t, spec, "public/shell.php", shell)
	applyKeys(t, spec, public)
	ola := visitorOf{t, clientIP(2), spec, key}
	if err := os.WriteFile("/home/visible", nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// Under both of their names.
	const look = `for d in /home /root /data/home /data/root; do ls -A $d 2>/dev/null; done; ls /var/www /data/var-www; ls /var/log/simple-panel/sites /data/var-log/simple-panel/sites 2>/dev/null; ` +
		`ls /tmp /var/tmp /data/var-tmp 2>/dev/null; echo x >~/written && cat /var/www/shop.test/written; echo y >/var/tmp/own && cat /var/tmp/own && rm /var/tmp/own; echo end`
	sees := func(what, out string) {
		t.Helper()
		t.Logf("%s:\n%s", what, out)
		if !strings.HasSuffix(out, "x\ny\nend\n") {
			t.Errorf("%s does not work:\n%s", what, out)
		}
		if strings.Contains(out, "other.test") || strings.Contains(out, "visible") {
			t.Errorf("%s shows what belongs to others:\n%s", what, out)
		}
	}
	out, _ := ola.run(look)
	sees("an SSH session", out)
	sees("PHP", php(t, spec, look))
	applyCron(t, spec, cronJobSpec(t, 1, never, look))
	sees("a cron job", string(runNow(t, spec, 1).Output))
	if out := ola.transfer("sftp", append([]string{"-b", "/dev/null"}, append(ola.sshOptions(), ola.address())...)...); strings.Contains(out, "rror") {
		t.Errorf("SFTP: %s", out)
	}
	for _, s := range []api.SiteSpec{spec, other} {
		checkHealthy(t, s)
	}

	t.Logf("backup run:\n%s", mustRun(t, "backup", "run"))
	list := siteBackups(t, spec)
	if len(list.Snapshots) != 1 {
		t.Fatalf("backups: %+v", list)
	}
	changeShop(t, spec, "shop", password)
	if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: api.BackupLocal, Snapshot: list.Snapshots[0].ID, Files: true, Databases: true}); err != nil {
		t.Fatal(err)
	}
	checkNoLeftovers(t)
	checkShop(t, spec, "apple one")
	checkHealthy(t, spec)

	// This one the panel does not want to be a link. It says so, and what is there goes on.
	move(api.WebDir)
	out, _ = ola.run(look)
	sees("an SSH session with a link at /var/www", out)
	output(t, "/usr/bin/systemctl", "restart", fpmUnit(spec)+".service")
	sees("PHP with a link at /var/www", php(t, spec, look))
	sees("a cron job with a link at /var/www", string(runNow(t, spec, 1).Output))
	if state := status(t, spec); len(state.Drift) != 1 || !strings.Contains(state.Drift[0], "/var/www is a link") {
		t.Errorf("with a link at /var/www: %+v", state)
	}
	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err == nil || !strings.Contains(err.Error(), "/var/www is a link") {
		t.Errorf("the setup with a link at /var/www: %v", err)
	}
	if err := os.Remove(api.WebDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("/data/var-www", api.WebDir); err != nil {
		t.Fatal(err)
	}
	mustApply(t, spec)
	checkHealthy(t, spec)
	uid := siteUser(t, spec).Uid
	mustDelete(t, spec)
	if left := remains(t, spec, uid); len(left) > 0 {
		t.Errorf("left of the site: %q", left)
	}
	checkHealthy(t, other)
}
