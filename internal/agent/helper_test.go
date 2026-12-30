package agent

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/redis"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

var _ = sysruntest.WithoutSync()

func init() { databaseTurn = 20 * time.Millisecond }

// Nobody waits for that long. On a computer that is busy, the usual time can be over before a log was read.
func init() { logTime = time.Minute }

var update = flag.Bool("update", false, "rewrite the golden files")

// golden compares got with a file in testdata.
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
		t.Errorf("%s differs (go test ./internal/agent -update rewrites it):\n%s", path, got)
	}
}

func domain(t *testing.T, s string) ident.Domain {
	t.Helper()
	d, err := ident.ParseDomain(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// phpSite is a valid spec to start from.
func phpSite(t *testing.T, name string) api.SiteSpec {
	t.Helper()
	d := domain(t, name)
	version, err := ident.ParsePHPVersion("8.3")
	if err != nil {
		t.Fatal(err)
	}
	public, err := ident.ParsePublicDir("public")
	if err != nil {
		t.Fatal(err)
	}
	return api.SiteSpec{
		Domain: d, User: ident.DeriveSiteUser(d), Kind: api.KindPHP, PublicDir: public, Enabled: true,
		PHP: &api.PHPSpec{
			Version: version, Preset: api.PresetGeneral,
			MemoryMB: 256, UploadMB: 64, MaxExecSec: 60, MaxInputVars: 3000, MaxChildren: 5,
		},
	}
}

func staticSite(t *testing.T, name string) api.SiteSpec {
	spec := phpSite(t, name)
	spec.Kind, spec.PHP = api.KindStatic, nil
	return spec
}

func proxySite(t *testing.T, name, target string) api.SiteSpec {
	t.Helper()
	p, err := ident.ParseProxyTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	spec := staticSite(t, name)
	spec.Kind, spec.Proxy, spec.PublicDir = api.KindProxy, &p, ident.PublicDir{}
	return spec
}

// server imitates the programs that the agent starts, on files in a directory
// of its own. It remembers which units run.
type server struct {
	*Agent
	softReboots int             // since the kernel has started
	waits       map[string]bool // units that have never started since the server has
	*sysruntest.Fake
	t       *testing.T
	running map[string]bool
	enabled map[string]bool
	// states overrides ActiveState and SubState of a unit until it is started,
	// restarted or stopped: "activating auto-restart".
	states map[string]string
	// notInTree are enabled units that the server does not start by default nevertheless.
	notInTree map[string]bool
	// shown are further lines that "systemctl show" prints about a unit.
	shown map[string]string
	// journal is what journalctl prints.
	journal string
	// warning is what nginx says about a configuration that it accepts.
	warning string
	// fail makes a program fail with this stderr if its command line contains
	// the key.
	fail map[string]string
	// failing guards fail for a test that changes it while something runs, see breaks.
	failing *sync.Mutex
	// stopping: the server shuts down.
	stopping bool
	// failOnce makes it work after that.
	failOnce bool
	// before is called before a program runs.
	before func(line string)
	// pids are the main processes of units.
	pids map[string]int
	// loaded is the pool that the PHP of each site has read, by the unit.
	loaded map[string]string
	// dpkg is what dpkg-query prints: "STATUS PACKAGE" lines.
	dpkg string
	// modules are the extensions that PHP says it has loaded.
	modules string
	// plugins is what MariaDB says about its plugins.
	plugins string
	// hang makes a program run until it is killed.
	hang func(line string) bool
	// held are the lock files that a package manager holds.
	held map[string]bool
	// certbot does what certbot does.
	certbot func(sysruntest.Call) (sysrun.Result, error)
	// mariadb does what the mariadb client does with the statements it gets.
	mariadb func(statements string) (string, error)
	// mariadbDump does what mariadb-dump does.
	mariadbDump func(args []string) (string, error)
	// restic does what restic does in its sandbox.
	restic func(sysruntest.Call) (sysrun.Result, error)
	// synchronized is what timedatectl says about the clock, "yes" if empty.
	synchronized string
	// jails returns those that fail2ban says it has loaded, if they are not just that of sshd.
	jails func() string
	// ssh does what sshd, its client and its service do.
	ssh func(sysruntest.Call) (sysrun.Result, error)
	// shells are those that usermod has set, by user.
	shells map[string]string
	// ufw does what ufw does.
	ufw func(args []string) (sysrun.Result, error)
	// iptables returns the rules of ufw in the kernel.
	iptables func(ipv6 bool) string
	// installs does what the service with "run-updates" does.
	installs func(id string) error
	redis    redisFake
	programs programFake
	rules    string // that nft has loaded, see netKernel for more
	// context sees the context of every call before it is made.
	context func(ctx context.Context, c sysrun.Cmd)
}

// newServer is a server on which the rules for what sites reach in the network are in place.
func newServer(t *testing.T) *server {
	t.Helper()
	s := newFreshServer(t)
	s.write(nftProgram, "")
	if err := s.ensureNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.networkLooked = true
	s.reset()
	return s
}

// newFreshServer is one that nobody has asked for these rules yet, and that has no nft.
func newFreshServer(t *testing.T) *server {
	t.Helper()
	old := accountDelay
	accountDelay = time.Millisecond
	t.Cleanup(func() { accountDelay = old })

	s := &server{Fake: &sysruntest.Fake{}, t: t, failing: new(sync.Mutex), running: map[string]bool{}, enabled: map[string]bool{}, states: map[string]string{}, notInTree: map[string]bool{}, shown: map[string]string{}, fail: map[string]string{}, pids: map[string]int{}, loaded: map[string]string{}, held: map[string]bool{}, shells: map[string]string{}, redis: redisFake{}.clone(), programs: newProgramFake()}
	s.Handle = s.handle
	s.Agent = New(s.Fake)
	s.alone()
	s.root = t.TempDir()
	s.owner = func(int, int) (int, int) { return os.Getuid(), os.Getgid() }
	s.locked = func(path string) (bool, error) { return s.held[path], nil }
	s.Agent.holdPackages = func() (func(), error) {
		if s.held[packageLocks[0]] {
			return nil, nil
		}
		s.held[packageLocks[0]] = true
		return func() { delete(s.held, packageLocks[0]) }, nil
	}
	for path, content := range map[string]string{
		"/etc/passwd":          "root:x:0:0:root:/root:/bin/bash\nwww-data:x:33:33::/var/www:/usr/sbin/nologin\n",
		"/etc/group":           "root:x:0:\nwww-data:x:33:\n",
		"/etc/shadow":          "root:*:20000:0:99999:7:::\n",
		"/etc/resolv.conf":     "nameserver 127.0.0.53\n",
		"/proc/uptime":         "1000.00 900.00\n",
		"/proc/self/mountinfo": "22 1 254:1 / / rw - ext4 /dev/vda1 rw\n",
		"/usr/sbin/nginx":      "",
		"/usr/sbin/php-fpm8.3": "",
		"/usr/sbin/php-fpm8.5": "",
		// Backups are set up, or no site could be deleted. See backupServer.
		localKeyPath: "KEY\n",
	} {
		s.write(path, content)
	}
	for _, dir := range []string{"/run", "/var/lib", "/var/log", unitDir} {
		if err := os.MkdirAll(s.at(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	s.reset()
	return s
}

// alone has a server ask nothing of the machine on which the tests run: its kernel and its name servers.
func (s *server) alone() {
	s.guard = func(people func() []int) (sparedPeople, error) { return sparedPeople{uids: people()}, nil }
	s.nameLook = func() (nameState, error) { return nameState{}, nil }
	s.changed = func(path string) (time.Time, error) { // the time that a test can set
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}, err
		}
		return info.ModTime(), nil
	}
	s.asNginx = func(ctx context.Context, name string) ([]netip.Addr, bool) {
		found, err := s.lookup(ctx, name)
		return found, err == nil
	}
}

func (s *server) link(target, path string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(s.at(path)), 0o755); err != nil {
		s.t.Fatal(err)
	}
	os.Remove(s.at(path)) // one process can listen at several ports
	if err := os.Symlink(target, s.at(path)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) write(path, content string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(s.at(path)), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(s.at(path), []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

// writeAsPanel writes what an earlier version of the panel has written there.
func (s *server) writeAsPanel(path, content string) {
	s.t.Helper()
	if err := s.recordWritten(path, []byte(content)); err != nil {
		s.t.Fatal(err)
	}
	s.write(path, content)
}

func (s *server) read(path string) string {
	s.t.Helper()
	data, err := os.ReadFile(s.at(path))
	if err != nil {
		s.t.Fatal(err)
	}
	return string(data)
}

// Run is the Fake, except for programs that hang.
func (s *server) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if s.context != nil {
		s.context(ctx, c)
	}
	if len(c.Args) > 0 && c.Args[0] == redis.Command && s.redis.takes > 0 {
		select {
		case <-ctx.Done():
			return sysrun.Result{}, ctx.Err()
		case <-time.After(s.redis.takes):
		}
	}
	res, err := s.Fake.Run(ctx, c)
	if s.hang != nil && s.hang(c.Path+" "+strings.Join(c.Args, " ")) {
		<-ctx.Done()
		return res, ctx.Err()
	}
	return res, err
}

// reset forgets the calls so far.
func (s *server) reset() {
	s.Fake = &sysruntest.Fake{Handle: s.handle}
	s.run = s
}

// lines returns the calls since the last reset, without those that only ask.
func (s *server) lines() []string {
	var lines []string
	for _, c := range s.Calls() {
		line := strings.TrimSpace(c.Path + " " + strings.Join(c.Args, " "))
		if !strings.Contains(line, "systemctl show") && !strings.Contains(line, "list-timers") && c.Path != journalctl && c.Path != nftProgram && c.Path != "/usr/bin/dpkg-query" {
			lines = append(lines, line)
		}
	}
	return lines
}

// failureOf returns what a program prints that fails, see fail.
func (s *server) failureOf(line string) (stderr string, fails bool) {
	s.failing.Lock()
	defer s.failing.Unlock()
	for key, stderr := range s.fail {
		if strings.Contains(line, key) {
			if s.failOnce {
				delete(s.fail, key)
			}
			return stderr, true
		}
	}
	return "", false
}

// breaks makes a program fail from now on, although something may run right now, and works ends that.
func (s *server) breaks(key, stderr string) {
	s.failing.Lock()
	defer s.failing.Unlock()
	s.fail[key] = stderr
}

func (s *server) works(key string) {
	s.failing.Lock()
	defer s.failing.Unlock()
	delete(s.fail, key)
}

func (s *server) handle(c sysruntest.Call) (sysrun.Result, error) {
	line := c.Path + " " + strings.Join(c.Args, " ")
	if s.before != nil {
		s.before(line)
	}
	if stderr, fails := s.failureOf(line); fails {
		code := 1
		if strings.HasSuffix(stderr, "is not unique") { // from useradd and groupadd
			code = numberInUse
		}
		return sysrun.Result{Stderr: stderr}, &sysrun.ExitError{Cmd: c.Path, Code: code, Stderr: stderr}
	}
	name := ""
	if len(c.Args) > 0 {
		name = c.Args[len(c.Args)-1]
	}
	if c.Path == systemctl && c.Args[0] == "stop" && ofRedis(name) {
		if ok, _ := s.exists(filepath.Join(unitDir, name)); !ok && !s.running[name] {
			stderr := "Failed to stop " + name + ": Unit " + name + " not loaded."
			return sysrun.Result{Stderr: stderr}, &sysrun.ExitError{Cmd: c.Path, Code: 5, Stderr: stderr}
		}
	}
	if s.ssh != nil && !strings.Contains(line, "--property=Id,LoadState") && (strings.Contains(line, "ssh.service") || strings.HasSuffix(line, " ssh.socket") || c.Path == sshd.Program || c.Path == "/usr/bin/ssh") {
		return s.ssh(c)
	}
	if strings.HasPrefix(c.Path, "/usr/sbin/php-fpm") && name == "-m" {
		return sysrun.Result{Stdout: "[PHP Modules]\nCore\n" + s.modules + "\n[Zend Modules]\n"}, nil
	}
	switch c.Path {
	case "/usr/bin/timedatectl":
		return sysrun.Result{Stdout: cmp.Or(s.synchronized, "yes") + "\n"}, nil
	case "/usr/sbin/usermod":
		if c.Args[0] == "--expiredate" {
			s.setExpiryOf(name, c.Args[1])
			break
		}
		s.shells[name] = c.Args[1]
		lines := strings.SplitAfter(s.read("/etc/passwd"), "\n")
		for i, l := range lines {
			if strings.HasPrefix(l, name+":") {
				lines[i] = l[:strings.LastIndex(l, ":")+1] + c.Args[1] + "\n"
			}
		}
		s.write("/etc/passwd", strings.Join(lines, ""))
	case "/usr/sbin/groupadd":
		s.write("/etc/group", s.read("/etc/group")+fmt.Sprintf("%s:x:%s:\n", name, c.Args[1]))
	case "/usr/sbin/useradd":
		s.write("/etc/passwd", s.read("/etc/passwd")+fmt.Sprintf("%s:x:%s:%s::/:/usr/sbin/nologin\n", name, c.Args[1], c.Args[3]))
		s.write("/etc/shadow", s.read("/etc/shadow")+name+":!:20000:0::7:::\n")
		s.setExpiryOf(name, c.Args[slices.Index(c.Args, "--expiredate")+1])
	case "/usr/sbin/userdel":
		s.dropLine("/etc/passwd", name)
		s.dropLine("/etc/shadow", name)
	case "/usr/sbin/groupdel":
		s.dropLine("/etc/group", name)
	case "/usr/bin/rm":
		if err := os.RemoveAll(s.at(name)); err != nil {
			s.t.Error(err)
		}
	case nginxProgram:
		return sysrun.Result{Stderr: s.warning}, nil
	case nftProgram:
		return s.nftCall(c), nil
	case ufwProgram:
		return s.ufw(c.Args)
	case "/usr/sbin/iptables", "/usr/sbin/ip6tables":
		return sysrun.Result{Stdout: s.iptables(c.Path == "/usr/sbin/ip6tables")}, nil
	case "/usr/bin/openssl":
		return sysrun.Result{Stdout: someHash + "\n"}, nil
	case "/usr/bin/apt-config":
		return sysrun.Result{Stdout: s.aptDump()}, nil
	case systemdRun:
		if s.installs != nil && strings.Contains(line, " run-updates ") {
			return sysrun.Result{}, s.installs(name)
		}
	case "/usr/bin/dpkg-query":
		return sysrun.Result{Stdout: s.dpkg}, nil
	case fail2banClient:
		if name == "status" {
			jails := "sshd"
			if s.jails != nil {
				jails = s.jails()
			}
			return sysrun.Result{Stdout: "Status\n|- Number of jail:\t1\n`- Jail list:\t" + jails + "\n"}, nil
		}
	case certbot:
		return s.certbot(c)
	case mariadbClient:
		if strings.Contains(line, "PLUGIN_LIBRARY") {
			return sysrun.Result{Stdout: s.plugins}, nil
		}
		return s.sql(c)
	case mariadbProgram:
		if c.Args[0] == "--print-defaults" {
			return sysrun.Result{Stdout: "mariadbd would have been started with the following arguments:\n--socket=/run/mysqld/mysqld.sock " + s.databaseOptions() + "\n"}, nil
		}
	case mariadbDump:
		out, err := s.mariadbDump(c.Args)
		if err != nil {
			return sysrun.Result{Stdout: out, Stderr: err.Error()}, &sysrun.ExitError{Cmd: c.Path, Code: 2, Stderr: err.Error()}
		}
		return sysrun.Result{Stdout: out}, nil
	case bubblewrap:
		if slices.Contains(c.Args, mariadbClient) {
			return s.sql(c)
		}
		return s.restic(c)
	case panelProgram:
		switch c.Args[0] {
		case "fsop":
			return s.fsop(c)
		case redis.Command:
			return s.askRedis(s.t.Context(), c)
		}
	case journalctl:
		return sysrun.Result{Stdout: s.journal}, nil
	case systemctl:
		return s.systemctlCall(c.Args), nil
	}
	return sysrun.Result{}, nil
}

// nft loads rules, and lists the table without any element of a set.
func (s *server) nftCall(c sysruntest.Call) sysrun.Result {
	switch c.Args[0] {
	case "-f":
		if s.rules = c.Stdin; c.Args[1] != "-" {
			s.rules = s.read(strings.TrimPrefix(c.Args[1], s.root))
		}
	case "--terse":
		return sysrun.Result{Stdout: addedElement.ReplaceAllString(s.rules, "")}
	case "list":
		return sysrun.Result{Stdout: "table inet simple_panel {\n\tset " + c.Args[len(c.Args)-1] + " {\n\t}\n}\n"}
	}
	return sysrun.Result{}
}

// sql has the client of MariaDB read its input.
func (s *server) sql(c sysruntest.Call) (sysrun.Result, error) {
	out, err := s.mariadb(c.Stdin)
	if err != nil {
		return sysrun.Result{Stderr: err.Error()}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: err.Error()}
	}
	return sysrun.Result{Stdout: out}, nil
}

// fsop does what the child of sysrun.SiteFS does.
func (s *server) fsop(c sysruntest.Call) (sysrun.Result, error) {
	path := s.at(filepath.Join(c.Args[2], c.Args[3]))
	switch c.Args[1] {
	case "read-tail":
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: sysrun.NoSuchFile, Stderr: err.Error()}
		}
		if err != nil {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: err.Error()}
		}
		limit, err := strconv.Atoi(c.Args[4])
		if err != nil {
			s.t.Error(err)
		}
		return sysrun.Result{Stdout: string(data[max(0, len(data)-limit):])}, nil
	case "read-tails":
		var out strings.Builder
		limit, err := strconv.Atoi(c.Args[4])
		if err != nil {
			s.t.Error(err)
		}
		for _, name := range c.Args[5:] {
			data, err := os.ReadFile(filepath.Join(path, name))
			if err != nil {
				out.WriteString(map[bool]string{true: "-\n", false: "?\n"}[errors.Is(err, fs.ErrNotExist)])
				continue
			}
			data = data[max(0, len(data)-limit):]
			fmt.Fprintf(&out, "%d\n%s", len(data), data)
		}
		return sysrun.Result{Stdout: out.String()}, nil
	case "is-empty":
		files, _ := filepath.Glob(filepath.Join(path, "[^.]*"))
		return sysrun.Result{Stdout: map[bool]string{true: "yes\n", false: "no\n"}[len(files) == 0]}, nil
	case "remove":
		os.Remove(path)
	case "extract":
		root, err := os.OpenRoot(path)
		if err == nil {
			defer root.Close()
			err = sysrun.ExtractTar(root, strings.NewReader(c.Stdin))
		}
		if err != nil {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: err.Error()}
		}
	}
	return sysrun.Result{}, nil
}

