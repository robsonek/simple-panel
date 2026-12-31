package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// setupOptions are the flags of "simple-panel setup". Those that were not given
// are nil.
type setupOptions struct {
	domain         *ident.Domain // unset for no domain
	email          *string
	adminKey       *ident.SSHKey
	nonInteractive bool
}

// given makes the parser of a flag that keeps its value in dst.
func given[T any](dst **T, parse func(string) (T, error)) func(string) error {
	return func(s string) error {
		v, err := parse(s)
		if err != nil {
			return err
		}
		*dst = &v
		return nil
	}
}

// parsePanelDomain also accepts nothing: then the panel only has an address.
func parsePanelDomain(s string) (ident.Domain, error) {
	if strings.TrimSpace(s) == "" {
		return ident.Domain{}, nil
	}
	domain, err := ident.ParseDomain(s)
	if err == nil && len(domain.String()) > api.MaxSiteDomain { // for its certificate
		err = fmt.Errorf("the domain of the panel can have at most %d characters", api.MaxSiteDomain)
	}
	return domain, err
}

func parseSetup(args []string, stderr io.Writer) (setupOptions, error) {
	var o setupOptions
	flags := flag.NewFlagSet("simple-panel setup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Func("domain", "the panel answers at `NAME`, or only at the address of the server if empty", given(&o.domain, parsePanelDomain))
	flags.Func("email", "`address` for messages of Let's Encrypt", given(&o.email, setup.ParseEmail))
	flags.Func("admin-key", "public SSH `key` for whoever starts this, as in a .pub file, if he has none on the server yet", given(&o.adminKey, ident.ParseSSHKey))
	flags.BoolVar(&o.nonInteractive, "non-interactive", false, "do not ask for missing values")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() > 0 {
		err := fmt.Errorf("unexpected argument %q", flags.Arg(0))
		fmt.Fprintln(stderr, err)
		return o, err
	}
	return o, nil
}

// admin is who the administrator is, and whether SSH lets him in with a key already.
type admin struct {
	name   string
	hasKey bool
}

// answers completes the flags with those of an earlier run, which may be nil, and
// with what the user types.
func (o setupOptions) answers(ctx context.Context, earlier *setup.Answers, who admin, terminal func() (io.ReadWriteCloser, error)) (setup.Answers, error) {
	return untilStopped(ctx, func() (setup.Answers, error) { return o.ask(earlier, who, terminal) })
}

// untilStopped waits for what somebody types, or for the end of ctx. Reading from the terminal
// goes on then until the program ends, because nothing else would stop it.
func untilStopped[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type result struct {
		answer T
		err    error
	}
	done := make(chan result, 1)
	go func() {
		answer, err := read()
		done <- result{answer, err}
	}()
	select {
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	case r := <-done:
		return r.answer, r.err
	}
}

func (o setupOptions) ask(earlier *setup.Answers, who admin, terminal func() (io.ReadWriteCloser, error)) (setup.Answers, error) {
	a := setup.Answers{AdminUser: who.name}
	if earlier != nil {
		a = *earlier
		if a.AdminUser != who.name {
			a.AdminUser, a.AdminKey = who.name, ident.SSHKey{}
		}
	}
	if o.domain != nil {
		a.Domain = *o.domain
	}
	if o.email != nil {
		a.Email = *o.email
	}
	if o.adminKey != nil {
		a.AdminKey = *o.adminKey
	}
	askDomain := earlier == nil && o.domain == nil
	var missing []string
	if a.Email == "" {
		missing = append(missing, "--email")
	}
	needsKey := a.AdminKey == (ident.SSHKey{}) && !who.hasKey
	if needsKey {
		missing = append(missing, "--admin-key")
	}
	if o.nonInteractive {
		if len(missing) > 0 {
			return a, fmt.Errorf("these flags are missing: %s", strings.Join(missing, ", "))
		}
		return a, nil
	}
	if !askDomain && len(missing) == 0 {
		return a, nil
	}

	// Not stdin: that may be the installer, piped into a shell.
	tty, err := terminal()
	if err != nil {
		return a, fmt.Errorf("there is no terminal to ask questions on; use --non-interactive with --domain, --email and --admin-key: %w", err)
	}
	defer tty.Close()
	in := bufio.NewReader(tty)
	if askDomain {
		if a.Domain, err = ask(in, tty, "Domain of the panel, for example panel.example.com. No site can have this domain, so do not enter one that is to have a site, such as example.com. Leave it empty to use the address of the server.", parsePanelDomain); err != nil {
			return a, err
		}
	}
	if a.Email == "" {
		if a.Email, err = ask(in, tty, "E-mail address, for messages of Let's Encrypt about certificates.", setup.ParseEmail); err != nil {
			return a, err
		}
	}
	if needsKey {
		a.AdminKey, err = ask(in, tty, "Your public SSH key, the line in a file such as ~/.ssh/id_ed25519.pub on your computer. SSH has none yet with which "+who.name+" can log in.", ident.ParseSSHKey)
	}
	return a, err
}

// withLost takes the domain that the panel had if the record of an earlier setup is gone: a script does not read that it has to say it again.
func (o setupOptions) withLost(domain ident.Domain, lost bool) (setupOptions, error) {
	if !lost || !o.nonInteractive || o.domain != nil {
		return o, nil
	}
	if domain == (ident.Domain{}) {
		return o, errors.New("nothing says any more which domain the panel had. Add --domain NAME, or --domain \"\" if it had none. Nothing was changed")
	}
	o.domain = &domain
	return o, nil
}

// ask repeats a question until the answer is valid.
func ask[T any](in *bufio.Reader, out io.Writer, question string, parse func(string) (T, error)) (T, error) {
	fmt.Fprintf(out, "\n%s\n", question)
	for {
		fmt.Fprint(out, "> ")
		line, err := in.ReadString('\n')
		if err != nil {
			var none T
			return none, fmt.Errorf("read the answer: %w", err)
		}
		value, err := parse(strings.TrimRight(line, "\r\n"))
		if err == nil {
			return value, nil
		}
		fmt.Fprintf(out, "%v\n", err)
	}
}

func openTerminal() (io.ReadWriteCloser, error) { return os.OpenFile("/dev/tty", os.O_RDWR, 0) }

// setupServer prepares the server for the panel.
func setupServer(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parseSetup(args, stderr)
	if err != nil {
		return 2 // the reason has been printed
	}
	return asRoot(ctx, "setup", stderr, alone(func(ctx context.Context) error {
		s := setup.New(sysrun.Exec{}, stdout)
		if err := s.Check(ctx); err != nil {
			return err
		}
		name, hasKey, err := s.Administrator(ctx)
		if err != nil {
			return err
		}
		if o, err = o.withLost(s.LostRecord()); err != nil {
			return err
		}
		answers, err := o.answers(ctx, s.Earlier(), admin{name, hasKey}, openTerminal)
		if err != nil {
			return err
		}
		if err := s.Run(ctx, answers); err != nil {
			return fmt.Errorf("%w\nRun \"sudo simple-panel setup\" again to continue", err)
		}
		return nil
	}))
}

// alone makes a command refuse to run while another one changes the server.
func alone(command func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := setup.Lock(); err != nil {
			return err
		}
		return command(ctx)
	}
}

