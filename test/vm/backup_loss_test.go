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
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// These tests are about what an owner needs when something is lost. They run the commands of
// docs/backups.md and docs/recovery.md as they stand there.

// docsFiles are these pages. run.sh puts them there.
var docsFiles = []string{"/tmp/backups.md", "/tmp/recovery.md"}

const (
	stateFile  = "/var/lib/simple-panel/backup/state.json"
	localLocks = localRepo + "/locks"
	s3Locks    = s3Root + "/backups/server1/locks"
)

// documented runs a line of one of these pages. replace has pairs of words that stand for
// something there, and what they stand for here.
func documented(t *testing.T, line string, replace ...string) (string, error) {
	t.Helper()
	var docs []byte
	for _, file := range docsFiles {
		page, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, page...)
	}
	if !regexp.MustCompile(`(?m)^ *` + regexp.QuoteMeta(line) + `( +#.*)?$`).Match(docs) {
		t.Fatalf("neither docs/backups.md nor docs/recovery.md has the line %q", line)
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

// pruneAgain makes the next backup of everything prune, although it is not a day later.
func pruneAgain(t *testing.T, place string) {
	t.Helper()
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
}

// killPrune kills a backup of everything with SIGKILL while its restic prunes, as when the
// memory runs out or the power fails, until a lock of that is left.
func killPrune(t *testing.T, place, locks string) {
	t.Helper()
	waitForClock(t)
	for range 20 {
		pruneAgain(t, place)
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
	output(t, "/usr/bin/sed", "-i", "s/^./x/", "/etc/hostname")
	mustRun(t, "backup", "run") // it is the same server under another name
	if left := resticLocks(s3Locks); len(left) > 0 {
		t.Errorf("after another name: locks are left: %q", left)
	}
	killPrune(t, api.BackupRemote, s3Locks)
	machine := output(t, "/usr/bin/cat", "/etc/machine-id")
	if err := os.WriteFile("/etc/machine-id", []byte("0123456789abcdef0123456789abcdef\n"), 0o444); err != nil { // as if this was another server
		t.Fatal(err)
	}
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
	if err := os.WriteFile("/etc/machine-id", []byte(machine), 0o444); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "backup", "run")
	resticS3(t, key, "check")

	// By hand, as in the docs.
	id := siteBackups(t, spec).Snapshots[0].ID[:8]
	mustDocumented(t, "sudo simple-panel backup list --site shop.example.com", "shop.example.com", "shop.test")
	changeShop(t, spec, "shop", password)
	mustDocumented(t, "sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd", "shop.example.com", "shop.test", "0123abcd", id)
	checkShop(t, spec, "apple one")
	mustRun(t, "site", "delete", "shop.test", "--yes")
	mustDocumented(t, "sudo flock /run/simple-panel-backup-local.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel forget --host old.example.com --unsafe-allow-remove-all --prune", "old.example.com", "shop.test")
	if out := mustRun(t, "backup", "list", "--from", "local"); strings.Contains(string(out), "shop.test") {
		t.Errorf("still there:\n%s", out)
	}
	mustDocumented(t, "sudo simple-panel backup restore --site shop.example.com", "shop.example.com", "shop.test") // from the remote place
	checkShop(t, spec, "apple one")

	// Nobody is to get at the site any more, so its backups go in the remote place as well.
	afterRestoreBackup(t)
	mustRun(t, "site", "delete", "shop.test", "--yes", "--without-backup")
	for name, value := range map[string]string{"AWS_ACCESS_KEY_ID": s3AccessKey, "AWS_SECRET_ACCESS_KEY": s3SecretKey, "HOME": "/root"} {
		t.Setenv(name, value)
	}
	mustDocumented(t, "flock /run/simple-panel-backup-remote.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/remote.key restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --host old.example.com --unsafe-allow-remove-all --prune", "https://ENDPOINT/BUCKET/DIRECTORY", "http://"+s3Address+"/backups/server1", "old.example.com", "shop.test")
	if out := mustRun(t, "backup", "list", "--from", "remote"); strings.Contains(string(out), "shop.test") {
		t.Errorf("still in the remote place:\n%s", out)
	}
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
	if err == nil || !strings.Contains(out, "have to stay free for the sites") {
		t.Errorf("on a full disk: %v\n%s", err, out)
	}
	list := siteBackups(t, spec)
	if list.Places[0].Site.Error == "" || list.Places[1].Error != "" || list.Places[1].LastSuccess.IsZero() {
		t.Errorf("places: %+v", list.Places)
	}

	before := free()
	out = mustDocumented(t, "sudo simple-panel backup retention --days 7 --once", "--days 7", "--days 7 --weeks 0 --months 0 --yes")
	if after := free(); after < before+350 || !strings.Contains(out, "That has freed") {
		t.Errorf("%d MB were free, and now %d", before, after)
	}
	if n := strings.Count(restic("snapshots", "--host", "shop.test"), "shop.test  "); n < 7 {
		t.Errorf("%d backups are left", n)
	}
	if out := mustRun(t, "backup", "retention"); !strings.Contains(string(out), "Backups are kept for 14 days, and") {
		t.Errorf("it has changed for how long backups are kept: %s", out)
	}
	mustDocumented(t, "sudo du -xh --max-depth=1 /var/www /var/backups /var/log /var/lib/mysql /var/lib | sort -h | tail -n 20")
	mustDocumented(t, "sudo simple-panel site delete old.example.com --without-backup", "old.example.com", "old.test --yes")
	mustDocumented(t, "sudo simple-panel backup run")
	restic("check")
	checkShop(t, spec, "apple two")
}

// The repository has a disk of its own with 1 GB, of which 256 MB are the reserve. Every third
// file is not needed any more, so a prune has to copy the others, for which there is no room
// all at once.
func TestBackupPruneOnASmallDisk(t *testing.T) {
	webServer(t)
	needBackups(t)
	waitForClock(t)
	output(t, "/usr/bin/fallocate", "-l", "1G", "/srv/small.img")
	output(t, "/usr/sbin/mkfs.ext4", "-q", "-m", "0", "/srv/small.img")
	output(t, "/usr/bin/mount", "-o", "loop", "/srv/small.img", "/mnt")
	output(t, "/usr/bin/cp", "-a", localRepo+"/.", "/mnt/")
	output(t, "/usr/bin/chmod", "700", "/mnt")
	output(t, "/usr/bin/umount", "/mnt")
	output(t, "/usr/bin/mount", "-o", "loop", "/srv/small.img", localRepo)
	t.Cleanup(func() { exec.Command("/usr/bin/umount", localRepo).Run() })

	free := func() uint64 {
		var st syscall.Statfs_t
		if err := syscall.Statfs(localRepo, &st); err != nil {
			t.Error(err)
		}
		return st.Bavail * uint64(st.Bsize) >> 20
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(localRepo, &st); err != nil {
		t.Fatal(err)
	}
	reserve := st.Blocks * uint64(st.Bsize) >> 20 / 4
	// lowest runs something and returns the least space that was free meanwhile.
	lowest := func(run func()) uint64 {
		least, stop, done := free(), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				case <-time.After(2 * time.Millisecond):
					least = min(least, free())
				}
			}
		}()
		run()
		close(stop)
		<-done
		return least
	}

	spec := phpSpec(t, "large.test", "8.4")
	mustApply(t, spec)
	asSite(t, spec, "cd /var/www/large.test && for i in $(seq 100 659); do head -c 1M /dev/urandom >file$i; done")
	mustRun(t, "backup", "run")
	key := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
	restic := func(args ...string) {
		t.Helper()
		cmd := exec.Command("/usr/bin/restic", append([]string{"-r", localRepo, "--no-cache"}, args...)...)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+key)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("restic %q: %v\n%s", args, err, out)
		}
	}
	restic("rewrite", "--forget", "--new-time", time.Now().AddDate(0, 0, -20).Format(time.DateTime), "--host", "large.test")
	asSite(t, spec, "cd /var/www/large.test && for i in $(seq 100 3 659); do rm file$i; done")
	for days := 5; days > 0; days-- {
		mustRun(t, "backup", "run", "--site", "large.test")
		id := siteBackups(t, spec).Snapshots[0].ID
		restic("rewrite", "--forget", "--new-time", time.Now().AddDate(0, 0, -days).Format(time.DateTime), id)
	}
	mustRun(t, "backup", "run", "--site", "large.test")

	before := free()
	var out setupOutput
	least := lowest(func() {
		out = mustRun(t, "backup", "retention", "--days", "3", "--weeks", "0", "--months", "0", "--yes")
	})
	t.Logf("%d MB were free, at least %d MB meanwhile, and now %d MB; the reserve is %d MB\n%s", before, least, free(), reserve, out)
	if least+10 < reserve {
		t.Errorf("only %d MB were free meanwhile, and %d MB have to stay", least, reserve)
	}
	if free() < before+30 {
		t.Error("the second prune has done nothing")
	}
	// The nights do the rest.
	for night := 1; night <= 4; night++ {
		pruneAgain(t, api.BackupLocal)
		least := lowest(func() { mustRun(t, "backup", "run") })
		t.Logf("night %d: at least %d MB meanwhile, and now %d MB", night, least, free())
		if least+10 < reserve {
			t.Errorf("only %d MB were free meanwhile, and %d MB have to stay", least, reserve)
		}
	}
	if free() < before+110 {
		t.Errorf("%d MB are free, %d MB before; 187 MB are not needed any more", free(), before)
	}
	restic("check", "--read-data")
}

