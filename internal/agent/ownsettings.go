package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// These are commands of root about settings of the server that are not those of the panel, but decide how
// well everything runs. The page Server recommends them, see serverSettings, and there is no operation
// for them: whoever has got into the panel must not be able to restart MariaDB with another memory, or
// to fill the disk. Each of them can be repeated, and says whether it has changed anything. If one
// fails or is interrupted, the server is as it was before, except that a program for the clock which has
// been turned on stays on.

// unchanged is an error after which everything is as before.
func unchanged(err error, format string, args ...any) error {
	return rpc.Failed(fmt.Sprintf(format, args...)+"\nNothing was changed", err)
}

// steps can take back what was done so far, the last one first.
type steps struct{ undo []func(context.Context) error }

func (s *steps) done(undo func(context.Context) error) { s.undo = append(s.undo, undo) }

// failed takes everything back, also after Ctrl-C, and returns err with what became of that.
func (s *steps) failed(ctx context.Context, err error, format string, args ...any) error {
	if ctx.Err() != nil {
		format, args = "interrupted", nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*databaseRestart)
	defer cancel()
	var left []error
	for _, undo := range slices.Backward(s.undo) {
		left = append(left, undo(ctx))
	}
	if problem := errors.Join(left...); problem != nil {
		return rpc.Failed(fmt.Sprintf(format, args...)+"\nNot everything could be taken back: "+problem.Error(), errors.Join(err, problem))
	}
	if len(s.undo) > 0 {
		return rpc.Failed(fmt.Sprintf(format, args...)+"\nEverything was taken back, so the server is as it was before", err)
	}
	return unchanged(err, format, args...)
}

// why is the reason for an error in words for root, who may see all of it.
func why(err error) string {
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return reported.Message
	}
	if text := complaint(err); text != "" {
		return text
	}
	return err.Error()
}

// Of the program that sets the clock. Replaced by tests.
var (
	clockSyncWait = 2 * time.Minute
	clockSyncPoll = 2 * time.Second
)

const timedated = "systemd-timedated.service"

// clockUnits are the programs of Debian that set the clock.
var clockUnits = []string{"systemd-timesyncd.service", "chrony.service", "ntpsec.service", "openntpd.service"}

// SetClock has a program set the clock by the time of the internet.
func (a *Agent) SetClock(ctx context.Context, p rpc.Progress) (changed bool, err error) {
	if synced, known := a.clockSynced(ctx); known && synced {
		p("The clock is synchronized already")
		return false, nil
	}
	p("Turning on the program that sets the clock")
	turnedOn := func() error {
		// It goes on with the programs that were there when it was started, so it has to look again.
		if err := a.systemctl(ctx, "stop", timedated); err != nil {
			return err
		}
		_, err := a.run.Run(ctx, sysrun.Cmd{Path: timedatectl, Args: []string{"set-ntp", "true"}})
		return withStderr(err)
	}
	if err := turnedOn(); err != nil {
		if ctx.Err() != nil {
			return false, unchanged(ctx.Err(), "interrupted")
		}
		for _, unit := range clockUnits {
			if there, err := a.exists(filepath.Join(packagedUnitDir, unit)); err == nil && there && a.masked(unit) {
				return false, unchanged(nil, "somebody has turned %s off for good, which would set the clock. To turn it on again, run this first: sudo systemctl unmask %s", unit, unit)
			}
		}
		// apt removes nothing for it, so whatever else the server has stays.
		p("There is none that can be turned on, so systemd-timesyncd is installed")
		run, err := a.runnerForPackages(ctx)
		if err != nil {
			return false, err
		}
		// dpkg may have begun already, so nothing is said about what is there now.
		again := func() error {
			return rpc.Failed("interrupted. systemd-timesyncd may be installed already. Run this again to go on", ctx.Err())
		}
		if err := a.install(ctx, run, p, "systemd-timesyncd"); ctx.Err() != nil {
			return err == nil, again()
		} else if err != nil {
			return false, rpc.Failed("systemd-timesyncd cannot be installed: "+why(err), err)
		}
		if err := turnedOn(); ctx.Err() != nil {
			return true, again()
		} else if err != nil {
			return true, rpc.Failed("systemd-timesyncd was installed, but cannot be turned on: "+why(err), err)
		}
	}
	p("Waiting until the clock is set, for two minutes at most")
	for end := time.Now().Add(clockSyncWait); ; {
		if synced, _ := a.clockSynced(ctx); synced {
			p("The clock is synchronized now, and stays so after a restart of the server")
			return true, nil
		}
		if time.Now().After(end) {
			return true, rpc.Failed("the program that sets the clock runs now, but has got no time from the internet yet. It goes on trying. If the page Server still says so in ten minutes, the network of this server lets no time through: that is NTP, port 123 over UDP. Ask its provider", nil)
		}
		select {
		case <-ctx.Done():
			return true, rpc.Failed("interrupted. The program that sets the clock runs, and goes on without this command", ctx.Err())
		case <-time.After(clockSyncPoll):
		}
	}
}

