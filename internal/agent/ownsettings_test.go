package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	someFstab = "UUID=1 / ext4 rw 0 1\n# mine\nUUID=2 /boot vfat rw 0 2" // without an end of the last line
	noSwaps   = "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"
	inFstab   = "/swapfile none swap nofail 0 0\n"
	notOurs   = "/swapfile.old"
)

// told collects what a command says.
type told struct{ lines []string }

func (t *told) say(line string) { t.lines = append(t.lines, line) }
func (t *told) text() string    { return strings.Join(t.lines, "\n") }

// swapServer has no swap. Its mkswap, swapon and swapoff do what the real ones do.
func swapServer(t *testing.T) *server {
	t.Helper()
	s := newServer(t)
	s.write("/proc/swaps", noSwaps)
	s.write(fstab, someFstab)
	s.write(notOurs, "of somebody else")
	if err := os.Chmod(s.at(fstab), 0o640); err != nil {
		t.Fatal(err)
	}
	s.space = func(string) (uint64, uint64, error) { return 9 << 30, 20 << 30, nil }
	s.before = func(line string) {
		switch line {
		case mkswap + " --size 2G --file " + swapFile:
			if s.has(swapFile) {
				t.Error("mkswap refuses a file that is there")
			}
			s.write(swapFile, "new")
			if err := os.Chmod(s.at(swapFile), 0o600); err != nil {
				t.Fatal(err)
			}
		case swapon + " " + swapFile:
			if s.fail["swapon"] == "" {
				s.write("/proc/swaps", noSwaps+swapFile+"                               file\t\t2097148\t\t0\t\t-2\n")
			}
		case swapoff + " " + swapFile:
			s.write("/proc/swaps", noSwaps)
		}
	}
	return s
}

