//go:build vm

package vm

import (
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	owner    = "owner" // of the server, with sudo
	poolFile = "/etc/mysql/mariadb.conf.d/95-buffer-pool.cnf"
	swapLine = "/swapfile none swap nofail 0 0"

	overcommitFile = "/etc/sysctl.d/95-overcommit.conf"
	accountsFile   = "/etc/login.defs"
)

// advised returns what the page of the server recommends, and the command of each.
func (b *browser) advised(t *testing.T) (keys []string, commands map[string]string) {
	t.Helper()
	began := time.Now()
	page := b.get(t, "/server")
	if took := time.Since(began); page.status != 200 || took > 4*time.Second {
		t.Errorf("the page: %d after %s", page.status, took)
	}
	for _, m := range regexp.MustCompile(`id="advice-of-([a-z-]+)"`).FindAllStringSubmatch(page.body, -1) {
		keys = append(keys, m[1])
	}
	commands = map[string]string{}
	for _, m := range regexp.MustCompile(`<code class="[^"]*" id="command-([a-z-]+)">([^<]*)</code>`).FindAllStringSubmatch(page.body, -1) {
		commands[m[1]] = html.UnescapeString(m[2])
	}
	return keys, commands
}

// wantAdvised returns the command of each recommendation, which have to be these.
func (b *browser) wantAdvised(t *testing.T, when string, want ...string) map[string]string {
	t.Helper()
	keys, commands := b.advised(t)
	if !slices.Equal(keys, want) {
		t.Fatalf("%s: the page recommends %q, want %q", when, keys, want)
	}
	return commands
}

// hideAdviceAboutMails is for the rest of a test: these servers send no mails, so it would be there all the time. So is that about
// passwords over SSH, which depends on the image of the machine.
func (b *browser) hideAdviceAboutMails(t *testing.T) {
	t.Helper()
	keys, commands := b.advised(t)
	if !slices.Contains(keys, "notifications") || commands["notifications"] != "sudo simple-panel notify setup" {
		t.Errorf("without mails: %q, %q", keys, commands)
	}
	if hidden := b.post(t, "/server/advice/hide", url.Values{"key": {"notifications"}, "state": {"none"}}); hidden.status != http.StatusSeeOther {
		t.Fatalf("hide it: %d %s", hidden.status, hidden.body)
	}
	if slices.Contains(keys, "ssh-passwords") {
		if hidden := b.post(t, "/server/advice/hide", url.Values{"key": {"ssh-passwords"}, "state": {"accepted"}}); hidden.status != http.StatusSeeOther {
			t.Fatalf("hide that about SSH: %d %s", hidden.status, hidden.body)
		}
	}
}

// asOwner runs a command, which has to succeed, and once more, which must not change anything.
func asOwner(t *testing.T, command string) {
	t.Helper()
	if out, err := pasted(t, command); err != nil || strings.Contains(out, "Nothing was changed") {
		t.Fatalf("%v", err)
	}
	before := adviceFiles(t)
	if out, err := pasted(t, command); err != nil || !strings.Contains(out, "Nothing was changed.") || adviceFiles(t) != before {
		t.Errorf("the second time: %v, %s", err, adviceFiles(t))
	}
}

// failsAsOwner runs a command that has to fail and say that everything is as before.
func failsAsOwner(t *testing.T, why, command, says string) {
	t.Helper()
	out, err := pasted(t, command)
	if err == nil || !strings.Contains(out, "Nothing was changed") && !strings.Contains(out, "Everything was taken back") || !strings.Contains(out, says) {
		t.Errorf("%s: %v", why, err)
	}
}

// pasted runs a command as somebody does who pastes it, with a umask that hides new files.
func pasted(t *testing.T, command string) (string, error) {
	t.Helper()
	cmd := exec.Command("/usr/bin/sudo", "-i", "-u", owner, "/bin/bash", "-s")
	cmd.Stdin = strings.NewReader("umask 077\n" + command + "\n")
	out, err := cmd.CombinedOutput()
	t.Logf("$ %s\n%s", command, out)
	return string(out), err
}

