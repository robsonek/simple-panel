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

	sshKeysMode = 0o640
)

// Replaced by tests: how long to wait for sshd after a reload.
var (
	sshDelay = 200 * time.Millisecond
	sshWait  = 20 * time.Second

	// sshEndLimit is how long ending the sessions of a site may take altogether.
	sshEndLimit = 30 * time.Second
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
	{"acceptenv", "LANG LC_* COLORTERM NO_COLOR"},
}

// siteConfig returns what sshd does with a user of a site from the internet.
func (a *Agent) siteConfig(ctx context.Context, user string) (sshd.Config, error) {
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		return conf, err
	}
	return sshd.EffectiveFor(ctx, a.run, user, conf.Ports()[0])
}

// checkSiteSettings refuses a configuration of sshd that gives users of sites
// something else than sshDropIn says, and names the line to change. conf is what
// siteConfig returns.
func (a *Agent) checkSiteSettings(conf sshd.Config) error {
	lines, err := sshd.Lines(a.root)
	if err != nil {
		return err
	}
	refuse := func(line sshd.Line) error {
		return fmt.Errorf("%s, which would also hold for the users of sites. Remove it or limit it to other users", line.Where())
	}
	wanted := map[string]string{}
	for _, s := range siteSSHSettings {
		wanted[s.name] = s.want
	}
	// The first Match block that has a setting wins. One may only hold for certain
	// addresses or ports, which conf does not show.
	before := true
	for _, line := range lines {
		if line.File == sshDropIn {
			before = false
			continue
		}
		name := strings.ToLower(line.Keyword)
		if name == "challengeresponseauthentication" || name == "skeyauthentication" { // its old names
			name = "kbdinteractiveauthentication"
		}
		want, ok := wanted[name]
		if !ok || line.Match == "" || !line.MayApply(conf.User, []string{conf.User}) {
			continue
		}
		if name == "acceptenv" { // these add up, also those of later blocks
			if !onlyVariables(line.Args, want) {
				return refuse(line)
			}
		} else if before && !strings.EqualFold(strings.Join(line.Args, " "), want) {
			return refuse(line)
		}
	}
	for _, s := range siteSSHSettings {
		got := conf.Setting(s.name)
		if got == s.want || s.name == "acceptenv" && onlyVariables(strings.Fields(got), s.want) {
			continue
		}
		for _, line := range lines {
			// Outside of Match blocks, only these are not set by ours.
			if (s.name == "usepam" || s.name == "permituserenvironment") && line.Match == "" && strings.EqualFold(line.Keyword, s.name) {
				return refuse(line)
			}
		}
		return fmt.Errorf("sshd uses %q for users of sites, and not %q", s.name+" "+got, s.name+" "+s.want)
	}
	return nil
}

// onlyVariables reports whether each entry of a list of AcceptEnv is covered by one
// of allowed. A pattern is covered by one that matches it as a text.
func onlyVariables(entries []string, allowed string) bool {
	return !slices.ContainsFunc(entries, func(entry string) bool {
		return !slices.ContainsFunc(strings.Fields(allowed), func(pattern string) bool { return sshd.Match(pattern, entry) })
	})
}

