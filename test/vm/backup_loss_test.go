//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// These tests are about what an owner needs when something is lost. They run the commands of
// docs/backups.md as they stand there.

const (
	docsFile   = "/tmp/backups.md" // run.sh puts it there
	stateFile  = "/var/lib/simple-panel/backup/state.json"
	localLocks = localRepo + "/locks"
	s3Locks    = s3Root + "/backups/server1/locks"
)

// documented runs a line of docs/backups.md. replace has pairs of words that stand for
// something there, and what they stand for here.
func documented(t *testing.T, line string, replace ...string) (string, error) {
	t.Helper()
	docs, err := os.ReadFile(docsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^ *` + regexp.QuoteMeta(line) + `( +#.*)?$`).Match(docs) {
		t.Fatalf("docs/backups.md does not have the line %q", line)
	}
	cmd := exec.Command("/bin/bash", "-s")
	cmd.Stdin = strings.NewReader(strings.NewReplacer(replace...).Replace(line) + "\n")
	out, err := cmd.CombinedOutput()
	t.Logf("$ %s\n%s", line, out)
	return string(out), err
}

func mustDocumented(t *testing.T, line string, replace ...string) string {
	t.Helper()
	out, err := documented(t, line, replace...)
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return out
}

// waitForClock waits until the clock is synchronized, which takes a moment after the start of
// a VM. Nothing expires before.
func waitForClock(t *testing.T) {
	t.Helper()
	if !becomes(3*time.Minute, func() bool {
		return strings.TrimSpace(output(t, "/usr/bin/timedatectl", "show", "--property=NTPSynchronized", "--value")) == "yes"
	}) {
		t.Fatalf("the clock is not synchronized:\n%s", output(t, "/usr/bin/timedatectl"))
	}
}

// resticLocks returns the complete locks in a repository.
func resticLocks(dir string) (locks []string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(e.Name()) {
			locks = append(locks, filepath.Join(dir, e.Name()))
		}
	}
	return locks
}

// killPrune kills a backup of everything with SIGKILL while its restic prunes, as when the
// memory runs out or the power fails, until a lock of that is left.
func killPrune(t *testing.T, place, locks string) {
	t.Helper()
	waitForClock(t)
	for range 20 {
		// So that a prune is due.
		var state map[string]any
		data, err := os.ReadFile(stateFile)
		if err == nil {
			err = json.Unmarshal(data, &state)
		}
		if err != nil {
			t.Fatal(err)
		}
		delete(state["Places"].(map[string]any)[place].(map[string]any), "Pruned")
		if data, err = json.Marshal(state); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stateFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/usr/bin/simple-panel", "backup", "run")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		for running := true; running; {
			select {
			case <-done:
				running = false
			default:
				if exec.Command("/usr/bin/pgrep", "--full", "/usr/bin/restic .* prune ").Run() == nil && len(resticLocks(locks)) > 0 {
					cmd.Process.Kill()
					<-done
					running = false
				}
			}
		}
		if !becomes(5*time.Second, func() bool { return exec.Command("/usr/bin/pgrep", "--exact", "restic").Run() != nil }) {
			t.Fatal("restic goes on without the backup that has started it")
		}
		if len(resticLocks(locks)) > 0 {
			return
		}
	}
	t.Fatal("no prune was killed in time")
}

