package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// minMemory is what a server that is sold with 2 GB reports at least, in bytes.
const minMemory = 1_900_000_000

const sshInclude = "Include /etc/ssh/sshd_config.d/*.conf"

// Check refuses a server that is not suitable, with all the reasons. It changes
// nothing. What an earlier run of the setup has installed is accepted.
func (s *Setup) Check(ctx context.Context) error {
	s.stepNow = 0
	s.begin("Checking this server")
	if err := s.load(); err != nil {
		return err
	}
	var reasons []string
	for _, check := range []func(context.Context) ([]string, error){
		s.checkSystem, s.checkMemory, s.checkPanels, s.checkPackages, s.checkPorts, s.checkSSH,
	} {
		found, err := check(ctx)
		if err != nil {
			return err
		}
		reasons = append(reasons, found...)
	}
	if len(reasons) > 0 {
		return fmt.Errorf("simple-panel cannot be set up on this server. Nothing was changed.\n  - %s", strings.Join(reasons, "\n  - "))
	}
	return nil
}

func (s *Setup) checkSystem(ctx context.Context) ([]string, error) {
	data, err := os.ReadFile(s.at("/etc/os-release"))
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		values[key] = strings.Trim(value, `"'`)
	}
	var reasons []string
	if values["ID"] != "debian" || values["VERSION_ID"] != "13" {
		reasons = append(reasons, "it needs Debian 13 (trixie), and this is "+values["PRETTY_NAME"])
	}
	// The exit status is 1 outside of a container.
	out, err := s.command(ctx, "/usr/bin/systemd-detect-virt", "--container")
	var exit *sysrun.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	if kind := strings.TrimSpace(out); kind != "none" {
		return append(reasons, fmt.Sprintf("it does not work in a container, and this is one (%s); use a virtual or a physical machine", kind)), nil
	}
	if ok, err := s.exists("/run/systemd/system"); err != nil {
		return nil, err
	} else if !ok {
		reasons = append(reasons, "the system was not started by systemd")
	}
	return reasons, nil
}

func (s *Setup) checkMemory(context.Context) ([]string, error) {
	data, err := os.ReadFile(s.at("/proc/meminfo"))
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "MemTotal:" {
			continue
		}
		kib, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("/proc/meminfo: %w", err)
		}
		if size := kib * 1024; size < minMemory {
			return []string{fmt.Sprintf("it needs 2 GB of memory, and this server has %.1f GB", float64(size)/1e9)}, nil
		}
		return nil, nil
	}
	return nil, errors.New("/proc/meminfo does not tell the size of the memory")
}

// traces are what other tools that manage a server leave on it.
var traces = []struct{ name, path string }{
	{"berth", "/var/lib/berth"},
	{"berth", "/etc/sudoers.d/berth"},
	{"berth", "/etc/ssh/sshd_config.d/00-berth.conf"},
	{"CloudPanel", "/home/clp"},
	{"CloudPanel", "/usr/bin/clpctl"},
	{"HestiaCP", "/usr/local/hestia"},
}

func (s *Setup) checkPanels(context.Context) ([]string, error) {
	var reasons []string
	last := ""
	for _, trace := range traces {
		ok, err := s.exists(trace.path)
		if err != nil {
			return nil, err
		}
		if ok && trace.name != last {
			last = trace.name
			reasons = append(reasons, fmt.Sprintf("it is managed by %s: there is %s", trace.name, trace.path))
		}
	}
	return reasons, nil
}

var (
	ownPackage   = regexp.MustCompile(`^(nginx|mariadb-server.*)$`) // the setup installs these
	otherPackage = regexp.MustCompile(`^(nginx-(core|full|light|extras)|apache2|(mysql|percona)-server.*|mysql-community-server)$`)
)

func (s *Setup) checkPackages(ctx context.Context) ([]string, error) {
	out, err := s.command(ctx, "/usr/bin/dpkg-query", "-W", "-f=${Package} ${db:Status-Status}\n")
	if err != nil {
		return nil, err
	}
	var reasons []string
	for line := range strings.Lines(out) {
		name, status, _ := strings.Cut(strings.TrimSpace(line), " ")
		if status == "not-installed" || status == "config-files" {
			continue
		}
		if otherPackage.MatchString(name) || ownPackage.MatchString(name) && s.record == nil {
			reasons = append(reasons, fmt.Sprintf("it needs a server without a web server or database, and the package %s is installed", name))
		}
	}
	return reasons, nil
}

