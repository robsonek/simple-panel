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
	units     map[string]string // ActiveState
	rules     []string          // of ufw
	filtering bool              // ufw is active
	passwords map[string]string // set with chpasswd
	accounts  []string          // of the panel
	// loaded is what services have read, by the name of the unit.
	loaded map[string]string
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
}

// recoveryKey is that of the backups on this server.
const recoveryKey = "RECOV-ERYKE-Y2345"

// killed is what panics when the setup is killed.
type killed struct{}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{
		Fake: &sysruntest.Fake{}, t: t, container: "none", arch: "arm64",
		packages: map[string]string{"openssh-server": "installed", "apache2-bin": "installed", "nginx": "config-files", "libmariadb3": "installed"},
		units:    map[string]string{}, passwords: map[string]string{}, loaded: map[string]string{}, fail: map[string]string{},
		trust: "panel.example.com points to 192.0.2.99, this server is 203.0.113.7.", owned: map[string]string{},
	}
	h.Handle = h.handle
	h.start(t.TempDir())
	for path, content := range map[string]string{
		"/etc/os-release":  "PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nNAME=\"Debian GNU/Linux\"\nVERSION_ID=\"13\"\nID=debian\n",
		"/proc/meminfo":    "MemTotal:        2024380 kB\nMemFree:          100000 kB\n",
		"/proc/net/tcp":    procHeader,
		"/proc/net/tcp6":   procHeader,
		"/usr/sbin/sshd":   "",
		"/etc/default/ssh": "# Options to pass to sshd\nSSHD_OPTS=\n",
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
	h.nginxBase = func(ctx context.Context, r sysrun.Runner, _ rpc.Progress) error {
		h.mkdir("/etc/simple-panel/nginx/sites")
		h.mkdir("/etc/simple-panel/tls")
		_, err := r.Run(ctx, sysrun.Cmd{Path: "/test/nginx-base"})
		return err
	}
	h.backupsOn = func(ctx context.Context, r sysrun.Runner, _ rpc.Progress) (string, bool, error) {
		const path = "/etc/simple-panel/backup/local.key"
		_, err := os.Stat(h.at(path))
		if err != nil {
			h.write(path, recoveryKey)
			_, err = r.Run(ctx, sysrun.Cmd{Path: "/test/backups"})
			return recoveryKey, true, err
		}
		return recoveryKey, false, nil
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
	h.address = func() (netip.Addr, error) { return netip.MustParseAddr("203.0.113.7"), nil }
	h.greeting = func(context.Context, string) (string, error) { return "SSH-2.0-OpenSSH_10.0\r\n", nil }
	h.request = func(_ context.Context, password string) (int, error) {
		if h.statuses != nil {
			return h.statuses(password), nil
		}
		file, err := os.ReadFile(h.at(gatePasswords))
		if err != nil {
			return 500, nil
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
	inode := 1000 + len(h.read("/proc/net/tcp"))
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
			user := ""
			if len(c.Args) == 3 {
				user = strings.TrimPrefix(strings.Split(c.Args[2], ",")[0], "user=")
			}
			return ok(h.sshdConfigFor(user))
		}
	case "/usr/bin/ssh":
		// The running sshd tells which methods it offers.
		offered := []string{"publickey"}
		if strings.Contains(h.loaded[sshService], "passwordauthentication yes") {
			offered = append(offered, "password")
		}
		if strings.Contains(h.loaded[sshService], "kbdinteractiveauthentication yes") {
			offered = append(offered, "keyboard-interactive")
		}
		return exit(255, "", "x@127.0.0.1: Permission denied ("+strings.Join(offered, ",")+").\n")
	case ufw:
		return h.ufw(c.Args)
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
		if name == "status" {
			return ok("Status\n|- Number of jail:\t3\n`- Jail list:\tsimple-panel-gate, simple-panel-login, sshd\n")
		}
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
		return sysrun.Result{Stdout: cmp.Or(h.mainPID, "650") + "\n"}, nil
	case "is-active":
		if h.units[unit] == "active" {
			return sysrun.Result{Stdout: "active\n"}, nil
		}
		return sysrun.Result{Stdout: "inactive\n"}, &sysrun.ExitError{Cmd: systemctl, Code: 3}
	case "reload", "restart", "reload-or-restart":
		switch unit {
		case sshService:
			if h.deaf {
				break
			}
			h.loaded[unit] = h.sshdConfig()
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

func (h *host) optional(path string) string {
	data, _ := os.ReadFile(h.at(path))
	return string(data)
}

// sshdConfig is the output of "sshd -T": the first value counts.
func (h *host) sshdConfig() string { return h.sshdConfigFor("") }

// sshdConfigFor also applies the "Match User" blocks for a user.
func (h *host) sshdConfigFor(user string) string {
	values := map[string]string{
		"passwordauthentication": "yes", "kbdinteractiveauthentication": "yes", "permitrootlogin": "without-password", "exposeauthinfo": "no",
	}
	set := map[string]bool{}
	var ports, lists []string
	matched := map[string]string{}
	files, err := filepath.Glob(h.at("/etc/ssh/sshd_config.d/*.conf"))
	if err != nil {
		h.t.Fatal(err)
	}
	for _, file := range append(files, h.at("/etc/ssh/sshd_config")) {
		data, err := os.ReadFile(file)
		if err != nil {
			h.t.Fatal(err)
		}
		match := ""
		for line := range strings.Lines(string(data)) {
			key, value, _ := strings.Cut(strings.Replace(strings.TrimSpace(line), "=", " ", 1), " ")
			key = strings.Replace(strings.ToLower(key), "challengeresponse", "kbdinteractive", 1) // its old name
			if key == "match" {
				match = strings.ToLower(value)
				continue
			}
			if match != "" {
				if _, known := values[key]; known && user != "" && sshd.Match(strings.TrimPrefix(match, "user "), user) && matched[key] == "" {
					matched[key] = value
				}
				continue
			}
			if strings.HasPrefix(key, "allow") || strings.HasPrefix(key, "deny") {
				for _, v := range strings.Fields(value) {
					lists = append(lists, key+" "+v)
				}
			}
			if key == "port" {
				ports = append(ports, value)
			}
			if _, known := values[key]; known && !set[key] {
				values[key], set[key] = value, true
			}
		}
	}
	maps.Copy(values, matched)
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
	for _, line := range lists {
		fmt.Fprintln(&b, line)
	}
	return b.String()
}

func (h *host) ufw(args []string) (sysrun.Result, error) {
	switch line := strings.Join(args, " "); {
	case line == "show added":
		return sysrun.Result{Stdout: "Added user rules (see 'ufw status' for running firewall):\n" + strings.Join(h.rules, "")}, nil
	case line == "status verbose":
		if !h.filtering {
			return sysrun.Result{Stdout: "Status: inactive\n"}, nil
		}
		return sysrun.Result{Stdout: "Status: active\nLogging: on (low)\nDefault: deny (incoming), allow (outgoing), disabled (routed)\n"}, nil
	case args[0] == "allow" && args[1] == h.lost:
	case args[0] == "allow":
		// ufw has one rule about the same connections.
		h.rules = slices.DeleteFunc(slices.Clone(h.rules), func(r string) bool {
			what, _, _ := strings.Cut(strings.TrimSpace(r), " comment ")
			words := strings.Fields(what)
			return words[len(words)-1] == args[1] && len(words) < 5
		})
		// It prints the rules for IPv6 only after all others.
		i := slices.IndexFunc(h.rules, func(r string) bool { return strings.Contains(r, "::") })
		if i < 0 {
			i = len(h.rules)
		}
		h.rules = slices.Insert(h.rules, i, fmt.Sprintf("ufw allow %s comment '%s'\n", args[1], args[3]))
	case args[0] == "delete":
		comment := slices.Index(args, "comment")
		rule := fmt.Sprintf("ufw %s comment '%s'\n", strings.Join(args[1:comment], " "), args[comment+1])
		i := slices.Index(h.rules, rule)
		if i < 0 {
			h.t.Errorf("there is no rule for ufw %s", line)
			break
		}
		h.rules = slices.Delete(slices.Clone(h.rules), i, i+1)
	case line == "--force enable":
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
