package setup

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/robsonek/simple-panel/internal/ident"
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

func TestTheSetupCreatesNobody(t *testing.T) {
	h := newHost(t)
	before := h.read("/etc/passwd")
	h.mustSetup(answers())
	if got := h.read("/home/admin/.ssh/authorized_keys"); got != testKey+"\n" || h.read("/etc/passwd") != before {
		t.Errorf("keys: %q, users: %q", got, h.read("/etc/passwd"))
	}
	if h.passwords["admin"] == "" {
		t.Error("no emergency password")
	}
	if rules := h.read(sudoersPath); strings.Contains(rules, "ALL") || !strings.Contains(rules, "SSH_USER_AUTH") {
		t.Errorf("sudo: %q", rules)
	}
	i := slices.IndexFunc(h.Calls(), func(c sysruntest.Call) bool { return c.Path == "/usr/sbin/visudo" })
	if i < 0 || h.Calls()[i].Stdin != h.read(sudoersPath) {
		t.Error("visudo did not check the file")
	}
}

// Whoever starts the setup is the administrator until its end, and then stays it. That is said before the first change.
func TestWhoTheAdministratorIs(t *testing.T) {
	const eve = "eve:x:1000:1000:Eve:/home/eve:/bin/bash"
	who := func(h *host, sudoUser string) (string, bool, error) {
		h.start(h.root)
		h.getenv = func(name string) string { return map[string]string{"SUDO_USER": sudoUser}[name] }
		if err := h.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
		return h.Administrator(t.Context())
	}
	h := newHost(t)
	h.addUser(eve, "$y$hash")
	h.write("/home/eve/.ssh/authorized_keys", "# mine\ncommand=\"date\" "+testKey+"\n"+otherKey+"\n")
	h.write("/root/.ssh/authorized_keys", "no-pty,command=\"echo use another name\" "+testKey+"\n")
	before := h.snapshot()
	for _, tt := range []struct {
		sudo, want, why string
		hasKey          bool
	}{
		{"eve", "eve", "who has started this with sudo", true},
		{"admin", "admin", "who has started this with sudo", false},
		{"", "root", "because nobody has started this with sudo", false},
		{"root", "root", "because nobody has started this with sudo", false},
	} {
		name, hasKey, err := who(h, tt.sudo)
		if err != nil || name != tt.want || hasKey != tt.hasKey || !strings.Contains(h.out.String(), "The administrator of this server is "+tt.want+", "+tt.why) || !strings.Contains(h.out.String(), "Ctrl-C") {
			t.Errorf("%q: %s, %v, %v\n%s", tt.sudo, name, hasKey, err, h.out)
		}
	}
	if !maps.Equal(h.snapshot(), before) {
		t.Error("something was changed")
	}

	// Another one starts the next run, before the first has ended and afterwards.
	a := Answers{Email: "a@example.com", AdminUser: "eve"}
	h.fail["/test/install nginx"] = "no network"
	if err := h.setup(a); err == nil {
		t.Fatal("no error")
	}
	clear(h.fail)
	for sudo, want := range map[string]string{"admin": "admin", "": "root"} {
		if name, _, err := who(h, sudo); err != nil || name != want || !strings.Contains(h.out.String(), "and no longer eve as in the earlier run") {
			t.Errorf("after an unfinished run, %q: %s, %v\n%s", sudo, name, err, h.out)
		}
	}
	h.mustSetup(*h.Earlier())
	if !strings.Contains(h.out.String(), "ssh eve@203.0.113.7") {
		t.Errorf("the end names somebody else:\n%s", h.out)
	}
	for _, sudo := range []string{"admin", ""} {
		if name, hasKey, err := who(h, sudo); err != nil || name != "eve" || !hasKey {
			t.Errorf("later, %q: %s, %v, %v", sudo, name, hasKey, err)
		}
	}
	if keys := h.read("/home/eve/.ssh/authorized_keys"); strings.Count(keys, "ssh-") != 2 || h.record.AdminKey != (ident.SSHKey{}) || h.passwords["eve"] != "" {
		t.Errorf("he had all, and got something: %q, %+v, %q", keys, h.record, h.passwords)
	}
}

