package agent

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

const (
	ours      = telemetryLine + "\n"
	debian    = "127.0.0.1\tlocalhost\n::1\t\tlocalhost ip6-localhost ip6-loopback\n"
	setupDone = `{"Finished": true}`
)

func TestTheLineInTheHostsFile(t *testing.T) {
	for name, tt := range map[string]struct {
		hosts string
		// theirs: somebody else has a line for the name, so nothing is added.
		theirs bool
	}{
		"empty":                     {hosts: ""},
		"Debian":                    {hosts: debian},
		"no line break at the end":  {hosts: "127.0.0.1 localhost"},
		"only a line break":         {hosts: "\n"},
		"CRLF":                      {hosts: "127.0.0.1 localhost\r\n\r\n10.0.0.1 db\r\n"},
		"not UTF-8":                 {hosts: "# \xff\xfe\x00\n127.0.0.1 localhost\n"},
		"in a comment":              {hosts: "# 0.0.0.0 telemetry.sury.org\n127.0.0.1 localhost # not telemetry.sury.org\n"},
		"our line in a comment":     {hosts: "# " + ours},
		"part of another name":      {hosts: "10.0.0.1 my-telemetry.sury.org telemetry.sury.org.example.com packages.sury.org\n"},
		"without an address":        {hosts: "telemetry.sury.org\n"},
		"another address":           {hosts: debian + "192.0.2.7 telemetry.sury.org\n", theirs: true},
		"the same address":          {hosts: "0.0.0.0 telemetry.sury.org\n" + debian, theirs: true},
		"with a comment of his":     {hosts: "0.0.0.0 telemetry.sury.org # not by simple-panel: mine\n", theirs: true},
		"IPv6":                      {hosts: "::\ttelemetry.sury.org", theirs: true},
		"within a longer line":      {hosts: "0.0.0.0 ads.example.com telemetry.sury.org x.example.com # list\n", theirs: true},
		"in capitals":               {hosts: "0.0.0.0 Telemetry.SURY.org\r\n", theirs: true},
		"twice":                     {hosts: "0.0.0.0 telemetry.sury.org\n:: telemetry.sury.org\n", theirs: true},
		"our line with a name more": {hosts: strings.Replace(ours, " #", " ads.example.com #", 1), theirs: true},
		"our line with another address": {
			hosts: strings.Replace(ours, "0.0.0.0", "192.0.2.7", 1), theirs: true},
	} {
		s := newServer(t)
		s.write(SetupPath, setupDone)
		s.write(hostsPath, tt.hosts)
		s.FollowTelemetry(t.Context())
		want := ours + tt.hosts
		if tt.theirs {
			want = tt.hosts
		}
		if got := s.read(hostsPath); got != want {
			t.Errorf("%s: blocked: %q, want %q", name, got, want)
		}
		s.FollowTelemetry(t.Context())
		if got := s.read(hostsPath); got != want {
			t.Errorf("%s: blocked again: %q, want %q", name, got, want)
		}
		if err := s.AllowTelemetry(t.Context(), func(string) {}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := s.read(hostsPath); got != tt.hosts {
			t.Errorf("%s: allowed: %q, want %q", name, got, tt.hosts)
		}
	}
}

// Somebody can have moved the line, copied it or given the file other line breaks, and another
// version can word its comment in another way.
func TestTheLineIsFoundAgain(t *testing.T) {
	for name, tt := range map[string]struct{ before, after string }{
		"at the end":             {debian + ours, debian},
		"at the end, unfinished": {debian + telemetryLine, debian},
		"twice":                  {ours + debian + ours, debian},
		"CRLF":                   {telemetryLine + "\r\n127.0.0.1 localhost\r\n", "127.0.0.1 localhost\r\n"},
		"indented, in capitals":  {"  0.0.0.0\tTELEMETRY.sury.org\t#simple-panel: something else\n" + debian, debian},
		"next to that of others": {ours + "192.0.2.7 telemetry.sury.org\n", "192.0.2.7 telemetry.sury.org\n"},
	} {
		s := newServer(t)
		s.write(SetupPath, setupDone)
		s.write(hostsPath, tt.before)
		if s.FollowTelemetry(t.Context()); s.read(hostsPath) != tt.before {
			t.Errorf("%s: blocked: %q", name, s.read(hostsPath))
		}
		if err := s.AllowTelemetry(t.Context(), func(string) {}); err != nil || s.read(hostsPath) != tt.after {
			t.Errorf("%s: allowed: %q, %v, want %q", name, s.read(hostsPath), err, tt.after)
		}
	}
}

// The purge has to find the same lines, when this program is gone.
func TestThePurgeKnowsTheSameLine(t *testing.T) {
	script, err := os.ReadFile("../../packaging/postrm")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "'"+telemetryPattern+"'") {
		t.Errorf("packaging/postrm does not look for %s", telemetryPattern)
	}
}

