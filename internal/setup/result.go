package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/robsonek/simple-panel/internal/sshd"
)

// result looks at the server as it is after all steps and returns what is wrong with it.
// It does not rely on what the steps have done or found: that they have ended without an
// error is no proof. What somebody has turned off on purpose is not wrong, see wanted.
func (s *Setup) result(ctx context.Context) ([]string, error) {
	var problems []string
	for _, check := range []func(context.Context) ([]string, error){
		s.resultPackages, s.resultFirewall, s.resultAdmin, s.resultSSH, s.resultUpdates,
		s.resultWeb, s.resultPHP, s.resultMariaDB, s.resultPanel, s.resultFail2ban,
	} {
		found, err := check(ctx)
		if err != nil {
			return nil, err
		}
		problems = append(problems, found...)
	}
	return problems, nil
}

// unitProblem says what is wrong with a unit, or returns "". One that somebody has turned
// off is right as it is.
func (s *Setup) unitProblem(ctx context.Context, u service) (string, error) {
	state, err := s.unitState(ctx, u.unit)
	switch {
	case err != nil:
		return "", err
	case s.leaveOff(u, state):
		return "", nil
	case state.disabled():
		return fmt.Sprintf("%s does not start with the system, and then %s", u.unit, u.without), nil
	case !state.running() && !u.once:
		return fmt.Sprintf("%s does not run, so %s", u.unit, u.without), nil
	}
	return "", nil
}

func (s *Setup) unitProblems(ctx context.Context, units ...service) (problems []string, err error) {
	for _, u := range units {
		problem, err := s.unitProblem(ctx, u)
		if err != nil {
			return nil, err
		}
		if problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems, nil
}

func (s *Setup) resultPackages(ctx context.Context) ([]string, error) {
	states, err := s.packageStates(ctx)
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, name := range slices.Concat(toolPackages, []string{"nginx", "mariadb-server"}) {
		if state := states[name]; state != "installed" {
			problems = append(problems, fmt.Sprintf("the package %s is not installed completely (%s)", name, orNone(state)))
		}
	}
	// What apt really reads, whatever the files say.
	out, err := s.command(ctx, "/usr/bin/apt-get", "indextargets", "--format", "$(SITE)")
	if err != nil {
		return append(problems, "apt cannot use its sources: "+err.Error()), nil
	}
	sites := strings.Fields(out)
	for _, repo := range repositories {
		if !slices.ContainsFunc(sites, func(site string) bool { return strings.Contains(site, repo.Host()) }) {
			problems = append(problems, fmt.Sprintf("apt does not use the repository of %s, so there are no updates from it", repo.Name))
		}
	}
	return problems, nil
}

func orNone(state string) string {
	if state == "" {
		return "not there"
	}
	return state
}

// packageStates returns the state of every package that dpkg knows.
func (s *Setup) packageStates(ctx context.Context) (map[string]string, error) {
	out, err := s.command(ctx, "/usr/bin/dpkg-query", "-W", "-f=${Package} ${db:Status-Status}\n")
	if err != nil {
		return nil, err
	}
	states := map[string]string{}
	for line := range strings.Lines(out) {
		name, state, _ := strings.Cut(strings.TrimSpace(line), " ")
		if states[name] != "installed" { // the same for another architecture
			states[name] = state
		}
	}
	return states, nil
}

func (s *Setup) resultFirewall(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, ufwUnit)
	if err != nil {
		return nil, err
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	if err != nil {
		return nil, err
	}
	if !strings.Contains(state, "Status: active\n") {
		problems = append(problems, "the firewall is off")
	} else if !strings.Contains(state, "\nDefault: deny (incoming)") && !strings.Contains(state, "\nDefault: reject (incoming)") {
		problems = append(problems, "the firewall lets in whatever no rule is about")
	}
	if on, err := s.firewallStaysOn(); err != nil {
		return nil, err
	} else if !on {
		problems = append(problems, "the firewall is off after the next start of the system")
	}
	present, err := s.added(ctx)
	if err != nil {
		return nil, err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return nil, err
	}
	for _, port := range ports {
		if name := strconv.Itoa(port) + "/tcp"; !present.has(sshPurpose, name) {
			problems = append(problems, fmt.Sprintf("the firewall does not let in port %s of SSH", name))
		}
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp", panelPort + "/tcp"} {
		if !present.has("", port) {
			problems = append(problems, fmt.Sprintf("the firewall does not let everybody in at port %s", port))
		}
	}
	return problems, nil
}

func (s *Setup) resultAdmin(ctx context.Context) ([]string, error) {
	name := s.record.AdminUser
	user, err := s.lookup(name)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return []string{fmt.Sprintf("the administrator %s does not exist any more", name)}, nil
	}
	// The last rule counts, wherever it is.
	out, err := s.command(ctx, "/usr/bin/sudo", "-n", "-l", "-U", name)
	if err != nil || !regexp.MustCompile(`(?m)^\s*\(ALL : ALL\) NOPASSWD: ALL$`).MatchString(out) {
		return []string{fmt.Sprintf("the administrator %s cannot use sudo for everything without a password: another file in /etc/sudoers.d takes that away, or /etc/sudoers does not read them", name)}, nil
	}
	return nil, nil
}