// The server is gone, and somebody has its disk.
func TestRecoveryFromTheOldDisk(t *testing.T) {
	if !exists(handoverFile)() {
		freshInstall(t)
		_, public := newKey(t, "admin")
		out := mustRun(t, "setup", "--non-interactive", "--admin-key", public)
		spec, password := shop(t, "shop.test", setupPHP, "shop")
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
	mustRun(t, "setup", "--non-interactive", "--admin-key", public)

	mustDocumented(t, "sudo systemctl stop simple-panel-backup.timer")
	mustDocumented(t, "sudo mv -T /var/backups/simple-panel /var/backups/simple-panel.new")
	// The copy is cut off, and somebody runs it again, and moves the half copy by mistake.
	output(t, "/usr/bin/cp", "-a", "/mnt"+localRepo, localRepo)
	output(t, "/usr/bin/rm", "-r", localRepo+"/data", localRepo+"/config")
	if out, err := documented(t, "sudo mv -T /var/backups/simple-panel /var/backups/simple-panel.new"); err == nil {
		t.Errorf("the second move has replaced the first: %s", out)
	}
	mustDocumented(t, "sudo cp -aT /mnt/var/backups/simple-panel /var/backups/simple-panel")
	mustDocumented(t, "sudo chown -R root:root /var/backups/simple-panel")
	if exists(localRepo + "/simple-panel")() {
		t.Error("the copy is within the first one")
	}
	// Somebody forgets the key.
	if out, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(out, "another recovery key") {
		t.Errorf("without the old key: %v\n%s", err, out)
	}
	// Typed with an editor, and not quite as it was shown.
	if err := os.WriteFile(localKey, []byte(strings.ToLower(strings.ReplaceAll(want.RecoveryKey, "-", " "))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("setup:\n%s", mustRun(t, "setup", "--non-interactive"))
	if got := strings.TrimSpace(output(t, "/usr/bin/cat", localKey)); got != want.RecoveryKey {
		t.Error("the setup has not written the key in its proper form")
	}
	// Or from the disk.
	mustDocumented(t, "sudo cp /mnt/etc/simple-panel/backup/local.key /etc/simple-panel/backup/local.key")
	mustRun(t, "setup", "--non-interactive")
	waitActive(t, backupTimer)
	mustDocumented(t, "sudo simple-panel backup restore --all --from local")
	spec := phpSpec(t, "shop.test", setupPHP)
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
