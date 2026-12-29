package scripts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// fakeDeb is a package that dpkg-deb and apt accept and that holds nothing but
// the content.
func fakeDeb(t *testing.T, name, version, arch, content string) []byte {
	t.Helper()
	archive := func(file, data string) []byte {
		var b bytes.Buffer
		zip := gzip.NewWriter(&b)
		w := tar.NewWriter(zip)
		if err := w.WriteHeader(&tar.Header{Name: file, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(data))
		w.Close()
		zip.Close()
		return b.Bytes()
	}
	var deb bytes.Buffer
	deb.WriteString("!<arch>\n")
	for _, member := range []struct {
		name string
		data []byte
	}{
		{"debian-binary", []byte("2.0\n")},
		{"control.tar.gz", archive("./control", fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: t <t@example.invalid>\nDescription: test\n", name, version, arch))},
		{"data.tar.gz", archive("./usr/share/sp-test", content)},
	} {
		fmt.Fprintf(&deb, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", member.name, 0, 0, 0, "100644", len(member.data))
		deb.Write(member.data)
		if len(member.data)%2 == 1 {
			deb.WriteByte('\n')
		}
	}
	return deb.Bytes()
}

// A release with the real Docker and gpg, its upload, what apt makes of a
// server with an interrupted upload, and what the containers refuse.
func TestReleaseForReal(t *testing.T) {
	docker, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: "/usr/bin/env", Args: []string{"docker", "info"}, Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}})
	if err != nil {
		t.Skipf("Docker does not run: %v %s", err, docker.Stderr)
	}
	c := newCheckout(t)
	c.gpgHome()
	if err := os.Remove(filepath.Join(c.bin, "docker")); err != nil {
		t.Fatal(err)
	}
	c.env["HOME"] = os.Getenv("HOME") // for the settings of Docker
	c.env["SP_SIGNING_KEY"] = c.newKey("releases@example.com", "2y")

	debs := t.TempDir()
	deb := func(name, version, arch, content string) string {
		path := filepath.Join(debs, strings.Join([]string{name, version, arch, content}, "_")+".deb")
		if err := os.WriteFile(path, fakeDeb(t, name, version, arch, content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// make deb takes the packages from here.
	for _, version := range []string{"1.0.0~rc1", "1.0.0", "1.1.0"} {
		for _, arch := range []string{"amd64", "arm64"} {
			c.write("built/simple-panel_"+version+"_"+arch+".deb", string(fakeDeb(t, "simple-panel", version, arch, "x")), 0o644)
		}
	}
	c.program("make", stub+`[ "$1" = deb ] || exit 0
for arg; do case $arg in ARCH=*) a=${arg#*=} ;; VERSION=*) v=${arg#*=} ;; OUT=*) o=${arg#*=} ;; esac; done
cp '`+c.dir+`'"/built/simple-panel_${v}_$a.deb" "$o/"
`)
	c.write(".gitignore", "/dist/\n", 0o644)
	if out, err := c.run("keyring.sh", filepath.Join(c.dir, sourceKeyring)); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	c.git("init", "-q")
	c.git("add", "-A")
	c.git("commit", "-qm", "x")
	release := func(version string) (string, error) {
		c.git("commit", "-q", "--allow-empty", "-m", version)
		c.git("tag", "v"+version)
		return c.run("release.sh", "--without-github", version)
	}
	mustRelease := func(version string) {
		t.Helper()
		if out, err := release(version); err != nil {
			t.Fatalf("release %s: %v\n%s", version, err, out)
		}
	}

	web := filepath.Join(t.TempDir(), "web")
	upload := func() (string, error) { return c.run("upload.sh", web) }
	// candidate is the version that a new server is offered.
	candidate := func() string {
		t.Helper()
		result, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{
			Path: "/usr/bin/env",
			Args: []string{"docker", "run", "--rm", "-i", "--network", "none", "-v", web + ":/r:ro", "debian:13", "bash", "-s"},
			Env:  []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")},
			Stdin: strings.NewReader(`set -e
rm -f /etc/apt/sources.list.d/*
echo 'deb [signed-by=/r/simple-panel-archive-keyring.asc] file:/r stable main' >/etc/apt/sources.list.d/r.list
apt-get -qq -o APT::Update::Error-Mode=any update
apt-cache policy simple-panel | sed -n 's/^  Candidate: //p'
apt-get -qq -o APT::Sandbox::User=root download simple-panel
`),
		})
		if err != nil {
			t.Fatalf("apt: %v\n%s%s", err, result.Stdout, result.Stderr)
		}
		return strings.TrimSpace(result.Stdout)
	}

	mustRelease("1.0.0")
	if out, err := upload(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := candidate(); got != "1.0.0" {
		t.Errorf("offered %s", got)
	}
	for _, lower := range []string{"0.9.0", "1.0.0-rc1"} {
		if out, err := release(lower); err == nil || !strings.Contains(out, "higher than 1.0.0") {
			t.Errorf("release %s: %v\n%s", lower, err, out)
		}
	}
	mustRelease("1.1.0")
	// The connection is lost before the indexes, and before Release.
	for after := 1; after <= 2; after++ {
		os.Remove(filepath.Join(c.bin, "rsync.count"))
		c.failingRsync(after)
		if out, err := upload(); err == nil {
			t.Errorf("it succeeded:\n%s", out)
		}
		if got := candidate(); got != "1.0.0" {
			t.Errorf("lost after %d stages, offered %s", after, got)
		}
	}
	os.Remove(filepath.Join(c.bin, "rsync"))
	if out, err := upload(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := candidate(); got != "1.1.0" {
		t.Errorf("offered %s", got)
	}

	before := c.files("dist/repo")
	for want, path := range map[string]string{
		"already published with other content":           deb("simple-panel", "1.1.0", "arm64", "y"),
		"not a package of simple-panel":                  deb("something-else", "2.0.0", "arm64", "x"),
		"for amd64 or arm64: simple-panel 2.0.0 riscv64": deb("simple-panel", "2.0.0", "riscv64", "x"),
	} {
		out, err := c.run("build-repo.sh", path)
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("%v, want %q:\n%s", err, want, out)
		}
		if after := c.files("dist/repo"); len(after) != len(before) || after["/dist/repo/dists/stable/InRelease"] != before["/dist/repo/dists/stable/InRelease"] {
			t.Errorf("the repository changed:\n%s", out)
		}
	}

	// Three versions stay, by the order of dpkg, for which 1.10.0 is higher than 1.9.0 and than its release candidate.
	for _, step := range []struct{ added, left, stay string }{
		{"1.9.0", "", "1.0.0 1.1.0 1.9.0"},
		{"1.10.0~rc1", "1.0.0", "1.1.0 1.10.0~rc1 1.9.0"},
		{"1.10.0", "1.1.0", "1.10.0 1.10.0~rc1 1.9.0"},
	} {
		before := c.files("dist/repo")
		out, err := c.run("build-repo.sh", deb("simple-panel", step.added, "amd64", "x"), deb("simple-panel", step.added, "arm64", "x"))
		if err != nil {
			t.Fatalf("%s: %v\n%s", step.added, err, out)
		}
		if got := strings.Count(out, "Leaving out "); (step.left == "") != (got == 0) || got > 1 || !strings.Contains(out, "Leaving out "+step.left) && got > 0 {
			t.Errorf("%s: want %q left out:\n%s", step.added, step.left, out)
		}
		after := c.files("dist/repo")
		for _, arch := range []string{"amd64", "arm64"} {
			var packages, listed []string
			for _, version := range strings.Fields(step.stay) {
				packages = append(packages, "/dist/repo/pool/main/s/simple-panel/simple-panel_"+version+"_"+arch+".deb")
			}
			for path := range after {
				if strings.HasSuffix(path, "_"+arch+".deb") {
					listed = append(listed, path)
				}
			}
			slices.Sort(packages)
			slices.Sort(listed)
			index := "/dist/repo/dists/stable/main/binary-" + arch
			if !slices.Equal(packages, listed) || strings.Count(after[index+"/Packages"], "\nVersion: ") != len(packages) {
				t.Errorf("%s: the repository has %q, want %q, and its index says:\n%s", step.added, listed, packages, after[index+"/Packages"])
			}
			// A server that has read the Release file of before still finds the index that it names.
			for path, content := range before {
				if strings.HasPrefix(path, index+"/by-hash/") && after[path] != content {
					t.Errorf("%s: %s is gone", step.added, path)
				}
			}
		}
		if previous := c.files("dist/repo.previous"); len(previous) != len(before) {
			t.Errorf("%s: the repository of before has %d files, want %d", step.added, len(previous), len(before))
		}
	}
}
