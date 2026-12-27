//go:build vm

package vm

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/notify/mailtest"
)

const (
	mailName   = "mail.example.com"
	mailUser   = "panel@example.com"
	mailSecret = "canary-of-the-mail-server"
	mailOwner  = "ola@example.com"
)

// mailServer starts a mail server on this computer that the system trusts, under a name of its own.
func mailServer(t *testing.T, port int) *mailtest.Server {
	t.Helper()
	if hosts := readOptional("/etc/hosts"); !strings.Contains(string(hosts), mailName) {
		appendTo(t, "/etc/hosts", "127.0.0.1 "+mailName+"\n")
	}
	s, err := mailtest.Start("127.0.0.1:"+strconv.Itoa(port), mailtest.How{Name: mailName, Auth: "PLAIN LOGIN", User: mailUser, Password: mailSecret, Implicit: port == 465})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	write(t, "/usr/local/share/ca-certificates/sp-test-mail-"+strconv.Itoa(port)+".crt", string(s.CA()))
	output(t, "/usr/sbin/update-ca-certificates", "--fresh")
	return s
}

func subjects(s *mailtest.Server) (all []string) {
	name, _ := os.Hostname()
	for _, m := range s.Mails() {
		all = append(all, strings.TrimPrefix(m.Subject(), "["+name+"] "))
	}
	return all
}

// looksAfter lets so much time pass for the sender, and has it look.
func looksAfter(t *testing.T, passed time.Duration) {
	t.Helper()
	var m map[string]any
	if data := readOptional(notify.MemoryPath); len(data) > 0 {
		d := json.NewDecoder(strings.NewReader(string(data)))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			t.Fatal(err)
		}
		at, err := m["At"].(json.Number).Int64()
		if err != nil {
			t.Fatal(err)
		}
		m["At"] = at - passed.Nanoseconds()
		if data, err = json.Marshal(m); err != nil {
			t.Fatal(err)
		}
		write(t, notify.MemoryPath, string(data)) // it keeps its owner
	}
	output(t, "/usr/bin/systemctl", "start", notify.Service)
}

// looks has it look n times, five minutes after each other.
func looks(t *testing.T, n int) {
	t.Helper()
	for range n {
		looksAfter(t, 5*time.Minute)
	}
}

func wantMails(t *testing.T, what string, s *mailtest.Server, want ...string) {
	t.Helper()
	got := subjects(s)
	ok := len(got) == len(want)
	for i := range min(len(got), len(want)) {
		ok = ok && strings.HasPrefix(got[i], want[i])
	}
	if !ok {
		var text string
		if mails := s.Mails(); len(mails) > 0 {
			_, text, _ = mails[len(mails)-1].Read()
		}
		t.Fatalf("%s: mails %q, want %q; the last one:\n%s\n%s", what, got, want, text, journalOf(t, notify.Service))
	}
}

func setsUpMails(t *testing.T, password string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("/usr/bin/simple-panel", append([]string{"notify", "setup", "--non-interactive", "--smtp-host", mailName, "--smtp-user", mailUser, "--password-file", "-", "--to", mailOwner}, args...)...)
	cmd.Stdin = strings.NewReader(password + "\n")
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), password) {
		t.Errorf("the password is in what the command says: %s", out)
	}
	return string(out), err
}

func credOf(t *testing.T, name string) syscall.Credential {
	t.Helper()
	u, err := user.Lookup(name)
	if err != nil {
		t.Fatal(err)
	}
	uid, uidErr := strconv.Atoi(u.Uid)
	gid, gidErr := strconv.Atoi(u.Gid)
	if err := errors.Join(uidErr, gidErr); err != nil {
		t.Fatal(err)
	}
	return syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
}