// adviceFiles has all that the commands write but the swap.
func adviceFiles(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	for _, path := range []string{"/etc/fstab", poolFile, overcommitFile, accountsFile} {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		all.Write(data)
	}
	return all.String()
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// unsynchronized makes the kernel forget that something has set the clock, as after a day without it.
func unsynchronized(t *testing.T) {
	t.Helper()
	tx := unix.Timex{Modes: unix.ADJ_STATUS | unix.ADJ_MAXERROR, Status: unix.STA_UNSYNC, Maxerror: 16e6} // microseconds
	if _, err := unix.Adjtimex(&tx); err != nil {
		t.Fatal(err)
	}
}

func TestEveryRecommendationCanBeFollowed(t *testing.T) {
	needWebBase(t)
	if _, err := os.Stat(rebootFile); err == nil {
		// Another account: the panel keeps those from before.
		paths, _ := filepath.Glob(devDB + "*")
		for _, path := range paths {
			os.Remove(path)
		}
		b := signedInPanel(t)
		b.hideAdviceAboutMails(t)
		checkFollowedAdvice(t, b)
		return
	}
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "--groups", "sudo", owner)
	write(t, "/etc/sudoers.d/owner", owner+" ALL=(ALL) NOPASSWD: ALL\n")
	idleDailyApt(t) // MariaDB is not restarted while packages are being installed
	b := signedInPanel(t)
	b.hideAdviceAboutMails(t)
	waitForClock(t)

	checkNumbersAdvice(t, b)
	checkSwapAdvice(t, b)
	checkPoolAdvice(t, b)
	checkClockAdvice(t, b)
	checkUnknownSettings(t, b)
	write(t, rebootFile, "")
}

// checkNumbersAdvice has new accounts stay below the numbers of sites. The one about the swap is there as well by then.
func checkNumbersAdvice(t *testing.T, b *browser) {
	t.Helper()
	command := b.wantAdvised(t, "the numbers of Debian", "swap", "user-numbers")["user-numbers"]
	wantPage(t, "dashboard", b.get(t, "/"), "2 recommendations")
	before := adviceFiles(t)
	output(t, "/usr/bin/chattr", "+i", accountsFile)
	failsAsOwner(t, accountsFile+" cannot be written", command, "not permitted")
	output(t, "/usr/bin/chattr", "-i", accountsFile)
	if after := adviceFiles(t); after != before {
		t.Errorf("after a failure: %s", after)
	}
	asOwner(t, command)
	checkNumbersOfAccounts(t)
	b.wantAdvised(t, "new accounts stay below those of sites", "swap")
	wantPage(t, "audit log", b.get(t, "/server/audit"), "server.user-numbers")
}

// checkNumbersOfAccounts looks at what useradd and groupadd read.
func checkNumbersOfAccounts(t *testing.T) {
	t.Helper()
	info, err := os.Stat(accountsFile)
	if err != nil || info.Mode() != 0o644 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Errorf("%v, %v", info, err)
	}
	for _, name := range []string{"UID_MAX", "GID_MAX"} {
		lines := regexp.MustCompile(`(?m)^`+name+`\s.*$`).FindAllString(string(readOptional(accountsFile)), -1)
		if len(lines) != 1 || strings.Fields(lines[0])[1] != "19999" {
			t.Errorf("%s: %q", accountsFile, lines)
		}
	}
}

