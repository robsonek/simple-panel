package setup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// SetDomain gives the panel a domain, or another one. It still answers at the
// address of the server.
func (s *Setup) SetDomain(ctx context.Context, name ident.Domain) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	previous := s.record.Domain
	// Meanwhile no site can get the name.
	if err := s.exclusively(ctx, s.run, func() error { return s.changeDomain(ctx, name) }); err != nil {
		return err
	}
	s.audit(ctx, "panel.domain", name.String()) // it stays, whatever comes now
	if previous != (ident.Domain{}) && previous != name {
		s.note(fmt.Sprintf("If you sign in to the panel with a passkey: those that were made at %s do not work at %s. Sign in with your password and a code, and add new ones on the page Account.", previous, name))
	}
	if err := s.tellMails(name); err != nil {
		s.note("The mails about problems still name the earlier address. To correct that, run: sudo simple-panel notify setup. The reason: " + err.Error())
	}
	err := s.trustedCertificate(ctx)
	if err == nil {
		err = s.checkPanel(ctx, "") // nginx reloads in the background
	}
	if err != nil {
		// Going back would hardly help: nginx has accepted the change, so something
		// else is wrong.
		return fmt.Errorf("the panel has the domain %s now and keeps it, but the command could not finish: %w", name, err)
	}
	pair, err := s.loadCertificate()
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The panel answers at these addresses now:\n")
	for _, url := range s.panelURLs() {
		fmt.Fprintf(&b, "  %s/\n", url)
	}
	if advice := s.proxyAdvice(ctx); advice != "" {
		fmt.Fprintln(&b, advice)
	}
	if pair.Leaf.Issuer.String() == pair.Leaf.Subject.String() {
		fmt.Fprintf(&b, "Its certificate is self-signed, so the browser warns. Compare the SHA-256 fingerprint before you continue:\n  %s\n", agent.Fingerprint(pair.Leaf))
	}
	_, err = fmt.Fprint(s.out, b.String())
	return err
}

// tellMails has the mails about problems, if there are any, name another domain of the panel.
func (s *Setup) tellMails(name ident.Domain) error {
	data, err := os.ReadFile(s.at(notify.SettingsPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	settings, err := notify.ReadSettings(data)
	if err != nil {
		return err
	}
	settings.Panel = name
	if data, err = settings.Encode(); err != nil {
		return err
	}
	_, err = s.ensure(notify.SettingsPath, data, 0o600, 0)
	return err
}

// SetEmail changes the address that Let's Encrypt has.
func (s *Setup) SetEmail(ctx context.Context, email ident.Email) error {
	if err := s.loadFinished(); err != nil {
		return err
	}
	if err := s.setEmail(ctx, s.run, email, s.note); err != nil {
		return err
	}
	s.audit(ctx, "tls.email", email.String())
	_, err := fmt.Fprintf(s.out, "The e-mail address for Let's Encrypt is %s now.\n", email)
	return err
}

// changeDomain changes the record, by which the agent knows that no site can have
// the name, together with what nginx has of it.
func (s *Setup) changeDomain(ctx context.Context, name ident.Domain) error {
	site, err := s.nameOwner(s.run, name)
	if err != nil {
		return err
	}
	if site != "" {
		return fmt.Errorf("%s belongs to the site %s, so the panel cannot have it", name, site)
	}
	next := *s.record
	next.Domain = name
	_, err = s.changePanel(ctx, next, func(*sysrun.Txn) error { return nil })
	return err
}

// changePanel changes the record together with what nginx has of it, and with other files that
// belong to that. If nginx does not accept it, all of them come back. used is false if it is not
// known yet whether nginx has taken it. Then the agent has it read the files once more.
func (s *Setup) changePanel(ctx context.Context, next record, others func(*sysrun.Txn) error) (used bool, err error) {
	previous := s.record
	byHand, err := agent.ChangedByHand(s.root, panelConf)
	if err != nil {
		return false, err
	}
	// As mark does, but the record comes back together with the other files.
	if !slices.Contains(next.Unfinished, panelPart) {
		next.Unfinished = append(slices.Clone(next.Unfinished), panelPart)
	}
	s.record = &next // for what is written below
	used, err = s.changeNginx(ctx, s.run, func(txn *sysrun.Txn) error {
		if err := others(txn); err != nil {
			return err
		}
		uid, gid := s.owner(0, 0)
		record, err := next.encode()
		if err != nil {
			return err
		}
		if err := txn.WriteOwned(s.at(agent.SetupPath), record, 0o600, uid, gid); err != nil {
			return err
		}
		if !s.usableCertificate() {
			certificate, err := s.selfSigned()
			if err != nil {
				return err
			}
			if err := os.MkdirAll(s.at(filepath.Dir(panelCertificate)), 0o700); err != nil {
				return err
			}
			if err := txn.WriteOwned(s.at(panelCertificate), certificate, 0o600, uid, gid); err != nil {
				return err
			}
		}
		return errors.Join(s.wrote(panelConf, s.panelHost()), txn.WriteOwned(s.at(panelConf), s.panelHost(), 0o644, uid, gid))
	})
	if err != nil {
		s.record = previous
		return false, err
	}
	s.tellReplaced(byHand)
	if !used {
		err = agent.ReadNginxLater(s.root, s.owner)
	}
	return used, errors.Join(err, s.done(panelPart))
}

// tellReplaced says that the lines of somebody in the virtual host of the panel are gone.
func (s *Setup) tellReplaced(byHand bool) {
	if byHand {
		s.note("Somebody had changed " + panelConf + " by hand. It is as the panel writes it again, without those changes")
	}
}

// trustedCertificate gets a certificate from Let's Encrypt for the domain of the
// panel. It is not needed to go on, so that this fails is only worth a warning.
func (s *Setup) trustedCertificate(ctx context.Context) error {
	if s.record.Domain == (ident.Domain{}) {
		return nil
	}
	complete, message, err := s.certify(ctx, s.run, s.note)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		message = "The attempt failed: " + strings.TrimSuffix(err.Error(), ".") + "."
	case complete:
		s.note(message)
		return nil
	}
	s.note("Warning: the panel has no trusted certificate yet. " + message)
	s.note("The panel checks this every 15 minutes and gets the certificate by itself.")
	return nil
}
