package setup

import (
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// addUser creates a user that the owner of the server had before.
func (h *host) addUser(line, shadow string) {
	h.t.Helper()
	name, _, _ := strings.Cut(line, ":")
	h.write("/etc/passwd", h.read("/etc/passwd")+line+"\n")
	h.write("/etc/group", h.read("/etc/group")+name+":x:1000:\n")
	h.write("/etc/shadow", h.read("/etc/shadow")+name+":"+shadow+":20000:0:99999:7:::\n")
	h.mkdir("/home/" + name)
}

func TestAdministratorIsCreated(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	if got := h.read("/home/admin/.ssh/authorized_keys"); got != testKey+"\n" {
		t.Errorf("keys: %q", got)
	}
	if i := h.ran("/usr/sbin/useradd --create-home --user-group --shell /bin/bash --comment Administrator admin"); i < 0 {
		t.Errorf("no user: %v", h.lines())
	}
	if h.passwords["admin"] == "" {
		t.Error("no emergency password")
	}
	i := slices.IndexFunc(h.Calls(), func(c sysruntest.Call) bool { return c.Path == "/usr/sbin/visudo" })
	if i < 0 || h.Calls()[i].Stdin != h.read(sudoersPath) {
		t.Error("visudo did not check the file")
	}
}

func TestExistingAdministratorKeepsWhatHeHas(t *testing.T) {
	const user = "eve:x:1000:1000:Eve:/home/eve:/bin/bash"
	a := answers()
	a.AdminUser = "eve"
	for _, tt := range []struct{ name, shadow, keys, want string }{
		{"no file", "$y$hash", "", testKey + "\n"},
		{"other keys", "$y$hash", "# mine\n" + otherKey + "\n", "# mine\n" + otherKey + "\n" + testKey + "\n"},
		{"no line end", "$y$hash", otherKey, otherKey + "\n" + testKey + "\n"},
		{"there with another comment", "$y$hash", strings.TrimSuffix(testKey, "admin@laptop") + "eve\n", strings.TrimSuffix(testKey, "admin@laptop") + "eve\n"},
		// Such a line allows only one command.
		{"there with options", "$y$hash", "command=\"date\" " + testKey + "\n", "command=\"date\" " + testKey + "\n" + testKey + "\n"},
		{"locked password", "!$y$hash", "", testKey + "\n"},
		{"no password", "*", "", testKey + "\n"},
		{"empty password", "", "", testKey + "\n"},
	} {
		h := newHost(t)
		h.addUser(user, tt.shadow)
		if tt.keys != "" {
			h.write("/home/eve/.ssh/authorized_keys", tt.keys)
		}
		h.mustSetup(a)
		if got := h.read("/home/eve/.ssh/authorized_keys"); got != tt.want {
			t.Errorf("%s: keys %q, want %q", tt.name, got, tt.want)
		}
		if usable := strings.HasPrefix(tt.shadow, "$"); (h.passwords["eve"] == "") != usable {
			t.Errorf("%s: emergency password %q", tt.name, h.passwords["eve"])
		}
		for _, line := range h.lines() {
			if strings.Contains(line, "useradd") {
				t.Errorf("%s: %s", tt.name, line)
			}
		}
	}
}

func TestReplacedKeyDoesNotComeBack(t *testing.T) {
	h := newHost(t)
	h.mustSetup(answers())
	h.write("/home/admin/.ssh/authorized_keys", otherKey+"\n")
	h.mustSetup(answers())
	if got := h.read("/home/admin/.ssh/authorized_keys"); got != otherKey+"\n" {
		t.Errorf("keys: %q", got)
	}
}

func TestUnsuitableAdministratorIsRefusedBeforeAnyChange(t *testing.T) {
	for name, tt := range map[string]struct {
		user    string
		prepare func(*host)
		want    string
	}{
		"root":             {"root", nil, "account of the system"},
		"system user":      {"www-data", nil, "account of the system"},
		"group exists":     {"staff", nil, "a group with this name"},
		"directory exists": {"bob", func(h *host) { h.mkdir("/home/bob") }, "/home/bob exists"},
		"no shell":         {"bob", func(h *host) { h.addUser("bob:x:1000:1000::/home/bob:/usr/sbin/nologin", "*") }, "/usr/sbin/nologin"},
		"no home": {"bob", func(h *host) {
			h.addUser("bob:x:1000:1000::/srv/bob:/bin/bash", "*")
		}, "/srv/bob does not exist"},
		"group of root": {"bob", func(h *host) { h.addUser("bob:x:1000:0::/home/bob:/bin/bash", "*") }, "account of the system"},
		"bad name":      {"Bob;", nil, "invalid user name"},
	} {
		h := newHost(t)
		if tt.prepare != nil {
			tt.prepare(h)
		}
		before := h.snapshot()
		a := answers()
		a.AdminUser = tt.user
		if err := h.setup(a); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
		if len(h.snapshot()) != len(before) {
			t.Errorf("%s: something was written", name)
		}
	}
}

func TestParseUserNameAndEmail(t *testing.T) {
	for name, ok := range map[string]bool{
		"admin": true, "a": true, "bob-2": true, "web_admin": true, strings.Repeat("a", 32): true,
		"": false, "Admin": false, "1a": false, "-a": false, "a-": false, "a b": false, "a\nb": false, "a.b": false, "ALL": false, "zażółć": false,
		strings.Repeat("a", 33): false, "mysql": false, "nginx": false, "sp_example_com_123456": false,
	} {
		if _, err := ParseUserName(name); (err == nil) != ok {
			t.Errorf("user %q: %v", name, err)
		}
	}
	for address, want := range map[string]string{
		"a@example.com": "a@example.com", " A.b+c@Mail.Example.com\n": "A.b+c@Mail.Example.com",
		"": "", "a": "", "a@": "", "@example.com": "", "a@localhost": "", "a b@example.com": "", "a@b@example.com": "", "a@example.com\nx": "",
		"a@żółw.pl": "", ".a@example.com": "", "a..b@example.com": "", "\"a b\"@example.com": "", "A <a@example.com>": "",
	} {
		if got, err := ParseEmail(address); got != want || (err == nil) != (want != "") {
			t.Errorf("e-mail %q: %q, %v", address, got, err)
		}
	}
}
