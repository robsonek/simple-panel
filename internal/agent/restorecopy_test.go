package agent

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

var withRemoteShop made

// remoteShop is changedShopWithBackups with the backup in a remote place as well.
func remoteShop(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	return withRemoteShop.start(t, func(t *testing.T) (*server, *fakeRestic, *mariaServer) {
		s, r, m := backupServer(t)
		s.remote(t)
		s.backUp(t)
		s.write("/var/www/a.test/public/index.html", "two")
		m.tables["shop"] = map[string]string{"orders": "two", "added": "two"}
		m.definitions["shop"] = map[string]string{"PROCEDURE q": "shop"}
		return s, r, m
	})
}

func fromRemote(t *testing.T) RestoreOptions {
	return RestoreOptions{Site: domain(t, "a.test"), Place: api.BackupRemote, WithoutBackup: true}
}

// resticCalls returns what restic was called for, as "COMMAND ADDRESS".
func resticCalls(s *server) (all []string) {
	for _, c := range s.Calls() {
		i := slices.Index(c.Args, resticProgram)
		if i < 0 {
			continue
		}
		args := c.Args[i+1:]
		for _, command := range []string{"init", "copy", "dump", "backup", "snapshots", "cat"} {
			if slices.Contains(args, command) {
				all = append(all, command+" "+args[slices.Index(args, "-r")+1])
			}
		}
	}
	return all
}

func number(all []string, one string) (n int) {
	for _, other := range all {
		if other == one {
			n++
		}
	}
	return n
}

// copies returns the copies of backups that are on the server.
func copies(s *server) []string {
	left, _ := filepath.Glob(s.at(restoreDir + "/*/" + copyName))
	return left
}

// checkRestored makes sure that the site is as in the backup, and that nothing is left.
func checkRestored(t *testing.T, name string, s *server, m *mariaServer) {
	t.Helper()
	if got := s.read("/var/www/a.test/public/index.html"); got != "one" || m.tables["shop"]["orders"] != "one" {
		t.Errorf("%s: file %q, tables %v", name, got, m.tables)
	}
	checkNothingLeft(t, name, s, m)
}

func checkNothingLeft(t *testing.T, name string, s *server, m *mariaServer) {
	t.Helper()
	for _, dir := range []string{restoreDir, filesParent} {
		if left, _ := filepath.Glob(s.at(dir + "/*")); len(left) > 0 {
			t.Errorf("%s: left: %q", name, left)
		}
	}
	if len(m.tables) != 1 || len(m.users) != 1 {
		t.Errorf("%s: left: %v, %v", name, slices.Collect(maps.Keys(m.tables)), slices.Collect(maps.Keys(m.users)))
	}
}

// A remote place answers each request after a while, and restic asks for one small file after the
// other. So the backup comes to this server first.
func TestARemoteRestoreReadsACopy(t *testing.T) {
	s, _, m := remoteShop(t)
	var left []string
	s.before = func(line string) {
		if strings.Contains(line, "systemctl stop sp-fpm-") {
			left = append(left, copies(s)...)
		}
	}
	s.mustRestore(t, fromRemote(t))
	checkRestored(t, "remote", s, m)
	calls := resticCalls(s)
	for call, want := range map[string]int{"copy " + sandboxCopy: 1, "dump " + sandboxCopy: 2, "dump " + remoteAddress: 1} { // the last one for the settings
		if got := number(calls, call); got != want {
			t.Errorf("%s: %d times, want %d", call, got, want)
		}
	}
	// It is not needed any more once everything was read.
	if len(left) > 0 {
		t.Errorf("while the site is replaced there is still %q", left)
	}

	// One database is one file, for which restic does not wait that way. All the others need not come.
	s.reset()
	only := fromRemote(t)
	only.Databases = true
	s.mustRestore(t, only)
	if calls := resticCalls(s); number(calls, "copy "+sandboxCopy) != 0 || number(calls, "dump "+remoteAddress) != 2 {
		t.Errorf("only the databases: %q", calls)
	}

	s.reset()
	local := fromRemote(t)
	local.Place = api.BackupLocal
	s.mustRestore(t, local)
	if calls := resticCalls(s); number(calls, "copy "+sandboxCopy) != 0 || number(calls, "init "+sandboxCopy) != 0 {
		t.Errorf("from this server: %q", calls)
	}
}

