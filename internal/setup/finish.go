package setup

import (
	"context"
	"fmt"
	"strings"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// finish checks the panel and shows how to get in. The first time it creates the
// secrets for that. Nothing before this step does, because an interrupted run
// could not have shown them, and they are stored nowhere.
func (s *Setup) finish(ctx context.Context) error {
	if err := s.trustedCertificate(ctx); err != nil {
		return err
	}
	first := !s.record.Finished
	var gate, emergency string
	if first {
		var err error
		if gate, err = s.newGatePassword(ctx); err != nil {
			return err
		}
	}
	if err := s.checkPanel(ctx, gate); err != nil {
		return err
	}
	if first && s.record.EmergencyPassword {
		emergency = newPassword()
		if err := s.setPassword(ctx, s.record.AdminUser, emergency); err != nil {
			return err
		}
	}
	// Empty if there is an account already.
	token, err := s.asPanel(ctx, "setup-link", "--first")
	if err != nil {
		return err
	}
	// Before the end: a run that is cut off here shows the secrets once more.
	s.audit(ctx, "server.setup", "")
	text, err := s.summary(ctx, gate, emergency, token)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprint(s.out, text); err != nil {
		return fmt.Errorf("show the passwords: %w", err)
	}
	next := *s.record
	next.Finished = true
	return s.save(next)
}

// summary is what the administrator needs to know at the end. Empty secrets are
// left out.
func (s *Setup) summary(ctx context.Context, gate, emergency, token string) (string, error) {
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return "", err
	}
	pair, err := s.loadCertificate()
	if err != nil {
		return "", err
	}
	urls := s.panelURLs()
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	line("\nThe server is ready.\n")
	line("THE PANEL")
	for _, url := range urls {
		line("  Address:       %s/", url)
	}
	if address, err := s.address(); err == nil {
		line("                 If the server is behind NAT, use its public address instead of %s.", address)
	}
	if pair.Leaf.Issuer.String() == pair.Leaf.Subject.String() {
		line("  Certificate:   self-signed, so the browser warns. Compare the SHA-256 fingerprint before you continue:")
		line("                 %s", agent.Fingerprint(pair.Leaf))
	} else {
		line("  Certificate:   for %s only. The browser warns if you use the address of the server instead.", s.record.Domain)
	}
	if advice := s.proxyAdvice(ctx); advice != "" {
		line("                 %s", advice)
	}
	line("  User name:     %s", gateUser)
	if gate != "" {
		line("  Password:      %s", gate)
	} else {
		line("  Password:      shown at the end of the first setup; for a new one: simple-panel access reset")
	}
	if token != "" {
		label := "First account:"
		for _, url := range urls { // the domain may not point to the server yet
			line("  %-14s %s/setup/%s", label, url, token)
			label = ""
		}
		line("                 This link works once, for 30 minutes. For a new one, run: simple-panel setup")
	}

	line("\nTHE SERVER")
	port := ""
	if ports := conf.Ports(); ports[0] != 22 {
		port = fmt.Sprintf(" -p %d", ports[0])
	}
	host := strings.TrimSuffix(strings.TrimPrefix(urls[0], "https://"), ":"+panelPort)
	host = strings.Trim(host, "[]")
	line("  Administrator: ssh%s %s@%s", port, s.record.AdminUser, host)
	access, err := s.adminCanLogIn(ctx)
	if err != nil {
		access = append(access, err.Error())
	}
	for _, limit := range access {
		line("                 %s", limit)
	}
	if limits, err := s.sshLimits(ctx); err != nil {
		return "", err
	} else if limits != "" {
		line("                 %s.", limits)
	}
	if emergency != "" {
		line("  Emergency password of %s, for the console of your provider:", s.record.AdminUser)
		line("                 %s", emergency)
	}
	if gate != "" {
		line("\nThe passwords and the link are not stored in clear text and are not shown again. Save them now.")
	}
	if conf.Passwords() || conf.Root {
		line("\nNEXT STEP")
		line("  SSH still accepts what it did before. Log in with your key in a new terminal, with the command above, and run:")
		line("                 sudo simple-panel ssh confirm")
		line("  This turns off passwords and logins of root for SSH.")
	}
	return b.String(), nil
}
