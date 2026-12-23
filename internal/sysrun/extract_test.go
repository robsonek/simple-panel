package sysrun

import (
	"archive/tar"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func archiveOf(t *testing.T, headers ...tar.Header) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range headers {
		content := h.PAXRecords["TEST.content"]
		h.PAXRecords, h.Size = nil, int64(len(content))
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &b
}

func regular(name, content string, mode int64) tar.Header {
	return tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, PAXRecords: map[string]string{"TEST.content": content}}
}

func extract(t *testing.T, headers ...tar.Header) (dir string, err error) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "site")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	return dir, ExtractTar(root, archiveOf(t, headers...))
}

func TestExtractTar(t *testing.T) {
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	file := regular("a/ro/file", "content", 0o4640)
	file.ModTime = at
	dir, err := extract(t,
		tar.Header{Typeflag: tar.TypeDir, Name: "./", Mode: 0o777},
		tar.Header{Typeflag: tar.TypeDir, Name: "a/", Mode: 0o755, ModTime: at},
		tar.Header{Typeflag: tar.TypeDir, Name: "a/ro/", Mode: 0o555, ModTime: at},
		file,
		tar.Header{Typeflag: tar.TypeSymlink, Name: "current", Linkname: "a/ro"},
		tar.Header{Typeflag: tar.TypeSymlink, Name: "away", Linkname: "/etc"},
		tar.Header{Typeflag: tar.TypeFifo, Name: "fifo", Mode: 0o600},
		tar.Header{Typeflag: tar.TypeChar, Name: "device", Mode: 0o600},
		regular("without/its/parent", "x", 0o644),
	)
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "a/ro"), 0o755) })
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "current/file")); err != nil || string(data) != "content" {
		t.Errorf("content %q, %v", data, err)
	}
	for name, mode := range map[string]fs.FileMode{"a": fs.ModeDir | 0o755, "a/ro": fs.ModeDir | 0o555, "a/ro/file": 0o640, ".": fs.ModeDir | 0o755} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != mode {
			t.Errorf("mode of %s = %v, want %v", name, info.Mode(), mode)
		}
		if strings.HasPrefix(name, "a") && !info.ModTime().Equal(at) {
			t.Errorf("time of %s = %v", name, info.ModTime())
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "away")); err != nil || target != "/etc" {
		t.Errorf("link to %q, %v", target, err)
	}
	for _, name := range []string{"fifo", "device"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s was created", name)
		}
	}
}

func TestExtractTarStaysInside(t *testing.T) {
	outside := t.TempDir()
	link := func(target string) tar.Header {
		return tar.Header{Typeflag: tar.TypeSymlink, Name: "link", Linkname: target}
	}
	for name, headers := range map[string][]tar.Header{
		"through a link":            {link(outside), regular("link/file", "x", 0o644)},
		"through a relative link":   {link("../"), regular("link/file", "x", 0o644)},
		"onto a link":               {link(filepath.Join(outside, "file")), regular("link", "x", 0o644)},
		"a directory over a link":   {link(outside), {Typeflag: tar.TypeDir, Name: "link", Mode: 0o777}, regular("link/file", "x", 0o644)},
		"with dots":                 {regular("../file", "x", 0o644)},
		"with dots in between":      {regular("a/../../file", "x", 0o644)},
		"with an absolute path":     {regular(filepath.Join(outside, "file"), "x", 0o644)},
		"making a directory beyond": {link(outside), regular("link/dir/file", "x", 0o644)},
	} {
		dir, err := extract(t, headers...)
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		if entries, _ := os.ReadDir(outside); len(entries) > 0 {
			t.Fatalf("%s: wrote %v outside", name, entries)
		}
		if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "file")); err == nil {
			t.Fatalf("%s: wrote next to the directory", name)
		}
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() == 0o777 {
		t.Errorf("the mode outside is %v, %v", info.Mode(), err)
	}
}

func TestExtractTarNoticesAnIncompleteArchive(t *testing.T) {
	data := archiveOf(t, regular("file", strings.Repeat("x", 5000), 0o644)).Bytes()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := ExtractTar(root, bytes.NewReader(data[:2000])); err == nil {
		t.Error("no error")
	}
}
