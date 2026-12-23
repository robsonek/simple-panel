package agent

// The user of a site can log in with the keys in sshKeyDir, which belongs to
// root, and with nothing else: sshDropIn sees to that for all users of sites, also
// for those without a key. It makes sshd start sshSession for every session, a
// script that puts it into a sandbox like the ones of PHP and of the cron jobs.

import (
	"bytes"
	"context"
	_ "embed" // for the constant files
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	sshKeyDir = "/etc/ssh/authorized_keys.d"

	// sshd uses the first Match block that has a setting, so this name sorts early.
	// It sorts after the drop-in of the setup.
	sshDropIn  = sshd.DropInDir + "/01-simple-panel-sites.conf"
	sshSession = configDir + "/ssh/session"
	sshProfile = "/etc/profile.d/simple-panel.sh"
	sshService = "ssh.service"

	// sshMarker is the name of the marker for these files. No domain is called
	// that, because it has no dot.
	sshMarker = "sshd"

	bubblewrap = "/usr/bin/bwrap"

	// sshShell is the shell of site users with a key. sshd starts sshSession with
	// it, so it must not read any file of the site: bash would run ~/.bashrc, which
	// the sandbox does not hold yet. In the sandbox there is bash.
	sshShell = "/bin/sh"
	noShell  = "/usr/sbin/nologin"

	// siteUsers is the pattern in sshDropIn that the names of all site users fit.
	siteUsers = "sp_*"
)

// Replaced by tests: how long to wait for sshd after a reload.
var (
	sshDelay = 200 * time.Millisecond
	sshWait  = 20 * time.Second
)

var (
	//go:embed templates/sshd-sites.conf
	sshDropInData []byte
	//go:embed templates/ssh-session.sh
	sshSessionData []byte
	//go:embed templates/ssh-profile.sh
	sshProfileData []byte
)

func sshKeysPath(user string) string { return filepath.Join(sshKeyDir, user) }

// sshServerFiles are the same for all sites. The one that refers to another comes
// last.
func sshServerFiles() []file {
	return []file{
		{path: sshSession, data: sshSessionData, mode: 0o755},
		{path: sshProfile, data: sshProfileData, mode: 0o644},
		{path: sshDropIn, data: sshDropInData, mode: 0o644},
	}
}

// siteSSHSettings is what sshd has to say about users of sites, by the names of
// "sshd -T". Two of them cannot be in a Match block: with an environment that the
// site has written, or without PAM, a session could get around the sandbox.
var siteSSHSettings = []struct{ name, want string }{
	{"usepam", "yes"},
	{"permituserenvironment", "no"},
	{"authenticationmethods", "publickey"},
	{"pubkeyauthentication", "yes"},
	{"passwordauthentication", "no"},
	{"kbdinteractiveauthentication", "no"},
	{"authorizedkeysfile", sshKeyDir + "/%u"},
	{"authorizedkeyscommand", "none"},
	{"trustedusercakeys", "none"},
	{"permituserrc", "no"},
	{"exposeauthinfo", "no"},
	{"allowtcpforwarding", "local"},
	{"permitopen", "127.0.0.1:3306"},
	{"permitlisten", "none"},
	{"allowstreamlocalforwarding", "no"},
	{"allowagentforwarding", "no"},
	{"x11forwarding", "no"},
	{"permittunnel", "no"},
	{"forcecommand", "exec " + sshSession},
}

// checkSiteSettings refuses a configuration of sshd that gives users of sites
// something else than sshDropIn says, and names the line to change.
func (a *Agent) checkSiteSettings(conf sshd.Config) error {
	for _, s := range siteSSHSettings {
		got := conf.Setting(s.name)
		if got == s.want {
			continue
		}
		lines, err := sshd.Lines(a.root)
		if err != nil {
			return err
		}
		for _, line := range lines {
			// Only these two count outside of Match blocks.
			global := s.name == "usepam" || s.name == "permituserenvironment"
			if line.File == sshDropIn || !strings.EqualFold(line.Keyword, s.name) || (line.Match == "") != global {
				continue
			}
			where := ""
			if line.Match != "" {
				where = fmt.Sprintf(" below %q", line.Match)
			}
			return fmt.Errorf("%s has the line %q%s, which would also hold for the users of sites. Remove it or limit it to other users", line.File, line.Text, where)
		}
		return fmt.Errorf("it would use %q for users of sites, and not %q", s.name+" "+got, s.name+" "+s.want)
	}
	return nil
}

