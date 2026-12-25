package scripts

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// publish writes a repository as build-repo.sh does, as far as the upload
// cares: the indexes named by Release, also by their hash, and the package.
func (c *checkout) publish(version string) {
	c.t.Helper()
	deb := "pool/main/s/simple-panel/simple-panel_" + version + "_amd64.deb"
	packages := "Filename: " + deb + "\n"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(packages)))
	release := " " + hash + " 1 main/binary-amd64/Packages\n"
	for name, content := range map[string]string{
		deb: "package " + version,
		"dists/stable/main/binary-amd64/Packages":               packages,
		"dists/stable/main/binary-amd64/by-hash/SHA256/" + hash: packages,
		"dists/stable/InRelease":                                release, "dists/stable/Release": release, "dists/stable/Release.gpg": "signature " + version,
		"install.sh": "repo_url='https://packages.example.com'\n# installer " + version, "simple-panel-archive-keyring.asc": "key " + version,
	} {
		c.write("dist/repo/"+name, content, 0o644)
	}
}

// readable is what apt needs of a web server: what InRelease names is there, and
// so are the packages that this names. It returns the package offered.
func readable(t *testing.T, web string) string {
	t.Helper()
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(web, name))
		if err != nil {
			t.Errorf("the server lacks %s", name)
		}
		return string(data)
	}
	hash := regexp.MustCompile(`[0-9a-f]{64}`).FindString(read("dists/stable/InRelease"))
	deb := strings.TrimPrefix(strings.TrimSpace(read("dists/stable/main/binary-amd64/by-hash/SHA256/"+hash)), "Filename: ")
	read(deb)
	return deb
}

// failingRsync lets so many uploads work and then loses the connection.
func (c *checkout) failingRsync(after int) {
	// Some versions of rsync start themselves once more for the other side.
	c.program("rsync", fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *--server*) exec /usr/bin/rsync \"$@\" ;; esac\necho >>\"$0.count\"\n[ \"$(wc -l <\"$0.count\")\" -le %d ] || exit 12\nexec /usr/bin/rsync \"$@\"\n", after))
}

func TestUploadCanBeInterruptedBetweenItsStages(t *testing.T) {
	c := newCheckout(t)
	web := filepath.Join(t.TempDir(), "web")
	c.publish("1.0.0")
	if out, err := c.run("upload.sh", web); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if deb := readable(t, web); !strings.Contains(deb, "1.0.0") {
		t.Fatalf("offered %s", deb)
	}
	c.publish("2.0.0")
	for after := range 4 {
		os.Remove(filepath.Join(c.bin, "rsync.count"))
		c.failingRsync(after)
		out, err := c.run("upload.sh", web)
		if err == nil {
			t.Errorf("lost after %d stages, it succeeded:\n%s", after, out)
		}
		release := "1.0.0"
		if after == 3 {
			release = "2.0.0"
		}
		if deb := readable(t, web); !strings.Contains(deb, release) {
			t.Errorf("lost after %d stages, the server offers %s\n%s", after, deb, out)
		}
		// After a change of the signing key, only the previous installer accepts both.
		if data, _ := os.ReadFile(filepath.Join(web, "install.sh")); !strings.HasSuffix(string(data), "# installer 1.0.0") {
			t.Errorf("lost after %d stages, the server has the %s", after, data)
		}
	}
	os.Remove(filepath.Join(c.bin, "rsync"))
	if out, err := c.run("upload.sh", web); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if deb := readable(t, web); !strings.Contains(deb, "2.0.0") {
		t.Errorf("offered %s", deb)
	}
	for _, name := range []string{"install.sh", "simple-panel-archive-keyring.asc", "dists/stable/Release.gpg"} {
		if data, _ := os.ReadFile(filepath.Join(web, name)); !strings.Contains(string(data), "2.0.0") {
			t.Errorf("%s: %q", name, data)
		}
	}
}

