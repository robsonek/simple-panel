//go:build vm

package vm

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// An SFTP place for backups trusts the server only by its pinned host key: restic has
// StrictHostKeyChecking=yes and that one known_hosts file. A changed server key must make
// the backup fail. The SFTP private key and the known_hosts are root-only, and no other
// user can read them.
func TestSftpHostKeyIsPinned(t *testing.T) {
	webServer(t)
	needBackups(t)
	output(t, "/usr/sbin/useradd", "--uid", "1500", "--create-home", "--shell", "/bin/sh", "storage")
	fingerprint := strings.Fields(output(t, "/usr/bin/ssh-keygen", "-l", "-f", "/etc/ssh/ssh_host_ed25519_key.pub"))[1]
	args := []string{"backup", "setup", "--non-interactive", "--sftp", "storage@127.0.0.1:panel/server1", "--sftp-fingerprint"}
	out, err := simplePanel(append(args, fingerprint)...)
	public := regexp.MustCompile(`(?m)^ssh-ed25519 \S+.*$`).FindString(out)
	if err == nil || public == "" {
		t.Fatalf("the first setup should print the key and fail: %v\n%s", err, out)
	}
	output(t, "/usr/bin/install", "-d", "-o", "storage", "-g", "storage", "-m", "0700", "/home/storage/.ssh", "/home/storage/panel")
	if err := os.WriteFile("/home/storage/.ssh/authorized_keys", []byte(public+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, append(args, fingerprint)...)

	// The SFTP private key and the known_hosts are root-only; no other user can read the key.
	keyFile := "/etc/simple-panel/backup/sftp_key"
	hostsFile := "/etc/simple-panel/backup/sftp_known_hosts"
	checkOwner(t, keyFile, 0, 0, 0o600)
	checkOwner(t, hostsFile, 0, 0, 0o600)
	for _, who := range []string{"simple-panel", "www-data", "nobody"} {
		if out := asUser(credential(t, who), "cat "+keyFile+" 2>&1"); !strings.Contains(out, "Permission denied") {
			t.Errorf("%s can read the SFTP key: %.80q", who, out)
		}
	}

	shop(t, "shop.test", "8.4", "shop")
	mustRun(t, "backup", "run")

	// A changed server key (here a wrong line in known_hosts) must make the backup fail.
	good, err := os.ReadFile(hostsFile)
	if err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", "/root/sp-fake-host")
	fakePub := strings.Fields(string(output(t, "/usr/bin/ssh-keygen", "-y", "-f", "/root/sp-fake-host")))
	wrong := "127.0.0.1 " + fakePub[0] + " " + fakePub[1] + "\n"
	if err := os.WriteFile(hostsFile, []byte(wrong), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := simplePanel("backup", "run"); err == nil {
		t.Errorf("a backup succeeded although the server key does not match the pinned one:\n%s", out)
	} else {
		t.Logf("a changed server key was refused: %v\n%.400s", err, out)
	}
	if err := os.WriteFile(hostsFile, good, 0o600); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "backup", "run") // works again once the real key is back
}
