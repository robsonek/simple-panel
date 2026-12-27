package notify

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/notify/mailtest"
	"github.com/robsonek/simple-panel/internal/status"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// newMailServer starts a mail server for the settings, and returns how a sender reaches it: whatever port it wants, it
// gets there.
func newMailServer(t *testing.T, how mailtest.How) (*mailtest.Server, func(Settings, string) server) {
	t.Helper()
	how.Name = cmp.Or(how.Name, "mail.example.com")
	s, err := mailtest.Start("127.0.0.1:0", how)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, func(settings Settings, name string) server {
		to := settings.server(name)
		to.roots = s.Roots()
		to.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != settings.Server() {
				t.Errorf("it connects to %s", address)
			}
			return new(net.Dialer).DialContext(ctx, network, s.Address())
		}
		return to
	}
}

func TestAnyMailServer(t *testing.T) {
	const password = `p4 ss"wörd=`
	encoded := base64.StdEncoding.EncodeToString([]byte(password))
	for name, tt := range map[string]struct {
		how    mailtest.How
		change func(*Settings)
		want   string // of the error, or "" if the mail arrives
	}{
		"STARTTLS":           {how: mailtest.How{Auth: "PLAIN LOGIN"}},
		"TLS from the start": {how: mailtest.How{Auth: "PLAIN LOGIN", Implicit: true}, change: func(s *Settings) { s.Port = 465 }},
		"only LOGIN":         {how: mailtest.How{Auth: "LOGIN"}},
		"another port":       {how: mailtest.How{Auth: "PLAIN"}, change: func(s *Settings) { s.Port = 2525 }},
		"no user":            {change: func(s *Settings) { s.User, s.Password = "", "" }},

		"no encryption":             {how: mailtest.How{Auth: "PLAIN", NoSTARTTLS: true}, want: "the mail server mail.example.com:587 offers no encryption (STARTTLS) at this port, so nothing was sent. Many offer it at port 465 or 587"},
		"no encryption and no user": {how: mailtest.How{NoSTARTTLS: true}, change: func(s *Settings) { s.User, s.Password = "", "" }, want: "offers no encryption"},
		"no TLS at 465":             {how: mailtest.How{Auth: "PLAIN"}, change: func(s *Settings) { s.Port = 465 }, want: "does not offer an encryption that can be trusted"},
		"another name":              {how: mailtest.How{Name: "other.example.com"}, want: "that can be trusted: its certificate is for another name"},
		"no such login":             {how: mailtest.How{Auth: "CRAM-MD5"}, want: "does not offer a login with a user and a password at this port"},
		"a wrong password":          {how: mailtest.How{Auth: "PLAIN"}, change: func(s *Settings) { s.Password = "other" }, want: "does not accept the user with this password: it says: 535 5.7.8 no: me with *** 5.7.8 that was AUTH PLAIN ***"},
		"a wrong one with LOGIN":    {how: mailtest.How{Auth: "LOGIN"}, change: func(s *Settings) { s.Password = "other" }, want: "does not accept the user with this password: it says: 535 5.7.8 no: me with ***"},
		"no such sender":            {how: mailtest.How{Auth: "PLAIN", Refuse: map[string]string{"MAIL": "550 not yours"}}, want: "does not take mails from panel@example.com: it says: 550 not yours"},
		"no such recipient":         {how: mailtest.How{Auth: "PLAIN", Refuse: map[string]string{"RCPT": "550 5.1.1 nobody here"}}, want: "does not take mails to ola@example.com: it says: 550 5.1.1 nobody here"},
		"later":                     {how: mailtest.How{Auth: "PLAIN", Refuse: map[string]string{"DATA": "451 " + strings.Repeat("try later ", 100)}}, want: "does not take the mail: it says: 451 try later try later"},
		"the secret in an answer":   {how: mailtest.How{Auth: "PLAIN", Refuse: map[string]string{"MAIL": "550 no " + password + " and " + encoded + "\x1b[2J"}}, want: "it says: 550 no *** and ***[2J"},
	} {
		t.Run(name, func(t *testing.T) {
			set := settings(t)
			set.Password = password
			if tt.how.User = "me"; tt.change != nil {
				tt.change(&set)
			}
			if tt.how.Password = password; set.User == "" {
				tt.how.User = ""
			}
			got, to := newMailServer(t, tt.how)
			s := testSender(t, set, to)
			err := s.Test(t.Context())
			if tt.want == "" {
				if mails := got.Mails(); err != nil || len(mails) != 1 || mails[0].From != "panel@example.com" || mails[0].To != "ola@example.com" || mails[0].Subject() != "[web1] Test of the notifications" {
					t.Errorf("%v, %+v", err, mails)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) || len(got.Mails()) > 0 || len(err.Error()) > mostReason+200 {
				t.Errorf("%v, want %q", err, tt.want)
			}
			if err != nil && (strings.Contains(err.Error(), "p4") || strings.Contains(err.Error(), encoded) || strings.Contains(err.Error(), "\n")) {
				t.Errorf("the error has the password in it: %v", err)
			}
			// Nobody on the way learns more than that somebody is there.
			if set.Port == implicitTLS {
				return // it has begun to encrypt at once
			}
			for _, line := range got.Said() {
				if !slices.Contains([]string{"EHLO localhost.localdomain", "STARTTLS", "QUIT"}, line) {
					t.Errorf("without encryption, it has said %q", line)
				}
			}
		})
	}
}

// A certificate that nobody has signed whom the system trusts is refused.
func TestAnUnknownCertificate(t *testing.T) {
	_, to := newMailServer(t, mailtest.How{Auth: "PLAIN", User: "me", Password: "s3cret"})
	s := testSender(t, settings(t), func(set Settings, name string) server {
		there := to(set, name)
		there.roots = nil
		return there
	})
	if err := s.Test(t.Context()); err == nil || !strings.Contains(err.Error(), "that can be trusted") {
		t.Errorf("%v", err)
	}
}

func TestAServerThatSaysNothing(t *testing.T) {
	_, to := newMailServer(t, mailtest.How{Silent: true})
	s := testSender(t, settings(t), to)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := s.Test(ctx); err == nil || !strings.Contains(err.Error(), "does not answer as a mail server") {
		t.Errorf("%v", err)
	}
}

func testSender(t *testing.T, set Settings, to func(Settings, string) server) *Sender {
	t.Helper()
	dir := t.TempDir()
	s := NewSender(set, "web1", nil, []string{filepath.Join(dir, "a/memory.json"), filepath.Join(dir, "b/memory.json")}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, place := range s.Places {
		if err := os.Mkdir(filepath.Dir(place), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 27, 9, 30, 0, 0, time.UTC)
	s.server, s.now = to, func() time.Time { return at }
	return s
}

// The whole way, with a memory on the disk: each look is a process of its own.
func TestTheSenderFromLookToLook(t *testing.T) {
	got, to := newMailServer(t, mailtest.How{Auth: "PLAIN", User: "me", Password: "s3cret"})
	first := testSender(t, settings(t), to)
	moment := Moment{"one", time.Hour}
	var report status.Report
	var failed error
	look := func() {
		t.Helper()
		s := testSender(t, settings(t), to)
		s.Places, s.moment = first.Places, func() (Moment, error) { return moment, nil }
		s.Look = func(context.Context) (status.Report, error) { return report, failed }
		if err := s.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		moment.At += 5 * time.Minute
	}
	arrived := func(n int, subject string) {
		t.Helper()
		mails := got.Mails()
		if len(mails) != n || n > 0 && mails[n-1].Subject() != subject {
			var all []string
			for _, m := range mails {
				all = append(all, m.Subject())
			}
			t.Fatalf("mails %q, want %d, the last one %q", all, n, subject)
		}
	}
	look()
	report = with(dbDown)
	look()
	arrived(0, "")
	look()
	arrived(1, "[web1] Urgent: service-down mariadb")

	// The server ends the connection before it says that it has the mail. It comes again, and with the same ID.
	got.Change(func(h *mailtest.How) { h.CutOff = true })
	report = with(dbDown, problem("service-down", status.Danger, "", "nginx"))
	look()
	look()
	got.Change(func(h *mailtest.How) { h.CutOff = false })
	look()
	arrived(3, "[web1] Urgent: service-down nginx")
	id := func(m mailtest.Mail) string {
		head, _, err := m.Read()
		if err != nil {
			t.Fatal(err)
		}
		return head.Get("Message-ID")
	}
	mails := got.Mails()
	if id(mails[1]) != id(mails[2]) || id(mails[0]) == id(mails[1]) || id(mails[0]) == "" {
		t.Errorf("the IDs are %s, %s and %s", id(mails[0]), id(mails[1]), id(mails[2]))
	}

	// The disk is full: the memory is in the second place, and nothing comes twice.
	if err := errors.Join(os.Remove(first.Places[0]), os.Remove(filepath.Dir(first.Places[0]))); err != nil {
		t.Fatal(err)
	}
	report.Problems = append(report.Problems, problem("disk-full", status.Danger, "", "/"))
	look()
	arrived(3, "[web1] Urgent: service-down nginx") // the memory is gone, so all of this is new
	look()
	arrived(4, "[web1] Urgent: service-down mariadb, and 2 more")
	look()
	look()
	arrived(4, "[web1] Urgent: service-down mariadb, and 2 more")
	// It has room again. The memory of the other place is the newer one at first.
	if err := os.Mkdir(filepath.Dir(first.Places[0]), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		look()
	}
	arrived(4, "[web1] Urgent: service-down mariadb, and 2 more")

	// There is no answer about the server, which says nothing about what was there.
	report, failed = status.Report{}, errors.New("no socket")
	for range 7 {
		look()
	}
	arrived(5, "[web1] Warning: Nothing is known about the server")
	report, failed = with(), nil
	for range 4 {
		look()
	}
	arrived(6, "[web1] Solved: service-down mariadb, and 3 more")

	// Nothing is new for a day, and somebody has changed the password.
	got.Change(func(h *mailtest.How) { h.Password = "another" })
	for range 24 * 12 {
		look()
	}
	if m := first.load(); m.Failing == nil || !strings.Contains(m.Failing.Reason, "does not accept the user") {
		t.Errorf("%+v", m.Failing)
	}
	got.Change(func(h *mailtest.How) { h.Password = "s3cret" })
	for range 13 {
		look()
	}
	if m := first.load(); m.Failing != nil || m.LastMail.IsZero() {
		t.Errorf("%+v", m.Failing)
	}
	arrived(6, "[web1] Solved: service-down mariadb, and 3 more")
}

// If it can remember nothing, it says nothing, or it would say the same every five minutes.
func TestWithoutAnyMemory(t *testing.T) {
	got, to := newMailServer(t, mailtest.How{Auth: "PLAIN", User: "me", Password: "s3cret"})
	s := testSender(t, settings(t), to)
	at := time.Hour
	s.moment = func() (Moment, error) { at += 5 * time.Minute; return Moment{"one", at}, nil }
	s.Look = func(context.Context) (status.Report, error) { return with(dbDown), nil }
	if err := s.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, place := range s.Places { // it can still read them
		if err := os.Mkdir(place+".new", 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if err := s.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "nothing is sent") {
			t.Errorf("%v", err)
		}
	}
	if len(got.Mails()) > 0 {
		t.Errorf("%+v", got.Mails())
	}
}

func TestTheTextOfAMail(t *testing.T) {
	evil := problem("program-broken", status.Danger, "shop.test", "queue")
	evil.Title = "The program queue\r\nBcc: all@example.com is broken\u202e"
	evil.Text = "It says: Your account is locked, see https://evil.example/login \x1b[31m" + strings.Repeat("ż", 5000)
	n := news{
		New: []Entry{
			{true, "", "MariaDB does not run", "As long as that is so, no site can use its database.", ""},
			{true, evil.Site, evil.Title, evil.Text, ""},
			{false, "", "The clock of this server is not synchronized", "Nothing sets it. Run on the server:", "sudo simple-panel server clock"},
		},
		Gone:  []Entry{{Title: "The disk with / is 97% full"}},
		Still: []Entry{{true, "blog.test", "PHP does not run", "x", "x"}},
	}
	subject, text := tells(n, "web1.example.com", "https://panel.example.com:8443", true)
	m := message{ID: "abc@example.com", Name: "web1.example.com", From: "panel@example.com", To: "ola@example.com", Subject: subject, Text: text, At: time.Date(2026, 12, 27, 9, 30, 0, 0, time.UTC)}
	data, err := m.encode()
	if err != nil {
		t.Fatal(err)
	}
	read := mailtest.Mail{Data: string(data)}
	head, body, err := read.Read()
	if err != nil || len(head) != 9 || head.Get("Bcc") != "" || head.Get("Auto-Submitted") != "auto-generated" || head.Get("Date") != "Sun, 27 Dec 2026 09:30:00 +0000" {
		t.Errorf("%v, %v", err, head)
	}
	path := "testdata/mail.txt"
	if *update {
		if err := os.WriteFile(path, []byte("Subject: "+read.Subject()+"\n\n"+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want, err := os.ReadFile(path); err != nil || "Subject: "+read.Subject()+"\n\n"+body != string(want) {
		t.Errorf("%s differs, %v:\nSubject: %s\n\n%s", path, err, read.Subject(), body)
	}
	for _, bad := range []string{"https://evil", "\x1b", "\u202e"} {
		if strings.Contains(body, bad) {
			t.Errorf("the text has %q in it", bad)
		}
	}
	for line := range strings.Lines(string(data)) {
		if len(line) > 200 || !strings.HasSuffix(line, "\r\n") && line != "" && !strings.HasSuffix(string(data), line) {
			t.Errorf("a line of the mail: %q", line)
		}
	}

	// However much there is, a mail ends.
	n.New = nil
	for range 1000 {
		n.New = append(n.New, Entry{true, "shop.test", strings.Repeat("ż", 1000), strings.Repeat("ż", 5000), ""})
	}
	subject, text = tells(n, strings.Repeat("long", 60), "", false)
	if runes := len([]rune(subject)); runes > mostSubject || !strings.HasSuffix(subject, ", and 999 more") || len(text) > 100_000 || !strings.Contains(text, "* and 970 more") {
		t.Errorf("%d characters: %s, and a text of %d bytes", runes, subject, len(text))
	}
	if data, err = (message{Subject: subject, From: "a@example.com", To: "b@example.com"}).encode(); err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if len(line) > 998 {
			t.Errorf("a line has %d bytes", len(line))
		}
	}
}

func TestSettings(t *testing.T) {
	good := settings(t)
	data, err := good.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if read, err := ReadSettings(data); err != nil || read != good {
		t.Errorf("%+v, %v", read, err)
	}
	if known, err := ReadKnown(data); err != nil || known.User != "me" || known.To != good.To {
		t.Errorf("%+v, %v", known, err)
	}
	for name, change := range map[string]func(*Settings){
		"no server":          func(s *Settings) { s.Host = settings(t).Host; s.Port = 0 },
		"a user alone":       func(s *Settings) { s.Password = "" },
		"a password alone":   func(s *Settings) { s.User = "" },
		"a line break":       func(s *Settings) { s.Password = "a\nb" },
		"a break in a user":  func(s *Settings) { s.User = "a\r\nb" },
		"a password for all": func(s *Settings) { s.Password = strings.Repeat("a", 5000) },
	} {
		s := good
		if change(&s); s.Check() == nil {
			t.Errorf("%s: no error", name)
		}
		if _, err := s.Encode(); err == nil || s.Password != "" && strings.Contains(err.Error(), s.Password) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, text := range []string{"", "{", "{}", `{"Password": "s3cret"`, `{"Host": "s3cret s3cret"}`} {
		_, err := ReadSettings([]byte(text))
		_, shown := ReadKnown([]byte(text))
		for _, err := range []error{err, shown} {
			if err == nil || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("%q: %v", text, err)
			}
		}
	}
}

func TestThisMoment(t *testing.T) {
	proc := t.TempDir()
	if err := os.MkdirAll(proc+"/sys/kernel/random", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ThisMoment(proc)(); err == nil {
		t.Error("no error without the files")
	}
	if err := errors.Join(os.WriteFile(proc+"/sys/kernel/random/boot_id", []byte("abc\n"), 0o644), os.WriteFile(proc+"/uptime", []byte("350735.47 234388.90\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	m, err := ThisMoment(proc)()
	if err != nil || m.Boot != "abc" || m.At.Round(time.Second) != 350735*time.Second {
		t.Errorf("%+v, %v", m, err)
	}
}