// ensureSSHServer makes sshd treat the users of sites as sshDropIn says. user is
// one of them. If anything is not as expected afterwards, the previous files come
// back. Open sessions go on, and so does the access of everybody else.
func (a *Agent) ensureSSHServer(ctx context.Context, user string) error {
	c, err := a.newChange(sshMarker, sshServerFiles()...)
	if err != nil || !c.pending() {
		return err
	}
	conf, err := a.checkSSHServer(ctx, c.interrupted)
	if err != nil {
		return err
	}
	if err := a.ensureDir(filepath.Dir(sshSession), 0o755, 0, 0); err != nil {
		return err
	}
	var undone error // what went wrong with putting the files back
	err = c.commit(func() error {
		if !c.changed(sshDropIn) {
			return nil
		}
		if _, err := a.run.Run(ctx, sysrun.Cmd{Path: sshd.Program, Args: []string{"-t"}}); err != nil {
			return rpc.Failed("the SSH server rejected the configuration for sites: "+complaint(err), err)
		}
		own, err := sshd.EffectiveFor(ctx, a.run, user, conf.Ports()[0])
		if err == nil {
			err = a.checkSiteSettings(own)
		}
		if err == nil {
			err = a.reloadSSH(ctx, user, conf)
		}
		if err != nil {
			return rpc.Failed(fmt.Sprintf("the SSH server cannot be used for sites: %v. It works as before", err), err)
		}
		return nil
	}, func() error { return nil }, func(ctx context.Context, restore func() error) error {
		undone = restore()
		if c.changed(sshDropIn) {
			// Also if it was not reloaded before: checkSSHServer would take the files
			// that were put back for changes of somebody else. This starts sshd if it
			// has ended.
			undone = errors.Join(undone, a.systemctl(ctx, "reload-or-restart", sshService))
		}
		return undone
	})
	if undone != nil {
		return rpc.Failed("the SSH server could not be put back as it was. Keep open sessions open and look at \"systemctl status ssh\" on the server", err)
	}
	return err
}

// checkSSHServer refuses to change the configuration of sshd if a reload would do
// more than that: what the administrator has changed but not activated yet could
// lock him out. It returns the present configuration.
func (a *Agent) checkSSHServer(ctx context.Context, interrupted bool) (conf sshd.Config, err error) {
	if ok, err := a.exists(sshd.Program); err != nil {
		return conf, err
	} else if !ok {
		return conf, rpc.Conflict("the SSH server is not installed (package openssh-server)")
	}
	if conf, err = sshd.Effective(ctx, a.run); err != nil {
		return conf, rpc.Conflict("the configuration of the SSH server does not work, correct it first: " + err.Error())
	}
	main, err := os.ReadFile(a.at("/etc/ssh/sshd_config"))
	if err != nil {
		return conf, err
	}
	if !sshd.IncludesDropIns(string(main)) {
		return conf, rpc.Conflict(fmt.Sprintf("/etc/ssh/sshd_config does not read the files in %s; add this as its first line: %s", sshd.DropInDir, sshd.IncludeLine))
	}
	processes, err := sshd.Processes(a.root)
	if err != nil {
		return conf, err
	}
	switch running := sshd.RunningPorts(processes); {
	case len(running) == 0:
		return conf, rpc.Conflict("no SSH server is running; run: systemctl enable --now ssh.service")
	case !slices.Equal(running, conf.Ports()):
		return conf, rpc.Conflict(fmt.Sprintf("the SSH server listens on port %s, but its configuration says port %s. Run \"sudo simple-panel setup\" on the server, which says what to do, and then try again",
			list(running), list(conf.Ports())))
	}
	if !interrupted {
		if path, err := a.unreadSSHFile(conf); err != nil {
			return conf, err
		} else if path != "" {
			return conf, rpc.Conflict(fmt.Sprintf("%s was changed, but the SSH server has not read it yet. Check that you can still log in with it: keep a session open, run \"systemctl reload ssh\" and log in with another one. Then try again", path))
		}
	}
	return conf, a.checkSiteNames()
}

