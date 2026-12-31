package setup

import (
	"cmp"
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

// rootLine returns the value of PermitRootLogin for the drop-in, or "" for no line. present is what the drop-in has, and conf
// what sshd makes of all files. It is never more open than either of them. confirmed says that ConfirmSSH closes SSH: then
// only an administrator who is root himself gets in, with a key.
func (s *Setup) rootLine(present string, conf sshd.Config, confirmed bool) string {
	open, needed := len(sshd.RootLogins)-1, false
	limit := func(to int) {
		open, needed = min(open, to), true
	}
	if present != "" {
		limit(sshd.RootOpen(present))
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

// saidBefore reads what the drop-in turns off.
func saidBefore(present string) (off closed) {
	for _, line := range sshd.Parse(sshDropIn, present) {
		if line.Match != "" || len(line.Args) == 0 {
			continue
		}
		no := strings.EqualFold(line.Args[0], "no")
		switch strings.ToLower(line.Keyword) {
		case "passwordauthentication":
			off.Password = off.Password || no
		case "kbdinteractiveauthentication", "challengeresponseauthentication": // the old name
			off.Keyboard = off.Keyboard || no
		case "permitrootlogin":
			off.Root = cmp.Or(off.Root, line.Args[0]) // the first one counts
		}
	}
	return off
}

// sshSessions makes sshd tell every session how it was opened. Who can log in stays as it is, until ConfirmSSH.
//
// Whoever runs a later setup may only get in with what the running sshd still accepts. So that one has sshd read its files only
// if its own was not right, and only if they say the same as sshd does. Otherwise it changes nothing, and the end tells it.
func (s *Setup) sshSessions(ctx context.Context) error {
	present, err := os.ReadFile(s.at(sshDropIn))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	gone := err != nil
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	// What ConfirmSSH has closed was in that file, and it is not known what sshd accepts after it has read the others. The end tells it.
	if gone && s.finished() && s.record.SSHConfirmed {
		if stale, err := sshd.Stale(ctx, s.run, s.at("/"), s.changedAt); err != nil || stale {
			return err
		}
	}
	keep := saidBefore(string(present))
	if !s.finished() { // what is turned off already, by whomever, is never turned on again
		keep = closed{Password: keep.Password || !conf.Password, Keyboard: keep.Keyboard || !conf.Keyboard, Root: s.rootLine(keep.Root, conf, false)}
	}
	right := string(present) == string(render("sshd.conf", keep))
	if s.finished() {
		if right && !s.due(sshPart, false) {
			return nil
		}
		if reason, err := s.sshDiffers(ctx, conf); err != nil || reason != "" {
			return err
		}
		others := func(path string) (time.Time, error) {
			if path == s.at(sshDropIn) || path == s.at(filepath.Dir(sshDropIn)) {
				return time.Time{}, nil
			}
			return s.changedAt(path)
		}
		if stale, err := sshd.Stale(ctx, s.run, s.at("/"), others); err != nil || stale {
			return err
		}
	}
	admitted := func() error {
		_, err := s.adminCanLogIn(ctx)
		return err
	}
	if right && conf.ExposesAuthInfo {
		if reason, err := s.sshMoves(ctx, conf); err != nil || reason != "" {
			return cmp.Or(err, errors.New(reason))
		}
		if err := admitted(); err != nil {
			return err
		}
		if _, err := s.command(ctx, systemctl, "reload", sshService); err != nil {
			return err
		}
		return s.done(sshPart)
	}
	return s.changeSSH(ctx, keep, admitted, func(now sshd.Config) error {
		switch {
		case !now.ExposesAuthInfo:
			return errors.New("sshd does not use ExposeAuthInfo from " + sshDropIn + "; another file in /etc/ssh sets it")
		case moreOpen(conf, now):
			return errors.New("SSH would accept more than before")
		}
		return nil
	})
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
	if reason, err := s.sshMoves(ctx, conf); err != nil {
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
	if err := poll(ctx, func() error { return s.sshAnswers(ctx, conf, false) }); err != nil {
		return err
	}
	return s.checkSSHOpen(ctx)
}

// sshDiffers says what the running sshd does otherwise than its files say, as far as one can see that, or returns "".
func (s *Setup) sshDiffers(ctx context.Context, conf sshd.Config) (string, error) {
	if reason, err := s.sshMoves(ctx, conf); err != nil || reason != "" {
		return reason, err
	}
	if err := s.sshAnswers(ctx, conf, true); err != nil {
		return "the SSH server does not do what its files say: " + err.Error() + ". " + s.readAgain(ctx, conf), nil //nolint:nilerr // this is the reason
	}
	return "", nil
}

// openAgain reports whether the files of sshd allow what ConfirmSSH has turned off.
func (s *Setup) openAgain(conf sshd.Config) bool {
	return s.record.SSHConfirmed && (conf.Passwords() || conf.Root && s.record.AdminUser != "root")
}

// readAgain is what to do about files that sshd has not read. Only the owner knows how he gets in.
func (s *Setup) readAgain(ctx context.Context, conf sshd.Config) string {
	if _, err := s.adminCanLogIn(ctx); err == nil && s.openAgain(conf) {
		return "The setup leaves that as it is, and the next start of the SSH server lets in more. To prevent that, log in with your key and run: sudo simple-panel ssh confirm"
	}
	return "The setup leaves that as it is. " + s.reloadAdvice(ctx, conf, "If you are sure that you get in with your key", "")
}

// reloadAdvice tells the owner to have sshd read its files, unless the administrator could not log in then, and first whom they
// let in. conf is what they say, and then what comes after the reload. Whatever else is about that sends to the setup first, which
// says this.
func (s *Setup) reloadAdvice(ctx context.Context, conf sshd.Config, condition, then string) string {
	_, err := s.adminCanLogIn(ctx)
	if err != nil {
		return "Do not reload SSH or restart the server yet, or you may lock yourself out: " + err.Error()
	}
	lines, err := sshd.Lines(s.root)
	if err != nil {
		return "Do not reload SSH yet, because it cannot be found out whom its files let in: " + err.Error()
	}
	var in []string
	if conf.Passwords() {
		in = append(in, "SSH accepts passwords")
	}
	if conf.Root {
		in = append(in, "root can log in (PermitRootLogin "+conf.Setting("permitrootlogin")+")")
	}
	for _, line := range sshd.Exceptions(lines, sshd.NoRoot) { // also about root with a password, whom the line above can have with a key
		in = append(in, line.InBlock())
	}
	first := ""
	if len(in) > 0 {
		first = "With these files, " + strings.Join(in, ", and ") + ". "
	}
	return first + condition + ", run: sudo systemctl reload ssh. Keep this session open until you have logged in with another one" + then
}

// sshAnswers makes sure that the running sshd is as its files say. same: it also accepts passwords if they allow them.
func (s *Setup) sshAnswers(ctx context.Context, conf sshd.Config, same bool) error {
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
		if same && own.Password && own.Setting("authenticationmethods") == "any" && !slices.Contains(methods, "password") {
			return fmt.Errorf("sshd offers no passwords at %s, although its files allow them", at)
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
	// Before anything is refused, because the reasons can tell to reload sshd.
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
	root := s.rootLine(saidBefore(string(present)).Root, before, true)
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
			return "", nil, fmt.Errorf("the SSH server does not tell this session how it was opened, because %s. Remove that line and run: sudo simple-panel setup. It says what to do next. %s", line, again)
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