// disk returns what MakeSwap can change.
func (s *server) swapState() string {
	var b strings.Builder
	for _, path := range []string{"/proc/swaps", fstab, swapFile, swapAside, notOurs} {
		if !s.has(path) {
			continue
		}
		info, err := os.Stat(s.at(path))
		if err != nil {
			s.t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s %s\n%s\n", path, info.Mode(), s.read(path))
	}
	return b.String()
}

func TestMakeSwap(t *testing.T) {
	put := func(content string, mode fs.FileMode) func(*server) {
		return func(s *server) {
			s.write(swapFile, content)
			if err := os.Chmod(s.at(swapFile), mode); err != nil {
				s.t.Fatal(err)
			}
		}
	}
	for name, tt := range map[string]struct {
		change  func(*server)
		content string // of the file afterwards
		says    string
	}{
		"nothing is there":       {func(*server) {}, "new", "Making /swapfile with 2 GB"},
		"turned off":             {put("mine", 0o600), "mine", "which is there already"},
		"readable for everybody": {put("mine", 0o644), "new", "others than root could have opened it"},
		"of an attempt cut off": {func(s *server) {
			put("half", 0o600)(s)
			s.fail["swapon"], s.failOnce = "it appears to have holes", true
		}, "new", "it appears to have holes"},
		"no space, but it exists": {func(s *server) {
			put("mine", 0o600)(s)
			s.space = func(string) (uint64, uint64, error) { return 1 << 30, 20 << 30, nil }
		}, "mine", ""},
		"a link": {func(s *server) {
			if err := os.Symlink("/etc/hostname", s.at(swapFile)); err != nil {
				t.Fatal(err)
			}
		}, "new", "another one is made"},
	} {
		s := swapServer(t)
		tt.change(s)
		var out told
		changed, err := s.MakeSwap(t.Context(), out.say)
		if err != nil || !changed || !strings.Contains(out.text(), tt.says) || !strings.Contains(out.text(), "This server has swap now") {
			t.Errorf("%s: %t, %v\n%s", name, changed, err, out.text())
			continue
		}
		if got := s.read(fstab); got != someFstab+"\n"+inFstab {
			t.Errorf("%s: fstab %q", name, got)
		}
		if deleted := strings.Contains(out.text(), "The previous /swapfile was deleted"); deleted != strings.Contains(out.text(), "is deleted afterwards") {
			t.Errorf("%s: what became of the previous file?\n%s", name, out.text())
		}
		if got := s.read(swapFile); got != tt.content || s.has(swapAside) || s.read(notOurs) != "of somebody else" || s.mode(swapFile) != 0o600 || s.mode(fstab) != 0o640 {
			t.Errorf("%s: %s", name, s.swapState())
		}
		// Once more.
		before := s.swapState()
		s.reset()
		out = told{}
		if changed, err := s.MakeSwap(t.Context(), out.say); err != nil || changed || s.swapState() != before || len(s.lines()) > 0 || !strings.Contains(out.text(), "already") {
			t.Errorf("%s, twice: %t, %v, ran %q\n%s", name, changed, err, s.lines(), out.text())
		}
	}
	// Somebody has turned it on by hand, and it would be gone after a restart.
	s := swapServer(t)
	put("mine", 0o600)(s)
	s.write("/proc/swaps", noSwaps+swapFile+" file 1 0 -2\n")
	if changed, err := s.MakeSwap(t.Context(), quiet); err != nil || !changed || !strings.HasSuffix(s.read(fstab), "\n"+inFstab) || len(s.lines()) > 0 {
		t.Errorf("only fstab: %t, %v, ran %q", changed, err, s.lines())
	}
	// Another kind of swap is enough.
	s = swapServer(t)
	s.write("/proc/swaps", noSwaps+"/dev/sda5 partition 1 0 -2\n")
	before := s.swapState()
	var out told
	if changed, err := s.MakeSwap(t.Context(), out.say); err != nil || changed || s.swapState() != before || !strings.Contains(out.text(), "/dev/sda5") {
		t.Errorf("a partition: %t, %v\n%s", changed, err, out.text())
	}
}

// A line of somebody else decides what happens at the next start, so it has to be one for swap.
func TestSwapNeedsALineThatIsUsedAtTheStart(t *testing.T) {
	for line, good := range map[string]bool{
		"/swapfile none swap sw 0 0":            true,
		"/swapfile\tswap\tswap\tdefaults,pri=5": true,
		"/swapfile none swap":                   true,
		"#/swapfile none swap noauto 0 0":       true,
		"/swapfile none swap noauto 0 0":        false,
		"/swapfile none swap nofail,noauto":     false,
		"/swapfile /mnt ext4 loop 0 0":          false,
		"/swapfile":                             false,
	} {
		for _, active := range []bool{false, true} {
			s := swapServer(t)
			s.write(fstab, someFstab+"\n"+line+"\n")
			if active {
				s.write("/proc/swaps", noSwaps+swapFile+" file 1 0 -2\n")
			}
			before := s.swapState()
			_, err := s.MakeSwap(t.Context(), quiet)
			if good && (err != nil || !strings.Contains(s.read("/proc/swaps"), swapFile)) {
				t.Errorf("%q, active %t: %v", line, active, err)
			}
			if !good && (err == nil || !strings.Contains(err.Error(), "Take that line out") || !strings.Contains(err.Error(), "Nothing was changed") || s.swapState() != before || len(s.lines()) > 0) {
				t.Errorf("%q, active %t: %v, ran %q", line, active, err, s.lines())
			}
		}
	}
}

// Whatever fails, and whenever somebody presses Ctrl-C, the server is as before.
func TestSwapThatFailsLeavesNothingBehind(t *testing.T) {
	for _, own := range []string{"", "0600", "0644"} { // the file that is there before
		for name, tt := range map[string]struct {
			change func(s *server, stop context.CancelFunc)
			says   string
		}{
			"too little space": {func(s *server, _ context.CancelFunc) {
				s.space = func(string) (uint64, uint64, error) { return 4<<30 - 1, 1 << 40, nil }
			}, "has only 4.0 GB left"},
			"the space is gone": {func(s *server, _ context.CancelFunc) { s.fail["mkswap"] = "couldn't allocate swap file" }, "couldn't allocate"},
			"mkswap refuses":    {func(s *server, _ context.CancelFunc) { s.fail["mkswap"] = "no" }, "no"},
			"swapon refuses":    {func(s *server, _ context.CancelFunc) { s.fail["swapon"] = "Operation not permitted" }, "Operation not permitted"},
			"fstab is protected": {func(s *server, _ context.CancelFunc) {
				if err := os.Chmod(s.at("/etc"), 0o555); err != nil {
					t.Fatal(err)
				}
			}, "permission denied"},
			"Ctrl-C": {func(s *server, stop context.CancelFunc) {
				before := s.before
				s.before = func(line string) {
					if before(line); strings.HasPrefix(line, swapon) {
						stop()
					}
				}
			}, "interrupted"},
		} {
			name += ", own file " + own
			s := swapServer(t)
			if own != "" {
				s.write(swapFile, "mine")
				if err := os.Chmod(s.at(swapFile), map[string]fs.FileMode{"0600": 0o600, "0644": 0o644}[own]); err != nil {
					t.Fatal(err)
				}
				if own == "0600" && name != "Ctrl-C, own file 0600" && !strings.HasPrefix(name, "fstab") {
					s.fail["swapon"] = "it appears to have holes" // or it would just be used
				}
			}
			ctx, stop := context.WithCancel(t.Context())
			tt.change(s, stop)
			s.context = func(ctx context.Context, c sysrun.Cmd) {
				if c.Path == swapon && ctx.Done() != nil {
					t.Errorf("%s: Ctrl-C can kill swapon, and nobody knows then whether the file is used", name)
				}
			}
			before := s.swapState()
			changed, err := s.MakeSwap(ctx, quiet)
			stop()
			_ = os.Chmod(s.at("/etc"), 0o755)
			if err == nil || changed || !strings.Contains(err.Error(), tt.says) || !strings.Contains(err.Error(), "Nothing was changed") && !strings.Contains(err.Error(), "Everything was taken back") {
				t.Errorf("%s: %t, %v", name, changed, err)
			}
			if after := s.swapState(); after != before {
				t.Errorf("%s: it was\n%s\nand is\n%s", name, before, after)
			}
		}
	}
}

// memoryServer is one with 4 GB, whose MariaDB has size MB for its data.
func memoryServer(t *testing.T) *server {
	t.Helper()
	instantChecks(t)
	s := settingsServer(t)
	s.write(mariadbProgram, "")
	s.running[mariadbService] = true
	s.write("/etc/mysql/mariadb.conf.d/90-simple-panel.cnf", "[mariadbd]\n")
	return s
}

func TestSetDatabaseMemory(t *testing.T) {
	restart := systemctl + " restart " + mariadbService
	for name, tt := range map[string]struct{ present, want string }{
		"no file":          {"", databaseMemoryIntro + "[mariadbd]\ninnodb_buffer_pool_size = 896M\n"},
		"one of ours":      {databaseMemoryIntro + "[mariadbd]\ninnodb_buffer_pool_size = 256M\n", databaseMemoryIntro + "[mariadbd]\ninnodb_buffer_pool_size = 896M\n"},
		"written by hand":  {"[mysqld]\n  innodb-buffer-pool-size=1G # mine\nsort_buffer_size = 4M\n", "[mysqld]\ninnodb_buffer_pool_size = 896M\nsort_buffer_size = 4M\n"},
		"about other sets": {"[mysqld]\nsort_buffer_size = 4M", "[mysqld]\nsort_buffer_size = 4M\n[mariadbd]\ninnodb_buffer_pool_size = 896M\n"},
	} {
		s := memoryServer(t)
		if tt.present != "" {
			s.write(databaseMemoryConf, tt.present)
		}
		var out told
		changed, err := s.SetDatabaseMemory(t.Context(), 896, out.say)
		if err != nil || !changed || s.read(databaseMemoryConf) != tt.want || s.mode(databaseMemoryConf) != 0o644 {
			t.Errorf("%s: %t, %v\n%s\n%s", name, changed, err, out.text(), s.read(databaseMemoryConf))
			continue
		}
		lines := s.lines()
		test := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, mariadbProgram+" --verbose --help") })
		reset, again := slices.Index(lines, systemctl+" reset-failed "+mariadbService), slices.Index(lines, restart)
		if test < 0 || reset < test || again < reset {
			t.Errorf("%s: ran %q", name, lines)
		}
		// Once more: MariaDB has it already, and is not restarted.
		s.mariadb = func(string) (string, error) { return "939524096\t1\t629145601\n", nil }
		s.reset()
		out = told{}
		if changed, err := s.SetDatabaseMemory(t.Context(), 896, out.say); err != nil || changed || slices.Contains(s.lines(), restart) || !strings.Contains(out.text(), "has 896M already") {
			t.Errorf("%s, twice: %t, %v, %q", name, changed, err, s.lines())
		}
	}
}

