package setup

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	// sshd uses the first value it reads, so this name has to sort before that of
	// 50-cloud-init.conf, which often turns passwords on.
	sshDropIn  = "/etc/ssh/sshd_config.d/00-simple-panel.conf"
	sshService = "ssh.service"

	// sshPart is the name of the configuration of sshd for mark.
	sshPart = "ssh"
)

// closed is what the drop-in turns off.
type closed struct {
	Password, Keyboard bool
	Root               string // the value of PermitRootLogin, "" to leave it as it is
}

// moreOpen reports whether SSH lets more people in now than before, or root with more.
func moreOpen(before, now sshd.Config) bool {
	return now.Password && !before.Password || now.Keyboard && !before.Keyboard || sshd.RootNow(now) > sshd.RootNow(before)
}

// rootLine returns the value of PermitRootLogin for the drop-in, or "" for no line. present is the drop-in as it is, and conf
// what sshd makes of all files. It is never more open than either of them. confirmed says that ConfirmSSH closes SSH, or has
// done so: then only an administrator who is root himself gets in, with a key.
func (s *Setup) rootLine(present string, conf sshd.Config, confirmed bool) string {
	open, needed := len(sshd.RootLogins)-1, false
	limit := func(to int) {
		open, needed = min(open, to), true
	}
	for _, line := range sshd.Parse(sshDropIn, present) {
		if line.Match == "" && strings.EqualFold(line.Keyword, "PermitRootLogin") && len(line.Args) > 0 {
			limit(sshd.RootOpen(line.Args[0]))
			break // the first one counts
		}
	}
	switch {
	case confirmed && s.record.AdminUser == "root":
		limit(sshd.RootOpen(sshd.RootWithKey))
	case confirmed:
		limit(sshd.RootOpen(sshd.NoRoot))
	}
	if needed || !conf.Root {
		limit(sshd.RootOpen(conf.Setting("permitrootlogin")))
	}
	if !needed || sshd.RootLogins[open] == "yes" {
		return "" // as it is without the drop-in
	}
	return sshd.RootLogins[open]
}

// sshSessions makes sshd tell every session how it was opened. Who can log in
// stays as it is, until ConfirmSSH: what is turned off already, by whomever, is
// never turned on again.
func (s *Setup) sshSessions(ctx context.Context) error {
	if len(s.sshAlone) > 0 {
		return nil
	}
	present, err := os.ReadFile(s.at(sshDropIn))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	confirmed := s.record.SSHConfirmed
	keep := closed{Password: confirmed || !conf.Password, Keyboard: confirmed || !conf.Keyboard}
	keep.Root = s.rootLine(string(present), conf, confirmed)
	for _, line := range sshd.Parse(sshDropIn, string(present)) {
		if line.Match != "" || len(line.Args) == 0 || !strings.EqualFold(line.Args[0], "no") {
			continue
		}
		switch strings.ToLower(line.Keyword) {
		case "passwordauthentication":
			keep.Password = true
		case "kbdinteractiveauthentication":
			keep.Keyboard = true
		}
	}
	// sshd may have read older files than those that count after the reload. If it certainly
	// has not, or there is no administrator any more, the reload changes nothing for him.
	unread := true
	if _, err := s.adminCanLogIn(ctx); err != nil && s.finished() && !s.due(sshPart, false) {
		if unread, err = s.sshUnread(ctx, conf); err != nil {
			return err
		}
	}
	admitted := func() error {
		_, err := s.adminCanLogIn(ctx)
		if err == nil || !s.finished() {
			return err
		}
		if user, lookupErr := s.lookup(s.record.AdminUser); lookupErr == nil && user == nil || !unread {
			return nil // the end tells it
		}
		return err
	}
	if _, err := s.wanted(ctx, sshUnit); err != nil {
		return err
	}
	if string(present) == string(render("sshd.conf", keep)) && conf.ExposesAuthInfo {
		if !s.due(sshPart, false) {
			reason, err := s.sshStale(ctx, conf)
			if err != nil || reason == "" {
				return err
			}
			s.note("Letting sshd read its files again: " + reason)
		}
		if err := admitted(); err != nil {
			return err
		}
		if _, err := s.command(ctx, systemctl, "reload", sshService); err != nil {
			return err
		}
		return s.done(sshPart)
	}
	if s.finished() && !conf.ExposesAuthInfo && string(present) == string(render("sshd.conf", keep)) {
		s.named["ssh ExposeAuthInfo"] = "another file in /etc/ssh turns ExposeAuthInfo off, so \"simple-panel ssh confirm\" cannot tell how a session was opened"
		return nil
	}
	again := ""
	err = s.changeSSH(ctx, keep, admitted, func(now sshd.Config) error {
		switch {
		case !now.ExposesAuthInfo:
			return errors.New("sshd does not use ExposeAuthInfo from " + sshDropIn + "; another file in /etc/ssh sets it")
		case moreOpen(conf, now):
			return errors.New("SSH would accept more than before")
		}
		again = turnedOff(conf, now)
		return nil
	})
	if err == nil && confirmed && again != "" {
		s.note("SSH accepted " + again + " again, although \"simple-panel ssh confirm\" had turned that off. It is off again.")
	}
	return err
}