func checkSwapAdvice(t *testing.T, b *browser) {
	t.Helper()
	// A disk without the space.
	disk := func() (free uint64) {
		var st syscall.Statfs_t
		if err := syscall.Statfs("/", &st); err != nil {
			t.Fatal(err)
		}
		return st.Bavail * uint64(st.Bsize)
	}
	output(t, "/usr/bin/fallocate", "--length", fmt.Sprint(disk()-4<<30), "/root/filler")
	if commands := b.wantAdvised(t, "a full disk", "swap"); len(commands) > 0 {
		t.Errorf("a command that fills the disk: %q", commands)
	}
	wantPage(t, "a full disk", b.get(t, "/server"), "GB left. The command is here once 6 GB are free.")
	os.Remove("/root/filler")

	fstab, err := os.ReadFile("/etc/fstab")
	if err != nil {
		t.Fatal(err)
	}
	command := b.wantAdvised(t, "no swap", "swap")["swap"]
	wantPage(t, "dashboard", b.get(t, "/"), "1 recommendation")
	checkSwapFailures(t, command, disk)

	// What an attempt has left that was cut off, and a last line of fstab without an end.
	output(t, "/usr/bin/truncate", "--size=100M", "/swapfile")
	output(t, "/usr/bin/chmod", "600", "/swapfile")
	write(t, "/etc/fstab", strings.TrimRight(string(fstab), "\n"))

	check := func(when string) {
		t.Helper()
		swaps := output(t, "/usr/sbin/swapon", "--show=NAME,SIZE", "--noheadings", "--bytes")
		if fields := strings.Fields(swaps); len(fields) != 2 || fields[0] != "/swapfile" || fields[1] != "2147479552" {
			t.Errorf("%s: swap %q", when, swaps)
		}
		now, err := os.ReadFile("/etc/fstab")
		if err != nil || strings.Count(string(now), swapLine+"\n") != 1 || !strings.HasPrefix(string(now), strings.TrimRight(string(fstab), "\n")+"\n") {
			t.Errorf("%s: fstab %q, %v", when, now, err)
		}
		if out, err := exec.Command("/usr/bin/findmnt", "--verify").CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", when, err, out)
		}
		if info, err := os.Stat("/swapfile"); err != nil || info.Mode() != 0o600 || info.Sys().(*syscall.Stat_t).Uid != 0 {
			t.Errorf("%s: %v, %v", when, info, err)
		}
	}
	asOwner(t, command)
	check("made")
	b.wantAdvised(t, "with swap")
	before := adviceFiles(t)
	// Turned off, but still there: that needs no space, and there is less than 6 GB now.
	output(t, "/usr/sbin/swapoff", "/swapfile")
	inode := output(t, "/usr/bin/stat", "--format=%i", "/swapfile")
	asOwner(t, b.wantAdvised(t, "turned off", "swap")["swap"])
	check("turned off before")
	if now := output(t, "/usr/bin/stat", "--format=%i", "/swapfile"); now != inode {
		t.Error("another file was made")
	}
	// Every site could have opened this one, and go on reading it.
	output(t, "/usr/sbin/swapoff", "/swapfile")
	output(t, "/usr/bin/chmod", "644", "/swapfile")
	asOwner(t, command)
	check("readable for everybody")
	if now := output(t, "/usr/bin/stat", "--format=%i", "/swapfile"); now == inode {
		t.Error("a file that others may have opened is used")
	}
	if after := adviceFiles(t); after != before {
		t.Errorf("fstab was\n%s\nand is\n%s", before, after)
	}
	wantPage(t, "audit log", b.get(t, "/server/audit"), "server.swap")
}

// checkSwapFailures has the command fail half way. The server has to be as before.
func checkSwapFailures(t *testing.T, command string, free func() uint64) {
	t.Helper()
	fails := func(why, says string) {
		t.Helper()
		before, space := adviceFiles(t), free()
		failsAsOwner(t, why, command, says)
		os.Remove("/root/more")
		if now := free(); now+64<<20 < space {
			t.Errorf("%s: %d bytes were free, and now %d", why, space, now)
		}
		if swaps := output(t, "/usr/sbin/swapon", "--show", "--noheadings"); swaps != "" {
			t.Errorf("%s: swap %q", why, swaps)
		}
		if after := adviceFiles(t); after != before {
			t.Errorf("%s: %q", why, after)
		}
		for _, path := range []string{"/swapfile", "/swapfile.old", "/etc/fstab.new"} {
			if _, err := os.Lstat(path); err == nil {
				t.Errorf("%s: %s is left", why, path)
			}
		}
	}
	output(t, "/usr/bin/fallocate", "--length", fmt.Sprint(free()-1<<30), "/root/filler")
	fails("the disk is full by now", "Make room first")
	os.Remove("/root/filler")
	// The space goes between the look at it and mkswap, which then takes all that is left.
	const program = "/usr/sbin/mkswap"
	if err := os.Rename(program, program+".real"); err != nil {
		t.Fatal(err)
	}
	if err := sysruntest.WriteProgram(program, fmt.Appendf(nil, "#!/bin/sh\nfallocate --length %d /root/more\nexec %s.real \"$@\"\n", free()-1<<30, program), 0o755); err != nil {
		t.Fatal(err)
	}
	fails("the disk is full suddenly", "No space left on device")
	if err := os.Rename(program+".real", program); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/chattr", "+i", "/etc/fstab")
	fails("fstab cannot be written", "not permitted")
	output(t, "/usr/bin/chattr", "-i", "/etc/fstab")
}

