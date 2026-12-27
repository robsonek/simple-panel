package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const mailCanary = "canary of the mail server"

// mailAgent is what the agent keeps about the mails.
type mailAgent struct {
	settings *notify.Settings
	broken   error
	status   api.NotifyStatus
	saved    int
	ended    bool
}

func (a *mailAgent) NotifySettings() (notify.Settings, bool, error) {
	if a.settings == nil {
		return notify.Settings{}, a.broken != nil, a.broken
	}
	return *a.settings, true, nil
}

func (a *mailAgent) SetUpNotify(_ context.Context, s notify.Settings) error {
	a.settings, a.broken, a.saved = &s, nil, a.saved+1
	return nil
}

func (a *mailAgent) EndNotify(context.Context) (bool, error) {
	was := a.settings != nil
	a.settings, a.ended = nil, was
	return was, nil
}

func (a *mailAgent) NotifyStatus(context.Context) (api.NotifyStatus, error) { return a.status, nil }
func (a *mailAgent) PanelEmail() string                                     { return "admin@example.com" }

// mails is a notifier whose test mails arrive unless refuses says why not.
type mails struct {
	notifier
	agent   *mailAgent
	fake    *sysruntest.Fake
	out     bytes.Buffer
	refuses string
}

func newMails(t *testing.T) *mails {
	t.Helper()
	m := &mails{agent: &mailAgent{}}
	m.fake = &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		args := strings.Join(c.Args, " ")
		if c.Path != "/usr/bin/systemd-run" || !strings.HasPrefix(args, "--quiet --pipe --wait --collect --property=") || !strings.HasSuffix(args, " -- /usr/bin/simple-panel notify-send test") {
			t.Errorf("%+v", c)
		}
		if options, err := m.sandbox(); err != nil || !strings.Contains(args, " "+strings.Join(options, " ")+" -- ") {
			t.Errorf("the test mail is not in the sandbox: %v, %s", err, args)
		}
		if m.refuses != "" {
			return sysrun.Result{}, &sysrun.ExitError{Code: 1, Stderr: m.refuses + "\n"}
		}
		return sysrun.Result{}, nil
	}}
	m.notifier = notifier{a: m.agent, run: m.fake, unit: "../../packaging/" + notify.Service, out: &m.out}
	return m
}

// setsUp runs "notify setup" with these flags. answers, if there are any, are what somebody types.
func (m *mails) setsUp(t *testing.T, stdin string, answers []string, args ...string) error {
	t.Helper()
	m.out.Reset()
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	f, err := parseNotify(args, flags)
	if err != nil {
		return err
	}
	m.q = nil
	if answers != nil {
		screen, err := os.Create(filepath.Join(t.TempDir(), "screen"))
		if err != nil {
			t.Fatal(err)
		}
		defer screen.Close()
		m.q = &asker{ctx: t.Context(), tty: screen, in: bufio.NewReader(strings.NewReader(strings.Join(answers, "\n") + "\n")), hide: func(*os.File) (func(), error) { return func() {}, nil }}
	}
	return m.setUp(t.Context(), f, strings.NewReader(stdin))
}