// The copy has a password of its own that nobody can find out.
func TestTheCopyOfABackupIsSecret(t *testing.T) {
	s, r, _ := remoteShop(t)
	var modes []os.FileMode
	s.before = func(line string) {
		if strings.Contains(line, " copy ") {
			for _, dir := range copies(s) {
				info, err := os.Stat(dir)
				if err != nil {
					t.Fatal(err)
				}
				modes = append(modes, info.Mode().Perm())
			}
		}
	}
	s.mustRestore(t, fromRemote(t))
	if !slices.Equal(modes, []os.FileMode{0o700}) {
		t.Errorf("modes %v", modes)
	}
	env := func(c sysruntest.Call, name string) string {
		for _, e := range c.Env {
			if value, ok := strings.CutPrefix(e, name+"="); ok {
				return value
			}
		}
		return ""
	}
	var said []string
	for _, c := range s.Calls() {
		said = append(said, strings.Join(c.Args, " "))
	}
	for _, c := range s.Calls() {
		if !slices.Contains(c.Args, "copy") {
			continue
		}
		own, source := env(c, "RESTIC_PASSWORD"), env(c, "RESTIC_FROM_PASSWORD")
		if len(own) < 26 || own == source || source != r.repos[remoteAddress].password {
			t.Errorf("passwords %q and %q", own, source)
		}
		for _, secret := range []string{own, source, secretKey, accessKey} {
			if strings.Contains(strings.Join(said, "\n"), secret) {
				t.Errorf("a program got %q as an argument", secret)
			}
		}
		line := strings.ReplaceAll(strings.Join(c.Args, " "), s.root, "")
		line = strings.NewReplacer(s.serverID(), "SERVERID", r.repos[remoteAddress].id, "REPOSITORY", r.repos[remoteAddress].snapshots[0].ID, "SNAPSHOT").Replace(line)
		golden(t, "restic-copy.args", []byte(strings.ReplaceAll(line, " --", "\n--")+"\n"))
	}
}

// The short cut must not be why a restore fails.
func TestARestoreGoesOnWithoutACopy(t *testing.T) {
	for name, prepare := range map[string]func(*server, *fakeRestic){
		"it cannot be made": func(_ *server, r *fakeRestic) { r.fail["init "+sandboxCopy] = "Fatal: no" },
		"the disk is full": func(_ *server, r *fakeRestic) {
			r.fail["copy from "+remoteAddress] = "Fatal: write /copy/data/67/x: no space left on device"
		},
		"nobody knows why":          func(_ *server, r *fakeRestic) { r.fail["copy from "+remoteAddress] = "" },
		"the copy lacks the backup": func(_ *server, r *fakeRestic) { r.lost = true },
		"it cannot be read": func(_ *server, r *fakeRestic) {
			r.fail["dump "+sandboxCopy] = "Fatal: read /copy/data/67/x: input/output error"
		},
		"there is no room": func(s *server, r *fakeRestic) {
			for i := range r.repos[remoteAddress].snapshots {
				r.repos[remoteAddress].snapshots[i].files["/databases/none.sql"] = strings.Repeat("x", 10<<20)
			}
			s.space = func(path string) (uint64, uint64, error) {
				if strings.HasPrefix(path, s.at(backupVarDir)) {
					return gigabyte + 5<<20, 20 * gigabyte, nil
				}
				return 50 * gigabyte, 100 * gigabyte, nil
			}
		},
	} {
		s, r, m := remoteShop(t)
		prepare(s, r)
		var said []string
		if err := s.Restore(t.Context(), fromRemote(t), func(line string) { said = append(said, line) }); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		checkRestored(t, name, s, m)
		if text := strings.Join(said, "\n"); !strings.Contains(text, "takes longer") {
			t.Errorf("%s: said %s", name, text)
		}
		if calls := resticCalls(s); number(calls, "dump "+remoteAddress) != 3 {
			t.Errorf("%s: %q", name, calls)
		}
	}
}

