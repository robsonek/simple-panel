package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// ParseNetworks reads addresses and networks such as 192.0.2.7 and 2001:db8::/32.
func ParseNetworks(args []string) ([]netip.Prefix, error) {
	var networks []netip.Prefix
	for _, arg := range args {
		network, err := ident.ParseNetwork(arg)
		if errors.Is(err, ident.ErrEverybody) {
			return nil, fmt.Errorf("%q lets everybody in; use --any for that", arg)
		}
		if err != nil {
			return nil, err
		}
		if !slices.Contains(networks, network) {
			networks = append(networks, network)
		}
	}
	return networks, nil
}

// AllowAccess lets only these networks reach the panel, or everybody if there are none.
func (s *Setup) AllowAccess(ctx context.Context, networks []netip.Prefix) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	err := s.applyNginx(ctx, func(txn *sysrun.Txn) error {
		if len(networks) == 0 {
			return txn.Remove(s.at(allowList))
		}
		uid, gid := s.owner(0, 0)
		return txn.WriteOwned(s.at(allowList), render("panel-access.conf", networks), 0o644, uid, gid)
	})
	if err != nil {
		return err
	}
	if err := s.checkAccess(ctx, networks); err != nil {
		return err
	}
	if len(networks) == 0 {
		s.audit(ctx, "gate.allow", "everybody")
		fmt.Fprintln(s.out, "Every address can reach the sign-in of the panel now.")
		return nil
	}
	s.audit(ctx, "gate.allow", strings.Join(strings.Fields(list(networks)), " "))
	fmt.Fprintf(s.out, "Only these can reach the panel now, and everybody else gets an error:\n%s"+
		"To let everybody in again: sudo simple-panel access allow --any\n", list(networks))
	return nil
}

// checkAccess asks nginx from this server until it uses the new list. The reload is only a
// signal to it.
func (s *Setup) checkAccess(ctx context.Context, networks []netip.Prefix) error {
	want := http.StatusForbidden
	local := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	if len(networks) == 0 || slices.ContainsFunc(networks, func(n netip.Prefix) bool { return n.Contains(local) }) {
		if want = http.StatusUnauthorized; s.record.NoGate {
			want = http.StatusOK
		}
	}
	return poll(ctx, func() error {
		status, err := s.request(ctx, "")
		if err != nil {
			return fmt.Errorf("the panel does not answer: %w", err)
		}
		if status != want {
			return fmt.Errorf("nginx does not use the new list: it answers this server with status %d instead of %d; look at \"journalctl -u nginx\"", status, want)
		}
		return nil
	})
}

// applyNginx is agent.ApplyNginx while the agent changes no site.
func (s *Setup) applyNginx(ctx context.Context, change func(*sysrun.Txn) error) error {
	return s.exclusively(ctx, s.run, func() error {
		_, err := s.changeNginx(ctx, s.run, change)
		return err
	})
}

func list(networks []netip.Prefix) string {
	var b strings.Builder
	for _, network := range networks {
		fmt.Fprintf(&b, "  %s\n", network)
	}
	return b.String()
}

// ResetGate gives the gate a new password and shows it. If there was no gate, there is one then.
func (s *Setup) ResetGate(ctx context.Context) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	password, err := s.newGatePassword(ctx)
	if err != nil {
		return err
	}
	// Whatever nginx does, the password is shown: nobody could find it out later.
	broken := s.checkPanel(ctx, password)
	var b strings.Builder
	if broken == nil {
		b.WriteString("The panel asks for these first:\n")
	} else {
		b.WriteString("These are new, but it is not certain that the panel asks for them:\n")
	}
	fmt.Fprintf(&b, "  User name:  %s\n  Password:   %s\n"+
		"A previous password no longer works. The new one is not stored in clear text, so save it now.\n", gateUser, password)
	if restricted, err := s.exists(allowList); err != nil {
		return err
	} else if restricted {
		b.WriteString("Only some addresses can reach the panel. To let everybody in: sudo simple-panel access allow --any\n")
	}
	closed := "the panel for an hour. SSH stays open."
	// The jails of an earlier version also close SSH. Only the setup writes them.
	if jails, err := os.ReadFile(s.at(jailConf)); err == nil && strings.Count(string(jails), "\nport = "+panelPort+"\n") < 2 {
		closed = "the panel and SSH for an hour, until \"sudo simple-panel setup\" has been run again, which leaves SSH open."
	}
	if n := len(s.record.Ungated); n > 0 {
		fmt.Fprintf(&b, "These are not asked for it:\n%s", list(s.record.Ungated))
	}
	b.WriteString("To ask for no password in front of the panel: sudo simple-panel access off\n" +
		"Reload every open page of the panel, and enter the new password there: until then, the browser can go on sending the previous one.\n" +
		"After 5 wrong passwords within 10 minutes, an address cannot reach " + closed + " To end that sooner: sudo fail2ban-client unban ADDRESS\n")
	_, err = fmt.Fprint(s.out, b.String())
	s.audit(ctx, "gate.password", gateUser)
	return errors.Join(broken, err)
}