// turnedOff names what sshd accepted before and does not accept now, or "".
func turnedOff(before, now sshd.Config) string {
	var names []string
	if before.Passwords() && !now.Passwords() {
		names = append(names, "passwords")
	}
	if before.Root && !now.Root {
		names = append(names, "logins of root")
	}
	return strings.Join(names, " and ")
}

// changeSSH writes the drop-in and has sshd use it. If anything is not as
// expected afterwards, the previous one comes back. Open sessions go on. check runs right
// before the reload.
func (s *Setup) changeSSH(ctx context.Context, off closed, check func() error, expect func(sshd.Config) error) error {
	// A reload must not move sshd to a port that the firewall closes, neither the
	// one below nor that of somebody who follows the advice.
	firewall, err := s.keepSSHOpen(ctx)
	if err := errors.Join(firewall, err); err != nil {
		return err
	}
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	if reason, err := s.checkSSHPorts(ctx, conf); err != nil {
		return err
	} else if reason != "" {
		return errors.New(reason)
	}
	// An earlier run may have left the note, and sshd has not read those files either.
	noted := slices.Contains(s.record.Unfinished, sshPart)
	if err := s.mark(sshPart); err != nil {
		return err
	}
	var txn sysrun.Txn
	uid, gid := s.owner(0, 0)
	err = txn.WriteOwned(s.at(sshDropIn), render("sshd.conf", off), 0o644, uid, gid)
	if err == nil {
		_, err = s.command(ctx, sshd.Program, "-t")
	}
	if err == nil {
		err = check()
	}
	if err != nil {
		undo := txn.Rollback()
		if undo == nil && !noted {
			_ = s.done(sshPart) // if this fails, sshd reads its files once more than needed
		}
		return errors.Join(err, undo)
	}
	err = s.reloadSSH(ctx, expect)
	if err == nil {
		return s.done(sshPart)
	}
	// The end of ctx may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	undo := txn.Rollback()
	if undo == nil {
		// This also starts sshd if it has ended.
		if _, undo = s.command(ctx, systemctl, "reload-or-restart", sshService); undo == nil {
			_ = s.done(sshPart) // as above
		}
	}
	if undo != nil {
		return errors.Join(err, fmt.Errorf("SSH could not be put back as it was, keep this session open and look at \"systemctl status ssh\": %w", undo))
	}
	return fmt.Errorf("%w. SSH works as before", err)
}

func (s *Setup) reloadSSH(ctx context.Context, expect func(sshd.Config) error) error {
	if _, err := s.command(ctx, systemctl, "reload", sshService); err != nil {
		return err
	}
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	if err := expect(conf); err != nil {
		return err
	}
	// The reload replaces the process that listens, but not at once.
	if err := poll(ctx, func() error { return s.sshAnswers(ctx, conf) }); err != nil {
		return err
	}
	if state, _, _, err := s.lookAtFirewall(ctx); err != nil || closesSomething(state) {
		return err // whoever has made that rule may have closed SSH on purpose
	}
	return s.checkSSHOpen(ctx)
}

// sshUnread reports whether the running sshd may not have read its files as they are now.
// sshStale leaves out what was changed in the second of the reload, and a time that is still to come.
func (s *Setup) sshUnread(ctx context.Context, conf sshd.Config) (bool, error) {
	if reason, err := s.sshStale(ctx, conf); err != nil || reason != "" {
		return true, err
	}
	return sshd.Touched(ctx, s.run, s.at("/"))
}

// sshStale says how one can see that the running sshd has not read its files as they are
// now, or returns "".
func (s *Setup) sshStale(ctx context.Context, conf sshd.Config) (string, error) {
	stale, err := sshd.Stale(ctx, s.run, s.at("/"), s.changedAt)
	if err != nil {
		return "", err
	}
	if stale {
		return "they were changed after it has read them", nil
	}
	if err := s.sshAnswers(ctx, conf); err != nil {
		return err.Error(), nil //nolint:nilerr // this is the reason
	}
	return "", nil
}

