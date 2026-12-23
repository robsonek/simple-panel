//go:build vm

package vm

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Unused IDs that differ, so that mixing them up is noticed.
var siteCred = sysrun.Cred{UID: 4001, GID: 4002}

const admGID = 4 // may read most of /var/log

// newSite creates a site directory in /var/www, owned by siteCred.
func newSite(t *testing.T) (sysrun.SiteFS, string) {
	t.Helper()
	if err := os.MkdirAll("/var/www", 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/var/www", "site-*.test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	chown(t, dir)
	s, err := sysrun.NewSiteFS(sysrun.Exec{}, dir, siteCred)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

// chown gives paths to the site user.
func chown(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.Lchown(path, int(siteCred.UID), int(siteCred.GID)); err != nil {
			t.Fatal(err)
		}
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	chown(t, path)
}

func checkOwner(t *testing.T, path string, uid, gid uint32, mode fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Error(err)
		return
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Uid != uid || st.Gid != gid || info.Mode() != mode {
		t.Errorf("%s is %v %d:%d, want %v %d:%d", path, info.Mode(), st.Uid, st.Gid, mode, uid, gid)
	}
}

// setGroups gives this process supplementary groups that a child could inherit.
func setGroups(t *testing.T) {
	t.Helper()
	old, err := syscall.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setgroups([]int{0, admGID}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Setgroups(old) })
}

// shadowState covers the content and the inode, owner and mode of /etc/shadow.
func shadowState(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("/etc/shadow")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat("/etc/shadow")
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%x %d %d:%d %v", sha256.Sum256(data), st.Ino, st.Uid, st.Gid, info.Mode())
}

func TestSiteFSCannotEscape(t *testing.T) {
	s, dir := newSite(t)
	setGroups(t)
	before := shadowState(t)

	// The site user may do anything in here, so permissions do not explain it
	// if the child stays out.
	outside, err := os.MkdirTemp("/srv", "outside-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outside) })
	readable := filepath.Join(outside, "f")
	if err := os.WriteFile(readable, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	chown(t, outside, readable)

	symlink(t, "/etc/shadow", filepath.Join(dir, "x"))
	symlink(t, "/etc", filepath.Join(dir, "etc"))
	symlink(t, readable, filepath.Join(dir, "o"))
	symlink(t, outside, filepath.Join(dir, "odir"))

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Without this, a SiteFS that always fails would pass the test.
	if err := s.WriteFile(ctx, "ok", []byte("fine"), 0o640); err != nil {
		t.Fatal(err)
	}
	if data, err := s.ReadTail(ctx, "ok", 100); err != nil || string(data) != "fine" {
		t.Fatalf("ReadTail = %q, %v", data, err)
	}

	for _, rel := range []string{"x", "etc/shadow", "o", "odir/f", "../../../etc/shadow", "/etc/shadow"} {
		if data, err := s.ReadTail(ctx, rel, 100); err == nil {
			t.Errorf("ReadTail(%q) returned %d bytes", rel, len(data))
		}
		if err := s.WriteFile(ctx, rel, []byte("pwned"), 0o644); err == nil {
			t.Errorf("WriteFile(%q) succeeded", rel)
		}
	}
	for _, rel := range []string{"etc/new", "odir/new", "x"} {
		if err := s.MkdirAll(ctx, rel, 0o755); err == nil {
			t.Errorf("MkdirAll(%q) succeeded", rel)
		}
	}

	if after := shadowState(t); after != before {
		t.Errorf("/etc/shadow changed from %s to %s", before, after)
	}
	if data, err := os.ReadFile(readable); err != nil || string(data) != "outside" {
		t.Errorf("%s contains %q (%v)", readable, data, err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
		t.Errorf("%s contains %v (%v), want only f", outside, entries, err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "x")); err != nil || target != "/etc/shadow" {
		t.Errorf("the link x now points to %q (%v)", target, err)
	}
}

func TestSiteFSDoesNotBlockOnFIFO(t *testing.T) {
	s, dir := newSite(t)
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	chown(t, fifo)

	for name, op := range map[string]func(context.Context) error{
		"ReadTail":            func(ctx context.Context) error { _, err := s.ReadTail(ctx, "fifo", 10); return err },
		"WriteFile":           func(ctx context.Context) error { return s.WriteFile(ctx, "fifo", []byte("x"), 0o644) },
		"ReadTail in parent":  func(ctx context.Context) error { _, err := s.ReadTail(ctx, "fifo/x", 10); return err },
		"WriteFile in parent": func(ctx context.Context) error { return s.WriteFile(ctx, "fifo/x", []byte("x"), 0o644) },
		"MkdirAll in parent":  func(ctx context.Context) error { return s.MkdirAll(ctx, "fifo/x", 0o755) },
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		err := op(ctx)
		cancel()
		var exit *sysrun.ExitError
		if !errors.As(err, &exit) || exit.Code != 1 || exit.Stderr == "" {
			t.Errorf("%s = %v, want a reasoned refusal by the child", name, err)
		}
	}
	checkOwner(t, fifo, siteCred.UID, siteCred.GID, fs.ModeNamedPipe|0o600)
}

func TestSiteFSRunsAsTheSiteUser(t *testing.T) {
	setGroups(t)

	res, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: "/usr/bin/cat", Args: []string{"/proc/self/status"}, As: &siteCred})
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]string{}
	for line := range strings.Lines(res.Stdout) {
		key, value, _ := strings.Cut(line, ":")
		status[key] = strings.Join(strings.Fields(value), " ")
	}
	for key, want := range map[string]string{
		"Uid":    "4001 4001 4001 4001", // real, effective, saved, file system
		"Gid":    "4002 4002 4002 4002",
		"Groups": "",
		"CapInh": "0000000000000000",
		"CapPrm": "0000000000000000",
		"CapEff": "0000000000000000",
		"CapAmb": "0000000000000000",
		// setuid programs cannot give anything back either
		"NoNewPrivs": "1",
	} {
		if got, ok := status[key]; !ok || got != want {
			t.Errorf("%s of the child = %q (present: %v), want %q", key, got, ok, want)
		}
	}

	// The same for the fsop child, judged by what it creates and may read.
	s, dir := newSite(t)
	if err := s.MkdirAll(t.Context(), "a/b", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteFile(t.Context(), "a/b/f", []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	checkOwner(t, filepath.Join(dir, "a"), siteCred.UID, siteCred.GID, fs.ModeDir|0o750)
	checkOwner(t, filepath.Join(dir, "a/b"), siteCred.UID, siteCred.GID, fs.ModeDir|0o750)
	checkOwner(t, filepath.Join(dir, "a/b/f"), siteCred.UID, siteCred.GID, 0o640)

	for name, gid := range map[string]int{"root-group": 0, "adm-group": admGID} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("secret"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, 0, gid); err != nil {
			t.Fatal(err)
		}
		if data, err := s.ReadTail(t.Context(), name, 100); err == nil {
			t.Errorf("the child could read %q through group %d", data, gid)
		}
	}
}

// killSiteProcesses sends SIGKILL to everything that runs as the site user. It must
// not start a process, because the test may have found that this is blocked.
func killSiteProcesses(t *testing.T) {
	t.Helper()
	dirs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != siteCred.UID {
			continue
		}
		if pid, err := strconv.Atoi(filepath.Base(dir)); err == nil {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// The site user may signal every process with its UID, so it must not have it
// while the agent still waits for the child to start.
func TestSiteUserCannotFreezeTheAgent(t *testing.T) {
	s, _ := newSite(t)
	attacker := exec.Command("/usr/bin/perl", "-e", `kill "STOP", -1 while 1`)
	attacker.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: siteCred.UID, Gid: siteCred.GID}}
	if err := attacker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		attacker.Process.Kill()
		attacker.Wait()
		killSiteProcesses(t)
	})

	const (
		limit = 300 * time.Millisecond // deadline of a SiteFS call
		slack = 5 * time.Second        // far beyond any scheduling delay
	)
	// launch calls f, which the test must not wait for indefinitely.
	launch := func(f func() error) <-chan error {
		done := make(chan error, 1)
		go func() { done <- f() }()
		return done
	}
	hit := 0
	for i := range 50 {
		site := launch(func() error {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			return s.WriteFile(ctx, "f", []byte("x"), 0o644)
		})
		overdue := time.After(limit + slack)
		for running := true; running; {
			unrelated := launch(func() error {
				_, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: "/bin/true"})
				return err
			})
			select {
			case err := <-unrelated:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(slack):
				t.Fatalf("round %d: /bin/true did not start within %v", i, slack)
			}
			select {
			case err := <-site:
				running = false
				if err != nil {
					hit++
				}
			case <-overdue:
				t.Fatalf("round %d: WriteFile did not return within its deadline", i)
			default:
			}
		}
	}
	t.Logf("%d of 50 calls were stopped", hit)
	if hit == 0 {
		t.Error("the attacker never stopped a child, so this test proves nothing")
	}
}

