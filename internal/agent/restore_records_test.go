package agent

import (
	"errors"
	"os"
	"path/filepath"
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
	if id := s.recorded(t, "shop").ID; id == "" || id == drop.ID {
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
	// Everything else is saved, and somebody has to know.
	const missing = "MariaDB does not have the database shop any more"
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("backup: %v", err)
	}
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("backup of everything: %v", err)
	}
	if list := s.backups(t, "a.test"); len(list.Snapshots) != 3 || !strings.Contains(list.Places[0].Site.Error, missing) {
		t.Errorf("the page shows %d backups, %+v", len(list.Snapshots), list.Places[0].Site)
	}
	// The one that has the database does not expire because of those.
	for range 60 {
		clock = clock.AddDate(0, 0, 1)
		s.RunBackups(t.Context(), quiet)
	}
	list := s.backups(t, "a.test").Snapshots
	last := list[len(list)-1]
	if len(list) != 16 || last.Lacking || !list[0].Lacking || !last.Time.Before(clock.AddDate(0, 0, -50)) {
		t.Fatalf("after two months: %+v", list)
	}
	o := RestoreOptions{Site: domain(t, "a.test"), Snapshot: last.ID}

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
	if status := s.keysStatus(spec); !slices.Equal(status.Keys, []api.PresentKey{{ID: key.Key.Fingerprint(), Name: "laptop"}}) || status.Problem == "" {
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

// Root may have added a line that the panel cannot store. That is no reason to go without a
// backup or to leave the site out of the panel.
func TestKeysWrittenByHandDoNotStopABackup(t *testing.T) {
	s := newSSHServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "laptop", keyOfOla))
	path := sshKeysPath(spec.User.String())
	s.write(path, s.read(path)+"no-pty "+keyOfJan+"\n"+keyOfOla+" again\n")
	record, ok, err := s.siteSettings(spec.Domain)
	if err != nil || !ok || len(record.SSHKeys) != 1 || record.SSHKeys[0].Name != "laptop" {
		t.Errorf("%+v, %v, %v", record.SSHKeys, ok, err)
	}
}

// What the page lists must be there.
func TestALostRepositoryIsNotListed(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	delete(r.repos, localAddress)
	if _, err := s.SetUpBackups(t.Context(), quiet); err != nil {
		t.Fatal(err)
	}
	if list := s.backups(t, "a.test"); len(list.Snapshots) > 0 || !list.Places[0].LastSuccess.IsZero() {
		t.Errorf("the page shows %+v", list)
	}
}

// The setup may have ended between the key and the repository. Then nothing was lost.
func TestARepositoryThatWasNeverMadeIsNotLost(t *testing.T) {
	s, r, _ := backupServer(t)
	if err := errors.Join(s.remove(localKeyPath), s.remove(snapshotsPath(api.BackupLocal))); err != nil {
		t.Fatal(err)
	}
	delete(r.repos, localAddress)
	r.fail["init "+localAddress] = "Fatal: no space left on device"
	if _, err := s.SetUpBackups(t.Context(), quiet); err == nil {
		t.Fatal("no error")
	}
	clear(r.fail)
	if made, err := s.SetUpBackups(t.Context(), quiet); err != nil || made.Lost {
		t.Errorf("%+v, %v", made, err)
	}
}

// restic writes the key of a new repository first and its config last, and never goes on with
// one that has a key. The setup may be killed in between.
func TestARepositoryThatIsHalfMade(t *testing.T) {
	s, r, _ := backupServer(t)
	delete(r.repos, localAddress)
	key := s.at(localRepository + "/keys/0123abcd")
	pack := s.at(localRepository + "/data/01/0123abcd")
	for _, path := range []string{key, pack} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("x"), 0o400)); err != nil {
			t.Fatal(err)
		}
	}
	// This one has backups and has lost its config. Without the key they would be worth nothing.
	if _, err := s.SetUpBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "/var/backups/simple-panel/config is missing") {
		t.Errorf("with backups in it: %v", err)
	}
	if _, err := os.Stat(key); err != nil {
		t.Errorf("the key of backups is gone: %v", err)
	}
	if err := os.Remove(pack); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetUpBackups(t.Context(), quiet); err != nil || r.repos[localAddress] == nil {
		t.Errorf("without backups in it: %v", err)
	}
}

