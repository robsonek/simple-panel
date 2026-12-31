//go:build vm

package vm

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The server works, and then something in every part of it breaks. Running the setup again
// is the documented way to repair that.
func TestSetupRepairsAFinishedServer(t *testing.T) {
	needCleanBase(t)
	freshInstall(t)
	_, public := newKey(t, "admin")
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
	// What is missing comes back, and a rule of somebody else goes.
	output(t, "/usr/sbin/ufw", "allow", "in", "on", "vpn0")
	output(t, "/usr/sbin/ufw", "delete", "allow", "80/tcp")
	if out := mustRun(t, "setup", "--non-interactive"); strings.Count(string(out), "Removing a rule of the firewall: ufw allow in on vpn0\n") != 1 {
		t.Errorf("a later setup does not name the rule:\n%s", out)
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(rules, "ufw allow 80/tcp ") || strings.Contains(rules, "vpn0") {
		t.Errorf("after a later setup:\n%s", rules)
	}
	withGate(t) // which has a file that can be damaged
	mustRun(t, "setup", "--non-interactive")
	const ready = "\nThe server is ready.\n"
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
	if out, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(out, sites+" is missing or damaged: the sites go on") || exists(sites)() {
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
		lines := strings.Fields(mustDocumented(t, `{ sudo find / \( -path /proc -o -path /sys \) -prune -o -printf '%U\n%G\n'; cut -d: -f3 /etc/passwd /etc/group; ps -eo uid=,ruid=,suid=,gid=; sudo grep -oE '"(Next)?UID": *[0-9]+' /root/panel-backup/panel/accounts.json; } | grep -oE '[0-9]+' | awk '$1 >= 20000 && $1 < 29999 && $1 > n { n = $1 } END { print n ? n + 1 : 20000 }'`))
		return lines[len(lines)-1]
	}
	if next := nextNumber(); next != "20778" {
		t.Errorf("the next number is %q", next)
	}
	// Not with --uid of systemd-run, which wants an account for the number.
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-number", "/usr/bin/setpriv", "--reuid=20800", "--regid=20800", "--clear-groups", "/usr/bin/sleep", "600")
	if next := nextNumber(); next != "20801" {
		t.Errorf("with a process: the next number is %q", next)
	}
	ctl("stop", "sp-test-number.service")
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

	// Less visible: what is missing is in the kernel, or in fail2ban.
	output(t, "/usr/sbin/iptables", "-D", "ufw-user-input", "-p", "tcp", "--dport", "80", "-j", "ACCEPT")
	output(t, "/usr/bin/fail2ban-client", "stop", "sshd")
	ctl("mask", "--now", "nginx.service")
	ctl("disable", "--now", serveSock)
	if err := os.RemoveAll("/etc/simple-panel/tls/panel"); err != nil {
		t.Fatal(err)
	}
	out := again("hidden damage")
	t.Logf("simple-panel setup after hidden damage:\n%s", out)
	for _, want := range []string{"Loading all rules of the firewall again", "Starting fail2ban.service again", "Turning nginx.service on again", "Creating a self-signed certificate"} {
		if !strings.Contains(out, want) {
			t.Errorf("the setup does not say %q", want)
		}
	}
	if rules = output(t, "/usr/sbin/iptables", "-S", "ufw-user-input"); !strings.Contains(rules, "--dport 80 -j ACCEPT") {
		t.Errorf("the rule is not in the kernel:\n%s", rules)
	}

	// Units that nothing else brings back. "systemctl mask" refuses the first one, because it is a file in /etc.
	const network = "simple-panel-network.service"
	ctl("disable", network, "certbot.timer", "logrotate.timer")
	again("some units are disabled")
	unitFile := output(t, "/usr/bin/cat", "/etc/systemd/system/"+network)
	output(t, "/usr/bin/ln", "--symbolic", "--force", "/dev/null", "/etc/systemd/system/"+network)
	ctl("mask", "--now", "certbot.timer", "certbot.service", "logrotate.timer", "simple-panel-backup.service")
	out = again("some units are masked")
	for _, unit := range []string{network, "certbot.timer", "logrotate.timer"} {
		if state := property(t, unit, "UnitFileState") + " " + property(t, unit, "ActiveState"); state != "enabled active" {
			t.Errorf("%s is %s:\n%s", unit, state, out)
		}
	}
	for _, unit := range []string{"certbot.service", "simple-panel-backup.service"} {
		if state := property(t, unit, "LoadState"); state != "loaded" {
			t.Errorf("%s is %s:\n%s", unit, state, out)
		}
	}
	if now := output(t, "/usr/bin/cat", "/etc/systemd/system/"+network); now != unitFile {
		t.Errorf("the unit for the network is another one:\n%s", now)
	}

	// Somebody turns on nftables.service, which removes all rules when it starts, and would do so when it stops. The second time, ufw and
	// fail2ban have theirs again before the setup ends it, and it does not take them away.
	for _, flushed := range []bool{true, false} {
		output(t, "/usr/bin/fail2ban-client", "set", "sshd", "banip", "203.0.113.99")
		write(t, "/etc/nftables.conf", "flush ruleset\n")
		ctl("unmask", "nftables.service")
		ctl("enable", "--now", "nftables.service")
		if !flushed {
			output(t, "/usr/sbin/ufw", "reload")
			output(t, "/usr/sbin/nft", "add", "table", "inet", "mine")
			ctl("restart", "fail2ban.service")
			eventually(t, "the address is banned again", func() bool {
				return strings.Contains(output(t, "/usr/sbin/nft", "list", "ruleset"), "203.0.113.99")
			})
		}
		out := again("nftables.service is on")
		if state := property(t, "nftables.service", "LoadState") + " " + property(t, "nftables.service", "ActiveState"); state != "masked inactive" || strings.Count(out, "Masking nftables.service") != 1 {
			t.Errorf("nftables.service is %s:\n%s", state, out)
		}
		if !flushed && !strings.Contains(output(t, "/usr/sbin/nft", "list", "tables"), "table inet mine\n") {
			t.Error("nftables.service has removed all rules once more when the setup ended it")
		}
		if rules := output(t, "/usr/sbin/iptables", "-S"); !strings.Contains(rules, "-P INPUT DROP") || !strings.Contains(rules, "--dport 80 -j ACCEPT") {
			t.Errorf("the rules of ufw:\n%s", rules)
		}
		eventually(t, "everybody has his rules", func() bool {
			rules := output(t, "/usr/sbin/nft", "list", "ruleset")
			return strings.Contains(rules, "table inet simple_panel") && strings.Contains(rules, "203.0.113.99")
		})
		output(t, "/usr/bin/fail2ban-client", "set", "sshd", "unbanip", "203.0.113.99")
	}

	// The disk with the backups was replaced by an empty one.
	key := output(t, "/usr/bin/cat", localKey)
	if err := os.RemoveAll(localRepo); err != nil {
		t.Fatal(err)
	}
	out, err := simplePanel("setup", "--non-interactive")
	if err != nil || !strings.Contains(out, ready) || !strings.Contains(out, "Warning: there were no backups any more in "+localRepo) || strings.Contains(out, strings.TrimSpace(key)) {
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

	// What sshd has not read is up to the owner: he may have no key, and the file may turn passwords off.
	unread := func(when string, fails bool) {
		t.Helper()
		reloaded := property(t, "ssh.service", "StateChangeTimestamp")
		out, err := simplePanel("setup", "--non-interactive")
		if (err != nil) != fails || strings.Contains(out, ready) == fails || !strings.Contains(out, "If you are sure that you get in with your key, run: sudo systemctl reload ssh") || property(t, "ssh.service", "StateChangeTimestamp") != reloaded {
			t.Errorf("%s, and sshd has not read it: %v\n%s", when, err, out)
		}
	}
	time.Sleep(1100 * time.Millisecond) // systemd says when sshd was reloaded in seconds
	if err := os.WriteFile("/etc/ssh/sshd_config.d/90-later.conf", []byte("# later\nMaxAuthTries 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unread("another setting", false) // nobody gets in otherwise with that
	ctl("reload", "ssh.service")
	again("sshd has read it")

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
		again(match)
		// The reverse, and the file has an old time, as one that was written elsewhere.
		block("no")
		earlier := time.Now().Add(-time.Hour)
		if err := os.Chtimes(blocks, earlier, earlier); err != nil {
			t.Fatal(err)
		}
		unread(match+": passwords are off", true)
	}
	if err := os.Remove(blocks); err != nil {
		t.Fatal(err)
	}
	ctl("reload", "ssh.service")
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

	// What somebody has turned off comes on again, but for the backups. What the setup cannot change, because it is in a file of
	// the owner, is an error, and the steps after it still come.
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
	if err == nil {
		t.Errorf("changes of the owner:\n%s", out)
	}
	t.Logf("simple-panel setup after changes of the owner, in %v:\n%s", time.Since(began), out)
	for _, want := range []string{
		"MariaDB listens at more than 127.0.0.1", "fail2ban runs without the jail sshd", "APT::Periodic::Unattended-Upgrade off", "Turning cron.service on again",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the setup does not name %q", want)
		}
	}
	if property(t, "cron.service", "ActiveState") != "active" || property(t, backupTimer, "ActiveState") == "active" || strings.Contains(out, backupTimer) {
		t.Errorf("cron is off, or the backups are on again or named:\n%s", out)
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
	ctl("enable", "--now", backupTimer)
	again("the changes are taken back")

	// He has locked himself out with a rule, and turned the firewall off to get in again.
	output(t, "/usr/sbin/ufw", "disable")
	output(t, "/usr/sbin/ufw", "deny", "OpenSSH")
	if out := again("a rule that closed SSH"); !strings.Contains(out, "Removing a rule of the firewall: ufw deny OpenSSH\n") {
		t.Errorf("a rule that closed SSH:\n%s", out)
	}
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); strings.Contains(rules, "OpenSSH") || !strings.Contains(rules, "ufw allow 22/tcp ") {
		t.Errorf("after a rule that closed SSH:\n%s", rules)
	}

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