// sshAnswers makes sure that the running sshd is as its files say.
func (s *Setup) sshAnswers(ctx context.Context, conf sshd.Config) error {
	for _, at := range conf.Listen {
		at = sshd.Local(at)
		greeting, err := s.greeting(ctx, at.String())
		if err != nil {
			return fmt.Errorf("sshd does not answer at %s: %w", at, err)
		}
		if !strings.HasPrefix(greeting, "SSH-") {
			return fmt.Errorf("something else than sshd answers at %s", at)
		}
		// Match blocks can say something else for him or for this connection than for
		// everybody.
		own, err := sshd.EffectiveHere(ctx, s.run, s.record.AdminUser, s.clientName(ctx, conf, at.Addr()), at)
		if err != nil {
			return err
		}
		if own.Refuses() {
			continue // it answers, and says no more than that
		}
		// The files prove nothing: this is what the running sshd offers.
		methods, err := sshd.Offered(ctx, s.run, s.record.AdminUser, at)
		if err != nil {
			return err
		}
		for method, on := range map[string]bool{"password": own.Password, "keyboard-interactive": own.Keyboard} {
			if !on && slices.Contains(methods, method) {
				return fmt.Errorf("sshd still offers %s at %s, although its files turn that off", method, at)
			}
		}
	}
	return nil
}

// clientName returns what sshd takes for the name of a client at an address of this server.
func (s *Setup) clientName(ctx context.Context, conf sshd.Config, address netip.Addr) string {
	if conf.Setting("usedns") == "yes" {
		out, err := s.command(ctx, "/usr/bin/getent", "hosts", address.String())
		if fields := strings.Fields(out); err == nil && len(fields) > 1 {
			return strings.ToLower(fields[1])
		}
	}
	return address.String()
}

// ConfirmSSH turns off passwords for SSH, and logins of root unless he is the administrator. It has to
// run in a session that shows that the administrator can do without: opened with a key, by a user who
// can use sudo, or by root. getenv is os.Getenv.
func (s *Setup) ConfirmSSH(ctx context.Context, getenv func(string) string) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	// Before anything is refused, because the reasons tell to reload sshd.
	if err := errors.Join(s.keepSSHOpen(ctx)); err != nil {
		return err
	}
	before, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	present, err := os.ReadFile(s.at(sshDropIn))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	root := s.rootLine(string(present), before, true)
	if err := s.checkMatchBlocks(root); err != nil {
		return fmt.Errorf("%w\nSSH was not changed", err)
	}
	user, used, err := s.keySession(getenv)
	if err != nil {
		return fmt.Errorf("%w\nSSH was not changed and still accepts what it did before", err)
	}
	// Also if the files are like that already: sshd may have read other ones.
	// If it is still the one that the setup knows, it is also known where that is.
	key := ident.SSHKey{}
	if user == s.record.AdminUser && slices.ContainsFunc(used, func(line string) bool { return isKey(line, s.record.AdminKey) }) {
		key = s.record.AdminKey
	}
	admitted := func() error { return s.admits(ctx, user, key) }
	err = s.changeSSH(ctx, closed{true, true, root}, admitted, func(conf sshd.Config) error {
		if conf.Passwords() || sshd.RootNow(conf) > sshd.RootOpen(root) {
			return errors.New("SSH would still accept passwords or logins of root: a file in /etc/ssh/sshd_config.d that sorts before " + filepath.Base(sshDropIn) + ", or /etc/ssh/sshd_config itself, allows them")
		}
		return s.checkUsers(ctx, conf, root)
	})
	if err != nil {
		return err
	}
	if err := s.recordConfirmation(); err != nil {
		return err
	}
	s.audit(ctx, "ssh.confirm", user)
	what := map[string]string{
		sshd.NoRoot:       "SSH accepts only keys now, and root cannot log in over SSH",
		sshd.RootCommands: "SSH accepts only keys now, and those of root can only run fixed commands, as before",
		sshd.RootWithKey:  "SSH accepts only keys now, also from root",
	}[root]
	fmt.Fprintf(s.out, "Done. %s.\n"+
		"This session stays open. Before you close it, check in another terminal that you can log in as %s.\n", what, user)
	if before.Setting("permitrootlogin") == sshd.RootCommands && root == sshd.NoRoot {
		fmt.Fprintln(s.out, "Until now, keys of root could run fixed commands (PermitRootLogin forced-commands-only). They cannot any more. If something uses them, such as a backup from another server, give it a user of its own.")
	}
	return nil
}

