package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/setup"
)

const adminKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUXMSOKz6vfnEt3hYZDPUmHmxsRTTFi+/dt6ffZ6lz admin@laptop"

// terminal types lines and records what it is asked.
type terminal struct {
	io.Reader
	bytes.Buffer
}

func (t *terminal) Read(p []byte) (int, error) { return t.Reader.Read(p) }
func (t *terminal) Close() error               { return nil }

func typed(lines ...string) (*terminal, func() (io.ReadWriteCloser, error)) {
	t := &terminal{Reader: strings.NewReader(strings.Join(lines, "\n") + "\n")}
	return t, func() (io.ReadWriteCloser, error) { return t, nil }
}

func noTerminal() (io.ReadWriteCloser, error) { return nil, errors.New("no such device") }

func collect(t *testing.T, earlier *setup.Answers, terminal func() (io.ReadWriteCloser, error), args ...string) (setup.Answers, error) {
	t.Helper()
	return collectFrom(t, admin{name: "admin"}, earlier, terminal, args...)
}

func collectFrom(t *testing.T, who admin, earlier *setup.Answers, terminal func() (io.ReadWriteCloser, error), args ...string) (setup.Answers, error) {
	t.Helper()
	o, err := parseSetup(args, io.Discard)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return o.answers(t.Context(), earlier, who, terminal)
}

func describe(a setup.Answers) string {
	return a.Domain.String() + "|" + a.Email + "|" + a.AdminUser + "|" + a.AdminKey.String()
}

// Without the record of the setup, nginx still has the domain, and a script goes on with that one.
func TestSetupWithoutQuestionsKeepsTheDomain(t *testing.T) {
	domain, err := parsePanelDomain("panel.example.com")
	if err != nil {
		t.Fatal(err)
	}
	none, _ := parsePanelDomain("")
	for _, tt := range []struct {
		args  []string
		had   ident.Domain
		lost  bool
		want  string
		fails bool
	}{
		{[]string{"--non-interactive"}, domain, true, "panel.example.com", false},
		{[]string{"--non-interactive"}, none, true, "", true},
		{[]string{"--non-interactive", "--domain", ""}, none, true, "", false},
		{[]string{"--non-interactive", "--domain", "new.example.com"}, domain, true, "new.example.com", false},
		{[]string{"--non-interactive"}, none, false, "", false}, // the first setup
		{nil, domain, true, "", false},                          // it asks
	} {
		o, err := parseSetup(tt.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		o, err = o.withLost(tt.had, tt.lost)
		got := ""
		if o.domain != nil {
			got = o.domain.String()
		}
		if got != tt.want || (err != nil) != tt.fails {
			t.Errorf("%q, had %q, lost %v: %q, %v", tt.args, tt.had, tt.lost, got, err)
		}
	}
}

func TestSetupAsksForWhatTheFlagsLeaveOut(t *testing.T) {
	const all = "panel.example.com|a@example.com|admin|" + adminKey
	flags := []string{"--email", "a@example.com", "--admin-key", adminKey}
	for _, tt := range []struct {
		name  string
		args  []string
		lines []string
		want  string
		asked int
	}{
		{"all by terminal", nil, []string{"panel.example.com", "a@example.com", adminKey}, all, 3},
		{"mistakes", nil, []string{"https://panel.example.com", "panel.example.com", "", "a@", "a@example.com", "ssh-rsa x", adminKey}, all, 7},
		{"no domain", nil, []string{"", "a@example.com", adminKey}, "|a@example.com|admin|" + adminKey, 3},
		{"only the domain", flags, []string{"Panel.Example.com."}, all, 1},
		{"all by flags", append(flags, "--domain", "panel.example.com"), nil, all, 0},
		{"domain left out by a flag", append(flags, "--domain", ""), nil, "|a@example.com|admin|" + adminKey, 0},
	} {
		term, open := typed(tt.lines...)
		if tt.asked == 0 {
			open = noTerminal
		}
		got, err := collect(t, nil, open, tt.args...)
		if err != nil || describe(got) != tt.want {
			t.Errorf("%s: %s, %v, want %s", tt.name, describe(got), err, tt.want)
		}
		if n := strings.Count(term.String(), ": "); tt.asked > 0 && strings.Count(term.String(), "> ") != tt.asked {
			t.Errorf("%s: asked %d times, want %d:\n%s", tt.name, n, tt.asked, term.String())
		}
	}
	_, open := typed("panel.example.com")
	if _, err := collect(t, nil, open); err == nil {
		t.Error("the end of the input was not reported")
	}
	if _, err := collect(t, nil, noTerminal); err == nil || !strings.Contains(err.Error(), "--non-interactive") {
		t.Errorf("without a terminal: %v", err)
	}
}

func TestSetupWithoutQuestionsNamesTheMissingFlags(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want []string
	}{
		{nil, []string{"--email", "--admin-key"}},
		{[]string{"--email", "a@example.com"}, []string{"--admin-key"}},
		{[]string{"--admin-key", adminKey}, []string{"--email"}},
	} {
		_, err := collect(t, nil, noTerminal, append(tt.args, "--non-interactive")...)
		if err == nil || !strings.HasSuffix(err.Error(), "missing: "+strings.Join(tt.want, ", ")) {
			t.Errorf("%v: %v", tt.args, err)
		}
	}
	got, err := collect(t, nil, noTerminal, "--non-interactive", "--email", "a@example.com", "--admin-key", adminKey)
	if err != nil || describe(got) != "|a@example.com|admin|"+adminKey {
		t.Errorf("%s, %v", describe(got), err)
	}
}

