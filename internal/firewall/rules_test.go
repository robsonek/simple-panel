package firewall

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
)

// The files are from a real ufw, with rules of every form.
func TestTheFilesOfUfwAreRead(t *testing.T) {
	root := t.TempDir()
	firewalltest.New().Write(t, root)
	for _, name := range []string{"user.rules", "user6.rules"} {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "/etc/ufw", name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := readFiles(root)
	if err != nil || !f.ipv6 || !f.refuses {
		t.Fatalf("%+v, %v", f, err)
	}
	var names []string
	for _, l := range f.lines {
		if name := l.String(); !slices.Contains(names, name) {
			names = append(names, name)
		}
		// The words name exactly this rule: ufw finds it, and only that one.
		u := firewalltest.New()
		if _, err := u.Run(append(l.words(false), "comment", l.comment)); err != nil {
			t.Errorf("%s: %v", l, err)
			continue
		}
		had := len(u.Has())
		if _, err := u.Run(append([]string{"delete"}, l.words(true)...)); err != nil {
			t.Errorf("%s: %v", l, err)
		}
		if left := len(u.Has()); left != had-1 {
			t.Errorf("%s: %d of %d are left", l, left, had)
		}
	}
	want, err := os.ReadFile("testdata/added.txt")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(want)) {
		line, _, _ = strings.Cut(strings.TrimSpace(line), " comment ")
		if !strings.HasPrefix(line, "ufw ") || strings.Contains(line, " route ") || strings.Contains(line, " out ") {
			continue
		}
		if !slices.Contains(names, line) {
			t.Errorf("nobody has called a rule %q", line)
		}
	}
}

func TestWhatCannotBeReadIsAnError(t *testing.T) {
	for path, content := range map[string]string{
		"/etc/ufw/user.rules":     "### tuple ### allow tcp 22 in\n",
		"/etc/ufw/user6.rules":    "### tuple ### permit tcp 22 ::/0 any ::/0 in\n",
		"/etc/ufw/user.rules/x":   "", // it is a directory
		"/etc/default/ufw/x":      "",
		"/etc/ufw/user6.rules/x ": "",
	} {
		root := t.TempDir()
		firewalltest.New("allow 22/tcp").Write(t, root)
		path = filepath.Join(root, strings.TrimSpace(path))
		if strings.HasSuffix(path, "/x") {
			path = filepath.Dir(path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if f, err := readFiles(root); err == nil {
			t.Errorf("%s: %+v", path, f)
		}
	}
}
