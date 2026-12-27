package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const notifyUsage = `usage: simple-panel notify setup [FLAGS]   send a mail when something needs you, and when it is over
       simple-panel notify show            say where the mails go, and whether they arrive
       simple-panel notify test            send a test mail
       simple-panel notify off             end the mails, and delete the password

notify setup asks for what is missing. It sends a test mail first, and saves nothing if the
mail server does not take that. You can run it again to change something. It takes from flags:
  --smtp-host NAME       the mail server of your provider, for example smtp.example.com
  --smtp-port N          587 unless you change it, or 465
  --smtp-user NAME       usually the whole e-mail address; "" if the server asks for none
  --password-file FILE   the password on its first line; - reads it from the standard input
  --from ADDRESS         who the mails are from; the user, if that is an address
  --to ADDRESS           who gets them
  --non-interactive      do not ask`

func notifyCommand(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, notifyUsage)
		return 2
	}
	var f notifyFlags
	do := map[string]func(notifier, context.Context) error{
		"setup": func(n notifier, ctx context.Context) error { return n.setUp(ctx, f, stdin) },
		"show":  notifier.show, "test": notifier.test, "off": notifier.off,
	}[args[0]]
	var err error
	switch {
	case do == nil:
		fmt.Fprintln(stderr, notifyUsage)
		return 2
	case args[0] == "setup":
		flags := flag.NewFlagSet("simple-panel notify setup", flag.ContinueOnError)
		flags.SetOutput(stderr)
		flags.Usage = func() { fmt.Fprintln(stderr, notifyUsage) }
		f, err = parseNotify(args[1:], flags)
	case len(args) > 1:
		err = fmt.Errorf("unexpected argument %q", args[1])
	}
	if err != nil {
		if !errors.Is(err, errShown) {
			fmt.Fprintf(stderr, "simple-panel notify %s: %v\n%s\n", args[0], err, notifyUsage)
		}
		return 2
	}
	run := func(ctx context.Context) error {
		return do(notifier{a: operations.New(sysrun.Exec{}), run: sysrun.Exec{}, unit: "/usr/lib/systemd/system/" + notify.Service, out: stdout}, ctx)
	}
	if args[0] != "show" {
		run = alone(run)
	}
	return asRoot(ctx, "notify "+args[0], stderr, run)
}

// notifier is what the commands about notifications work with.
type notifier struct {
	a interface { // the agent
		NotifySettings() (notify.Settings, bool, error)
		SetUpNotify(ctx context.Context, s notify.Settings) error
		EndNotify(ctx context.Context) (was bool, err error)
		NotifyStatus(ctx context.Context) (api.NotifyStatus, error)
		PanelEmail() string
	}
	q    *asker
	run  sysrun.Runner
	unit string // the file with the sandbox of the sender
	out  io.Writer
}

// notifyFlags are what "notify setup" was told. What is nil was not.
type notifyFlags struct {
	host, user, passwordFile *string
	port                     *int
	from, to                 *ident.Email
	nonInteractive           bool
}

func parseNotify(args []string, flags *flag.FlagSet) (f notifyFlags, err error) {
	text := func(s string) (string, error) { return s, nil }
	flags.Func("smtp-host", "", given(&f.host, func(s string) (string, error) { return s, checkHost(s) }))
	flags.Func("smtp-port", "", given(&f.port, parsePort))
	flags.Func("smtp-user", "", given(&f.user, func(s string) (string, error) { return s, notify.CheckUser(s) }))
	flags.Func("password-file", "", given(&f.passwordFile, text))
	flags.Func("from", "", given(&f.from, ident.ParseEmail))
	flags.Func("to", "", given(&f.to, ident.ParseEmail))
	flags.BoolVar(&f.nonInteractive, "non-interactive", false, "")
	return f, parseFlags(flags, args)
}

func checkHost(s string) error {
	_, err := ident.ParseDomain(s)
	return err
}

func parsePort(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, errors.New("this is not a port")
	}
	return n, nil
}

// orEmpty lets an answer be empty, which stands for what is suggested.
func orEmpty(suggested string, check func(string) error) func(string) error {
	return func(s string) error {
		if s == "" && suggested != "" {
			return nil
		}
		return check(s)
	}
}

