package setup

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func TestPreflightAcceptsACleanServer(t *testing.T) {
	h := newHost(t)
	if err := h.Check(t.Context()); err != nil {
		t.Error(err)
	}
	// Something that listens on another port, or that connects to one of ours.
	h.write("/proc/net/tcp", procHeader+
		procSocket("0100007F:1F90", "0A", 5)+ // 127.0.0.1:8080
		procSocket("0100007F:01BB", "01", 6)) // established
	if err := h.Check(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestPreflightRefusesWithTheReason(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(*host)
		want    []string
	}{
		"Ubuntu": {func(h *host) {
			h.write("/etc/os-release", "PRETTY_NAME=\"Ubuntu 24.04.3 LTS\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n")
		}, []string{"Debian 13", "Ubuntu 24.04.3 LTS"}},
		"Debian 12": {func(h *host) {
			h.write("/etc/os-release", "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=debian\nVERSION_ID=\"12\"\n")
		}, []string{"Debian 13", "bookworm"}},
		"Debian testing": {func(h *host) {
			h.write("/etc/os-release", "PRETTY_NAME=\"Debian GNU/Linux forky/sid\"\nID=debian\n")
		}, []string{"Debian 13", "forky"}},
		"derivative": {func(h *host) {
			h.write("/etc/os-release", "PRETTY_NAME=\"Something 13\"\nID=something\nID_LIKE=debian\nVERSION_ID=\"13\"\n")
		}, []string{"Something 13"}},
		"another architecture": {func(h *host) { h.arch = "armhf" }, []string{"amd64 or arm64", "armhf"}},
		"container":            {func(h *host) { h.container = "lxc" }, []string{"container", "lxc"}},
		"no systemd": {func(h *host) {
			h.remove("/run/systemd/system")
		}, []string{"systemd"}},
		"little memory": {func(h *host) {
			h.write("/proc/meminfo", "MemTotal:        1015000 kB\nMemFree: 1 kB\n")
		}, []string{"2 GB of memory", "1.0 GB"}},
		"nginx":    {func(h *host) { h.packages["nginx"] = "installed" }, []string{"the package nginx is installed"}},
		"nginx 2":  {func(h *host) { h.packages["nginx-extras"] = "installed" }, []string{"the package nginx-extras is installed"}},
		"MariaDB":  {func(h *host) { h.packages["mariadb-server"] = "installed" }, []string{"the package mariadb-server is installed"}},
		"MySQL":    {func(h *host) { h.packages["mysql-community-server"] = "installed" }, []string{"mysql-community-server"}},
		"Apache":   {func(h *host) { h.packages["apache2"] = "installed" }, []string{"the package apache2 is installed"}},
		"unpacked": {func(h *host) { h.packages["apache2"] = "half-configured" }, []string{"the package apache2 is installed"}},
		"port 80": {func(h *host) {
			h.listen("00000000:0050", "caddy", 812)
		}, []string{"port 80 is in use by caddy (PID 812)"}},
		"port 443":  {func(h *host) { h.listen("0100007F:01BB", "haproxy", 9) }, []string{"port 443 is in use by haproxy (PID 9)"}},
		"port 8443": {func(h *host) { h.listen("00000000:20FB", "java", 9) }, []string{"port 8443 is in use by java (PID 9)"}},
		"port 3306": {func(h *host) { h.listen("00000000:0CEA", "mysqld", 9) }, []string{"port 3306 is in use by mysqld (PID 9)"}},
		"IPv6 only": {func(h *host) {
			h.write("/proc/net/tcp6", h.read("/proc/net/tcp6")+procSocket("00000000000000000000000000000000:0050", "0A", 77))
		}, []string{"port 80 is in use by an unknown process"}},
		"berth":      {func(h *host) { h.write("/etc/sudoers.d/berth", "x") }, []string{"berth", "/etc/sudoers.d/berth"}},
		"berth 2":    {func(h *host) { h.write("/var/lib/berth/manifest", "x") }, []string{"berth", "/var/lib/berth"}},
		"CloudPanel": {func(h *host) { h.write("/home/clp/x", "x") }, []string{"CloudPanel", "/home/clp"}},
		"HestiaCP":   {func(h *host) { h.write("/usr/local/hestia/x", "x") }, []string{"HestiaCP", "/usr/local/hestia"}},
		"a link": {func(h *host) {
			if err := os.MkdirAll(h.at("/var"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/data/www", h.at("/var/www")); err != nil {
				t.Fatal(err)
			}
		}, []string{"/var/www is a link", "/etc/fstab"}},
		"no IPv6":     {func(h *host) { h.remove("/proc/net/if_inet6") }, []string{"no IPv6 at all", "ipv6.disable=1"}},
		"name server": {func(h *host) { h.write("/etc/resolv.conf", "nameserver 169.254.169.254\nnameserver fe80::1%eth0\n") }, []string{"169.254.169.254", "apt-get install systemd-resolved", "getent hosts"}},
		"unused resolver": {func(h *host) {
			h.write("/etc/resolv.conf", "nameserver 169.254.169.254\n")
			h.write("/usr/lib/systemd/systemd-resolved", "")
		}, []string{"installed, but not used", "ln -sf"}},
		"iptables-persistent":   {func(h *host) { h.packages["iptables-persistent"] = "installed" }, []string{"a firewall of its own", "the package iptables-persistent is installed", "iptables-save", "apt-get remove iptables-persistent netfilter-persistent && apt-get install ufw", "ufw allow 3000/tcp"}},
		"netfilter-persistent":  {func(h *host) { h.packages["netfilter-persistent"] = "installed" }, []string{"the package netfilter-persistent is installed"}},
		"firewalld":             {func(h *host) { h.packages["firewalld"] = "installed" }, []string{"the package firewalld is installed", "firewall-cmd --list-all-zones"}},
		"nftables at the start": {func(h *host) { h.enabled["nftables.service"] = "enabled" }, []string{"nftables.service loads /etc/nftables.conf", "nft list ruleset", "systemctl disable --now nftables.service && apt-get install ufw"}},
		"nftables now":          {func(h *host) { h.units["nftables.service"] = "active" }, []string{"nftables.service loads"}},
		"no SSH":                {func(h *host) { h.remove("/usr/sbin/sshd") }, []string{"OpenSSH server", "not installed"}},
		"SSH options":           {func(h *host) { h.write("/etc/default/ssh", "# x\nSSHD_OPTS=\"-p 2200\"\n") }, []string{"/etc/default/ssh", "-p 2200"}},
		"SSH socket":            {func(h *host) { h.units["ssh.socket"] = "active" }, []string{"ssh.socket"}},
		"broken SSH":            {func(h *host) { h.fail["/usr/sbin/sshd -T"] = "Bad configuration option: nonsense" }, []string{"nonsense"}},
		// "sshd -T" reads the files. The options of the service and files that sshd has
		// not loaded yet make the running one listen elsewhere.
		"SSH port by option": {func(h *host) { h.sshdListens(650, 0, "/usr/sbin/sshd", 2200) }, []string{"listens on port 2200", "says port 22"}},
		"SSH port not loaded": {func(h *host) {
			h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
		}, []string{"listens on port 22,", "says port 2222"}},
		"one SSH port not loaded": {func(h *host) {
			h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 22\nPort 2222\n")
		}, []string{"listens on port 22,", "says port 22, 2222"}},
		"a second sshd": {func(h *host) {
			h.sshdListens(812, 0, "/usr/sbin/sshd", 2200)
			h.write("/proc/812/cmdline", "sshd: /usr/sbin/sshd -f /etc/ssh/second [listener] 0 of 10-100 startups\x00\x00")
		}, []string{"PID 812", "port 2200", "-f /etc/ssh/second", "another SSH server"}},
		"SSH stopped": {func(h *host) { h.sshdListens(650, 0, "/usr/sbin/sshd") }, []string{"no SSH server is running"}},
		"SSH replaced by an upgrade": {func(h *host) {
			h.sshdListens(650, 0, "/usr/sbin/sshd (deleted)", 2200)
		}, []string{"listens on port 2200"}},
		"only others call themselves sshd": {func(h *host) {
			h.sshdListens(650, 0, "/tmp/sshd", 22)
			h.sshdListens(651, 20000, "/usr/sbin/sshd", 22)
		}, []string{"no SSH server is running"}},
		"no drop-ins": {func(h *host) {
			h.write("/etc/ssh/sshd_config", "# Include /etc/ssh/sshd_config.d/*.conf\nUsePAM yes\n")
		}, []string{"Include /etc/ssh/sshd_config.d/*.conf"}},
		"include in a match block": {func(h *host) {
			h.write("/etc/ssh/sshd_config", "Match User x\n  Include /etc/ssh/sshd_config.d/*.conf\n")
		}, []string{"Include /etc/ssh/sshd_config.d/*.conf"}},
		"two reasons": {func(h *host) {
			h.packages["nginx"] = "installed"
			h.write("/home/clp/x", "x")
		}, []string{"the package nginx is installed", "CloudPanel"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			tt.prepare(h)
			before := h.snapshot()
			err := h.Check(t.Context())
			if err == nil {
				t.Fatal("accepted")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("no %q in: %v", want, err)
				}
			}
			if after := h.snapshot(); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("something was changed: %v", after)
			}
			for _, line := range h.lines() {
				if !strings.Contains(line, "sshd -T") && !strings.Contains(line, "dpkg-query") &&
					!strings.Contains(line, "systemd-detect-virt") && !strings.Contains(line, "is-active") && !strings.Contains(line, "systemctl show ") && !strings.Contains(line, "--print-architecture") {
					t.Errorf("ran %s", line)
				}
			}
		})
	}
}