// The room that the restored files and tables will need is not there for the copy.
func TestACopyLeavesTheRoomOfTheRestore(t *testing.T) {
	for _, test := range []struct {
		name  string
		total uint64 // of the disk with the sites
		copy  bool
	}{{"one disk", 20 * gigabyte, false}, {"two disks", 30 * gigabyte, true}} {
		s, r, m := remoteShop(t)
		for i := range r.repos[remoteAddress].snapshots {
			r.repos[remoteAddress].snapshots[i].files["/files/large"] = strings.Repeat("x", 10<<20)
		}
		s.space = func(path string) (uint64, uint64, error) {
			if strings.HasPrefix(path, s.at(webDir)) {
				return 30 * gigabyte, test.total, nil
			}
			return gigabyte + 15<<20, 20 * gigabyte, nil
		}
		s.mustRestore(t, fromRemote(t))
		checkRestored(t, test.name, s, m)
		if got := number(resticCalls(s), "copy "+sandboxCopy) == 1; got != test.copy {
			t.Errorf("%s: copied: %v", test.name, got)
		}
	}
}

// Something else fills the disk while the backup is copied, and while the copy is read.
func TestTheDiskFillsDuringACopy(t *testing.T) {
	for _, command := range []string{" copy ", " fsop extract ", " --skip-reconnect "} {
		synctest.Test(t, func(t *testing.T) {
			s, _, m := remoteShop(t)
			s.space = func(string) (uint64, uint64, error) {
				if len(copies(s)) > 0 && slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, command) }) {
					return gigabyte / 2, 20 * gigabyte, nil
				}
				return 10 * gigabyte, 20 * gigabyte, nil
			}
			var hung atomic.Bool
			s.hang = func(line string) bool { return strings.Contains(line, command) && hung.CompareAndSwap(false, true) }
			var said []string
			if err := s.Restore(t.Context(), fromRemote(t), func(line string) { said = append(said, line) }); err != nil {
				t.Fatalf("%s: %v", command, err)
			}
			if !hung.Load() || !strings.Contains(strings.Join(said, "\n"), "takes longer") {
				t.Errorf("%s: said %q", command, said)
			}
			if n := number(said, "Putting the database shop in place"); n != 1 {
				t.Errorf("%s: the database is replaced %d times", command, n)
			}
			checkRestored(t, command, s, m)
		})
	}
}

// What the remote place does is no reason to try the same again, more slowly.
func TestARemotePlaceThatFailsDuringACopy(t *testing.T) {
	for name, test := range map[string]struct {
		during func(r *fakeRestic)
		copy   string // what restic says
		want   string
	}{
		"it is gone":        {func(r *fakeRestic) { r.fail["cat "+remoteAddress] = "Fatal: the network is down" }, "Fatal: dial tcp: timeout", "the network is down"},
		"another key":       {func(r *fakeRestic) { r.repos[remoteAddress].password = "another" }, "Fatal: wrong password or no key found", "wrong password"},
		"another place":     {func(r *fakeRestic) { r.repos[remoteAddress].id = strings.Repeat("a", 64) }, "Fatal: x", "there is another repository now"},
		"damaged data":      {nil, "Fatal: decrypting blob <data/0395a3ff> from ad3357ff failed: ciphertext verification failed", "ciphertext verification failed"},
		"data that is gone": {nil, "Fatal: StreamPack: ReadFull(<data/ad3357ffc3>): The specified key does not exist.", "does not exist"},
	} {
		s, r, m := remoteShop(t)
		before := siteContent(t, s, m)
		r.fail["copy from "+remoteAddress] = test.copy
		s.before = func(line string) {
			if strings.Contains(line, " copy ") && test.during != nil {
				test.during(r)
			}
		}
		err := s.Restore(t.Context(), fromRemote(t), quiet)
		if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "as it was before") {
			t.Errorf("%s: %v", name, err)
		}
		if calls := resticCalls(s); number(calls, "dump "+remoteAddress) != 1 {
			t.Errorf("%s: %q", name, calls)
		}
		if after := siteContent(t, s, m); after != before {
			t.Errorf("%s: before\n%s\nafter\n%s", name, before, after)
		}
		checkNothingLeft(t, name, s, m)
	}
}

func TestACanceledCopy(t *testing.T) {
	s, _, m := remoteShop(t)
	before := siteContent(t, s, m)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.hang = func(line string) bool {
		if strings.Contains(line, " copy ") {
			cancel()
			return true
		}
		return false
	}
	if err := s.Restore(ctx, fromRemote(t), quiet); err == nil {
		t.Error("no error")
	}
	if calls := resticCalls(s); number(calls, "dump "+remoteAddress) != 1 {
		t.Errorf("it goes on: %q", calls)
	}
	if after := siteContent(t, s, m); after != before {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}
	checkNothingLeft(t, "canceled", s, m)
}

