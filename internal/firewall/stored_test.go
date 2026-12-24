package firewall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// server returns the root of a server with these files of ufw.
func server(t *testing.T, settings, rules, rules6 string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "/proc/sys/net/ipv6"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{"/etc/default/ufw": settings, "/etc/ufw/user.rules": rules, "/etc/ufw/user6.rules": rules6} {
		if content == "" {
			continue
		}
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func stored(t *testing.T, settings, rules, rules6 string) Stored {
	t.Helper()
	s, err := ReadStored(server(t, settings, rules, rules6))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The files and the output are those of ufw 0.36.2.
func TestStoredHasTheRulesByTheirText(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	s := stored(t, "# ...\nIPV6=yes\nDEFAULT_INPUT_POLICY=\"DROP\"\n", read("user.rules"), read("user6.rules"))
	want := map[string]bool{}
	for line := range strings.Lines(read("added.txt")) {
		text, _, _ := strings.Cut(strings.TrimSpace(line), " comment ")
		if !strings.HasPrefix(text, "ufw ") || strings.HasPrefix(text, "ufw route ") {
			continue
		}
		want[text] = true
		if v4, v6 := s.Places(text); v4 < 0 && v6 < 0 {
			t.Errorf("%q is in no file", text)
		}
	}
	for i := range s.byText {
		for text := range s.byText[i] {
			if !want[text] {
				t.Errorf("ufw does not print %q", text)
			}
		}
	}
	for text, whole := range map[string]bool{
		"ufw allow 22/tcp": true, "ufw allow 'My SSH'": true, "ufw deny in on eth0": true, "ufw limit log 23": true,
		"ufw allow 27": false, "ufw allow 24/tcp": false, "ufw allow 9999": false,
	} {
		if s.Whole(text) != whole {
			t.Errorf("%s: whole %v", text, !whole)
		}
	}
	if v4, v6 := s.Places("ufw deny 25"); v4 != 6 || v6 != 7 {
		t.Errorf("places %d and %d", v4, v6)
	}
}

func TestStoredWithoutIPv6(t *testing.T) {
	const tuple = "### tuple ### allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in\n"
	left := strings.ReplaceAll(tuple, "0.0.0.0/0", "::/0") // from before it was turned off
	for _, settings := range []string{"IPV6=no\n", "IPV6=\"no\"\n", "#IPV6=yes\n", "", "IPV6=yes\nIPV6=no\n"} {
		s := stored(t, settings, tuple, left)
		if v4, v6 := s.Places("ufw allow 22/tcp"); s.IPv6 || !s.Whole("ufw allow 22/tcp") || v4 != 0 || v6 != -1 {
			t.Errorf("%+v", s)
		}
	}
	root := server(t, "IPV6=yes\n", tuple, left)
	if err := os.RemoveAll(filepath.Join(root, "/proc")); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadStored(root); err != nil || s.IPv6 {
		t.Errorf("a kernel without IPv6: %+v, %v", s, err)
	}
	if s := stored(t, "IPV6=yes\n", "", ""); !s.IPv6 || s.Whole("ufw allow 22/tcp") {
		t.Errorf("without files: %+v", s)
	}
}
