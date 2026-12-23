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

// sshSessions makes sshd tell every session how it was opened. Who can log in
// stays as it is, until ConfirmSSH.
func (s *Setup) sshSessions(ctx context.Context) error {
	present, err := os.ReadFile(s.at(sshDropIn))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	confirmed := string(present) == string(render("sshd.conf", true))
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	if confirmed || string(present) == string(render("sshd.conf", false)) && conf.ExposesAuthInfo {
		if s.due(false) {
			_, err = s.command(ctx, systemctl, "reload", sshService)
		}
		return err
	}
	return s.changeSSH(ctx, false, func(conf sshd.Config) error {
		if !conf.ExposesAuthInfo {
			return errors.New("sshd does not use ExposeAuthInfo from " + sshDropIn + "; another file in /etc/ssh sets it")
		}
		return nil
	})
}

// changeSSH writes the drop-in and has sshd use it. If anything is not as
// expected afterwards, the previous one comes back. Open sessions go on.
func (s *Setup) changeSSH(ctx context.Context, confirmed bool, expect func(sshd.Config) error) error {
	var txn sysrun.Txn
	uid, gid := s.owner(0, 0)
	err := txn.WriteOwned(s.at(sshDropIn), render("sshd.conf", confirmed), 0o644, uid, gid)
	if err == nil {
		_, err = s.command(ctx, sshd.Program, "-t")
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
	// The reload replaces the process that listens.
	return poll(ctx, func() error {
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
		}
		return nil
	})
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
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return err
	}
	if !conf.Passwords && !conf.Root {
		fmt.Fprintln(s.out, "SSH accepts only keys and no logins of root already. Nothing was changed.")
		return nil
	}
	user, err := s.keySession(getenv)
	if err != nil {
		return fmt.Errorf("%w\nNothing was changed. SSH still accepts what it did before", err)
	}
	if err := s.checkMatchBlocks(); err != nil {
		return fmt.Errorf("%w\nNothing was changed", err)
	}
	err = s.changeSSH(ctx, true, func(conf sshd.Config) error {
		if conf.Passwords || conf.Root {
			return errors.New("SSH would still accept passwords or logins of root: a file in /etc/ssh/sshd_config.d that sorts before " + filepath.Base(sshDropIn) + ", or /etc/ssh/sshd_config itself, allows them")
		}
		return nil
	})
	if err != nil {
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

// checkMatchBlocks refuses a configuration whose Match blocks would still let
// somebody in with a password or as root, because "sshd -T" leaves them out.
func (s *Setup) checkMatchBlocks() error {
	files, err := filepath.Glob(s.at("/etc/ssh/sshd_config.d/*.conf"))
	if err != nil {
		return err
	}
	for _, file := range append(files, s.at("/etc/ssh/sshd_config")) {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		match := ""
		for line := range strings.Lines(string(data)) {
			// A value may be quoted or follow a "=".
			fields := strings.Fields(strings.NewReplacer("=", " ", `"`, "").Replace(line))
			if len(fields) < 2 {
				continue
			}
			switch strings.ToLower(fields[0]) {
			case "match":
				match = strings.TrimSpace(line)
			case "passwordauthentication", "kbdinteractiveauthentication", "challengeresponseauthentication", "permitrootlogin":
				if match != "" && !strings.EqualFold(fields[1], "no") {
					return fmt.Errorf("%s allows \"%s\" below \"%s\"; remove that first", strings.TrimPrefix(file, s.root), strings.TrimSpace(line), match)
				}
			}
		}
	}
	return nil
}