// A restore from a remote place is cut off before every program that it runs, except those that
// run next to another one.
func TestARemoteRestoreSurvivesACrash(t *testing.T) {
	s, r, m := remoteShop(t)
	before := siteContent(t, s, m)
	var points crashes
	s.before = func(line string) {
		if !strings.Contains(line, " dump ") {
			points = append(points, crashPoint{line, imageOf(t, s, r, m)})
		}
	}
	s.mustRestore(t, fromRemote(t))
	with := 0
	for _, point := range points {
		s, _, m := point.start(t)
		if len(copies(s)) > 0 {
			with++
		}
		if err := s.finishRestores(t.Context()); err != nil {
			t.Errorf("before %q: %v", point.line, err)
		}
		checkNothingLeft(t, point.line, s, m)
		if after := siteContent(t, s, m); after != before && !strings.Contains(after, "index.html: one") {
			t.Errorf("before %q: before\n%s\nafter\n%s", point.line, before, after)
		}
	}
	if with < 5 {
		t.Errorf("only %d crashes with a copy on the server", with)
	}
}

// Undoing can take long, for example without MariaDB. A copy may need much of the disk.
func TestTheCopyGoesBeforeTheUndo(t *testing.T) {
	s, r, m := remoteShop(t)
	var cut *image
	s.before = func(line string) {
		if strings.Contains(line, "--skip-reconnect") && cut == nil { // the import of the database
			cut = imageOf(t, s, r, m)
		}
	}
	s.mustRestore(t, fromRemote(t))
	s, _, m = cut.start(t)
	if len(copies(s)) != 1 {
		t.Fatal("cut off too early or too late")
	}
	m.fail = "DROP DATABASE"
	_ = s.finishRestores(t.Context()) // it cannot delete the new database
	if left := copies(s); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
	if journal, err := s.loadJournal(domain(t, "a.test")); journal == nil || err != nil {
		t.Errorf("the undo has ended: %v", err)
	}
	m.fail = ""
	if err := s.finishRestores(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkNothingLeft(t, "after the undo", s, m)
}

func TestTwoRemoteRestoresAtOnce(t *testing.T) {
	s, _, m := remoteShop(t)
	s.apply(staticSite(t, "b.test"))
	s.write("/var/www/b.test/public/index.html", "one of b")
	if err := s.RunBackup(t.Context(), domain(t, "b.test"), "", quiet); err != nil {
		t.Fatal(err)
	}
	s.write("/var/www/b.test/public/index.html", "two of b")
	ran := s.meanwhile(func() {
		if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "b.test"), Place: api.BackupRemote, WithoutBackup: true}, quiet); err != nil {
			t.Error(err)
		}
		if left := copies(s); len(left) != 1 {
			t.Errorf("the copy of the other restore: %q", left)
		}
	}, "/usr/bin/restic", "snapshots", sandboxCopy)
	s.mustRestore(t, fromRemote(t))
	if !ran.Load() || number(resticCalls(s), "copy "+sandboxCopy) != 2 {
		t.Errorf("%v, %q", ran.Load(), resticCalls(s))
	}
	if got := s.read("/var/www/b.test/public/index.html"); got != "one of b" {
		t.Errorf("file %q", got)
	}
	checkRestored(t, "a.test", s, m)
}

func TestProgressOfACopy(t *testing.T) {
	s, r, _ := remoteShop(t)
	r.progress = "\nsnapshot 9aa74a6d of [/files /site.json] at 2026-12-25 15:27:01 +0000 UTC by root@a.test\n  copy started, this may take a while...\n" +
		"[0:20] 3.12%  1 / 32 packs copied\n[0:40] 12.50%  4 / 32 packs copied\n[1:00] 15.62%  5 / 32 packs copied\n[1:20] 50.00%  16 / 32 packs copied\n[1:32] 100.00%  32 / 32 packs copied\n\nsnapshot 85971ba8 saved\n"
	var said []string
	if err := s.Restore(t.Context(), fromRemote(t), func(line string) { said = append(said, line) }); err != nil {
		t.Fatal(err)
	}
	i := slices.Index(said, "Fetching the backup from the remote place")
	if want := []string{"Fetched 12 % of the backup", "Fetched 50 % of the backup", "Fetching the files"}; i < 0 || !slices.Equal(said[i+1:i+4], want) {
		t.Errorf("said %q", said)
	}
}
