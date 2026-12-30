package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
)

const mailSecret = "canary-of-the-mail-server"

func mailSettings(t *testing.T) notify.Settings {
	t.Helper()
	to, err := ident.ParseEmail("ola@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return notify.Settings{Host: domain(t, "mail.example.com"), Port: 465, User: "me@example.com", Password: mailSecret, From: to, To: to}
}

// notifyServer is a server that sends mails, up for a hundred minutes. Its timer is on for as long as on says.
func notifyServer(t *testing.T, on time.Duration) *server {
	t.Helper()
	s := newServer(t)
	s.write("/proc/sys/kernel/random/boot_id", "one\n")
	s.write("/proc/uptime", "6000.12 900.00\n")
	if err := s.SetUpNotify(t.Context(), mailSettings(t)); err != nil {
		t.Fatal(err)
	}
	s.shown[notify.Timer] = fmt.Sprintf("ActiveEnterTimestampMonotonic=%d\n", (6000*time.Second - on).Microseconds())
	return s
}

func (s *server) remembers(path string, m notify.Memory) {
	s.t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		s.t.Fatal(err)
	}
	s.write(path, string(data))
}

func (s *server) mails() api.NotifyStatus {
	s.t.Helper()
	got, err := s.notifyStatus(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return got
}

func TestHowTheMailsGo(t *testing.T) {
	if got := newServer(t).mails(); got != (api.NotifyStatus{}) {
		t.Errorf("without settings: %+v", got)
	}
	s := notifyServer(t, time.Minute)
	if info, err := os.Stat(s.at(notify.SettingsPath)); err != nil || info.Mode() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}
	if !s.enabled[notify.Timer] || !s.running[notify.Timer] {
		t.Error("the timer is off")
	}
	want := api.NotifyStatus{On: true, Server: "mail.example.com:465", User: "me@example.com", From: "ola@example.com", To: "ola@example.com"}
	if got := s.mails(); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
	at := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	m := notify.Memory{Seq: 7, Moment: notify.Moment{Boot: "one", At: 5700 * time.Second}, LastMail: at, Failing: &notify.Failing{Reason: "it says\n\x1b[31mno", Since: at, For: 3 * time.Minute}}
	s.remembers(notify.MemoryPath, m)
	want.LastMail, want.Failing, want.Since = at, "it says [31mno", at
	if got := s.mails(); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
	// While the disk was full, it was written elsewhere.
	m.Seq, m.Failing.For, m.Sent = 8, time.Hour, make([]notify.Sent, 20)
	s.remembers(notify.SpareMemoryPath, m)
	want.Long, want.Limited = true, true
	if got := s.mails(); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
	// The file belongs to the sender. If somebody has taken that over, no page gets a text of megabytes.
	m.Seq, m.Failing.Reason = 9, strings.Repeat("ż", 1<<20)
	s.remembers(notify.MemoryPath, m)
	if got := s.mails(); len([]rune(got.Failing)) > notify.MostReason {
		t.Errorf("a reason of %d bytes", len(got.Failing))
	}
	// What the sender refuses is not shown as if all were well.
	settings := s.read(notify.SettingsPath)
	port := `"Port": 465`
	if !strings.Contains(settings, port) {
		t.Fatalf("the settings have no %s: %s", port, settings)
	}
	// The key belongs to it, because the ID before it is random and can have the same digits.
	for _, broken := range []string{"{", strings.Replace(settings, port, `"Port": 0`, 1), strings.Replace(settings, mailSecret, "", 1)} {
		s.write(notify.SettingsPath, broken)
		if got := s.mails(); got != (api.NotifyStatus{On: true, Broken: true}) {
			t.Errorf("%+v", got)
		}
	}
}