func TestBackupAfterAKilledPrune(t *testing.T) {
	webServer(t)
	needBackups(t)
	startS3(t)
	mustRun(t, s3Setup()...)
	spec, password := shop(t, "shop.test", "8.4", "shop")
	mustRun(t, "backup", "run")
	for place, locks := range map[string]string{api.BackupLocal: localLocks, api.BackupRemote: s3Locks} {
		killPrune(t, place, locks)
		key := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
		if place == api.BackupLocal {
			cmd := exec.Command("/usr/bin/restic", "-r", localRepo, "--no-cache", "cat", "config")
			cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+key)
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "locked exclusively") {
				t.Errorf("this is not the lock of a prune: %v\n%s", err, out)
			}
		}
		// Reading needs no lock, so a restore works at once.
		changeShop(t, spec, "shop", password)
		mustRun(t, "backup", "restore", "--site", "shop.test", "--from", place, "--no-safety-backup")
		checkShop(t, spec, "apple one")
		if len(resticLocks(locks)) == 0 {
			t.Error("the lock is gone already")
		}
		t.Logf("%s:\n%s", place, mustRun(t, "backup", "run"))
		if left := resticLocks(locks); len(left) > 0 {
			t.Errorf("%s: locks are left: %q", place, left)
		}
	}
	// The setup, too.
	killPrune(t, api.BackupLocal, localLocks)
	if err := prepareBackups(t.Context()); err != nil {
		t.Errorf("the setup: %v", err)
	}
	mustRun(t, "backup", "run")

	// The lock of another server stays until root says so.
	key := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
	killPrune(t, api.BackupRemote, s3Locks)
	output(t, "/usr/bin/sed", "-i", "s/^./x/", "/etc/hostname") // as if this was another server
	out, err := simplePanel("backup", "run")
	if err == nil || !strings.Contains(out, "is locked by others") || !strings.Contains(out, "sudo simple-panel backup unlock") || !strings.Contains(out, "deleting backups there") {
		t.Errorf("with a lock of another server: %v\n%s", err, out)
	}
	if len(siteBackups(t, spec).Places) != 2 || siteBackups(t, spec).Places[0].Error != "" {
		t.Errorf("the local place: %+v", siteBackups(t, spec).Places[0])
	}
	if out, err := simplePanel("backup", "unlock"); err == nil || !strings.Contains(out, "--force") {
		t.Errorf("unlock at once: %v\n%s", err, out)
	}
	mustRun(t, "backup", "unlock", "--force")
	mustRun(t, "backup", "run")
	resticS3(t, key, "check")

	// By hand, as in the docs.
	id := siteBackups(t, spec).Snapshots[0].ID[:8]
	mustDocumented(t, "sudo simple-panel backup list --site shop.example.com", "shop.example.com", "shop.test")
	changeShop(t, spec, "shop", password)
	mustDocumented(t, "sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd", "shop.example.com", "shop.test", "0123abcd", id)
	checkShop(t, spec, "apple one")
	mustRun(t, "site", "delete", "shop.test")
	mustDocumented(t, "sudo flock /run/simple-panel-backup-local.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel forget --host old.example.com --unsafe-allow-remove-all --prune", "old.example.com", "shop.test")
	if out := mustRun(t, "backup", "list", "--from", "local"); strings.Contains(string(out), "shop.test") {
		t.Errorf("still there:\n%s", out)
	}
	mustDocumented(t, "sudo simple-panel backup restore --site shop.example.com", "shop.example.com", "shop.test") // from the remote place
	checkShop(t, spec, "apple one")
}

// The disk of the server is nearly full, as in the docs: 4 % are left.
func TestBackupOnANearlyFullDisk(t *testing.T) {
	webServer(t)
	needBackups(t)
	startS3(t)
	mustRun(t, s3Setup()...)
	waitForClock(t)
	spec, _ := shop(t, "shop.test", "8.4", "shop")
	unused := phpSpec(t, "old.test", "8.4")
	mustApply(t, unused)
	key := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
	restic := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/restic", append([]string{"-r", localRepo, "--no-cache"}, args...)...)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+key)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("restic %q: %v\n%s", args, err, out)
		}
		return string(out)
	}
	// Two weeks of backups. A large file was there only in the first days.
	asSite(t, spec, "head -c 400M /dev/urandom >/var/www/shop.test/large")
	for days := 14; days > 0; days-- {
		if days == 9 {
			asSite(t, spec, "rm /var/www/shop.test/large")
		}
		restic("backup", "--host", "shop.test", "/var/www/shop.test")
		var snaps []struct {
			ID   string
			Time time.Time
		}
		if err := json.Unmarshal([]byte(restic("snapshots", "--json", "--host", "shop.test", "--latest", "1")), &snaps); err != nil {
			t.Fatal(err)
		}
		newest := snaps[0]
		for _, snap := range snaps {
			if snap.Time.After(newest.Time) {
				newest = snap
			}
		}
		restic("rewrite", "--forget", "--new-time", time.Now().AddDate(0, 0, -days).Format(time.DateTime), newest.ID)
	}
	mustRun(t, "backup", "run")

	free := func() (n int) {
		fmt.Sscan(strings.Fields(output(t, "/usr/bin/df", "--output=avail", "-B1M", "/"))[1], &n)
		return n
	}
	output(t, "/usr/bin/fallocate", "-l", fmt.Sprintf("%dM", free()-700), "/srv/filler")
	t.Logf("%d MB are free", free())
	put(t, spec, "version", "two")
	out, err := simplePanel("backup", "run")
	if err == nil || !strings.Contains(out, "stay free for the sites") {
		t.Errorf("on a full disk: %v\n%s", err, out)
	}
	list := siteBackups(t, spec)
	if list.Places[0].Site.Error == "" || list.Places[1].Error != "" || list.Places[1].LastSuccess.IsZero() {
		t.Errorf("places: %+v", list.Places)
	}

	before := free()
	out = mustDocumented(t, "sudo simple-panel backup retention --days 7")
	if after := free(); after < before+350 || !strings.Contains(out, "That has freed") {
		t.Errorf("%d MB were free, and now %d", before, after)
	}
	if n := strings.Count(restic("snapshots", "--host", "shop.test"), "shop.test  "); n < 7 {
		t.Errorf("%d backups are left", n)
	}
	mustDocumented(t, "sudo du -xh --max-depth=2 /var/www /var/backups /var/log /var/lib | sort -h | tail -n 20")
	mustDocumented(t, "sudo simple-panel site delete old.example.com --without-backup", "old.example.com", "old.test")
	mustDocumented(t, "sudo simple-panel backup run")
	restic("check")
	checkShop(t, spec, "apple two")
}

