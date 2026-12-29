package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// TestMain lets the test binary stand in for the installed simple-panel: with
// "fsop" as its first argument it is the real subcommand.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "fsop" {
		os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// localRunner starts the test binary instead of /usr/bin/simple-panel and keeps
// the current user, since only root can switch to another one.
type localRunner struct{ exe string }

func (r localRunner) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	c.Path = r.exe
	c.As = nil
	return sysrun.Exec{}.Run(ctx, c)
}

func newLocalRunner(t *testing.T) localRunner {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("fsop refuses to run as root")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return localRunner{exe}
}

// newSite returns a SiteFS for the directory site inside root. Everything in
// root is accessible to the child, so only fsop itself keeps it inside site.
func newSite(t *testing.T) (s sysrun.SiteFS, root, site string) {
	t.Helper()
	r := newLocalRunner(t)
	root = t.TempDir()
	site = filepath.Join(root, "site")
	if err := os.Mkdir(site, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := sysrun.NewSiteFS(r, site, sysrun.Cred{UID: 1, GID: 1})
	if err != nil {
		t.Fatal(err)
	}
	return s, root, site
}

func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, e := range entries {
		list = append(list, e.Name())
	}
	return strings.Join(list, " ")
}

func checkMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Error(err)
		return
	}
	if info.Mode() != want {
		t.Errorf("%s has mode %v, want %v", path, info.Mode(), want)
	}
}

func TestFsopWritesAndReads(t *testing.T) {
	s, _, site := newSite(t)
	ctx := t.Context()

	if err := os.Mkdir(filepath.Join(site, "old"), 0o700); err != nil {
		t.Fatal(err)
	}
	// 0777 and 0666 would lose bits if the umask were applied.
	if err := s.MkdirAll(ctx, "old/a/b", 0o777); err != nil {
		t.Fatal(err)
	}
	checkMode(t, filepath.Join(site, "old"), fs.ModeDir|0o700)
	checkMode(t, filepath.Join(site, "old/a"), fs.ModeDir|0o777)
	checkMode(t, filepath.Join(site, "old/a/b"), fs.ModeDir|0o777)

	for _, tt := range []struct {
		content string
		mode    fs.FileMode
	}{{"0123456789", 0o666}, {"", 0o600}, {"replaced", 0o640}} {
		if err := s.WriteFile(ctx, "old/a/f", []byte(tt.content), tt.mode); err != nil {
			t.Fatal(err)
		}
		checkMode(t, filepath.Join(site, "old/a/f"), tt.mode)
		if data, err := s.ReadTail(ctx, "old/a/f", 1000); err != nil || string(data) != tt.content {
			t.Errorf("ReadTail = %q, %v, want %q", data, err, tt.content)
		}
	}
	for limit, want := range map[int64]string{0: "", 3: "ced", 8: "replaced", 9: "replaced"} {
		if data, err := s.ReadTail(ctx, "old/a/f", limit); err != nil || string(data) != want {
			t.Errorf("ReadTail with limit %d = %q, %v, want %q", limit, data, err, want)
		}
	}
	if got := names(t, filepath.Join(site, "old/a")); got != "b f" {
		t.Errorf("directory contains %q, want no temporary file", got)
	}
}

func TestFsopReadsSeveralFiles(t *testing.T) {
	s, root, site := newSite(t)
	files := []string{"one", "missing", "link", "fifo", "empty", "long"}
	if got, unread, err := s.ReadTails(t.Context(), "d", files, 5); err != nil || len(got) != len(files) || slices.Contains(unread, true) || slices.ContainsFunc(got, func(b []byte) bool { return b != nil }) {
		t.Errorf("without the directory: %q, %v", got, err)
	}
	dir := filepath.Join(site, "d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{"site/d/one": "a\n-\n", "site/d/empty": "", "site/d/long": "0123456789", "secret": "SECRET"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink("../../secret", filepath.Join(dir, "link")), syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644)); err != nil {
		t.Fatal(err)
	}
	got, unread, err := s.ReadTails(t.Context(), "d", files, 5)
	if want := `["a\n-\n" "" "" "" "" "56789"]`; err != nil || fmt.Sprintf("%q", got) != want || got[1] != nil || got[2] != nil || got[3] != nil || got[4] == nil {
		t.Errorf("%q, %v, want %s", got, err, want)
	}
	// Only a link and a pipe are there and cannot be read.
	if want := []bool{false, false, true, true, false, false}; !slices.Equal(unread, want) {
		t.Errorf("unread %v, want %v", unread, want)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", dir); err != nil {
		t.Fatal(err)
	}
	if got, _, err := s.ReadTails(t.Context(), "d", []string{"secret"}, 5); err == nil {
		t.Errorf("a directory outside: %q", got)
	}
}