// databaseOptions are the sizes of the pool in the files of MariaDB, in the order in which it reads them.
func (s *server) databaseOptions() string {
	paths, err := filepath.Glob(s.at("/etc/mysql/mariadb.conf.d/*.cnf"))
	if err != nil {
		s.t.Error(err)
	}
	var options []string
	for _, path := range paths {
		for _, line := range poolSetting.FindAllString(s.read(strings.TrimPrefix(path, s.root)), -1) {
			name, value, _ := strings.Cut(line, "=")
			options = append(options, "--"+strings.TrimSpace(name)+"="+strings.TrimSpace(value))
		}
	}
	return strings.Join(options, " ")
}

func (s *server) dropLine(path, name string) {
	lines := slices.DeleteFunc(strings.SplitAfter(s.read(path), "\n"), func(l string) bool { return strings.HasPrefix(l, name+":") })
	s.write(path, strings.Join(lines, ""))
}

func name(units []string) string { return units[len(units)-1] }

// known returns units with those in the place of a pattern that systemd has in its memory, because
// they run or have failed.
func (s *server) known(units []string) (all []string) {
	for _, unit := range units {
		if !strings.ContainsAny(unit, "*[") {
			all = append(all, unit)
			continue
		}
		var found []string
		for _, names := range []iter.Seq[string]{maps.Keys(s.running), maps.Keys(s.states), maps.Keys(s.shown)} {
			for name := range names {
				if ok, err := filepath.Match(unit, name); err != nil {
					s.t.Error(err)
				} else if ok && !slices.Contains(found, name) && (s.running[name] || s.states[name] != "" || s.shown[name] != "") {
					found = append(found, name)
				}
			}
		}
		slices.Sort(found)
		all = append(all, found...)
	}
	return all
}