const (
	swapFile = "/swapfile"
	// swapAside is where one that cannot be used waits until the new one is in use. The name is that of
	// this command alone, so whatever is there is left from one that was killed.
	swapAside   = swapFile + ".simple-panel-old"
	swapFree    = 4 << 30 // what has to be free on the disk before the file is made
	fstab       = "/etc/fstab"
	mkswap      = "/usr/sbin/mkswap"
	swapon      = "/usr/sbin/swapon"
	swapoff     = "/usr/sbin/swapoff"
	swapInFstab = swapFile + " none swap nofail 0 0\n" // the server also starts without it
)

// MakeSwap gives a server without swap a file for it.
func (a *Agent) MakeSwap(ctx context.Context, p rpc.Progress) (changed bool, err error) {
	active, err := a.activeSwap()
	if err != nil {
		return false, unchanged(err, "it cannot be told whether this server has swap: %v", err)
	}
	if len(active) > 0 && !slices.Contains(active, swapFile) {
		p("This server has swap already: " + strings.Join(active, ", "))
		return false, nil
	}
	table, err := readFile(a.at(fstab))
	if err != nil {
		return false, unchanged(err, "%v", err)
	}
	listed := false
	for line := range strings.Lines(string(table.data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != swapFile {
			continue
		}
		if len(fields) < 3 || fields[2] != "swap" || len(fields) > 3 && slices.Contains(strings.Split(fields[3], ","), "noauto") {
			return false, unchanged(nil, "%s has a line for %s with which it is not used after a restart of the server: %s\nTake that line out, and run this again", fstab, swapFile, strings.Join(fields, " "))
		}
		listed = true
	}
	if len(active) > 0 && listed {
		p("This server uses " + swapFile + " already, also after a restart")
		return false, nil
	}

	s := &steps{}
	if len(active) == 0 {
		if err := a.useSwapFile(ctx, s, p); err != nil {
			return false, s.failed(ctx, err, "%s", why(err))
		}
	}
	if !listed {
		p("Adding it to " + fstab + ", so that it is used after a restart as well")
		text := string(table.data)
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		var txn sysrun.Txn
		s.done(func(context.Context) error { return txn.Rollback() })
		if err := txn.WriteOwned(a.at(fstab), []byte(text+swapInFstab), table.mode, table.uid, table.gid); err != nil {
			return false, s.failed(ctx, err, "%v", err)
		}
	}
	if err := os.Remove(a.at(swapAside)); err == nil {
		p("The previous " + swapFile + " was deleted")
	} else if !errors.Is(err, fs.ErrNotExist) {
		p("Warning: the previous " + swapFile + " is now " + swapAside + ", and could not be deleted: " + err.Error())
	}
	p("This server has swap now, in " + swapFile)
	return true, nil
}

// activeSwap returns the files and devices that the kernel uses for swap.
func (a *Agent) activeSwap() (names []string, err error) {
	data, err := os.ReadFile(a.at("/proc/swaps"))
	if err != nil {
		return nil, err
	}
	for i, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); i > 0 && len(fields) > 0 {
			names = append(names, fields[0])
		}
	}
	return names, nil
}