func TestTheHostsFileKeepsItsModeAndOwner(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, setupDone)
	s.write(hostsPath, debian)
	if err := os.Chmod(s.at(hostsPath), 0o640); err != nil {
		t.Fatal(err)
	}
	// Those of the file count, and not those of root.
	s.owner = func(int, int) (int, int) { t.Error("asked for an owner"); return -1, -1 }
	s.FollowTelemetry(t.Context())
	info, err := os.Stat(s.at(hostsPath))
	if err != nil || info.Mode() != 0o640 || s.read(hostsPath) != ours+debian {
		t.Errorf("%v %v %q", info.Mode(), err, s.read(hostsPath))
	}
}

func TestWithoutAHostsFile(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, setupDone)
	s.FollowTelemetry(t.Context())
	if info, err := os.Stat(s.at(hostsPath)); err != nil || info.Mode() != 0o644 || s.read(hostsPath) != ours {
		t.Errorf("%v %v", info, err)
	}
}

// What cannot be replaced in one step is left alone, and nobody fails because of it.
func TestAHostsFileThatIsLeftAlone(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(s *server)
		want    string
	}{
		"link": {func(s *server) {
			s.write("/etc/hosts.real", debian)
			if err := os.Symlink("hosts.real", s.at(hostsPath)); err != nil {
				s.t.Fatal(err)
			}
		}, "is a link"},
		"dangling link": {func(s *server) {
			if err := os.Symlink("nowhere", s.at(hostsPath)); err != nil {
				s.t.Fatal(err)
			}
		}, "is a link"},
		"hard link": {func(s *server) {
			s.write("/etc/hosts.real", debian)
			if err := os.Link(s.at("/etc/hosts.real"), s.at(hostsPath)); err != nil {
				s.t.Fatal(err)
			}
		}, "has another name"},
		"directory": {func(s *server) {
			if err := os.Mkdir(s.at(hostsPath), 0o755); err != nil {
				s.t.Fatal(err)
			}
		}, "is not a file"},
		"FIFO": {func(s *server) {
			if err := syscall.Mkfifo(s.at(hostsPath), 0o644); err != nil {
				s.t.Fatal(err)
			}
		}, "is not a file"},
		"read-only directory": {func(s *server) {
			if os.Getuid() == 0 {
				s.t.Skip("root can write everywhere")
			}
			s.write(hostsPath, debian)
			if err := os.Chmod(s.at("/etc"), 0o555); err != nil {
				s.t.Fatal(err)
			}
			s.t.Cleanup(func() { os.Chmod(s.at("/etc"), 0o755) })
		}, "cannot be changed"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			s.write(SetupPath, setupDone)
			tt.prepare(s)
			before := listing(t, s.at("/etc"))
			log := captureLog(t)
			s.FollowTelemetry(t.Context())
			s.FollowTelemetry(t.Context()) // says it once
			if got := log.String(); strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, tt.want) {
				t.Errorf("log: %s", got)
			}
			var said []string
			SetUpTelemetry(t.Context(), s.root, s.owner, true, func(m string) { said = append(said, m) })
			if len(said) != 1 || !strings.Contains(said[0], tt.want) {
				t.Errorf("the setup says %q", said)
			}
			if err := s.BlockTelemetry(t.Context(), func(string) {}); err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), telemetryLine) {
				t.Errorf("block: %v", err)
			}
			if after := listing(t, s.at("/etc")); !slices.Equal(after, before) {
				t.Errorf("changed: %q, then %q", before, after)
			}
			said = nil
			if err := s.ShowTelemetry(t.Context(), func(m string) { said = append(said, m) }); err == nil && !strings.Contains(strings.Join(said, "\n"), "can leave") {
				t.Errorf("status: %q", said)
			}
		})
	}
	for err, want := range map[error]string{
		syscall.EBUSY: "is a mount", syscall.EPERM: "cannot be changed", syscall.EROFS: "cannot be changed", syscall.ENOSPC: "no space",
	} {
		wrapped := fmt.Errorf("write: %w", &fs.PathError{Op: "rename", Path: hostsPath, Err: err})
		if got := hostsProblem(wrapped); !strings.Contains(got.Error(), want) || strings.Contains(got.Error(), "write:") {
			t.Errorf("%v: %v", err, got)
		}
	}
}