func poolMB(t *testing.T) string {
	t.Helper()
	return sql(t, "SELECT @@innodb_buffer_pool_size DIV 1048576")
}

func checkPoolAdvice(t *testing.T, b *browser) {
	t.Helper()
	// A file of the panel, which must not win.
	write(t, "/etc/mysql/mariadb.conf.d/90-simple-panel.cnf", "[mariadbd]\nmax_connections = 400\ninnodb_buffer_pool_size = 64M\n")
	output(t, "/usr/bin/systemctl", "restart", "mariadb.service")
	sql(t, "CREATE DATABASE filler; CREATE TABLE filler.big (id INT AUTO_INCREMENT PRIMARY KEY, a LONGBLOB) ENGINE=InnoDB")
	sql(t, "USE filler; INSERT INTO big (a) SELECT REPEAT(UUID(), 3000) FROM seq_1_to_3000")
	within(t, time.Minute, "MariaDB counts its data", func() bool {
		s, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		return s.Database != nil && s.Database.DataMB > 300
	})
	command := b.wantAdvised(t, "much data", "buffer-pool")["buffer-pool"]
	if !strings.HasSuffix(command, " mariadb-memory 384M") { // a quarter of 2 GB, in steps
		t.Fatal(command)
	}
	checkPoolFailures(t, command)
	os.Remove("/run/simple-panel-mariadb.lock") // as after a start of the server

	// Something needs MariaDB, such as a backup. The restart comes after that.
	busy := exec.Command("/usr/bin/flock", "--shared", "/run/simple-panel-mariadb.lock", "/usr/bin/sleep", "6")
	if err := busy.Start(); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	time.Sleep(time.Second)
	asOwner(t, command)
	if took := time.Since(began); took < 6*time.Second {
		t.Errorf("MariaDB was restarted after %s, while something needed it", took)
	}
	if err := busy.Wait(); err != nil {
		t.Error(err)
	}
	if got := poolMB(t); got != "384" {
		t.Errorf("the pool has %s MB", got)
	}
	b.wantAdvised(t, "a larger pool")
	if info, err := os.Stat(poolFile); err != nil || info.Mode() != 0o644 {
		t.Errorf("%v, %v", info, err)
	}
	// More often than systemd would start it.
	for _, size := range []string{"256M", "300M", "256M", "300M", "256M", "300M"} {
		if out, err := pasted(t, "sudo simple-panel server mariadb-memory "+size); err != nil || poolMB(t)+"M" != size {
			t.Errorf("%s: %v %s", size, err, out)
		}
	}
	most := memoryMB(t) * 70 / 100 // the rest is for the sites
	failsAsOwner(t, "too much", fmt.Sprintf("sudo simple-panel server mariadb-memory %dM", most+1), fmt.Sprintf("At most %dM are possible", most))

	// Much more than the server should give away.
	write(t, poolFile, "[mariadbd]\ninnodb_buffer_pool_size = 1300M\n")
	output(t, "/usr/bin/systemctl", "restart", "mariadb.service")
	asOwner(t, b.wantAdvised(t, "a large pool", "buffer-pool")["buffer-pool"])
	b.wantAdvised(t, "a smaller pool")
	if got := poolMB(t); got != "384" {
		t.Errorf("the pool has %s MB", got)
	}

	// Its packages leave the file alone. They restart MariaDB as well, which systemd allows only so often.
	before := adviceFiles(t)
	output(t, "/usr/bin/systemctl", "reset-failed", "mariadb.service")
	aptGet(t, "install", "--reinstall", "mariadb-server", "mariadb-common")
	if after := adviceFiles(t); after != before || poolMB(t) != "384" {
		t.Errorf("after an update: %s MB, %s", poolMB(t), after)
	}
}

// memoryMB is all the memory of this machine, as the agent counts it.
func memoryMB(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("/proc/meminfo")
	kB := 0
	if _, scanned := fmt.Sscanf(string(data), "MemTotal: %d kB", &kB); err != nil || scanned != nil || kB <= 0 {
		t.Fatalf("cannot read how much memory there is: %v, %v", err, scanned)
	}
	return kB / 1024
}