// Without a key he could not log in once SSH accepts nothing else.
func TestAnAdministratorNeedsAKey(t *testing.T) {
	h := newHost(t)
	a := answers()
	a.AdminKey = ident.SSHKey{}
	for name, keys := range map[string]string{
		"no file": "", "a comment": "# none\n", "a command": "command=\"date\" " + testKey + "\n", "another type": "ssh-dss AAAAB3NzaC1kc3M= x\n",
		"no terminal": "restrict " + testKey + "\n", "none at the end": "pty,no-pty " + testKey + "\n", "an end": "expiry-time=\"20300101\" " + testKey + "\n",
		"certificates": "cert-authority " + testKey + "\n", "the first line counts": "command=\"date\" " + testKey + "\n" + testKey + "\n",
	} {
		h.write("/home/admin/.ssh/authorized_keys", keys)
		before := h.snapshot()
		if err := h.setup(a); err == nil || !strings.Contains(err.Error(), "no key of admin") || !maps.Equal(h.snapshot(), before) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// What keeps nobody from a session does not matter, and stays as it is.
	for options, limited := range map[string]bool{"no-agent-forwarding,no-X11-forwarding ": false, "restrict,PTY ": false, "from=\"192.0.2.0/24\" ": true, "from=\"192.0.2.0/24\" " + testKey + "\n" + otherKey + " #": false} {
		h := newHost(t)
		keys := options + testKey + "\n"
		h.write("/home/admin/.ssh/authorized_keys", keys)
		h.mustSetup(a)
		if got := h.read("/home/admin/.ssh/authorized_keys"); got != keys || strings.Contains(h.out.String(), "lets admin in from some addresses only. Make sure") != limited {
			t.Errorf("%q: %q\n%s", options, got, h.out)
		}
		h = newHost(t)
		h.write("/home/admin/.ssh/authorized_keys", keys)
		h.mustSetup(answers()) // the same key is given
		if got := h.read("/home/admin/.ssh/authorized_keys"); got != keys {
			t.Errorf("%q, given: %q", options, got)
		}
	}
	// sshd accepts shorter ones than the setup takes from somebody, unless it says something else.
	h.write("/home/admin/.ssh/authorized_keys", rsaKey(t, 2048)+"\n")
	h.write("/etc/ssh/sshd_config.d/70-rsa.conf", "RequiredRSASize 3072\n")
	if err := h.setup(a); err == nil || !strings.Contains(err.Error(), "no key of admin") {
		t.Errorf("a key that is too short for sshd: %v", err)
	}
	h.remove("/etc/ssh/sshd_config.d/70-rsa.conf")
	h.mustSetup(a)
}

func TestRootAsTheAdministrator(t *testing.T) {
	h := newHost(t)
	const file = "/root/.ssh/authorized_keys"
	const hint = "command=\"echo use another name\" " + otherKey + "\n"
	h.write(file, hint)
	a := answers()
	a.AdminUser = "root"
	h.mustSetup(a)
	if got := h.read(file); got != hint+testKey+"\n" || h.passwords["root"] == "" || !strings.Contains(h.out.String(), "ssh root@panel.example.com") {
		t.Errorf("%q, %q\n%s", got, h.passwords, h.out)
	}
	// sshd takes the first line with a key, so another one below would not help.
	h = newHost(t)
	h.write(file, "# of the provider\n"+strings.Replace(hint, otherKey, testKey, 1))
	before := h.snapshot()
	if err := h.setup(a); err == nil || !strings.Contains(err.Error(), "line 2 of /root/.ssh/authorized_keys has it already, and there it only runs a command") || !strings.Contains(err.Error(), "or start this with sudo") || !maps.Equal(h.snapshot(), before) {
		t.Errorf("the key of the provider: %v", err)
	}
	h = newHost(t)
	h.write("/home/admin/.ssh/authorized_keys", strings.Replace(hint, otherKey, testKey, 1))
	if err := h.setup(answers()); err == nil || !strings.HasSuffix(err.Error(), "Remove that line") {
		t.Errorf("somebody has started it with sudo already: %v", err)
	}
	for _, value := range []string{"no", "forced-commands-only"} {
		h := newHost(t)
		h.write("/etc/ssh/sshd_config.d/70-root.conf", "PermitRootLogin "+value+"\n")
		before := h.snapshot()
		if err := h.setup(a); err == nil || !strings.Contains(err.Error(), "SSH does not let root log in (PermitRootLogin "+value+"). Start this with sudo") || !maps.Equal(h.snapshot(), before) {
			t.Errorf("%s: %v", value, err)
		}
	}
}

func TestExistingAdministratorKeepsWhatHeHas(t *testing.T) {
	t.Parallel()
	const user = "eve:x:1000:1000:Eve:/home/eve:/bin/bash"
	a := answers()
	a.AdminUser = "eve"
	for _, tt := range []struct{ name, shadow, keys, want string }{
		{"no file", "$y$hash", "", testKey + "\n"},
		{"other keys", "$y$hash", "# mine\n" + otherKey + "\n", "# mine\n" + otherKey + "\n" + testKey + "\n"},
		{"no line end", "$y$hash", otherKey, otherKey + "\n" + testKey + "\n"},
		{"there with another comment", "$y$hash", strings.TrimSuffix(testKey, "admin@laptop") + "eve\n", strings.TrimSuffix(testKey, "admin@laptop") + "eve\n"},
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
	}
}

func TestAdministratorThatSSHRefuses(t *testing.T) {
	t.Parallel()
	const file = "/etc/ssh/sshd_config.d/70-users.conf"
	const limited = "SSH lets admin in from some addresses only"
	for _, tt := range []struct {
		name, user, conf string
		want             []string // parts of the reason; nil if accepted
	}{
		{"denied from everywhere", "admin", "DenyUsers admin@*\n", []string{`"DenyUsers admin@*"`, "delete it"}},
		{"everybody denied from everywhere", "admin", "DenyUsers bob *@*\n", []string{`"DenyUsers bob"`}},
		{"allowed from nowhere", "admin", "AllowUsers admin@!10.0.0.1\n", []string{`"AllowUsers admin@!10.0.0.1 admin"`}},
		{"allowed from everywhere", "admin", "AllowUsers admin@*\n", nil},
		{"others only", "admin", "AllowUsers root bob\n", []string{file, `"AllowUsers root bob"`, `"AllowUsers root bob admin"`}},
		{"two lines", "admin", "AllowUsers root\nAllowUsers bob\n", []string{`"AllowUsers root admin"`}},
		{"named", "admin", "AllowUsers root\nAllowUsers admin\n", nil},
		{"pattern", "admin", "AllowUsers ad*\n", nil},
		{"one character", "admin", "AllowUsers admi?\n", nil},
		{"not a pattern of sshd", "admin", "AllowUsers [a-z]dmin\n", []string{`"AllowUsers [a-z]dmin admin"`}},
		{"from some addresses", "admin", "AllowUsers admin@10.0.0.0/8\n", nil},
		{"groups", "admin", "AllowGroups ssh wheel\n", []string{`"AllowGroups ssh wheel admin"`}},
		{"own group", "admin", "AllowGroups admin\n", nil},
		{"denied", "admin", "DenyUsers bob adm*\n", []string{`"DenyUsers bob adm*"`, `"DenyUsers bob"`}},
		{"only denied", "admin", "denyusers admin\n", []string{`"denyusers admin"`, "delete it"}},
		{"denied elsewhere", "admin", "DenyUsers admin@192.0.2.1\n", nil},
		{"group denied", "admin", "DenyGroups admin\n", []string{"delete it"}},
		{"existing user, supplementary group", "eve", "AllowGroups staff\n", nil},
		{"existing user, another group", "eve", "AllowGroups nobody\n", []string{`"AllowGroups nobody eve"`}},
		{"existing user, group denied", "eve", "DenyGroups staff x\n", []string{`"DenyGroups x"`}},
	} {
		h := newHost(t)
		h.addUser("eve:x:1000:1000:Eve:/home/eve:/bin/bash", "$y$hash")
		h.write("/etc/group", strings.Replace(h.read("/etc/group"), "staff:x:50:", "staff:x:50:bob,eve", 1))
		h.write(file, tt.conf)
		before := h.snapshot()
		a := answers()
		a.AdminUser = tt.user
		err := h.setup(a)
		if tt.want == nil {
			if err != nil {
				t.Errorf("%s: %v", tt.name, err)
			}
			// Before the first change, and at the end, where it is seen.
			said := strings.Count(h.out.String(), limited)
			if want := map[bool]int{true: 2}[strings.Contains(tt.name, "some addresses") || strings.Contains(tt.name, "elsewhere")]; said != want {
				t.Errorf("%s: warned %d times, want %d:\n%s", tt.name, said, want, h.out)
			}
			continue
		}
		for _, want := range tt.want {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: no %s in: %v", tt.name, want, err)
			}
		}
		if len(h.snapshot()) != len(before) {
			t.Errorf("%s: something was written", tt.name)
		}
	}
}