// Somebody who can log in already is not asked for his key.
func TestSetupAsksForNoKeyThatIsThere(t *testing.T) {
	who := admin{"eve", true}
	got, err := collectFrom(t, who, nil, noTerminal, "--non-interactive", "--email", "a@example.com")
	if err != nil || describe(got) != "|a@example.com|eve|" {
		t.Errorf("%s, %v", describe(got), err)
	}
	term, open := typed("panel.example.com", "a@example.com")
	if got, err := collectFrom(t, who, nil, open); err != nil || describe(got) != "panel.example.com|a@example.com|eve|" || strings.Contains(term.String(), "SSH") {
		t.Errorf("%s, %v\n%s", describe(got), err, term.String())
	}
	if got, err := collectFrom(t, who, nil, noTerminal, "--non-interactive", "--email", "a@example.com", "--admin-key", adminKey); err != nil || got.AdminKey.String() != adminKey {
		t.Errorf("another one: %s, %v", describe(got), err)
	}
}

func TestSetupRemembersEarlierAnswers(t *testing.T) {
	first, err := collect(t, nil, noTerminal, "--domain", "panel.example.com", "--email", "a@example.com", "--admin-key", adminKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--non-interactive"}} {
		if got, err := collect(t, &first, noTerminal, args...); err != nil || got != first {
			t.Errorf("%v: %s, %v", args, describe(got), err)
		}
	}
	// His key is not that of whoever comes after him.
	if got, err := collectFrom(t, admin{"eve", true}, &first, noTerminal, "--non-interactive"); err != nil || describe(got) != "panel.example.com|a@example.com|eve|" {
		t.Errorf("somebody else: %s, %v", describe(got), err)
	}
	if _, err := collectFrom(t, admin{name: "eve"}, &first, noTerminal, "--non-interactive"); err == nil || !strings.HasSuffix(err.Error(), "missing: --admin-key") {
		t.Errorf("somebody else without a key: %v", err)
	}
	got, err := collect(t, &first, noTerminal, "--domain", "", "--email", "b@example.com")
	if err != nil || describe(got) != "|b@example.com|admin|"+adminKey {
		t.Errorf("%s, %v", describe(got), err)
	}
}

func TestSetupRejectsWrongFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--domain", "https://x.example.com"}, {"--domain", "192.0.2.1"}, {"--email", "x"}, {"--email", ""}, {"--admin-key", "x"},
		{"--admin-key", "-----BEGIN OPENSSH PRIVATE KEY-----"}, {"--admin-user", "bob"}, {"--nonsense"}, {"extra"},
	} {
		var stderr bytes.Buffer
		if _, err := parseSetup(args, &stderr); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

func TestRootCommandsRefuseOtherUsers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	for _, args := range [][]string{
		{"setup", "--non-interactive", "--email", "a@example.com", "--admin-key", adminKey},
		{"ssh", "confirm"}, {"access", "reset"}, {"access", "off"}, {"access", "allow", "192.0.2.1"}, {"access", "allow", "--any"}, {"user", "reset", "bob"},
		{"user", "add", "bob"}, {"user", "delete", "bob"}, {"user", "list"},
		{"domain", "panel.example.com"}, {"email", "a@example.com"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(args, strings.NewReader(""), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "as root") {
			t.Errorf("%v: %d %s", args, code, &stderr)
		}
	}
}

func TestRootCommandsCheckTheirArguments(t *testing.T) {
	for _, args := range [][]string{
		{"ssh"}, {"ssh", "x"}, {"ssh", "confirm", "x"}, {"access"}, {"access", "x"}, {"access", "reset", "x"}, {"access", "off", "x"},
		{"access", "allow"}, {"access", "allow", "--any", "192.0.2.1"}, {"access", "allow", "x"}, {"access", "allow", "0.0.0.0/0"},
		{"user"}, {"user", "reset"}, {"user", "reset", ""}, {"user", "reset", "a", "b"}, {"user", "x", "a"}, {"user", "add"}, {"user", "add", ""}, {"user", "delete"}, {"user", "list", "a"}, {"setup", "x"},
		{"email"}, {"email", "x"}, {"domain"}, {"domain", ""}, {"domain", "https://panel.example.com"}, {"domain", "192.0.2.1"}, {"domain", "a.example.com", "b.example.com"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(args, strings.NewReader(""), &stdout, &stderr); code != 2 || stderr.Len() == 0 {
			t.Errorf("%v: %d %s", args, code, &stderr)
		}
	}
}

// Ctrl-C at a question. Nothing ends the read from the terminal.
func TestSetupStopsAtAQuestion(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	o, err := parseSetup(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	asked := make(chan struct{})
	tty := &silentTerminal{Reader: r, asked: asked}
	go func() { <-asked; cancel() }()
	if _, err := o.answers(ctx, nil, admin{name: "admin"}, func() (io.ReadWriteCloser, error) { return tty, nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

type silentTerminal struct {
	io.Reader
	asked chan struct{}
	once  sync.Once
}

func (t *silentTerminal) Write(p []byte) (int, error) {
	t.once.Do(func() { close(t.asked) })
	return len(p), nil
}
func (*silentTerminal) Close() error { return nil }

func TestInterruptionIsPlain(t *testing.T) {
	for err, want := range map[error]string{
		context.Canceled: "interrupted",
		fmt.Errorf("%w\nRun it again", context.Canceled):           "interrupted\nRun it again",
		fmt.Errorf("install nginx: %w\nRun it", context.Canceled):  "interrupted: install nginx\nRun it",
		fmt.Errorf("a: %w", fmt.Errorf("b: %w", context.Canceled)): "interrupted: a: b",
	} {
		if got := interruption(err); got != want {
			t.Errorf("%v: %q", err, got)
		}
	}
}