// ownPorts are the ports the panel needs and the program that has them after an
// earlier run.
var ownPorts = []struct {
	port    int
	program string
}{{80, "nginx"}, {443, "nginx"}, {8443, "nginx"}, {3306, "mariadbd"}}

func (s *Setup) checkPorts(context.Context) ([]string, error) {
	sockets, err := s.listeners()
	if err != nil {
		return nil, err
	}
	var reasons []string
	for _, own := range ownPorts {
		for _, socket := range sockets {
			if socket.port != own.port || s.record != nil && socket.program == own.program {
				continue
			}
			by := "an unknown process"
			if socket.program != "" {
				by = fmt.Sprintf("%s (PID %s)", socket.program, socket.pid)
			}
			reasons = append(reasons, fmt.Sprintf("port %d is in use by %s", own.port, by))
			break
		}
	}
	return reasons, nil
}

// listener is a TCP socket that waits for connections.
type listener struct {
	address      string // as in /proc/net/tcp
	port         int
	program, pid string // empty if not found
}

// loopback is 127.0.0.1 in /proc/net/tcp on the architectures that Debian calls
// amd64 and arm64.
const loopback = "0100007F"

// listeners reads the TCP sockets of the system.
func (s *Setup) listeners() ([]listener, error) {
	var found []listener
	inodes := map[string]int{} // to an index in found
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(s.at(path))
		if errors.Is(err, os.ErrNotExist) {
			continue // no IPv6
		}
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "0A" { // TCP_LISTEN
				continue
			}
			address, hex, _ := strings.Cut(fields[1], ":")
			port, err := strconv.ParseUint(hex, 16, 16)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			inodes["socket:["+fields[9]+"]"] = len(found)
			found = append(found, listener{address: address, port: int(port)})
		}
	}
	links, err := filepath.Glob(s.at("/proc/[0-9]*/fd/*"))
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		// The process may have ended since.
		target, err := os.Readlink(link)
		i, ok := inodes[target]
		if err != nil || !ok || found[i].program != "" {
			continue
		}
		dir := filepath.Dir(filepath.Dir(link))
		if name, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
			found[i].program, found[i].pid = strings.TrimSpace(string(name)), filepath.Base(dir)
		}
	}
	return found, nil
}

// checkSSH makes sure that "sshd -T" tells the truth about the ports, because
// the firewall closes all others.
func (s *Setup) checkSSH(ctx context.Context) ([]string, error) {
	if ok, err := s.exists(sshd.Program); err != nil {
		return nil, err
	} else if !ok {
		return []string{"the OpenSSH server is not installed (package openssh-server)"}, nil
	}
	var reasons []string
	options, err := os.ReadFile(s.at("/etc/default/ssh"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for line := range strings.Lines(string(options)) {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "SSHD_OPTS=")
		if ok && !slices.Contains([]string{"", `""`, "''"}, value) {
			reasons = append(reasons, fmt.Sprintf("/etc/default/ssh starts sshd with the options %s, which override its configuration; move them to a file in /etc/ssh/sshd_config.d", value))
		}
	}
	// The exit status only says whether it is active.
	state, err := s.command(ctx, systemctl, "is-active", "ssh.socket")
	var exit *sysrun.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	if strings.TrimSpace(state) == "active" {
		reasons = append(reasons, "systemd listens for SSH (ssh.socket), so sshd does not know its ports; run: systemctl disable --now ssh.socket && systemctl enable --now ssh.service")
	}
	if _, err := sshd.Effective(ctx, s.run); err != nil {
		return append(reasons, "the configuration of the SSH server does not work: "+err.Error()), nil
	}
	conf, err := os.ReadFile(s.at("/etc/ssh/sshd_config"))
	if err != nil {
		return nil, err
	}
	if !includesDropIns(string(conf)) {
		reasons = append(reasons, "/etc/ssh/sshd_config does not read the files in /etc/ssh/sshd_config.d; add this as its first line: "+sshInclude)
	}
	return reasons, nil
}

// includesDropIns reports whether sshd reads /etc/ssh/sshd_config.d for all
// connections.
func includesDropIns(conf string) bool {
	for line := range strings.Lines(conf) {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
		case strings.EqualFold(fields[0], "Match"):
			return false
		case strings.EqualFold(fields[0], "Include") && slices.Contains(fields[1:], "/etc/ssh/sshd_config.d/*.conf"):
			return true
		}
	}
	return false
}