// captureLog returns what is logged from now on, until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	log, previous := new(bytes.Buffer), slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return log
}

// listing returns the names, modes and contents of a directory.
func listing(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, e := range entries {
		data := []byte{}
		if e.Type().IsRegular() {
			if data, err = os.ReadFile(filepath.Join(dir, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
		list = append(list, fmt.Sprintf("%v %s %q", e.Type(), e.Name(), data))
	}
	return list
}

// The warning is another one if it is the removal of the line that fails.
func TestALineThatCannotBeRemoved(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, setupDone)
	s.write("/etc/hosts.real", ours+debian)
	if err := os.Symlink("hosts.real", s.at(hostsPath)); err != nil {
		t.Fatal(err)
	}
	if err := s.AllowTelemetry(t.Context(), func(string) {}); err == nil || !strings.Contains(err.Error(), "is a link") || !strings.Contains(err.Error(), "remove it yourself") {
		t.Errorf("allow: %v", err)
	}
	log := captureLog(t)
	s.FollowTelemetry(t.Context())
	SetUpTelemetry(t.Context(), s.root, s.owner, true, func(m string) { log.WriteString(m) })
	if got := log.String(); strings.Count(got, "although that is allowed") != 2 || s.read(hostsPath) != ours+debian {
		t.Errorf("%s", got)
	}
}

func TestTelemetryOfAServerThatIsNotSetUp(t *testing.T) {
	for _, record := range []string{"", `{"Finished": false}`} {
		s := newServer(t)
		s.write(hostsPath, debian)
		if record != "" {
			s.write(SetupPath, record)
		}
		if s.FollowTelemetry(t.Context()); s.read(hostsPath) != debian {
			t.Errorf("record %q: %q", record, s.read(hostsPath))
		}
	}
	// Whoever wants the reports can say so before the setup.
	s := newServer(t)
	s.write(hostsPath, debian)
	if err := os.RemoveAll(s.at(configDir)); err != nil {
		t.Fatal(err)
	}
	if err := s.AllowTelemetry(t.Context(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	SetUpTelemetry(t.Context(), s.root, s.owner, true, func(m string) { t.Errorf("the setup says %q", m) })
	if s.read(hostsPath) != debian {
		t.Errorf("%q", s.read(hostsPath))
	}
}

func TestSetUpTelemetrySaysWhatItDoes(t *testing.T) {
	for name, tt := range map[string]struct {
		hosts string
		first bool
		want  string
	}{
		"new server":                        {debian, true, "sudo simple-panel telemetry allow"},
		"interrupted first setup":           {ours + debian, true, "sudo simple-panel telemetry allow"},
		"later setup":                       {ours + debian, false, ""},
		"later setup, the line was missing": {debian, false, "sudo simple-panel telemetry allow"},
		"line of somebody else":             {"192.0.2.7 telemetry.sury.org\n", true, "stays as it is"},
		"line of somebody else, later":      {"192.0.2.7 telemetry.sury.org\n", false, ""},
	} {
		s := newServer(t)
		s.write(hostsPath, tt.hosts)
		var said []string
		SetUpTelemetry(t.Context(), s.root, s.owner, tt.first, func(m string) { said = append(said, m) })
		if tt.want == "" && len(said) > 0 || tt.want != "" && (len(said) != 1 || !strings.Contains(said[0], tt.want)) {
			t.Errorf("%s: %q", name, said)
		}
	}
}

func TestTheTelemetryCommands(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, setupDone)
	s.write(hostsPath, debian)
	run := func(do func(context.Context, func(string)) error, want ...string) {
		t.Helper()
		var said []string
		if err := do(t.Context(), func(m string) { said = append(said, m) }); err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(strings.Join(said, "\n"), w) {
				t.Errorf("no %q in %q", w, said)
			}
		}
	}
	show := func(ctx context.Context, p func(string)) error { return s.ShowTelemetry(ctx, p) }
	allow := func(ctx context.Context, p func(string)) error { return s.AllowTelemetry(ctx, p) }
	block := func(ctx context.Context, p func(string)) error { return s.BlockTelemetry(ctx, p) }
	const later = "next start or reload"

	run(show, "can leave", "telemetry block")
	run(block, "stay on this server", later)
	run(show, "stay on this server", "telemetry allow")
	if s.read(hostsPath) != ours+debian {
		t.Errorf("blocked: %q", s.read(hostsPath))
	}
	for range 2 {
		run(allow, "allowed", later)
		run(show, "allowed", "telemetry block")
		if s.FollowTelemetry(t.Context()); s.read(hostsPath) != debian {
			t.Errorf("allowed: %q", s.read(hostsPath))
		}
	}
	for range 2 {
		run(block, "stay on this server", later)
		if s.read(hostsPath) != ours+debian {
			t.Errorf("blocked again: %q", s.read(hostsPath))
		}
	}

	const theirs = "192.0.2.7\ttelemetry.sury.org\n"
	s.write(hostsPath, theirs)
	run(block, "somebody else", "192.0.2.7")
	run(show, "somebody else", "192.0.2.7")
	run(allow, "somebody else", "192.0.2.7")
	run(show, "somebody else", "192.0.2.7")
	if s.read(hostsPath) != theirs {
		t.Errorf("%q", s.read(hostsPath))
	}
	for _, line := range s.lines() {
		t.Errorf("a command has run %s", line)
	}
}

// A command that is killed between its two steps leaves what root wants on record, and whoever comes
// next follows that.
func TestAnInterruptedTelemetryCommand(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, setupDone)
	s.write(hostsPath, ours+debian)
	s.write(telemetryAllowed, "")
	var said []string
	if err := s.ShowTelemetry(t.Context(), func(m string) { said = append(said, m) }); err != nil || !strings.Contains(strings.Join(said, "\n"), "still") {
		t.Errorf("%q, %v", said, err)
	}
	if s.FollowTelemetry(t.Context()); s.read(hostsPath) != debian {
		t.Errorf("allowed: %q", s.read(hostsPath))
	}
	if err := os.Remove(s.at(telemetryAllowed)); err != nil {
		t.Fatal(err)
	}
	if s.FollowTelemetry(t.Context()); s.read(hostsPath) != ours+debian {
		t.Errorf("blocked: %q", s.read(hostsPath))
	}
}

func TestManyProcessesGiveOneLine(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, setupDone)
	for range 20 {
		s.write(hostsPath, debian)
		var all sync.WaitGroup
		for i := range 8 {
			all.Go(func() {
				other := New(nil)
				other.root, other.owner = s.root, s.owner
				switch i % 3 {
				case 0:
					other.FollowTelemetry(t.Context())
				case 1:
					SetUpTelemetry(t.Context(), s.root, s.owner, true, func(string) {})
				case 2:
					if err := other.BlockTelemetry(t.Context(), func(string) {}); err != nil {
						t.Error(err)
					}
				}
			})
		}
		all.Wait()
		if got := s.read(hostsPath); got != ours+debian {
			t.Fatalf("%q", got)
		}
	}
}

// Some clouds write the file anew at every start of the server.
func TestTheAgentPutsTheLineBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		s.write(SetupPath, setupDone)
		s.write(hostsPath, debian)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.FollowTelemetry(ctx)
		if s.read(hostsPath) != ours+debian {
			t.Fatalf("at the start: %q", s.read(hostsPath))
		}
		go s.KeepTelemetry(ctx)
		// At first soon: what writes the file may start later than the agent.
		for _, pause := range []time.Duration{renewAgain, renewSlowly, renewSlowly} {
			s.write(hostsPath, "127.0.0.1 new\n")
			time.Sleep(pause - time.Second)
			synctest.Wait()
			if s.read(hostsPath) != "127.0.0.1 new\n" {
				t.Fatalf("before %v: %q", pause, s.read(hostsPath))
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if s.read(hostsPath) != ours+"127.0.0.1 new\n" {
				t.Fatalf("after %v: %q", pause, s.read(hostsPath))
			}
		}
		if err := s.AllowTelemetry(ctx, func(string) {}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * renewSlowly)
		synctest.Wait()
		if s.read(hostsPath) != "127.0.0.1 new\n" {
			t.Errorf("allowed: %q", s.read(hostsPath))
		}
		cancel()
		synctest.Wait()
	})
}
