package apt

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// The agent and the setup look for these files, and do not know how this package names them.
func TestRedisFiles(t *testing.T) {
	if RedisSource != Redis.sourcePath() || RedisPreferences != Redis.preferencesPath() {
		t.Errorf("%s and %s, but the repository has %s and %s", RedisSource, RedisPreferences, Redis.sourcePath(), Redis.preferencesPath())
	}
}

// It was exposed in December 2026, so whatever it has signed can be the work of somebody else.
func TestTheOldKeyOfRedisIsNotAccepted(t *testing.T) {
	const exposed = "54318FA4052D1E61A6B6F7BB5F4349D6BF53AA0C"
	s := newSystem(t)
	s.downloads[Redis.KeyURL] = "KEYS " + exposed
	if err := EnsureRepo(t.Context(), s.fake, Redis, nil); !errors.Is(err, ErrForeignKey) || !strings.Contains(err.Error(), exposed) {
		t.Errorf("%v", err)
	}
	for _, path := range []string{source(Redis), preferences(Redis), keyring(Redis)} {
		if read(t, path) != "" {
			t.Errorf("%s is there", path)
		}
	}
	// Both, as while a key is changed: only the new one is kept.
	s.downloads[Redis.KeyURL] = "KEYS " + exposed + " " + Redis.Fingerprints[0]
	if err := EnsureRepo(t.Context(), s.fake, Redis, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, keyring(Redis)); got != "KEYS "+Redis.Fingerprints[0] {
		t.Errorf("keyring %q", got)
	}
}

// The repository has all lines, and Debian has packages of the same names.
func TestPreferencesPinTheLine(t *testing.T) {
	want := `Explanation: Managed by simple-panel; changes are overwritten.
Package: *
Pin: origin packages.redis.io
Pin-Priority: -1

Explanation: What this repository is for.
Package: redis-server redis-tools
Pin: version 6:8.12.*
Pin-Priority: 500

Explanation: Never those of Debian in their place.
Package: redis-server redis-tools
Pin: release o=Debian
Pin-Priority: -1
`
	if got := string(Redis.preferences()); got != want {
		t.Errorf("%s\nwant:\n%s", got, want)
	}
}

// The next version of the panel moves on to the next line. The preferences of the one before are no work of
// the owner then.
func TestAnotherLineIsNoChangeOfTheOwner(t *testing.T) {
	s := newSystem(t)
	s.downloads[Redis.KeyURL] = "KEYS " + Redis.Fingerprints[0]
	before := Redis
	before.Version = "6:8.10.*"
	if err := EnsureRepo(t.Context(), s.fake, before, nil); err != nil {
		t.Fatal(err)
	}
	look := func(when, altered string, outdated bool) {
		t.Helper()
		if got, err := Redis.Altered(); got != altered || err != nil {
			t.Errorf("%s: altered %q, %v", when, got, err)
		}
		if got, err := Redis.Outdated(); got != outdated || err != nil {
			t.Errorf("%s: outdated %v, %v", when, got, err)
		}
	}
	look("the line before", "", true)
	if _, err := RenewRepo(t.Context(), s.fake, Redis, nil); err != nil || read(t, preferences(Redis)) != string(Redis.preferences()) {
		t.Errorf("%v\n%s", err, read(t, preferences(Redis)))
	}
	look("brought up to date", "", false)
	for name, change := range map[string]string{
		"another priority": strings.Replace(string(before.preferences()), "Pin-Priority: 500", "Pin-Priority: 900", 1),
		"another package":  strings.Replace(string(before.preferences()), "redis-server redis-tools", "redis*", 1),
		"without Debian":   strings.Split(string(before.preferences()), "\nExplanation: Never")[0],
		"from elsewhere":   strings.Replace(string(before.preferences()), "Pin: version 6:8.10.*", "Pin: origin example.com", 1),
		"one version":      strings.Replace(string(before.preferences()), "6:8.10.*", "6:8.10.3-1rl1~trixie1", 1),
		"every version":    strings.Replace(string(before.preferences()), "6:8.10.*", "*", 1),
		"nothing":          "",
	} {
		writeFile(t, preferences(Redis), change)
		look(name, preferences(Redis), false)
	}
	writeFile(t, preferences(Redis), string(before.preferences()))
	writeFile(t, source(Redis), "Enabled: no\n")
	look("another source", source(Redis), true)
	if outdated, err := Nginx.Outdated(); outdated || err != nil {
		t.Errorf("one without a line: %v, %v", outdated, err)
	}
}

func TestRemoveRepo(t *testing.T) {
	s := newSystem(t)
	s.downloads[Redis.KeyURL] = "KEYS " + Redis.Fingerprints[0]
	if err := EnsureRepo(t.Context(), s.fake, Redis, nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := RemoveRepo(Redis); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{source(Redis), preferences(Redis), keyring(Redis)} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %v", path, err)
			}
		}
	}
}