// sshd leaves Match blocks out unless it is asked about a user, and what is in them replaces
// the general lists.
func TestAdministratorThatAMatchBlockRefuses(t *testing.T) {
	t.Parallel()
	const file = "/etc/ssh/sshd_config.d/70-users.conf"
	const session = "192.0.2.9"
	const some = "SSH does not let %s in on some connections, because " + file
	for name, tt := range map[string]struct {
		conf    string
		unknown bool     // the setup does not run in an SSH session
		want    []string // parts of the reason; nil if accepted
		limit   string   // the warning, if accepted
	}{
		"denied":                    {conf: "Match User %s\nDenyUsers %s\n", want: []string{file, `"DenyUsers %s" below "Match User %s"`, "delete it", "systemctl reload ssh"}},
		"denied group":              {conf: "Match User %s\nDenyGroups %s x\n", want: []string{`"DenyGroups %s x" below "Match User %s"`, `"DenyGroups x"`}},
		"others only":               {conf: "Match User %s\nAllowUsers bob\n", want: []string{`"AllowUsers bob" below "Match User %s"`, `"AllowUsers bob %s"`}},
		"other groups":              {conf: "Match User %s\nAllowGroups wheel\n", want: []string{`"AllowGroups wheel" below "Match User %s"`, `"AllowGroups wheel %s"`}},
		"instead of the general":    {conf: "AllowUsers bob\nMatch User %s\nAllowUsers %s\n"},
		"the general does not help": {conf: "AllowUsers %s\nMatch User %s\nAllowUsers bob\n", want: []string{`"AllowUsers bob" below`}},
		"other lists add up":        {conf: "AllowGroups wheel\nMatch User %s\nAllowUsers %s\n", want: []string{`"AllowGroups wheel". Change`}},
		"somebody else":             {conf: "Match User bob\nDenyUsers %s\n"},
		"his group":                 {conf: "Match Group %s\nDenyUsers %s\n", want: []string{`"DenyUsers %s" below "Match Group %s"`}},
		"another group":             {conf: "Match Group wheel\nDenyUsers %s\n"},

		"his address":                   {conf: "Match Address 192.0.2.0/24\nDenyUsers %s\n", want: []string{`"DenyUsers %s" below "Match Address 192.0.2.0/24"`}},
		"only his address":              {conf: "DenyUsers %s\nMatch Address 192.0.2.0/24\nDenyUsers bob\n"},
		"another address":               {conf: "Match Address 10.0.0.0/8\nDenyUsers %s\n", limit: some},
		"some address":                  {conf: "Match Address 192.0.2.0/24\nDenyUsers %s\n", unknown: true, limit: some},
		"probably his address":          {conf: "Match Address 0.0.0.0/0\nDenyUsers %s\n", unknown: true, limit: some},
		"some address and himself":      {conf: "Match Address 0.0.0.0/0\nDenyUsers %s\nMatch User %s\nDenyUsers %s\n", unknown: true, want: []string{`below "Match User %s"`}},
		"for him, from another address": {conf: "Match User %s Address 10.0.0.0/8\nAllowGroups wheel\n", limit: some},
	} {
		for _, user := range []string{"admin", "eve"} {
			name := name + ", " + user
			fill := func(text string) string { return strings.ReplaceAll(text, "%s", user) }
			h := newHost(t)
			h.addUser("eve:x:1000:1000:Eve:/home/eve:/bin/bash", "$y$hash")
			h.write(file, fill(tt.conf))
			if !tt.unknown {
				h.sessions = []string{"eve 10.0.0.9"} // who does not run it
				h.inSession(session)
			}
			before := h.snapshot()
			a := answers()
			a.AdminUser = user
			err := h.setup(a)
			if tt.want == nil {
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
				want := map[bool]int{true: 2}[tt.limit != ""]
				if said := strings.Count(h.out.String(), "SSH does not let"); said != want || want > 0 && strings.Count(h.out.String(), fill(tt.limit)) != want {
					t.Errorf("%s: warned %d times, want %d:\n%s", name, said, want, h.out)
				}
				continue
			}
			for _, want := range tt.want {
				if err == nil || !strings.Contains(err.Error(), fill(want)) {
					t.Errorf("%s: no %s in: %v", name, fill(want), err)
				}
			}
			if !maps.Equal(h.snapshot(), before) {
				t.Errorf("%s: something was changed", name)
			}
		}
	}
}

