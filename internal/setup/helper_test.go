package setup

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	testKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUXMSOKz6vfnEt3hYZDPUmHmxsRTTFi+/dt6ffZ6lz admin@laptop"
	otherKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE3dLtrRaUJ/1hTAKl/OxpQ9Tx5N4eBYBnnNYRP2ztWT other"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("%s differs (go test ./internal/setup -update rewrites it):\n%s", path, got)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// host imitates a clean Debian 13 and the programs on it, with files in a
// directory of its own.
type host struct {
	*Setup
	*sysruntest.Fake
	t   *testing.T
	out *bytes.Buffer

	container string
	packages  map[string]string // name to status
	units     map[string]string // ActiveState, if not that of a service that runs
	enabled   map[string]string // UnitFileState, if not "enabled"
	rules     []string          // of ufw, as it prints them
	dns       map[string][]netip.Addr
	halves    map[string]string // "4" or "6" for a rule of which only that half is left
	settings  string            // of ufw, if not the defaults
	filtering bool              // ufw is active
	allows    bool              // ufw lets in what no rule is about
	passwords map[string]string // set with chpasswd
	accounts  []string          // of the panel
	audited   []string          // in its audit log, by root
	// loaded is what services have read, by the name of the unit.
	loaded map[string]string
	// running has the files that sshd has read, and runs is what it does for everybody
	// because of them. A test that changes loaded means a server that does something else.
	running, runs string
	// fail makes a program fail with this stderr if its command line contains the
	// key.
	fail map[string]string
	// kill ends the setup when so many programs have run: before the last one has
	// done anything, or after it.
	kill       int
	killBefore bool
	calls      int
	statuses   func(password string) int // of the panel
	before     func(line string)         // is called before a program does anything
	arch       string
	mainPID    string // of ssh.service; 650 if empty
	lost       string // a rule that ufw says it has added, but has not
	deaf       bool   // sshd does not read its configuration again when it is reloaded
	// trust is what Let's Encrypt says about the domain of the panel: "" if it
	// issues a certificate.
	trust string
	owned map[string]string // sites by their names
	auto  []string          // packages that apt would remove once nothing needs them

	unloaded  map[string]bool // rules that are only in the files of ufw
	deadRules bool            // the kernel takes no more rules
	noNetwork string          // what agent.EnsureNetwork says about a kernel that does not take its rules
	sshRead   time.Time       // when sshd has read its files, if not just now

	ntp       string   // "yes" once something sets the clock
	free      uint64   // on the disk, if not enough for swap
	inodes    int      // of sockets so far
	jails     []string // of fail2ban that are missing until it starts again
	lostRepos []string // that apt does not use
	upgrades  string   // what another file sets for them
	noDebian  bool     // somebody has cleared what Debian lets unattended-upgrades install
	jailsOff  []string // by the owner
	rejects   bool     // the policy of the firewall is his
	crashing  string   // a service that fails again and again
	crashes   int
	strict    bool   // nginx reads the files of the panel when it gets its main one
	broken    string // a service that ends as soon as it has started
	newKey    string // the next recovery key, if not recoveryKey
}

// recoveryKey is that of the backups on this server.
const recoveryKey = "RECOV-ERYKE-Y2345"

// backupConfig is what a repository of restic needs.
const backupConfig = "/var/backups/simple-panel/config"

// killed is what panics when the setup is killed.
type killed struct{}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{
		Fake: &sysruntest.Fake{}, t: t, container: "none", arch: "arm64",
		packages: map[string]string{"openssh-server": "installed", "apache2-bin": "installed", "nginx": "config-files", "libmariadb3": "installed"},
		units:    map[string]string{"nftables.service": "inactive"}, enabled: map[string]string{"nftables.service": "disabled"}, passwords: map[string]string{}, loaded: map[string]string{}, fail: map[string]string{},
		trust: "panel.example.com points to 192.0.2.99, this server is 203.0.113.7.", owned: map[string]string{},
	}
	h.Handle = h.handle
	h.start(t.TempDir())
	for path, content := range map[string]string{
		"/etc/os-release": "PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nNAME=\"Debian GNU/Linux\"\nVERSION_ID=\"13\"\nID=debian\n",
		"/proc/meminfo":   "MemTotal:        2024380 kB\nMemFree:          100000 kB\n",
		"/proc/swaps":     "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n",
		"/proc/net/tcp":   procHeader,
		"/proc/net/tcp6":  procHeader,
		"/usr/sbin/sshd":  "",
		"/etc/ssh/sshd_config": "# comment\nInclude /etc/ssh/sshd_config.d/*.conf\n" +
			"KbdInteractiveAuthentication no\nUsePAM yes\n",
		"/etc/passwd":     "root:x:0:0:root:/root:/bin/bash\nwww-data:x:33:33::/var/www:/usr/sbin/nologin\nsimple-panel:x:990:990::/var/lib/simple-panel/panel:/usr/sbin/nologin\nadmin:x:1001:1001::/home/admin:/bin/bash\n",
		"/etc/group":      "root:x:0:\nwww-data:x:33:\nstaff:x:50:\nsimple-panel:x:990:\nadmin:x:1001:\n",
		"/etc/login.defs": "UID_MIN\t\t\t 1000\nUID_MAX\t\t\t60000\nGID_MIN\t\t\t 1000\nGID_MAX\t\t\t60000\n",
		"/etc/shadow":     "root:*:20000:0:99999:7:::\nwww-data:*:20000:0:99999:7:::\nadmin:!:20000:0:99999:7:::\n", // as a cloud provider makes him
	} {
		h.write(path, content)
	}
	for _, dir := range []string{"/run/systemd/system", "/etc/systemd/system", "/etc/sudoers.d", "/etc/ssh/sshd_config.d", "/etc/apt/apt.conf.d", "/root", "/home/admin", "/var/log", "/var/lib"} {
		h.mkdir(dir)
	}
	h.sshdListens(650, 0, "/usr/sbin/sshd", 22)
	return h
}