func TestPreflightAcceptsItsOwnEarlierRun(t *testing.T) {
	h := newHost(t)
	h.packages["nginx"], h.packages["mariadb-server"], h.packages["mariadb-server-core"] = "installed", "installed", "installed"
	h.listen("00000000:0050", "nginx", 5)
	h.listen("00000000:20FB", "nginx", 5)
	h.listen("0100007F:0CEA", "mariadbd", 6)
	if err := h.Check(t.Context()); err == nil {
		t.Fatal("accepted without an earlier run")
	}
	h.write("/etc/simple-panel/setup.json", `{"Email": "a@example.com", "AdminUser": "admin", "AdminKey": "`+testKey+`"}`)
	if err := h.Check(t.Context()); err != nil {
		t.Error(err)
	}
	// What the setup did not install is still in the way.
	h.packages["apache2"] = "installed"
	h.listen("00000000:01BB", "apache2", 7)
	err := h.Check(t.Context())
	if err == nil || !strings.Contains(err.Error(), "port 443 is in use by apache2") || !strings.Contains(err.Error(), "the package apache2") {
		t.Errorf("Apache: %v", err)
	}
	h.write("/etc/simple-panel/setup.json", "{")
	if err := h.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "/etc/simple-panel/setup.json") {
		t.Errorf("a broken record: %v", err)
	}
}

func TestMain(m *testing.M) {
	reloadWait, pollDelay, resultPause = 0, 0, 0
	sysruntest.WithoutSync()
	os.Exit(m.Run())
}