func TestNobodyLooks(t *testing.T) {
	for name, tt := range map[string]struct {
		on, looked time.Duration // so long ago, below 0 for never
		boot       string
		off, want  bool
	}{
		"it was just turned on":      {on: time.Minute, looked: -1},
		"it has never looked":        {on: 90 * time.Minute, looked: -1, want: true},
		"a moment ago":               {on: 90 * time.Minute, looked: 5 * time.Minute, boot: "one"},
		"long ago":                   {on: 95 * time.Minute, looked: 90 * time.Minute, boot: "one", want: true},
		"before the last start":      {on: 99 * time.Minute, looked: 0, boot: "zero", want: true},
		"before it, a moment ago":    {on: 3 * time.Minute, looked: 0, boot: "zero"},
		"somebody has turned it off": {on: time.Minute, looked: time.Minute, boot: "one", off: true, want: true},
	} {
		s := notifyServer(t, tt.on)
		if tt.looked >= 0 {
			s.remembers(notify.MemoryPath, notify.Memory{Seq: 1, Moment: notify.Moment{Boot: tt.boot, At: 6000*time.Second - tt.looked}})
		}
		if tt.off {
			s.running[notify.Timer] = false
		}
		if got := s.mails(); got.Stopped != tt.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestTheMailsEnd(t *testing.T) {
	s := newServer(t)
	if was, err := s.EndNotify(t.Context()); was || err != nil || len(s.lines()) > 0 {
		t.Errorf("without settings: %v, %v, %q", was, err, s.lines())
	}
	s = notifyServer(t, time.Minute)
	s.remembers(notify.MemoryPath, notify.Memory{Seq: 1})
	s.remembers(notify.SpareMemoryPath, notify.Memory{Seq: 1})
	s.running[notify.LookUnit] = true
	if was, err := s.EndNotify(t.Context()); !was || err != nil {
		t.Errorf("%v, %v", was, err)
	}
	if s.running[notify.LookUnit] {
		t.Error("somebody still listens for the reports")
	}
	for _, path := range []string{notify.SettingsPath, notify.MemoryPath, notify.SpareMemoryPath} {
		if ok, err := s.exists(path); ok || err != nil {
			t.Errorf("%s: %v, %v", path, ok, err)
		}
	}
	if s.enabled[notify.Timer] || s.running[notify.Timer] {
		t.Error("the timer is on")
	}
}

// Whatever fails on the way, the same command again comes to the end, and leaves nothing.
func TestTheEndOfTheMailsCanBeRepeated(t *testing.T) {
	for _, step := range []string{"stop " + notify.Timer, "disable " + notify.Timer, notify.MemoryPath, notify.SpareMemoryPath} {
		s := notifyServer(t, time.Minute)
		s.remembers(notify.MemoryPath, notify.Memory{Seq: 1})
		s.remembers(notify.SpareMemoryPath, notify.Memory{Seq: 1})
		fixed := func() error { delete(s.fail, step); return nil }
		if strings.HasPrefix(step, "/") { // a directory that is not empty cannot be removed like a file
			if err := errors.Join(os.Remove(s.at(step)), os.MkdirAll(s.at(step+"/x"), 0o700)); err != nil {
				t.Fatal(err)
			}
			fixed = func() error { return os.Remove(s.at(step + "/x")) }
		} else {
			s.fail[step] = "no"
		}
		for range 2 {
			if was, err := s.EndNotify(t.Context()); !was || err == nil {
				t.Errorf("%s: %v, %v", step, was, err)
			}
		}
		if err := fixed(); err != nil {
			t.Fatal(err)
		}
		if was, err := s.EndNotify(t.Context()); !was || err != nil {
			t.Errorf("%s, again: %v, %v", step, was, err)
		}
		for _, path := range []string{notify.SettingsPath, notify.MemoryPath, notify.SpareMemoryPath} {
			if ok, err := s.exists(path); ok || err != nil {
				t.Errorf("%s: %s: %v, %v", step, path, ok, err)
			}
		}
		if s.enabled[notify.Timer] || s.running[notify.Timer] {
			t.Errorf("%s: the timer is on", step)
		}
	}
}

func TestTheSetupOfTheMailsCanBeRepeated(t *testing.T) {
	for _, step := range []string{"enable " + notify.Timer, "restart " + notify.Timer, "start --no-block " + notify.Service} {
		s := newServer(t)
		s.remembers(notify.MemoryPath, notify.Memory{Seq: 1}) // left over from before
		s.fail[step] = "no"
		if err := s.SetUpNotify(t.Context(), mailSettings(t)); err == nil {
			t.Fatalf("%s: no error", step)
		}
		if ok, err := s.exists(notify.MemoryPath); ok || err != nil {
			t.Errorf("%s: what was told before the settings is still told, %v", step, err)
		}
		delete(s.fail, step)
		if err := s.SetUpNotify(t.Context(), mailSettings(t)); err != nil || !s.enabled[notify.Timer] || !s.running[notify.Timer] {
			t.Errorf("%s, again: %v", step, err)
		}
	}
	// Another password changes nothing about what was told.
	s := notifyServer(t, time.Minute)
	s.remembers(notify.MemoryPath, notify.Memory{Seq: 1})
	if err := s.SetUpNotify(t.Context(), mailSettings(t)); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.exists(notify.MemoryPath); !ok || err != nil {
		t.Errorf("%v, %v", ok, err)
	}
}

// Each time that settings are saved they have another ID, and nobody but the command and the sender sees the password.
func TestTheSettingsOfTheMails(t *testing.T) {
	s := notifyServer(t, time.Minute)
	s.write(SetupPath, `{"Domain": "panel.example.com", "Email": "admin@example.com"}`)
	if err := s.SetUpNotify(t.Context(), mailSettings(t)); err != nil {
		t.Fatal(err)
	}
	first, ok, err := s.NotifySettings()
	if first.Panel != domain(t, "panel.example.com") {
		t.Errorf("the address of the panel is %s", first.Panel)
	}
	if err != nil || !ok || first.Password != mailSecret || first.ID == "" {
		t.Errorf("%v, %v", ok, err)
	}
	if err := s.SetUpNotify(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if second, _, err := s.NotifySettings(); err != nil || second.ID == first.ID {
		t.Errorf("the same ID, %v", err)
	}
	for _, line := range s.lines() {
		if strings.Contains(line, mailSecret) {
			t.Errorf("an argument has the password in it: %s", line)
		}
	}
	if data, err := json.Marshal(s.mails()); err != nil || strings.Contains(string(data), mailSecret) {
		t.Errorf("%s, %v", data, err)
	}
	s.fail["enable "+notify.Timer] = "Unit is masked."
	if err := s.SetUpNotify(t.Context(), first); err == nil || !strings.Contains(err.Error(), "the settings are saved, but nobody looks") {
		t.Errorf("%v", err)
	}
}

// The directory belongs to the sender. If somebody has taken that over, root still reads nothing else for him.
func TestTheSenderCannotLeadTheAgent(t *testing.T) {
	for name, put := range map[string]func(path, secret string) error{
		"a link":      func(path, secret string) error { return os.Symlink(secret, path) },
		"a pipe":      func(path, _ string) error { return syscall.Mkfifo(path, 0o600) },
		"a directory": func(path, _ string) error { return os.Mkdir(path, 0o700) },
		"a huge file": func(path, _ string) error {
			return errors.Join(os.WriteFile(path, nil, 0o600), os.Truncate(path, 1<<40))
		},
		"a link to none": func(path, _ string) error { return os.Symlink("/none", path) },
	} {
		s := notifyServer(t, time.Minute)
		s.write("/root/secret", `{"Seq": 9, "Failing": {"Reason": "`+mailSecret+`"}}`)
		path := s.at(notify.MemoryPath)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), put(path, s.at("/root/secret"))); err != nil {
			t.Fatal(name, err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			if got, err := s.NotifyStatus(t.Context()); err == nil || got.Failing != "" {
				t.Errorf("%s: %+v, %v", name, got, err)
			}
		}()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Fatalf("%s: the agent waits for ever", name)
		}
	}
}