// What apt 3.0.4 of Debian 13 has printed, with both, and shortened.
const redisPolicy = `redis-server:
  Installed: (none)
  Candidate: 6:8.12.2-1rl1~trixie1
  Version table:
     6:8.12.2-1rl1~trixie1 500
         -1 https://packages.redis.io/deb trixie/main arm64 Packages
     6:8.10.5-1rl1~trixie1 -1
         -1 https://packages.redis.io/deb trixie/main arm64 Packages
     5:8.0.2-3+deb13u3 -1
        500 mirror+file:/etc/apt/mirrors/debian.list trixie/main arm64 Packages
redis-tools:
  Installed: 6:8.12.1-1rl1~trixie1
  Candidate: 6:8.12.2-1rl1~trixie1
  Version table:
     6:8.12.2-1rl1~trixie1 500
         -1 https://packages.redis.io/deb trixie/main arm64 Packages
 *** 6:8.12.1-1rl1~trixie1 500
        100 /var/lib/dpkg/status
`

func TestCheckCandidates(t *testing.T) {
	const line = "  Candidate: 6:8.12.2-1rl1~trixie1\n"
	for _, tt := range []struct {
		name, out    string
		pkg, version string // of the error; no package is none
	}{
		{"both", redisPolicy, "", ""},
		{"that of Debian", strings.Replace(redisPolicy, line, "  Candidate: 5:8.0.2-3+deb13u3\n", 1), "redis-server", "5:8.0.2-3+deb13u3"},
		{"another line of the same repository", strings.Replace(redisPolicy, line, "  Candidate: 6:8.10.5-1rl1~trixie1\n", 1), "redis-server", "6:8.10.5-1rl1~trixie1"},
		{"the line, but from elsewhere", strings.ReplaceAll(redisPolicy, "https://packages.redis.io/deb ", "https://mirror.example/deb "), "redis-server", "6:8.12.2-1rl1~trixie1"},
		{"an address that only begins like it", strings.ReplaceAll(redisPolicy, "https://packages.redis.io/deb ", "https://packages.redis.io/debug "), "redis-server", "6:8.12.2-1rl1~trixie1"},
		{"none", strings.Replace(redisPolicy, line, "  Candidate: (none)\n", 1), "redis-server", ""},
		{"nothing known", "", "redis-server", ""},
		{"one of them", redisPolicy[:strings.Index(redisPolicy, "redis-tools:")], "redis-tools", ""},
	} {
		run := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
			if c.Path != aptCache || strings.Join(c.Args, " ") != "policy -- redis-server redis-tools" {
				t.Errorf("ran %s %q", c.Path, c.Args)
			}
			return answer(tt.out)
		}}
		err := CheckCandidates(t.Context(), run, Redis, RedisPackages()...)
		other, ok := errors.AsType[*OtherCandidateError](err)
		if tt.pkg == "" && err != nil || tt.pkg != "" && (!ok || other.Package != tt.pkg || other.Version != tt.version) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
	run := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return exit(100, "E: x") }}
	if err := CheckCandidates(t.Context(), run, Redis, "redis-server"); err == nil {
		t.Error("apt has failed, and nobody says so")
	}
}

func TestUpstreamVersion(t *testing.T) {
	for out, want := range map[string]string{
		"installed 6:8.12.2-1rl1~trixie1\n":      "8.12.2",
		"installed 5:8.0.2-3+deb13u3\n":          "8.0.2",
		"installed 9.1.5\n":                      "9.1.5",
		"installed 8.1.1+dfsg1-3+deb13u3\n":      "8.1.1+dfsg1",
		"half-installed 6:8.12.2-1rl1~trixie1\n": "",
		"config-files 6:8.12.2-1rl1~trixie1\n":   "",
		"not-installed \n":                       "",
		"installed <b>\n":                        "",
	} {
		run := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return answer(out) }}
		if got, err := UpstreamVersion(t.Context(), run, "redis-server"); got != want || err != nil {
			t.Errorf("%q: %q, %v", out, got, err)
		}
	}
	unknown := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return exit(1, "no packages found") }}
	if got, err := UpstreamVersion(t.Context(), unknown, "redis-server"); got != "" || err != nil {
		t.Errorf("not there: %q, %v", got, err)
	}
	broken := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return exit(2, "dpkg: error") }}
	if _, err := UpstreamVersion(t.Context(), broken, "redis-server"); err == nil {
		t.Error("dpkg has failed, and nobody says so")
	}
}

func TestUpstreamVersions(t *testing.T) {
	const out = "installed nginx 1.28.0-1~trixie\ninstalled mariadb-server 1:11.8.3-0+deb13u1\nconfig-files php8.3-fpm 8.3.1-1\nnot-installed php8.4-fpm \ninstalled x <b>\n"
	for name, end := range map[string]func() (sysrun.Result, error){
		"all patterns match": func() (sysrun.Result, error) { return answer(out) },
		"one matches nothing": func() (sysrun.Result, error) {
			return sysrun.Result{Stdout: out}, &sysrun.ExitError{Code: 1}
		},
	} {
		run := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return end() }}
		if got, err := UpstreamVersions(t.Context(), run, "nginx", "mariadb-server"); err != nil || len(got) != 2 || got["nginx"] != "1.28.0" || got["mariadb-server"] != "11.8.3" {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	broken := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return exit(2, "dpkg: error") }}
	if _, err := UpstreamVersions(t.Context(), broken, "nginx"); err == nil {
		t.Error("dpkg has failed, and nobody says so")
	}
}
