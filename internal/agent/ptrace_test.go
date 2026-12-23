package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPtraceIsLimited(t *testing.T) {
	const line = "kernel.yama.ptrace_scope = 1\n"
	for name, tt := range map[string]struct {
		before, written string // "" if there is no such file
		value           string // afterwards
	}{
		"Debian":                     {"0\n", "", "1\n"},
		"on already":                 {"1\n", "", "1\n"},
		"stricter":                   {"2\n", "", "2\n"},
		"no such setting":            {"", "", ""},
		"turned off since":           {"0\n", line, "1\n"},
		"the file was changed":       {"1\n", "kernel.yama.ptrace_scope = 0\n", "1\n"},
		"stricter, with the old one": {"2\n", line, "2\n"},
	} {
		s := newServer(t)
		for path, content := range map[string]string{ptraceScope: tt.before, ptraceConf: tt.written} {
			if err := os.Remove(s.at(path)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if content != "" {
				s.write(path, content)
			}
		}
		if err := s.ensureNginxBase(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if tt.value != "" && s.read(ptraceScope) != tt.value {
			t.Errorf("%s: %q", name, s.read(ptraceScope))
		}
		if ok, _ := s.exists(ptraceConf); !ok || !strings.HasSuffix(s.read(ptraceConf), line) {
			t.Errorf("%s: the file is there: %v", name, ok)
		}
	}
}

// The last file counts, so ours must not come after one of the owner or of Debian.
func TestPtraceNeverWeakensAnotherFile(t *testing.T) {
	for _, other := range []string{"10-ptrace.conf", "50-default.conf", "60-mine.conf", "local.conf"} {
		if ours := filepath.Base(ptraceConf); ours >= other {
			t.Errorf("%s comes after %s", ours, other)
		}
	}
}

func TestPtraceIsPartOfTheStatus(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.write(ptraceScope, "1\n")
	s.apply(spec)
	if drift := s.status(spec).Drift; len(drift) > 0 {
		t.Errorf("drift %q", drift)
	}
	s.write(ptraceScope, "0\n")
	if drift := s.status(spec).Drift; len(drift) != 1 || !strings.Contains(drift[0], "ptrace_scope is 0") {
		t.Errorf("drift %q", drift)
	}
	s.apply(spec)
	if drift := s.status(spec).Drift; len(drift) > 0 || s.read(ptraceScope) != "1\n" {
		t.Errorf("after applying the site: %q", drift)
	}
}