func TestRunAsReportsWhatCannotBeExecuted(t *testing.T) {
	_, dir := newSite(t)
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	chown(t, plain)

	for path, code := range map[string]int{
		filepath.Join(dir, "missing"): 127,
		plain:                         126,
	} {
		_, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: path, As: &siteCred})
		var exit *sysrun.ExitError
		if !errors.As(err, &exit) {
			t.Errorf("%s: error = %v (%T), want *ExitError", path, err, err)
			continue
		}
		if exit.Cmd != path || exit.Code != code || !strings.Contains(exit.Stderr, path) {
			t.Errorf("%s: ExitError = %+v with Stderr %q, want code %d and a reason", path, exit, exit.Stderr, code)
		}
		if msg := err.Error(); !strings.Contains(msg, path) || strings.Contains(msg, "setpriv") {
			t.Errorf("message = %q, want it to name %s only", msg, path)
		}
	}
}

func TestFsopRefusesToRunAsRoot(t *testing.T) {
	dir := t.TempDir()
	out, err := exec.Command("/usr/bin/simple-panel", "fsop", "mkdir-all", dir, "d", "0755").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "root") {
		t.Errorf("fsop as root: %v, output %q, want a refusal", err, out)
	}
	if _, err := os.Lstat(filepath.Join(dir, "d")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("fsop as root created the directory (%v)", err)
	}
}

func TestSysrunOwnership(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf")
	if err := sysrun.WriteFile(path, []byte("old"), 0o640, 0, int(siteCred.GID)); err != nil {
		t.Fatal(err)
	}
	checkOwner(t, path, 0, siteCred.GID, 0o640)
	// setgid is not something WriteFile sets, but Rollback has to restore it.
	if err := os.Chmod(path, fs.ModeSetgid|0o750); err != nil {
		t.Fatal(err)
	}

	var txn sysrun.Txn
	if err := txn.Write(path, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkOwner(t, path, 0, 0, 0o644)
	if err := txn.WriteOwned(path, []byte("newer"), 0o600, int(siteCred.UID), int(siteCred.GID)); err != nil {
		t.Fatal(err)
	}
	checkOwner(t, path, siteCred.UID, siteCred.GID, 0o600)
	if err := txn.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkOwner(t, path, 0, siteCred.GID, fs.ModeSetgid|0o750)
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Errorf("content = %q (%v), want the old one", data, err)
	}
}