func (s *Setup) resultSSH(ctx context.Context) ([]string, error) {
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return nil, err
	}
	problems, err := s.unitProblems(ctx, sshUnit)
	if err != nil {
		return nil, err
	}
	reason, err := s.checkSSHPorts(ctx, conf)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		problems = append(problems, reason)
	}
	if !conf.ExposesAuthInfo {
		problems = append(problems, "SSH does not tell a session how it was opened, which \"simple-panel ssh confirm\" needs")
	}
	if s.record.SSHConfirmed && (conf.Passwords() || conf.Root) {
		problems = append(problems, "SSH accepts passwords or logins of root, although \"simple-panel ssh confirm\" has turned that off")
	}
	if reason, err := s.sshStale(ctx, conf); err != nil {
		return nil, err
	} else if reason != "" {
		problems = append(problems, "the SSH server does not do what its files say: "+reason)
	}
	return problems, nil
}

func (s *Setup) resultUpdates(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, updateTimers...)
	if err != nil {
		return nil, err
	}
	out, err := s.command(ctx, "/usr/bin/apt-config", "dump")
	if err != nil {
		return nil, err
	}
	for _, setting := range []string{"APT::Periodic::Enable", "APT::Periodic::Update-Package-Lists", "APT::Periodic::Unattended-Upgrade"} {
		if !strings.Contains(out, setting+` "1";`) {
			problems = append(problems, fmt.Sprintf("there are no automatic security updates, because another file in /etc/apt/apt.conf.d sets %s", setting))
		}
	}
	return problems, nil
}

func (s *Setup) resultWeb(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, nginxUnit)
	if err != nil {
		return nil, err
	}
	sockets, err := s.listeners()
	if err != nil {
		return nil, err
	}
	for _, port := range []int{80, 443, 8443} {
		if !slices.ContainsFunc(sockets, func(l listener) bool { return l.port == port && l.program == "nginx" }) {
			problems = append(problems, fmt.Sprintf("nginx does not listen on port %d", port))
		}
	}
	if data, err := os.ReadFile(s.at("/proc/sys/kernel/yama/ptrace_scope")); err == nil && strings.TrimSpace(string(data)) == "0" {
		problems = append(problems, "kernel.yama.ptrace_scope is 0, so programs of a site can take over others of the same site")
	}
	more, err := s.unitProblems(ctx, cronUnit)
	return append(problems, more...), err
}

func (s *Setup) resultPHP(ctx context.Context) ([]string, error) {
	units, err := s.packagedFPM(ctx)
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, unit := range units {
		if state, err := s.unitState(ctx, unit); err != nil {
			return nil, err
		} else if !state.masked() || state.running() {
			problems = append(problems, fmt.Sprintf("%s is not masked: it belongs to no site and runs without the limits of one", unit))
		}
	}
	return problems, nil
}

func (s *Setup) resultMariaDB(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, mariadbUnit)
	if err != nil || len(problems) > 0 || s.turnedOff[mariadbUnit.unit] != "" {
		return problems, err
	}
	if err := s.askMariaDB(ctx); err != nil {
		problems = append(problems, "MariaDB does not answer: "+err.Error())
	}
	if err := s.onlyLocalMariaDB(); err != nil {
		problems = append(problems, err.Error())
	}
	return problems, nil
}

func (s *Setup) resultPanel(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, panelUnits...)
	if err != nil {
		return nil, err
	}
	if status, err := s.behindGate(ctx); err != nil {
		problems = append(problems, "the panel does not answer nginx: "+err.Error())
	} else if status != 200 {
		problems = append(problems, fmt.Sprintf("the panel answers nginx with status %d instead of 200; look at \"journalctl -u simple-panel\"", status))
	}
	gid, err := s.group(webGroup)
	if err != nil {
		return nil, err
	}
	if !s.usableCertificate() {
		problems = append(problems, "the panel has no valid certificate")
	} else if problem := s.fileProblem(panelCertificate, 0o600, 0); problem != "" {
		problems = append(problems, problem)
	}
	if s.gateHasPassword() { // if not, the last step makes one
		if problem := s.fileProblem(gatePasswords, 0o640, gid); problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems, nil
}

func (s *Setup) fileProblem(path string, mode os.FileMode, gid int) string {
	info, err := os.Lstat(s.at(path))
	if errors.Is(err, os.ErrNotExist) {
		return path + " is missing"
	}
	if err != nil {
		return err.Error()
	}
	uid, gid := s.owner(0, gid)
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || info.Mode() != mode || int(st.Uid) != uid || int(st.Gid) != gid {
		return path + " has another owner or mode than it should have"
	}
	return ""
}

func (s *Setup) resultFail2ban(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, fail2banUnit)
	if err != nil || len(problems) > 0 || s.turnedOff[fail2banUnit.unit] != "" {
		return problems, err
	}
	for _, jail := range jails {
		if _, err := s.command(ctx, fail2banClient, "status", jail); err != nil {
			problems = append(problems, fmt.Sprintf("fail2ban runs without the jail %s: %v", jail, err))
		}
	}
	return problems, nil
}

// packagedFPM returns the services that come with the installed versions of PHP. Every
// site has one of its own instead.
func (s *Setup) packagedFPM(ctx context.Context) ([]string, error) {
	states, err := s.packageStates(ctx)
	if err != nil {
		return nil, err
	}
	var units []string
	for name, state := range states {
		if fpmPackage.MatchString(name) && state != "not-installed" && state != "config-files" {
			units = append(units, name+".service")
		}
	}
	slices.Sort(units)
	return units, nil
}

var fpmPackage = regexp.MustCompile(`^php\d+\.\d+-fpm$`)