// ensureSSHServer makes sshd treat the users of sites as sshDropIn says. user is
// one of them. If anything is not as expected afterwards, the previous files come
// back. Open sessions go on, and so does the access of everybody else.
func (a *Agent) ensureSSHServer(ctx context.Context, user string) error {
	c, err := a.newChange(sshMarker, sshServerFiles()...)
	if err != nil {
		return err
	}
	if !c.pending() {
		// Somebody may have added a file since.
		own, err := a.siteConfig(ctx, user)
		if err == nil {
			err = a.checkSiteSettings(own)
		}
		if err != nil {
			return rpc.Conflict("the SSH server cannot be used for sites: " + err.Error())
		}
		// All of that is about files. The server that runs may not have read them.
		unread, err := a.sshLacksSites(ctx)
		if err != nil || !unread {
			return err
		}
		conf, err := a.checkSSHServer(ctx, true)
		if err != nil {
			return err
		}
		if err := a.reloadSSH(ctx, user, conf); err != nil {
			return rpc.Failed(fmt.Sprintf("the SSH server cannot be used for sites: %v", err), err)
		}
		return nil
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
		// Only the drop-in is for sshd itself. Whether it does what the drop-in says
		// counts in any case: another file can keep sites out of the sandbox.
		changed := c.changed(sshDropIn)
		if changed {
			if _, err := a.run.Run(ctx, sysrun.Cmd{Path: sshd.Program, Args: []string{"-t"}}); err != nil {
				return rpc.Failed("the SSH server rejected the configuration for sites: "+complaint(err), err)
			}
		}
		own, err := sshd.EffectiveFor(ctx, a.run, user, conf.Ports()[0])
		if err == nil {
			err = a.checkSiteSettings(own)
		}
		if err == nil && changed {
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
			if undone == nil {
				undone = a.awaitGreeting(ctx, conf)
			}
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
	read, err := a.sshRuns(conf)
	if err != nil {
		return conf, err
	}
	if path, err := a.unreadSSHFile(read, interrupted); err != nil {
		return conf, err
	} else if path != "" {
		return conf, rpc.Conflict(fmt.Sprintf("%s was changed, but the SSH server has not read it yet. Check that you can still log in with it: keep a session open, run \"systemctl reload ssh\" and log in with another one. Then try again", path))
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

// sshRead returns the file with the PID of sshd, which writes it anew whenever it
// has read its configuration and listens.
func (a *Agent) sshRead(conf sshd.Config) (fs.FileInfo, error) {
	info, err := os.Stat(a.at(conf.Setting("pidfile")))
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is no file", conf.Setting("pidfile"))
	}
	return info, err
}

// sshRuns refuses a server on which sshd does not run as its files say. read tells when it
// has read them.
func (a *Agent) sshRuns(conf sshd.Config) (read fs.FileInfo, err error) {
	processes, err := sshd.Processes(a.root)
	if err != nil {
		return nil, err
	}
	switch running := sshd.RunningPorts(processes); {
	case len(running) == 0:
		return nil, rpc.Conflict("no SSH server is running; run: systemctl enable --now ssh.service")
	case !slices.Equal(running, conf.Ports()):
		return nil, rpc.Conflict(fmt.Sprintf("the SSH server listens on port %s, but its configuration says port %s. Run \"sudo simple-panel setup\" on the server, which says what to do, and then try again",
			list(running), list(conf.Ports())))
	}
	if read, err = a.sshRead(conf); err != nil {
		return nil, rpc.Conflict(fmt.Sprintf("the SSH server has no file with its PID (%v), so nobody can tell which configuration it has read. Remove PidFile from its configuration, and restart it while you keep a session open", err))
	}
	return read, nil
}

// sshLacksSites reports whether the running sshd may lack the block for sites, although
// the file is right. It can have come back without a reload, for example from a backup.
// Without it sshd would read keys that a site has written itself, and start sessions
// without the sandbox. A file from a backup has its old time, but not its directory.
func (a *Agent) sshLacksSites(ctx context.Context) (bool, error) {
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		return false, rpc.Conflict("the configuration of the SSH server does not work, correct it first: " + err.Error())
	}
	read, err := a.sshRuns(conf)
	if err != nil {
		return false, err
	}
	for _, path := range []string{sshDropIn, sshd.DropInDir} {
		info, err := os.Stat(a.at(path))
		if err != nil {
			return false, err
		}
		if info.ModTime().After(read.ModTime()) {
			return true, nil
		}
	}
	return false, nil
}

// unreadSSHFile returns a file of the configuration that has changed since sshd
// has written read, or "". After a change that was interrupted, that of the
// directory may come from the panel itself.
func (a *Agent) unreadSSHFile(read fs.FileInfo, interrupted bool) (string, error) {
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
	paths = slices.Compact(paths)
	if !interrupted {
		paths = append(paths, sshd.DropInDir) // changes when a file is added or removed
	}
	for _, path := range paths {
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

// reloadSSH has the running sshd read its files, and makes sure that it has done so
// and lets a user of a site in with keys only.
func (a *Agent) reloadSSH(ctx context.Context, user string, conf sshd.Config) error {
	before, err := a.sshRead(conf)
	if err != nil {
		return err
	}
	if err := a.systemctl(ctx, "reload", sshService); err != nil {
		return err
	}
	// The previous state answers for a moment, and may look the same from outside.
	err = await(ctx, func() error {
		now, err := a.sshRead(conf)
		if err != nil || now.ModTime().Equal(before.ModTime()) && os.SameFile(now, before) {
			return errors.New("sshd has not read its files again")
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, at := range conf.Listen {
		at = sshd.Local(at)
		var methods []string
		// Every question makes sshd suspicious of the address, so one answer is enough.
		if err := await(ctx, func() (err error) {
			methods, err = sshd.Offered(ctx, a.run, user, at)
			return err
		}); err != nil {
			return err
		}
		if !slices.Equal(methods, []string{"publickey"}) {
			return fmt.Errorf("sshd still offers %s to users of sites at %s", strings.Join(methods, " and "), at)
		}
	}
	return nil
}

// awaitGreeting waits until sshd answers wherever it listens.
func (a *Agent) awaitGreeting(ctx context.Context, conf sshd.Config) error {
	for _, at := range conf.Listen {
		at = sshd.Local(at)
		err := await(ctx, func() error {
			greeting, err := a.greeting(ctx, at.String())
			if err != nil {
				return fmt.Errorf("sshd does not answer at %s: %w", at, err)
			}
			if !strings.HasPrefix(greeting, "SSH-") {
				return fmt.Errorf("something else than sshd answers at %s", at)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// await calls ok until it returns nil, and gives its last error up after sshWait.
func await(ctx context.Context, ok func() error) error {
	for deadline := time.Now().Add(sshWait); ; {
		err := ok()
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
// panel or not. It reports whether the server is ready.
func (a *Agent) prepareSSH(ctx context.Context, user string, p rpc.Progress) bool {
	if ok, err := a.exists(sshd.Program); err != nil || !ok {
		return false // nobody can log in
	}
	err := a.ensureSSHServer(ctx, user)
	if err != nil {
		slog.Error("the SSH server is not prepared for sites", "error", err)
		reason := "the log of the agent has the reason"
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			reason = reported.Message
		}
		p("Warning: the SSH access of sites is not set up as it should be: " + reason)
	}
	return err == nil
}

// repairSSH puts the owner and mode of the keys of a site and its shell right, and
// finishes the removal of a key. ready is what prepareSSH has returned: without the
// drop-in, the shell must not let anybody in. Sessions that do not end keep nobody
// from changing the site.
func (a *Agent) repairSSH(ctx context.Context, user string, uid int, ready bool, p rpc.Progress) error {
	if err := a.finishRevocation(ctx, user, uid); err != nil {
		slog.Error("the SSH sessions of a site did not end", "user", user, "error", err)
		p("Warning: sessions of a removed SSH key may still be open. Apply the SSH keys again to end them.")
	}
	keys, err := a.exists(sshKeysPath(user))
	if err != nil {
		return err
	}
	if !keys {
		return a.ensureShell(ctx, user, noShell)
	}
	if wrong, err := a.checkOwner(sshKeysPath(user), sshKeysMode, 0, uid); err != nil {
		return err
	} else if wrong != "" {
		if err := a.setOwner(sshKeysPath(user), sshKeysMode, 0, uid); err != nil {
			return err
		}
	}
	if !ready {
		// Without the drop-in, sshd takes keys that the site has written itself, and starts
		// no sandbox. If only another check has failed, the access stays as it is.
		for _, f := range sshServerFiles() {
			if wrong, err := a.check(f); err != nil {
				return err
			} else if wrong != "" {
				p("Warning: nobody can log in to this site over SSH until that is solved")
				return a.ensureShell(ctx, user, noShell)
			}
		}
		return nil
	}
	return a.ensureShell(ctx, user, sshShell)
}

// UpdateSSH gives sites that an earlier version of the panel has created what
// SSH needs in this one, and finishes what was interrupted. The agent calls it when
// it starts.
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
	var failed error
	for name, acct := range accts.Users {
		failed = errors.Join(failed,
			a.finishRevocation(ctx, name, acct.UID),
			a.ensureSSHLimits(ctx, acct.UID))
		user = name
	}
	a.prepareSSH(ctx, user, func(string) {})
	return failed
}

func userSlice(uid int) string { return "user-" + strconv.Itoa(uid) + ".slice" }
func sshLimitsPath(uid int) string {
	return filepath.Join(unitDir, userSlice(uid)+".d", "simple-panel.conf")
}
func userManagerUnit(uid int) string { return "user@" + strconv.Itoa(uid) + ".service" }

// Names of markers, see Agent.once. No domain is called that, because they have no
// dot.
func sshLimitsMarker(uid int) string       { return "user-" + strconv.Itoa(uid) }
func sshSessionsMarker(user string) string { return "ssh-sessions-" + user }

func sshLimits(uid int) file {
	return file{path: sshLimitsPath(uid), data: render("user.slice", nil), mode: 0o644}
}

// ensureSSHLimits limits all sessions of a site user together. It also keeps
// systemd from starting a service manager for the user, which would run what is in
// ~/.config/systemd/user of the site, outside of any sandbox.
func (a *Agent) ensureSSHLimits(ctx context.Context, uid int) error {
	limits := sshLimits(uid)
	wrong, err := a.check(limits)
	if err != nil {
		return err
	}
	return a.once(sshLimitsMarker(uid), wrong != "" || !a.masked(userManagerUnit(uid)), func() error {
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
	})
}

func (a *Agent) removeSSHLimits(ctx context.Context, uid int) error {
	if err := a.remove(filepath.Join(unitDir, userManagerUnit(uid))); err != nil {
		return err
	}
	if err := os.RemoveAll(a.at(filepath.Dir(sshLimitsPath(uid)))); err != nil {
		return err
	}
	if err := a.remove(markerPath(sshLimitsMarker(uid))); err != nil {
		return err
	}
	return a.systemctl(ctx, "daemon-reload")
}

// endSSHSessions ends all SSH sessions of a user, with everything in them, after the
// keys have changed. A login that sshd has accepted just before is not in the slice
// of the user yet, so its process ends as well. Connections that began later cannot
// use a removed key. They must not count, because anybody can keep opening some that
// only name the user.
func (a *Agent) endSSHSessions(ctx context.Context, user string, uid int) error {
	changed, err := a.uptime()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sshEndLimit)
	defer cancel()
	for {
		pids, err := a.sshLogins(user, uid, changed)
		if err != nil {
			return err
		}
		if len(pids) > 0 {
			// It fails if one of them has ended by itself. What counts is who is left.
			a.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/kill", Args: append([]string{"-KILL", "--"}, pids...)})
		}
		// In every round: one of them may have got into the slice meanwhile.
		if err := a.systemctl(ctx, "stop", userSlice(uid)); err != nil || len(pids) == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("logins of %s do not end: %w", user, ctx.Err())
		case <-time.After(sshDelay):
		}
	}
}

// uptime returns the time since the start of the system in hundredths of a second,
// which is also how /proc tells when a process has begun.
func (a *Agent) uptime() (int64, error) {
	data, err := os.ReadFile(a.at("/proc/uptime"))
	if err != nil {
		return 0, err
	}
	seconds, _, _ := strings.Cut(string(data), " ")
	ticks, err := strconv.ParseInt(strings.Replace(seconds, ".", "", 1), 10, 64) // it has two decimals
	if err != nil {
		return 0, fmt.Errorf("/proc/uptime: %w", err)
	}
	return ticks, nil
}

// sshLogins returns the processes of sshd that began until then for somebody who has
// named this user, with or without a key, and that are not in the slice of the user.
func (a *Agent) sshLogins(user string, uid int, until int64) ([]string, error) {
	pids, err := a.findProcesses(func(status map[string][]string) bool {
		return len(status["Uid"]) > 0 && status["Uid"][0] == "0"
	})
	return slices.DeleteFunc(pids, func(pid string) bool {
		dir := a.at(filepath.Join("/proc", pid))
		title, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		program, _ := os.Readlink(filepath.Join(dir, "exe"))
		group, _ := os.ReadFile(filepath.Join(dir, "cgroup"))
		return strings.TrimRight(string(title), "\x00") != "sshd-session: "+user+" [priv]" ||
			strings.TrimSuffix(program, " (deleted)") != sshd.SessionProgram ||
			strings.Contains(string(group), "/"+userSlice(uid)+"/") ||
			startOf(filepath.Join(dir, "stat")) > until
	}), err
}

// startOf returns when a process has begun, see uptime, given its file stat. It is 0
// if that cannot be read, because the process has ended.
func startOf(stat string) int64 {
	data, _ := os.ReadFile(stat)
	// The second field is the name in parentheses, which can have any character.
	fields := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
	if len(fields) < 20 {
		return 0
	}
	start, _ := strconv.ParseInt(fields[19], 10, 64) // the 22nd of all
	return start
}

// revokeSSHKeys takes the keys of a site that are not in keep out of the file of
// sshd and ends the sessions. If that does not get to its end, finishRevocation does
// the rest.
func (a *Agent) revokeSSHKeys(ctx context.Context, user string, uid int, keep []api.SSHKey, p rpc.Progress) error {
	present, err := a.presentSSHKeys(user)
	if err != nil {
		return err
	}
	var kept []api.SSHKey
	for _, key := range present {
		if i := slices.IndexFunc(keep, func(k api.SSHKey) bool { return k.Key.Bare() == key }); i >= 0 {
			kept = append(kept, keep[i])
		}
	}
	if len(kept) < len(present) {
		p("Ending the SSH sessions of the site, because a key is removed")
		if err := a.mark(sshSessionsMarker(user), markApply); err != nil {
			return err
		}
		if len(kept) == 0 {
			err = a.remove(sshKeysPath(user))
		} else {
			err = a.writeFile(sshKeysFile(user, uid, kept))
		}
		if err != nil {
			return err
		}
	}
	return a.finishRevocation(ctx, user, uid)
}

// finishRevocation ends the sessions of a site if a key was removed and nobody knows
// whether they have ended.
func (a *Agent) finishRevocation(ctx context.Context, user string, uid int) error {
	return a.once(sshSessionsMarker(user), false, func() error { return a.endSSHSessions(ctx, user, uid) })
}

// removeSSH ends the SSH access of a site that is being deleted. Sessions that do not
// end are no reason to stop: all processes of the user are killed next.
func (a *Agent) removeSSH(ctx context.Context, user string, uid int) error {
	if err := a.remove(sshKeysPath(user)); err != nil {
		return err
	}
	if err := a.endSSHSessions(ctx, user, uid); err != nil {
		slog.Warn("the SSH sessions of a site did not end", "user", user, "error", err)
	}
	return a.remove(markerPath(sshSessionsMarker(user)))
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
	return file{path: sshKeysPath(user), data: b.Bytes(), mode: sshKeysMode, gid: gid}
}

// presentSSHKeys returns the keys that the server accepts for a site. A line that
// the panel has not written, such as one with options, is a key without a value.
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
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _ := ident.ParseSSHKey(line)
		keys = append(keys, key.Bare())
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

// closeSSH takes the SSH access of a site away, whatever state sshd is in, and as
// much of it as possible if something fails.
func (a *Agent) closeSSH(ctx context.Context, user string, uid int) error {
	marker := sshSessionsMarker(user)
	err := errors.Join(a.mark(marker, markApply), a.remove(sshKeysPath(user)), a.endSSHSessions(ctx, user, uid))
	if err == nil {
		err = a.remove(markerPath(marker))
	}
	return errors.Join(err, a.ensureShell(ctx, user, noShell))
}

// openSSH lets in exactly these keys.
func (a *Agent) openSSH(ctx context.Context, user string, uid int, keys []api.SSHKey, p rpc.Progress) error {
	// First, because everything after this can refuse to go on.
	if err := a.revokeSSHKeys(ctx, user, uid, keys, p); err != nil {
		return err
	}
	for _, missing := range []func() (string, error){a.missingSandbox, a.keyDirProblem} {
		if problem, err := missing(); err != nil {
			return err
		} else if problem != "" {
			return rpc.Conflict(problem)
		}
	}
	if err := a.ensureSSHLimits(ctx, uid); err != nil {
		return err
	}
	if err := a.ensureSSHServer(ctx, user); err != nil {
		return err
	}
	if ok, err := a.exists(sshKeyDir); err != nil {
		return err
	} else if !ok {
		if err := a.ensureDir(sshKeyDir, 0o711, 0, 0); err != nil {
			return err
		}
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
	conf, err := a.siteConfig(ctx, user)
	if err != nil {
		return err
	}
	if problem := a.sshAccess(conf); problem != "" {
		p("Warning: " + problem)
	}
	return nil
}

// keyDirProblem says why sshd cannot use an existing directory for the keys, or
// returns "". The panel does not change it: the administrator may have keys of his
// own in it.
func (a *Agent) keyDirProblem() (string, error) {
	info, err := os.Lstat(a.at(sshKeyDir))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	wrong, err := a.checkOwner(sshKeyDir, info.Mode(), 0, 0)
	switch {
	case err != nil:
		return "", err
	case wrong != "" || !info.IsDir() || info.Mode().Perm()&0o022 != 0:
		return sshKeyDir + " must be a directory of root that nobody else can write to", nil
	case info.Mode().Perm()&0o001 == 0:
		return fmt.Sprintf("the users of sites cannot enter %s, and sshd reads their keys as them. Run: chmod o+x %s", sshKeyDir, sshKeyDir), nil
	}
	return "", nil
}

// missingSandbox says what is missing for sessions, or returns "".
func (a *Agent) missingSandbox() (string, error) {
	ok, err := a.exists(bubblewrap)
	if err != nil || ok {
		return "", err
	}
	return "bubblewrap, which keeps SSH sessions of sites apart, is not installed. Run: apt-get install bubblewrap", nil
}

// sshAccess says how the server limits who can log in as the user of a site, with
// the line to change, or returns "". conf is what siteConfig returns.
func (a *Agent) sshAccess(conf sshd.Config) string {
	// The group of a site user has the same name.
	limit, err := sshd.Admits(a.root, conf, conf.User, []string{conf.User}, siteUsers, siteUsers)
	if err != nil {
		return err.Error()
	}
	return limit
}

// sshKeysStatus implements api.OpSSHKeysStatus.
func (a *Agent) sshKeysStatus(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.SSHKeysStatus, error) {
	status := api.SSHKeysStatus{}
	spec, uid, err := a.createdSite(ref.Domain)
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
	status.Problem, status.Repairable, err = a.sshProblem(ctx, spec.User.String(), uid)
	return status, err
}

// sshProblem says why nobody can log in to a site that has keys, or from where
// only. It returns "" if all is well. mends says whether applying the keys again puts it
// right.
func (a *Agent) sshProblem(ctx context.Context, user string, uid int) (problem string, mends bool, err error) {
	for _, missing := range []func() (string, error){a.missingSandbox, a.keyDirProblem} {
		if problem, err := missing(); err != nil || problem != "" {
			return problem, false, err
		}
	}
	const remedy = ". Apply the keys again."
	for _, f := range sshServerFiles() {
		if wrong, err := a.check(f); err != nil {
			return "", false, err
		} else if wrong != "" {
			return wrong + remedy, true, nil
		}
	}
	if wrong, err := a.checkOwner(sshKeysPath(user), sshKeysMode, 0, uid); err != nil {
		return "", false, err
	} else if wrong != "" {
		return wrong + remedy, true, nil
	}
	if wrong, err := a.wrongShell(user, sshShell); err != nil {
		return "", false, err
	} else if wrong != "" {
		return wrong + remedy, true, nil
	}
	conf, err := a.siteConfig(ctx, user)
	if err != nil {
		return "", false, rpc.Failed("cannot read the configuration of the SSH server", err)
	}
	if err := a.checkSiteSettings(conf); err != nil {
		return err.Error(), false, nil
	}
	unread, err := a.sshLacksSites(ctx)
	var reported *rpc.Error
	switch {
	case errors.As(err, &reported):
		return reported.Message, false, nil
	case err != nil:
		return "", false, err
	case unread:
		return "the SSH server may not have read its configuration for sites" + remedy, true, nil
	}
	return a.sshAccess(conf), false, nil
}

// wrongShell says that a user has another shell, or returns "".
func (a *Agent) wrongShell(user, want string) (string, error) {
	now, err := a.shellOf(user)
	if err != nil || now == want {
		return "", err
	}
	return fmt.Sprintf("the shell of %s is %s and not %s", user, now, want), nil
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
		if err := add(a.checkOwner(sshKeysPath(user), sshKeysMode, 0, uid)); err != nil {
			return err
		}
		for _, f := range sshServerFiles() {
			if err := add(a.check(f)); err != nil {
				return err
			}
		}
	}
	return add(a.wrongShell(user, shell))
}
