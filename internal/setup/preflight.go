package setup

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// minMemory is what a server that is sold with 2 GB reports at least, in bytes.
const minMemory = 1_900_000_000

// Check refuses a server that is not suitable, with all the reasons. What an
// earlier run of the setup has installed is accepted. It changes nothing, except
// that a firewall of an earlier run lets in every port of SSH: whoever follows
// the advice in a refusal must not lock himself out.
func (s *Setup) Check(ctx context.Context) error {
	s.stepNow = 0
	s.begin("Checking this server")
	if err := s.load(); err != nil {
		return err
	}
	var reasons []string
	// checkSSH reports what is wrong with sshd itself.
	// checkFirewall reports rules that keep the setup from that.
	if s.finished() {
		var err error
		if s.sshAlone, _, err = s.sshProblems(ctx); err != nil {
			return err
		}
		for _, reason := range s.sshAlone {
			s.named[reason] = reason
		}
	}
	if len(s.sshAlone) > 0 {
		s.note("Leaving SSH and its ports in the firewall alone")
	} else if err, _ := s.keepSSHOpen(ctx); err != nil && !errors.As(err, new(errClosed)) {
		reasons = append(reasons, "the firewall could not be told to let in every port of SSH: "+err.Error())
	}
	for _, check := range []struct {
		look func(context.Context) ([]string, error)
		// always: a later run must not go on either, because it could lock somebody out or
		// work against another firewall. The others are about whether a server is suitable
		// for the setup. After it they are what the owner has changed.
		always bool
	}{
		{s.checkArchitecture, true}, {s.checkSystem, true}, {s.checkMemory, false}, {s.checkPanels, false}, {s.checkPackages, false},
		{s.checkPorts, false}, {s.checkOtherFirewalls, true}, {s.checkFirewall, false}, {s.checkIPv6, false}, {s.checkNameServers, false},
		{s.checkSSH, true}, {s.checkWhoIsConnected, true},
	} {
		found, err := check.look(ctx)
		if err != nil {
			return err
		}
		if check.always || !s.finished() {
			reasons = append(reasons, found...)
			continue
		}
		for _, reason := range found {
			s.named[reason] = reason // the same key as in nameClosed
		}
	}
	if len(reasons) == 0 {
		return nil
	}
	list := "\n  - " + strings.Join(reasons, "\n  - ") + s.alsoChanged()
	if s.record != nil {
		return fmt.Errorf("the setup cannot go on, for these reasons:%s", list)
	}
	return fmt.Errorf("simple-panel cannot be set up on this server. Nothing was changed.%s", list)
}

