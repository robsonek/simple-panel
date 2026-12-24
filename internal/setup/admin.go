package setup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	// The number of IDs starts here for people, as in /etc/login.defs.
	minPersonUID = 1000
	nobodyUID    = 65534

	sudoersPath = "/etc/sudoers.d/simple-panel"

	// authorizedKeys is relative to the home directory.
	authorizedKeys    = ".ssh/authorized_keys"
	maxAuthorizedKeys = 1 << 20 // bytes
)

// account is a line of /etc/passwd.
type account struct {
	name, home, shell string
	uid, gid          int
}

// lookup returns the account with this name, or nil.
func (s *Setup) lookup(name string) (*account, error) {
	fields, err := s.entry("/etc/passwd", name, 7)
	if fields == nil || err != nil {
		return nil, err
	}
	a := &account{name: name, home: fields[5], shell: fields[6]}
	if a.uid, err = strconv.Atoi(fields[2]); err != nil {
		return nil, fmt.Errorf("/etc/passwd: %w", err)
	}
	if a.gid, err = strconv.Atoi(fields[3]); err != nil {
		return nil, fmt.Errorf("/etc/passwd: %w", err)
	}
	return a, nil
}

// group returns the number of a group, or -1.
func (s *Setup) group(name string) (int, error) {
	fields, err := s.entry("/etc/group", name, 4)
	if fields == nil || err != nil {
		return -1, err
	}
	return strconv.Atoi(fields[2])
}

// entry returns the fields of the line for name in a file like /etc/passwd, or
// nil.
func (s *Setup) entry(path, name string, fields int) ([]string, error) {
	data, err := os.ReadFile(s.at(path))
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), ":")
		if f[0] == name && len(f) >= fields {
			return f, nil
		}
	}
	return nil, nil
}

