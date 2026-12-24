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
	"time"

	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Replaced by tests.
var resultPause = 4 * time.Second

// result looks at the server as it is after all steps and returns what is wrong with it.
// It does not rely on what the steps have done or found: that they have ended without an
// error is no proof. What the owner has changed after the setup is not wrong and goes into
// s.named, see Run.
//
// A service that fails at its start is started again by systemd and runs for a moment each
// time, so this looks at all of them twice.
func (s *Setup) result(ctx context.Context) ([]string, error) {
	services := slices.Concat([]service{nginxUnit, mariadbUnit, fail2banUnit}, panelUnits)
	before := map[string]string{}
	for _, u := range services {
		state, err := s.unitState(ctx, u.unit)
		if err != nil {
			return nil, err
		}
		before[u.unit] = state.restarts
	}
	began := time.Now()
	var problems []string
	for _, check := range []func(context.Context) ([]string, error){
		s.resultPackages, s.resultFirewall, s.resultAdmin, s.resultSSH, s.resultUpdates,
		s.resultWeb, s.resultPHP, s.resultMariaDB, s.resultBackups, s.resultPanel, s.resultFail2ban,
	} {
		found, err := check(ctx)
		if err != nil {
			return nil, err
		}
		problems = append(problems, found...)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(resultPause - time.Since(began)):
	}
	for _, u := range services {
		state, err := s.unitState(ctx, u.unit)
		if err != nil {
			return nil, err
		}
		if state.restarts != before[u.unit] && state.restarts != "0" { // it is 0 after somebody has started it again
			problems = append(problems, fmt.Sprintf("%s fails and is started again all the time, so %s; look at \"journalctl -u %s\"", u.unit, u.without, u.unit))
		} else if problem, err := s.unitProblem(ctx, u); err != nil {
			return nil, err
		} else if problem != "" && !slices.Contains(problems, problem) {
			problems = append(problems, problem)
		}
	}
	return problems, nil
}

// changed returns a problem before the end of the first setup, and otherwise names it as a
// change of the owner.
func (s *Setup) changed(key, text string) []string {
	if !s.finished() {
		return []string{text}
	}
	s.named[key] = text
	return nil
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
		// After an upgrade of packages, the refresh of the panel may be starting it again at
		// this moment.
		stopped := errors.New("stopped")
		err := poll(ctx, func() error {
			if state, err := s.unitState(ctx, u.unit); err != nil || !state.running() {
				return errors.Join(stopped, err)
			}
			return nil
		})
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return fmt.Sprintf("%s does not run, so %s", u.unit, u.without), nil
		}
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
	tools, _, err := s.toolNames(ctx)
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, name := range slices.Concat(tools, []string{"nginx", "mariadb-server"}) {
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
		if !s.firewallLeftOff { // the step has told it, with the reason
			problems = append(problems, "the firewall is off")
		}
	} else if !strings.Contains(state, "\nDefault: deny (incoming)") && !strings.Contains(state, "\nDefault: reject (incoming)") {
		problems = append(problems, "the firewall lets in whatever no rule is about")
	}
	if on, err := s.firewallStaysOn(); err != nil {
		return nil, err
	} else if !on && !s.firewallLeftOff {
		problems = append(problems, "the firewall is off after the next start of the system")
	}
	present, err := s.rules(ctx)
	if err != nil {
		return nil, err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return nil, err
	}
	// A rule of the owner that closes a port is named by the step.
	for _, port := range ports {
		if len(s.sshAlone) > 0 {
			break
		}
		if name := strconv.Itoa(port) + "/tcp"; !present.Has(true, name) && (present.Port(name).Closing == "" || !s.finished()) {
			problems = append(problems, fmt.Sprintf("the firewall does not let in port %s of SSH", name))
		}
	}
	for _, port := range []string{"80/tcp", "443/tcp", "443/udp", panelPort + "/tcp"} {
		if !present.Has(false, port) && (present.Port(port).Closing == "" || !s.finished()) {
			problems = append(problems, fmt.Sprintf("the firewall does not let in port %s", port))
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
		return s.changed("admin", fmt.Sprintf("the administrator %s does not exist any more. The panel does not need him; make sure that somebody else can log in and use sudo", name)), nil
	}
	out, err := s.command(ctx, "/usr/bin/sudo", "-n", "-l", "-U", name)
	var exit *sysrun.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	// The last rule about a command counts, wherever it is.
	last := ""
	for line := range strings.Lines(out) {
		if m := sudoRule.FindStringSubmatch(strings.TrimRight(line, "\n")); m != nil {
			last = m[1]
		}
	}
	if err == nil && strings.Contains(last, "NOPASSWD:") {
		return nil, nil
	}
	return s.changed("sudo", fmt.Sprintf("the administrator %s cannot use sudo for everything without a password, because of what is in /etc/sudoers and /etc/sudoers.d. "+
		"If you want that back: echo '%s ALL=(ALL:ALL) NOPASSWD: ALL' >%s && chmod 440 %s", name, name, sudoersPath, sudoersPath)), nil
}