func list(numbers []int) string {
	var texts []string
	for _, n := range numbers {
		texts = append(texts, strconv.Itoa(n))
	}
	return strings.Join(texts, " and ")
}

// unreadSSHFile returns a file of the configuration that has changed since sshd
// read it, or "". sshd writes the file with its PID whenever it does.
func (a *Agent) unreadSSHFile(conf sshd.Config) (string, error) {
	read, err := os.Stat(a.at(conf.Setting("pidfile")))
	if err != nil || !read.Mode().IsRegular() {
		return "", nil // nobody knows
	}
	lines, err := sshd.Lines(a.root)
	if err != nil {
		return "", err
	}
	var paths []string
	for _, line := range lines {
		if line.File != sshDropIn {
			paths = append(paths, line.File)
		}
	}
	files, err := filepath.Glob(a.at(sshd.DropInDir + "/*.conf"))
	if err != nil {
		return "", err
	}
	for _, path := range files { // also those without a line
		if path = strings.TrimPrefix(path, a.root); path != sshDropIn {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	// The directory changes when a file is added or removed.
	for _, path := range append(slices.Compact(paths), sshd.DropInDir) {
		if info, err := os.Stat(a.at(path)); err == nil && info.ModTime().After(read.ModTime()) {
			return path, nil
		}
	}
	return "", nil
}

// checkSiteNames refuses to go on if the drop-in would also hold for a person.
func (a *Agent) checkSiteNames() error {
	users, _, err := a.usersAndGroups()
	if err != nil {
		return err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	for name := range users {
		if _, ours := accts.Users[name]; !ours && sshd.Match(siteUsers, name) {
			return rpc.Conflict(fmt.Sprintf("names that start with sp_ are for sites, but there is a user %s that the panel has not created. Rename that user first, or SSH would no longer let it in as before", name))
		}
	}
	return nil
}

// reloadSSH has the running sshd read its files, and makes sure that it answers
// and lets a user of a site in with keys only.
func (a *Agent) reloadSSH(ctx context.Context, user string, conf sshd.Config) error {
	if err := a.systemctl(ctx, "reload", sshService); err != nil {
		return err
	}
	check := func() error {
		for _, at := range conf.Listen {
			at = sshd.Local(at)
			greeting, err := a.greeting(ctx, at.String())
			if err != nil {
				return fmt.Errorf("sshd does not answer at %s: %w", at, err)
			}
			if !strings.HasPrefix(greeting, "SSH-") {
				return fmt.Errorf("something else than sshd answers at %s", at)
			}
			methods, err := sshd.Offered(ctx, a.run, user, at)
			if err != nil {
				return err
			}
			if !slices.Equal(methods, []string{"publickey"}) {
				return fmt.Errorf("sshd still offers %s to users of sites at %s", strings.Join(methods, " and "), at)
			}
		}
		return nil
	}
	// The reload replaces the process that listens, but not at once.
	for deadline := time.Now().Add(sshWait); ; {
		err := check()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sshDelay):
		}
	}
}

// prepareSSH is ensureSSHServer for a site that works without it. The keys that a
// site could put into its own ~/.ssh must not count, whether it has some of the
// panel or not.
func (a *Agent) prepareSSH(ctx context.Context, user string, p rpc.Progress) {
	if ok, err := a.exists(sshd.Program); err != nil || !ok {
		return // nobody can log in
	}
	if err := a.ensureSSHServer(ctx, user); err != nil {
		slog.Error("the SSH server is not prepared for sites", "error", err)
		reason := "the log of the agent has the reason"
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			reason = reported.Message
		}
		p("Warning: nobody can log in to this site over SSH yet: " + reason)
	}
}