// sshdListens makes a process of a user listen on these ports and on no other,
// on IPv6 sockets.
func (h *host) sshdListens(pid, uid int, program string, ports ...int) {
	h.t.Helper()
	dir := "/proc/" + strconv.Itoa(pid)
	h.remove(dir)
	h.write(dir+"/comm", "sshd\n")
	h.write(dir+"/status", fmt.Sprintf("Name:\tsshd\nUid:\t%[1]d\t%[1]d\t%[1]d\t%[1]d\n", uid))
	h.mkdir(dir + "/fd")
	link := func(target, path string) {
		if err := os.Symlink(target, h.at(path)); err != nil {
			h.t.Fatal(err)
		}
	}
	link(program, dir+"/exe")
	var kept []string
	for line := range strings.Lines(h.read("/proc/net/tcp6")) {
		if !strings.Contains(line, fmt.Sprintf(" %d0", pid)) {
			kept = append(kept, line)
		}
	}
	for i, port := range ports {
		inode := pid*1000 + i
		kept = append(kept, procSocket(fmt.Sprintf("00000000000000000000000000000000:%04X", port), "0A", inode))
		link(fmt.Sprintf("socket:[%d]", inode), fmt.Sprintf("%s/fd/%d", dir, i+3))
	}
	h.write("/proc/net/tcp6", strings.Join(kept, ""))
}

// start makes a new Setup on the same server, as another run of the program.
func (h *host) start(root string) {
	h.out = &bytes.Buffer{}
	h.Setup = New(h.Fake, h.out)
	h.root = root
	h.owner = func(int, int) (int, int) { return os.Getuid(), os.Getgid() }
	h.ensureRepo = func(ctx context.Context, r apt.Runner, repo apt.Repo, _ rpc.Progress) error {
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/add-repository", Args: []string{repo.Name}})
		return err
	}
	h.install = func(ctx context.Context, r apt.Runner, _ rpc.Progress, names ...string) error {
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/install", Args: names})
		return withStderr(err)
	}
	h.minimal = h.install
	h.room = func(string) (uint64, error) {
		if h.optional(swapFile) != "" { // which takes some of it
			return 0, nil
		}
		return cmp.Or(h.free, swapRoom), nil
	}
	h.addresses = func(_ context.Context, name string) ([]netip.Addr, error) { return h.dns[name], nil }
	h.self, h.getenv = 700, func(string) string { return "" }
	h.network = func(ctx context.Context, r sysrun.Runner) (string, error) {
		if h.noNetwork != "" {
			return h.noNetwork, nil
		}
		delete(h.units, networkUnit.unit) // it runs again
		return "", nil
	}
	h.nginxBase = func(ctx context.Context, r sysrun.Runner, _ rpc.Progress) error {
		if h.strict && (!strings.Contains(h.read(panelConf), "listen 443 ssl") || h.optional(panelCertificate) == "") {
			return errors.New("nginx rejected the configuration")
		}
		h.mkdir("/etc/simple-panel/nginx/sites")
		h.mkdir("/etc/simple-panel/tls")
		h.serve("nginx.service")
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/nginx-base"})
		return err
	}
	const retentionProblem = "/etc/simple-panel/backup/retention-problem" // which the test has written there
	h.backupsOn = func(ctx context.Context, r sysrun.Runner, _ rpc.Progress) (agent.LocalBackups, error) {
		const path = "/etc/simple-panel/backup/local.key"
		var local agent.LocalBackups
		known := h.optional(path) != ""
		if !known {
			h.write(path, cmp.Or(h.newKey, recoveryKey))
		}
		local.Key = h.read(path)
		if h.optional(backupConfig) == "" {
			if _, err := r.Run(ctx, sysrun.Cmd{Path: "/test/backups"}); err != nil {
				return local, err
			}
			h.write(backupConfig, "a repository")
			local.Lost = known
		}
		local.Elsewhere = h.optional(retentionProblem)
		return local, nil
	}
	h.backupsWork = func(context.Context, sysrun.Runner) error {
		if h.optional(backupConfig) != "a repository" {
			return errors.New("the config file is damaged")
		}
		return nil
	}
	h.exclusively = func(_ context.Context, _ sysrun.Runner, change func() error) error { return change() }
	h.spareMariaDB = h.exclusively
	h.forPackages = func(_ context.Context, r sysrun.Runner) (apt.Runner, error) {
		return sysruntest.Changer{Runner: r}, nil
	}
	h.nameOwner = func(_ sysrun.Runner, name ident.Domain) (string, error) { return h.owned[name.String()], nil }
	h.setEmail = func(ctx context.Context, r sysrun.Runner, email ident.Email, _ rpc.Progress) error {
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/email", Args: []string{email.String()}})
		return err
	}
	h.certify = func(ctx context.Context, r sysrun.Runner, _ rpc.Progress) (bool, string, error) {
		if h.trust != "" {
			return false, h.trust, nil
		}
		h.write(panelCertificate, issued(h.t, h.record.Domain.String()))
		_, err := r.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"reload-or-restart", "nginx.service"}})
		return true, "The certificate of Let's Encrypt covers " + h.record.Domain.String() + ".", err
	}
	h.behindGate = func(context.Context) (int, error) {
		if h.active("simple-panel.service") != "active" || h.broken == "simple-panel.service" {
			return 502, nil
		}
		return 200, nil
	}
	h.address = func() (netip.Addr, error) { return netip.MustParseAddr("203.0.113.7"), nil }
	h.greeting = func(context.Context, string) (string, error) { return "SSH-2.0-OpenSSH_10.0\r\n", nil }
	h.changedAt = func(path string) (time.Time, error) { // the time that a test can set
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}, err
		}
		return info.ModTime(), nil
	}
	h.request = func(_ context.Context, password string) (int, error) {
		if h.statuses != nil {
			return h.statuses(password), nil
		}
		if h.active("nginx.service") != "active" {
			return 0, errors.New("connection refused")
		}
		if conf := h.loaded["nginx.service"]; strings.Contains(conf, "deny all") && !strings.Contains(conf, "allow 127.0.0.") {
			return 403, nil
		}
		if !strings.Contains(h.loaded["nginx.service"], "auth_basic_user_file") {
			return 200, nil
		}
		file, err := os.ReadFile(h.at(gatePasswords))
		if err != nil && password != "" {
			return 403, nil
		}
		if string(file) == "panel:"+sha512crypt(password)+"\n" {
			return 200, nil
		}
		return 401, nil
	}
}