// RemoveGate has nginx ask for no password any more in front of the panel.
func (s *Setup) RemoveGate(ctx context.Context) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	users, except := strings.Join(s.gateUsers(), " "), len(s.record.Ungated)
	err := s.exclusively(ctx, s.run, func() error {
		next := *s.record
		next.NoGate, next.Ungated = true, nil
		// Also if the record says so already: nginx may do something else.
		used, err := s.changePanel(ctx, next, func(*sysrun.Txn) error { return nil })
		if err != nil {
			return err
		}
		if !used {
			s.note("It is not known yet whether nginx has read this. The present password stays until then, and the agent finishes that by itself")
			return nil
		}
		// Last: as long as nginx asks for a password, nobody gets in without this file.
		var txn sysrun.Txn
		return txn.Remove(s.at(gatePasswords))
	})
	if err != nil {
		return err
	}
	s.audit(ctx, "gate.off", users)
	if err := s.checkPanel(ctx, ""); err != nil {
		return err
	}
	fmt.Fprintln(s.out, "The server asks for no password in front of the panel any more. Everybody who can reach the panel sees its sign-in, "+
		"which asks for a password and a code, or for a passkey.\nTo let only some addresses in: sudo simple-panel access allow ADDRESS\nTo ask for a password again: sudo simple-panel access reset")
	if except > 0 {
		fmt.Fprintln(s.out, "The list of addresses that were not asked for it is gone as well.")
	}
	return nil
}

// audit records in the audit log of the panel what root has done on the server. That it
// was done counts more, so an error is only told.
func (s *Setup) audit(ctx context.Context, action, target string) {
	if _, err := s.asPanel(ctx, "audit", "--", action, target); err != nil {
		fmt.Fprintf(s.out, "Warning: this is not in the audit log of the panel: %v\n", err)
	}
}

// Audit is audit for commands of root that are not in this package. A server without a
// database of the panel has no such log.
func Audit(ctx context.Context, r sysrun.Runner, out io.Writer, action, target string) {
	New(r, out).auditIfThere(ctx, action, target)
}

func (s *Setup) auditIfThere(ctx context.Context, action, target string) {
	if ok, err := s.exists(agent.PanelDatabase); err == nil && !ok {
		return
	}
	s.audit(ctx, action, target)
}

// newGatePassword gives the gate a new password and returns it.
func (s *Setup) newGatePassword(ctx context.Context) (string, error) {
	gid, err := s.group(webGroup)
	if err != nil {
		return "", err
	}
	if gid < 0 {
		return "", fmt.Errorf("there is no group %s", webGroup)
	}
	password := newPassword()
	res, err := s.run.Run(ctx, sysrun.Cmd{
		Path: "/usr/bin/openssl", Args: []string{"passwd", "-6", "-stdin"}, Stdin: strings.NewReader(password + "\n"),
	})
	if err != nil {
		return "", err // without stderr, which may repeat the input
	}
	hash := strings.TrimSpace(res.Stdout)
	if !strings.HasPrefix(hash, "$6$") || strings.ContainsAny(hash, ":\n") {
		return "", errors.New("openssl did not return a SHA-512 hash")
	}
	write := func(txn *sysrun.Txn) error {
		// Workers of nginx read it for each request.
		uid, gid := s.owner(0, gid)
		return txn.WriteOwned(s.at(gatePasswords), []byte(gateUser+":"+hash+"\n"), 0o640, uid, gid)
	}
	return password, s.exclusively(ctx, s.run, func() error {
		next := *s.record
		next.NoGate = false
		_, err := s.changePanel(ctx, next, write)
		return err
	})
}

// ResetUser shows a link with which the owner of an account chooses a new
// password and registers his authenticator again. Until then the account is
// unchanged.
func (s *Setup) ResetUser(ctx context.Context, login string) error {
	return s.accountLink(ctx, "Open this link to choose a new password and to set up the authenticator app again.", "--", login)
}

// AddUser shows a link with which somebody creates the account.
func (s *Setup) AddUser(ctx context.Context, login string) error {
	return s.accountLink(ctx, "Whoever opens this link creates the account "+login+", which can do everything in the panel. Give it only to the person it is for.", "--new", "--", login)
}

// DeleteUser deletes an account of the panel.
func (s *Setup) DeleteUser(ctx context.Context, login string) error {
	return s.accounts(ctx, "--delete", "--", login)
}

// ListUsers shows the accounts of the panel.
func (s *Setup) ListUsers(ctx context.Context) error { return s.accounts(ctx) }

func (s *Setup) accounts(ctx context.Context, args ...string) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	out, err := s.asPanel(ctx, append([]string{"accounts"}, args...)...)
	if err != nil {
		return itsMessage(err)
	}
	_, err = fmt.Fprintln(s.out, out)
	return err
}

// itsMessage is what a program has said about its failure, or err.
func itsMessage(err error) error {
	var exit *sysrun.ExitError
	if errors.As(err, &exit) && strings.TrimSpace(exit.Stderr) != "" {
		return errors.New(strings.TrimSpace(exit.Stderr))
	}
	return err
}

func (s *Setup) accountLink(ctx context.Context, intro string, args ...string) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	token, err := s.asPanel(ctx, append([]string{"setup-link"}, args...)...)
	if err != nil {
		return itsMessage(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\nIt works once, for 30 minutes:\n", intro)
	for _, url := range s.panelURLs() {
		fmt.Fprintf(&b, "  %s/setup/%s\n", url, token)
	}
	if advice := s.urlAdvice(); advice != "" {
		fmt.Fprintln(&b, advice)
	}
	_, err = fmt.Fprint(s.out, b.String())
	return err
}