// checkPoolFailures has the command fail half way. MariaDB has to go on as before, with or without a
// file of the owner.
func checkPoolFailures(t *testing.T, command string) {
	t.Helper()
	dir := filepath.Dir(poolFile)
	fails := func(why, says string, restarts bool) {
		t.Helper()
		started := func() string { return property(t, "mariadb.service", "ActiveEnterTimestampMonotonic") }
		names := func() string { return output(t, "/usr/bin/ls", "-l", "--time-style=+", dir) }
		before, pool, since, files := adviceFiles(t), poolMB(t), started(), names()
		failsAsOwner(t, why, command, says)
		if after := adviceFiles(t); after != before || names() != files {
			t.Errorf("%s: %q\n%s", why, after, names())
		}
		if state := property(t, "mariadb.service", "ActiveState"); state != "active" || poolMB(t) != pool || (started() != since) != restarts {
			t.Errorf("%s: MariaDB is %s with %s MB, and was started at %s and %s", why, state, poolMB(t), since, started())
		}
	}
	for _, own := range []bool{false, true} {
		if own {
			write(t, poolFile, "[mariadbd]\ninnodb_buffer_pool_size = 160M\n")
			output(t, "/usr/bin/systemctl", "restart", "mariadb.service")
		}
		// A mistake that MariaDB has not read yet.
		mistake := filepath.Join(dir, "70-mine.cnf")
		write(t, mistake, "[mariadbd]\nno_such_option = 1\n")
		fails("a mistake in another file", "no_such_option", false)
		os.Remove(mistake)

		later := filepath.Join(dir, "99-mine.cnf")
		write(t, later, "[mariadbd]\ninnodb_buffer_pool_size = 200M\n")
		fails("another file counts more", "200M is set in "+later, false)
		os.Remove(later)

		// It passes the test, and does not start nevertheless.
		const refuse = "/run/systemd/system/mariadb.service.d/refuse.conf"
		if err := os.MkdirAll(filepath.Dir(refuse), 0o755); err != nil {
			t.Fatal(err)
		}
		const script = "/usr/local/bin/sp-test-refuse"
		if err := sysruntest.WriteProgram(script, []byte("#!/bin/sh\n! grep -q 384M "+poolFile+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, refuse, "[Service]\nExecStartPre="+script+"\n")
		output(t, "/usr/bin/systemctl", "daemon-reload")
		fails("MariaDB does not start", "MariaDB does not start with 384M", true)
		os.Remove(refuse)
		output(t, "/usr/bin/systemctl", "daemon-reload")

		output(t, "/usr/bin/cp", "-a", dir, "/root/conf")
		output(t, "/usr/bin/mount", "-t", "tmpfs", "-o", "size=64k", "tmpfs", dir)
		output(t, "/usr/bin/cp", "-a", "/root/conf/.", dir)
		exec.Command("/usr/bin/dd", "if=/dev/zero", "of="+dir+"/filler", "bs=1k").Run() // until it is full
		fails("a full disk", "no space left on device", false)
		output(t, "/usr/bin/umount", dir)
		os.RemoveAll("/root/conf")
	}
	os.Remove(poolFile)
	output(t, "/usr/bin/systemctl", "restart", "mariadb.service")
}

func checkClockAdvice(t *testing.T, b *browser) {
	t.Helper()
	follow := func(when string) {
		t.Helper()
		unsynchronized(t)
		command := b.wantAdvised(t, when, "clock")["clock"]
		wantPage(t, "dashboard, "+when, b.get(t, "/"), "The clock of this server is not synchronized", `href="/server#advice-title"`)
		asOwner(t, command)
		b.wantAdvised(t, "after: "+when)
	}
	output(t, "/usr/bin/timedatectl", "set-ntp", "false")
	unsynchronized(t)
	if s, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{}); err != nil || s.ClockKnown {
		t.Logf("right after a start of the server: %+v, %v", s, err)
	}
	within(t, 6*time.Minute, "the server is no longer a new one", func() bool {
		s, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{})
		return err == nil && s.ClockKnown // one answer of many can fail, and says nothing about the time
	})
	follow("turned off")
	aptGet(t, "purge", "systemd-timesyncd")
	output(t, "/usr/bin/systemctl", "restart", "systemd-timedated.service") // which knows of none then
	follow("nothing sets the clock")
	if state := property(t, "systemd-timesyncd.service", "ActiveState"); state != "active" {
		t.Errorf("systemd-timesyncd is %s", state)
	}
	// Whoever has chosen another program keeps it.
	output(t, "/usr/bin/timedatectl", "show")
	aptGet(t, "install", "chrony")
	output(t, "/usr/bin/systemctl", "disable", "--now", "chrony.service") // systemd-timedated does not know it yet
	follow("chrony is turned off")
	if state := property(t, "chrony.service", "ActiveState"); state != "active" {
		t.Errorf("chrony is %s", state)
	}
	// Also if he has turned it off for good: then nothing is installed in its place.
	output(t, "/usr/bin/systemctl", "mask", "--now", "chrony.service")
	unsynchronized(t)
	failsAsOwner(t, "chrony is masked", b.wantAdvised(t, "chrony is masked", "clock")["clock"], "sudo systemctl unmask chrony.service")
	output(t, "/usr/bin/systemctl", "unmask", "chrony.service")
	follow("chrony is not masked any more")
}