func TestFsopCannotEscape(t *testing.T) {
	s, root, site := newSite(t)
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"file":     secret,
		"relative": "../outside/secret",
		"dir":      outside,
		"updir":    "../outside",
		"dangling": filepath.Join(outside, "new"),
	} {
		if err := os.Symlink(target, filepath.Join(site, link)); err != nil {
			t.Fatal(err)
		}
	}

	for _, rel := range []string{"file", "relative", "dir/secret", "updir/secret", "dangling", "dir/new"} {
		if data, err := s.ReadTail(t.Context(), rel, 100); err == nil {
			t.Errorf("ReadTail(%q) returned %q", rel, data)
		}
		if err := s.WriteFile(t.Context(), rel, []byte("pwned"), 0o644); err == nil {
			t.Errorf("WriteFile(%q) succeeded", rel)
		}
	}
	for _, rel := range []string{"dir/new", "updir/new", "dangling", "file"} {
		if err := s.MkdirAll(t.Context(), rel, 0o755); err == nil {
			t.Errorf("MkdirAll(%q) succeeded", rel)
		}
	}
	if data, err := os.ReadFile(secret); err != nil || string(data) != "secret" {
		t.Errorf("the file outside now contains %q (%v)", data, err)
	}
	if got := names(t, outside); got != "secret" {
		t.Errorf("the directory outside contains %q", got)
	}
	if got := names(t, site); got != "dangling dir file relative updir" {
		t.Errorf("the site directory contains %q", got)
	}
}