// asRoot runs a command that only root may use and prints its error. A signal
// ends its context, and a second one the program.
func asRoot(ctx context.Context, name string, stderr io.Writer, command func(context.Context) error) int {
	if os.Geteuid() != 0 {
		fmt.Fprintf(stderr, "simple-panel %s: run this as root, for example with sudo\n", name)
		return 1
	}
	// A terminal that is gone must not end the program in the middle of a change.
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	defer context.AfterFunc(ctx, func() {
		stop()
		text := "\nStopping."
		if name == "setup" || name == "backup restore" || name == "run-updates" { // the only ones that install packages
			text += " A package installation that has begun is finished first."
		}
		fmt.Fprintln(stderr, text)
	})()
	if err := command(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			err = errors.New(interruption(err))
		}
		fmt.Fprintf(stderr, "simple-panel %s: %v\n", name, err)
		return 1
	}
	return 0
}

// asRootQuietly is asRoot for what changes nothing that a signal could leave half done.
func asRootQuietly(name string, stderr io.Writer, command func() error) int {
	err := errors.New("run this as root, for example with sudo")
	if os.Geteuid() == 0 {
		err = command()
	}
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel %s: %v\n", name, err)
		return 1
	}
	return 0
}

// interruption is err for whoever has pressed Ctrl-C, without what package context calls that.
func interruption(err error) string {
	text := strings.ReplaceAll(err.Error(), ": "+context.Canceled.Error(), "")
	if rest, only := strings.CutPrefix(text, context.Canceled.Error()); only {
		return "interrupted" + rest
	}
	return "interrupted: " + text
}