// The key would be written, but not read by the SSH server.
func TestKeyThatSSHWouldNotRead(t *testing.T) {
	t.Parallel()
	const file = "/etc/ssh/sshd_config.d/70-keys.conf"
	for name, tt := range map[string]struct {
		conf string
		want string // part of the reason; "" if accepted, "some" if there is a warning
	}{
		"central directory":     {"AuthorizedKeysFile /etc/ssh/keys/%u\n", `reads /etc/ssh/keys/%u (` + file + ` has the line "AuthorizedKeysFile /etc/ssh/keys/%u"). Add .ssh/authorized_keys to that line`},
		"none":                  {"AuthorizedKeysFile none\n", "reads none"},
		"another name":          {"AuthorizedKeysFile .ssh/keys\n", "reads .ssh/keys"},
		"one of several":        {"AuthorizedKeysFile /etc/ssh/keys/%u .ssh/authorized_keys\n", ""},
		"with the home":         {"AuthorizedKeysFile %h/.ssh/authorized_keys\n", ""},
		"with home and user":    {"AuthorizedKeysFile /home/%u/.ssh/./authorized_keys\n", ""},
		"for the administrator": {"Match User admin\nAuthorizedKeysFile /etc/ssh/keys/%u\n", "reads /etc/ssh/keys/%u"},
		"for somebody else":     {"Match User bob\nAuthorizedKeysFile /etc/ssh/keys/%u\n", ""},
		"no keys at all":        {"PubkeyAuthentication no\n", "accepts no keys"},
		"refused":               {"Match User admin\nRefuseConnection yes\n", `refuses the connection (` + file + ` has the line "RefuseConnection yes" below "Match User admin")`},
		"refused elsewhere":     {"Match Address 127.0.0.0/8\nRefuseConnection yes\n", "some"},
		"a key and a password":  {"AuthenticationMethods publickey,password\n", "wants more than a key"},
		"overridden for him":    {"AuthorizedKeysFile none\nMatch User admin\nAuthorizedKeysFile .ssh/authorized_keys\n", ""},
		"the line that counts":  {"AuthorizedKeysFile .ssh/other\nMatch User admin\nAuthorizedKeysFile none\n", `none (` + file + ` has the line "AuthorizedKeysFile none" below "Match User admin")`},
		"from his address":      {"Match Address 192.0.2.0/24\nPubkeyAuthentication no\n", `"PubkeyAuthentication no" below "Match Address 192.0.2.0/24"`},
		"from another":          {"Match Address 10.0.0.0/8\nPubkeyAuthentication no\n", "some"},
		"another way there":     {"Match Address 10.0.0.0/8\nAuthenticationMethods publickey,password\n", "some"},
		"another file there":    {"Match Address 10.0.0.0/8\nAuthorizedKeysFile none\n", "some"},
		"for his group":         {"Match Group admin\nPubkeyAuthentication no\n", "accepts no keys"},
		"another type":          {"PubkeyAcceptedAlgorithms rsa-sha2-512,ecdsa-*\n", `keys of the type ssh-ed25519 (` + file + ` has the line "PubkeyAcceptedAlgorithms rsa-sha2-512,ecdsa-*"). Add ssh-ed25519 to that line`},
		"without this type":     {"PubkeyAcceptedAlgorithms -ssh-ed*\n", "keys of the type ssh-ed25519"},
		"with this type":        {"PubkeyAcceptedAlgorithms rsa-sha2-512,ssh-ed25519\n", ""},
		"one type more":         {"PubkeyAcceptedAlgorithms +ssh-rsa\n", ""},
		"large RSA keys":        {"RequiredRSASize 4096\n", ""}, // his is another one
		"another type there":    {"Match Address 10.0.0.0/8\nPubkeyAcceptedAlgorithms ecdsa-*\n", "some"},
		"a key or both":         {"AuthenticationMethods publickey,password publickey\n", ""},
	} {
		h := newHost(t)
		h.write(file, tt.conf)
		h.inSession("192.0.2.9")
		before := h.snapshot()
		err := h.setup(answers())
		warned := strings.Count(h.out.String(), "SSH does not accept the key of admin on some connections, because "+file+" has the line")
		if want := map[bool]int{true: 2}[tt.want == "some"]; warned != want {
			t.Errorf("%s: warned %d times, want %d:\n%s", name, warned, want, h.out)
		}
		switch tt.want {
		case "", "some":
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
		if !maps.Equal(h.snapshot(), before) {
			t.Errorf("%s: something was changed", name)
		}
	}

	// sshd ignores the keys in a directory that others can write to.
	h := newHost(t)
	h.addUser("eve:x:1000:1000:Eve:/home/eve:/bin/bash", "$y$hash")
	if err := os.Chmod(h.at("/home/eve"), 0o775); err != nil {
		t.Fatal(err)
	}
	a := answers()
	a.AdminUser = "eve"
	if err := h.setup(a); err == nil || !strings.Contains(err.Error(), "Run: chmod go-w /home/eve.") {
		t.Errorf("%v", err)
	}
	// Nor the file itself, whoever has made it.
	if err := errors.Join(os.Chmod(h.at("/home/eve"), 0o755), os.MkdirAll(h.at("/home/eve/.ssh"), 0o700)); err != nil {
		t.Fatal(err)
	}
	h.write("/home/eve/.ssh/authorized_keys", testKey+"\n")
	if err := os.Chmod(h.at("/home/eve/.ssh/authorized_keys"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := h.setup(a); err == nil || !strings.Contains(err.Error(), "Run: chmod go-w /home/eve/.ssh/authorized_keys.") {
		t.Errorf("%v", err)
	}
	h.write(file, "StrictModes no\n")
	h.mustSetup(a)
}

func TestAlgorithmsOfRSA(t *testing.T) {
	// This is a key of 3072 bits.
	key := must(ident.ParseSSHKey(rsaKey(t, 3072)))
	for list, want := range map[string]bool{"rsa-sha2-512": true, "rsa-sha2-256,ssh-ed25519": true, "ssh-rsa": false, "ssh-ed25519": false, "-rsa-sha2-512": true, "-rsa-*": false, "^ssh-ed25519": true} {
		if algorithmAccepted(list, key) != want {
			t.Errorf("%s: %v", list, !want)
		}
	}
	if key.RSABits() != 3072 {
		t.Errorf("%d bits", key.RSABits())
	}
}

func rsaKey(t *testing.T, bits int) string {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(&private.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public)))
}

// The first run got a wrong key and stopped. The key can be his nevertheless, so it stays, and he learns of it.
func TestAKeyOfAnUnfinishedRunIsNamed(t *testing.T) {
	const file = "/home/admin/.ssh/authorized_keys"
	h := newHost(t)
	wrong := answers()
	wrong.AdminKey = must(ident.ParseSSHKey(otherKey + " wrong"))
	h.fail["/test/install nginx"] = "no network"
	if err := h.setup(wrong); err == nil || !strings.Contains(h.read(file), otherKey) {
		t.Fatalf("%v, keys %q", err, h.read(file))
	}
	clear(h.fail)
	h.mustSetup(wrong) // once more is no mistake
	if strings.Contains(h.out.String(), "of the earlier run") {
		t.Errorf("%s", h.out)
	}
	h = newHost(t)
	h.fail["/test/install nginx"] = "no network"
	if err := h.setup(wrong); err == nil {
		t.Fatal("no error")
	}
	clear(h.fail)
	h.mustSetup(answers())
	if got := h.read(file); got != otherKey+" wrong\n"+testKey+"\n" || !strings.Contains(h.out.String(), "The SSH key "+otherKey+" wrong of the earlier run may let somebody in as admin") {
		t.Errorf("keys: %q\n%s", got, h.out)
	}
}

// The next run is started by somebody else, who has had to stop the first one.
func TestAnotherAdministratorBeforeTheEnd(t *testing.T) {
	h := newHost(t)
	first := answers()
	first.AdminUser = "root"
	h.fail["/test/install nginx"] = "no network"
	if err := h.setup(first); err == nil || h.record.AdminUser != "root" {
		t.Fatalf("%v", err)
	}
	clear(h.fail)
	second := answers()
	second.AdminKey = must(ident.ParseSSHKey(otherKey))
	h.mustSetup(second)
	if h.record.AdminUser != "admin" || h.passwords["root"] != "" || h.passwords["admin"] == "" || !strings.Contains(h.out.String(), "ssh admin@panel") ||
		!strings.Contains(h.out.String(), "The SSH key "+testKey+" of the earlier run may let somebody in as root") {
		t.Errorf("%+v, %q\n%s", h.record, h.passwords, h.out)
	}
	if h.read("/root/.ssh/authorized_keys") != testKey+"\n" || h.read("/home/admin/.ssh/authorized_keys") != otherKey+"\n" {
		t.Error("the keys of one of them are not as they should be")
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
		"a program":            {"www-data", nil, "/usr/sbin/nologin"},
		"nobody has this name": {"bob", nil, "no such user"},
		"no shell":             {"bob", func(h *host) { h.addUser("bob:x:1000:1000::/home/bob:/usr/sbin/nologin", "*") }, "/usr/sbin/nologin"},
		"no home": {"bob", func(h *host) {
			h.addUser("bob:x:1000:1000::/srv/bob:/bin/bash", "*")
		}, "/srv/bob does not exist"},
		"group of root": {"bob", func(h *host) { h.addUser("bob:x:1000:0::/home/bob:/bin/bash", "*") }, "number of root, or his group"},
		"another root":  {"bob", func(h *host) { h.addUser("bob:x:0:0::/home/bob:/bin/bash", "*") }, "number of root, or his group"},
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

func TestParseEmail(t *testing.T) {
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

// Each setup keeps new accounts out of the numbers of sites, and changes nothing else in the file.
func TestNewAccountsGetNoNumberOfASite(t *testing.T) {
	const both = "\nUID_MAX\t\t\t19999\n\nGID_MAX\t\t\t19999\n"
	for before, after := range map[string]string{
		"#UID_MAX 5\nUID_MIN\t\t\t 1000\nUID_MAX\t\t\t60000\nSUB_UID_MAX\t\t600100000\nGID_MAX\t\t\t60000\nUMASK 022\n": "#UID_MAX 5\nUID_MIN\t\t\t 1000\nUID_MAX\t\t\t19999\nSUB_UID_MAX\t\t600100000\nGID_MAX\t\t\t19999\nUMASK 022\n",
		"UID_MAX 9999\nGID_MAX \"60000\"\n": "UID_MAX 9999\nGID_MAX\t\t\t19999\n",
		"UMASK 022\n":                       "UMASK 022\n" + both,
		// A lowest number above those of the sites, which a limit below it would leave without any.
		"UID_MIN 30000\nUID_MAX 60000\n":                "UID_MIN 30000\nUID_MAX 60000\n",
		"GID_MIN\t20000\nUID_MAX 60000\n":               "GID_MIN\t20000\nUID_MAX 60000\n",
		"UID_MIN 19999\nUID_MAX 60000\nGID_MAX 60000\n": "UID_MIN 19999\nUID_MAX\t\t\t19999\nGID_MAX\t\t\t19999\n",
	} {
		h := newHost(t)
		for range 2 {
			h.write(loginDefs, before)
			h.mustSetup(answers())
			if now := h.read(loginDefs); now != after {
				t.Errorf("%q has become %q, want %q", before, now, after)
			}
			if says, left := strings.Contains(h.out.String(), "so the setup leaves that file as it is"), before == after; says != left {
				t.Errorf("%q: it says that it leaves the file: %t", before, says)
			}
		}
		h.mustSetup(answers())
		if now := h.read(loginDefs); now != after {
			t.Errorf("once more: %q", now)
		}
	}
}
