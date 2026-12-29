package agent

// The user of a site can log in with the keys in sshKeyDir, which belongs to
// root, and with nothing else: sshDropIn sees to that for all users of sites, also
// for those without a key. It makes sshd start sshSession for every session, a
// script that puts it into a sandbox like the ones of PHP and of the cron jobs.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	_ "embed" // for the constant files
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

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
// last: only sshDropIn is for sshd, and something of the owner can keep that from being written for long. So the others have to work
// with that of the version before as well.
func sshServerFiles() []file {
	filter, err := callFilter(runtime.GOARCH)
	if err != nil {
		panic(err) // the package is only built for machines that it knows
	}
	return []file{
		{path: sshFilter, data: filter, mode: 0o644},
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
	options, err := sshd.Options(a.at("/"))
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(options, sshd.Overrides); i >= 0 { // conf is without them
		return fmt.Errorf("/etc/default/ssh starts sshd with the options %s, which come before the rules for sites in %s. Move them to a file in %s, and run \"sudo simple-panel setup\", which looks at the port and the firewall. If it has nothing against it, keep that session open, run \"sudo systemctl restart ssh\", and try in a second terminal whether you can still log in", options[i], sshDropIn, sshd.DropInDir)
	}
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
// one of them. If anything is not as expected afterwards, the previous drop-in comes
// back. Open sessions go on, and so does the access of everybody else.
//
// The caller has changeLock.
func (a *Agent) ensureSSHServer(ctx context.Context, user string) error {
	begun, err := a.prepareSSHServer(ctx, user)
	a.sshPending = err != nil && !begun
	return err
}

// prepareSSHServer is ensureSSHServer. begun says that a failure is one of sshd with the drop-in, which is not to be tried again
// by itself: each attempt has sshd reloaded, also the way back. That is so too if a line of the owner is against a drop-in that
// has to be written, because only a test with it shows that: once he has removed the line, he has to apply the keys again.
func (a *Agent) prepareSSHServer(ctx context.Context, user string) (begun bool, err error) {
	files := sshServerFiles()
	// sshd does not read these: a session starts them. So nothing that is wrong with sshd keeps an update from writing them, or
	// sites would stay without a shell because of them after that was put right.
	if err := a.ensureDir(filepath.Dir(sshSession), 0o755, 0, 0); err != nil {
		return false, err
	}
	for _, f := range files[:len(files)-1] {
		if due, err := a.mustWrite(ctx, &f); err != nil {
			return false, err
		} else if due {
			if err := a.writeFile(f); err != nil {
				return false, err
			}
		}
	}
	c, err := a.newChange(ctx, sshMarker, files[len(files)-1])
	if err != nil {
		return false, err
	}
	own, broken := a.siteConfig(ctx, user)
	unread := a.sshUnread(own, broken) != ""
	if !unread && a.dropInJustBefore(own) {
		// Whatever keeps it from being reloaded now, from here on it counts as one of which nobody has seen that it knows the
		// rules, see sshRecalled.
		unread = true
		if read, err := a.sshRuns(own); err != nil {
			return false, err
		} else if err := a.recordSSH(own, read, false); err != nil {
			return false, err
		}
	}
	if !c.pending() {
		// Somebody may have added a file since.
		err := broken
		if err == nil {
			err = a.checkSiteSettings(own)
		}
		if err != nil {
			return false, rpc.Conflict("the SSH server cannot be used for sites: " + err.Error())
		}
		if !unread {
			read, err := a.sshRuns(own)
			if err != nil {
				return false, err
			}
			return false, a.rememberSSH(own, read)
		}
	}
	conf, err := a.checkSSHServer(ctx, c.interrupted || a.dropInUnread(own))
	if err != nil {
		return false, err
	}
	var undone error // what went wrong with putting the files back
	// All of what the checks say is about files. The server that runs may not have read them.
	reload := c.changed(sshDropIn) || unread
	err = c.commit(func() error {
		// Only the drop-in is for sshd itself. Whether it does what the drop-in says
		// counts in any case: another file can keep sites out of the sandbox.
		if reload {
			if _, err := a.run.Run(ctx, sysrun.Cmd{Path: sshd.Program, Args: []string{"-t"}}); err != nil {
				return rpc.Failed("the SSH server rejected the configuration for sites: "+complaint(err), err)
			}
		}
		own, err := sshd.EffectiveFor(ctx, a.run, user, conf.Ports()[0])
		if err == nil {
			err = a.checkSiteSettings(own)
		}
		if err == nil && reload {
			err = a.reloadSSH(ctx, user, conf)
		}
		if err != nil {
			return rpc.Failed(fmt.Sprintf("the SSH server cannot be used for sites: %v. It works as before", err), err)
		}
		return nil
	}, func() error {
		read, err := a.sshRuns(conf)
		if err != nil {
			return err
		}
		return a.rememberSSH(conf, read)
	}, func(ctx context.Context, restore func() error) error {
		undone = restore()
		if reload {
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
		return true, rpc.Failed("the SSH server could not be put back as it was. Keep open sessions open and look at \"systemctl status ssh\" on the server", err)
	}
	return true, err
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
		// sshRuns takes the ports of all SSH servers together, and one of the owner may have the one that is new.
		if other, err := sshd.OtherPort(ctx, a.run, a.at("/"), conf.Ports()); err != nil || other {
			return conf, rpc.Conflict(fmt.Sprintf("%s was changed, but the SSH server has not read it yet, and it may listen at another port then, which the firewall may close. Run \"sudo simple-panel setup\" on the server, which looks at that and says what to do next. Keep a session open until you have logged in with another one. Then try again", path))
		}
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

// seenSSH is the sshd that the agent has last found to know the rules for sites. As long as
// it runs and has not read its files again, it goes on to know them, whatever is done to the
// files. Without this, sites would lose their access whenever the administrator changes a
// file and has not reloaded sshd yet.
type seenSSH struct {
	File  string    // with its PID
	Inode uint64    // of that file
	Read  time.Time // when it wrote that file
	Ports []int
	// Settled: the drop-in did not come while this sshd was starting, or it was reloaded since. Without it, this is an sshd that
	// was to be reloaded for that and maybe was not, or the record of an earlier version, which has never asked: see
	// sshRecalled.
	Settled bool `json:",omitempty"`
}

const seenSSHPath = stateDir + "/sshd.json"

func inodeOf(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino)
	}
	return 0
}

// rememberSSH records the running sshd, which knows the rules for sites: it was reloaded after the drop-in was there, or
// neither sshUnread nor dropInJustBefore has anything against it. read is what sshRuns has returned.
func (a *Agent) rememberSSH(conf sshd.Config, read fs.FileInfo) error {
	return a.recordSSH(conf, read, true)
}

func (a *Agent) recordSSH(conf sshd.Config, read fs.FileInfo, settled bool) error {
	data, err := json.Marshal(seenSSH{File: conf.Setting("pidfile"), Inode: inodeOf(read), Read: read.ModTime(), Ports: conf.Ports(), Settled: settled})
	if err != nil {
		return err
	}
	f := file{path: seenSSHPath, data: append(data, '\n'), mode: 0o600}
	if wrong, err := a.check(f); err != nil || wrong == "" {
		return err
	}
	return a.writeFile(f)
}

// sshSeen returns the record of rememberSSH, if the sshd that listens at these ports is the one that it is about.
func (a *Agent) sshSeen(ports []int) (seen seenSSH, ok bool) {
	data, err := os.ReadFile(a.at(seenSSHPath))
	if err != nil || json.Unmarshal(data, &seen) != nil || seen.File == "" {
		return seen, false
	}
	now, err := os.Stat(a.at(seen.File))
	return seen, err == nil && inodeOf(now) == seen.Inode && now.ModTime().Equal(seen.Read) && slices.Equal(ports, seen.Ports)
}

// sshRecalled says why the record about the running sshd does not prove that it knows the rules for sites, or returns "". One
// that is not settled can be about an sshd that was starting while the drop-in came back. It only counts if the drop-in was
// there long before. Otherwise nobody has seen that this sshd knows the rules, and sites have no shell until it was reloaded,
// which the agent tries when it starts and with each change of a site.
func (a *Agent) sshRecalled(seen seenSSH) string {
	if seen.Settled {
		return ""
	}
	changed, err := a.changed(a.at(sshDropIn))
	if err != nil {
		return err.Error()
	}
	if seen.Read.Sub(changed) < sshReads {
		return notRead
	}
	return ""
}

const notRead = "the SSH server may not have read its configuration for sites"

// sshUnread says why it is not certain that the running sshd knows the rules for sites, or
// returns "". conf is what its files say, unless they are broken. Without the rules, sshd
// takes keys that a site has written itself, and starts sessions without the sandbox. The
// drop-in can have been gone for a while, or another file can have been in its way.
//
// If no sshd runs, this is for the next one, which reads the files when it starts.
func (a *Agent) sshUnread(conf sshd.Config, broken error) string {
	processes, err := sshd.Processes(a.root)
	if err != nil {
		return err.Error()
	}
	running := sshd.RunningPorts(processes)
	if len(running) > 0 {
		if seen, ok := a.sshSeen(running); ok {
			return a.sshRecalled(seen)
		}
	}
	if broken != nil {
		return "the configuration of the SSH server does not work: " + broken.Error()
	}
	if len(running) == 0 {
		return ""
	}
	read, err := a.sshRuns(conf)
	if err != nil {
		return err.Error()
	}
	files, err := a.sshFiles()
	if err != nil {
		return err.Error()
	}
	for _, path := range append(files, sshDropIn, sshd.DropInDir) { // which changes when a file is added or removed
		if changed, err := a.changed(a.at(path)); err != nil {
			return err.Error()
		} else if changed.After(read.ModTime()) {
			return notRead
		}
	}
	return ""
}

// dropInUnread reports whether the drop-in has come back or changed since sshd has read its
// files. The change of its directory is then no sign of somebody else.
func (a *Agent) dropInUnread(conf sshd.Config) bool {
	changed, err := a.changed(a.at(sshDropIn))
	if err != nil {
		return false
	}
	read, err := a.sshRead(conf)
	return err == nil && changed.After(read.ModTime())
}

// sshReads is more than sshd needs from reading its files until it writes the one with its PID.
const sshReads = 10 * time.Second

// dropInJustBefore reports whether sshd may have read its files before the drop-in came, although it wrote the one with its PID
// afterwards, or within the same tick of the clock for files. That is no reason to keep sites out, because all is well after
// nearly every start of sshd that looks like this. But whoever may reload it does so once, and rememberSSH ends the question. If that
// fails, sites are kept out from then on, because it was asked and has no answer.
// The reload also activates another file that its owner has changed in the same moments, as the next start of sshd would.
func (a *Agent) dropInJustBefore(conf sshd.Config) bool {
	processes, err := sshd.Processes(a.root)
	if err != nil {
		return false // sshUnread has said so
	}
	if _, ok := a.sshSeen(sshd.RunningPorts(processes)); ok { // it has looked at the record as well
		return false
	}
	changed, err := a.changed(a.at(sshDropIn))
	if err != nil {
		return false
	}
	read, err := a.sshRead(conf)
	return err == nil && !changed.After(read.ModTime()) && read.ModTime().Sub(changed) < sshReads
}

// sshDoubt says why a session of a site could get around the sandbox, now or once sshd
// starts again, or returns "". Only without a doubt may a site have a shell and an account that
// is open, see shutOut.
func (a *Agent) sshDoubt(ctx context.Context, user string) string {
	doubt, _ := a.sshDoubtAndRemedy(ctx, user)
	return doubt
}

// sshDoubtAndRemedy is sshDoubt. mends says that ensureSSHServer ends the doubt as far as anybody can tell, so that nothing is
// for the owner to do first. What is for him comes before what is not.
func (a *Agent) sshDoubtAndRemedy(ctx context.Context, user string) (doubt string, mends bool) {
	files := sshServerFiles()
	var scripts, dropIn string
	for _, f := range files {
		wrong, err := a.check(f)
		if err != nil {
			return err.Error(), false
		}
		if f.path == sshDropIn {
			dropIn = wrong
		} else if scripts == "" {
			scripts = wrong
		}
	}
	if ok, err := a.exists(sshd.Program); err == nil && !ok { // it would read the drop-in when it is installed
		return cmp.Or(dropIn, scripts), false
	}
	conf, broken := a.siteConfig(ctx, user)
	if dropIn != "" {
		return a.whyNotReloaded(ctx, conf, dropIn)
	}
	if broken == nil {
		if err := a.checkSiteSettings(conf); err != nil {
			return err.Error(), false
		}
	}
	if unread := a.sshUnread(conf, broken); unread == notRead {
		return a.whyNotReloaded(ctx, conf, unread)
	} else if unread != "" {
		return unread, false
	}
	return scripts, scripts != ""
}

// whyNotReloaded adds to a doubt that a reload of sshd would end what keeps the agent from that, and so what the owner has to do:
// mostly a file that he has changed. possible says that nothing does.
func (a *Agent) whyNotReloaded(ctx context.Context, conf sshd.Config, unread string) (why string, possible bool) {
	_, err := a.checkSSHServer(ctx, a.dropInUnread(conf))
	if err == nil {
		return unread, true
	}
	if reported, ok := errors.AsType[*rpc.Error](err); ok && !strings.Contains(reported.Message, unread) {
		unread += ": " + reported.Message
	}
	return unread, false
}

// sshFiles returns the files of the configuration of sshd, without the drop-in.
func (a *Agent) sshFiles() ([]string, error) {
	lines, err := sshd.Lines(a.root)
	if err != nil {
		return nil, err
	}
	paths := []string{"/etc/ssh/sshd_config"}
	for _, line := range lines {
		paths = append(paths, line.File)
	}
	files, err := filepath.Glob(a.at(sshd.DropInDir + "/*.conf"))
	if err != nil {
		return nil, err
	}
	for _, path := range files { // also those without a line
		paths = append(paths, strings.TrimPrefix(path, a.root))
	}
	slices.Sort(paths)
	return slices.DeleteFunc(slices.Compact(paths), func(path string) bool { return path == sshDropIn }), nil
}

// unreadSSHFile returns a file of the configuration that has changed since sshd
// has written read, or "". After a change that was interrupted, that of the
// directory may come from the panel itself.
func (a *Agent) unreadSSHFile(read fs.FileInfo, interrupted bool) (string, error) {
	paths, err := a.sshFiles()
	if err != nil {
		return "", err
	}
	if !interrupted {
		paths = append(paths, sshd.DropInDir) // changes when a file is added or removed
	}
	for _, path := range paths {
		// Not the time of its content, which a file keeps that somebody has moved or copied there.
		if changed, err := a.changed(a.at(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		} else if err == nil && changed.After(read.ModTime()) {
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
		own, err := sshd.EffectiveHere(ctx, a.run, user, at.Addr().String(), at)
		if err != nil {
			return err
		}
		if own.Refuses() {
			continue // it says nothing to this server, and has read its files, see above
		}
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
// panel or not. Whether that has worked decides about the shell, see repairSSH.
func (a *Agent) prepareSSH(ctx context.Context, user string, p rpc.Progress) {
	if ok, err := a.exists(sshd.Program); err != nil || !ok {
		return // nobody can log in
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
}

// repairSSH puts the owner and mode of the keys of a site and its shell right, and
// finishes the removal of a key. Whoever has a key only gets a shell without a doubt about
// the sandbox, see sshDoubt. Sessions that do not end keep nobody from changing the site.
//
// What cannot be found out keeps nobody from closing the site, only from opening it.
func (a *Agent) repairSSH(ctx context.Context, user string, uid int, p rpc.Progress) error {
	loose, unknown := a.unsandboxed(uid)
	if loose {
		p("Ending the SSH sessions of the site, because one of them is not in the sandbox")
		unknown = a.mark(sshSessionsMarker(user), markApply)
	}
	a.endRevoked(ctx, user, uid, p)
	keys, err := a.exists(sshKeysPath(user))
	if err == nil && keys {
		var wrong string
		if wrong, err = a.checkOwner(sshKeysPath(user), sshKeysMode, 0, uid); err == nil && wrong != "" {
			err = a.setOwner(sshKeysPath(user), sshKeysMode, 0, uid)
		}
	}
	unknown = errors.Join(unknown, err)
	// Also for a site without keys of the panel: it can have some of its own.
	if doubt := a.sshDoubt(ctx, user); doubt != "" {
		if keys || err != nil {
			p("Warning: " + withoutShell(doubt))
		}
		return errors.Join(unknown, a.shutOut(ctx, user, uid, func() { a.endRevoked(ctx, user, uid, p) }))
	}
	if unknown != nil {
		return unknown
	}
	shell := noShell
	if keys {
		shell = sshShell
	}
	return a.letIn(ctx, user, shell)
}

// letIn undoes shutOut once there is no doubt any more.
func (a *Agent) letIn(ctx context.Context, user, shell string) error {
	if err := a.ensureShell(ctx, user, shell); err != nil {
		return err
	}
	return a.openAccount(ctx, user)
}

func withoutShell(doubt string) string {
	return doubt + ". Until that is solved, nobody can log in to this site over SSH"
}

// endRevoked is finishRevocation for a change that goes on without it.
func (a *Agent) endRevoked(ctx context.Context, user string, uid int, p rpc.Progress) {
	if kind, err := a.unfinished(sshSessionsMarker(user)); err == nil && kind != "" {
		a.sayWhoElseEnds(user, uid, p)
	}
	if err := a.finishRevocation(ctx, user, uid); err != nil {
		slog.Error("the SSH sessions of a site did not end", "user", user, "error", err)
		p("Warning: sessions that should have ended may still be open, for example those of a removed SSH key. Apply the SSH keys again to end them.")
	}
}

// sayWhoElseEnds names the accounts that share the number of a site: for the system, their sessions are those of the site.
func (a *Agent) sayWhoElseEnds(user string, uid int, p rpc.Progress) {
	if others, own, err := a.othersWith(user, uid); err == nil && own && len(others) > 0 {
		p("Another account has the same number as the site (" + strings.Join(others, ", ") + "), so its SSH sessions end as well")
	}
}

// startingSession is how long, in hundredths of a second, a new session may need until it is
// in the sandbox.
const startingSession = 500

// unsandboxed reports whether an SSH session of a site is outside of the sandbox. An sshd
// that did not know the rules for sites has started it, even if the present one knows them.
func (a *Agent) unsandboxed(uid int) (bool, error) {
	host, err := os.Readlink(a.at("/proc/1/ns/mnt"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // no Linux
	}
	if err != nil {
		return false, err
	}
	now, err := a.uptime()
	if err != nil {
		return false, err
	}
	pids, err := a.sshProcesses(uid)
	if err != nil {
		return false, err
	}
	for _, pid := range pids {
		if startOf(a.at(filepath.Join("/proc", pid, "stat"))) > now-startingSession {
			continue
		}
		namespace, err := a.linkOfProcess(pid, "ns/mnt")
		if err != nil {
			return false, err
		}
		if namespace != host { // or it has ended
			continue
		}
		program, err := a.linkOfProcess(pid, "exe")
		if err != nil {
			return false, err
		}
		switch strings.TrimSuffix(program, " (deleted)") {
		case bubblewrap: // which waits outside for the end of the session
			continue
		case sshd.SessionProgram: // which serves files itself if it is told to
			title, err := a.ofProcess(pid, "cmdline")
			if err != nil {
				return false, err
			}
			if !strings.Contains(title, "internal-sftp") {
				continue
			}
		}
		return true, nil
	}
	return false, nil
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
		failed = errors.Join(failed, a.ensureSSHLimits(ctx, acct.UID))
		user = name
	}
	a.prepareSSH(ctx, user, func(string) {})
	return errors.Join(failed, a.repairAllSSH(ctx, accts))
}

// repairAllSSH does repairSSH for every site. The caller has changeLock.
func (a *Agent) repairAllSSH(ctx context.Context, accts accounts) error {
	var failed error
	for name, acct := range accts.Users {
		kind, unknown := a.unfinished(acct.Domain.String())
		if kind == markDelete {
			continue // its user may be gone
		}
		now, err := a.shellOf(name)
		if err == nil && now == "" {
			continue // it was not completely created
		}
		if unknown = errors.Join(unknown, err); unknown != nil {
			failed = errors.Join(failed, unknown)
			if a.sshDoubt(ctx, name) != "" {
				failed = errors.Join(failed, a.shutOut(ctx, name, acct.UID, func() { a.endRevoked(ctx, name, acct.UID, func(string) {}) }))
			}
			continue
		}
		var said []string
		failed = errors.Join(failed, a.repairSSH(ctx, name, acct.UID, func(m string) { said = append(said, m) }))
		// Once, and not every time.
		if text := strings.Join(said, "\n"); text != a.saidSSH[name] {
			a.saidSSH[name] = text
			for _, m := range said {
				slog.Warn(m, "site", acct.Domain.String())
			}
		}
	}
	return failed
}

// checkSSHEvery is how often the agent looks whether sshd still knows the rules for sites.
// Somebody can start it again without them at any time.
const checkSSHEvery = 5 * time.Minute

// WatchSSH keeps everybody out of the sites while it is not certain that their SSH sessions are
// in the sandbox, and lets them in again afterwards, until ctx ends. It changes nothing about
// sshd, but for what finishSSH does.
func (a *Agent) WatchSSH(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(checkSSHEvery):
			a.watchSSH(ctx)
		}
	}
}

func (a *Agent) watchSSH(ctx context.Context) {
	err := func() error {
		release, err := a.acquire(ctx, changeLock)
		if err != nil {
			return err
		}
		defer release()
		accts, err := a.loadAccounts()
		if err != nil {
			return err
		}
		// Whoever got in while sshd did not know the rules has to go before that is put right, and nobody could tell any more.
		err = a.repairAllSSH(ctx, accts)
		if a.finishSSH(ctx, accts) {
			err = a.repairAllSSH(ctx, accts)
		}
		return err
	}()
	if err != nil && ctx.Err() == nil {
		slog.Error("cannot look after the SSH access of sites", "error", err)
	}
}

// finishSSH does what ensureSSHServer was kept from by something that the owner had to do first, once that is done: nobody has to
// wait for the next change of a site. It begins nothing by itself, also if somebody has changed the files of the panel for sshd.
// As ever, checkSSHServer refuses if sshd would read anything that the owner has changed since it was started, so this activates
// nothing of his. It reports whether it has done anything. The caller has changeLock.
func (a *Agent) finishSSH(ctx context.Context, accts accounts) bool {
	if !a.sshPending || len(accts.Users) == 0 {
		return false
	}
	user := slices.Min(slices.Collect(maps.Keys(accts.Users)))
	if doubt, mends := a.sshDoubtAndRemedy(ctx, user); doubt != "" && !mends {
		return false // it still is in the way
	}
	said := ""
	if err := a.ensureSSHServer(ctx, user); err != nil && ctx.Err() == nil {
		// Once, and not every time: it can stay like this for good, for example if only systemd listens.
		if said = err.Error(); said != a.saidSSH[""] {
			slog.Error("the SSH server is not prepared for sites", "error", err)
		}
	}
	a.saidSSH[""] = said
	return true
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
	due, err := a.mustWrite(ctx, &limits)
	if err != nil {
		return err
	}
	return a.once(sshLimitsMarker(uid), due || !a.masked(userManagerUnit(uid)), func() error {
		if err := a.ensureDir(filepath.Dir(limits.path), 0o755, 0, 0); err != nil {
			return err
		}
		if due {
			if err := a.writeFile(limits); err != nil {
				return err
			}
		}
		if err := a.ensureLink(filepath.Join(unitDir, userManagerUnit(uid)), "/dev/null"); err != nil {
			return err
		}
		return a.reloadSlice(ctx, userSlice(uid)) // also for sessions that are open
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
	if gone, err := a.gone(user, uid); err != nil || gone {
		return err // these would be the sessions of somebody else
	}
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
			_, _ = a.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/kill", Args: append([]string{"-KILL", "--"}, pids...)})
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

// tick is the unit of uptime.
const tick = time.Second / 100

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

// sshCgroup is that of the service of sshd, or of one for a single connection.
var sshCgroup = regexp.MustCompile(`/sshd?(@[^/]*)?\.service(/|\n|$)`)

// sshProcesses returns the processes of a site that belong to a session over SSH: those in the slice of the user, and those that
// stay in the service of sshd, as all do without PAM. One only counts if it runs as the site for good. While sshd looks for a
// key, it takes the rights of the user for a moment, for everybody who names him.
func (a *Agent) sshProcesses(uid int) ([]string, error) {
	pids, err := a.findProcesses(func(status map[string][]string) bool {
		return len(status["Uid"]) > 0 && status["Uid"][0] == strconv.Itoa(uid)
	})
	if err != nil {
		return nil, err
	}
	var sessions []string
	for _, pid := range pids {
		group, err := a.ofProcess(pid, "cgroup")
		if err != nil {
			return nil, err
		}
		if strings.Contains(group, "/"+userSlice(uid)+"/") || sshCgroup.MatchString(group) {
			sessions = append(sessions, pid)
		}
	}
	return sessions, nil
}

// sshLogins returns the processes of sshd that began until then for somebody who has
// named this user, with or without a key, and that are not in the slice of the user. Without
// PAM, whole sessions are not: they stay in the service of sshd. Of those, it returns all processes whenever they began: one
// that is about to be ended can still start others, and no session that may go on is there, because without PAM nobody gets in.
func (a *Agent) sshLogins(user string, uid int, until int64) ([]string, error) {
	outside := func(pid string) (bool, error) {
		group, err := a.ofProcess(pid, "cgroup")
		return !strings.Contains(group, "/"+userSlice(uid)+"/"), err
	}
	var found []string
	roots, err := a.findProcesses(func(status map[string][]string) bool {
		return len(status["Uid"]) > 0 && status["Uid"][0] == "0"
	})
	if err != nil {
		return nil, err
	}
	for _, pid := range roots {
		title, err := a.ofProcess(pid, "cmdline")
		if err != nil {
			return nil, err
		}
		if strings.TrimRight(title, "\x00") != "sshd-session: "+user+" [priv]" || startOf(a.at(filepath.Join("/proc", pid, "stat"))) > until {
			continue
		}
		program, err := a.linkOfProcess(pid, "exe")
		if err != nil {
			return nil, err
		}
		if strings.TrimSuffix(program, " (deleted)") != sshd.SessionProgram {
			continue
		}
		if out, err := outside(pid); err != nil {
			return nil, err
		} else if out {
			found = append(found, pid)
		}
	}
	sessions, err := a.sshProcesses(uid)
	if err != nil {
		return nil, err
	}
	for _, pid := range sessions {
		if out, err := outside(pid); err != nil {
			return nil, err
		} else if out {
			found = append(found, pid)
		}
	}
	return found, nil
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

// revokeSSHKeys takes the keys of a site that remove names out of the file of sshd and ends
// the sessions, also if one is not there any more: somebody can have deleted its line, which ends nothing. If that does not
// get to its end, finishRevocation does the rest.
func (a *Agent) revokeSSHKeys(ctx context.Context, user string, uid int, remove []string, p rpc.Progress) error {
	present, err := a.presentSSHKeys(user)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(present), func(key presentKey) bool { return slices.Contains(remove, key.ID) })
	if len(remove) > 0 {
		p("Ending the SSH sessions of the site, because a key is removed")
		if err := a.mark(sshSessionsMarker(user), markApply); err != nil {
			return err
		}
		switch {
		case len(kept) == 0:
			err = a.remove(sshKeysPath(user))
		case len(kept) < len(present):
			err = a.writeFile(sshKeysFile(user, uid, nil, kept))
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
// user of the site. others are lines that stay as they are.
func sshKeysFile(user string, gid int, keys []api.SSHKey, others []presentKey) file {
	var b bytes.Buffer
	b.WriteString("# Managed by simple-panel; changes are overwritten.\n")
	for _, key := range keys {
		fmt.Fprintf(&b, "%s %s\n", key.Key.Bare(), key.Name)
	}
	for _, key := range others {
		b.WriteString(key.line + "\n")
	}
	return file{path: sshKeysPath(user), data: b.Bytes(), mode: sshKeysMode, gid: gid}
}

// presentKey is a line of the file of a site.
type presentKey struct {
	api.PresentKey
	line string
}

// presentSSHKeys returns the keys that the server accepts for a site. The panel has not
// written every line: root may have added one, with options for example.
func (a *Agent) presentSSHKeys(user string) ([]presentKey, error) {
	data, err := os.ReadFile(a.at(sshKeysPath(user)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []presentKey
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		present := presentKey{line: line}
		if key, err := ident.ParseSSHKey(line); err == nil {
			present.PresentKey = api.PresentKey{ID: key.Fingerprint(), Name: key.Comment()}
		} else if key, comment, options, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil {
			if slices.ContainsFunc(options, func(option string) bool { return strings.EqualFold(option, "cert-authority") }) {
				comment += " (an authority, which lets in every key that it has signed)"
			}
			present.PresentKey = api.PresentKey{ID: ssh.FingerprintSHA256(key), Name: strings.TrimSpace(comment + " (written by hand)")}
		} else {
			present.PresentKey = api.PresentKey{ID: fmt.Sprintf("line %.8x", sha256.Sum256([]byte(line))), Name: "a line that the panel cannot read"}
		}
		keys = append(keys, present)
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
	if req.Remove == nil {
		return struct{}{}, beforeRemove("SSH", "that key still lets people in")
	}
	defer a.begin(req.Site)()
	spec, uid, err := a.changingSite(ctx, req.Site)
	if err != nil {
		return struct{}{}, err
	}
	user := spec.User.String()
	p("Setting up SSH for " + req.Site.String())
	unknown, err := a.presentSSHKeys(user)
	if err != nil {
		return struct{}{}, err
	}
	// What the panel does not know must not go without a word.
	unknown = slices.DeleteFunc(unknown, func(key presentKey) bool {
		return slices.Contains(req.Remove, key.ID) || slices.ContainsFunc(req.Keys, func(known api.SSHKey) bool { return known.Key.Fingerprint() == key.ID })
	})
	if n := len(unknown); n > 0 {
		p(fmt.Sprintf("Keeping %d more that the server lets in and the panel does not know; the SSH tab of the site shows them", n))
	}
	if len(req.Keys)+len(unknown) == 0 {
		a.sayWhoElseEnds(user, uid, p)
		err = a.closeSSH(ctx, user, uid)
	} else {
		err = a.openSSH(ctx, user, uid, req.Keys, unknown, req.Remove, p)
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

// openSSH lets in exactly these keys and others, which are there already. Those in remove go.
func (a *Agent) openSSH(ctx context.Context, user string, uid int, keys []api.SSHKey, others []presentKey, remove []string, p rpc.Progress) error {
	// First, because everything after this can refuse to go on.
	if err := a.revokeSSHKeys(ctx, user, uid, remove, p); err != nil {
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
		if doubt := a.sshDoubt(ctx, user); doubt != "" {
			p("Warning: " + withoutShell(doubt))
			return errors.Join(err, a.shutOut(ctx, user, uid, func() { a.endRevoked(ctx, user, uid, p) }))
		}
		return err
	}
	if ok, err := a.exists(sshKeyDir); err != nil {
		return err
	} else if !ok {
		if err := a.ensureDir(sshKeyDir, 0o711, 0, 0); err != nil {
			return err
		}
	}
	wanted := sshKeysFile(user, uid, keys, others)
	if wrong, err := a.check(wanted); err != nil {
		return err
	} else if wrong != "" {
		if err := a.writeFile(wanted); err != nil {
			return err
		}
	}
	if err := a.letIn(ctx, user, sshShell); err != nil {
		return err
	}
	if problem, err := a.closedByOwner(user); err != nil {
		return err
	} else if problem != "" {
		p("Warning: " + problem)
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
	if conf.Refuses() {
		text := "the SSH server refuses the connections of users of sites"
		lines, _ := sshd.Lines(a.root) // without them, the reason lacks the place
		for _, line := range lines {
			if strings.EqualFold(line.Keyword, "RefuseConnection") && line.MayApply(conf.User, []string{conf.User}) {
				text += ", because " + line.Where()
			}
		}
		return text
	}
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
	if err != nil {
		return status, err
	}
	for _, key := range keys {
		status.Keys = append(status.Keys, key.PresentKey)
	}
	left, err := a.sshLeft(spec.User.String(), uid, len(keys) > 0)
	if err != nil {
		return status, err
	}
	if len(keys) == 0 {
		status.Problem, err = a.sshStillOpen(ctx, spec.User.String())
	} else {
		status.Problem, status.Repairable, err = a.sshProblem(ctx, spec.User.String(), uid)
	}
	if left != "" { // both count: nothing else says that somebody may be in right now
		if status.Repairable = true; status.Problem != "" {
			left += " " + capital(status.Problem)
		}
		status.Problem = left
	}
	status.Closed = err == nil && len(keys) == 0 && status.Problem == ""
	return status, err
}

// sshLeft says why somebody may be in a site whose key is gone, or returns "". To apply the keys again ends that.
func (a *Agent) sshLeft(user string, uid int, keys bool) (string, error) {
	if kind, err := a.unfinished(sshSessionsMarker(user)); err != nil {
		return "", err
	} else if kind != "" {
		return "SSH sessions of a removed key may still be open. Apply the keys again to end them.", nil
	}
	if keys {
		return "", nil // nobody can tell whose a session is
	}
	open, err := a.sshProcesses(uid)
	if err != nil {
		return "", err
	}
	if len(open) > 0 {
		return "Somebody is still in over SSH, although the site has no key any more. Apply the keys again to end that.", nil
	}
	return "", nil
}

// sshStillOpen says why somebody may get into a site that has no key, or returns "".
func (a *Agent) sshStillOpen(ctx context.Context, user string) (string, error) {
	day, err := a.expiryOf(user)
	if err != nil || a.expired(day) { // so sshd lets nobody in, whatever it has read
		return "", err
	}
	if doubt := a.sshDoubt(ctx, user); doubt != "" {
		return doubt + ". So it is not certain that nobody can log in to this site over SSH", nil
	}
	return "", nil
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
	if doubt, mends := a.sshDoubtAndRemedy(ctx, user); mends {
		return withoutShell(doubt) + remedy, true, nil
	} else if doubt != "" {
		return withoutShell(doubt), false, nil
	}
	if wrong, err := a.checkOwner(sshKeysPath(user), sshKeysMode, 0, uid); err != nil {
		return "", false, err
	} else if wrong != "" {
		return wrong + remedy, true, nil
	}
	conf, broken := a.siteConfig(ctx, user)
	if broken != nil {
		return "", false, rpc.Failed("cannot read the configuration of the SSH server", broken)
	}
	if _, err := a.sshRuns(conf); err != nil {
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			return reported.Message, false, nil
		}
		return "", false, err
	}
	if wrong, err := a.wrongShell(user, sshShell); err != nil {
		return "", false, err
	} else if wrong != "" {
		return wrong + remedy, true, nil
	}
	if wrong, err := a.accountDrift(user, ""); err != nil {
		return "", false, err
	} else if wrong != "" {
		return wrong + remedy, true, nil
	}
	if closed, err := a.closedByOwner(user); err != nil || closed != "" {
		return closed, false, err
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

// sshDrift adds how the SSH access of a site differs from what it should be. What is about the SSH server goes to
// addServer.
func (a *Agent) sshDrift(ctx context.Context, user string, uid int, add, addServer func(string, error) error) error {
	if err := add(a.checkWritten(sshLimits(uid))); err != nil {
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
			if err := addServer(a.check(f)); err != nil {
				return err
			}
		}
	}
	doubt, about := a.sshDoubt(ctx, user), add
	if doubt != "" {
		about = addServer
	}
	if err := about(a.accountDrift(user, doubt)); err != nil {
		return err
	}
	if now, err := a.shellOf(user); err == nil && keys && now == noShell && doubt != "" {
		return addServer(withoutShell(doubt)+". The tab SSH says what to do", nil)
	}
	return add(a.wrongShell(user, shell))
}