func TestFsopHandlesOnlyRegularFiles(t *testing.T) {
	s, _, site := newSite(t)
	if err := syscall.Mkfifo(filepath.Join(site, "fifo"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(site, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// What is there and cannot be read is no file that is missing.
	if err := errors.Join(os.WriteFile(filepath.Join(site, "closed"), []byte("x"), 0), os.Symlink("nowhere", filepath.Join(site, "dangling"))); err != nil {
		t.Fatal(err)
	}
	for rel, missing := range map[string]bool{"none": true, "none/x": true, "dir/x": true, "dir": false, "fifo": false, "closed": false, "dangling": false} {
		if _, err := s.ReadTail(ctx, rel, 100); err == nil || errors.Is(err, fs.ErrNotExist) != missing {
			t.Errorf("ReadTail(%q): %v", rel, err)
		}
	}
	for _, rel := range []string{"fifo", "fifo/x", "dir", "."} {
		if _, err := s.ReadTail(ctx, rel, 100); err == nil {
			t.Errorf("ReadTail(%q) succeeded", rel)
		}
		if err := s.WriteFile(ctx, rel, []byte("x"), 0o644); err == nil {
			t.Errorf("WriteFile(%q) succeeded", rel)
		}
	}
	if err := s.MkdirAll(ctx, "fifo/x", 0o755); err == nil {
		t.Error("MkdirAll below a FIFO succeeded")
	}
	if ctx.Err() != nil {
		t.Error("an operation blocked on the FIFO")
	}
}

// If the agent dies while sending the content, the old file must survive.
func TestFsopRejectsContentOfTheWrongSize(t *testing.T) {
	r := newLocalRunner(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"hal", "too long"} {
		_, err := r.Run(t.Context(), sysrun.Cmd{
			Args:  []string{"fsop", "write-file", dir, "f", "0644", "6"},
			Stdin: strings.NewReader(content),
		})
		var exit *sysrun.ExitError
		if !errors.As(err, &exit) || !strings.Contains(exit.Stderr, "size") {
			t.Errorf("content %q: error = %v, want a complaint about the size", content, err)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Errorf("file contains %q (%v), want the old content", data, err)
	}
	if got := names(t, dir); got != "f" {
		t.Errorf("directory contains %q", got)
	}
}

func TestFsopUsageErrors(t *testing.T) {
	r := newLocalRunner(t)
	dir := t.TempDir()
	for _, args := range [][]string{
		{},
		{"chmod", dir, "f", "0644"},
		{"mkdir-all", dir, "f"},
		{"mkdir-all", dir, "f", "0644", "extra"},
		{"mkdir-all", dir, "f", "4755"},
		{"mkdir-all", dir, "f", "rwx"},
		{"mkdir-all", "relative", "f", "0755"},
		{"mkdir-all", dir, "../f", "0755"},
		{"mkdir-all", dir, "/f", "0755"},
		{"write-file", dir, "f", "0644"},
		{"write-file", dir, "f", "0644", "-1"},
		{"read-tail", dir, "f", "-1"},
		{"read-tails", dir, "f", "1"},
		{"read-tails", dir, "f", "-1", "x"},
		{"read-tails", dir, "f", "1", "x", "../y"},
		{"read-tails", dir, "f", "1", ".."},
		{"read-tails", dir, "f", "1", "/etc/passwd"},
	} {
		_, err := r.Run(t.Context(), sysrun.Cmd{Args: append([]string{"fsop"}, args...)})
		var exit *sysrun.ExitError
		if !errors.As(err, &exit) || exit.Code != 2 || exit.Stderr == "" {
			t.Errorf("fsop %q: error = %v, want exit status 2 and a message", args, err)
		}
	}
	if got := names(t, dir); got != "" {
		t.Errorf("directory contains %q, want nothing", got)
	}
}

func TestFsopRefusesRoot(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := fsop(0, []string{"mkdir-all", t.TempDir(), "d", "0755"}, strings.NewReader(""), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "root") {
		t.Errorf("exit status %d, stderr %q, want a refusal", code, stderr.String())
	}
}

func TestFsopRemoves(t *testing.T) {
	s, root, site := newSite(t)
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(site, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(site, "up")); err != nil {
		t.Fatal(err)
	}
	// The second time there is nothing left, and no directory either.
	for _, rel := range []string{"f", "f", "no/such/file"} {
		if err := s.Remove(t.Context(), rel); err != nil {
			t.Errorf("Remove(%q): %v", rel, err)
		}
	}
	if err := s.Remove(t.Context(), "up/outside"); err == nil {
		t.Error("Remove went outside")
	}
	if got := names(t, root); got != "outside site" {
		t.Errorf("the directory above contains %q", got)
	}
	if got := names(t, site); got != "up" {
		t.Errorf("the site directory contains %q", got)
	}
}

func TestFsopExtracts(t *testing.T) {
	s, _, site := newSite(t)
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	for _, h := range []tar.Header{{Typeflag: tar.TypeDir, Name: "public/", Mode: 0o750}, {Typeflag: tar.TypeReg, Name: "public/index.html", Mode: 0o640, Size: 5}} {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := w.Write([]byte("hello")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Extract(t.Context(), bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(site, "public/index.html")); err != nil || string(data) != "hello" {
		t.Errorf("content %q, %v", data, err)
	}
	checkMode(t, filepath.Join(site, "public"), fs.ModeDir|0o750)
	checkMode(t, filepath.Join(site, "public/index.html"), 0o640)
	// Nothing may be overwritten, and an archive that breaks off is an error.
	if err := s.Extract(t.Context(), bytes.NewReader(archive.Bytes())); err == nil {
		t.Error("a file was overwritten")
	}
	broken := io.MultiReader(bytes.NewReader(archive.Bytes()[:512]), iotest.ErrReader(errors.New("restic has failed")))
	if err := s.Extract(t.Context(), broken); err == nil || !strings.Contains(err.Error(), "restic has failed") {
		t.Errorf("after a failure in the middle: %v", err)
	}
}

func TestFsopKnowsAnEmptyDirectory(t *testing.T) {
	s, root, site := newSite(t)
	for _, dir := range []string{"new", "hidden/.well-known", "used", "releases/1"} {
		if err := os.MkdirAll(filepath.Join(site, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string]string{"used/index.html": "x", "releases/1/index.php": "x", "file": "x"} {
		if err := os.WriteFile(filepath.Join(site, path), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(site, "full"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range mostHidden + 1 {
		if err := os.WriteFile(filepath.Join(site, "full", fmt.Sprintf(".%d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"current": "releases/1", "out": root} {
		if err := os.Symlink(target, filepath.Join(site, link)); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]bool{"new": true, "hidden": true, "missing/public": true, "used": false, "full": false, ".": false, "current": false} {
		if got, err := s.Empty(t.Context(), path); err != nil || got != want {
			t.Errorf("%s: %v, %v", path, got, err)
		}
	}
	for _, path := range []string{"out", "file"} {
		if _, err := s.Empty(t.Context(), path); err == nil {
			t.Errorf("%s: no error", path)
		}
	}
}