// TestUpgradeFrom040WithMails: a server of version 0.4.0 gets this one, sends no mail until somebody wants that, and then
// one for each thing, over a restart as well. run.sh restarts it in between.
func TestUpgradeFrom040WithMails(t *testing.T) {
	if _, err := os.Stat(rebootFile); err == nil {
		if err := os.Remove(rebootFile); err != nil {
			t.Fatal(err)
		}
		mailsAfterARestart(t)
		return
	}
	b := setUpBy(t, "0.4.0")
	spec := phpSpec(t, "shop.test", setupPHP)
	b.jobSucceeds(t, "site", b.post(t, "/sites", map[string][]string{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	installDeb(t, newDeb)
	within(t, 2*time.Minute, "the panel runs again", func() bool { return asksAsRoot(t).code != 2 })
	for _, unit := range []string{notify.Timer, "simple-panel-look.socket", notify.Service} {
		if state := property(t, unit, "ActiveState"); state != "inactive" {
			t.Errorf("after the update, %s is %s", unit, state)
		}
	}
	if out, err := simplePanel("notify", "show"); err == nil || !strings.Contains(out, "sudo simple-panel notify setup") {
		t.Errorf("notify show: %v, %s", err, out)
	}
	if page := b.get(t, "/server"); !strings.Contains(page.body, "Nobody gets a mail when something needs you") {
		t.Error("nobody recommends mails")
	}

	s := mailServer(t, 587)
	if out, err := setsUpMails(t, "wrong"); err == nil || !strings.Contains(out, "does not accept the user with this password") || !strings.Contains(out, "Nothing was changed") {
		t.Errorf("a wrong password: %v, %s", err, out)
	}
	if exists(notify.SettingsPath)() {
		t.Error("the settings were saved although the test mail did not go out")
	}
	out, err := setsUpMails(t, mailSecret)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	wantMails(t, "after the setup", s, "Test of the notifications")
	// The timer has it look by itself, at once and then again.
	seq := func() int {
		var m notify.Memory
		_ = json.Unmarshal(readOptional(notify.MemoryPath), &m) // 0 if there is none yet
		return m.Seq
	}
	within(t, time.Minute, "the first look", func() bool { return seq() == 1 })
	within(t, 7*time.Minute, "the second look, by the timer", func() bool { return seq() == 2 })
	// From here on, this test says when.
	const slower = "/etc/systemd/system/" + notify.Timer + ".d"
	if err := os.MkdirAll(slower, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, slower+"/test.conf", "[Timer]\nOnUnitInactiveSec=\nOnActiveSec=\nOnActiveSec=3min\nOnUnitInactiveSec=1d\n")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	for range 6 {
		looks(t, 1)
	}
	all := subjects(s)
	if len(all) != 2 || len(asksAsRoot(t).keys()) == 0 {
		t.Fatalf("what is there after half an hour: %q", all)
	}
	first := all[1]
	t.Logf("what a new server lacks: %q\n%s", first, textOf(t, s, 1))
	base := []string{"Test of", first}
	checkMailOf(t, s, 1, b)
	mailsOfTroubles(t, s, base)
	mailsWithoutTheServer(t, s, b)
	whatTheSenderCanDo(t, spec)
	nothingSecretOfTheMails(t, b)

	// The setup repairs the timer, and leaves it alone if somebody wants that.
	output(t, "/usr/bin/systemctl", "stop", notify.Timer)
	mustRun(t, "setup")
	if state := property(t, notify.Timer, "ActiveState"); state != "active" {
		t.Errorf("after the setup, the timer is %s", state)
	}

	// What is told before the restart and gone after it.
	n := len(s.Mails())
	write(t, "/run/reboot-required", "")
	looks(t, 7)
	if got := subjects(s)[n:]; len(got) != 1 || !strings.HasPrefix(got[0], "Warning: The server has to be restarted") {
		t.Fatalf("before the restart: %q", got)
	}
	write(t, rebootFile, "")
}

func textOf(t *testing.T, s *mailtest.Server, i int) string {
	t.Helper()
	_, text, err := s.Mails()[i].Read()
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// checkMailOf compares a mail with the dashboard: the same titles.
func checkMailOf(t *testing.T, s *mailtest.Server, i int, b *browser) {
	t.Helper()
	text, page := textOf(t, s, i), b.get(t, "/").body
	for _, p := range asksAsRoot(t).Problems {
		if !strings.Contains(text, p.Title) || !strings.Contains(page, p.Title) {
			t.Errorf("%q is not in the mail, or not on the dashboard:\n%s", p.Title, text)
		}
	}
	m := s.Mails()[i]
	head, _, err := m.Read()
	if err != nil || m.From != mailUser || m.To != mailOwner || head.Get("Auto-Submitted") != "auto-generated" || head.Get("Message-Id") == "" {
		t.Errorf("%v: %+v", err, head)
	}
}

func mailsOfTroubles(t *testing.T, s *mailtest.Server, base []string) {
	t.Helper()
	systemctl := func(args ...string) { t.Helper(); output(t, "/usr/bin/systemctl", args...) }
	// A moment is nothing.
	systemctl("stop", "mariadb")
	looks(t, 1)
	systemctl("start", "mariadb")
	looks(t, 5)
	wantMails(t, "after a moment without MariaDB", s, base...)
	// The database, the web interface and the agent. None of them has to run for a mail.
	systemctl("stop", "mariadb", serveSock, serveUnit, agentSock, agentUnit)
	looks(t, 2)
	base = append(base, "Urgent: The web interface of the panel does not run")
	wantMails(t, "without anything", s, base...)
	if text := textOf(t, s, len(base)-1); !strings.Contains(text, "The agent of the panel does not run") {
		t.Errorf("nothing about the agent:\n%s", text)
	}
	systemctl("start", serveSock, serveUnit, agentSock, agentUnit)
	within(t, 2*time.Minute, "the agent answers", func() bool { return slices.Contains(asksAsRoot(t).keys(), "service-down") })
	looks(t, 2)
	base = append(base, "Urgent: MariaDB does not run")
	wantMails(t, "once the agent can say that", s, base...)
	looks(t, 3)
	base = append(base, "Solved: The web interface of the panel does not run, and 1 more")
	wantMails(t, "once both run again", s, base...)
	systemctl("start", "mariadb")
	looks(t, 3)
	wantMails(t, "ten minutes with MariaDB", s, base...)
	looks(t, 1)
	base = append(base, "Solved: MariaDB does not run")
	wantMails(t, "with MariaDB", s, base...)
	looks(t, 10)
	wantMails(t, "nothing is new", s, base...)
}

// mailsWithoutTheServer: the mail server is away, and refuses, and is there again.
func mailsWithoutTheServer(t *testing.T, s *mailtest.Server, b *browser) {
	t.Helper()
	n := len(s.Mails())
	s.Close()
	output(t, "/usr/bin/systemctl", "stop", "fail2ban")
	looks(t, 3)
	if a := asksAsRoot(t); slices.Contains(a.keys(), "notify-failed") {
		t.Errorf("a warning after a single attempt: %s", a.out)
	}
	looks(t, 3)
	a := asksAsRoot(t)
	if !slices.Contains(a.keys(), "notify-failed") || !strings.Contains(a.out, "cannot be reached") {
		t.Errorf("nobody warns that no mails go out: %s", a.out)
	}
	if page := b.get(t, "/"); !strings.Contains(page.body, "No mails about problems go out") {
		t.Error("the dashboard does not say it")
	}
	if out, err := simplePanel("notify", "show"); err == nil || !strings.Contains(out, "nothing can be sent") {
		t.Errorf("notify show: %v, %s", err, out)
	}
	if err := s.Open("127.0.0.1:587"); err != nil {
		t.Fatal(err)
	}
	s.Change(func(h *mailtest.How) { h.Refuse = map[string]string{"RCPT": "550 no " + mailSecret + " here"} })
	if out, err := simplePanel("notify", "test"); err == nil || !strings.Contains(out, "does not take mails to "+mailOwner+": it says: 550 no *** here") {
		t.Errorf("a mail server that refuses: %v, %s", err, out)
	}
	s.Change(func(h *mailtest.How) { h.Refuse = nil })
	// The test mail also ends the wait.
	mustRun(t, "notify", "test")
	within(t, time.Minute, "what has waited goes out", func() bool { return len(s.Mails()) == n+2 })
	if got := subjects(s)[n:]; !strings.HasPrefix(got[0], "Test of") || !strings.HasPrefix(got[1], "Urgent: ") || !strings.Contains(got[1], "does not run") {
		t.Errorf("%q", got)
	}
	if slices.Contains(asksAsRoot(t).keys(), "notify-failed") {
		t.Error("the warning stays")
	}
	output(t, "/usr/bin/systemctl", "start", "fail2ban")
	looks(t, 4)
	if got := subjects(s)[n+2:]; len(got) != 1 || !strings.HasPrefix(got[0], "Solved: ") {
		t.Errorf("%q", got)
	}

	// With TLS from the start, and somebody else as the recipient, who gets to know what is there.
	other := mailServer(t, 465)
	if out, err := setsUpMails(t, mailSecret, "--smtp-port", "465", "--to", "jan@example.com"); err != nil {
		t.Fatalf("at port 465: %v, %s", err, out)
	}
	looks(t, 1)
	if mails := other.Mails(); len(mails) != 2 || mails[1].To != "jan@example.com" || mails[1].Subject() != s.Mails()[1].Subject() {
		t.Errorf("at port 465: %q", subjects(other))
	}
	// Whoever does not name a port keeps the present one.
	if out, err := setsUpMails(t, mailSecret, "--smtp-port", "587"); err != nil {
		t.Fatalf("back at port 587: %v, %s", err, out)
	}
	looks(t, 1)
}

// whatTheSenderCanDo puts scripts in the place of both programs, in the sandboxes that they have.
func whatTheSenderCanDo(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	probe := func(unit, script string, during func()) {
		t.Helper()
		dir := "/run/systemd/system/" + unit + ".d"
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.RemoveAll(dir); err != nil {
				t.Error(err)
			}
			output(t, "/usr/bin/systemctl", "daemon-reload")
		}()
		write(t, "/usr/local/lib/sp-probe.sh", "exec 2>&1\n"+script)
		write(t, dir+"/probe.conf", "[Service]\nExecStart=\nExecStart=/bin/bash /usr/local/lib/sp-probe.sh\n")
		output(t, "/usr/bin/systemctl", "daemon-reload")
		during()
	}
	const tries = `
can() { what=$1; shift; if "$@" >/dev/null 2>&1; then echo "can $what"; else echo "cannot $what"; fi; }
meets() { python3 -c 'import socket, sys; s = socket.socket(socket.AF_UNIX); s.settimeout(5); s.connect(sys.argv[1])' "$1"; }
can sites ls /var/www
can settings ls /etc/simple-panel
can database cat /var/lib/simple-panel/panel/panel.db
can logs ls /var/log
can backups ls /var/backups
can agent meets ` + api.SocketPath + `
can mariadb meets /run/mysqld/mysqld.sock
can look meets ` + notify.LookSocket + `
can network python3 -c 'import socket; socket.create_connection(("127.0.0.1", 587), 5)'
can write touch /etc/x /usr/x /var/lib/x
can root sudo -n true
`
	want := func(who, got, want string) {
		t.Helper()
		if strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s:\n%s\nwant\n%s", who, got, want)
		}
	}
	panel := credOf(t, api.PanelUser)
	const result = "/var/lib/simple-panel/notify/probe"
	probe(notify.Service, "{\n"+tries+"\ncan memory touch "+result+"2\ncan secret grep -q "+mailSecret+` "$CREDENTIALS_DIRECTORY/settings"
} >`+result+"\nsleep 8\n", func() {
		cmd := exec.Command("/usr/bin/systemctl", "start", notify.Service)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		within(t, 30*time.Second, "the script has begun", exists(result))
		// Nobody else reads the password meanwhile, serve least of all, which has the user of the panel.
		for _, path := range []string{"/run/credentials/" + notify.Service + "/" + notify.SettingsName, notify.SettingsPath, notify.MemoryPath} {
			for who, cred := range map[string]syscall.Credential{"the panel": panel, "a site": siteUser(t, spec)} {
				if out := asUser(cred, "cat "+path); strings.Contains(out, mailSecret) || !strings.Contains(out, "denied") && !strings.Contains(out, "No such file") {
					t.Errorf("%s reads %s: %s", who, path, out)
				}
			}
		}
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	want("the sender", string(readOptional(result)), `cannot sites
cannot settings
cannot database
cannot logs
cannot backups
cannot agent
cannot mariadb
can look
can network
cannot write
cannot root
can memory
can secret`)
	for _, path := range []string{result, result + "2"} {
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
	}
	// Whoever looks has no network. Its answer goes into the socket.
	probe("simple-panel-look@.service", tries, func() {
		output(t, "/usr/bin/systemctl", "start", "simple-panel-look.socket")
		out := asUser(credOf(t, notify.User), `python3 -c '
import socket
s = socket.socket(socket.AF_UNIX); s.settimeout(30); s.connect("`+notify.LookSocket+`")
while True:
    data = s.recv(4096)
    if not data: break
    print(data.decode(), end="")'`)
		want("whoever looks", out, `cannot sites
cannot settings
can database
cannot logs
cannot backups
can agent
cannot mariadb
cannot look
cannot network
cannot write
cannot root`)
	})
	// And the socket is for the sender alone.
	for who, cred := range map[string]syscall.Credential{"the panel": panel, "a site": siteUser(t, spec)} {
		if out := asUser(cred, `python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect("`+notify.LookSocket+`")'`); !strings.Contains(out, "Permission denied") {
			t.Errorf("%s asks for the report: %s", who, out)
		}
	}
}

// nothingSecretOfTheMails looks for the password everywhere but in its file.
func nothingSecretOfTheMails(t *testing.T, b *browser) {
	t.Helper()
	info, err := os.Stat(notify.SettingsPath)
	if err != nil || info.Mode() != 0o600 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Errorf("%v, %v", info, err)
	}
	mustRun(t, "backup", "run")
	show, _ := simplePanel("notify", "show")
	for where, text := range map[string]string{
		"the journal": output(t, "/usr/bin/journalctl", "--no-pager", "--output=json"), "the status": asksAsRoot(t).out, "notify show": show,
		"the page Server": b.get(t, "/server").body, "the audit log": b.get(t, "/server/audit").body,
		"files": asUser(syscall.Credential{}, "grep -rl "+mailSecret+" /etc /var/lib/simple-panel /var/log /run /var/www 2>/dev/null | grep -vx "+notify.SettingsPath+" || true"),
	} {
		if strings.Contains(text, mailSecret) || where == "files" && strings.TrimSpace(text) != "" {
			t.Errorf("%s: the password is there, or in %q", where, strings.TrimSpace(text[:min(len(text), 300)]))
		}
	}
	if page := b.get(t, "/server").body; !strings.Contains(page, mailOwner) || !strings.Contains(page, mailName+":587") {
		t.Error("the page Server does not say where the mails go")
	}
	if log := b.get(t, "/server/audit").body; !strings.Contains(log, "notify.setup") {
		t.Error("the audit log does not have the setup")
	}
}

// mailsAfterARestart is the second half of the test. Nothing is told again.
func mailsAfterARestart(t *testing.T) {
	within(t, 5*time.Minute, "the first look after the start, while there is no mail server", func() bool {
		var m notify.Memory
		return json.Unmarshal(readOptional(notify.MemoryPath), &m) == nil && strings.TrimSpace(string(readOptional("/proc/sys/kernel/random/boot_id"))) == m.Boot
	})
	s := mailServer(t, 587)
	looks(t, 2) // the first one was a while ago
	wantMails(t, "after the restart", s)
	looks(t, 1)
	wantMails(t, "a quarter of an hour later", s, "Solved: The server has to be restarted")
	looks(t, 10)
	wantMails(t, "nothing comes again", s, "Solved: The server has to be restarted")
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend", "simple-panel*"); failed != "" {
		t.Errorf("failed units:\n%s", failed)
	}

	// Somebody ends the mails, and begins again.
	mustRun(t, "notify", "off")
	left := func(when string) {
		t.Helper()
		for _, path := range []string{notify.SettingsPath, notify.MemoryPath, notify.SpareMemoryPath} {
			if exists(path)() {
				t.Errorf("%s: %s is still there", when, path)
			}
		}
		if state := property(t, notify.Timer, "ActiveState") + " " + property(t, notify.Timer, "UnitFileState"); strings.Contains(state, "enabled") || strings.HasPrefix(state, "active") {
			t.Errorf("%s: the timer is %s", when, state)
		}
	}
	left("after notify off")
	if out, err := setsUpMails(t, mailSecret); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// Whoever removes the package and takes it back has the mails again, and purging takes everything.
	aptGet(t, "remove", "simple-panel")
	for _, unit := range []string{notify.Timer, notify.Service, "simple-panel-look.socket"} {
		if state := property(t, unit, "ActiveState"); state == "active" {
			t.Errorf("%s runs without the package", unit)
		}
	}
	installDeb(t, newDeb)
	if state := property(t, notify.Timer, "ActiveState"); state != "active" {
		t.Errorf("the package is back, and the timer is %s", state)
	}
	aptGet(t, "purge", "simple-panel")
	left("after the purge")
	if _, err := user.Lookup(notify.User); err == nil {
		t.Error("the user of the sender is left")
	}
	for _, path := range []string{"/var/lib/simple-panel/notify", "/run/simple-panel-notify", notify.LookSocket, "/etc/systemd/system/timers.target.wants/" + notify.Timer} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("after the purge, %s is still there: %v", path, err)
		}
	}
}