// makeTestSocket leaves the same file as systemd. The name below t.TempDir()
// can be too long for bind, so create the socket under a short name first.
func makeTestSocket(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "fpm")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	short := filepath.Join(dir, "s")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: short})
	if err != nil {
		return err
	}
	defer ln.Close()
	if err := os.Chmod(short, 0o660); err != nil {
		return err
	}
	return os.Rename(short, path)
}

// readPool has the PHP of a site read its pool, if that is what the unit is.
func (s *server) readPool(unit string) {
	name, ok := strings.CutSuffix(unit, ".service")
	user, isPHP := strings.CutPrefix(name, fpmUnit(""))
	if !ok || !isPHP {
		return
	}
	if data, err := os.ReadFile(s.at(poolPath(user))); err == nil { // some tests have a unit without its files
		s.loaded[unit] = string(data)
	}
}

func (s *server) systemctlCall(args []string) sysrun.Result {
	args = append(args[:1:1], s.known(args[1:])...)
	if i := slices.IndexFunc(args, ofProgram); i > 0 && slices.Contains([]string{"start", "stop", "restart", "try-restart", "kill"}, args[0]) {
		s.programCall(args[0], args[1:i], args[i:])
		return sysrun.Result{}
	}
	units := args[1:]
	for _, unit := range units {
		switch args[0] {
		case "start", "restart", "reload-or-restart":
			if args[0] != "start" {
				s.stopRedisUnit(unit)
			}
			delete(s.states, unit)
			delete(s.waits, unit)
			if already := s.running[unit]; !already || args[0] != "start" {
				s.running[unit] = true
				s.startRedisUnit(unit)
			}
			if name, ok := strings.CutSuffix(unit, ".service"); ok && !ofRedis(unit) {
				if user, php := strings.CutPrefix(name, fpmUnit("")); php && !s.running[name+".socket"] {
					if err := makeTestSocket(s.at(fpmSocket(user))); err != nil {
						s.t.Error(err)
					}
				}
				s.running[name+".socket"] = true
			}
			s.readPool(unit)
		case "reload":
			s.readPool(unit)
		case "stop":
			if name, ok := strings.CutSuffix(unit, ".socket"); ok && strings.HasPrefix(name, fpmUnit("")) {
				if err := s.remove(fpmSocket(strings.TrimPrefix(name, fpmUnit("")))); err != nil {
					s.t.Error(err)
				}
			}
			// A run that is stopped before it could record that has failed, and systemd goes on
			// listing it, as every unit that has failed.
			if strings.HasPrefix(unit, "sp-cron-") && strings.Contains(unit, "@") {
				if s.running[unit] {
					s.states[unit] = "failed failed"
				}
			} else {
				delete(s.states, unit)
			}
			s.stopRedisUnit(unit)
			delete(s.running, unit)
		case "reset-failed":
			if strings.HasPrefix(unit, "sp-cron-") && strings.HasPrefix(s.states[unit], "failed") { // tests of others set states that stay
				delete(s.states, unit)
			}
		case "enable":
			s.enabled[unit] = true
		case "disable":
			delete(s.enabled, unit)
		case "unmask":
			if err := os.Remove(s.at(filepath.Join(unitDir, unit))); err != nil {
				s.t.Error(err)
			}
		case "mask":
			if slices.Contains(args, "--now") {
				delete(s.running, unit)
			}
			if !strings.HasPrefix(unit, "-") {
				if err := os.Symlink("/dev/null", s.at(filepath.Join(unitDir, unit))); err != nil {
					s.t.Error(err)
				}
			}
		}
	}
	if args[0] == "is-system-running" {
		return sysrun.Result{Stdout: map[bool]string{true: "stopping\n", false: "running\n"}[s.stopping]}
	}
	if args[0] == "list-dependencies" {
		tree := "default.target\n  multi-user.target\n"
		for unit := range s.enabled {
			if !s.notInTree[unit] {
				tree += "    " + unit + "\n"
			}
		}
		return sysrun.Result{Stdout: tree}
	}
	if args[0] == "list-timers" && s.states[name(units)] != "" { // one that has nothing to wait for
		return sysrun.Result{Stdout: `[{"next":null,"left":null,"last":1798075513873409,"passed":1,"unit":"` + name(units) + `"}]`}
	}
	if args[0] == "list-timers" {
		return sysrun.Result{Stdout: `[{"next":1798075513873409,"left":1798075513873409,"last":0,"passed":0,"unit":"` + name(units) + `"}]`}
	}
	if args[0] != "show" {
		return sysrun.Result{}
	}
	if len(args) == 2 && args[1] == "--property=SoftRebootsCount" {
		return sysrun.Result{Stdout: fmt.Sprintf("SoftRebootsCount=%d\n", s.softReboots)}
	}
	var blocks []string
	names := false
	for _, unit := range args[1:] {
		if names = names || unit == "--"; !names && strings.HasPrefix(unit, "--") || unit == "--" {
			continue
		}
		if !names && strings.HasPrefix(unit, "-") { // "-.mount" is the root of the file system
			s.t.Errorf("systemctl takes %s for an option", unit)
		}
		state, sub, ok := strings.Cut(s.states[unit], " ")
		if !ok {
			state, sub = map[bool]string{true: "active", false: "inactive"}[s.running[unit]], "running"
		}
		enabled := map[bool]string{true: "enabled", false: "disabled"}[s.enabled[unit]]
		began := map[bool]string{true: "0", false: "7"}[s.waits[unit]]
		blocks = append(blocks, fmt.Sprintf("Id=%s\nLoadState=loaded\nMainPID=%d\nActiveState=%s\nSubState=%s\nUnitFileState=%s\nInactiveExitTimestampMonotonic=%s\n%s", unit, s.pids[unit], state, sub, enabled, began, s.shown[unit]))
	}
	return sysrun.Result{Stdout: strings.Join(blocks, "\n")}
}

