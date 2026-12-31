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
		// As many providers hand a server out. The image of these machines accepts no passwords from the start.
		write(t, "/etc/ssh/sshd_config.d/50-cloud-init.conf", "PasswordAuthentication yes\n")
		output(t, "/usr/bin/systemctl", "restart", "ssh.service")
		path, public := newKey(t, "firstadmin")
		key = path
		out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
		for _, name := range []string{"UID_MAX", "GID_MAX"} { // or the next account after a site has the number of one
			if lines := regexp.MustCompile(`(?m)^`+name+`\s.*$`).FindAllString(string(readOptional("/etc/login.defs")), -1); len(lines) != 1 || strings.Fields(lines[0])[1] != "19999" {
				t.Errorf("the highest number of an account: %q", lines)
			}
		}
		refreshed(t)
		b := newBrowser(clientIP(2))
		if a := b.get(t, "/sites"); a.status != 303 || a.header.Get("Location") != "/login" {
			t.Fatalf("expected the sign-in of the panel, got %d", a.status)
		}
		if b.peer != out.find(t, "^ +((?:[0-9A-F]{2}:){31}[0-9A-F]{2})$") {
			t.Fatal("certificate fingerprint differs from the setup output")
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
		if advised, _ := b.advised(t); !slices.Contains(advised, "ssh-passwords") || strings.Contains(b.get(t, "/sites").body, "sudo simple-panel ssh confirm") {
			t.Errorf("SSH confirmation missing among the recommendations, or a warning on every page: %q", advised)
		}
		checkLoginOverSSH(t, key)
		if said, err := ssh(t, clientIP(3), "admin@"+serverIP, proof{key: key}, "sudo -n simple-panel ssh confirm"); err != nil {
			t.Fatalf("SSH confirmation from the new administrator's key session: %v\n%s", err, said)
		}
		within(t, time.Minute, "the recommendation about SSH goes", func() bool {
			page := b.get(t, "/server")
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
	if exists("/etc/simple-panel/gate.htpasswd")() {
		t.Error("a new server has a password in front of the panel")
	}
	if state := firewallState(t); !state.Active || !state.Refuses || len(state.Fixed) != 4 || len(state.Rules)+len(state.Others) != 0 {
		t.Error("unexpected initial firewall policy")
	}
	eventually(t, "the jail of fail2ban", func() bool {
		out, _ := exec.Command("/usr/bin/fail2ban-client", "status").Output()
		return strings.Contains(string(out), "Jail list:\tsshd\n")
	})
	within(t, time.Minute, "only the remote backup remains to set up", func() bool {
		status := asksAsRoot(t)
		return slices.Contains(status.keys(), "backup-no-remote") && !slices.Contains(status.recommended(), "ssh-passwords")
	})
	if !after && !t.Failed() {
		write(t, rebootFile, "")
	}
}
