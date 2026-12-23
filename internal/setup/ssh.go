package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	// sshd uses the first value it reads, so this name has to sort before that of
	// 50-cloud-init.conf, which often turns passwords on.
	sshDropIn  = "/etc/ssh/sshd_config.d/00-simple-panel.conf"
	sshService = "ssh.service"
)

// closed is what the drop-in turns off.
type closed struct{ Password, Keyboard, Root bool }

// sshSessions makes sshd tell every session how it was opened. Who can log in
// stays as it is, until ConfirmSSH: what is turned off already, by whomever, is
// never turned on again.
func (s *Setup) sshSessions(ctx context.Context) error {
	present, err := os.ReadFile(s.at(sshDropIn))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	confirmed := s.record.SSHConfirmed
	keep := closed{confirmed || !conf.Password, confirmed || !conf.Keyboard, confirmed || !conf.Root}
	for _, line := range parseSSH(sshDropIn, string(present)) {
		if line.match != "" || len(line.args) == 0 || !strings.EqualFold(line.args[0], "no") {
			continue
		}
		switch strings.ToLower(line.keyword) {
		case "passwordauthentication":
			keep.Password = true
		case "kbdinteractiveauthentication":
			keep.Keyboard = true
		case "permitrootlogin":
			keep.Root = true
		}
	}
	if string(present) == string(render("sshd.conf", keep)) && conf.ExposesAuthInfo {
		if s.due(false) {
			_, err = s.command(ctx, systemctl, "reload", sshService)
		}
		return err
	}
	again := ""
	err = s.changeSSH(ctx, keep, nil, func(now sshd.Config) error {
		switch {
		case !now.ExposesAuthInfo:
			return errors.New("sshd does not use ExposeAuthInfo from " + sshDropIn + "; another file in /etc/ssh sets it")
		case now.Password && !conf.Password, now.Keyboard && !conf.Keyboard, now.Root && !conf.Root:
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
// expected afterwards, the previous one comes back. Open sessions go on. check, if
// not nil, runs right before the reload.
func (s *Setup) changeSSH(ctx context.Context, off closed, check func() error, expect func(sshd.Config) error) error {
	// A reload must not move sshd to a port that the firewall closes, neither the
	// one below nor that of somebody who follows the advice.
	if err := errors.Join(s.keepSSHOpen(ctx)); err != nil {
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
	var txn sysrun.Txn
	uid, gid := s.owner(0, 0)
	err = txn.WriteOwned(s.at(sshDropIn), render("sshd.conf", off), 0o644, uid, gid)
	if err == nil {
		_, err = s.command(ctx, sshd.Program, "-t")
	}
	if err == nil && check != nil {
		err = check()
	}
	if err != nil {
		return errors.Join(err, txn.Rollback())
	}
	err = s.reloadSSH(ctx, expect)
	if err == nil {
		return nil
	}
	// The end of ctx may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	undo := txn.Rollback()
	if undo == nil {
		// This also starts sshd if it has ended.
		_, undo = s.command(ctx, systemctl, "reload-or-restart", sshService)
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
	err = poll(ctx, func() error {
		for _, at := range conf.Listen {
			if at.Addr().IsUnspecified() {
				local := netip.AddrFrom4([4]byte{127, 0, 0, 1})
				if at.Addr().Is6() {
					local = netip.IPv6Loopback()
				}
				at = netip.AddrPortFrom(local, at.Port())
			}
			greeting, err := s.greeting(ctx, at.String())
			if err != nil {
				return fmt.Errorf("sshd does not answer at %s: %w", at, err)
			}
			if !strings.HasPrefix(greeting, "SSH-") {
				return fmt.Errorf("something else than sshd answers at %s", at)
			}
			// The files prove nothing: this is what the running sshd offers.
			methods, err := s.offered(ctx, at)
			if err != nil {
				return err
			}
			for method, on := range map[string]bool{"password": conf.Password, "keyboard-interactive": conf.Keyboard} {
				if !on && slices.Contains(methods, method) {
					return fmt.Errorf("sshd still offers %s at %s, although its files turn that off", method, at)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.checkSSHOpen(ctx)
}

var deniedMethods = regexp.MustCompile(`Permission denied \(([^)]*)\)`)

// offered asks the running sshd with which methods one can log in.
func (s *Setup) offered(ctx context.Context, at netip.AddrPort) ([]string, error) {
	res, err := s.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/ssh", Args: []string{
		"-F", "none", "-o", "BatchMode=yes", "-o", "PreferredAuthentications=none", "-o", "ConnectTimeout=5",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR",
		"-p", strconv.Itoa(int(at.Port())), "-l", s.record.AdminUser, "--", at.Addr().String(), "true",
	}})
	m := deniedMethods.FindStringSubmatch(res.Stderr)
	if m == nil {
		return nil, fmt.Errorf("sshd at %s does not say how one can log in: %w", at, withStderr(err))
	}
	return strings.Split(m[1], ","), nil
}

// sshGreeting returns the first line that the server at an address sends.
func sshGreeting(ctx context.Context, address string) (string, error) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	return bufio.NewReader(conn).ReadString('\n')
}

// ConfirmSSH turns off passwords and logins of root for SSH. It has to run in a
// session that shows that the administrator can do without: opened with a key,
// by a user who can use sudo. getenv is os.Getenv.
func (s *Setup) ConfirmSSH(ctx context.Context, getenv func(string) string) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	// Before anything is refused, because the reasons tell to reload sshd.
	if err := errors.Join(s.keepSSHOpen(ctx)); err != nil {
		return err
	}
	if err := s.checkMatchBlocks(); err != nil {
		return fmt.Errorf("%w\nSSH was not changed", err)
	}
	user, err := s.keySession(getenv)
	if err != nil {
		return fmt.Errorf("%w\nSSH was not changed and still accepts what it did before", err)
	}
	// Also if the files are like that already: sshd may have read other ones.
	admitted := func() error { return s.admits(ctx, user) }
	err = s.changeSSH(ctx, closed{true, true, true}, admitted, func(conf sshd.Config) error {
		if conf.Passwords() || conf.Root {
			return errors.New("SSH would still accept passwords or logins of root: a file in /etc/ssh/sshd_config.d that sorts before " + filepath.Base(sshDropIn) + ", or /etc/ssh/sshd_config itself, allows them")
		}
		return s.checkUsers(ctx, conf)
	})
	if err != nil {
		return err
	}
	if err := s.recordConfirmation(); err != nil {
		return err
	}
	fmt.Fprintf(s.out, "Done. SSH accepts only keys now, and root cannot log in over SSH.\n"+
		"This session stays open. Before you close it, check in another terminal that you can log in as %s.\n", user)
	return nil
}

// keySession makes sure that this process belongs to an SSH session that was
// opened with a key and nothing else, by the user who called sudo, and returns
// his name.
func (s *Setup) keySession(getenv func(string) string) (string, error) {
	user := getenv("SUDO_USER")
	uid, err := strconv.Atoi(getenv("SUDO_UID"))
	if user == "" || err != nil || uid == 0 {
		return "", fmt.Errorf("run this as the administrator with sudo, not as root: ssh %s@SERVER, then: sudo simple-panel ssh confirm", s.record.AdminUser)
	}
	again := fmt.Sprintf("Open a new SSH session with your key (ssh %s@SERVER) and run it there", user)
	path := getenv("SSH_USER_AUTH")
	if path == "" {
		return "", errors.New("this is not an SSH session, or it was opened before the setup. " + again)
	}
	// sshd creates the file for the user of the session and removes it at its end.
	info, err := os.Lstat(s.at(path))
	if err != nil {
		return "", errors.New("the SSH session that this terminal came from has ended. " + again)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if owner, _ := s.owner(uid, 0); !ok || !info.Mode().IsRegular() || int(st.Uid) != owner {
		return "", fmt.Errorf("the SSH session was not opened by %s. %s", user, again)
	}
	data, err := os.ReadFile(s.at(path))
	if err != nil {
		return "", err
	}
	// There is a line for each method that was needed: "publickey TYPE KEY",
	// "password", "keyboard-interactive".
	methods := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, line := range methods {
		if method, _, _ := strings.Cut(line, " "); method != "publickey" {
			if method == "" {
				method = "an unknown method"
			}
			return "", fmt.Errorf("this session was opened with %s, which would stop working. %s", method, again)
		}
	}
	return user, nil
}

// recordConfirmation makes later setups keep SSH closed, whatever happens to the
// drop-in.
func (s *Setup) recordConfirmation() error {
	next := *s.record
	next.SSHConfirmed = true
	return s.save(next)
}

// checkUsers asks sshd whether root, the administrator or a site could still log
// in with a password, or root at all, because of a Match block.
func (s *Setup) checkUsers(ctx context.Context, conf sshd.Config) error {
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
		if own.Passwords() || user == "root" && own.Root {
			return fmt.Errorf("a Match block of the SSH server would still let the user %s in with a password or as root; remove that first", user)
		}
	}
	return nil
}

// sshLine is a line in the configuration of sshd.
type sshLine struct {
	file, text string
	keyword    string
	args       []string
	match      string // the line of the Match block it belongs to, or ""
}

// parseSSH splits a file into its lines, without comments.
func parseSSH(file, text string) []sshLine {
	var lines []sshLine
	match := ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		// A value may be quoted or follow a "=".
		fields := strings.Fields(strings.NewReplacer("=", " ", `"`, " ").Replace(line))
		if len(fields) == 0 || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.EqualFold(fields[0], "Match") {
			match = line
		}
		lines = append(lines, sshLine{file: file, text: line, keyword: fields[0], args: fields[1:], match: match})
	}
	return lines
}

// sshLines returns the configuration of sshd with all files that it includes, in
// the order in which sshd reads them.
func (s *Setup) sshLines() ([]sshLine, error) {
	var lines []sshLine
	var read func(file, match string, depth int) error
	read = func(file, match string, depth int) error {
		if depth > 16 { // as in sshd
			return errors.New("the files of the SSH server include each other")
		}
		data, err := os.ReadFile(s.at(file))
		if err != nil {
			return err
		}
		for _, line := range parseSSH(file, string(data)) {
			if line.match == "" {
				line.match = match // of the file that includes this one
			}
			lines = append(lines, line)
			if !strings.EqualFold(line.keyword, "Include") {
				continue
			}
			for _, pattern := range line.args {
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join("/etc/ssh", pattern)
				}
				files, err := filepath.Glob(s.at(pattern))
				if err != nil {
					return err
				}
				for _, file := range files {
					if err := read(strings.TrimPrefix(file, s.root), line.match, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	err := read("/etc/ssh/sshd_config", "", 0)
	return lines, err
}

// checkMatchBlocks refuses a configuration whose Match blocks would still let
// somebody in with a password or as root, because "sshd -T" leaves them out. It
// also finds those for certain addresses, which checkUsers does not.
func (s *Setup) checkMatchBlocks() error {
	lines, err := s.sshLines()
	if err != nil {
		return err
	}
	for _, line := range lines {
		switch strings.ToLower(line.keyword) {
		case "passwordauthentication", "kbdinteractiveauthentication", "challengeresponseauthentication", "permitrootlogin":
			if line.match != "" && (len(line.args) == 0 || !strings.EqualFold(line.args[0], "no")) {
				return fmt.Errorf("%s allows \"%s\" below \"%s\"; remove that first", line.file, line.text, line.match)
			}
		}
	}
	return nil
}