// apply applies a spec, which must succeed.
func (s *server) apply(spec api.SiteSpec) {
	s.t.Helper()
	if _, err := s.applyCertified(s.t.Context(), spec, func(string) {}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) delete(spec api.SiteSpec) error {
	_, err := s.deleteSite(s.t.Context(), api.SiteRef{Domain: spec.Domain}, func(string) {})
	return err
}

func (s *server) status(spec api.SiteSpec) api.SiteState {
	s.t.Helper()
	state, err := s.siteStatus(s.t.Context(), api.SiteRef{Domain: spec.Domain}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return state
}

// snapshot returns the content of every file below the directories that hold
// configuration, by path. The rules for the network are not among them: KeepNetwork makes them again.
func (s *server) snapshot() map[string]string {
	s.t.Helper()
	files := map[string]string{}
	for _, dir := range []string{configDir, unitDir, unfinishedDir} {
		err := filepath.WalkDir(s.at(dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || path == s.at(networkRules) {
				return err
			}
			data, err := os.ReadFile(path)
			files[strings.TrimPrefix(path, s.root)] = string(data)
			return err
		})
		if err != nil {
			s.t.Fatal(err)
		}
	}
	return files
}

// aptDump is what "apt-config dump" prints: what Debian has unattended-upgrades install, and the
// files below /etc/apt/apt.conf.d.
func (s *server) aptDump() string {
	b := new(strings.Builder)
	b.WriteString("Unattended-Upgrade::Origins-Pattern:: \"origin=Debian,codename=${distro_codename}-security,label=Debian-Security\";\n" +
		"APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \"1\";\n")
	paths, err := filepath.Glob(s.at("/etc/apt/apt.conf.d/*"))
	if err != nil {
		s.t.Error(err)
	}
	list := ""
	for _, path := range paths {
		for line := range strings.Lines(s.read(strings.TrimPrefix(path, s.root))) {
			line = strings.TrimSpace(line)
			switch name, begins := strings.CutSuffix(line, " {"); {
			case begins:
				list = name
			case line == "};":
				list = ""
			case list != "" && strings.HasPrefix(line, `"`):
				fmt.Fprintf(b, "%s:: %s\n", list, line)
			default:
				b.WriteString(line + "\n")
			}
		}
	}
	return b.String()
}

// setExpiryOf changes the day on which an account expires.
func (s *server) setExpiryOf(user, day string) {
	s.t.Helper()
	if !strings.Contains(s.read("/etc/shadow"), user+":") {
		s.write("/etc/shadow", s.read("/etc/shadow")+user+":!:20000:0::7:::\n")
	}
	lines := strings.SplitAfter(s.read("/etc/shadow"), "\n")
	for i, line := range lines {
		if fields := strings.Split(strings.TrimSpace(line), ":"); fields[0] == user {
			fields[7] = day
			lines[i] = strings.Join(fields, ":") + "\n"
		}
	}
	s.write("/etc/shadow", strings.Join(lines, ""))
}