func suggesting(question, suggested string) string {
	if suggested == "" {
		return question
	}
	return question + " Leave it empty for " + suggested + "."
}

// firstLineOf returns the first line of a file with a password, or of the standard input.
func firstLineOf(path string, stdin io.Reader) (string, error) {
	in := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		in = f
	}
	data, err := io.ReadAll(io.LimitReader(in, 64<<10))
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(string(data), "\n")
	if line = strings.TrimSuffix(line, "\r"); line == "" {
		return "", errors.New("the first line for the password is empty")
	}
	return line, notify.CheckPassword(line)
}

// ask fills in the settings: from the flags, from those that there are, or from the answers of whoever runs this.
func (n notifier) ask(ctx context.Context, f notifyFlags, stdin io.Reader) (s notify.Settings, err error) {
	before, there, err := n.a.NotifySettings()
	if err != nil {
		if !there {
			return s, err
		}
		fmt.Fprintf(n.out, "The present settings cannot be used, so they are all asked for: %v\n", err)
		before = notify.Settings{}
	}
	q := n.q
	if q == nil {
		q = &asker{ctx: ctx, forbidden: f.nonInteractive}
		defer q.close()
	}
	// one returns what a flag says. Otherwise it asks, or takes what is suggested if nobody is to be asked.
	one := func(flag *string, name, question, suggested string, check func(string) error) (string, error) {
		switch {
		case flag != nil:
			return *flag, nil
		case f.nonInteractive && suggested != "":
			return suggested, nil
		case f.nonInteractive:
			return "", fmt.Errorf("--non-interactive needs %s", name)
		}
		answer, err := q.answer(suggesting(question, suggested), orEmpty(suggested, check))
		return cmp.Or(answer, suggested), err
	}
	host := ""
	if before.Host != (ident.Domain{}) {
		host = before.Host.String()
	}
	if host, err = one(f.host, "--smtp-host", "Mail server (SMTP) of your mail provider, for example smtp.example.com", host, checkHost); err != nil {
		return s, err
	}
	if s.Host, err = ident.ParseDomain(host); err != nil {
		return s, err
	}
	var port *string
	if f.port != nil {
		port = new(strconv.Itoa(*f.port))
	}
	text, err := one(port, "--smtp-port", "Its port. Many have 587, some 465.", strconv.Itoa(cmp.Or(before.Port, notify.DefaultPort)), func(s string) error { _, err := parsePort(s); return err })
	if err != nil {
		return s, err
	}
	if s.Port, err = parsePort(text); err != nil {
		return s, err
	}
	switch {
	case f.user != nil:
		s.User = *f.user
	case f.nonInteractive:
		s.User = before.User
	default:
		question := "User there, usually the whole e-mail address."
		if before.User == "" {
			question += " Leave it empty if the server asks for none."
		}
		if s.User, err = q.answer(suggesting(question, before.User), notify.CheckUser); err != nil {
			return s, err
		}
		s.User = cmp.Or(s.User, before.User)
	}
	if s.Password, err = n.password(q, f, stdin, s, before); err != nil {
		return s, err
	}
	from := addressOr(ident.Email{}, s.User)
	if s.User == before.User { // another one may not send from the address of the earlier one
		from = addressOr(before.From, s.User)
	}
	for _, address := range []struct {
		to                        *ident.Email
		flag                      *ident.Email
		name, question, suggested string
	}{
		{&s.From, f.from, "--from", "Sender of the mails, an address that your provider lets you use.", from},
		{&s.To, f.to, "--to", "Who gets the mails? Best somebody with a mailbox that does not depend on this server.", addressOr(before.To, n.a.PanelEmail())},
	} {
		if address.flag != nil {
			*address.to = *address.flag
			continue
		}
		text, err := one(nil, address.name, address.question, address.suggested, func(s string) error { _, err := ident.ParseEmail(s); return err })
		if err != nil {
			return s, err
		}
		if *address.to, err = ident.ParseEmail(text); err != nil {
			return s, err
		}
	}
	return s, s.Check()
}

// addressOr returns an address as a text, or another text if there is none and that is one.
func addressOr(address ident.Email, other string) string {
	if address != (ident.Email{}) {
		return address.String()
	}
	if _, err := ident.ParseEmail(other); err != nil {
		return ""
	}
	return other
}