// UpdateSSH gives sites that an earlier version of the panel has created what
// SSH needs in this one. The agent calls it when it starts.
func (a *Agent) UpdateSSH(ctx context.Context) {
	if err := a.updateSSH(ctx); err != nil && ctx.Err() == nil {
		slog.Error("SSH for sites could not be brought up to date", "error", err)
	}
}

func (a *Agent) updateSSH(ctx context.Context) error {
	release, err := a.acquire(ctx, changeLock)
	if err != nil {
		return err
	}
	defer release()
	accts, err := a.loadAccounts()
	if err != nil || len(accts.Users) == 0 {
		return err
	}
	var user string
	for name, acct := range accts.Users {
		if err := a.ensureSSHLimits(ctx, acct.UID); err != nil {
			return err
		}
		user = name
	}
	a.prepareSSH(ctx, user, func(string) {})
	return nil
}

func userSlice(uid int) string { return "user-" + strconv.Itoa(uid) + ".slice" }
func sshLimitsPath(uid int) string {
	return filepath.Join(unitDir, userSlice(uid)+".d", "simple-panel.conf")
}
func userManagerUnit(uid int) string { return "user@" + strconv.Itoa(uid) + ".service" }

func sshLimits(uid int) file {
	return file{path: sshLimitsPath(uid), data: render("user.slice", nil), mode: 0o644}
}

// ensureSSHLimits limits all sessions of a site user together. It also keeps
// systemd from starting a service manager for the user, which would run what is in
// ~/.config/systemd/user of the site, outside of any sandbox.
func (a *Agent) ensureSSHLimits(ctx context.Context, uid int) error {
	limits := sshLimits(uid)
	wrong, err := a.check(limits)
	if err != nil || wrong == "" && a.masked(userManagerUnit(uid)) {
		return err
	}
	if err := a.ensureDir(filepath.Dir(limits.path), 0o755, 0, 0); err != nil {
		return err
	}
	if err := a.writeFile(limits); err != nil {
		return err
	}
	if err := a.ensureLink(filepath.Join(unitDir, userManagerUnit(uid)), "/dev/null"); err != nil {
		return err
	}
	return a.systemctl(ctx, "daemon-reload")
}

func (a *Agent) removeSSHLimits(ctx context.Context, uid int) error {
	if err := a.remove(filepath.Join(unitDir, userManagerUnit(uid))); err != nil {
		return err
	}
	if err := os.RemoveAll(a.at(filepath.Dir(sshLimitsPath(uid)))); err != nil {
		return err
	}
	return a.systemctl(ctx, "daemon-reload")
}

// endSSHSessions ends all SSH sessions of a user, with everything in them.
func (a *Agent) endSSHSessions(ctx context.Context, uid int) error {
	return a.systemctl(ctx, "stop", userSlice(uid))
}

// removeSSH ends the SSH access of a site that is being deleted.
func (a *Agent) removeSSH(ctx context.Context, user string, uid int) error {
	if err := a.remove(sshKeysPath(user)); err != nil {
		return err
	}
	return a.endSSHSessions(ctx, uid)
}

// shellOf returns the shell of a user, or "".
func (a *Agent) shellOf(user string) (string, error) {
	data, err := os.ReadFile(a.at("/etc/passwd"))
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Split(strings.TrimSpace(line), ":"); fields[0] == user && len(fields) == 7 {
			return fields[6], nil
		}
	}
	return "", nil
}

func (a *Agent) ensureShell(ctx context.Context, user, shell string) error {
	return a.changePasswd(ctx, "/etc/passwd", func() (bool, error) {
		now, err := a.shellOf(user)
		return now == shell, err
	}, "/usr/sbin/usermod", "--shell", shell, user)
}

