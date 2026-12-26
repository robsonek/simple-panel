package agent

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/rpc"
)

func TestSetOvercommit(t *testing.T) {
	const fresh = overcommitIntro + overcommitLine + "\n"
	for name, tt := range map[string]struct {
		before string // of the kernel
		files  map[string]string
		want   string // of the file, "" if nothing changes
		says   string // the error, if nothing changes
	}{
		"nothing is there":             {"0", nil, fresh, ""},
		"set by hand until a restart":  {"1", nil, fresh, ""},
		"not in force yet":             {"0", map[string]string{overcommitConf: "vm.overcommit_memory=1\n"}, "vm.overcommit_memory=1\n", ""},
		"an empty file":                {"0", map[string]string{overcommitConf: "\n"}, fresh, ""},
		"turned off again in the file": {"0", map[string]string{overcommitConf: "# mine\nvm/overcommit_memory=0\nvm.swappiness = 5\n"}, "# mine\n" + overcommitLine + "\nvm.swappiness = 5\n", ""},
		"other settings in the file":   {"0", map[string]string{overcommitConf: "vm.swappiness = 5"}, "vm.swappiness = 5\n" + overcommitLine + "\n", ""},
		"an earlier file":              {"0", map[string]string{"/etc/sysctl.d/90-mine.conf": "vm.overcommit_memory = 0\n"}, fresh, ""},
		"a later file about something": {"0", map[string]string{"/usr/lib/sysctl.d/99-other.conf": "# vm.overcommit_memory = 2\nvm.overcommit_ratio = 50\n"}, fresh, ""},
		"a later file":                 {"0", map[string]string{"/etc/sysctl.d/99-mine.conf": "vm.overcommit_memory = 1\n-vm/overcommit_memory = 0\n"}, "", "/etc/sysctl.d/99-mine.conf"},
		"a later file of a package":    {"0", map[string]string{"/usr/lib/sysctl.d/99-other.conf": "vm.overcommit_memory=2\n"}, "", "/usr/lib/sysctl.d/99-other.conf"},
		"which another one replaces":   {"0", map[string]string{"/usr/lib/sysctl.d/99-other.conf": "vm.overcommit_memory=2\n", "/etc/sysctl.d/99-other.conf": ""}, fresh, ""},
		"somebody has chosen never":    {"2", nil, "", "Somebody has chosen that, so it stays"},
		"the kernel says nothing":      {"", nil, "", "it cannot be told what vm.overcommit_memory is now"},
	} {
		s := newServer(t)
		if tt.before != "" {
			s.write(overcommit.path, tt.before+"\n")
		}
		for path, content := range tt.files {
			s.write(path, content)
		}
		var out told
		changed, err := s.SetOvercommit(t.Context(), out.say)
		if tt.want == "" {
			if reported, ok := errors.AsType[*rpc.Error](err); changed || !ok || !strings.Contains(reported.Message, tt.says) || !strings.HasSuffix(reported.Message, "Nothing was changed") || s.has(overcommitConf) {
				t.Errorf("%s: %t, %v", name, changed, err)
			}
			if tt.before != "" && s.read(overcommit.path) != tt.before+"\n" {
				t.Errorf("%s: the kernel has %q", name, s.read(overcommit.path))
			}
			continue
		}
		if err != nil || !changed || s.read(overcommitConf) != tt.want || s.mode(overcommitConf) != 0o644 || strings.TrimSpace(s.read(overcommit.path)) != "1" {
			t.Errorf("%s: %t, %v, file %q, kernel %q\n%s", name, changed, err, s.read(overcommitConf), s.read(overcommit.path), out.text())
			continue
		}
		// Once more.
		out = told{}
		if changed, err := s.SetOvercommit(t.Context(), out.say); err != nil || changed || s.read(overcommitConf) != tt.want || !strings.Contains(out.text(), "already") {
			t.Errorf("%s, twice: %t, %v\n%s", name, changed, err, out.text())
		}
	}
}

func TestOvercommitThatFailsLeavesNothingBehind(t *testing.T) {
	for _, present := range []string{"", "vm.swappiness = 5\n"} {
		s := newServer(t)
		s.write(overcommit.path, "0\n")
		if present != "" {
			s.write(overcommitConf, present)
		}
		if err := os.Chmod(s.at(overcommit.path), 0o400); err != nil {
			t.Fatal(err)
		}
		changed, err := s.SetOvercommit(t.Context(), (&told{}).say)
		if changed || err == nil || !strings.Contains(err.Error(), "Everything was taken back") {
			t.Errorf("%t, %v", changed, err)
		}
		if s.has(overcommitConf) != (present != "") || present != "" && s.read(overcommitConf) != present {
			t.Errorf("the file is still there, or another one than %q", present)
		}
	}
}

// What counts is the value after a restart of the server, and not how a file has it.
func TestOvercommitTouchesNoFileWithoutNeed(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"without spaces":       {overcommitConf: "vm.overcommit_memory=1"},
		"a later file":         {"/etc/sysctl.d/99-redis.conf": "vm.overcommit_memory = 1\n"},
		"an earlier file":      {"/etc/sysctl.d/50-redis.conf": "vm.overcommit_memory = 1\n"},
		"a later one corrects": {"/etc/sysctl.d/96-a.conf": "vm.overcommit_memory = 0\n", "/run/sysctl.d/97-b.conf": "vm.overcommit_memory = 1\n"},
	} {
		for _, now := range []string{"0", "1"} {
			s := newServer(t)
			s.write(overcommit.path, now+"\n")
			for path, content := range files {
				s.write(path, content)
			}
			var out told
			changed, err := s.SetOvercommit(t.Context(), out.say)
			if err != nil || changed != (now == "0") || strings.TrimSpace(s.read(overcommit.path)) != "1" || strings.Contains(out.text(), "Writing") {
				t.Errorf("%s, now %s: %t, %v\n%s", name, now, changed, err, out.text())
			}
			for path, content := range files {
				if s.read(path) != content {
					t.Errorf("%s, now %s: %s is %q", name, now, path, s.read(path))
				}
			}
			if _, ours := files[overcommitConf]; !ours && s.has(overcommitConf) {
				t.Errorf("%s, now %s: a second file", name, now)
			}
		}
	}
}