func TestSenselessDatabaseMemoryIsRefused(t *testing.T) {
	for size, says := range map[int]string{0: "needs 128M at least", 127: "needs 128M at least", 2754: "this server has 3934M, and the sites need memory as well. At most 2753M"} {
		s := memoryServer(t)
		if changed, err := s.SetDatabaseMemory(t.Context(), size, quiet); err == nil || changed || !strings.Contains(err.Error(), says) || !strings.Contains(err.Error(), "Nothing was changed") || s.has(databaseMemoryConf) || len(s.lines()) > 0 {
			t.Errorf("%d: %t, %v, ran %q", size, changed, err, s.lines())
		}
	}
	for _, size := range []int{128, 2753} {
		if _, err := memoryServer(t).SetDatabaseMemory(t.Context(), size, quiet); err != nil {
			t.Errorf("%d: %v", size, err)
		}
	}
	s := memoryServer(t)
	s.write("/proc/meminfo", "")
	if _, err := s.SetDatabaseMemory(t.Context(), 128, quiet); err == nil || !strings.Contains(err.Error(), "cannot be told how much memory") {
		t.Errorf("the memory is not known: %v", err)
	}
}

func TestDatabaseMemoryThatFailsLeavesMariaDBAsItWas(t *testing.T) {
	restart := systemctl + " restart " + mariadbService
	for _, own := range []string{"", "[mariadbd]\ninnodb_buffer_pool_size = 256M\nsort_buffer_size = 4M\n"} {
		for name, tt := range map[string]struct {
			change   func(s *server, stop context.CancelFunc)
			says     string
			restarts int
		}{
			"MariaDB is stopped": {func(s *server, _ context.CancelFunc) {
				s.mariadb = func(string) (string, error) { return "", errors.New("ERROR 2002 (HY000): no") }
			}, "MariaDB has to run for this", 0},
			"a mistake in another file": {func(s *server, _ context.CancelFunc) {
				s.fail["mariadbd --verbose"] = "unknown variable 'no_such_option=1'"
			}, "no_such_option", 0},
			"another file counts more": {func(s *server, _ context.CancelFunc) {
				s.write("/etc/mysql/mariadb.conf.d/99-mine.cnf", "[mariadbd]\ninnodb-buffer-pool-size = 2G\n")
			}, "2G is set in /etc/mysql/mariadb.conf.d/99-mine.cnf", 0},
			"the file cannot be written": {func(s *server, _ context.CancelFunc) {
				if err := os.Chmod(s.at(filepath.Dir(databaseMemoryConf)), 0o555); err != nil {
					t.Fatal(err)
				}
			}, "permission denied", 0},
			"packages are installed": {func(s *server, _ context.CancelFunc) { s.held[packageLocks[0]] = true }, "packages are being installed", 0},
			"nobody can test the file": {func(s *server, _ context.CancelFunc) {
				if own == "" {
					s.write(databaseMemoryConf, own)
				}
				if err := os.Chmod(s.at(databaseMemoryConf), 0o640); err != nil {
					t.Fatal(err)
				}
			}, "cannot be read by everybody", 0},
			"it does not start": {func(s *server, _ context.CancelFunc) { s.fail[restart], s.failOnce = "Job failed", true }, "MariaDB does not start with 896M. What it says about that", 2},
			"Ctrl-C while it restarts": {func(s *server, stop context.CancelFunc) {
				s.before = func(line string) {
					if line == restart {
						stop()
					}
				}
			}, "interrupted", 2},
		} {
			name = fmt.Sprintf("%s, own file %t", name, own != "")
			s := memoryServer(t)
			if own != "" {
				s.write(databaseMemoryConf, own)
			}
			ctx, stop := context.WithCancel(t.Context())
			tt.change(s, stop)
			atRestart := []string{} // what is in the file whenever MariaDB starts
			before := s.before
			s.before = func(line string) {
				if before != nil {
					before(line)
				}
				if line == restart {
					data, _ := os.ReadFile(s.at(databaseMemoryConf))
					atRestart = append(atRestart, string(data))
				}
			}
			changed, err := s.SetDatabaseMemory(ctx, 896, quiet)
			stop()
			_ = os.Chmod(s.at(filepath.Dir(databaseMemoryConf)), 0o755)
			if err == nil || changed || !strings.Contains(err.Error(), tt.says) || !strings.Contains(err.Error(), "Nothing was changed") && !strings.Contains(err.Error(), "Everything was taken back") {
				t.Errorf("%s: %t, %v", name, changed, err)
			}
			if data, err := os.ReadFile(s.at(databaseMemoryConf)); string(data) != own || own == "" && !errors.Is(err, fs.ErrNotExist) && !strings.HasPrefix(name, "nobody can") {
				t.Errorf("%s: the file is %q, %v", name, data, err)
			}
			if len(atRestart) != tt.restarts || tt.restarts > 0 && atRestart[1] != own {
				t.Errorf("%s: MariaDB was started with %q", name, atRestart)
			}
			if held, err := s.isHeld(databaseLock); err != nil || held {
				t.Errorf("%s: the lock is still held: %v", name, err)
			}
		}
	}
}

