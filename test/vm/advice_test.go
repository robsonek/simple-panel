//go:build vm

package vm

import (
	"html"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
)

const (
	owner        = "owner" // of the server, with sudo
	accountsFile = "/etc/login.defs"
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

// adviceFiles has all that the commands write.
func adviceFiles(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(accountsFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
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
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "--groups", "sudo", owner)
	write(t, "/etc/sudoers.d/owner", owner+" ALL=(ALL) NOPASSWD: ALL\n")
	b := signedInPanel(t)
	b.hideAdviceAboutMails(t)
	waitForClock(t)
	checkNumbersAdvice(t, b)
	checkClockWarning(t, b)
}

// checkNumbersAdvice has new accounts stay below the numbers of sites.
func checkNumbersAdvice(t *testing.T, b *browser) {
	t.Helper()
	command := b.wantAdvised(t, "the numbers of Debian", "user-numbers")["user-numbers"]
	wantPage(t, "dashboard", b.get(t, "/"), "1 recommendation")
	before := adviceFiles(t)
	output(t, "/usr/bin/chattr", "+i", accountsFile)
	failsAsOwner(t, accountsFile+" cannot be written", command, "not permitted")
	output(t, "/usr/bin/chattr", "-i", accountsFile)
	if after := adviceFiles(t); after != before {
		t.Errorf("after a failure: %s", after)
	}
	asOwner(t, command)
	checkNumbersOfAccounts(t)
	b.wantAdvised(t, "new accounts stay below those of sites")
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

// checkClockWarning: a clock that nothing sets is a warning, and no recommendation.
func checkClockWarning(t *testing.T, b *browser) {
	t.Helper()
	output(t, "/usr/bin/timedatectl", "set-ntp", "false")
	unsynchronized(t)
	within(t, 6*time.Minute, "the server is no longer a new one", func() bool {
		s, err := call[api.ServerSettings](t, api.OpServerSettings, struct{}{})
		return err == nil && s.ClockKnown // one answer of many can fail, and says nothing about the time
	})
	b.wantAdvised(t, "without a clock")
	for _, path := range []string{"/", "/server"} {
		wantPage(t, path, b.get(t, path), "The clock of this server is not synchronized")
	}
	wantPage(t, "server page", b.get(t, "/server"), "sudo simple-panel setup")
	output(t, "/usr/bin/timedatectl", "set-ntp", "true")
	waitForClock(t)
	if page := b.get(t, "/server"); strings.Contains(page.body, "is not synchronized") {
		t.Error("the warning stays")
	}
}

// wantSetUpMachine looks at what the setup sets for the sites besides its files.
func wantSetUpMachine(t *testing.T, when string) {
	t.Helper()
	const swapLine = "/swapfile none swap nofail 0 0\n"
	if fields := strings.Fields(output(t, "/usr/sbin/swapon", "--show=NAME,SIZE", "--noheadings", "--bytes")); len(fields) != 2 || fields[0] != "/swapfile" || fields[1] != "2147479552" {
		t.Errorf("%s: swap %q", when, fields)
	}
	if table := string(readOptional("/etc/fstab")); strings.Count(table, swapLine) != 1 {
		t.Errorf("%s: fstab %q", when, table)
	}
	if out, err := exec.Command("/usr/bin/findmnt", "--verify").CombinedOutput(); err != nil {
		t.Errorf("%s: %v\n%s", when, err, out)
	}
	if info, err := os.Stat("/swapfile"); err != nil || info.Mode() != 0o600 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Errorf("%s: %v, %v", when, info, err)
	}
	if ntp := strings.TrimSpace(output(t, "/usr/bin/timedatectl", "show", "--property=NTP", "--value")); ntp != "yes" {
		t.Errorf("%s: nothing sets the clock: %s", when, ntp)
	}
	if value := strings.TrimSpace(string(readOptional("/proc/sys/vm/overcommit_memory"))); value != "1" {
		t.Errorf("%s: vm.overcommit_memory is %s", when, value)
	}
	conf := regexp.MustCompile(`innodb_buffer_pool_size = (\d+)M`).FindStringSubmatch(string(readOptional("/etc/mysql/mariadb.conf.d/90-simple-panel.cnf")))
	if pool := sql(t, "SELECT @@innodb_buffer_pool_size DIV 1048576"); conf == nil || pool != conf[1] {
		t.Errorf("%s: MariaDB has %s MB for its data, and its file says %q", when, pool, conf)
	}
}
