//go:build vm

package vm

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// The server works, and then something in every part of it breaks. Running the setup again
// is the documented way to repair that.
func TestSetupRepairsAFinishedServer(t *testing.T) {
	needCleanBase(t)
	freshInstall(t)
	_, public := newKey(t, "admin")
	// A rule for a VPN is no decision about the ports of a panel that is not there yet.
	aptGet(t, "update")
	aptGet(t, "install", "ufw")
	output(t, "/usr/sbin/ip", "link", "add", "vpn0", "type", "dummy")
	output(t, "/usr/sbin/ufw", "allow", "22/tcp")
	output(t, "/usr/sbin/ufw", "allow", "in", "on", "vpn0")
	first := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	rules := output(t, "/usr/sbin/ufw", "show", "added")
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp"} {
		if !strings.Contains(rules, "\nufw allow "+port+" comment ") {
			t.Errorf("the first setup has not opened port %s:\n%s", port, rules)
		}
	}
	if !strings.Contains(string(first), "\nThe server is ready.\n") {
		t.Errorf("the first setup:\n%s", first)
	}
	idleDailyApt(t) // the timers are part of the test
	// Later it may be the way in that the owner has left.
	output(t, "/usr/sbin/ufw", "delete", "allow", "80/tcp")
	if out := mustRun(t, "setup", "--non-interactive"); !strings.Contains(string(out), `The firewall opens port 80 only under conditions, because of your firewall rules: "ufw allow in on vpn0"`) {
		t.Errorf("a later setup does not name the rule:\n%s", out)
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); strings.Contains(rules, " 80/tcp") {
		t.Errorf("a later setup has opened the websites for everybody:\n%s", rules)
	}
	output(t, "/usr/sbin/ufw", "delete", "allow", "in", "on", "vpn0")
	output(t, "/usr/sbin/ip", "link", "delete", "vpn0")
	withGate(t) // which has a file that can be damaged
	mustRun(t, "setup", "--non-interactive")
	const ready, except = "\nThe server is ready.\n", "\nThe server is ready, except for:\n"
	ctl := func(args ...string) { t.Helper(); output(t, "/usr/bin/systemctl", args...) }
	again := func(name string) string {
		t.Helper()
		out, err := simplePanel("setup", "--non-interactive")
		if err != nil || !strings.Contains(out, ready) {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		for _, want := range []string{"nginx.service", "mariadb.service", "fail2ban.service", "apt-daily.timer", "apt-daily-upgrade.timer", "cron.service", backupTimer} {
			if property(t, want, "ActiveState") != "active" || property(t, want, "UnitFileState") != "enabled" {
				t.Errorf("%s: %s is not back", name, want)
			}
		}
		for _, unit := range panelUnits {
			if property(t, unit, "ActiveState") != "active" {
				t.Errorf("%s: %s does not run", name, unit)
			}
		}
		if status := output(t, "/usr/sbin/ufw", "status", "verbose"); !strings.Contains(status, "Status: active") || !strings.Contains(status, "deny (incoming)") {
			t.Errorf("%s: %s", name, status)
		}
		output(t, "/usr/bin/fail2ban-client", "status", "sshd")
		output(t, "/usr/bin/mariadb-admin", "ping")
		if state := property(t, stockFPM, "UnitFileState") + property(t, stockFPM, "ActiveState"); state != "maskedinactive" {
			t.Errorf("%s: PHP of the package: %s", name, state)
		}
		return out
	}
	if out := again("nothing is broken"); strings.Contains(out, "which does not run") || strings.Contains(out, " again: ") || strings.Contains(out, "Masking ") || strings.Contains(out, "Correcting ") {
		t.Errorf("something was repaired:\n%s", out)
	}

	// The record of the sites, which the first setup has written, and no later one makes up.
	const sites = "/var/lib/simple-panel/accounts.json"
	checkOwner(t, sites, 0, 0, 0o600)
	record := output(t, "/usr/bin/cat", sites)
	mustRun(t, "backup", "run")
	if err := os.Remove(sites); err != nil {
		t.Fatal(err)
	}
	if out, err := simplePanel("setup", "--non-interactive"); err != nil || !strings.Contains(out, except) || !strings.Contains(out, sites+" is missing or damaged: the sites go on") || exists(sites)() {
		t.Errorf("without the record of the sites: %v\n%s", err, out)
	}
	mustDocumented(t, "sudo env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel restore latest --host simple-panel --target /root/panel-backup")
	// A site that was deleted since the backup has left a file, and something of another one runs.
	left := t.TempDir() + "/left"
	write(t, left, "x")
	if err := os.Chown(left, 0, 20777); err != nil {
		t.Fatal(err)
	}
	nextNumber := func() string { // after what find says of files that have just gone
		lines := strings.Fields(mustDocumented(t, `sudo sh -c 'find / \( -path /proc -o -path /sys \) -prune -o -printf "%U\n%G\n"; cut -d: -f3 /etc/passwd /etc/group; ps -eo uid=,ruid=,suid=,gid=; grep -oE "\"(Next)?UID\": *[0-9]+" /root/panel-backup/panel/accounts.json' | grep -oE '[0-9]+' | awk '$1 >= 20000 && $1 < 29999 && $1 > n { n = $1 } END { print n ? n + 1 : 20000 }'`))
		return lines[len(lines)-1]
	}
	if next := nextNumber(); next != "20778" {
		t.Errorf("the next number is %q", next)
	}
	output(t, "/usr/bin/setpriv", "--reuid=20800", "--regid=20800", "--clear-groups", "/usr/bin/sh", "-c", "sleep 600 >/dev/null 2>&1 &")
	if next := nextNumber(); next != "20801" {
		t.Errorf("with a process: the next number is %q", next)
	}
	output(t, "/usr/bin/pkill", "--uid", "20800")
	mustDocumented(t, "sudo install -m 600 /root/panel-backup/panel/accounts.json "+sites)
	mustDocumented(t, "sudo rm -r /root/panel-backup")
	if now := output(t, "/usr/bin/cat", sites); now != record {
		t.Errorf("the copy: %s, and before: %s", now, record)
	}
	again("the record of the sites is back")

	// Services and files.
	ctl("stop", "fail2ban.service", "nginx.service", "mariadb.service", "cron.service", "apt-daily-upgrade.timer", backupTimer)
	ctl(append([]string{"stop"}, panelUnits...)...)
	ctl("unmask", stockFPM)
	ctl("start", stockFPM)
	output(t, "/usr/sbin/ufw", "disable")
	aptGet(t, "remove", "restic")
	const sudoers, gate, source = "/etc/sudoers.d/simple-panel", "/etc/simple-panel/gate.htpasswd", "/etc/apt/sources.list.d/simple-panel-nginx.sources"
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sudoers, []byte("admin ALL=(ALL:ALL\n"), 0o440); err != nil { // cut off
		t.Fatal(err)
	}
	if err := os.Chmod(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yama, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("simple-panel setup on a broken server:\n%s", again("stopped services"))
	checkOwner(t, sudoers, 0, 0, 0o440)
	checkOwner(t, gate, 0, uint32(gidOf(t, "www-data")), 0o640)
	if !exists(source)() || version(t, "restic") == "" {
		t.Error("the repository or the package is not back")
	}
	if data, _ := os.ReadFile(yama); strings.TrimSpace(string(data)) != "1" {
		t.Errorf("ptrace_scope is %s", data)
	}

	// Less visible: what is missing is in the kernel, in fail2ban, or in sshd.
	output(t, "/usr/sbin/iptables", "-D", "ufw-user-input", "-p", "tcp", "--dport", "80", "-j", "ACCEPT")
	output(t, "/usr/bin/fail2ban-client", "stop", "sshd")
	ctl("mask", "--now", "nginx.service")
	ctl("disable", "--now", serveSock)
	if err := os.RemoveAll("/etc/simple-panel/tls/panel"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // systemd says when sshd was reloaded in seconds
	if err := os.WriteFile("/etc/ssh/sshd_config.d/90-later.conf", []byte("# later\nMaxAuthTries 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := again("hidden damage")
	t.Logf("simple-panel setup after hidden damage:\n%s", out)
	for _, want := range []string{"Loading the rules of the firewall again", "Letting sshd read its files again", "Starting fail2ban.service again", "Turning nginx.service on again", "Creating a self-signed certificate"} {
		if !strings.Contains(out, want) {
			t.Errorf("the setup does not say %q", want)
		}
	}
	if rules = output(t, "/usr/sbin/iptables", "-S", "ufw-user-input"); !strings.Contains(rules, "--dport 80 -j ACCEPT") {
		t.Errorf("the rule is not in the kernel:\n%s", rules)
	}

	// The disk with the backups was replaced by an empty one.
	key := output(t, "/usr/bin/cat", localKey)
	if err := os.RemoveAll(localRepo); err != nil {
		t.Fatal(err)
	}
	out, err := simplePanel("setup", "--non-interactive")
	if err != nil || !strings.Contains(out, except) || !strings.Contains(out, "there were no backups any more in "+localRepo) || strings.Contains(out, strings.TrimSpace(key)) {
		t.Errorf("without the repository: %v\n%s", err, out)
	}
	if !exists(localRepo+"/config")() || output(t, "/usr/bin/cat", localKey) != key {
		t.Error("there is no new repository with the same key")
	}
	again("with a new repository")
	// One that is damaged is an error, and the steps after it still come.
	output(t, "/usr/bin/mv", localRepo+"/config", localRepo+"/config.away")
	if err := os.WriteFile(localRepo+"/config", []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctl("stop", "fail2ban.service")
	if out, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(out, "the backups on this server cannot be used") || property(t, "fail2ban.service", "ActiveState") != "active" {
		t.Errorf("with a damaged repository: %v\n%s", err, out)
	}
	output(t, "/usr/bin/mv", "-f", localRepo+"/config.away", localRepo+"/config")
	again("the repository is repaired")

	const readAgain = "Letting sshd read its files again"
	// The clock was ahead when somebody wrote a file. That must not go on until tomorrow.
	tomorrow := time.Now().Add(24 * time.Hour)
	if err := os.Chtimes("/etc/ssh/sshd_config.d/90-later.conf", tomorrow, tomorrow); err != nil {
		t.Fatal(err)
	}
	again("a file of tomorrow") // has sshd read it, because it was changed just now
	time.Sleep(1100 * time.Millisecond)
	if out := again("a file of tomorrow once more"); strings.Contains(out, readAgain) {
		t.Errorf("sshd was reloaded again for a file of tomorrow:\n%s", out)
	}

	// Match blocks of the owner: what sshd offers to the administrator from this server is
	// not what it offers to everybody.
	const blocks = "/etc/ssh/sshd_config.d/95-blocks.conf"
	for _, match := range []string{"User admin", "Group admin", "Address 127.0.0.0/8,::1/128", "LocalPort 22", "LocalAddress ::1", "Host localhost"} {
		general := "PasswordAuthentication no\n"
		if strings.HasPrefix(match, "Host ") {
			general += "UseDNS yes\n"
		}
		block := func(value string) {
			t.Helper()
			if err := os.WriteFile(blocks, []byte(general+"Match "+match+"\nPasswordAuthentication "+value+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		block("yes")
		ctl("reload", "ssh.service")
		again(match) // may write the drop-in for the general setting
		time.Sleep(1100 * time.Millisecond)
		if out := again(match); strings.Contains(out, readAgain) {
			t.Errorf("%s: sshd has read its files:\n%s", match, out)
		}
		// The reverse, and the file has an old time, as one that was written elsewhere.
		block("no")
		earlier := time.Now().Add(-time.Hour)
		if err := os.Chtimes(blocks, earlier, earlier); err != nil {
			t.Fatal(err)
		}
		if out := again(match); !strings.Contains(out, readAgain) {
			t.Errorf("%s: sshd has not read that passwords are off:\n%s", match, out)
		}
	}
	if err := os.Remove(blocks); err != nil {
		t.Fatal(err)
	}
	again("without Match blocks")

	// Files with their old times, as after "cp -p", that would keep the administrator out.
	const drop, dropIn = "/etc/ssh/sshd_config.d", "/etc/ssh/sshd_config.d/00-simple-panel.conf"
	present, err := os.ReadFile(dropIn)
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{blocks: "AllowUsers somebody-else\n", dropIn: "# of an older version\n" + string(present)} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{blocks, dropIn, drop} {
		earlier := time.Now().Add(-24 * time.Hour)
		if err := os.Chtimes(path, earlier, earlier); err != nil {
			t.Fatal(err)
		}
	}
	reloaded := property(t, "ssh.service", "StateChangeTimestamp")
	kept, err := simplePanel("setup", "--non-interactive")
	if err == nil || !strings.Contains(kept, `Change it to "AllowUsers somebody-else admin"`) || property(t, "ssh.service", "StateChangeTimestamp") != reloaded {
		t.Errorf("files that keep the administrator out: %v, reloaded %v before, %v after\n%s", err, reloaded, property(t, "ssh.service", "StateChangeTimestamp"), kept)
	}
	if err := os.Remove(blocks); err != nil {
		t.Fatal(err)
	}
	again("without AllowUsers")

	// What the owner has changed stays, and is named. The steps after it still come.
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const mine, local, later = "/etc/mysql/mariadb.conf.d/99-mine.cnf", "/etc/fail2ban/jail.local", "/etc/apt/apt.conf.d/99-mine"
	write(mine, "[mariadbd]\nbind-address = 0.0.0.0\n")
	write(local, "[sshd]\nenabled = false\n")
	write(later, "APT::Periodic::Unattended-Upgrade \"0\";\n")
	ctl("restart", "mariadb.service")
	ctl("disable", "--now", "cron.service", backupTimer)
	ctl("stop", "fail2ban.service", serveSock, serveUnit)
	began := time.Now()
	out, err = simplePanel("setup", "--non-interactive")
	if err != nil || !strings.Contains(out, except) {
		t.Errorf("changes of the owner: %v\n%s", err, out)
	}
	t.Logf("simple-panel setup after changes of the owner, in %v:\n%s", time.Since(began), out)
	for _, want := range []string{
		"MariaDB listens at more than 127.0.0.1", "the jail sshd of fail2ban is turned off", "APT::Periodic::Unattended-Upgrade off",
		"systemctl enable --now cron.service",
		"no site is backed up by itself", "systemctl enable --now " + backupTimer,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the setup does not name %q", want)
		}
	}
	if property(t, "cron.service", "ActiveState") == "active" || property(t, backupTimer, "ActiveState") == "active" {
		t.Error("the setup has taken something back")
	}
	for _, unit := range []string{"fail2ban.service", serveSock, serveUnit} {
		if property(t, unit, "ActiveState") != "active" {
			t.Errorf("%s does not run: the setup has ended before it", unit)
		}
	}
	for _, path := range []string{mine, local, later} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	ctl("restart", "mariadb.service", "fail2ban.service")
	ctl("enable", "--now", "cron.service", backupTimer)
	again("the changes are taken back")

	// He has locked himself out, and turned the firewall off to get in again.
	output(t, "/usr/sbin/ufw", "disable")
	output(t, "/usr/sbin/ufw", "deny", "22/tcp")
	ctl("stop", "fail2ban.service")
	out, err = simplePanel("setup", "--non-interactive")
	if err == nil || !strings.Contains(out, "the firewall is off, and the setup leaves it off") || !strings.Contains(out, "run: ufw delete deny 22/tcp") {
		t.Errorf("a rule that closes SSH: %v\n%s", err, out)
	}
	t.Logf("simple-panel setup with a rule that closes SSH:\n%s", out)
	if status := output(t, "/usr/sbin/ufw", "status"); !strings.Contains(status, "Status: inactive") {
		t.Errorf("the setup has closed SSH: %s", status)
	}
	if property(t, "fail2ban.service", "ActiveState") != "active" {
		t.Error("the steps after the firewall did not come")
	}
	output(t, "/usr/sbin/ufw", "delete", "deny", "22/tcp")
	again("without the rule that closed SSH")

	// Nobody knows for certain which port the rule for an application closes.
	output(t, "/usr/sbin/ufw", "disable")
	output(t, "/usr/sbin/ufw", "delete", "allow", "22/tcp")
	output(t, "/usr/sbin/ufw", "deny", "OpenSSH")
	out, err = simplePanel("setup", "--non-interactive")
	if err == nil || !strings.Contains(out, "the firewall is off, and the setup leaves it off") || !strings.Contains(out, `"ufw deny OpenSSH"`) || !strings.Contains(out, "run: ufw show added") {
		t.Errorf("a rule that may close SSH: %v\n%s", err, out)
	}
	t.Logf("simple-panel setup with a rule that may close SSH:\n%s", out)
	if status := output(t, "/usr/sbin/ufw", "status", "numbered"); !strings.Contains(status, "Status: inactive") || strings.Contains(status, "OpenSSH") {
		t.Errorf("the firewall is on, or the advice how to look at its rules is wrong: %s", status)
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(rules, "ufw deny OpenSSH") {
		t.Errorf("the rule is gone, or the advice how to look at it is wrong:\n%s", rules)
	}
	output(t, "/usr/sbin/ufw", "delete", "deny", "OpenSSH")
	again("without the rule that may have closed SSH")

	// He lets only some addresses reach the websites, and so the panel. Nothing is opened next to
	// that, in no half.
	allowed := func() string {
		t.Helper()
		return output(t, "/usr/sbin/iptables", "-S", "ufw-user-input") + output(t, "/usr/sbin/ip6tables", "-S", "ufw6-user-input")
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp"} {
		output(t, "/usr/sbin/ufw", "delete", "allow", port)
	}
	output(t, "/usr/sbin/ufw", "allow", "from", "192.0.2.0/24", "to", "any", "app", "WWW Full") // 80,443/tcp
	limited := allowed()
	out, err = simplePanel("setup", "--non-interactive")
	if err != nil || !strings.Contains(out, except) || !strings.Contains(out, "Only some addresses can reach the websites at port 80") || !strings.Contains(out, "need port 80 from everywhere") {
		t.Errorf("the websites for some addresses: %v\n%s", err, out)
	}
	t.Logf("simple-panel setup with limited ports:\n%s", out)
	if now := allowed(); now != limited {
		t.Errorf("rules before:\n%s\nand after:\n%s", limited, now)
	}
	output(t, "/usr/sbin/ufw", "delete", "allow", "from", "192.0.2.0/24", "to", "any", "app", "WWW Full")
	again("without the limited rules")
	if now := allowed(); strings.Count(now, "-p tcp -m tcp --dport 443 -j ACCEPT") != 2 || strings.Count(now, "--dport 80 -j ACCEPT") != 2 {
		t.Errorf("the ports were not opened again:\n%s", now)
	}

	// The setup does not know what these options do. The other steps still come.
	const options = "/etc/default/ssh"
	before, err := os.ReadFile(options)
	if err != nil {
		t.Fatal(err)
	}
	write(options, "SSHD_OPTS=-4\n")
	ctl("stop", "fail2ban.service")
	out, err = simplePanel("setup", "--non-interactive")
	if err != nil || !strings.Contains(out, except) || !strings.Contains(out, "starts sshd with the options -4") || property(t, "fail2ban.service", "ActiveState") != "active" {
		t.Errorf("options for sshd: %v\n%s", err, out)
	}
	write(options, string(before))
	again("without options for sshd")

	// Another cron daemon stays, and apt is not asked to replace it.
	aptGet(t, "install", "systemd-cron")
	out, err = simplePanel("setup", "--non-interactive")
	if err != nil || !strings.Contains(out, except) || !strings.Contains(out, "the package systemd-cron is installed instead") || version(t, "systemd-cron") == "" {
		t.Errorf("another cron daemon: %v\n%s", err, out)
	}
	aptGet(t, "install", "cron")
	again("with cron")

	// What it cannot repair is an error. These units fail at every start, and systemd starts
	// them again each time.
	for unit, want := range map[string]string{serveUnit: "the panel does not answer", agentUnit: "the agent does not answer the panel"} {
		dir := "/etc/systemd/system/" + unit + ".d"
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(dir+"/broken.conf", "[Service]\nExecStart=\nExecStart=/bin/false\nRestart=always\nRestartSec=2s\n")
		ctl("daemon-reload")
		ctl("--no-block", "restart", unit)
		time.Sleep(time.Second)
		out, err := simplePanel("setup", "--non-interactive")
		if err == nil || strings.Contains(out, "The server is ready") || !strings.Contains(out, want) || !strings.Contains(out, "[15/15]") {
			t.Errorf("%s fails: %v\n%s", unit, err, out)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		ctl("daemon-reload")
	}
	again("everything is repaired")
	checkDamagedDatabase(t)
	checkFilesAreRenewed(t)
}

// checkDamagedDatabase does what the documentation says about a database that the panel cannot use, first with that from a
// backup and then with a new one.
func checkDamagedDatabase(t *testing.T) {
	t.Helper()
	const database = "/var/lib/simple-panel/panel/panel.db"
	spec := phpSpec(t, "kept.test", setupPHP)
	mustApply(t, spec)
	mustRun(t, "backup", "run")
	run := func(part string) { t.Helper(); asRootTypes(t, docBlock(t, "server.md", "sh", part)) }
	damage := func() {
		t.Helper()
		output(t, "/usr/bin/systemctl", "stop", serveSock, serveUnit)
		write(t, database, "damaged")
		since := time.Now()
		_ = exec.Command("/usr/bin/systemctl", "restart", serveSock, serveUnit).Run() // it ends at once
		within(t, 30*time.Second, "the log says what to do", func() bool {
			return strings.Contains(output(t, "/usr/bin/journalctl", "--output=cat", "--unit="+serveUnit, "--since=@"+strconv.FormatInt(since.Unix()-1, 10)), "The database of the panel")
		})
		run("/root/panel-database")
	}
	damage()
	run("--host simple-panel")
	waitActive(t, serveUnit)
	if out := mustRun(t, "setup", "--non-interactive"); !strings.Contains(string(out), "\nThe server is ready.\n") {
		t.Errorf("with the database of a backup:\n%s", out)
	}

	for _, dir := range []string{"/root/panel-database", "/root/panel-backup"} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	damage()
	out := mustRun(t, "setup", "--non-interactive")
	outsideNetwork(t)
	b := newBrowser(clientIP(2))
	b.gate = withGate(t)
	b.signIn(t, "admin", b.createAccount(t, out.link(t), "admin"))
	eventually(t, "the panel has taken over the site", func() bool { return strings.Contains(b.get(t, "/sites").body, ">kept.test</a>") })
	mustDelete(t, spec)
}

// Two firewalls work against each other, and apt removes one for the other.
func TestSetupRefusesAnotherFirewall(t *testing.T) {
	freshInstall(t)
	aptGet(t, "update")
	_, public := newKey(t, "admin")
	refused := func(name string, wants ...string) {
		t.Helper()
		before := etc(t)
		out, err := simplePanel("setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
		if err == nil || !strings.Contains(out, "Nothing was changed") {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("%s: no %q in\n%s", name, want, out)
			}
		}
		if changed := different(before, etc(t)); len(changed) > 0 {
			t.Errorf("%s: changed %v", name, changed)
		}
	}
	const rules = "#!/usr/sbin/nft -f\nflush ruleset\ntable inet mine {\n\tchain input {\n\t\ttype filter hook input priority 0; policy accept;\n\t\ttcp dport 9999 drop\n\t}\n}\n"
	aptGet(t, "install", "nftables")
	if err := sysruntest.WriteProgram("/etc/nftables.conf", []byte(rules), 0o755); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "enable", "--now", "nftables.service")
	refused("nftables", "nftables.service loads /etc/nftables.conf", "systemctl disable --now nftables.service")
	if out := output(t, "/usr/sbin/nft", "list", "ruleset"); !strings.Contains(out, "tcp dport 9999 drop") {
		t.Errorf("the rules of the owner are gone:\n%s", out)
	}
	output(t, "/usr/bin/systemctl", "disable", "--now", "nftables.service")

	aptGet(t, "install", "iptables-persistent")
	refused("iptables-persistent", "the package iptables-persistent is installed", "apt-get remove iptables-persistent netfilter-persistent")
	// Nor does any other installation remove a package.
	err := apt.InstallMinimal(t.Context(), sysruntest.Changer{Runner: sysrun.Exec{}}, nil, "ufw")
	if err == nil || !strings.Contains(err.Error(), "apt would remove ") || !strings.Contains(err.Error(), "iptables-persistent") {
		t.Errorf("installing ufw: %v", err)
	}
	if version(t, "iptables-persistent") == "" || version(t, "ufw") != "" {
		t.Error("apt has changed the packages")
	}
	// The advice leads on. From there a normal setup begins.
	aptGet(t, "remove", "iptables-persistent", "netfilter-persistent")
	aptGet(t, "install", "ufw")
	if out, _ := exec.Command("/usr/bin/simple-panel", "setup", "--non-interactive", "--email", "x").CombinedOutput(); strings.Contains(string(out), "firewall of its own") {
		t.Errorf("after the advice:\n%s", out)
	}
}