// What cannot be read is named, never in order, and does not hold up the page.
func checkUnknownSettings(t *testing.T, b *browser) {
	t.Helper()
	unknown := func(when string, want ...string) {
		t.Helper()
		b.wantAdvised(t, when)
		for _, path := range []string{"/server", "/"} {
			page := b.get(t, path)
			wantPage(t, when+", "+path, page, append(want, "could not be checked")...)
			if strings.Contains(page.body, "None right now.") || strings.Contains(page.body, "is in order.") {
				t.Errorf("%s, %s: in order", when, path)
			}
		}
	}
	pid := property(t, "mariadb.service", "MainPID")
	output(t, "/usr/bin/kill", "-STOP", pid)
	unknown("MariaDB hangs", "the memory of MariaDB", "MariaDB did not answer in time.")
	output(t, "/usr/bin/kill", "-CONT", pid)
	output(t, "/usr/bin/systemctl", "stop", "mariadb.service")
	unknown("MariaDB is stopped", "the memory of MariaDB", "It may not be running.")
	output(t, "/usr/bin/systemctl", "start", "mariadb.service")
	if err := os.Rename("/usr/bin/timedatectl", "/usr/bin/timedatectl.away"); err != nil {
		t.Fatal(err)
	}
	unknown("no timedatectl", "whether the clock is right")
	if err := os.Rename("/usr/bin/timedatectl.away", "/usr/bin/timedatectl"); err != nil {
		t.Fatal(err)
	}
	b.wantAdvised(t, "all is back")
}

// checkFollowedAdvice runs after a restart of the server.
func checkFollowedAdvice(t *testing.T, b *browser) {
	t.Helper()
	defer holdDailyApt(t)()
	waitForClock(t)
	b.wantAdvised(t, "after the restart")
	// Right after a start not everything is known yet, on a slow machine for longer. The log says what that was.
	var page answer
	said := ""
	known := becomes(3*time.Minute, func() bool {
		page = b.get(t, "/server")
		unknown := strings.Join(regexp.MustCompile(`This could not be checked: [^<]*`).FindAllString(page.body, -1), "; ")
		if unknown != said {
			t.Logf("after the restart: %s", unknown)
			said = unknown
		}
		return strings.Contains(page.body, "None right now.")
	})
	if !known {
		t.Errorf("after the restart, the page does not know enough: status %d, %s", page.status, said)
	}
	wantPage(t, "after the restart", page,
		"<dt>Time zone</dt><dd>"+strings.TrimSpace(output(t, "/usr/bin/timedatectl", "show", "--property=Timezone", "--value"))+" (")
	if swaps := output(t, "/usr/sbin/swapon", "--show=NAME", "--noheadings"); strings.TrimSpace(swaps) != "/swapfile" {
		t.Errorf("swap %q", swaps)
	}
	if got := poolMB(t); got != "384" {
		t.Errorf("the pool has %s MB", got)
	}
	checkNumbersOfAccounts(t)
	for _, unit := range []string{"mariadb.service", "chrony.service", "nginx.service", "swapfile.swap"} {
		if state := property(t, unit, "ActiveState"); state != "active" {
			t.Errorf("%s is %s", unit, state)
		}
	}
	if failed := strings.TrimSpace(output(t, "/usr/bin/systemctl", "--failed", "--no-legend", "--plain")); failed != "" {
		t.Errorf("failed: %s", failed)
	}
}
