package agent

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// These tests are about what a restore has to keep of the rules for the records of the agent,
// for nginx and for SSH.

func (s *server) recorded(t *testing.T, name string) database {
	t.Helper()
	dbs, err := s.loadDatabases()
	if err != nil {
		t.Fatal(err)
	}
	return dbs.Databases[name]
}

// A deletion or a new password that was asked for before belongs to the database of that time.
func TestARestoredDatabaseIsAnotherOne(t *testing.T) {
	s, _, m := backupServer(t)
	s.backUp(t)
	drop, reset := s.dbDrop(t, "a.test", "shop"), s.dbReset(t, "a.test", "shop")
	if _, err := s.dropDatabase(t.Context(), drop, quiet); err != nil {
		t.Fatal(err)
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Databases: true})
	if id := s.recorded(t, "shop").ID; id == "" || id == firstID || id == drop.ID {
		t.Errorf("the ID is %q, and was %q", id, drop.ID)
	}
	_, err := s.dropDatabase(t.Context(), drop, quiet)
	wantErr(t, err, rpc.CodeConflict)
	_, err = s.resetDatabasePassword(t.Context(), reset, quiet)
	wantErr(t, err, rpc.CodeConflict)
	if m.tables["shop"]["orders"] != "one" {
		t.Errorf("tables %v", m.tables)
	}
}

// The number of the password is recorded before MariaDB gets the one of the backup, as for
// every other new password. A page from before must not replace it.
func TestTheRestoredPasswordIsCounted(t *testing.T) {
	s, _, m := backupServer(t)
	s.backUp(t)
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	page, counts := s.dbReset(t, "a.test", "shop"), []int{}
	m.during = func(statement string) error {
		if strings.HasPrefix(statement, "ALTER USER") {
			counts = append(counts, s.recorded(t, "shop").Passwords)
		}
		return nil
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Files: true})
	if !slices.Equal(counts, []int{page.Passwords + 1}) || s.recorded(t, "shop").ID != page.ID {
		t.Errorf("the count was %d, and %v when the password changed; record %+v", page.Passwords, counts, s.recorded(t, "shop"))
	}
	_, err := s.resetDatabasePassword(t.Context(), page, quiet)
	wantErr(t, err, rpc.CodeConflict)

	// Undoing sets it once more.
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet); err != nil {
		t.Fatal(err)
	}
	page, counts = s.dbReset(t, "a.test", "shop"), nil
	s.fail[restartPHP], s.failOnce = "no", true
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Files: true, WithoutBackup: true}, quiet); err == nil {
		t.Fatal("no error")
	}
	if !slices.Equal(counts, []int{page.Passwords + 1, page.Passwords + 2}) {
		t.Errorf("the count was %d, then %v", page.Passwords, counts)
	}
}

// The user of a database may drop it, for example by mistake. Then the site needs its backups
// more than ever.
func TestADatabaseThatItsUserHasDropped(t *testing.T) {
	drop := func(m *mariaServer) {
		delete(m.tables, "shop")
		delete(m.definitions, "shop")
		delete(m.charsets, "shop")
	}
	s, r, m := backupServer(t)
	s.backUp(t)
	id := s.recorded(t, "shop").ID
	drop(m)
	clock := s.now().Add(time.Hour)
	s.now = func() time.Time { return clock }
	r.now = s.now
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Errorf("backup: %v", err)
	}
	if site := s.backups(t, "a.test").Places[0].Site; site == nil || !strings.Contains(site.Note, "shop") || !strings.Contains(site.Note, "MariaDB does not have") {
		t.Errorf("the page shows %+v", site)
	}
	first := s.backups(t, "a.test").Snapshots
	o := RestoreOptions{Site: domain(t, "a.test"), Snapshot: first[len(first)-1].ID}

	// A failure leaves it as it was.
	before := siteContent(t, s, m)
	m.fail = "CREATE PROCEDURE p"
	if err := s.Restore(t.Context(), o, quiet); err == nil {
		t.Error("no error")
	}
	m.fail = ""
	if after := siteContent(t, s, m); after != before {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}

	s.mustRestore(t, o)
	if m.tables["shop"]["orders"] != "one" || m.charsets["shop"] == "" || m.definitions["shop"]["PROCEDURE p"] == "" || s.recorded(t, "shop").ID != id {
		t.Errorf("tables %v, definitions %v", m.tables, m.definitions)
	}
	drop(m)
	if err := s.delete(phpSite(t, "a.test")); err != nil {
		t.Errorf("deletion: %v", err)
	}
}

// Whoever restores a site wants it to be reached, see startNginx. If nginx cannot start,
// that is known before anything changes.
func TestRestoreNeedsNginx(t *testing.T) {
	s, m, before := changedShop(t)
	s.running[nginxService] = false
	s.fail["systemctl start "+nginxService] = "no"
	s.reset()
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet)
	if err == nil || !strings.Contains(err.Error(), "nginx does not start") {
		t.Errorf("error %v", err)
	}
	if after := siteContent(t, s, m); after != before || slices.ContainsFunc(s.lines(), func(line string) bool {
		return strings.Contains(line, " backup ") || strings.Contains(line, "systemctl stop")
	}) {
		t.Errorf("something was done: %q", s.lines())
	}
	clear(s.fail)
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test")})
	if !s.running[nginxService] {
		t.Error("nginx does not run")
	}
}

// A virtual host names every zone of the main configuration.
func TestRestoreNeedsEveryZone(t *testing.T) {
	s, _, _ := changedShop(t)
	conf := s.read(nginxConf)
	s.write(nginxConf, strings.Replace(conf, "zone=site_visitors:", "zone=another:", 1))
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test")}, quiet)
	wantError(t, err, rpc.CodeConflict, "nginx still has the configuration of an earlier version")
}

// On a new server, sshd may not be fit for sites yet. The site then has no shell, but its keys
// must not be lost: they are nowhere else once the panel has taken the site over.
func TestRestoredKeysWaitForTheSSHServer(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	key := siteKey(t, "laptop", keyOfOla)
	const other = "/etc/ssh/sshd_config.d/00-a.conf"
	s.write(other, "Match User sp_*\n ForceCommand none\n")
	s.readSSH()
	var said []string
	record := &siteRecord{SiteRecord: api.SiteRecord{Spec: spec, SSHKeys: []api.SSHKey{key}}}
	if err := s.recreateLists(t.Context(), record, func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "nobody can log in") || strings.Contains(text, "Add the keys again") {
		t.Errorf("said %q", said)
	}
	if s.shells[spec.User.String()] == sshShell {
		t.Error("the site has a shell")
	}
	if status := s.keysStatus(spec); !slices.Equal(status.Fingerprints, []string{key.Key.Fingerprint()}) || status.Problem == "" {
		t.Errorf("status %+v", status)
	}
	record2, ok, err := s.siteSettings(spec.Domain)
	if err != nil || !ok || len(record2.SSHKeys) != 1 {
		t.Errorf("the panel gets %+v, %v", record2.SSHKeys, err)
	}
	// The agent looks again by itself.
	s.mustRemove(other)
	s.readSSH()
	s.watchSSH(t.Context())
	if s.shells[spec.User.String()] != sshShell {
		t.Errorf("the site has the shell %q", s.shells[spec.User.String()])
	}
}
