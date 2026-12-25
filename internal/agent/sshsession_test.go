package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// bubblewrap mounts nothing on a link, and then no site could log in. So the script has to name the
// place that a link leads to. Here it runs with directories and a bubblewrap of the test.
func TestSSHSessionWithLinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"data/home", "data/root", "data/www/shop.test", "data/www/other.test", "data/log/simple-panel/sites", "data/tmp", "var/tmp",
		"run/user", "etc/simple-panel/ssh", "proc/self"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"home": "data/home", "root": "data/root", "tmp": "data/tmp", "var/www": "../data/www", "var/log": "../data/log", "run/lock": "nowhere"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	program := func(name, text string) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, name := range []string{"etc/simple-panel/ssh/filter", "proc/self/oom_score_adj"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script, err := templateFiles.ReadFile("templates/ssh-session.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Programs are those of this machine, wherever it has them, and every other path is in root.
	var replace []string
	for _, name := range []string{"id", "mkdir", "pwd", "readlink"} {
		if _, err := os.Stat("/usr/bin/" + name); err != nil {
			replace = append(replace, "/usr/bin/"+name, "/bin/"+name)
		}
	}
	replace = append(replace, "/usr/bin/grep", program("grep", "exit 0"), "/usr/bin/bwrap", program("bwrap", `printf '%s\n' "$@"`))
	for _, dir := range []string{"/home", "/root", "/run/", "/tmp", "/var/", "/etc/", "/proc/self/"} {
		for _, before := range []string{" ", "\t", "<", ">", "="} {
			replace = append(replace, before+dir, before+root+dir)
		}
	}
	session := program("session", strings.NewReplacer(replace...).Replace(string(script)))
	// That is sh on Debian. The one of macOS forgets the arguments so far after "command exec".
	res, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: "/bin/dash", Args: []string{session},
		Env: []string{"HOME=" + root + "/var/www/shop.test", "SSH_ORIGINAL_COMMAND=true"}})
	if err != nil {
		t.Fatalf("%v: %s", err, res.Stderr)
	}
	args := strings.Split(res.Stdout, "\n")
	mounted := map[string]string{} // where something is mounted, and the option
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		switch args[i] {
		case "--tmpfs", "--remount-ro", "--dev", "--proc":
			mounted[args[i+1]] = args[i]
			i++
		case "--bind", "--ro-bind", "--bind-try", "--ro-bind-try", "--bind-fd":
			mounted[args[i+2]] = args[i]
			i += 2
		}
	}
	// /home and /tmp are on the same disk here, and /tmp can be below what /home leads to.
	if home, tmp := slices.Index(args, root+"/data/home"), slices.Index(args, root+"/data/tmp"); home > tmp {
		t.Errorf("/home is hidden after /tmp is there: %q", args)
	}
	for path := range mounted {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			t.Errorf("something is mounted on the link %s", path)
		}
	}
	for _, path := range []string{"/data/home", "/data/root", "/data/www", "/data/www/shop.test", "/data/log/simple-panel", "/data/tmp", "/var/tmp", "/run/user"} {
		if mounted[root+path] == "" {
			t.Errorf("nothing is mounted at %s", path)
		}
	}
	if mounted[root+"/nowhere"] != "" || mounted[root+"/run/nowhere"] != "" {
		t.Error("something is mounted where a link leads to nothing")
	}
	if !slices.Contains(args, "--unshare-user") || !slices.Contains(args, "--seccomp") {
		t.Errorf("without a filter: %q", args)
	}
}

// The panel works with a link in the place of its directories, but says that it should not be one.
func TestALinkInThePlaceOfTheSites(t *testing.T) {
	s := newServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	if err := os.Rename(s.at(webDir), s.at("/data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(s.at("/data"), s.at(webDir)); err != nil {
		t.Fatal(err)
	}
	if drift := s.status(spec).Drift; len(drift) != 1 || !strings.Contains(drift[0], webDir+" is a link") {
		t.Errorf("drift %q", drift)
	}
	if err := s.ensureBaseDirs(); err == nil || !strings.Contains(err.Error(), "/etc/fstab") {
		t.Errorf("the directories: %v", err)
	}
}