// password never gives the present one to another server or another user.
func (n notifier) password(q *asker, f notifyFlags, stdin io.Reader, s, before notify.Settings) (string, error) {
	keeps := before.Password != "" && s.Host == before.Host && s.User == before.User
	switch {
	case f.passwordFile != nil:
		return firstLineOf(*f.passwordFile, stdin)
	case s.User == "":
		return "", nil
	case f.nonInteractive && keeps:
		return before.Password, nil
	case f.nonInteractive:
		return "", errors.New("--non-interactive needs --password-file for this server and this user")
	}
	question, check := "Password.", func(s string) error { return errors.Join(notEmpty(s), notify.CheckPassword(s)) }
	if keeps {
		question, check = "Password. Leave it empty to keep the present one.", notify.CheckPassword
	}
	answer, err := q.secret(question, check)
	if keeps {
		answer = cmp.Or(answer, before.Password)
	}
	return answer, err
}

// notOfSandbox are the settings of the unit of the sender that say something else than what it may do.
var notOfSandbox = []string{"Type", "LoadCredential", "ExecStart", "TimeoutStartSec", "RuntimeDirectory", "RuntimeDirectoryMode", "RuntimeDirectoryPreserve"}

// sandbox reads what the sender may do from its unit, as options of systemd-run. So the test mail finds out whether it
// can be sent from in there.
func (n notifier) sandbox() ([]string, error) {
	data, err := os.ReadFile(n.unit)
	if err != nil {
		return nil, err
	}
	var options []string
	section := ""
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		key, _, setting := strings.Cut(line, "=")
		switch {
		case strings.HasPrefix(line, "["):
			section = line
		case section == "[Service]" && setting && !strings.HasPrefix(line, "#") && !slices.Contains(notOfSandbox, key):
			options = append(options, "--property="+line)
		}
	}
	if !slices.Contains(options, "--property=User="+notify.User) {
		return nil, fmt.Errorf("%s is not that of this version; install the package again", n.unit)
	}
	return options, nil
}

// try sends a test mail in the way that the others go: from the sandbox of the sender, which gets the settings on its
// standard input.
func (n notifier) try(ctx context.Context, s notify.Settings) error {
	data, err := s.Encode()
	if err != nil {
		return err
	}
	options, err := n.sandbox()
	if err != nil {
		return err
	}
	fmt.Fprintf(n.out, "Sending a test mail to %s through %s ...\n", s.To, s.Server())
	args := append([]string{"--quiet", "--pipe", "--wait", "--collect"}, options...)
	_, err = n.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/systemd-run", Args: append(args, "--", "/usr/bin/simple-panel", notify.Command, notify.Test), Stdin: strings.NewReader(string(data))})
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok {
		if said := status.Line(exit.Stderr); said != "" {
			return errors.New(said)
		}
	}
	return err
}

const lookForIt = "The mail server has taken it. Look whether it has arrived, also among the spam: if it is there, tell your mail program that it is none."

func (n notifier) setUp(ctx context.Context, f notifyFlags, stdin io.Reader) error {
	s, err := n.ask(ctx, f, stdin)
	if err != nil {
		return err
	}
	if err := n.try(ctx, s); err != nil {
		return fmt.Errorf("%w. Nothing was changed", err)
	}
	if err := n.a.SetUpNotify(ctx, s); err != nil {
		return err
	}
	fmt.Fprintf(n.out, "%s\n\nFrom now on, %s gets a mail when something needs you, and when it is over. What there is already comes within half an hour.\n"+
		"If the whole server is down, no mail comes. To notice that, have another computer look at it: the documentation of simple-panel status says how.\n", lookForIt, s.To)
	setup.Audit(ctx, n.run, n.out, "notify.setup", s.To.String()+" through "+s.Server())
	return nil
}

var errNoNotify = errors.New("this server sends no mails. To have it send them, run: sudo simple-panel notify setup")

func (n notifier) test(ctx context.Context) error {
	s, there, err := n.a.NotifySettings()
	if err != nil {
		return err
	}
	if !there {
		return errNoNotify
	}
	if err := n.try(ctx, s); err != nil {
		return err
	}
	fmt.Fprintln(n.out, lookForIt)
	// What waits because of an error goes out now. The sender takes the settings for others once they are saved again.
	if state, err := n.a.NotifyStatus(ctx); err != nil || state.Failing != "" {
		return errors.Join(err, n.a.SetUpNotify(ctx, s))
	}
	return nil
}