// sshKeysFile has the keys of a site in the format of sshd, which reads it as the
// user of the site.
func sshKeysFile(user string, gid int, keys []api.SSHKey) file {
	var b bytes.Buffer
	b.WriteString("# Managed by simple-panel; changes are overwritten.\n")
	for _, key := range keys {
		fmt.Fprintf(&b, "%s %s\n", key.Key.Bare(), key.Name)
	}
	return file{path: sshKeysPath(user), data: b.Bytes(), mode: 0o640, gid: gid}
}

// presentSSHKeys returns the keys that the server accepts for a site.
func (a *Agent) presentSSHKeys(user string) ([]ident.SSHKey, error) {
	data, err := os.ReadFile(a.at(sshKeysPath(user)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []ident.SSHKey
	for line := range strings.Lines(string(data)) {
		if key, err := ident.ParseSSHKey(line); err == nil {
			keys = append(keys, key.Bare())
		}
	}
	return keys, nil
}

func validateSSHKeys(req api.SSHKeysApply) error {
	if want := ident.DeriveSiteUser(req.Site); req.User != want {
		return rpc.Invalid(fmt.Sprintf("the user of %s must be %s", req.Site, want))
	}
	if len(req.Keys) > api.MaxSSHKeys {
		return rpc.Invalid(fmt.Sprintf("a site can have at most %d SSH keys", api.MaxSSHKeys))
	}
	seen := map[ident.SSHKey]bool{}
	for _, key := range req.Keys {
		if err := ident.CheckSSHKeyName(key.Name); err != nil {
			return rpc.Invalid(err.Error())
		}
		if seen[key.Key.Bare()] {
			return rpc.Invalid(fmt.Sprintf("the key %s is given twice", key.Key.Fingerprint()))
		}
		seen[key.Key.Bare()] = true
	}
	return nil
}

// applySSHKeys implements api.OpSSHKeysApply.
func (a *Agent) applySSHKeys(ctx context.Context, req api.SSHKeysApply, p rpc.Progress) (struct{}, error) {
	if err := validateSSHKeys(req); err != nil {
		return struct{}{}, err
	}
	defer a.begin(req.Site)()
	spec, uid, err := a.changingSite(req.Site)
	if err != nil {
		return struct{}{}, err
	}
	user := spec.User.String()
	p("Setting up SSH for " + req.Site.String())
	if len(req.Keys) == 0 {
		err = a.closeSSH(ctx, user, uid)
	} else {
		err = a.openSSH(ctx, user, uid, req.Keys, p)
	}
	var reported *rpc.Error
	if err != nil && !errors.As(err, &reported) {
		err = rpc.Failed("cannot set up the SSH keys, apply them again", err)
	}
	return struct{}{}, err
}

// closeSSH takes the SSH access of a site away, whatever state sshd is in.
func (a *Agent) closeSSH(ctx context.Context, user string, uid int) error {
	return errors.Join(a.remove(sshKeysPath(user)), a.ensureShell(ctx, user, noShell), a.endSSHSessions(ctx, uid))
}

// openSSH lets in exactly these keys.
func (a *Agent) openSSH(ctx context.Context, user string, uid int, keys []api.SSHKey, p rpc.Progress) error {
	if problem, err := a.missingSandbox(); err != nil {
		return err
	} else if problem != "" {
		return rpc.Conflict(problem)
	}
	if err := a.ensureSSHLimits(ctx, uid); err != nil {
		return err
	}
	if err := a.ensureSSHServer(ctx, user); err != nil {
		return err
	}
	before, err := a.presentSSHKeys(user)
	if err != nil {
		return err
	}
	if err := a.ensureKeyDir(); err != nil {
		return err
	}
	wanted := sshKeysFile(user, uid, keys)
	if wrong, err := a.check(wanted); err != nil {
		return err
	} else if wrong != "" {
		if err := a.writeFile(wanted); err != nil {
			return err
		}
	}
	if err := a.ensureShell(ctx, user, sshShell); err != nil {
		return err
	}
	if slices.ContainsFunc(before, func(old ident.SSHKey) bool {
		return !slices.ContainsFunc(keys, func(k api.SSHKey) bool { return k.Key.Bare() == old })
	}) {
		p("Ending the SSH sessions of the site, because a key was removed")
		if err := a.endSSHSessions(ctx, uid); err != nil {
			return err
		}
	}
	problem, err := a.sshAccess(ctx, user)
	if err != nil {
		return err
	}
	if problem != "" {
		p("Warning: " + problem)
	}
	return nil
}

// ensureKeyDir keeps an existing directory as it is if only root can write there:
// the administrator may have keys of his own in it.
func (a *Agent) ensureKeyDir() error {
	info, err := os.Lstat(a.at(sshKeyDir))
	if errors.Is(err, fs.ErrNotExist) {
		return a.ensureDir(sshKeyDir, 0o711, 0, 0)
	}
	if err != nil {
		return err
	}
	if wrong, err := a.checkOwner(sshKeyDir, info.Mode(), 0, 0); err != nil {
		return err
	} else if wrong != "" || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return rpc.Conflict(sshKeyDir + " must be a directory of root that nobody else can write to")
	}
	return nil
}

// missingSandbox says what is missing for sessions, or returns "".
func (a *Agent) missingSandbox() (string, error) {
	ok, err := a.exists(bubblewrap)
	if err != nil || ok {
		return "", err
	}
	return "bubblewrap, which keeps SSH sessions of sites apart, is not installed. Run: apt-get install bubblewrap", nil
}

// sshAccess says how the server limits who can log in as a user, with the line to
// change, or returns "".
func (a *Agent) sshAccess(ctx context.Context, user string) (string, error) {
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		return "", rpc.Failed("cannot read the configuration of the SSH server", err)
	}
	// The group of a site user has the same name.
	limit, err := sshd.Admits(a.root, conf, user, []string{user}, siteUsers, siteUsers)
	if err != nil {
		return err.Error(), nil
	}
	return limit, nil
}

