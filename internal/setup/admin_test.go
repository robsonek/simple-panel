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
	t.Parallel()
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

func TestHomeOfAHalfCreatedAdministrator(t *testing.T) {
	for _, partly := range []bool{false, true} {
		h := newHost(t)
		h.half = true
		func() {
			defer func() {
				if recover() != (killed{}) {
					t.Fatal("useradd was not killed")
				}
			}()
			h.setup(answers())
		}()
		h.half = false
		if partly {
			h.mkdir("/home/admin")
		}
		h.mustSetup(answers())
		if got := h.read("/home/admin/.ssh/authorized_keys"); got != testKey+"\n" {
			t.Errorf("keys: %q", got)
		}
		info, err := os.Stat(h.at("/home/admin"))
		if err != nil || info.Mode().Perm() != 0o700 && partly {
			t.Errorf("home: %v %v", info, err)
		}
		if h.passwords["admin"] == "" {
			t.Error("no emergency password")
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
		later   string   // the warning before a user is created who is refused then
	}{
		"denied":                    {conf: "Match User %s\nDenyUsers %s\n", want: []string{file, `"DenyUsers %s" below "Match User %s"`, "delete it", "systemctl reload ssh"}},
		"denied group":              {conf: "Match User %s\nDenyGroups %s x\n", want: []string{`"DenyGroups %s x" below "Match User %s"`, `"DenyGroups x"`}},
		"others only":               {conf: "Match User %s\nAllowUsers bob\n", want: []string{`"AllowUsers bob" below "Match User %s"`, `"AllowUsers bob %s"`}},
		"other groups":              {conf: "Match User %s\nAllowGroups wheel\n", want: []string{`"AllowGroups wheel" below "Match User %s"`, `"AllowGroups wheel %s"`}},
		"instead of the general":    {conf: "AllowUsers bob\nMatch User %s\nAllowUsers %s\n"},
		"the general does not help": {conf: "AllowUsers %s\nMatch User %s\nAllowUsers bob\n", want: []string{`"AllowUsers bob" below`}},
		"other lists add up":        {conf: "AllowGroups wheel\nMatch User %s\nAllowUsers %s\n", want: []string{`"AllowGroups wheel". Change`}},
		"somebody else":             {conf: "Match User bob\nDenyUsers %s\n"},
		"his group":                 {conf: "Match Group %s\nDenyUsers %s\n", want: []string{`"DenyUsers %s" below "Match Group %s"`}, later: "SSH may refuse the user %s as soon as he exists"},
		"another group":             {conf: "Match Group wheel\nDenyUsers %s\n"},

		"his address":                   {conf: "Match Address 192.0.2.0/24\nDenyUsers %s\n", want: []string{`"DenyUsers %s" below "Match Address 192.0.2.0/24"`}},
		"only his address":              {conf: "DenyUsers %s\nMatch Address 192.0.2.0/24\nDenyUsers bob\n"},
		"another address":               {conf: "Match Address 10.0.0.0/8\nDenyUsers %s\n", limit: some},
		"some address":                  {conf: "Match Address 192.0.2.0/24\nDenyUsers %s\n", unknown: true, limit: some},
		"probably his address":          {conf: "Match Address 0.0.0.0/0\nDenyUsers %s\n", unknown: true, limit: some},
		"some address and himself":      {conf: "Match Address 0.0.0.0/0\nDenyUsers %s\nMatch User %s\nDenyUsers %s\n", unknown: true, want: []string{`below "Match User %s"`}},
		"for him, from another address": {conf: "Match User %s Address 10.0.0.0/8\nAllowGroups wheel\n", limit: some},
	} {
		for _, user := range []string{"admin", "eve"} { // eve exists
			name := name + ", " + user
			fill := func(text string) string { return strings.ReplaceAll(text, "%s", user) }
			h := newHost(t)
			h.addUser("eve:x:1000:1000:Eve:/home/eve:/bin/bash", "$y$hash")
			h.write(file, fill(tt.conf))
			if !tt.unknown {
				h.inSession(session, 22)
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
			if tt.later != "" && user == "admin" {
				if !strings.Contains(h.out.String(), fill(tt.later)) {
					t.Errorf("%s: no warning:\n%s", name, h.out)
				}
				if _, err := os.Stat(h.at(sudoersPath)); err == nil {
					t.Errorf("%s: he can use sudo already", name)
				}
			} else if !maps.Equal(h.snapshot(), before) {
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
		"for his group":         {"Match Group admin\nPubkeyAuthentication no\n", "later"},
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
		h.inSession("192.0.2.9", 22)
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
		case "later": // sshd does not know the groups of a user before he exists
			if err == nil || !strings.Contains(err.Error(), "accepts no keys") || !strings.Contains(h.out.String(), "SSH may not accept the key of admin as soon as he exists") {
				t.Errorf("%s: %v\n%s", name, err, h.out)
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
	key := rsaKey(t)
	for list, want := range map[string]bool{"rsa-sha2-512": true, "rsa-sha2-256,ssh-ed25519": true, "ssh-rsa": false, "ssh-ed25519": false, "-rsa-sha2-512": true, "-rsa-*": false, "^ssh-ed25519": true} {
		if algorithmAccepted(list, key) != want {
			t.Errorf("%s: %v", list, !want)
		}
	}
	if key.RSABits() != 3072 {
		t.Errorf("%d bits", key.RSABits())
	}
}

func rsaKey(t *testing.T) ident.SSHKey {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(&private.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return must(ident.ParseSSHKey(string(ssh.MarshalAuthorizedKey(public))))
}

// The first run got wrong answers and stopped. What it has let in must not stay.
func TestAKeyOfAnUnfinishedRunIsTakenAway(t *testing.T) {
	const file = "/.ssh/authorized_keys"
	stopped := func(t *testing.T, prepare func(h *host)) *host {
		t.Helper()
		h := newHost(t)
		if prepare != nil {
			prepare(h)
		}
		wrong := answers()
		wrong.AdminKey = must(ident.ParseSSHKey(otherKey + " wrong"))
		h.fail["/test/install nginx"] = "no network"
		if err := h.setup(wrong); err == nil || !strings.Contains(h.read("/home/admin"+file), otherKey) {
			t.Fatalf("%v, keys %q", err, h.read("/home/admin"+file))
		}
		clear(h.fail)
		return h
	}

	h := stopped(t, nil)
	h.write("/home/admin"+file, "# mine\n"+h.read("/home/admin"+file))
	h.mustSetup(answers())
	if got := h.read("/home/admin" + file); got != "# mine\n"+testKey+"\n" {
		t.Errorf("keys: %q", got)
	}
	if !strings.Contains(h.out.String(), "Removing the SSH key "+otherKey) || len(h.record.Replaced) > 0 {
		t.Errorf("%+v\n%s", h.record.Replaced, h.out)
	}

	// The same key again is no mistake.
	h = stopped(t, nil)
	right := answers()
	right.AdminKey = must(ident.ParseSSHKey(otherKey))
	h.mustSetup(right)
	if got := h.read("/home/admin" + file); strings.TrimSpace(got) != otherKey+" wrong" {
		t.Errorf("keys: %q", got)
	}

	// Another administrator.
	h = stopped(t, nil)
	other := answers()
	other.AdminUser = "boss"
	h.mustSetup(other)
	if got := h.read("/home/admin" + file); strings.TrimSpace(got) != "" || !strings.Contains(h.out.String(), "userdel --remove admin") {
		t.Errorf("keys of the first administrator: %q\n%s", got, h.out)
	}

	// The first run did not get as far as the administrator.
	h = newHost(t)
	h.write("/etc/passwd", h.read("/etc/passwd")+"admin:x:1000:1000:Administrator:/home/admin:/bin/bash\n")
	h.write("/etc/group", h.read("/etc/group")+"admin:x:1000:\n")
	h.write("/etc/shadow", h.read("/etc/shadow")+"admin:$6$x:20000:0:99999:7:::\n")
	h.mkdir("/home/admin")
	wrong := answers()
	wrong.AdminKey = must(ident.ParseSSHKey(otherKey))
	h.fail["/test/install ufw"] = "no network"
	if err := h.setup(wrong); err == nil {
		t.Fatal("no error")
	}
	clear(h.fail)
	h.mustSetup(answers())
	if strings.Contains(h.out.String(), "may still let somebody in") {
		t.Errorf("warns about a key that was never there:\n%s", h.out)
	}

	// The user was there before, and maybe the key as well.
	h = stopped(t, func(h *host) {
		h.write("/etc/passwd", h.read("/etc/passwd")+"admin:x:1000:1000:Administrator:/home/admin:/bin/bash\n")
		h.write("/etc/group", h.read("/etc/group")+"admin:x:1000:\n")
		h.write("/etc/shadow", h.read("/etc/shadow")+"admin:$6$x:20000:0:99999:7:::\n")
		h.mkdir("/home/admin")
	})
	h.mustSetup(answers())
	if got := h.read("/home/admin" + file); !strings.Contains(got, otherKey) || !strings.Contains(h.out.String(), "may still let somebody in as admin") {
		t.Errorf("keys of a user from before: %q\n%s", got, h.out)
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

// The setup of a new server keeps new accounts out of the numbers of sites. Later the file is only the owner's, also if he has
// put the numbers of Debian back.
func TestOnlyTheFirstSetupChangesTheNumbersOfNewAccounts(t *testing.T) {
	const file = "/etc/login.defs"
	h := newHost(t)
	debian := h.read(file)
	h.mustSetup(answers())
	if now := h.read(file); !strings.Contains(now, "UID_MAX\t\t\t19999\n") || !strings.Contains(now, "GID_MAX\t\t\t19999\n") {
		t.Errorf("after the first one: %q", now)
	}
	h.write(file, debian)
	h.mustSetup(answers())
	if now := h.read(file); now != debian || !strings.Contains(h.out.String(), "sudo simple-panel server user-numbers") {
		t.Errorf("after the second one: %q", now)
	}
}