var userName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}[a-z0-9]$|^[a-z]$`)

// packageUsers are system users that packages of the setup may create later.
var packageUsers = []string{"mysql", "nginx"}

// ParseUserName checks the name for the administrator account.
func ParseUserName(name string) (string, error) {
	switch {
	case !userName.MatchString(name):
		return "", fmt.Errorf("invalid user name %q: use up to 32 lower-case letters, digits, - and _, with a letter first", name)
	case slices.Contains(packageUsers, name) || strings.HasPrefix(name, "sp_"):
		return "", fmt.Errorf("invalid user name %q: the server needs this name itself", name)
	}
	return name, nil
}

var mailbox = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+)*$")

// ParseEmail checks an address for Let's Encrypt.
func ParseEmail(address string) (string, error) {
	address = strings.TrimSpace(address)
	local, host, _ := strings.Cut(address, "@")
	domain, err := ident.ParseDomain(host)
	if err != nil || !mailbox.MatchString(local) || len(local) > 64 || !strings.EqualFold(domain.String(), host) {
		return "", fmt.Errorf("invalid e-mail address %q", address)
	}
	return address, nil
}

// checkAdmin refuses an administrator account that cannot be created or used.
func (s *Setup) checkAdmin(ctx context.Context, name string) error {
	if _, err := ParseUserName(name); err != nil {
		return err
	}
	fail := func(reason string) error {
		return fmt.Errorf("the user %s cannot be the administrator: %s", name, reason)
	}
	user, err := s.lookup(name)
	if err != nil {
		return err
	}
	if user == nil {
		if gid, err := s.group(name); err != nil {
			return err
		} else if gid >= 0 {
			return fail("there is no such user, but a group with this name")
		}
		if ok, err := s.exists("/home/" + name); err != nil {
			return err
		} else if ok {
			return fail("there is no such user, but /home/" + name + " exists")
		}
		return s.admits(ctx, name, true)
	}
	if user.uid < minPersonUID || user.uid == nobodyUID || user.gid == 0 {
		return fail("it is an account of the system")
	}
	switch filepath.Base(user.shell) {
	case "nologin", "false":
		return fail("it cannot log in, because its shell is " + user.shell)
	}
	// useradd may have been killed before it made the directory.
	ours := s.record != nil && s.record.AdminCreated && s.record.AdminUser == name
	if info, err := os.Stat(s.at(user.home)); (err != nil || !info.IsDir()) && !ours {
		return fail("its home directory " + user.home + " does not exist")
	}
	return s.admits(ctx, name, true)
}

// admits refuses a user who could not log in with his key, and tells if he can do so
// from some addresses only. ours is as for canLogIn.
func (s *Setup) admits(ctx context.Context, name string, ours bool) error {
	limits, err := s.canLogIn(ctx, name, ours)
	for _, limit := range limits {
		s.note(limit)
	}
	return err
}

// canLogIn returns an error if sshd keeps a user out or does not accept the key that the
// setup gives him, and otherwise what limits that to some connections. If ours is false,
// the key is his own, and only he knows where it is.
func (s *Setup) canLogIn(ctx context.Context, name string, ours bool) (limits []string, err error) {
	access, err := s.sshAccess(ctx, name)
	if err != nil {
		return nil, err
	}
	key, err := s.checkKeyIsRead(ctx, name, ours)
	if err != nil {
		return nil, err
	}
	for _, limit := range []string{access, key} {
		if limit != "" {
			limits = append(limits, limit)
		}
	}
	return limits, nil
}

// adminCanLogIn is canLogIn for the administrator. After the setup has finished, he may
// have moved his keys.
func (s *Setup) adminCanLogIn(ctx context.Context) (limits []string, err error) {
	return s.canLogIn(ctx, s.record.AdminUser, !s.record.Finished)
}

// sshAccess returns an error if sshd keeps a user out, with the line to change,
// and otherwise what limits him to some addresses, or "". The user need not exist
// yet.
func (s *Setup) sshAccess(ctx context.Context, name string) (limit string, err error) {
	groups := []string{name}
	if user, err := s.lookup(name); err != nil {
		return "", err
	} else if user != nil {
		if groups, err = s.groupsOf(*user); err != nil {
			return "", err
		}
	}
	conf, err := s.sshConfig(ctx, name)
	if err != nil {
		return "", err
	}
	return sshd.Admits(s.root, conf, name, groups, name, groups[0])
}

// sshConfig returns what sshd does with a user who comes from the address from which SSH
// is in use, as far as that is known. Match blocks can depend on it.
func (s *Setup) sshConfig(ctx context.Context, name string) (sshd.Config, error) {
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return conf, err
	}
	var from netip.Addr
	if clients, own, err := s.sshClients(); err == nil && own {
		from = clients[0]
	}
	if conf, err = sshd.EffectiveFrom(ctx, s.run, name, from, conf.Ports()[0]); err != nil {
		return conf, err
	}
	user, err := s.lookup(name)
	conf.Missing = user == nil
	return conf, err
}

// groupsOf returns the groups of a user, the primary one first.
func (s *Setup) groupsOf(user account) ([]string, error) {
	data, err := os.ReadFile(s.at("/etc/group"))
	if err != nil {
		return nil, err
	}
	var groups []string
	for line := range strings.Lines(string(data)) {
		f := strings.Split(strings.TrimSpace(line), ":")
		switch {
		case len(f) < 4:
		case f[2] == strconv.Itoa(user.gid):
			groups = slices.Insert(groups, 0, f[0])
		case slices.Contains(strings.Split(f[3], ","), user.name):
			groups = append(groups, f[0])
		}
	}
	if len(groups) == 0 {
		groups = []string{user.name} // useradd was killed before it wrote the group
	}
	return groups, nil
}

// admin creates the administrator if needed and lets him in with his key. Once
// the setup has finished, the account is his: a key that he has replaced must not
// come back.
func (s *Setup) admin(ctx context.Context) error {
	if s.record.Finished {
		return nil
	}
	name := s.record.AdminUser
	user, err := s.lookup(name)
	if err != nil {
		return err
	}
	if !s.record.EmergencyPassword {
		usable := false
		if user != nil {
			if usable, err = s.hasPassword(name); err != nil {
				return err
			}
		}
		if !usable {
			// First, so that an interrupted run does not take a new user for an old
			// one.
			next := *s.record
			next.EmergencyPassword = true
			if err := s.save(next); err != nil {
				return err
			}
		}
	}
	if user == nil {
		if !s.record.AdminCreated {
			next := *s.record
			next.AdminCreated = true
			if err := s.save(next); err != nil {
				return err
			}
		}
		s.note("Creating the user " + name)
		// useradd locks the password.
		if _, err := s.command(ctx, "/usr/sbin/useradd", "--create-home", "--user-group", "--shell", "/bin/bash",
			"--comment", "Administrator", name); err != nil {
			return err
		}
		if user, err = s.lookup(name); err != nil {
			return err
		} else if user == nil {
			return fmt.Errorf("useradd did not create the user %s", name)
		}
	}
	if s.record.AdminCreated {
		if err := s.completeHome(ctx, *user); err != nil {
			return err
		}
	}
	if err := s.addKey(ctx, *user, s.record.AdminKey); err != nil {
		return fmt.Errorf("add the SSH key of %s: %w", name, err)
	}
	if err := s.removeReplacedKeys(ctx); err != nil {
		return err
	}
	// Once more: sshd does not know the groups of a user who does not exist, so a Match
	// block for one of them only counts now.
	if _, err := s.canLogIn(ctx, name, true); err != nil {
		return err
	}

	rules := render("sudoers", name)
	if _, err := s.run.Run(ctx, sysrun.Cmd{
		Path: "/usr/sbin/visudo", Args: []string{"--check", "--file=-"}, Stdin: strings.NewReader(string(rules)),
	}); err != nil {
		return withStderr(err)
	}
	changed, err := s.ensure(sudoersPath, rules, 0o440, 0)
	if changed && err == nil {
		s.note(name + " can use sudo without a password")
	}
	return err
}

// completeHome does what useradd did not get to when it was killed.
func (s *Setup) completeHome(ctx context.Context, user account) error {
	home := s.at(user.home)
	if ok, err := s.exists(user.home); err != nil {
		return err
	} else if !ok {
		if _, err := s.command(ctx, "/usr/sbin/mkhomedir_helper", user.name, "0077", "/etc/skel"); err != nil {
			return err
		}
	}
	info, err := os.Lstat(home)
	if err != nil {
		return err
	}
	// Both of them give the directory away last.
	uid, gid := s.owner(user.uid, user.gid)
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid && info.Mode().Perm() == 0o700 {
		return nil
	}
	if err := os.Lchown(home, uid, gid); err != nil {
		return err
	}
	return os.Chmod(home, 0o700)
}

// hasPassword reports whether the user can log in with a password.
func (s *Setup) hasPassword(name string) (bool, error) {
	fields, err := s.entry("/etc/shadow", name, 2)
	if fields == nil || err != nil {
		return false, err
	}
	hash := fields[1]
	return hash != "" && !strings.HasPrefix(hash, "!") && !strings.HasPrefix(hash, "*"), nil
}

// keySettings are those of sshd with which a key can be useless, each with what is wrong
// with a value, or "", and what to do about it. home is the home directory of the user.
var keySettings = []struct {
	name    string
	problem func(values []string, name, home string) (reason, advice string)
}{
	{"PubkeyAuthentication", func(values []string, _, _ string) (string, string) {
		if len(values) == 0 || !strings.EqualFold(values[0], "no") {
			return "", ""
		}
		return "the SSH server accepts no keys", "Remove that"
	}},
	{"AuthenticationMethods", func(methods []string, _, _ string) (string, string) {
		if len(methods) == 0 || slices.Contains(methods, "any") || slices.Contains(methods, "publickey") {
			return "", ""
		}
		return "the SSH server wants more than a key", "Allow publickey alone"
	}},
	{"AuthorizedKeysFile", func(files []string, name, home string) (string, string) {
		tokens := strings.NewReplacer("%%", "%", "%h", home, "%u", name)
		if len(files) == 0 || slices.ContainsFunc(files, func(file string) bool {
			file = tokens.Replace(file)
			if !filepath.IsAbs(file) {
				file = filepath.Join(home, file)
			}
			return filepath.Clean(file) == filepath.Join(home, authorizedKeys)
		}) {
			return "", ""
		}
		return fmt.Sprintf("the setup puts it into %s of his home directory, and the SSH server reads %s", authorizedKeys, strings.Join(files, " ")),
			fmt.Sprintf("Add %s to that line", authorizedKeys)
	}},
}

// checkKeyIsRead refuses an SSH server that would not accept the key of the
// administrator where addKey puts it. The setup would otherwise end with somebody who
// cannot log in. limit says if that may be so on some connections. If ours is false, the
// key may be somewhere else.
func (s *Setup) checkKeyIsRead(ctx context.Context, name string, ours bool) (limit string, err error) {
	user, err := s.lookup(name)
	if err != nil {
		return "", err
	}
	groups := []string{name}
	if user == nil {
		user = &account{home: "/home/" + name}
	} else if groups, err = s.groupsOf(*user); err != nil {
		return "", err
	}
	conf, err := s.sshConfig(ctx, name)
	if err != nil {
		return "", err
	}
	lines, err := sshd.Lines(s.root)
	if err != nil {
		return "", err
	}
	refuse := func(reason, advice string) error {
		return fmt.Errorf("the user %s could not log in with the key: %s. %s. Then run this command again", name, reason, advice)
	}
	for _, setting := range keySettings {
		if !ours && setting.name == "AuthorizedKeysFile" {
			continue
		}
		values := strings.Fields(conf.Setting(strings.ToLower(setting.name)))
		reason, advice := setting.problem(values, name, user.home)
		var always, some []sshd.Line
		for _, line := range lines {
			if !strings.EqualFold(line.Keyword, setting.name) || !line.MayApply(name, groups) {
				continue
			}
			known := conf
			if reason == "" { // here, but maybe not from elsewhere
				known = conf.Anywhere()
			} else if !strings.EqualFold(strings.Join(line.Args, " "), strings.Join(values, " ")) {
				continue // another line comes first
			}
			if !line.Uncertain(known) {
				always = append(always, line)
			} else if bad, _ := setting.problem(line.Args, name, user.home); bad != "" {
				some = append(some, line)
			}
		}
		switch {
		case reason != "" && (len(always) > 0 || len(some) == 0):
			for _, line := range always {
				reason += " (" + line.Where() + ")"
			}
			return "", refuse(reason, advice+" and run: systemctl reload ssh")
		case len(some) > 0 && limit == "":
			limit = fmt.Sprintf("SSH does not accept the key of %s on some connections, because %s.", name, some[0].Where())
			if conf.Missing && !some[0].Uncertain(sshd.Config{}) {
				limit = fmt.Sprintf("SSH may not accept the key of %s as soon as he exists, because %s.", name, some[0].Where())
			}
		}
	}
	if !ours || conf.Setting("strictmodes") == "no" {
		return limit, nil
	}
	for _, dir := range []string{user.home, filepath.Join(user.home, filepath.Dir(authorizedKeys))} {
		if info, err := os.Stat(s.at(dir)); err == nil && info.Mode().Perm()&0o022 != 0 {
			return "", refuse("others can write to "+dir+", so the SSH server does not trust what is in it", "Run: chmod go-w "+dir)
		}
	}
	return limit, nil
}

// removeReplacedKeys takes the keys away that only an earlier run with other answers has
// let in.
func (s *Setup) removeReplacedKeys(ctx context.Context) error {
	for len(s.record.Replaced) > 0 {
		r := s.record.Replaced[0]
		user, err := s.lookup(r.User)
		if err != nil {
			return err
		}
		switch {
		case user == nil:
		case r.Created:
			if err := s.removeKey(ctx, *user, r.Key); err != nil {
				return fmt.Errorf("remove the SSH key that an earlier run has given to %s: %w", r.User, err)
			}
			if r.User != s.record.AdminUser {
				s.note(fmt.Sprintf("The user %s of an earlier run stays, but nobody can log in as him. To delete him, run: userdel --remove %s", r.User, r.User))
			}
		default:
			// The earlier run may have ended before it got to the key.
			if _, lines, err := s.linesOf(ctx, *user); err != nil {
				return err
			} else if slices.ContainsFunc(lines, func(line string) bool { return isKey(line, r.Key) }) {
				s.note(fmt.Sprintf("The SSH key %s of an earlier run may still let somebody in as %s. If you do not want that, remove it from %s", r.Key, r.User, filepath.Join(user.home, authorizedKeys)))
			}
		}
		next := *s.record
		next.Replaced = slices.Clone(next.Replaced[1:])
		if err := s.save(next); err != nil {
			return err
		}
	}
	return nil
}

// keysOf returns the authorized keys of a user, and his home directory. It works with
// the permissions of the user, whose home directory may have anything in it.
func (s *Setup) keysOf(ctx context.Context, user account) (home sysrun.SiteFS, present []byte, err error) {
	if home, err = sysrun.NewSiteFS(s.run, user.home, sysrun.Cred{UID: uint32(user.uid), GID: uint32(user.gid)}); err != nil {
		return home, nil, err
	}
	switch info, err := os.Lstat(s.at(filepath.Join(user.home, authorizedKeys))); {
	case errors.Is(err, fs.ErrNotExist):
		return home, nil, nil
	case err != nil:
		return home, nil, err
	case info.Size() > maxAuthorizedKeys:
		return home, nil, fmt.Errorf("%s is larger than %d bytes", authorizedKeys, maxAuthorizedKeys)
	}
	present, err = home.ReadTail(ctx, authorizedKeys, maxAuthorizedKeys)
	return home, present, err
}

// isKey reports whether a line of the authorized keys has a key, without any options.
func isKey(line string, key ident.SSHKey) bool {
	fields, wanted := strings.Fields(line), strings.Fields(key.String())
	return len(fields) >= 2 && slices.Equal(fields[:2], wanted[:2])
}

// addKey adds a key to those that the user has.
func (s *Setup) addKey(ctx context.Context, user account, key ident.SSHKey) error {
	home, present, err := s.keysOf(ctx, user)
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(present)) {
		if isKey(line, key) {
			return nil
		}
	}
	if len(present) > 0 && present[len(present)-1] != '\n' {
		present = append(present, '\n')
	}
	if err := home.MkdirAll(ctx, filepath.Dir(authorizedKeys), 0o700); err != nil {
		return err
	}
	s.note("Adding the SSH key")
	return home.WriteFile(ctx, authorizedKeys, append(present, key.String()+"\n"...), 0o600)
}

// linesOf returns the lines of keysOf, also for a user without a home directory.
func (s *Setup) linesOf(ctx context.Context, user account) (home sysrun.SiteFS, lines []string, err error) {
	if ok, err := s.exists(user.home); !ok || err != nil {
		return home, nil, err
	}
	home, present, err := s.keysOf(ctx, user)
	return home, strings.SplitAfter(string(present), "\n"), err
}

// removeKey takes a key from the user, if he has it.
func (s *Setup) removeKey(ctx context.Context, user account, key ident.SSHKey) error {
	home, lines, err := s.linesOf(ctx, user)
	if err != nil {
		return err
	}
	left := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return isKey(line, key) })
	if len(left) == len(lines) {
		return nil
	}
	s.note("Removing the SSH key " + key.String() + " of an earlier run from " + user.name)
	return home.WriteFile(ctx, authorizedKeys, []byte(strings.Join(left, "")), 0o600)
}

// setPassword gives a user a password.
func (s *Setup) setPassword(ctx context.Context, name, password string) error {
	_, err := s.run.Run(ctx, sysrun.Cmd{Path: "/usr/sbin/chpasswd", Stdin: strings.NewReader(name + ":" + password + "\n")})
	return err // without stderr, which may repeat the input
}

const passwordLetters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// newPassword returns a password of 28 letters and digits, with 166 bits of
// randomness.
func newPassword() string {
	password := make([]byte, 0, 28)
	for len(password) < cap(password) {
		var b [1]byte
		rand.Read(b[:]) // never fails
		// The rest of the byte values would favour some letters.
		if int(b[0]) < 256-256%len(passwordLetters) {
			password = append(password, passwordLetters[int(b[0])%len(passwordLetters)])
		}
	}
	return string(password)
}