// sshKeysStatus implements api.OpSSHKeysStatus.
func (a *Agent) sshKeysStatus(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.SSHKeysStatus, error) {
	status := api.SSHKeysStatus{}
	spec, _, err := a.createdSite(ref.Domain)
	var reported *rpc.Error
	if errors.As(err, &reported) {
		return status, nil // there is no site yet
	}
	if err != nil {
		return status, err
	}
	keys, err := a.presentSSHKeys(spec.User.String())
	if err != nil || len(keys) == 0 {
		return status, err
	}
	for _, key := range keys {
		status.Fingerprints = append(status.Fingerprints, key.Fingerprint())
	}
	status.Problem, err = a.sshProblem(ctx, spec.User.String())
	return status, err
}

// sshProblem says why nobody can log in to a site that has keys, or from where
// only. It returns "" if all is well.
func (a *Agent) sshProblem(ctx context.Context, user string) (string, error) {
	if problem, err := a.missingSandbox(); err != nil || problem != "" {
		return problem, err
	}
	for _, f := range sshServerFiles() {
		if wrong, err := a.check(f); err != nil {
			return "", err
		} else if wrong != "" {
			return wrong + ". Apply the keys again.", nil
		}
	}
	return a.sshAccess(ctx, user)
}

// sshDrift adds how the SSH access of a site differs from what it should be.
func (a *Agent) sshDrift(user string, uid int, add func(string, error) error) error {
	if err := add(a.check(sshLimits(uid))); err != nil {
		return err
	}
	if unit := userManagerUnit(uid); !a.masked(unit) {
		add(unit+" is not masked", nil)
	}
	keys, err := a.exists(sshKeysPath(user))
	if err != nil {
		return err
	}
	shell := noShell
	if keys {
		shell = sshShell
		if err := add(a.checkOwner(sshKeysPath(user), 0o640, 0, uid)); err != nil {
			return err
		}
		for _, f := range sshServerFiles() {
			if err := add(a.check(f)); err != nil {
				return err
			}
		}
	}
	if now, err := a.shellOf(user); err != nil {
		return err
	} else if now != shell {
		add(fmt.Sprintf("the shell of %s is %s and not %s", user, now, shell), nil)
	}
	return nil
}