// issued is a certificate for a name with its key, by an authority.
func issued(t *testing.T, name string) string {
	t.Helper()
	key := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	issuer := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Authority"}}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
	}
	der := must(x509.CreateCertificate(rand.Reader, template, issuer, key.Public(), key))
	private := must(x509.MarshalPKCS8PrivateKey(key))
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})) + string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))
}

func sha512crypt(password string) string {
	return fmt.Sprintf("$6$salt$%x", sha256.Sum256([]byte(password)))
}

func answers() Answers {
	return Answers{
		Domain: must(ident.ParseDomain("panel.example.com")), Email: "a@example.com",
		AdminUser: "admin", AdminKey: must(ident.ParseSSHKey(testKey)),
	}
}

// setup runs the whole setup, as the command does.
func (h *host) setup(a Answers) error {
	h.t.Helper()
	h.start(h.root)
	if err := h.Check(h.t.Context()); err != nil {
		return err
	}
	getenv := h.getenv
	h.getenv = func(name string) string {
		if name == "SUDO_USER" {
			return a.AdminUser
		}
		return getenv(name)
	}
	if _, _, err := h.Administrator(h.t.Context()); err != nil {
		return err
	}
	return h.Setup.Run(h.t.Context(), a)
}

func (h *host) mustSetup(a Answers) {
	h.t.Helper()
	if err := h.setup(a); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) mkdir(path string) {
	h.t.Helper()
	if err := os.MkdirAll(h.at(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) write(path, content string) {
	h.t.Helper()
	h.mkdir(filepath.Dir(path))
	if err := os.WriteFile(h.at(path), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) read(path string) string {
	h.t.Helper()
	data, err := os.ReadFile(h.at(path))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *host) remove(path string) {
	h.t.Helper()
	if err := os.RemoveAll(h.at(path)); err != nil {
		h.t.Fatal(err)
	}
}

const procHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

func procSocket(address, state string, inode int) string {
	return fmt.Sprintf("   0: %s 00000000:0000 %s 00000000:00000000 00:00000000 00000000     0        0 %d 1 0000000000000000 100 0 0 10 0\n", address, state, inode)
}

// listen makes a program wait for connections at an address of /proc/net/tcp.
func (h *host) listen(address, program string, pid int) {
	h.t.Helper()
	h.inodes++
	inode := 1000 + h.inodes
	h.write("/proc/net/tcp", h.read("/proc/net/tcp")+procSocket(address, "0A", inode))
	dir := "/proc/" + strconv.Itoa(pid)
	h.write(dir+"/comm", program+"\n")
	h.mkdir(dir + "/fd")
	if err := os.Symlink(fmt.Sprintf("socket:[%d]", inode), h.at(fmt.Sprintf("%s/fd/%d", dir, inode))); err != nil {
		h.t.Fatal(err)
	}
}

// snapshot returns the modes and contents of all files.
func (h *host) snapshot() map[string]string {
	h.t.Helper()
	h.storeRules()
	files := map[string]string{}
	err := filepath.WalkDir(h.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		files[strings.TrimPrefix(path, h.root)] = fmt.Sprintf("%v %s", info.Mode(), data)
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return files
}

// lines returns the programs that were run.
func (h *host) lines() []string {
	var lines []string
	for _, c := range h.Calls() {
		lines = append(lines, strings.TrimSpace(c.Path+" "+strings.Join(c.Args, " ")))
	}
	return lines
}

func (h *host) ran(line string) int { return slices.Index(h.lines(), line) }

func (h *host) handle(c sysruntest.Call) (sysrun.Result, error) {
	h.calls++
	last := h.calls == h.kill
	if last && h.killBefore {
		panic(killed{})
	}
	res, err := h.program(c)
	if last {
		panic(killed{})
	}
	return res, err
}

func (h *host) program(c sysruntest.Call) (sysrun.Result, error) {
	line := c.Path + " " + strings.Join(c.Args, " ")
	if h.before != nil {
		h.before(line)
	}
	exit := func(code int, stdout, stderr string) (sysrun.Result, error) {
		return sysrun.Result{Stdout: stdout, Stderr: stderr}, &sysrun.ExitError{Cmd: c.Path, Code: code, Stderr: stderr}
	}
	ok := func(stdout string) (sysrun.Result, error) { return sysrun.Result{Stdout: stdout}, nil }
	for key, stderr := range h.fail {
		if strings.Contains(line, key) {
			return exit(1, "", stderr)
		}
	}
	name := ""
	if len(c.Args) > 0 {
		name = c.Args[len(c.Args)-1]
	}
	switch c.Path {
	case "/usr/bin/systemd-detect-virt":
		if h.container == "none" {
			return exit(1, "none\n", "")
		}
		return ok(h.container + "\n")
	case "/usr/bin/dpkg-query":
		var b strings.Builder
		for _, name := range slices.Sorted(maps.Keys(h.packages)) {
			fmt.Fprintf(&b, "%s %s\n", name, h.packages[name])
		}
		return ok(b.String())
	case timedatectl:
		if c.Args[0] == "show" {
			return ok(h.ntp + "\n")
		}
		h.ntp = "yes"
	case mkswap:
		if h.optional(swapFile) != "" {
			return exit(1, "", "cannot create it: File exists")
		}
		h.write(swapFile, "swap")
		if err := os.Chmod(h.at(swapFile), 0o600); err != nil {
			h.t.Fatal(err)
		}
	case "/test/install":
		for _, name := range c.Args {
			h.packages[name] = "installed"
		}
		if slices.Contains(c.Args, "ufw") {
			h.write(ufw, "")
		}
		if _, err := os.Stat(h.at("/usr/sbin/sshd")); err != nil && slices.Contains(c.Args, sshPackage) {
			h.write("/usr/sbin/sshd", "")
			delete(h.units, sshService)
			h.sshdListens(650, 0, "/usr/sbin/sshd", 22)
		}
		if slices.Contains(c.Args, "fail2ban") {
			h.mkdir("/etc/fail2ban/jail.d")
			h.mkdir("/etc/fail2ban/filter.d")
		}
	case aptMark:
		named := func(name string) bool { return slices.Contains(c.Args[1:], name) }
		if c.Args[0] == "showauto" {
			return ok(strings.Join(slices.DeleteFunc(slices.Clone(h.auto), func(name string) bool { return !named(name) }), "\n") + "\n")
		}
		h.auto = slices.DeleteFunc(h.auto, named)
	case systemctl:
		return h.systemctl(c.Args)
	case "/usr/sbin/sshd":
		if _, err := os.Stat(h.at(c.Path)); err != nil {
			return sysrun.Result{}, err
		}
		if h.active(sshService) != "active" {
			return exit(255, "", "Missing privilege separation directory: /run/sshd")
		}
		if c.Args[0] == "-T" {
			of := map[string]string{}
			if len(c.Args) == 3 {
				for _, field := range strings.Split(c.Args[2], ",") {
					key, value, _ := strings.Cut(field, "=")
					of[key] = value
				}
			}
			return ok(h.sshdConfigIn(h.root, of))
		}
	case "/usr/bin/ssh":
		// The running sshd tells which methods it offers.
		conf := h.loaded[sshService]
		if h.running != "" && conf == h.runs {
			args := map[string]string{}
			for i, arg := range c.Args[:len(c.Args)-1] {
				args[arg] = c.Args[i+1]
			}
			at := args["--"] // a connection to an address of this server comes from there
			of := map[string]string{"user": args["-l"], "host": at, "addr": at, "laddr": at, "lport": args["-p"]}
			if strings.Contains(conf, "usedns yes") {
				of["host"] = "localhost"
			}
			conf = h.sshdConfigIn(h.running, of)
		}
		if strings.Contains(conf, "refuseconnection yes") {
			return exit(255, "", "kex_exchange_identification: read: Connection reset by peer\n")
		}
		offered := []string{"publickey"}
		if strings.Contains(conf, "passwordauthentication yes") {
			offered = append(offered, "password")
		}
		if strings.Contains(conf, "kbdinteractiveauthentication yes") {
			offered = append(offered, "keyboard-interactive")
		}
		return exit(255, "", "x@127.0.0.1: Permission denied ("+strings.Join(offered, ",")+").\n")
	case "/usr/bin/getent":
		return ok(name + "         localhost\n")
	case ufw:
		return h.ufw(c.Args)
	case "/usr/sbin/iptables", "/usr/sbin/ip6tables":
		return ok(h.kernel(c.Path == "/usr/sbin/ip6tables"))
	case "/usr/bin/dpkg":
		return ok(h.arch + "\n")
	case "/usr/sbin/chpasswd":
		user, password, _ := strings.Cut(strings.TrimSuffix(c.Stdin, "\n"), ":")
		h.passwords[user] = password
	case "/usr/bin/openssl":
		return ok(sha512crypt(strings.TrimSuffix(c.Stdin, "\n")) + "\n")
	case fail2banClient:
		if name == "-t" {
			break
		}
		if name == "-d" {
			var b strings.Builder
			for _, jail := range jails {
				if !slices.Contains(h.jailsOff, jail) {
					fmt.Fprintf(&b, "['add', '%s', 'systemd']\n", jail)
				}
			}
			return ok(b.String())
		}
		if h.active("fail2ban.service") != "active" {
			return exit(255, "", "ERROR   Failed to access socket path: /var/run/fail2ban/fail2ban.sock. Is fail2ban running?")
		}
		running := slices.DeleteFunc(slices.Clone(jails), func(jail string) bool {
			return slices.Contains(h.jails, jail) || slices.Contains(h.jailsOff, jail)
		})
		if name == "status" {
			return ok(fmt.Sprintf("Status\n|- Number of jail:\t%d\n`- Jail list:\t%s\n", len(running), strings.Join(running, ", ")))
		}
		if c.Args[0] == "status" && !slices.Contains(running, name) {
			return exit(255, "", "Sorry but the jail '"+name+"' does not exist")
		}
	case "/usr/bin/apt-get": // indextargets
		var hosts []string
		repos, err := h.upstream()
		if err != nil {
			h.t.Fatal(err)
		}
		for _, repo := range repos {
			if !slices.Contains(h.lostRepos, repo.Name) {
				hosts = append(hosts, "https://"+repo.Host()+"/")
			}
		}
		return ok(strings.Join(hosts, "\n") + "\n")
	case "/usr/bin/apt-config":
		// All of its files, as "apt-config dump" shows them.
		var b strings.Builder
		list := ""
		for line := range strings.Lines(h.debianUpdates() + h.optional(apt.AutomaticConf) + h.optional("/etc/apt/apt.conf.d/99mine")) {
			line = strings.TrimSpace(line)
			switch name, begins := strings.CutSuffix(line, " {"); {
			case begins:
				list = name
			case line == "};":
				list = ""
			case list != "" && strings.HasPrefix(line, `"`):
				fmt.Fprintf(&b, "%s:: %s\n", list, line)
			default:
				b.WriteString(line + "\n")
			}
		}
		conf := b.String()
		if h.upgrades != "" {
			conf = strings.Replace(conf, `Unattended-Upgrade "1"`, `Unattended-Upgrade "`+h.upgrades+`"`, 1)
		}
		return ok(conf)
	case "/usr/sbin/visudo":
		if strings.Contains(c.Stdin, "damaged") {
			return exit(1, "", "stdin:1:9: syntax error")
		}
	case "/usr/bin/mariadb-admin":
		if h.active("mariadb.service") != "active" {
			return exit(1, "", "Can't connect to local server through socket '/run/mysqld/mysqld.sock' (2)")
		}
		return ok("mysqld is alive\n")
	case "/usr/bin/simple-panel":
		if c.As == nil {
			h.t.Errorf("%s runs as root", line)
		}
		if c.Args[0] == "fsop" {
			return h.fsop(c)
		}
		if c.As.UID != 990 || c.As.GID != 990 {
			h.t.Errorf("%s runs as %+v", line, *c.As)
		}
		if c.Args[0] == "ask-agent" {
			if h.crashing == "simple-panel-agent.service" || h.active("simple-panel-agent.service") != "active" {
				return exit(1, "", "ask-agent: connection refused")
			}
			return ok("")
		}
		if c.Args[0] == "audit" {
			h.audited = append(h.audited, strings.TrimSpace(strings.Join(c.Args[2:], " ")))
			return ok("")
		}
		if name == "--first" {
			if len(h.accounts) > 0 {
				return ok("")
			}
			return ok("FIRSTTOKEN\n")
		}
		if c.Args[0] == "accounts" && len(c.Args) == 1 {
			return ok("LOGIN\n" + strings.Join(h.accounts, "\n") + "\n")
		}
		if c.Args[0] == "setup-link" && c.Args[1] == "--new" {
			return ok("NEWTOKEN\n")
		}
		if !slices.Contains(h.accounts, name) {
			return exit(1, "", "there is no account with this login\n")
		}
		if c.Args[0] == "accounts" && slices.Equal(c.Args[1:3], []string{"--delete", "--"}) {
			h.accounts = slices.DeleteFunc(h.accounts, func(login string) bool { return login == name })
			return ok("The account is deleted.\n")
		}
		return ok("RESETTOKEN\n")
	}
	return ok("")
}

func (h *host) systemctl(args []string) (sysrun.Result, error) {
	unit := args[len(args)-1]
	switch args[0] {
	case "show":
		if slices.Contains(args, "--property=StateChangeTimestamp") {
			at := h.sshRead
			if at.IsZero() {
				at = time.Now().Add(time.Hour)
			}
			return sysrun.Result{Stdout: fmt.Sprintf("@%d\n", at.Unix())}, nil
		}
		if slices.Contains(args, "--property=MainPID") {
			return sysrun.Result{Stdout: cmp.Or(h.mainPID, "650") + "\n"}, nil
		}
		file := cmp.Or(h.enabled[unit], "enabled")
		load := "loaded"
		if file == "masked" {
			load = file
		}
		active, sub, restarts := h.active(unit), "running", 0
		if unit == swapUnit && !strings.Contains(h.read("/proc/swaps"), swapFile+" ") {
			active, sub = "inactive", "dead"
		}
		if unit == swapUnit && h.optional("/etc/systemd/system/"+swapUnit) == "" {
			file = ""
		}
		if unit == h.crashing { // systemd starts it again each time
			h.crashes++
			active, sub, restarts = []string{"active", "activating"}[h.crashes%2], []string{"running", "auto-restart"}[h.crashes%2], h.crashes
		}
		return sysrun.Result{Stdout: fmt.Sprintf("LoadState=%s\nActiveState=%s\nSubState=%s\nUnitFileState=%s\nNRestarts=%d\n", load, active, sub, file, restarts)}, nil
	case "enable":
		delete(h.enabled, unit)
		if unit == swapUnit {
			h.write("/proc/swaps", "Filename\n"+swapFile+" file 2097148 0 -2\n")
		}
	case "disable":
		h.enabled[unit] = "disabled"
		if unit == swapUnit && slices.Contains(args, "--now") {
			h.write("/proc/swaps", "Filename\n")
		}
	case "unmask":
		h.enabled[unit] = "disabled"
	case "mask":
		h.enabled[unit], h.units[unit] = "masked", "inactive"
	case "is-active":
		if h.units[unit] == "active" {
			return sysrun.Result{Stdout: "active\n"}, nil
		}
		return sysrun.Result{Stdout: "inactive\n"}, &sysrun.ExitError{Cmd: systemctl, Code: 3}
	case "reload", "restart", "reload-or-restart", "start":
		if h.enabled[unit] == "masked" {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: systemctl, Code: 1, Stderr: "Unit " + unit + " is masked."}
		}
		h.serve(unit)
		switch unit {
		case swapUnit:
			if h.optional(swapFile) != "swap" {
				return sysrun.Result{}, &sysrun.ExitError{Cmd: systemctl, Code: 1, Stderr: "swapon failed: Invalid argument"}
			}
			h.write("/proc/swaps", "Filename\n"+swapFile+" file 2097148 0 -2\n")
		case sshService:
			if h.deaf {
				break
			}
			h.sshRead = time.Time{}
			h.loaded[unit] = h.sshdConfig()
			h.running, h.runs = h.t.TempDir(), h.loaded[unit]
			if err := os.CopyFS(h.running+"/etc/ssh", os.DirFS(h.at("/etc/ssh"))); err != nil {
				h.t.Fatal(err)
			}
			var ports []int
			for _, m := range regexp.MustCompile(`listenaddress \[::\]:(\d+)`).FindAllStringSubmatch(h.loaded[unit], -1) {
				ports = append(ports, must(strconv.Atoi(m[1])))
			}
			h.sshdListens(650, 0, "/usr/sbin/sshd", ports...)
		case "nginx.service":
			h.loaded[unit] = h.optional(panelConf) + h.optional(allowList) + h.optional(panelCertificate)
		case "mariadb.service":
			h.loaded[unit] = h.optional(mariadbConf)
		case "fail2ban.service":
			h.loaded[unit] = h.optional(jailConf)
		}
	}
	return sysrun.Result{}, nil
}

// touchSSH gives the files of sshd another time.
func (h *host) touchSSH(at time.Time) {
	h.t.Helper()
	for _, path := range []string{"/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d", sshDropIn} {
		if err := os.Chtimes(h.at(path), at, at); err != nil {
			h.t.Fatal(err)
		}
	}
}

// ownPorts are those of the programs that listen in the end.
var ownPorts = []struct {
	port    int
	program string
}{{80, "nginx"}, {443, "nginx"}, {3306, "mariadbd"}}

func (h *host) active(unit string) string { return cmp.Or(h.units[unit], "active") }

// serve makes a service run and listen.
func (h *host) serve(unit string) {
	h.t.Helper()
	delete(h.units, unit)
	h.jails = nil
	for _, own := range ownPorts {
		if map[string]string{"nginx.service": "nginx", "mariadb.service": "mariadbd"}[unit] != own.program {
			continue
		}
		address := fmt.Sprintf("%s:%04X", sshd.Loopback, own.port)
		if !strings.Contains(h.read("/proc/net/tcp"), address) {
			h.listen(address, own.program, 800+own.port)
		}
	}
}

// stop ends a service.
func (h *host) stop(unit string) {
	h.t.Helper()
	h.units[unit] = "failed"
	for _, own := range ownPorts {
		if own.program[:5] != unit[:min(5, len(unit))] {
			continue
		}
		var kept []string
		for line := range strings.Lines(h.read("/proc/net/tcp")) {
			if !strings.Contains(line, fmt.Sprintf(":%04X", own.port)) {
				kept = append(kept, line)
			}
		}
		h.write("/proc/net/tcp", strings.Join(kept, ""))
		h.remove("/proc/" + strconv.Itoa(800+own.port))
	}
}

func (h *host) optional(path string) string {
	data, _ := os.ReadFile(h.at(path))
	return string(data)
}

// sshdConfig is the output of "sshd -T": the first value counts.
func (h *host) sshdConfig() string { return h.sshdConfigIn(h.root, nil) }

// matches tells whether a Match block applies to a connection, as sshd does it. It knows no
// groups of a user who does not exist.
func (h *host) matches(criteria string, of map[string]string) bool {
	user := of["user"]
	groups := []string{}
	for line := range strings.Lines(h.read("/etc/passwd")) {
		if f := strings.Split(line, ":"); f[0] == user {
			for line := range strings.Lines(h.read("/etc/group")) {
				if g := strings.Split(strings.TrimSpace(line), ":"); g[2] == f[3] || slices.Contains(strings.Split(g[3], ","), user) {
					groups = append(groups, g[0])
				}
			}
		}
	}
	fields := strings.Fields(criteria)
	for i := 0; i+1 < len(fields); i += 2 {
		var ok bool
		switch strings.ToLower(fields[i]) {
		case "user":
			ok = sshd.Match(fields[i+1], user)
		case "group":
			ok = slices.Contains(groups, fields[i+1])
		case "host":
			ok = fields[i+1] == of["host"]
		case "localaddress":
			ok = fields[i+1] == of["laddr"]
		case "localport":
			ok = fields[i+1] == of["lport"]
		case "address":
			network, err := netip.ParsePrefix(fields[i+1])
			if err != nil {
				h.t.Fatal(err)
			}
			ok = network.Contains(netip.MustParseAddr(of["addr"]))
		default:
			h.t.Fatalf("Match %s", criteria)
		}
		if !ok {
			return false
		}
	}
	return true
}

// sshdConfigIn reads the files below root, and also applies the Match blocks for a
// connection, given as for "sshd -T -C".
func (h *host) sshdConfigIn(root string, of map[string]string) string {
	user := of["user"]
	values := map[string]string{
		"passwordauthentication": "yes", "kbdinteractiveauthentication": "yes", "permitrootlogin": "without-password", "exposeauthinfo": "no",
		"pubkeyauthentication": "yes", "authenticationmethods": "any", "authorizedkeysfile": ".ssh/authorized_keys .ssh/authorized_keys2", "strictmodes": "yes",
		"pubkeyacceptedalgorithms": "ssh-ed25519,ecdsa-sha2-nistp256,rsa-sha2-512,rsa-sha2-256", "requiredrsasize": "1024",
		"usedns": "no", "refuseconnection": "no",
	}
	set := map[string]bool{}
	var ports, addresses []string
	matched := map[string]string{}
	lists, matchedLists := map[string][]string{}, map[string][]string{}
	files, err := filepath.Glob(filepath.Join(root, "/etc/ssh/sshd_config.d/*.conf"))
	if err != nil {
		h.t.Fatal(err)
	}
	for _, file := range append(files, filepath.Join(root, "/etc/ssh/sshd_config")) {
		data, err := os.ReadFile(file)
		if err != nil {
			h.t.Fatal(err)
		}
		match := ""
		for line := range strings.Lines(string(data)) {
			key, value, _ := strings.Cut(strings.Replace(strings.TrimSpace(line), "=", " ", 1), " ")
			key = strings.Replace(strings.ToLower(key), "challengeresponse", "kbdinteractive", 1) // its old name
			value = strings.Trim(value, `"`)
			if key == "match" {
				match = value
				continue
			}
			_, known := values[key]
			list := strings.HasPrefix(key, "allow") || strings.HasPrefix(key, "deny")
			if match != "" {
				switch {
				case user == "" || !known && !list || !h.matches(match, of):
				case list:
					matchedLists[key] = append(matchedLists[key], strings.Fields(value)...)
				case matched[key] == "":
					matched[key] = value
				}
				continue
			}
			if list {
				lists[key] = append(lists[key], strings.Fields(value)...)
			}
			switch key {
			case "port":
				ports = append(ports, value)
			case "listenaddress":
				addresses = append(addresses, value)
			}
			if known && !set[key] {
				values[key], set[key] = value, true
			}
		}
	}
	maps.Copy(values, matched)
	// sshd prints the names that are left.
	if list := values["pubkeyacceptedalgorithms"]; strings.ContainsAny(list[:1], "+-^") {
		const usual = "ssh-ed25519,ecdsa-sha2-nistp256,rsa-sha2-512,rsa-sha2-256"
		values["pubkeyacceptedalgorithms"] = strings.Join(slices.DeleteFunc(strings.Split(usual, ","), func(name string) bool {
			return list[0] == '-' && slices.ContainsFunc(strings.Split(list[1:], ","), func(p string) bool { return sshd.Match(p, name) })
		}), ",")
	}
	maps.Copy(lists, matchedLists) // those of all blocks together replace the general one
	if ports == nil {
		ports = []string{"22"}
	}
	var b strings.Builder
	for _, address := range addresses {
		fmt.Fprintf(&b, "listenaddress %s:%s\n", address, ports[0])
	}
	for _, port := range ports {
		if addresses != nil {
			break
		}
		fmt.Fprintf(&b, "listenaddress [::]:%[1]s\nlistenaddress 0.0.0.0:%[1]s\n", port)
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		fmt.Fprintf(&b, "%s %s\n", key, values[key])
	}
	for _, key := range slices.Sorted(maps.Keys(lists)) {
		for _, entry := range lists[key] {
			fmt.Fprintln(&b, key, entry)
		}
	}
	return b.String()
}

func (h *host) ufw(args []string) (sysrun.Result, error) {
	defer h.storeRules()
	switch line := strings.Join(args, " "); {
	case line == "show added":
		return sysrun.Result{Stdout: "Added user rules (see 'ufw status' for running firewall):\n" + strings.Join(h.rules, "")}, nil
	case line == "status verbose":
		if !h.filtering {
			return sysrun.Result{Stdout: "Status: inactive\n"}, nil
		}
		policy := map[bool]string{true: "allow", false: "deny"}[h.allows]
		if h.rejects {
			policy = "reject"
		}
		return sysrun.Result{Stdout: "Status: active\nLogging: on (low)\nDefault: " + policy + " (incoming), allow (outgoing), disabled (routed)\n"}, nil
	case args[0] == "allow" && args[1] == h.lost:
	case line == "reload":
		if !h.deadRules {
			h.unloaded = nil
		}
	case slices.Contains([]string{"allow", "limit", "deny", "delete"}, args[0]):
		u := h.stored()
		if !u.Change(args...) {
			h.t.Errorf("there is no rule for ufw %s", line)
		}
		h.halves, h.rules = u.Halves, nil
		for _, rule := range u.Rules {
			h.rules = append(h.rules, strings.TrimSpace(rule)+"\n")
		}
	case line == "default deny incoming":
		h.allows = false
	case line == "--force enable":
		h.write("/etc/ufw/ufw.conf", "ENABLED=yes\n")
		h.filtering = true
	}
	return sysrun.Result{}, nil
}

// fsop does what "simple-panel fsop" does, without its checks.
func (h *host) fsop(c sysruntest.Call) (sysrun.Result, error) {
	path := h.at(filepath.Join(c.Args[2], c.Args[3]))
	var err error
	var out []byte
	switch c.Args[1] {
	case "mkdir-all":
		err = os.MkdirAll(path, 0o700)
	case "write-file":
		err = os.WriteFile(path, []byte(c.Stdin), 0o600)
	case "read-tail":
		out, err = os.ReadFile(path)
	default:
		err = errors.New("unknown operation")
	}
	if err != nil {
		return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: err.Error()}
	}
	return sysrun.Result{Stdout: string(out)}, nil
}

// storeRules writes the files that ufw has for h.rules. Only they tell for which kind of
// addresses a rule is.
func (h *host) storeRules() {
	h.t.Helper()
	h.mkdir("/proc/sys/net/ipv6")
	if h.filtering && h.optional("/etc/ufw/ufw.conf") == "" { // a test has turned it on
		h.write("/etc/ufw/ufw.conf", "ENABLED=yes\n")
	}
	h.stored().Write(h.t, h.root)
	if h.settings != "" {
		h.write("/etc/default/ufw", h.settings)
	}
}

// stored returns the rules as ufw has them.
func (h *host) stored() *firewalltest.Ufw {
	return &firewalltest.Ufw{
		Rules: h.rules, Halves: h.halves, NoIPv6: h.settings != "" && !strings.HasPrefix(h.settings, "IPV6=yes"),
		Applications: map[string]string{"'Nginx Full'": "80,443/tcp"},
	}
}

// kernel returns the rules as "iptables -S" prints them.
func (h *host) kernel(ipv6 bool) string { return h.stored().Kernel(ipv6, h.unloaded) }

// debianUpdates is what Debian has unattended-upgrades install.
func (h *host) debianUpdates() string {
	if h.noDebian {
		return ""
	}
	return "Unattended-Upgrade::Origins-Pattern {\n\t\"origin=Debian,codename=${distro_codename}-security,label=Debian-Security\";\n};\n"
}