// keySession makes sure that this process belongs to an SSH session that was
// opened with a key and nothing else, by the user who called sudo, or by root if
// he is the administrator, and returns his name and the key. The file about the session
// belongs to whoever has opened it, so nobody who became root with su counts as root.
func (s *Setup) keySession(getenv func(string) string) (user string, keys []string, err error) {
	user = getenv("SUDO_USER")
	uid, err := strconv.Atoi(getenv("SUDO_UID"))
	if user == "" || err != nil || uid == 0 {
		user, uid = "root", 0
	}
	if user == "root" && s.record.AdminUser != "root" {
		return "", nil, fmt.Errorf("run this as the administrator with sudo, not as root: ssh %s@SERVER, then: sudo simple-panel ssh confirm", s.record.AdminUser)
	}
	again := fmt.Sprintf("Open a new SSH session with your key (ssh %s@SERVER) and run it there", user)
	path := getenv("SSH_USER_AUTH")
	if path == "" {
		if line, err := s.hidesAuthInfo(user); err != nil {
			return "", nil, err
		} else if line != "" {
			return "", nil, fmt.Errorf("the SSH server does not tell this session how it was opened, because %s. Remove that line, run: systemctl reload ssh. %s", line, again)
		}
		return "", nil, errors.New("this is not an SSH session, or it was opened before the setup. " + again)
	}
	// sshd creates the file for the user of the session and removes it at its end.
	info, err := os.Lstat(s.at(path))
	if err != nil {
		return "", nil, errors.New("the SSH session that this terminal came from has ended. " + again)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if owner, _ := s.owner(uid, 0); !ok || !info.Mode().IsRegular() || int(st.Uid) != owner {
		return "", nil, fmt.Errorf("the SSH session was not opened by %s. %s", user, again)
	}
	data, err := os.ReadFile(s.at(path))
	if err != nil {
		return "", nil, err
	}
	// There is a line for each method that was needed: "publickey TYPE KEY",
	// "password", "keyboard-interactive".
	methods := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, line := range methods {
		if method, _, _ := strings.Cut(line, " "); method != "publickey" {
			if method == "" {
				method = "an unknown method"
			}
			return "", nil, fmt.Errorf("this session was opened with %s, which would stop working. %s", method, again)
		}
		keys = append(keys, strings.TrimPrefix(line, "publickey "))
	}
	return user, keys, nil
}

// hidesAuthInfo returns the line of a Match block that turns ExposeAuthInfo off for a
// user, or "".
func (s *Setup) hidesAuthInfo(name string) (string, error) {
	user, err := s.lookup(name)
	if err != nil || user == nil {
		return "", err
	}
	groups, err := s.groupsOf(*user)
	if err != nil {
		return "", err
	}
	lines, err := sshd.Lines(s.root)
	if err != nil {
		return "", err
	}
	for _, line := range lines {
		if line.Match != "" && strings.EqualFold(line.Keyword, "ExposeAuthInfo") && !slices.Contains(line.Args, "yes") && line.MayApply(name, groups) {
			return line.Where(), nil
		}
	}
	return "", nil
}

// recordConfirmation makes later setups keep SSH closed, whatever happens to the
// drop-in.
func (s *Setup) recordConfirmation() error {
	next := *s.record
	next.SSHConfirmed = true
	return s.save(next)
}

// checkUsers asks sshd whether root, the administrator or a site could still log
// in with a password, or root with more than root, a value of PermitRootLogin, because of a Match block.
func (s *Setup) checkUsers(ctx context.Context, conf sshd.Config, root string) error {
	users := []string{"root", s.record.AdminUser}
	passwd, err := os.ReadFile(s.at("/etc/passwd"))
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(passwd)) {
		// The names of sites. They share their Match blocks, so one is enough.
		if name, _, _ := strings.Cut(line, ":"); strings.HasPrefix(name, "sp_") {
			users = append(users, name)
			break
		}
	}
	for _, user := range users {
		own, err := sshd.EffectiveFor(ctx, s.run, user, conf.Ports()[0])
		if err != nil {
			return err
		}
		if own.Passwords() || user == "root" && sshd.RootNow(own) > sshd.RootOpen(root) {
			return fmt.Errorf("a Match block of the SSH server would still let the user %s in with a password or as root; remove that first", user)
		}
	}
	return nil
}

// checkMatchBlocks refuses a configuration whose Match blocks would still let
// somebody in with a password or as root, because "sshd -T" leaves them out. It
// also finds those for certain addresses, which checkUsers does not.
func (s *Setup) checkMatchBlocks(root string) error {
	lines, err := sshd.Lines(s.root)
	if err != nil {
		return err
	}
	if found := sshd.Exceptions(lines, root); len(found) > 0 {
		return fmt.Errorf("%s; remove that first", found[0].InBlock())
	}
	return nil
}