func (n notifier) off(ctx context.Context) error {
	was, err := n.a.EndNotify(ctx)
	if err != nil {
		return err
	}
	if !was {
		return errNoNotify
	}
	fmt.Fprintln(n.out, "This server sends no mails any more, and has deleted the password. If nothing else needs that, delete it at your provider as well.")
	setup.Audit(ctx, n.run, n.out, "notify.off", "")
	return nil
}

func (n notifier) show(ctx context.Context) error {
	s, err := n.a.NotifyStatus(ctx)
	if err != nil {
		return err
	}
	switch {
	case !s.On:
		return errNoNotify
	case s.Broken:
		return errors.New("the settings cannot be read. Enter them again with: sudo simple-panel notify setup")
	}
	user := cmp.Or(s.User, "none")
	last := "none yet"
	if !s.LastMail.IsZero() {
		last = s.LastMail.UTC().Format("2 Jan 2006, 15:04 UTC")
	}
	fmt.Fprintf(n.out, "To:         %s\nFrom:       %s\nServer:     %s\nUser:       %s\nLast mail:  %s\n", s.To, s.From, s.Server, user, last)
	if s.Limited {
		fmt.Fprintln(n.out, "\nAs many mails as one day may have went out. Until some of them are older than a day, only urgent ones go out, and the first one about each site.")
	}
	if s.Stopped {
		return errors.New("nobody looks for problems, so no mail comes. Turn that on again with: sudo systemctl enable " + notify.Timer + "; sudo systemctl restart " + notify.Timer)
	}
	if s.Failing != "" {
		return fmt.Errorf("since %s, nothing can be sent: %s. The next attempt comes by itself. To try it now, run: sudo simple-panel notify test", s.Since.UTC().Format("2 Jan 2006, 15:04 UTC"), s.Failing)
	}
	return nil
}

const (
	// lookLimit is how long the sender waits for a report: others can be before it.
	lookLimit = time.Minute
	// notifyLimit is for a whole look with its mail. The unit has a longer one.
	notifyLimit = 3 * time.Minute
)

// notifySend is the sender. Its unit runs it as a user of its own, with the settings as a credential, and "test" gets
// them on the standard input from the commands of root.
func notifySend(ctx context.Context, uid int, args []string, stdin io.Reader, stderr io.Writer) int {
	log := slog.New(slog.NewTextHandler(stderr, nil))
	test := len(args) == 1 && args[0] == notify.Test
	if len(args) > 0 && !test {
		fmt.Fprintf(stderr, "usage: simple-panel %s [%s]\n", notify.Command, notify.Test)
		return 2
	}
	if uid == 0 {
		fmt.Fprintf(stderr, "%s: refusing to run as root\n", notify.Command)
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, notifyLimit)
	defer cancel()
	in := stdin
	if !test {
		f, err := os.Open(filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), notify.SettingsName))
		if err != nil {
			log.Error("there are no settings", "error", err)
			return 1
		}
		defer f.Close()
		in = f
	}
	data, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err != nil {
		log.Error("cannot read the settings", "error", err)
		return 1
	}
	settings, err := notify.ReadSettings(data)
	if err != nil {
		log.Error("cannot use the settings", "error", err)
		return 1
	}
	// Port 53 is for a name server whose answer is too long for UDP.
	if err := notify.OnlyPorts(settings.Port, 53); err != nil {
		log.Warn("the sender could connect to more than the mail server", "error", err)
	}
	name, err := os.Hostname()
	if err != nil {
		name = "this server"
	}
	look := statusClient{socket: notify.LookSocket, about: status.AboutServer, limit: lookLimit, pause: siteStatusPause}
	s := notify.NewSender(settings, name, look.ask, []string{notify.MemoryPath, notify.SpareMemoryPath}, log)
	if test {
		if err := s.Test(ctx); err != nil {
			fmt.Fprintln(stderr, err) // for whoever has asked, not for the journal
			return 1
		}
		return 0
	}
	if err := s.Run(ctx); err != nil {
		log.Error("this look has come to nothing", "error", err)
		return 1
	}
	return 0
}