func (s *Setup) checkArchitecture(ctx context.Context) ([]string, error) {
	out, err := s.command(ctx, "/usr/bin/dpkg", "--print-architecture")
	if err != nil {
		return nil, err
	}
	if name := strings.TrimSpace(out); name != "amd64" && name != "arm64" {
		return []string{"it needs the architecture amd64 or arm64, and this server has " + name}, nil
	}
	return nil, nil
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

// checkIPv6 refuses a kernel without IPv6. nginx listens at its addresses as well, and
// would not start. It may be turned off with sysctl, which only takes them away.
func (s *Setup) checkIPv6(context.Context) ([]string, error) {
	if ok, err := s.exists("/proc/net/if_inet6"); ok || err != nil {
		return nil, err
	}
	return []string{"the kernel has no IPv6 at all, which nginx needs for its configuration; take ipv6.disable=1 out of GRUB_CMDLINE_LINUX in /etc/default/grub, run update-grub and restart the server"}, nil
}

// checkNameServers refuses a server that can only ask link-local name servers. Many
// clouds have theirs at the address of their metadata service, with the secrets of the
// server, so sites cannot reach it.
func (s *Setup) checkNameServers(context.Context) ([]string, error) {
	servers, err := agent.NameServers(s.at("/etc/resolv.conf"))
	if err != nil || len(servers) == 0 {
		return nil, err
	}
	if slices.ContainsFunc(servers, func(server netip.Addr) bool { return !agent.Unreachable(server) }) {
		return nil, nil
	}
	advice := "install a resolver on this server, which asks it for them: apt-get install systemd-resolved"
	if ok, err := s.exists("/usr/lib/systemd/systemd-resolved"); err != nil {
		return nil, err
	} else if ok {
		advice = "systemd-resolved is installed, but not used; turn it on and run: ln -sf ../run/systemd/resolve/stub-resolv.conf /etc/resolv.conf"
	}
	return []string{fmt.Sprintf("the only name server in /etc/resolv.conf is %s, which the sites of this server must not reach, because such addresses also have the secrets of the server; %s. "+
		"Then check that it knows the name server and finds names, before you go on: resolvectl status && getent hosts deb.debian.org", servers[0], advice)}, nil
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
	ownPackage = regexp.MustCompile(`^(nginx|mariadb-server.*)$`) // the setup installs these
	// otherCron are the packages of Debian 13 that provide cron-daemon besides cron. They read
	// /etc/cron.d as well, but the panel looks at cron.service to tell whether jobs start,
	// which none of them has. And if a job names a day of the month and one of the week,
	// systemd-cron waits for a day that is both, where cron takes either.
	otherCron    = regexp.MustCompile(`^(cronie|systemd-cron|bcron)$`)
	otherPackage = regexp.MustCompile(`^(nginx-(core|full|light|extras)|apache2|(mysql|percona)-server.*|mysql-community-server)$`)
)

func (s *Setup) checkPackages(ctx context.Context) ([]string, error) {
	cron, err := s.anotherCron(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.command(ctx, "/usr/bin/dpkg-query", "-W", "-f=${Package} ${db:Status-Status}\n")
	if err != nil {
		return nil, err
	}
	var reasons []string
	if cron != "" {
		reasons = append(reasons, fmt.Sprintf("it needs the package cron, because the panel looks at its service cron.service to tell whether the jobs of sites start, and the package %s is installed instead. The two exclude each other. To replace it, run: apt-get install cron", cron))
	}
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

// anotherCron returns the package that somebody has installed instead of cron, or "".
func (s *Setup) anotherCron(ctx context.Context) (string, error) {
	states, err := s.packageStates(ctx)
	if err != nil {
		return "", err
	}
	for name, state := range states {
		if otherCron.MatchString(name) && state != "not-installed" && state != "config-files" {
			return name, nil
		}
	}
	return "", nil
}

// checkOtherFirewalls refuses a server with another firewall than ufw. Two of them work
// against each other: each closes what the other one opens, and removes its rules when it
// starts or stops. apt would even remove the packages of some for that of ufw.
func (s *Setup) checkOtherFirewalls(ctx context.Context) ([]string, error) {
	states, err := s.packageStates(ctx)
	if err != nil {
		return nil, err
	}
	install, reload := " && apt-get install ufw", ""
	if ok, err := s.exists(ufw); err != nil {
		return nil, err
	} else if ok {
		install, reload = "", " && ufw reload" // the other one may have removed its rules
	}
	const why = "it has a firewall of its own, which works against the one that the setup uses (ufw)"
	const then = ", and allow with ufw what has to stay open, for example: ufw allow 3000/tcp"
	var reasons []string
	for _, name := range []string{"iptables-persistent", "netfilter-persistent"} {
		if state := states[name]; state != "" && state != "not-installed" && state != "config-files" {
			reasons = append(reasons, fmt.Sprintf("%s: the package %s is installed. Look at its rules with \"iptables-save\" and \"ip6tables-save\", run: netfilter-persistent flush && apt-get remove iptables-persistent netfilter-persistent%s%s%s",
				why, name, install, reload, then))
			break
		}
	}
	if state := states["firewalld"]; state != "" && state != "not-installed" && state != "config-files" {
		reasons = append(reasons, fmt.Sprintf("%s: the package firewalld is installed. Look at its rules with \"firewall-cmd --list-all-zones\", run: apt-get remove firewalld%s%s%s", why, install, reload, then))
	}
	// The package nftables is one of the tools of the setup. Its service is not.
	state, err := s.unitState(ctx, "nftables.service")
	if err != nil {
		return nil, err
	}
	if state.load != "not-found" && (state.active == "active" || strings.HasPrefix(state.file, "enabled")) {
		reasons = append(reasons, fmt.Sprintf("%s: nftables.service loads /etc/nftables.conf and removes the rules of all others whenever it starts or stops. Look at its rules with \"nft list ruleset\", run: systemctl disable --now nftables.service%s%s%s",
			why, install, reload, then))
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
	inode        string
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
			found = append(found, listener{address: address, port: int(port), inode: fields[9]})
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

// sshProcess is a running sshd that waits for connections.
type sshProcess struct {
	pid, command string
	ports        []int // in ascending order
}

func (s *Setup) sshProcesses() ([]sshProcess, error) {
	sockets, err := s.listeners()
	if err != nil {
		return nil, err
	}
	programs, err := filepath.Glob(s.at("/proc/[0-9]*/exe"))
	if err != nil {
		return nil, err
	}
	var found []sshProcess
	for _, exe := range programs {
		dir := filepath.Dir(exe)
		// After an upgrade the file of the running program is gone.
		target, err := os.Readlink(exe)
		if err != nil || strings.TrimSuffix(target, " (deleted)") != sshd.Program || !rootOwns(dir) {
			continue
		}
		links, err := filepath.Glob(filepath.Join(dir, "fd", "*"))
		if err != nil {
			return nil, err
		}
		p := sshProcess{pid: filepath.Base(dir)}
		for _, link := range links {
			target, _ := os.Readlink(link)
			for _, socket := range sockets {
				if target == "socket:["+socket.inode+"]" {
					p.ports = append(p.ports, socket.port)
				}
			}
		}
		if len(p.ports) == 0 {
			continue
		}
		slices.Sort(p.ports)
		p.ports = slices.Compact(p.ports)
		command, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		p.command = strings.Join(strings.FieldsFunc(string(command), func(r rune) bool { return r == 0 || unicode.IsSpace(r) }), " ")
		found = append(found, p)
	}
	return found, nil
}

// runningSSH returns the ports on which sshd really listens, in ascending order.
func (s *Setup) runningSSH() ([]int, error) {
	processes, err := s.sshProcesses()
	var ports []int
	for _, p := range processes {
		ports = append(ports, p.ports...)
	}
	slices.Sort(ports)
	return slices.Compact(ports), err
}

// rootOwns reports whether a process, given as its directory in /proc, runs as
// root. The user of a site can start sshd as well.
func rootOwns(process string) bool {
	status, err := os.ReadFile(filepath.Join(process, "status"))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(status)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "Uid:" {
			return fields[1] == "0"
		}
	}
	return false
}

// checkSSHPorts returns how the ports of the running sshd differ from those in
// its configuration and what to do about it, or "".
func (s *Setup) checkSSHPorts(ctx context.Context, conf sshd.Config) (string, error) {
	others, wrong, err := s.sshPortProblems(ctx, conf)
	return strings.Join(append(others, wrong...), "; "), err
}

// sshPortProblems is checkSSHPorts, with the SSH servers besides that of ssh.service first.
func (s *Setup) sshPortProblems(ctx context.Context, conf sshd.Config) (others, wrong []string, err error) {
	processes, err := s.sshProcesses()
	if err != nil {
		return nil, nil, err
	}
	if len(processes) == 0 {
		return nil, []string{"no SSH server is running; run: systemctl enable --now ssh.service"}, nil
	}
	if running, err := s.runningSSH(); err != nil || slices.Equal(running, conf.Ports()) {
		return nil, nil, err
	}
	main, err := s.command(ctx, systemctl, "show", "--property=MainPID", "--value", sshService)
	if err != nil {
		return nil, nil, err
	}
	main = strings.TrimSpace(main)
	configured := portList(conf.Ports())
	for _, p := range processes {
		var found, advice string
		reasons := &wrong
		switch {
		case main == "0":
			found = fmt.Sprintf("ssh.service does not run, and an SSH server that was started by hand (PID %s, %q) listens on port %s", p.pid, p.command, portList(p.ports))
			advice = fmt.Sprintf("Run: systemctl enable --now ssh.service. Only when you can log in at port %s, end the other one", configured)
		case p.pid != main:
			reasons = &others
			found = fmt.Sprintf("another SSH server (PID %s, %q) listens on port %s. The setup only knows the one of ssh.service and could not tell whom this one lets in", p.pid, p.command, portList(p.ports))
			advice = "Stop it, or give its port to ssh.service with a file in /etc/ssh/sshd_config.d"
		case !slices.Equal(p.ports, conf.Ports()):
			found = fmt.Sprintf("sshd (PID %s) listens on port %s, but its configuration says port %s", p.pid, portList(p.ports), configured)
			advice = "If the configuration is right, run: systemctl reload ssh. If not, correct it in /etc/ssh; a port that is an option of the service, see \"systemctl cat ssh\", belongs there too"
		default:
			continue
		}
		advice, err := s.sshAdvice(ctx, advice+". Then run this command again")
		if err != nil {
			return nil, nil, err
		}
		*reasons = append(*reasons, found+". "+advice)
	}
	return others, wrong, nil
}

func portList(ports []int) string {
	return strings.Trim(strings.ReplaceAll(fmt.Sprint(ports), " ", ", "), "[]")
}

// sshPorts returns the ports of the running sshd and those it will have once it
// reads its configuration again.
func (s *Setup) sshPorts(ctx context.Context) ([]int, error) {
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return nil, err
	}
	ports, err := s.runningSSH()
	if err != nil {
		return nil, err
	}
	ports = append(ports, conf.Ports()...)
	slices.Sort(ports)
	return slices.Compact(ports), nil
}

// checkWhoIsConnected is checkSSHLimits for Check. A later run mostly changes nothing about
// who gets in. If it is going to, the step of the firewall looks again, and the others can
// come.
func (s *Setup) checkWhoIsConnected(ctx context.Context) ([]string, error) {
	if s.finished() {
		return nil, nil
	}
	reason, err := s.checkSSHLimits(ctx)
	if err != nil || reason == "" {
		return nil, err
	}
	return []string{reason}, nil
}

// checkSSH makes sure that "sshd -T" tells the truth about the ports, because
// the firewall closes all others. In a later run see sshAlone.
func (s *Setup) checkSSH(ctx context.Context) ([]string, error) {
	unknown, wrong, err := s.sshProblems(ctx)
	if s.finished() {
		return wrong, err
	}
	return append(unknown, wrong...), err
}

// sshProblems returns how the owner runs SSH in a way that the setup does not understand,
// and what cannot be right.
func (s *Setup) sshProblems(ctx context.Context) (unknown, wrong []string, err error) {
	if ok, err := s.exists(sshd.Program); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, []string{"the OpenSSH server is not installed (package openssh-server)"}, nil
	}
	options, err := os.ReadFile(s.at("/etc/default/ssh"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	for line := range strings.Lines(string(options)) {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "SSHD_OPTS=")
		if ok && !slices.Contains([]string{"", `""`, "''"}, value) {
			unknown = append(unknown, fmt.Sprintf("/etc/default/ssh starts sshd with the options %s, which override its configuration; move them to a file in /etc/ssh/sshd_config.d", value))
		}
	}
	// The exit status only says whether it is active.
	state, err := s.command(ctx, systemctl, "is-active", "ssh.socket")
	var exit *sysrun.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, nil, err
	}
	socketActive := strings.TrimSpace(state) == "active"
	if socketActive {
		advice, err := s.sshAdvice(ctx, "Run: systemctl disable --now ssh.socket && systemctl enable --now ssh.service")
		if err != nil {
			return nil, nil, err
		}
		unknown = append(unknown, "systemd listens for SSH (ssh.socket), so sshd does not know its ports. "+advice)
	}
	effective, err := sshd.Effective(ctx, s.run)
	if err != nil {
		reason := "the configuration of the SSH server does not work: " + err.Error() + ". Correct it and run this command again"
		if on, err := s.firewallOn(ctx); err != nil {
			return nil, nil, err
		} else if on {
			reason += " before you reload sshd or restart the machine: a new port of SSH is not open in the firewall yet"
		}
		return unknown, append(wrong, reason), nil
	}
	if !socketActive {
		others, ports, err := s.sshPortProblems(ctx, effective)
		if err != nil {
			return nil, nil, err
		}
		unknown, wrong = append(unknown, others...), append(wrong, ports...)
	}
	conf, err := os.ReadFile(s.at("/etc/ssh/sshd_config"))
	if err != nil {
		return nil, nil, err
	}
	if !sshd.IncludesDropIns(string(conf)) {
		unknown = append(unknown, "/etc/ssh/sshd_config does not read the files in /etc/ssh/sshd_config.d; add this as its first line: "+sshd.IncludeLine)
	}
	return unknown, wrong, nil
}
