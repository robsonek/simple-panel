package apt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

var _ = sysruntest.WithoutSync()

// system stands in for gpg, apt-get and dpkg-query. A "key file" is text of the
// form "KEYS <fingerprint>[@<expiry>[+<expiry of a signing subkey>]] ...".
type system struct {
	t    *testing.T
	fake *sysruntest.Fake
	// apt decides the outcome of an apt-get call; nil means success.
	apt func(args []string) (sysrun.Result, error)
	// sources is what "apt-get indextargets" finds wrong; "" is nothing.
	sources func() string
	// dpkg decides the outcome of a dpkg call; nil means success.
	dpkg func() (sysrun.Result, error)
	// installed lists what dpkg-query reports as installed.
	installed []string
	// states is what it reports as anything else, by name.
	states map[string]string
	// downloads is what fetch returns for a URL; a missing URL fails.
	downloads map[string]string
	fetched   []string
	imported  string // by gpg
	log       bytes.Buffer
}

// newSystem points the package at temporary directories and fakes.
func newSystem(t *testing.T) *system {
	s := &system{t: t, downloads: map[string]string{}}
	s.fake = &sysruntest.Fake{Handle: s.handle}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&s.log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	dir := t.TempDir()
	set(t, &keyringDir, filepath.Join(dir, "keyrings"))
	set(t, &sourcesDir, filepath.Join(dir, "sources"))
	set(t, &listsDir, filepath.Join(dir, "lists"))
	set(t, &preferencesDir, filepath.Join(dir, "preferences"))
	set(t, &guardDir, t.TempDir())
	set(t, &gpgPath, filepath.Join(dir, "gpg"))
	set(t, &lockDelay, 0)
	set(t, &indexDelay, 0)
	set(t, &fetch, func(_ context.Context, url string) ([]byte, error) {
		s.fetched = append(s.fetched, url)
		key, ok := s.downloads[url]
		if !ok {
			return nil, errors.New("connection refused")
		}
		return []byte(key), nil
	})
	for _, d := range []string{keyringDir, sourcesDir, listsDir, preferencesDir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, gpgPath, "")
	return s
}

func set[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// read returns the content of a file, or "" if there is none.
func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// exit is the outcome of a program that failed.
func exit(code int, stderr string) (sysrun.Result, error) {
	return sysrun.Result{Stderr: stderr}, &sysrun.ExitError{Cmd: "x", Code: code, Stderr: stderr}
}

func (s *system) handle(c sysruntest.Call) (sysrun.Result, error) {
	switch c.Path {
	case gpgPath:
		return s.gpg(c)
	case dpkg:
		if s.dpkg != nil {
			return s.dpkg()
		}
		return sysrun.Result{}, nil
	case aptGet:
		if slices.Contains(c.Args, "indextargets") {
			if s.sources != nil {
				if problem := s.sources(); problem != "" {
					return exit(100, problem)
				}
			}
			return sysrun.Result{}, nil
		}
		if s.apt != nil {
			return s.apt(c.Args)
		}
		return sysrun.Result{}, nil
	case dpkgQuery:
		var out strings.Builder
		var err error
		for _, name := range c.Args[slices.Index(c.Args, "--")+1:] {
			state := s.states[name]
			if slices.Contains(s.installed, name) {
				state = "installed"
			}
			switch {
			case state == "":
				_, err = exit(1, "no packages found")
			case strings.HasPrefix(c.Args[1], "-f=${Package}"):
				fmt.Fprintf(&out, "%s %s\n", name, state)
			default:
				fmt.Fprintf(&out, "%s %s\n", state, name)
			}
		}
		return sysrun.Result{Stdout: out.String()}, err
	}
	s.t.Errorf("unexpected program %s %v", c.Path, c.Args)
	return sysrun.Result{}, nil
}

func (s *system) gpg(c sysruntest.Call) (sysrun.Result, error) {
	if i := slices.Index(c.Args, "--export"); i >= 0 {
		// Like gpg, keep what was imported about each key.
		var keys []string
		for _, key := range strings.Fields(s.imported) {
			fpr, _, _ := strings.Cut(key, "@")
			if slices.Contains(c.Args[i+1:], fpr) {
				keys = append(keys, key)
			}
		}
		return sysrun.Result{Stdout: "KEYS " + strings.Join(keys, " ")}, nil
	}
	if slices.Contains(c.Args, "--import") {
		s.imported = c.Stdin
		return sysrun.Result{}, nil
	}
	if !slices.Contains(c.Args, "--show-keys") {
		s.t.Errorf("unexpected gpg call %v", c.Args)
	}
	keys, ok := strings.CutPrefix(c.Stdin, "KEYS ")
	if !ok {
		return exit(2, "gpg: no valid OpenPGP data found.")
	}
	var out strings.Builder
	for _, key := range strings.Fields(keys) {
		fpr, expiry, _ := strings.Cut(key, "@")
		expiry, subExpiry, signingSubkey := strings.Cut(expiry, "+")
		fmt.Fprintf(&out, "pub:-:4096:1:%s:1600000000:%s::-:::scSC::::::23::0:\n", fpr[len(fpr)-16:], expiry)
		fmt.Fprintf(&out, "fpr:::::::::%s:\n", fpr)
		// The fingerprint of a subkey must not count.
		fmt.Fprintf(&out, "sub:-:4096:1:AAAA:1600000000::::::e::::::23:\nfpr:::::::::%040d:\n", 7)
		if signingSubkey {
			fmt.Fprintf(&out, "sub:-:4096:1:BBBB:1600000000:%s:::::s::::::23:\n", subExpiry)
		}
	}
	return sysrun.Result{Stdout: out.String()}, nil
}

// calls returns the calls of one program.
func (s *system) calls(path string) []sysruntest.Call {
	var found []sysruntest.Call
	for _, c := range s.fake.Calls() {
		if c.Path == path {
			found = append(found, c)
		}
	}
	return found
}

// expiresIn is a key expiry as gpg prints it.
func expiresIn(days int) string {
	return "@" + strconv.FormatInt(time.Now().Add(time.Duration(days)*24*time.Hour).Unix(), 10)
}