func mailTo(t *testing.T, text string) ident.Email {
	t.Helper()
	e, err := ident.ParseEmail(text)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestNotifySetup(t *testing.T) {
	m := newMails(t)
	host, err := ident.ParseDomain("smtp.example.com")
	if err != nil {
		t.Fatal(err)
	}
	wants := func(want notify.Settings) {
		t.Helper()
		if m.agent.settings == nil || *m.agent.settings != want {
			t.Errorf("%+v, want %+v", m.agent.settings, want)
		}
		if strings.Contains(m.out.String(), mailCanary) {
			t.Errorf("the password is on the screen: %s", m.out.String())
		}
	}
	// Somebody answers the questions. The user is the sender unless he says something else.
	if err := m.setsUp(t, "", []string{"nonsense", "smtp.example.com", "", "me@example.com", mailCanary, "", "ola@example.com"}); err != nil {
		t.Fatal(err)
	}
	want := notify.Settings{Host: host, Port: 587, User: "me@example.com", Password: mailCanary, From: mailTo(t, "me@example.com"), To: mailTo(t, "ola@example.com")}
	wants(want)
	if calls := m.fake.Calls(); len(calls) != 1 || !strings.Contains(calls[0].Stdin, mailCanary) {
		t.Errorf("%d calls", len(calls))
	}
	// Again: everything is suggested, and only one thing changes.
	if err := m.setsUp(t, "", []string{"", "465", "", "", "", ""}); err != nil {
		t.Fatal(err)
	}
	want.Port = 465
	wants(want)
	// Another server or another user never gets the present password.
	if err := m.setsUp(t, "", []string{"other.example.com", "", "", "", "the other", "", ""}); err != nil { // the first answer for the password is none
		t.Fatal(err)
	}
	if got := m.agent.settings; got.Host.String() != "other.example.com" || got.Password != "the other" {
		t.Errorf("%+v", got)
	}

	// A script.
	m = newMails(t)
	script := []string{"--non-interactive", "--smtp-host", "smtp.example.com", "--smtp-user", "me@example.com", "--password-file", "-", "--to", "ola@example.com"}
	if err := m.setsUp(t, mailCanary+"\r\nmore\n", nil, script...); err != nil {
		t.Fatal(err)
	}
	want.Port = 587
	wants(want)
	if err := m.setsUp(t, "", nil, "--non-interactive", "--to", "jan@example.com"); err != nil {
		t.Fatal(err)
	}
	want.To = mailTo(t, "jan@example.com")
	wants(want)
	for name, args := range map[string][]string{
		"another server": {"--smtp-host", "other.example.com"},
		"another user":   {"--smtp-user", "jan"},
	} {
		if err := m.setsUp(t, "", nil, append([]string{"--non-interactive"}, args...)...); err == nil || !strings.Contains(err.Error(), "--password-file") {
			t.Errorf("%s: %v", name, err)
		}
	}
	wants(want)
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte("from a file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.setsUp(t, "", nil, "--non-interactive", "--smtp-host", "other.example.com", "--password-file", file); err != nil || m.agent.settings.Password != "from a file" {
		t.Errorf("%v", err)
	}
	// The sender stays as long as the user is the same.
	if err := m.setsUp(t, "", nil, "--non-interactive", "--from", "panel@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := m.setsUp(t, "", nil, "--non-interactive", "--smtp-port", "2525"); err != nil || m.agent.settings.From != mailTo(t, "panel@example.com") {
		t.Errorf("%v, %+v", err, m.agent.settings)
	}
	if err := m.setsUp(t, "a", nil, "--non-interactive", "--smtp-user", "jan@example.com", "--password-file", "-"); err != nil || m.agent.settings.From != mailTo(t, "jan@example.com") {
		t.Errorf("%v, %+v", err, m.agent.settings)
	}
	if err := m.setsUp(t, "a", nil, "--non-interactive", "--smtp-user", "key", "--password-file", "-"); err == nil || !strings.Contains(err.Error(), "needs --from") {
		t.Errorf("%v", err)
	}
	// Without a user there is no password either.
	if err := m.setsUp(t, "", nil, "--non-interactive", "--smtp-user", "", "--from", "panel@example.com"); err != nil || m.agent.settings.Password != "" || m.agent.settings.User != "" {
		t.Errorf("%v, %+v", err, m.agent.settings)
	}

	// Nothing to suggest, or nothing that makes sense.
	for name, tt := range map[string]struct {
		stdin, want string
		args        []string
	}{
		"no server":           {"", "needs --smtp-host", []string{"--non-interactive"}},
		"no password":         {"", "needs --password-file", []string{"--non-interactive", "--smtp-host", "a.example.com", "--smtp-user", "x"}},
		"no sender":           {"a", "needs --from", []string{"--non-interactive", "--smtp-host", "a.example.com", "--smtp-user", "x", "--password-file", "-"}},
		"an empty password":   {"\nx", "is empty", []string{"--non-interactive", "--smtp-host", "a.example.com", "--smtp-user", "x", "--password-file", "-"}},
		"an odd password":     {"a\x00b", "nobody can type", []string{"--non-interactive", "--smtp-host", "a.example.com", "--smtp-user", "x", "--password-file", "-"}},
		"a wrong port":        {"", "wrong flags", []string{"--smtp-port", "0"}},
		"a wrong name":        {"", "wrong flags", []string{"--smtp-host", "a b"}},
		"a wrong address":     {"", "wrong flags", []string{"--to", "x"}},
		"the password itself": {"", "wrong flags", []string{"--password", "x"}},
	} {
		m := newMails(t)
		if err := m.setsUp(t, tt.stdin, nil, tt.args...); err == nil || !strings.Contains(err.Error(), tt.want) || m.agent.saved != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The address of the setup gets the mails if nobody says something else.
	m = newMails(t)
	if err := m.setsUp(t, "a", nil, "--non-interactive", "--smtp-host", "a.example.com", "--smtp-user", "x@example.com", "--password-file", "-"); err != nil || m.agent.settings.To.String() != "admin@example.com" {
		t.Errorf("%v", err)
	}
}

// If the test mail does not go out, everything is as before.
func TestNotifySetupThatFails(t *testing.T) {
	m := newMails(t)
	m.refuses = "the mail server smtp.example.com:587 does not accept the user with this password: it says: 535 no"
	err := m.setsUp(t, mailCanary, nil, "--non-interactive", "--smtp-host", "smtp.example.com", "--smtp-user", "me@example.com", "--password-file", "-")
	if err == nil || err.Error() != m.refuses+". Nothing was changed" || m.agent.saved != 0 {
		t.Errorf("%v, saved %d times", err, m.agent.saved)
	}
	// Settings that are broken can be entered again.
	m = newMails(t)
	m.agent.broken = errors.New("cannot be read")
	if err := m.setsUp(t, "a", nil, "--non-interactive", "--smtp-host", "a.example.com", "--smtp-user", "x@example.com", "--password-file", "-"); err != nil || m.agent.saved != 1 {
		t.Errorf("%v", err)
	}
}

func TestTheOtherCommandsAboutMails(t *testing.T) {
	m := newMails(t)
	for name, do := range map[string]func(context.Context) error{"test": m.test, "show": m.show, "off": m.notifier.off} {
		if err := do(t.Context()); !errors.Is(err, errNoNotify) {
			t.Errorf("%s without settings: %v", name, err)
		}
	}
	m.agent.settings = &notify.Settings{Password: mailCanary, Port: 465, From: mailTo(t, "a@example.com"), To: mailTo(t, "b@example.com"), User: "a"}
	m.agent.settings.Host, _ = ident.ParseDomain("smtp.example.com")
	if err := m.test(t.Context()); err != nil || m.agent.saved != 0 {
		t.Errorf("%v, saved %d times", err, m.agent.saved)
	}
	// What has waited because of an error goes out now.
	m.agent.status.Failing = "no"
	if err := m.test(t.Context()); err != nil || m.agent.saved != 1 {
		t.Errorf("%v, saved %d times", err, m.agent.saved)
	}
	m.refuses = "it says no"
	if err := m.test(t.Context()); err == nil || err.Error() != "it says no" || m.agent.saved != 1 {
		t.Errorf("%v, saved %d times", err, m.agent.saved)
	}

	at := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	good := api.NotifyStatus{On: true, Server: "smtp.example.com:465", User: "a", From: "a@example.com", To: "b@example.com", LastMail: at}
	for name, tt := range map[string]struct {
		change       func(*api.NotifyStatus)
		says, failed string
	}{
		"well":     {func(*api.NotifyStatus) {}, "To:         b@example.com\nFrom:       a@example.com\nServer:     smtp.example.com:465\nUser:       a\nLast mail:  27 Dec 2026, 09:00 UTC\n", ""},
		"new":      {func(s *api.NotifyStatus) { s.LastMail, s.User = time.Time{}, "" }, "User:       none\nLast mail:  none yet\n", ""},
		"stopped":  {func(s *api.NotifyStatus) { s.Stopped = true }, "To:", "nobody looks for problems"},
		"failing":  {func(s *api.NotifyStatus) { s.Failing, s.Since = "it says no", at }, "To:", "since 27 Dec 2026, 09:00 UTC, nothing can be sent: it says no. "},
		"too many": {func(s *api.NotifyStatus) { s.Limited = true }, "only urgent ones go out, and the first one about each site", ""},
		"broken":   {func(s *api.NotifyStatus) { *s = api.NotifyStatus{On: true, Broken: true} }, "", "Enter them again"},
	} {
		m.out.Reset()
		m.agent.status = good
		tt.change(&m.agent.status)
		if err := m.show(t.Context()); (err == nil) != (tt.failed == "") || err != nil && !strings.Contains(err.Error(), tt.failed) || !strings.Contains(m.out.String(), tt.says) {
			t.Errorf("%s: %v\n%s", name, err, m.out.String())
		}
	}
	if err := m.notifier.off(t.Context()); err != nil || !m.agent.ended {
		t.Errorf("%v", err)
	}
	for _, c := range m.fake.Calls() {
		if strings.Contains(strings.Join(append(c.Args, c.Env...), " "), mailCanary) {
			t.Errorf("an argument has the password in it: %+v", c)
		}
	}
}

// The test mail has the sandbox of the sender, line by line, and the settings nowhere but on its standard input.
func TestTheTestMailHasTheSandboxOfTheSender(t *testing.T) {
	m := newMails(t)
	options, err := m.sandbox()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"User=simple-panel-notify", "NoNewPrivileges=yes", "ProtectSystem=strict", "SocketBindDeny=any", "LimitCORE=0", "SystemCallFilter=~@privileged @resources io_uring_setup io_uring_enter io_uring_register", "CapabilityBoundingSet="} {
		if !slices.Contains(options, "--property="+want) {
			t.Errorf("no %s in %q", want, options)
		}
	}
	for _, option := range options {
		if strings.Contains(option, "Credential=") || strings.Contains(option, "ExecStart") || strings.Contains(option, "#") || strings.Contains(option, "Type=") {
			t.Errorf("%s is not about the sandbox", option)
		}
	}
	m.unit = filepath.Join(t.TempDir(), "none")
	if err := m.try(t.Context(), notify.Settings{}); err == nil {
		t.Error("without the unit, a mail went out")
	}
	if err := os.WriteFile(m.unit, []byte("[Service]\nUser=root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.sandbox(); err == nil {
		t.Error("another unit is taken for that of the sender")
	}
}

func TestNotifySend(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", t.TempDir())
	for name, tt := range map[string]struct {
		uid   int
		args  []string
		stdin string
		code  int
		says  string
	}{
		"as root":           {0, nil, "", 1, "refusing to run as root"},
		"another word":      {991, []string{"x"}, "", 2, "usage:"},
		"no settings":       {991, nil, "", 1, "there are no settings"},
		"a test with none":  {991, []string{"test"}, `{"Password": "` + mailCanary + `"`, 1, "cannot be read"},
		"settings for none": {991, []string{"test"}, `{"Password": "` + mailCanary + `"}`, 1, "the name of the mail server is missing"},
	} {
		var stderr bytes.Buffer
		if code := notifySend(t.Context(), tt.uid, tt.args, strings.NewReader(tt.stdin), &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.says) || strings.Contains(stderr.String(), mailCanary) {
			t.Errorf("%s: exit %d, %s", name, code, stderr.String())
		}
	}
}

func TestNotifyArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"x"}, {"off", "now"}, {"show", "--json"}, {"setup", "x"}} {
		var stderr bytes.Buffer
		if code := notifyCommand(t.Context(), args, nil, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: simple-panel notify setup") {
			t.Errorf("%q: exit %d, %s", args, code, stderr.String())
		}
	}
}
