//go:build vm

package vm

import (
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// powerCut waits until the test has ended, and has the server lose its power in a restore, when everything has changed places
// and the site is about to start.
const powerCut = `#!/bin/bash
sleep 8
simple-panel backup restore --site shop.test --no-safety-backup --snapshot "$1" | while read -r line; do
	case $line in "Starting the site"*) echo b >/proc/sysrq-trigger ;; esac
done
`

// TestPostgresRestoreAndPowerCut finds the site as it was before: its files, MariaDB and PostgreSQL go back together.
func TestPostgresRestoreAndPowerCut(t *testing.T) {
	webServer(t)
	s := pgSite{phpSpec(t, "shop.test", "8.4"), "films"}
	state := func() string {
		return strings.Join(strings.Fields(s.run(t, "SELECT n FROM note")+" "+sql(t, "SELECT n FROM goods.rev")+" "+read(t, "/var/www/shop.test/version")), " ")
	}
	if first, err := os.ReadFile(rebootFile); err == nil {
		for _, path := range []string{rebootFile, ownRebootFile} {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		undoneAt(t, "after the power cut")
		if got := state(); got != "two two two" {
			t.Errorf("the site has %q", got)
		}
		nothingOfARestore(t)
		wantPostgres(t, s.SiteSpec)
		checkHealthy(t, s.SiteSpec)
		if out, err := restoreNow(s.SiteSpec, "--snapshot", string(first)); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := state(); got != "one one one" {
			t.Errorf("restored, the site has %q", got)
		}
		nothingOfARestore(t)
		return
	}
	needBackups(t)
	needMariaDB(t)
	aptGet(t, "update")
	installPostgres(t)
	spec, _ := shop(t, "shop.test", "8.4", "goods")
	put(t, spec, "pgpassword", createPG(t, spec, "films", "films"))
	s.run(t, "CREATE TABLE note AS SELECT 'one' AS n; CREATE TABLE fill AS SELECT repeat(md5(i::text), 20) AS f FROM generate_series(1, 200000) i")
	sql(t, "CREATE TABLE goods.rev (n text); INSERT INTO goods.rev VALUES ('one')")
	if err := backUp(spec); err != nil {
		t.Fatal(err)
	}
	first := siteBackups(t, spec).Snapshots[0].ID
	put(t, spec, "version", "two")
	s.run(t, "UPDATE note SET n = 'two'")
	sql(t, "UPDATE goods.rev SET n = 'two'")
	if got := state(); got != "two two two" {
		t.Fatalf("before it, the site has %q", got)
	}
	if err := sysruntest.WriteProgram("/root/power-cut.sh", []byte(powerCut), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{ownRebootFile: strings.TrimSpace(read(t, "/proc/sys/kernel/random/boot_id")), rebootFile: first} {
		write(t, path, content)
	}
	output(t, "/usr/bin/sync")
	output(t, "/usr/bin/systemd-run", "--unit=power-cut", "/root/power-cut.sh", first)
}
