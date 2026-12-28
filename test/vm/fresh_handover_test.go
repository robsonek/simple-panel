//go:build vm

package vm

import (
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// Keep setup and the documented SSH confirmation separate. Recheck the
// resulting policy after an actual guest reboot, without rerunning setup.
func TestSetupFreshAdminHandover(t *testing.T) {
	after := exists(rebootFile)()
	key := "/root/sp-test-firstadmin"
	if !after {
		freshInstall(t)
		stopDailyApt(t)
		idleDailyApt(t)
		outsideNetwork(t)
		path, public := newKey(t, "firstadmin")
		key = path
		out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
		refreshed(t)
		b := newBrowser(clientIP(2))
		if a := b.get(t, "/sites"); a.status != 401 {
			t.Fatalf("expected the nginx gate, got %d", a.status)
		}
		if b.peer != out.find(t, "^ +((?:[0-9A-F]{2}:){31}[0-9A-F]{2})$") {
			t.Fatal("certificate fingerprint differs from the setup output")
		}
		b.gate = out.gate(t)
		if a := b.get(t, "/sites"); a.status != 303 || a.header.Get("Location") != "/login" {
			t.Fatal("expected a separate panel login")
		}
		checkSessionCookie(t, b.signIn(t, "admin", b.createAccount(t, out.link(t), "admin")), false)
		keys := asksAsRoot(t).keys()
		if !slices.Contains(keys, "backup-no-remote") {
			t.Error("missing warning for a local-only backup")
		}
		conf := output(t, "/usr/sbin/sshd", "-T")
		// Root can get in until the new administrator has shown that he can: a setup that closed this by
		// itself could lock the owner out.
		if !regexp.MustCompile(`(?m)^permitrootlogin (yes|without-password|prohibit-password)$`).MatchString(conf) {
			t.Errorf("sshd before the confirmation: %q", regexp.MustCompile(`(?m)^(permitrootlogin|passwordauthentication) .*$`).FindAllString(conf, -1))
		}
		if !slices.Contains(keys, "ssh-open") || !strings.Contains(b.get(t, "/sites").body, "sudo simple-panel ssh confirm") {
			t.Errorf("SSH confirmation missing from the panel or status: %q", keys)
		}
		checkLoginOverSSH(t, key)
		if said, err := ssh(t, clientIP(3), "admin@"+serverIP, proof{key: key}, "sudo -n simple-panel ssh confirm"); err != nil {
			t.Fatalf("SSH confirmation from the new administrator's key session: %v\n%s", err, said)
		}
		within(t, time.Minute, "the SSH warning clears", func() bool {
			page := b.get(t, "/sites")
			return page.status == 200 && !strings.Contains(page.body, "sudo simple-panel ssh confirm")
		})
	} else {
		if err := os.Remove(rebootFile); err != nil {
			t.Fatal(err)
		}
		outsideNetwork(t)
	}
	for _, unit := range []string{agentUnit, serveUnit, agentSock, serveSock, backupTimer, "ssh.service", "nginx.service", "fail2ban.service", "mariadb.service"} {
		waitActive(t, unit)
	}
	// Setup can load the firewall directly. After reboot systemd must do it.
	if property(t, "ufw.service", "UnitFileState") != "enabled" {
		t.Error("UFW is not enabled at boot")
	}
	if after {
		waitActive(t, "ufw.service")
	}
	checkOpenPorts(t)
	checkSSHClosed(t, true)
	checkLoginOverSSH(t, key)
	checkGuardUnit(t)
	checkOwnedByPanel(t)
	cred := credential(t, api.PanelUser)
	checkOwner(t, api.SocketPath, 0, cred.Gid, os.ModeSocket|0o660)
	checkOwner(t, webSocket, cred.Uid, uint32(gidOf(t, "www-data")), os.ModeSocket|0o660)
	checkOwner(t, localKey, 0, 0, 0o600)
	checkOwner(t, localRepo, 0, 0, os.ModeDir|0o700)
	checkOwner(t, "/etc/simple-panel/setup.json", 0, 0, 0o600)
	checkOwner(t, "/etc/simple-panel/gate.htpasswd", 0, uint32(gidOf(t, "www-data")), 0o640)
	if state := firewallState(t); !state.Active || state.Incoming != "deny" || len(state.Fixed) != 5 || len(state.Rules) != 0 {
		t.Error("unexpected initial firewall policy")
	}
	eventually(t, "three default fail2ban jails", func() bool {
		out, _ := exec.Command("/usr/bin/fail2ban-client", "status").Output()
		return strings.Contains(string(out), "simple-panel-gate, simple-panel-login, sshd")
	})
	within(t, time.Minute, "only the remote backup remains to set up out of the two warnings", func() bool {
		keys := asksAsRoot(t).keys()
		return !slices.Contains(keys, "ssh-open") && slices.Contains(keys, "backup-no-remote")
	})
	if !after && !t.Failed() {
		write(t, rebootFile, "")
	}
}