// The restic of a setup that was killed goes on for a moment. What it still writes must not get into the repository of the next one.
func TestARepositoryThatAnotherResticStillMakes(t *testing.T) {
	for name, strange := range map[string]string{"a directory of its own": "", "with something of somebody else": "notes.txt"} {
		s, r, _ := backupServer(t)
		delete(r.repos, localAddress)
		other, err := os.OpenRoot(s.at(localRepository)) // as restic has it, whatever this is called by then
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = other.Close() }()
		if err := errors.Join(other.MkdirAll("keys", 0o700), other.WriteFile("keys/0123abcd", []byte("x"), 0o400)); err != nil {
			t.Fatal(err)
		}
		if strange != "" {
			if err := other.WriteFile(strange, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.SetUpBackups(t.Context(), quiet); err != nil || r.repos[localAddress] == nil {
			t.Errorf("%s: %v", name, err)
		}
		_ = other.WriteFile("config", []byte("x"), 0o400) // its directory can be gone
		if there, err := s.exists(localRepository + "/config"); err != nil || there != (strange != "") {
			t.Errorf("%s: the config of the other one is there: %t, %v", name, there, err)
		}
		if strange != "" {
			if there, err := s.exists(localRepository + "/" + strange); err != nil || !there {
				t.Errorf("%s: it is gone, %v", name, err)
			}
		} else if left, err := s.exists(localRepository + ".unfinished"); err != nil || left {
			t.Errorf("%s: something is left, %v", name, err)
		}
		if info, err := os.Stat(s.at(localRepository)); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v", name, info, err)
		}
	}
}

// The panel deletes nothing at another place, so its owner has to.
func TestARemoteRepositoryThatIsHalfMade(t *testing.T) {
	s, r, _ := backupServer(t)
	config := s3Config()
	r.fail["init "+config.Address()] = "Fatal: create key in repository at " + config.Address() + " failed: repository already contains keys"
	_, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, Create: true}, quiet)
	if err == nil || !strings.Contains(err.Error(), "was interrupted") || !strings.Contains(err.Error(), config.Address()) {
		t.Errorf("%v", err)
	}
}

// Somebody repeats "restore --all" right after it was killed. The site that it had begun to
// create is still there, until the agent removes it.
func TestRestoreAllAgainAfterACrash(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	s.before = func(line string) {
		if strings.Contains(line, "fsop extract") {
			panic(cutOff{})
		}
	}
	if !crash(func() { s.RestoreAll(t.Context(), "", quiet) }) {
		t.Fatal("not cut off")
	}
	s.before = nil
	afterCrash(s)
	restored, err := s.RestoreAll(t.Context(), "", quiet)
	if err != nil || len(restored) != 1 || s.read("/var/www/a.test/public/index.html") != "one" {
		t.Errorf("restored %v, %v", restored, err)
	}
}

// The page shows the interval in the file, so that must be the one of the timer.
func TestAScheduleThatSystemdRefuses(t *testing.T) {
	s, _, _ := backupServer(t)
	if _, err := s.scheduleBackups(t.Context(), api.BackupSchedule{Hours: 6}, quiet); err != nil {
		t.Fatal(err)
	}
	for _, refused := range []string{"enable " + backupTimer, "restart " + backupTimer} {
		s.fail[refused] = "Unit is masked."
		if _, err := s.scheduleBackups(t.Context(), api.BackupSchedule{Hours: 1}, quiet); err == nil {
			t.Error("no error")
		}
		clear(s.fail)
		if hours := s.backups(t, "").Hours; hours != 6 {
			t.Errorf("%s: every %d hours", refused, hours)
		}
	}
}

// The state of the previous repository must not be written over that of the new one.
func TestTheRemotePlaceDoesNotChangeDuringABackup(t *testing.T) {
	s, _, _ := backupServer(t)
	release, err := s.usePlaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err == nil || !strings.Contains(err.Error(), "running on this server") {
		t.Errorf("error %v", err)
	}
	release()
	s.remote(t)
}