// The server is gone, and somebody has its disk.
func TestRecoveryFromTheOldDisk(t *testing.T) {
	if !exists(handoverFile)() {
		freshInstall(t)
		_, public := newKey(t, "admin")
		out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
		spec, password := shop(t, "shop.test", "8.4", "shop")
		mustRun(t, "backup", "run")
		checkShop(t, spec, "apple one")
		if err := os.MkdirAll(handoverDir, 0o700); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/tar", "-C", "/", "-cf", handoverDir+"/disk.tar", "var/backups/simple-panel", "etc/simple-panel/backup")
		data, err := json.Marshal(expected{RecoveryKey: out.find(t, `^  Recovery key: +(\S+)\r?$`), Password: password})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(handoverDir+"/expected.json", data, 0o600); err != nil {
			t.Fatal(err)
		}
		if t.Failed() {
			os.RemoveAll(handoverDir)
		}
		return
	}
	output(t, "/usr/bin/tar", "-C", "/mnt", "-xf", handoverFile)
	output(t, "/usr/bin/tar", "-C", "/mnt", "-xf", "/mnt/disk.tar")
	data, err := os.ReadFile("/mnt/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var want expected
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	freshInstall(t)
	_, public := newKey(t, "admin")
	mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)

	mustDocumented(t, "sudo systemctl stop simple-panel-backup.timer")
	mustDocumented(t, "sudo mv /var/backups/simple-panel /var/backups/simple-panel.new")
	mustDocumented(t, "sudo cp -a /mnt/var/backups/simple-panel /var/backups/simple-panel")
	mustDocumented(t, "sudo chown -R root:root /var/backups/simple-panel")
	// Somebody forgets the key.
	if out, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(out, "another recovery key") {
		t.Errorf("without the old key: %v\n%s", err, out)
	}
	// Typed with an editor, and not quite as it was shown.
	if err := os.WriteFile(localKey, []byte(strings.ToLower(strings.ReplaceAll(want.RecoveryKey, "-", " "))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("setup:\n%s", mustRun(t, "setup", "--non-interactive"))
	// Or from the disk.
	mustDocumented(t, "sudo cp /mnt/etc/simple-panel/backup/local.key /etc/simple-panel/backup/local.key")
	mustRun(t, "setup", "--non-interactive")
	waitActive(t, backupTimer)
	mustDocumented(t, "sudo simple-panel backup restore --all --from local")
	spec := phpSpec(t, "shop.test", "8.4")
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", want.Password)
	checkHealthy(t, spec)
	mustDocumented(t, "sudo rm -r /var/backups/simple-panel.new")
	mustRun(t, "backup", "run")
}

// interrupt is Ctrl-C.
func (p *typist) interrupt() {
	p.t.Helper()
	output(p.t, "/usr/bin/pkill", "--signal", "INT", "--full", "^simple-panel backup setup")
	if err := p.cmd.Wait(); err == nil {
		p.t.Error("Ctrl-C was taken for a success")
	}
}