// sudoRule is a rule in the output of "sudo -l" that is about all commands of all users.
var sudoRule = regexp.MustCompile(`^\s+\(ALL(?: : ALL)?\) ((?:[A-Z_]+: )*)ALL$`)

func (s *Setup) resultSSH(ctx context.Context) ([]string, error) {
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return nil, err
	}
	var problems []string
	if s.record.SSHConfirmed && (conf.Passwords() || conf.Root) {
		problems = append(problems, "SSH accepts passwords or logins of root, although \"simple-panel ssh confirm\" has turned that off")
	}
	if len(s.sshAlone) > 0 {
		return problems, nil
	}
	more, err := s.unitProblems(ctx, sshUnit)
	if err != nil {
		return nil, err
	}
	problems = append(problems, more...)
	reason, err := s.checkSSHPorts(ctx, conf)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		problems = append(problems, reason)
	}
	if !conf.ExposesAuthInfo {
		problems = append(problems, s.changed("ssh ExposeAuthInfo", "another file in /etc/ssh turns ExposeAuthInfo off, so \"simple-panel ssh confirm\" cannot tell how a session was opened")...)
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
		// A number of days, "12h" and "always" are other ways to turn it on.
		m := regexp.MustCompile(`(?m)^` + setting + ` "([^"]*)";`).FindStringSubmatch(out)
		if m == nil || m[1] == "" || strings.Trim(m[1], "0") == "" {
			problems = append(problems, s.changed("updates "+setting, fmt.Sprintf("there are no automatic security updates, because /etc/apt/apt.conf or another file in /etc/apt/apt.conf.d turns %s off", setting))...)
		}
	}
	return problems, nil
}

func (s *Setup) resultWeb(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, nginxUnit)
	if err != nil {
		return nil, err
	}
	var closed []string
	if err := poll(ctx, func() error { // see unitProblem
		sockets, err := sshd.Listeners(s.root)
		if err != nil {
			return err
		}
		closed = nil
		for _, port := range []int{80, 443, 8443} {
			if !slices.ContainsFunc(sockets, func(l sshd.Listener) bool { return l.Port == port && l.Program == "nginx" }) {
				closed = append(closed, fmt.Sprintf("nginx does not listen on port %d", port))
			}
		}
		if len(closed) > 0 {
			return errors.New(closed[0])
		}
		return nil
	}); err != nil && len(closed) == 0 {
		return nil, err
	}
	problems = append(problems, closed...)
	if data, err := os.ReadFile(s.at("/proc/sys/kernel/yama/ptrace_scope")); err == nil && strings.TrimSpace(string(data)) == "0" {
		problems = append(problems, "kernel.yama.ptrace_scope is 0, so programs of a site can take over others of the same site")
	}
	if _, cron, err := s.toolNames(ctx); err != nil || !cron {
		return problems, err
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
	if err != nil {
		return problems, err
	}
	if err := s.onlyLocalMariaDB(); err != nil {
		problems = append(problems, s.changed("mariadb address", err.Error()+". The firewall closes its port, unless you have opened it")...)
	}
	if len(problems) > 0 || s.named[mariadbUnit.unit] != "" {
		return problems, nil
	}
	if err := s.askMariaDB(ctx); err != nil {
		problems = append(problems, "MariaDB does not answer: "+err.Error())
	}
	return problems, nil
}

func (s *Setup) resultBackups(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, backupTimer)
	if err != nil {
		return nil, err
	}
	if err := s.backupsWork(ctx, s.run); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		problems = append(problems, "the backups on this server cannot be used, so no site can be deleted or restored in the panel: "+err.Error())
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
	if err := poll(ctx, func() error { return s.askAgent(ctx) }); err != nil {
		problems = append(problems, "the agent does not answer the panel, which can therefore change nothing; look at \"journalctl -u simple-panel-agent\": "+err.Error())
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
	if s.finished() && !info.Mode().IsRegular() {
		return "" // see panelFiles
	}
	uid, gid := s.owner(0, gid)
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || info.Mode() != mode || int(st.Uid) != uid || int(st.Gid) != gid {
		return path + " has another owner or mode than it should have"
	}
	return ""
}

func (s *Setup) resultFail2ban(ctx context.Context) ([]string, error) {
	problems, err := s.unitProblems(ctx, fail2banUnit)
	if err != nil || len(problems) > 0 || s.named[fail2banUnit.unit] != "" {
		return problems, err
	}
	enabled, err := s.enabledJails(ctx)
	if err != nil {
		return nil, err
	}
	for _, jail := range enabled {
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