func TestUploadDryRunAndDestination(t *testing.T) {
	c := newCheckout(t)
	c.publish("1.0.0")
	web := filepath.Join(t.TempDir(), "web")
	if err := os.Mkdir(web, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := c.run("upload.sh", "--dry-run", web)
	if err != nil || !strings.Contains(out, "simple-panel_1.0.0_amd64.deb") || !strings.Contains(out, "InRelease") {
		t.Errorf("%v\n%s", err, out)
	}
	if left, _ := os.ReadDir(web); len(left) > 0 {
		t.Errorf("a dry run wrote %v", left)
	}
	for _, args := range [][]string{{}, {"--dry-run"}, {""}, {"/"}, {"user@host:"}, {web, "another"}, {"--delete"}} {
		c.failingRsync(0)
		if out, err := c.run("upload.sh", args...); err == nil || !strings.Contains(out, "usage") {
			t.Errorf("upload.sh %q: %v\n%s", args, err, out)
		}
	}
	os.RemoveAll(filepath.Join(c.dir, "dist"))
	if out, err := c.run("upload.sh", web); err == nil || !strings.Contains(out, "no repository") {
		t.Errorf("%v\n%s", err, out)
	}
}

// buildDocs writes a documentation as "make docs" does, with one page.
func (c *checkout) buildDocs(page string) {
	c.t.Helper()
	os.RemoveAll(filepath.Join(c.dir, "dist", "docs"))
	for _, name := range []string{"index.html", "docs/index.html", "docs/style.css", "docs/" + page} {
		c.write("dist/docs/"+name, "docs with "+page, 0o644)
	}
}

// The documentation is next to the packages, which its upload must not touch, whereas a page that
// is gone must not stay.
func TestUploadOfTheDocumentationLeavesTheRepositoryAlone(t *testing.T) {
	c := newCheckout(t)
	web := filepath.Join(t.TempDir(), "web")
	c.publish("1.0.0")
	c.write("dist/repo/pool/docs/keep", "x", 0o644)
	if out, err := c.run("upload.sh", web); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	own := filepath.Join(web, ".nojekyll")
	if err := os.WriteFile(own, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.buildDocs("old.html")
	if out, err := c.run("upload-docs.sh", web); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	c.buildDocs("new.html")
	out, err := c.run("upload-docs.sh", "--dry-run", web)
	if err != nil || !strings.Contains(out, "new.html") || !regexp.MustCompile(`delet.*old\.html`).MatchString(out) {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(web, "docs", "old.html")); err != nil {
		t.Errorf("the dry run did something: %v", err)
	}
	if out, err := c.run("upload-docs.sh", web); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(web, "docs", "old.html")); !os.IsNotExist(err) {
		t.Errorf("a page that is gone is still there: %v", err)
	}
	for _, name := range []string{"index.html", "docs/index.html", "docs/new.html"} {
		if data, _ := os.ReadFile(filepath.Join(web, name)); string(data) != "docs with new.html" {
			t.Errorf("%s: %q", name, data)
		}
	}
	readable(t, web)
	for _, name := range []string{"install.sh", "simple-panel-archive-keyring.asc", ".nojekyll", "pool/docs/keep"} {
		if _, err := os.Stat(filepath.Join(web, name)); err != nil {
			t.Error(err)
		}
	}

	// And the next upload of the packages leaves the documentation alone.
	c.publish("2.0.0")
	if out, err := c.run("upload.sh", web); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if data, _ := os.ReadFile(filepath.Join(web, "docs", "new.html")); string(data) != "docs with new.html" {
		t.Errorf("%q", data)
	}
}

func TestUploadOfTheDocumentationRefuses(t *testing.T) {
	c := newCheckout(t)
	web := t.TempDir()
	c.buildDocs("a.html")
	for _, args := range [][]string{{}, {"--dry-run"}, {""}, {"/"}, {"user@host:"}, {web, "another"}, {"--delete"}} {
		if out, err := c.run("upload-docs.sh", args...); err == nil || !strings.Contains(out, "usage") {
			t.Errorf("upload-docs.sh %q: %v\n%s", args, err, out)
		}
	}
	// With nothing to upload, it would delete everything there.
	if err := os.MkdirAll(filepath.Join(web, "docs", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"docs/style.css", "docs/index.html", "index.html", "."} {
		c.buildDocs("a.html")
		os.RemoveAll(filepath.Join(c.dir, "dist", "docs", gone))
		if out, err := c.run("upload-docs.sh", web); err == nil || !strings.Contains(out, "make docs") {
			t.Errorf("without %s: %v\n%s", gone, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(web, "docs", "a")); err != nil {
		t.Error(err)
	}
}
