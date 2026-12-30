package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	problems, err := s.result(ctx)
	if err != nil {
		return err
	}
	first := !s.record.Finished
	problems = slices.DeleteFunc(problems, func(problem string) bool { // the step has said the same
		return slices.ContainsFunc(s.failed, func(failed string) bool { return strings.Contains(failed, problem) })
	})
	if problems = append(slices.Clone(s.failed), problems...); len(problems) > 0 {
		if !first && !s.record.NoGate && !s.gateHasPassword() {
			problems = append(problems, fmt.Sprintf("there is no password in %s, so nobody can log in to the panel; for a new one, run: sudo simple-panel access reset", gatePasswords))
		}
		text := "the server is not ready:\n  - " + strings.Join(problems, "\n  - ") + s.alsoChanged()
		if s.noAccount(ctx) {
			text += "\nThe panel has no account yet. For a link to create one all the same, run: sudo simple-panel user add LOGIN"
		}
		return errors.New(text)
	}
	var gate, emergency string
	if !s.record.NoGate && (first || !s.gateHasPassword()) {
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
	next.ShownKey = keyID(s.recoveryKey)
	return s.save(next)
}

// noAccount reports whether nobody has an account of the panel. If it cannot be asked, that is what is wrong, and the errors say so.
func (s *Setup) noAccount(ctx context.Context) bool {
	list, err := s.asPanel(ctx, "accounts")
	return err == nil && !slices.ContainsFunc(strings.Split(list, "\n")[1:], func(line string) bool { return !strings.Contains(line, " not yet, ") }) // that has only a link
}

// changes returns what the owner has changed since the setup, see Run.
func (s *Setup) changes() []string {
	var changes []string
	for _, key := range slices.Sorted(maps.Keys(s.named)) {
		changes = append(changes, s.named[key])
	}
	return changes
}

// alsoChanged is what an error says about changes, "" if there are none.
func (s *Setup) alsoChanged() string {
	if len(s.named) == 0 {
		return ""
	}
	return "\nSomebody has also changed this, which the setup leaves as it is:\n  - " + strings.Join(s.changes(), "\n  - ")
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
	urls, hosts := s.panelURLs(), s.hosts()
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	if len(s.named) == 0 {
		line("\nThe server is ready.\n")
	} else {
		line("\nThe server is ready, except for:\n")
		for _, change := range s.changes() {
			line("  - %s", change)
		}
		line("")
	}
	line("THE PANEL")
	for _, url := range urls {
		line("  Address:       %s/", url)
	}
	if advice := s.urlAdvice(); advice != "" {
		line("                 %s", advice)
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
	present, err := s.rules(ctx)
	if err != nil {
		return "", err
	}
	limit := webLimit(present, "443/tcp") // the list at the top has it, see firewall
	if !s.record.NoGate {
		line("  User name:     %s", strings.Join(s.gateUsers(), " or "))
	}
	restricted, err := s.exists(allowList)
	if err != nil {
		return "", err
	}
	switch {
	case s.record.NoGate && !restricted && limit == "":
		line("                 Everybody can reach its sign-in. To let only some addresses in: sudo simple-panel access allow ADDRESS")
	case s.record.NoGate:
	case gate != "":
		line("  Password:      %s", gate)
		if s.record.Finished {
			line("                 This is a new one: there was no password any more in %s.", gatePasswords)
		}
	default:
		line("  Password:      it is not stored in clear text, so nobody can look it up. For a new one: sudo simple-panel access reset")
	}
	if token != "" {
		label := "First account:"
		for _, url := range urls { // the domain may not point to the server yet
			line("  %-14s %s/setup/%s", label, url, token)
			label = ""
		}
		line("                 This link works once, for 30 minutes. For a new one, run: sudo simple-panel setup")
	}

	line("\nTHE SERVER")
	port := ""
	if ports := conf.Ports(); ports[0] != 22 {
		port = fmt.Sprintf(" -p %d", ports[0])
	}
	label := "Administrator:"
	for _, host := range hosts { // the domain may not lead to the server yet, or to a proxy
		line("  %-14s ssh%s %s@%s", label, port, s.record.AdminUser, host)
		label = ""
	}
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
		if own, err := s.sshConfig(ctx, s.record.AdminUser); err != nil {
			return "", err
		} else if own.Passwords() && (s.record.AdminUser != "root" || own.Setting("permitrootlogin") == "yes") {
			line("                 It also works over SSH, until you have run: sudo simple-panel ssh confirm")
		}
	}
	showsKey := keyID(s.recoveryKey) != s.record.ShownKey // also if a run that made it has failed
	if showsKey {
		line("\nBACKUPS")
		line("  Every night, in /var/backups/simple-panel on this server, and kept %s.", s.backupsKept)
		line("  Recovery key:  %s", s.recoveryKey)
		line("                 Nobody can read a backup without it. Keep it somewhere else than on this server:")
		line("                 if the server is lost, you need it to get your sites back.")
		line("  Backups on this server do not help if its disk breaks. To have them elsewhere too, on S3 or SFTP, run:")
		line("                 sudo simple-panel backup setup")
	}
	var once []string // what nobody can look up any more
	if gate != "" {
		once = append(once, "the password in front of the panel")
	}
	if emergency != "" {
		once = append(once, "the emergency password")
	}
	if showsKey {
		once = append(once, "the recovery key")
	}
	if n := len(once); n > 0 {
		last := once[n-1]
		if n > 1 {
			last = strings.Join(once[:n-1], ", ") + " and " + last
		}
		line("\nSave this now, it is only shown once: %s.", last)
	}
	if conf.Passwords() {
		what := "This turns off passwords for SSH"
		if s.record.AdminUser != "root" {
			what += ", and logins of root"
		}
		line("\nYOU CAN ALSO")
		line("  have SSH accept only keys, so that nobody gets in who guesses a password. Log in with your key in a new terminal, with the command above, and run:")
		line("                 sudo simple-panel ssh confirm")
		line("  %s.", what)
	}
	return b.String(), nil
}
