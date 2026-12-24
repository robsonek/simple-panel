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

	"github.com/robsonek/simple-panel/internal/apt"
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
	half       bool   // useradd is killed before it creates the home directory
	// trust is what Let's Encrypt says about the domain of the panel: "" if it
	// issues a certificate.
	trust string
	owned map[string]string // sites by their names
	auto  []string          // packages that apt would remove once nothing needs them

	unloaded  map[string]bool // rules that are only in the files of ufw
	deadRules bool            // the kernel takes no more rules
	sshRead   time.Time       // when sshd has read its files, if not just now

	inodes    int      // of sockets so far
	jails     []string // of fail2ban that are missing until it starts again
	lostRepos []string // that apt does not use
	upgrades  string   // what another file sets for them
	jailsOff  []string // by the owner
	rejects   bool     // the policy of the firewall is his
	crashing  string   // a service that fails again and again
	crashes   int
	strict    bool   // nginx reads the files of the panel when it gets its main one
	broken    string // a service that ends as soon as it has started
}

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
		"/etc/os-release":    "PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nNAME=\"Debian GNU/Linux\"\nVERSION_ID=\"13\"\nID=debian\n",
		"/proc/meminfo":      "MemTotal:        2024380 kB\nMemFree:          100000 kB\n",
		"/proc/net/tcp":      procHeader,
		"/proc/net/tcp6":     procHeader,
		"/proc/net/if_inet6": "",
		"/etc/resolv.conf":   "nameserver 192.0.2.53\n",
		"/usr/sbin/sshd":     "",
		"/etc/default/ssh":   "# Options to pass to sshd\nSSHD_OPTS=\n",
		"/etc/ssh/sshd_config": "# comment\nInclude /etc/ssh/sshd_config.d/*.conf\n" +
			"KbdInteractiveAuthentication no\nUsePAM yes\n",
		"/etc/passwd": "root:x:0:0:root:/root:/bin/bash\nwww-data:x:33:33::/var/www:/usr/sbin/nologin\nsimple-panel:x:990:990::/var/lib/simple-panel/panel:/usr/sbin/nologin\n",
		"/etc/group":  "root:x:0:\nwww-data:x:33:\nstaff:x:50:\nsimple-panel:x:990:\n",
		"/etc/shadow": "root:*:20000:0:99999:7:::\nwww-data:*:20000:0:99999:7:::\n",
	} {
		h.write(path, content)
	}
	for _, dir := range []string{"/run/systemd/system", "/etc/sudoers.d", "/etc/ssh/sshd_config.d", "/etc/apt/apt.conf.d", "/home", "/var/log", "/var/lib"} {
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
	h.ensureRepo = func(ctx context.Context, r sysrun.Runner, repo apt.Repo, _ rpc.Progress) error {
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/add-repository", Args: []string{repo.Name}})
		return err
	}
	h.install = func(ctx context.Context, r sysrun.Runner, _ rpc.Progress, names ...string) error {
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/install", Args: names})
		return withStderr(err)
	}
	h.minimal = h.install
	h.addresses = func(_ context.Context, name string) ([]netip.Addr, error) { return h.dns[name], nil }
	h.self, h.getenv = 700, func(string) string { return "" }
	h.nginxBase = func(ctx context.Context, r sysrun.Runner, _ rpc.Progress) error {
		if h.strict && (!strings.Contains(h.read(panelConf), "listen 8443") || h.optional(panelCertificate) == "") {
			return errors.New("nginx rejected the configuration")
		}
		h.mkdir("/etc/simple-panel/nginx/sites")
		h.mkdir("/etc/simple-panel/tls")
		h.serve("nginx.service")
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/nginx-base"})
		return err
	}
	h.exclusively = func(_ context.Context, _ sysrun.Runner, change func() error) error { return change() }
	h.nameOwner = func(_ sysrun.Runner, name ident.Domain) (string, error) { return h.owned[name.String()], nil }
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
	case "/test/install":
		for _, name := range c.Args {
			h.packages[name] = "installed"
		}
		if slices.Contains(c.Args, "ufw") {
			h.write(ufw, "")
		}
		if slices.Contains(c.Args, "fail2ban") {
			h.mkdir("/etc/fail2ban/jail.d")
			h.mkdir(filterDir)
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
	case "/usr/sbin/useradd":
		h.write("/etc/passwd", h.read("/etc/passwd")+name+":x:1000:1000:Administrator:/home/"+name+":/bin/bash\n")
		h.write("/etc/group", h.read("/etc/group")+name+":x:1000:\n")
		h.write("/etc/shadow", h.read("/etc/shadow")+name+":!:20000:0:99999:7:::\n")
		if h.half {
			panic(killed{})
		}
		h.mkdir("/home/" + name)
	case "/usr/bin/dpkg":
		return ok(h.arch + "\n")
	case "/usr/sbin/mkhomedir_helper":
		h.mkdir("/home/" + c.Args[0])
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
		running := slices.DeleteFunc([]string{"simple-panel-gate", "simple-panel-login", "sshd"}, func(jail string) bool {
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
		for _, repo := range repositories {
			if !slices.Contains(h.lostRepos, repo.Name) {
				hosts = append(hosts, "https://"+repo.Host()+"/")
			}
		}
		return ok(strings.Join(hosts, "\n") + "\n")
	case "/usr/bin/apt-config":
		conf := h.optional(updatesConf)
		if h.upgrades != "" {
			conf = strings.Replace(conf, `Unattended-Upgrade "1"`, `Unattended-Upgrade "`+h.upgrades+`"`, 1)
		}
		return ok(conf)
	case "/usr/bin/sudo":
		// It reads all files, and leaves out a damaged one.
		var b strings.Builder
		fmt.Fprintf(&b, "Matching Defaults entries for %[1]s on server:\n    env_reset, mail_badpass\n\nUser %[1]s may run the following commands on server:\n", name)
		for _, file := range []string{sudoersPath, "/etc/sudoers.d/zz-mine"} {
			for _, m := range regexp.MustCompile(`(?m)^`+name+` ALL=(\(.*)$`).FindAllStringSubmatch(h.optional(file), -1) {
				fmt.Fprintf(&b, "    %s\n", strings.Replace(strings.Replace(m[1], "(ALL:ALL)", "(ALL : ALL)", 1), "NOPASSWD:ALL", "NOPASSWD: ALL", 1))
			}
		}
		return ok(b.String())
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
		if !slices.Contains(h.accounts, name) {
			return exit(1, "", "there is no account with this login\n")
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
		if unit == h.crashing { // systemd starts it again each time
			h.crashes++
			active, sub, restarts = []string{"active", "activating"}[h.crashes%2], []string{"running", "auto-restart"}[h.crashes%2], h.crashes
		}
		return sysrun.Result{Stdout: fmt.Sprintf("LoadState=%s\nActiveState=%s\nSubState=%s\nUnitFileState=%s\nNRestarts=%d\n", load, active, sub, file, restarts)}, nil
	case "enable":
		delete(h.enabled, unit)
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
		"usedns": "no",
	}
	set := map[string]bool{}
	var ports []string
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
			if key == "port" {
				ports = append(ports, value)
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
	for _, port := range ports {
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
	case args[0] == "allow" || args[0] == "limit" || args[0] == "deny":
		what, note := args, ""
		if i := slices.Index(args, "comment"); i >= 0 {
			what, note = args[:i], " comment '"+args[i+1]+"'"
		}
		// ufw has one rule about the same connections for each kind of addresses. If the
		// action, the log or the comment differs, the new one takes the place of the old.
		text, families := "ufw "+strings.Join(what, " "), "46"
		if i := slices.Index(what, "from"); i >= 0 {
			for all, family := range map[string]string{"0.0.0.0/0": "4", "::/0": "6"} {
				if what[i+1] == all { // it prints that without the address
					families = family
					text = "ufw " + strings.Join(append(slices.Clone(what[:slices.Index(what, "proto")]), what[len(what)-1]+"/"+what[slices.Index(what, "proto")+1]), " ")
				}
			}
		}
		about := func(rule string) string {
			tuple, _ := tupleOf(h.t, rule)
			_, about, _ := strings.Cut(tuple, " ")
			return about
		}
		if h.halves == nil {
			h.halves = map[string]string{}
		}
		at := len(h.rules)
		var rules []string
		for i, r := range h.rules {
			old, _, _ := strings.Cut(strings.TrimSpace(r), " comment ")
			_, had := tupleOf(h.t, old)
			had = cmp.Or(h.halves[old], had)
			if about(old) != about(text) {
				rules = append(rules, r)
				continue
			}
			at = min(at, i)
			left := strings.Trim(had, families)
			switch {
			case old == text: // both halves become one rule again
				families += left
				delete(h.halves, old)
			case left != "":
				h.halves[old] = left
				rules = append(rules, r)
			default:
				delete(h.halves, old)
			}
		}
		if len(families) == 1 {
			h.halves[text] = families
		}
		h.rules = slices.Insert(rules, min(at, len(rules)), text+note+"\n")
	case args[0] == "delete":
		rule := fmt.Sprintf("ufw allow %s comment '%s'\n", args[2], args[4])
		i := slices.Index(h.rules, rule)
		if i < 0 {
			h.t.Errorf("there is no rule for ufw %s", line)
			break
		}
		h.rules = slices.Delete(slices.Clone(h.rules), i, i+1)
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
	var files [2]strings.Builder
	for _, rule := range h.rules {
		text, _, _ := strings.Cut(strings.TrimSpace(rule), " comment ")
		tuple, families := tupleOf(h.t, text)
		if half := h.halves[text]; half != "" {
			families = half
		}
		for i, any := range []string{"0.0.0.0/0", "::/0"} {
			if tuple != "" && strings.Contains(families, []string{"4", "6"}[i]) {
				fmt.Fprintf(&files[i], "### tuple ### %s\n-A ufw-user-input ...\n", strings.ReplaceAll(tuple, "ANY", any))
			}
		}
	}
	h.mkdir("/proc/sys/net/ipv6")
	if h.filtering && h.optional("/etc/ufw/ufw.conf") == "" { // a test has turned it on
		h.write("/etc/ufw/ufw.conf", "ENABLED=yes\n")
	}
	h.write("/etc/default/ufw", cmp.Or(h.settings, "IPV6=yes\n"))
	h.write("/etc/ufw/user.rules", "*filter\n"+files[0].String())
	h.write("/etc/ufw/user6.rules", "*filter\n"+files[1].String())
}

// kernel returns the rules as "iptables -S" prints them.
func (h *host) kernel(ipv6 bool) string {
	chain, family, any := "ufw-user-input", "4", "0.0.0.0/0"
	if ipv6 {
		chain, family, any = "ufw6-user-input", "6", "::/0"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "-N %s\n", chain)
	for _, rule := range h.rules {
		text, _, _ := strings.Cut(strings.TrimSpace(rule), " comment ")
		tuple, families := tupleOf(h.t, text)
		families = cmp.Or(h.halves[text], families)
		f := strings.Fields(strings.ReplaceAll(tuple, "ANY", any))
		if h.unloaded[text] || !strings.Contains(families, family) || strings.HasPrefix(f[len(f)-1], "out") {
			continue
		}
		action, _, _ := strings.Cut(f[0], "_")
		line := "-A " + chain
		if f[5] != any {
			line += " -s " + f[5]
		}
		if f[3] != any {
			line += " -d " + f[3]
		}
		if _, network, ok := strings.Cut(f[len(f)-1], "_"); ok {
			line += " -i " + network
		}
		protos := []string{f[1]}
		if f[1] == "any" && f[2] != "any" {
			protos = []string{"tcp", "udp"}
		}
		for _, proto := range protos {
			line := line
			if proto != "any" {
				line += " -p " + proto + " -m " + proto
			}
			if f[4] != "any" {
				line += " --sport " + f[4]
			}
			if f[2] != "any" {
				line += " --dport " + f[2]
			}
			fmt.Fprintf(&b, "%s -j %s\n", line, map[string]string{"allow": "ACCEPT", "limit": strings.Split(chain, "-")[0] + "-user-limit-accept", "deny": "DROP", "reject": "REJECT"}[action])
		}
	}
	return b.String()
}

func applicationPorts(name string) string {
	if name == "'Nginx Full'" {
		return "80,443"
	}
	return "22"
}

// tupleOf is what the files of ufw have for a rule that it prints, with ANY for every
// address, and for which kinds of addresses the rule is.
func tupleOf(t *testing.T, text string) (tuple, families string) {
	t.Helper()
	words := ruleWord.FindAllString(strings.TrimPrefix(text, "ufw "), -1)
	action, direction, proto, families := words[0], "in", "any", "46"
	if action == "route" {
		return "", ""
	}
	ends := map[string]*[3]string{"from": {"ANY", "any", "-"}, "to": {"ANY", "any", "-"}}
	at := ends["to"]
	for i := 1; i < len(words); i++ {
		next := ""
		if i+1 < len(words) {
			next = words[i+1]
		}
		switch word := words[i]; word {
		case "in", "out":
			direction = word
			if next == "on" {
				direction += "_" + words[i+2]
				i += 2
			}
			continue
		case "log", "log-all":
			action += "_" + word
			continue
		case "from", "to":
			at = ends[word]
			if next != "any" {
				at[0] = next
				families = map[bool]string{true: "6", false: "4"}[strings.Contains(next, ":")]
			}
		case "port":
			at[1] = next
		case "app":
			at[1], at[2] = applicationPorts(next), next
		case "proto":
			proto = next
		default: // the short form
			port, protocol, _ := strings.Cut(word, "/")
			if strings.Trim(port, "0123456789,:") != "" {
				ends["to"][1], ends["to"][2] = applicationPorts(word), word
			} else if ends["to"][1] = port; protocol != "" {
				proto = protocol
			}
			continue
		}
		i++
	}
	to, from := ends["to"], ends["from"]
	tuple = strings.Join([]string{action, proto, to[1], to[0], from[1], from[0]}, " ")
	if name := strings.Trim(to[2], "'"); name == "Nginx Full" {
		tuple = strings.Replace(tuple, " any ", " tcp ", 1) // the profile says so
	}
	if to[2] != "-" || from[2] != "-" {
		tuple += " " + strings.ReplaceAll(strings.Trim(to[2], "'"), " ", "%20") + " " + strings.ReplaceAll(strings.Trim(from[2], "'"), " ", "%20")
	}
	return tuple + " " + direction, families
}
