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
		for path, content := range map[string]string{ptraceScope: tt.before, kernelConf: tt.written} {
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
		if ok, _ := s.exists(kernelConf); !ok || !strings.Contains(s.read(kernelConf), "\n"+line) {
			t.Errorf("%s: the file is there: %v", name, ok)
		}
	}
}

// The last file counts, so ours must not come after one of the owner or of Debian.
func TestPtraceNeverWeakensAnotherFile(t *testing.T) {
	for _, other := range []string{"10-ptrace.conf", "50-default.conf", "60-mine.conf", "local.conf"} {
		if ours := filepath.Base(kernelConf); ours >= other {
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

// Debian has these on. Without them a site could have nginx serve files of others.
func TestLinksToFilesOfOthersAreLimited(t *testing.T) {
	const hard, soft = "/proc/sys/fs/protected_hardlinks", "/proc/sys/fs/protected_symlinks"
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.write(hard, "1\n")
	s.write(soft, "1\n")
	s.apply(spec)
	if drift := s.status(spec).Drift; len(drift) > 0 {
		t.Errorf("drift %q", drift)
	}
	for _, setting := range []string{"fs.protected_hardlinks = 1\n", "fs.protected_symlinks = 1\n"} {
		if !strings.Contains(s.read(kernelConf), "\n"+setting) {
			t.Errorf("the file lacks %q", setting)
		}
	}
	s.write(hard, "0\n")
	s.write(soft, "0\n")
	if drift := s.status(spec).Drift; len(drift) != 2 || !strings.Contains(drift[0], "protected_hardlinks is 0") || !strings.Contains(drift[1], "protected_symlinks is 0") {
		t.Errorf("drift %q", drift)
	}
	for name, repair := range map[string]func(){
		"applying the site": func() { s.apply(spec) },
		"the setup":         func() { s.ensureNginxBase(t.Context(), nil) },
		"a start":           func() { s.write(SetupPath, `{"Finished": true}`); s.RenewFiles(t.Context()) },
	} {
		s.write(hard, "0\n")
		s.write(soft, "0\n")
		if repair(); s.read(hard) != "1\n" || s.read(soft) != "1\n" {
			t.Errorf("%s: %q, %q", name, s.read(hard), s.read(soft))
		}
	}
}

func TestTheModuleThatNoSiteNeedsIsKeptAway(t *testing.T) {
	golden(t, "modprobe.conf", modulesFile().data)
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	want := string(modulesFile().data)
	if got := s.read(modulesConf); got != want {
		t.Errorf("%q", got)
	}
	// The setup, and whoever applies a site, put it back.
	if err := os.Remove(s.at(modulesConf)); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureNginxBase(t.Context(), nil); err != nil || s.read(modulesConf) != want {
		t.Errorf("%v: %q", err, s.read(modulesConf))
	}
	s.write(modulesConf, "# mine\n")
	if s.apply(spec); s.read(modulesConf) != want {
		t.Errorf("%q", s.read(modulesConf))
	}
}

// Redis can write its data, unless somebody has chosen another value on purpose.
func TestTheKernelLetsRedisWriteItsData(t *testing.T) {
	for before, want := range map[string]string{"0\n": "1\n", "1\n": "1\n", "2\n": "2\n"} {
		s := newServer(t)
		s.write(overcommit.path, before)
		if err := s.ensureNginxBase(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if got := s.read(overcommit.path); got != want || !strings.Contains(s.read(kernelConf), "\nvm.overcommit_memory = 1\n") {
			t.Errorf("%q became %q", before, got)
		}
	}
}

// A site that wants too much memory does not keep everybody waiting. Another value of somebody stays.
func TestTheKernelKeepsWhatWasJustUsed(t *testing.T) {
	for before, want := range map[string]string{"0\n": "1000\n", "1000\n": "1000\n", "300\n": "300\n"} {
		s := newServer(t)
		s.write(workingSet.path, before)
		s.write(SetupPath, `{"Finished": true}`)
		if s.RenewFiles(t.Context()); s.read(workingSet.path) != want {
			t.Errorf("%q became %q", before, s.read(workingSet.path))
		}
	}
	s := newServer(t) // a kernel without it
	if err := s.hardenKernel(); err != nil {
		t.Error(err)
	}
}

func TestMariaDBGetsAQuarterOfTheMemory(t *testing.T) {
	s := newServer(t)
	for kB, want := range map[string]string{"400000": "128M", "2024380": "384M", "4028416": "896M", "65600000": "16000M"} {
		s.write("/proc/meminfo", "MemTotal: "+kB+" kB\n")
		data, err := MariaDBConfig(s.root)
		if err != nil || !strings.Contains(string(data), "\ninnodb_buffer_pool_size = "+want+"\n") || !strings.Contains(string(data), "\nmax_connections = 400\n") {
			t.Errorf("%s kB: %v\n%s", kB, err, data)
		}
	}
	s.write("/proc/meminfo", "")
	if _, err := MariaDBConfig(s.root); err == nil {
		t.Error("the size of the memory is not known")
	}
}