// A backup is not cut off, and whoever does not want to wait for it has changed nothing.
func TestDatabaseMemoryWaitsForABackup(t *testing.T) {
	s := memoryServer(t)
	release, err := s.acquireAs(t.Context(), databaseLock, syscall.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	say := func(line string) {
		if strings.HasPrefix(line, "Waiting for MariaDB, because ") {
			stop()
		}
	}
	if changed, err := s.SetDatabaseMemory(ctx, 896, say); err == nil || changed || !strings.Contains(err.Error(), "interrupted\nNothing was changed") || s.has(databaseMemoryConf) || slices.Contains(s.lines(), systemctl+" restart "+mariadbService) {
		t.Errorf("Ctrl-C while it waits: %t, %v", changed, err)
	}
	say = func(line string) {
		if strings.HasPrefix(line, "Waiting for MariaDB, because ") {
			if s.has(databaseMemoryConf) {
				t.Error("the file is there before its turn")
			}
			release()
		}
	}
	if changed, err := s.SetDatabaseMemory(t.Context(), 896, say); err != nil || !changed {
		t.Errorf("after the backup: %t, %v", changed, err)
	}
	if mode := s.mode(databaseLock); mode != 0o600 {
		t.Errorf("the lock has the mode %s", mode)
	}
}

// A wait can take hours. What was right before it may be wrong then.
func TestDatabaseMemoryLooksAgainAfterAWait(t *testing.T) {
	const added = "[mariadbd]\nsort_buffer_size = 4M\n"
	restart := systemctl + " restart " + mariadbService
	waits := func(meanwhile func(s *server)) (s *server, changed bool, err error) {
		s = memoryServer(t)
		release, err := s.acquireAs(t.Context(), databaseLock, syscall.LOCK_SH)
		if err != nil {
			t.Fatal(err)
		}
		changed, err = s.SetDatabaseMemory(t.Context(), 896, func(line string) {
			if strings.HasPrefix(line, "Waiting for MariaDB, because ") {
				meanwhile(s)
				release()
			}
		})
		return s, changed, err
	}
	s, changed, err := waits(func(s *server) { s.write(databaseMemoryConf, added) })
	if want := added + "[mariadbd]\ninnodb_buffer_pool_size = 896M\n"; err != nil || !changed || s.read(databaseMemoryConf) != want {
		t.Errorf("somebody has written the file: %t, %v\n%s", changed, err, s.read(databaseMemoryConf))
	}
	s, changed, err = waits(func(s *server) { s.held[packageLocks[1]] = true })
	if err == nil || changed || !strings.Contains(err.Error(), "packages are being installed") || !strings.Contains(err.Error(), "Nothing was changed") || s.has(databaseMemoryConf) || slices.Contains(s.lines(), restart) {
		t.Errorf("updates have begun: %t, %v, ran %q", changed, err, s.lines())
	}
	if held, err := s.isHeld(databaseLock); err != nil || held {
		t.Errorf("the lock is still held: %v", err)
	}
}

// The size can also be set if MariaDB does not record how much data it has.
func TestDatabaseMemoryNeedsNoStatistics(t *testing.T) {
	s := memoryServer(t)
	s.mariadb = func(string) (string, error) { return "134217728\t0\t0\n", nil }
	if changed, err := s.SetDatabaseMemory(t.Context(), 896, quiet); err != nil || !changed {
		t.Errorf("%t, %v", changed, err)
	}
}

func TestSetClock(t *testing.T) {
	const setNTP = timedatectl + " set-ntp true"
	type result struct {
		changed   bool
		err       string
		installed bool
	}
	for name, tt := range map[string]struct {
		change func(s *server)
		want   result
		says   string
	}{
		"set already": {func(s *server) { s.synchronized = "yes" }, result{}, "synchronized already"},
		"turned off":  {func(s *server) { s.after(setNTP, func() { s.synchronized = "yes" }) }, result{changed: true}, "synchronized now"},
		"no program": {func(s *server) {
			s.fail["set-ntp"], s.failOnce = "NTP not supported", true
			s.after("installed", func() { s.synchronized = "yes" })
		}, result{changed: true, installed: true}, "systemd-timesyncd is installed"},
		"it cannot be installed": {func(s *server) {
			s.fail["set-ntp"] = "NTP not supported"
			s.Agent.install = func(context.Context, apt.Runner, rpc.Progress, ...string) error {
				return errors.New("it would remove chrony")
			}
		}, result{err: "systemd-timesyncd cannot be installed: it would remove chrony"}, ""},
		"chrony is masked": {func(s *server) {
			s.fail["set-ntp"] = "NTP not supported"
			s.write(packagedUnitDir+"/chrony.service", "")
			if err := os.Symlink("/dev/null", s.at(unitDir+"/chrony.service")); err != nil {
				t.Fatal(err)
			}
		}, result{err: "sudo systemctl unmask chrony.service\nNothing was changed"}, ""},
		"NTP is blocked": {func(*server) {}, result{changed: true, err: "port 123 over UDP"}, "Waiting until the clock is set"},
	} {
		synctest.Test(t, func(t *testing.T) {
			s := newServer(t)
			s.synchronized = "no"
			var got result
			s.Agent.install = func(_ context.Context, _ apt.Runner, _ rpc.Progress, names ...string) error {
				got.installed = slices.Equal(names, []string{"systemd-timesyncd"})
				if s.before != nil {
					s.before("installed")
				}
				return nil
			}
			tt.change(s)
			began := time.Now()
			var out told
			var err error
			if got.changed, err = s.SetClock(t.Context(), out.say); err != nil {
				got.err = err.Error()
			}
			if got.changed != tt.want.changed || got.installed != tt.want.installed || (got.err == "") != (tt.want.err == "") || !strings.Contains(got.err, tt.want.err) || !strings.Contains(out.text(), tt.says) {
				t.Errorf("%s: %+v\n%s", name, got, out.text())
			}
			if took := time.Since(began); took > clockSyncWait+clockSyncPoll {
				t.Errorf("%s: it took %s", name, took)
			}
			// It has to look again for programs that have come since it was started.
			lines := s.lines()
			if i := slices.Index(lines, setNTP); i == 0 || i > 0 && lines[i-1] != systemctl+" stop "+timedated {
				t.Errorf("%s: ran %q", name, lines)
			}
		})
	}
}

func TestInterruptedClockSaysHowToGoOn(t *testing.T) {
	for name, during := range map[string]string{"the installation": "", "turning it on": timedatectl + " set-ntp true"} {
		s := newServer(t)
		s.synchronized = "no"
		s.fail["set-ntp"] = "NTP not supported"
		ctx, stop := context.WithCancel(t.Context())
		s.Agent.install = func(ctx context.Context, _ apt.Runner, _ rpc.Progress, _ ...string) error {
			if during == "" {
				stop()
				return ctx.Err()
			}
			s.after(during, stop)
			return nil
		}
		changed, err := s.SetClock(ctx, quiet)
		stop()
		if err == nil || changed != (during != "") || !strings.Contains(err.Error(), "interrupted. ") || strings.Contains(err.Error(), "context canceled") || strings.Contains(err.Error(), "Nothing was changed") {
			t.Errorf("%s: %t, %v", name, changed, err)
		}
	}
}

// after has something happen when a program runs.
func (s *server) after(line string, do func()) {
	s.before = func(l string) {
		if l == line {
			do()
		}
	}
}