// useSwapFile has the kernel use swapFile. One that is there already is used, but only if nobody but
// root can have opened it: whoever has could go on reading the memory of others in it. Any other one is
// made anew.
func (a *Agent) useSwapFile(ctx context.Context, s *steps, p rpc.Progress) error {
	turnOn := func() error {
		// Without Ctrl-C: whoever kills it does not know whether the kernel uses the file.
		if _, err := a.run.Run(context.WithoutCancel(ctx), sysrun.Cmd{Path: swapon, Args: []string{swapFile}}); err != nil {
			return withStderr(err)
		}
		s.done(func(ctx context.Context) error {
			_, err := a.run.Run(ctx, sysrun.Cmd{Path: swapoff, Args: []string{swapFile}})
			return withStderr(err)
		})
		return ctx.Err()
	}
	info, err := os.Lstat(a.at(swapFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case info.Mode() == 0o600 && a.ofRoot(info):
		p("Turning on " + swapFile + ", which is there already")
		err := turnOn()
		if err == nil || ctx.Err() != nil {
			return err
		}
		p("It cannot be used, so another one is made, and this one is deleted afterwards: " + why(err))
	default:
		p(swapFile + " is there already, but others than root could have opened it, so another one is made, and this one is deleted afterwards")
	}

	free, _, spaceErr := a.space(a.at("/"))
	if spaceErr != nil {
		return fmt.Errorf("it cannot be told how much of the disk is free: %w", spaceErr)
	}
	if free < swapFree {
		return fmt.Errorf("the disk with / has only %s left. %s takes 2 GB, and as much again has to stay free. Make room first", gigabytes(free), swapFile)
	}
	if info != nil {
		if err := os.Remove(a.at(swapAside)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Rename(a.at(swapFile), a.at(swapAside)); err != nil {
			return err
		}
		s.done(func(context.Context) error { return os.Rename(a.at(swapAside), a.at(swapFile)) })
	}
	p("Making " + swapFile + " with 2 GB")
	// If there is too little space, mkswap leaves a file that has taken all of it.
	s.done(func(context.Context) error {
		if err := os.Remove(a.at(swapFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	if _, err := a.run.Run(ctx, sysrun.Cmd{Path: mkswap, Args: []string{"--size", "2G", "--file", swapFile}}); err != nil {
		return withStderr(err)
	}
	return turnOn()
}

// ofRoot reports whether a file belongs to root, or in tests to whoever runs them.
func (a *Agent) ofRoot(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	uid, _ := a.owner(0, 0)
	return ok && int(st.Uid) == uid
}

func gigabytes(n uint64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// readFile returns a file as it is.
func readFile(path string) (f file, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return f, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return f, fmt.Errorf("%s: owner unknown", path)
	}
	data, err := os.ReadFile(path)
	return file{path: path, data: data, mode: info.Mode().Perm(), uid: int(st.Uid), gid: int(st.Gid)}, err
}

const (
	// databaseMemoryConf is a file of the owner, and comes after that of the panel. No update of anything
	// writes it.
	databaseMemoryConf = "/etc/mysql/mariadb.conf.d/95-buffer-pool.cnf"

	minDatabaseMemory   = 128 // MB, which is also what MariaDB has by default
	maxDatabaseMemory   = 70  // percent of the memory of the server
	databaseMemoryIntro = "# From \"simple-panel server mariadb-memory\". The panel never changes this file by itself. To go\n" +
		"# back, delete it and restart MariaDB.\n"
)

// poolSetting is a line of a configuration of MariaDB, which takes both kinds of dashes.
var poolSetting = regexp.MustCompile(`(?m)^[ \t]*innodb[_-]buffer[_-]pool[_-]size[ \t]*=.*$`)

// poolOption is the same among the options that MariaDB says it gets.
var poolOption = regexp.MustCompile(`--innodb[_-]buffer[_-]pool[_-]size=(\S+)`)

// SetDatabaseMemory gives MariaDB so many MB for its data, and restarts it.
func (a *Agent) SetDatabaseMemory(ctx context.Context, sizeMB int, p rpc.Progress) (changed bool, err error) {
	size := strconv.Itoa(sizeMB) + "M"
	total, _ := a.memoryMB()
	most := total * maxDatabaseMemory / 100
	switch {
	case sizeMB < minDatabaseMemory:
		return false, unchanged(nil, "%s is too little: MariaDB needs %dM at least, which is what it has by itself", size, minDatabaseMemory)
	case total == 0:
		return false, unchanged(nil, "it cannot be told how much memory this server has, so not whether %s is too much either", size)
	case sizeMB > most:
		return false, unchanged(nil, "%s is too much: this server has %dM, and the sites need memory as well. At most %dM are possible", size, total, most)
	}
	asking, cancel := context.WithTimeout(ctx, dbSetTimeout)
	defer cancel()
	numbers, unknown := a.askDatabaseMemory(asking)
	if unknown != "" {
		return false, unchanged(nil, "MariaDB has to run for this. %s", strings.TrimSuffix(unknown, "."))
	}
	has := func(present file, data string) bool {
		return string(present.data) == data && numbers.poolMB() == sizeMB
	}
	present, data, err := a.databaseMemoryFile(size)
	if err != nil {
		return false, unchanged(err, "%v", err)
	}
	if has(present, data) {
		p("MariaDB has " + size + " already")
		return false, nil
	}

	release, err := a.waitForMariaDB(ctx, p)
	if err != nil {
		return false, unchanged(err, "%s", why(err))
	}
	defer release()
	// That can have taken hours, and somebody may have changed the file since then.
	if present, data, err = a.databaseMemoryFile(size); err != nil {
		return false, unchanged(err, "%v", err)
	}
	s := &steps{}
	restarted := false
	s.done(func(ctx context.Context) error { // after the file is back
		if !restarted {
			return nil
		}
		p("Restarting MariaDB with its previous memory")
		return a.startDatabaseAgain(ctx)
	})
	p("Writing " + databaseMemoryConf)
	var txn sysrun.Txn
	s.done(func(context.Context) error { return txn.Rollback() })
	if err := txn.WriteOwned(present.path, []byte(data), present.mode, present.uid, present.gid); err != nil {
		return false, s.failed(ctx, err, "%v", err)
	}
	// A mistake in another file, which is there since long ago, would only show now.
	p("Testing the configuration of MariaDB")
	if err := a.testMariaDB(ctx); err != nil {
		return false, s.failed(ctx, err, "MariaDB was not restarted, because it would not start again: %s", why(err))
	}
	if other, err := a.otherPoolSize(ctx, size); err != nil {
		return false, s.failed(ctx, err, "it cannot be told which size MariaDB would take: %s", why(err))
	} else if other != "" {
		return false, s.failed(ctx, nil, "MariaDB was not restarted, because it would take another size: %s. Change it there, or take that line out and run this again", other)
	}
	p("Restarting MariaDB. For some seconds, sites have no database")
	restarted = true
	if err := a.startDatabaseAgain(ctx); err != nil {
		return false, s.failed(ctx, err, "MariaDB does not start with %s. What it says about that: sudo journalctl -u mariadb -n 50", size)
	}
	p("MariaDB runs, and can keep " + size + " of its data in the memory now")
	return true, nil
}

// databaseMemoryFile returns databaseMemoryConf as it is, or as it would be made, and what has to be in
// it. Whatever else somebody has written there stays.
func (a *Agent) databaseMemoryFile(size string) (present file, data string, err error) {
	setting := "innodb_buffer_pool_size = " + size
	present, err = readFile(a.at(databaseMemoryConf))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		uid, gid := a.owner(0, 0)
		present = file{path: a.at(databaseMemoryConf), mode: 0o644, uid: uid, gid: gid}
	case err != nil:
		return present, "", err
	case present.mode&0o004 == 0: // the test of the configuration runs as nobody
		return present, "", errors.New(databaseMemoryConf + " cannot be read by everybody, so it cannot be tested what MariaDB would take from it. If it holds no secret, run this first: sudo chmod 644 " + databaseMemoryConf)
	}
	text := string(present.data)
	switch {
	case poolSetting.MatchString(text):
		data = poolSetting.ReplaceAllLiteralString(text, setting)
	case strings.TrimSpace(text) != "":
		data = strings.TrimRight(text, "\n") + "\n[mariadbd]\n" + setting + "\n"
	default:
		data = databaseMemoryIntro + "[mariadbd]\n" + setting + "\n"
	}
	return present, data, nil
}

// waitForMariaDB waits until nothing needs MariaDB, for as long as somebody has the patience.
func (a *Agent) waitForMariaDB(ctx context.Context, p rpc.Progress) (release func(), err error) {
	if err := a.noPackageWork(); err != nil {
		return nil, err
	}
	release, what, err := a.holdMariaDB(ctx)
	if err == nil && what != "" {
		p("Waiting for MariaDB, because " + what + ". Ctrl-C ends the wait")
		release, err = a.acquire(ctx, databaseLock)
	}
	if err != nil {
		return nil, err
	}
	// The daily updates do not know this lock, and can have begun during the wait.
	if err := a.noPackageWork(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// noPackageWork is an error while packages are installed or removed.
func (a *Agent) noPackageWork() error {
	for _, path := range packageLocks {
		if locked, err := a.locked(path); err != nil {
			return err
		} else if locked {
			return errors.New("packages are being installed or removed right now, which can restart MariaDB as well. Run this again once that has ended")
		}
	}
	return nil
}

// otherPoolSize says where another size of the pool is set that counts more than ours, or returns "".
func (a *Agent) otherPoolSize(ctx context.Context, size string) (string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: mariadbProgram, Args: []string{"--print-defaults"}, As: &sysrun.Cred{UID: nobody, GID: nobody}})
	if err != nil {
		return "", withStderr(err)
	}
	all := poolOption.FindAllStringSubmatch(res.Stdout, -1)
	if len(all) == 0 {
		return "", errors.New("MariaDB does not read " + databaseMemoryConf)
	}
	last := all[len(all)-1][1]
	if last == size {
		return "", nil
	}
	// Files with a later name count more.
	paths, err := filepath.Glob(a.at(filepath.Join(filepath.Dir(databaseMemoryConf), "*.cnf")))
	if err != nil {
		return "", err
	}
	for _, path := range slices.Backward(paths) {
		if path <= a.at(databaseMemoryConf) {
			break
		}
		if data, err := os.ReadFile(path); err == nil && poolSetting.Match(data) {
			return last + " is set in " + filepath.Join(filepath.Dir(databaseMemoryConf), filepath.Base(path)), nil
		}
	}
	return last + " is set somewhere else", nil
}

// startDatabaseAgain restarts MariaDB and makes sure that it stays up. systemd counts how often a
// service is started, and would leave it stopped after five times within ten seconds.
func (a *Agent) startDatabaseAgain(ctx context.Context) error {
	if err := a.systemctl(ctx, "reset-failed", mariadbService); err != nil {
		return err
	}
	return a.restartCounted(ctx, mariadbService, databaseRestart, false, func(string) {})
}

const (
	// overcommitConf is a file of the owner. No update of anything writes it.
	overcommitConf  = "/etc/sysctl.d/95-overcommit.conf"
	overcommitLine  = "vm.overcommit_memory = 1"
	overcommitIntro = "# From \"simple-panel server overcommit\". The panel never changes this file by itself. To go back,\n" +
		"# delete it and restart the server.\n" +
		"# Redis writes its data to the disk with a second process that shares the memory of the first one.\n" +
		"# Otherwise Linux can refuse to start that one.\n"
)

// overcommit decides whether the kernel lets a program have more memory than there is: 0 is a guess of
// the kernel, 1 always, and 2 never.
var overcommit = kernelSetting{name: "vm.overcommit_memory", path: "/proc/sys/vm/overcommit_memory"}

// overcommitSetting is a line of a file for sysctl, which takes both kinds of names. A minus sign means
// that it is no error if there is no such setting.
var overcommitSetting = regexp.MustCompile(`(?m)^[ \t]*-?[ \t]*vm[./]overcommit_memory[ \t]*=[ \t]*(\S*)[ \t]*$`)

// sysctlDirs are those that systemd reads at the start of the server. Their files count in the order of
// their names, and one in an earlier directory replaces those with the same name in later ones.
var sysctlDirs = []string{"/etc/sysctl.d", "/run/sysctl.d", "/usr/local/lib/sysctl.d", "/usr/lib/sysctl.d"}

// SetOvercommit has the kernel start the second process with which Redis writes its data, however much
// memory the first one has.
func (a *Agent) SetOvercommit(_ context.Context, p rpc.Progress) (changed bool, err error) {
	before, ok, err := a.kernelValue(overcommit)
	switch {
	case err != nil || !ok:
		return false, unchanged(err, "it cannot be told what %s is now", overcommit.name)
	case before == 2:
		return false, unchanged(nil, "%s is 2, with which no program gets more memory than there is. Somebody has chosen that, so it stays", overcommit.name)
	}
	later, where, err := a.overcommitAfterRestart()
	if err != nil {
		return false, unchanged(err, "%v", err)
	}
	if later != "1" && filepath.Base(where) > filepath.Base(overcommitConf) {
		return false, unchanged(nil, "after a restart of the server, another file would count more: %s. Change it there, or take that line out and run this again", where)
	}
	if later == "1" && before == 1 {
		p("This is set already, also after a restart of the server")
		return false, nil
	}
	// Nothing here waits, so Ctrl-C comes either before all of it or after.
	s := &steps{}
	ctx := context.Background()
	if later != "1" { // otherwise a file has it already, and stays as it is
		if err := a.ensureDir(filepath.Dir(overcommitConf), 0o755, 0, 0); err != nil {
			return false, unchanged(err, "%v", err)
		}
		present, data, err := a.overcommitFile()
		if err != nil {
			return false, unchanged(err, "%v", err)
		}
		p("Writing " + overcommitConf)
		var txn sysrun.Txn
		s.done(func(context.Context) error { return txn.Rollback() })
		if err := txn.WriteOwned(present.path, []byte(data), present.mode, present.uid, present.gid); err != nil {
			return false, s.failed(ctx, err, "%v", err)
		}
	}
	if before != 1 {
		p("Setting " + overcommit.name + " to 1")
		if err := os.WriteFile(a.at(overcommit.path), []byte("1\n"), 0o644); err != nil {
			return false, s.failed(ctx, err, "%s cannot be set: %v", overcommit.name, err)
		}
	}
	p("Redis can write its data to the disk now, however much memory it uses, also after a restart of the server")
	return true, nil
}

// overcommitFile returns overcommitConf as it is, or as it would be made, and what has to be in it.
// Whatever else somebody has written there stays.
func (a *Agent) overcommitFile() (present file, data string, err error) {
	present, err = readFile(a.at(overcommitConf))
	if errors.Is(err, fs.ErrNotExist) {
		uid, gid := a.owner(0, 0)
		return file{path: a.at(overcommitConf), mode: 0o644, uid: uid, gid: gid}, overcommitIntro + overcommitLine + "\n", nil
	}
	if err != nil {
		return present, "", err
	}
	text := string(present.data)
	switch {
	case overcommitSetting.MatchString(text):
		data = overcommitSetting.ReplaceAllLiteralString(text, overcommitLine)
	case strings.TrimSpace(text) != "":
		data = strings.TrimRight(text, "\n") + "\n" + overcommitLine + "\n"
	default:
		data = overcommitIntro + overcommitLine + "\n"
	}
	return present, data, nil
}

// overcommitAfterRestart returns the value that the files give the setting at the start of the server, and
// the file that decides it. Both are empty if none has it.
func (a *Agent) overcommitAfterRestart() (value, where string, err error) {
	files := map[string]string{} // the one that counts, by its name
	for _, dir := range slices.Backward(sysctlDirs) {
		paths, err := filepath.Glob(filepath.Join(a.at(dir), "*.conf"))
		if err != nil {
			return "", "", err
		}
		for _, path := range paths {
			files[filepath.Base(path)] = filepath.Join(dir, filepath.Base(path))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		data, err := os.ReadFile(a.at(files[name]))
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // a link that leads to nothing sets nothing
			return "", "", err
		}
		if all := overcommitSetting.FindAllSubmatch(data, -1); len(all) > 0 {
			value, where = string(all[len(all)-1][1]), files[name]
		}
	}
	return value, where, nil
}
