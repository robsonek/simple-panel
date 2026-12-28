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

	"github.com/robsonek/simple-panel/internal/agent"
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

// ParseEmail checks an address for Let's Encrypt.
func ParseEmail(address string) (string, error) {
	email, err := ident.ParseEmail(address)
	return email.String(), err
}

// checkAdmin refuses an administrator account that cannot be created or used.
func (s *Setup) checkAdmin(ctx context.Context, name string, key ident.SSHKey) error {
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
		return s.admits(ctx, name, key)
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
	return s.admits(ctx, name, key)
}

// admits refuses a user who could not log in with his key, and tells if he can do so
// from some addresses only. key is as for canLogIn.
func (s *Setup) admits(ctx context.Context, name string, key ident.SSHKey) error {
	limits, err := s.canLogIn(ctx, name, key)
	for _, limit := range limits {
		s.note(limit)
	}
	return err
}

// canLogIn returns an error if sshd keeps a user out or does not accept the key that the
// setup gives him, and otherwise what limits that to some connections. Without a key he
// has one of his own, and only he knows what it is and where.
func (s *Setup) canLogIn(ctx context.Context, name string, key ident.SSHKey) (limits []string, err error) {
	access, err := s.sshAccess(ctx, name)
	if err != nil {
		return nil, err
	}
	read, err := s.checkKeyIsRead(ctx, name, key)
	if err != nil {
		return nil, err
	}
	for _, limit := range []string{access, read} {
		if limit != "" {
			limits = append(limits, limit)
		}
	}
	return limits, nil
}

// adminCanLogIn is canLogIn for the administrator. After the setup has finished, he may
// have moved his keys.
func (s *Setup) adminCanLogIn(ctx context.Context) (limits []string, err error) {
	if !s.record.Finished {
		return s.canLogIn(ctx, s.record.AdminUser, s.record.AdminKey)
	}
	if limits, err = s.canLogIn(ctx, s.record.AdminUser, ident.SSHKey{}); err != nil {
		return limits, err
	}
	problem, err := s.keyProblem(ctx, s.record.AdminUser)
	if problem != "" {
		limits = append(limits, problem)
	}
	return limits, err
}

// keyProblem says why sshd finds no key of the administrator where the setup has put the
// first one, or returns "". The setup does not put that one back: if he has taken it away,
// he had a reason.
func (s *Setup) keyProblem(ctx context.Context, name string) (string, error) {
	user, err := s.lookup(name)
	if err != nil || user == nil {
		return "", err
	}
	conf, err := s.sshConfig(ctx, name)
	if err != nil {
		return "", err
	}
	if reason, _ := keyFileProblem(strings.Fields(conf.Setting("authorizedkeysfile")), login{name: name, home: user.home}); reason != "" {
		return "", nil // his keys are elsewhere
	}
	file := filepath.Join(user.home, authorizedKeys)
	_, present, err := s.keysOf(ctx, *user)
	if err != nil {
		return fmt.Sprintf("The keys in %s cannot be read: %v", file, err), nil
	}
	if !slices.ContainsFunc(strings.Split(string(present), "\n"), func(line string) bool {
		line = strings.TrimSpace(line)
		return line != "" && !strings.HasPrefix(line, "#")
	}) {
		return fmt.Sprintf("sshd finds no key of %s in %s. The setup does not bring the first one back, because you may have removed it on purpose", name, file), nil
	}
	if conf.Setting("strictmodes") != "no" {
		if reason, advice := s.distrusted(*user); reason != "" {
			return fmt.Sprintf("SSH does not let %s in with his key: %s. Run: %s", name, reason, advice), nil
		}
	}
	return "", nil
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
	agent.SetUpUserNumbers(ctx, s.root, s.owner, s.finished(), s.note)
	name := s.record.AdminUser
	user, err := s.lookup(name)
	if err != nil {
		return err
	}
	if s.record.Finished {
		if user == nil {
			return nil // the last step names it
		}
		return s.repairSudo(ctx, name)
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
		args, err := agent.NumbersForPeople(s.root)
		if err != nil {
			return err
		}
		args = append(args, "--create-home", "--user-group", "--shell", "/bin/bash", "--comment", "Administrator", name)
		if _, err := s.command(ctx, "/usr/sbin/useradd", args...); err != nil {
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
	if _, err := s.canLogIn(ctx, name, s.record.AdminKey); err != nil {
		return err
	}
	return s.sudo(ctx, name)
}

// repairSudo writes the file for sudo again if it is damaged: if sudo cannot read it, or
// ignores it because of its owner or mode. Whether the administrator may still become root
// is the decision of the owner after the setup. Somebody may have left, or sudo may be
// meant to ask for a password.
func (s *Setup) repairSudo(ctx context.Context, name string) error {
	present, err := os.ReadFile(s.at(sudoersPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // resultAdmin names it
	}
	if err != nil {
		return err
	}
	_, err = s.run.Run(ctx, sysrun.Cmd{Path: "/usr/sbin/visudo", Args: []string{"--check", "--file=-"}, Stdin: strings.NewReader(string(present))})
	var exit *sysrun.ExitError
	if errors.As(err, &exit) {
		s.note(sudoersPath + " is damaged, so sudo does not read it. Writing it again")
		return s.sudo(ctx, name)
	}
	if err != nil {
		return err
	}
	if changed, err := s.ensure(sudoersPath, present, 0o440, 0); err != nil {
		return err
	} else if changed {
		s.note("Correcting the owner and the mode of " + sudoersPath)
	}
	return nil
}

// sudo lets the administrator become root. Without that he could only do so at the
// console.
func (s *Setup) sudo(ctx context.Context, name string) error {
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

// login is somebody who wants to log in. Without a key he has one that nobody knows.
type login struct {
	name, home string
	key        ident.SSHKey
}

// keySettings are those of sshd with which a key can be useless, each with what is wrong
// with a value, or "", and what to do about it.
var keySettings = []struct {
	name    string
	ours    bool // it only matters for the key that the setup knows
	problem func(values []string, who login) (reason, advice string)
}{
	{"PubkeyAuthentication", false, func(values []string, _ login) (string, string) {
		if len(values) == 0 || !strings.EqualFold(values[0], "no") {
			return "", ""
		}
		return "the SSH server accepts no keys", "Remove that"
	}},
	{"RefuseConnection", false, func(values []string, _ login) (string, string) {
		if len(values) == 0 || !strings.EqualFold(values[0], "yes") {
			return "", ""
		}
		return "the SSH server refuses the connection", "Remove that"
	}},
	{"AuthenticationMethods", false, func(methods []string, _ login) (string, string) {
		if len(methods) == 0 || slices.Contains(methods, "any") || slices.Contains(methods, "publickey") {
			return "", ""
		}
		return "the SSH server wants more than a key", "Allow publickey alone"
	}},
	{"AuthorizedKeysFile", true, keyFileProblem},
	{"PubkeyAcceptedAlgorithms", true, func(values []string, who login) (string, string) {
		if len(values) == 0 || algorithmAccepted(values[0], who.key) {
			return "", ""
		}
		return "the SSH server does not accept keys of the type " + who.key.Type(), "Add " + algorithms(who.key)[0] + " to that line"
	}},
	{"RequiredRSASize", true, func(values []string, who login) (string, string) {
		bits := who.key.RSABits()
		if len(values) == 0 || bits == 0 {
			return "", ""
		}
		if wanted, err := strconv.Atoi(values[0]); err != nil || bits >= wanted {
			return "", ""
		}
		return fmt.Sprintf("the SSH server wants RSA keys of at least %s bits, and this one has %d", values[0], bits), "Take another key, or lower that"
	}},
}

func keyFileProblem(files []string, who login) (reason, advice string) {
	tokens := strings.NewReplacer("%%", "%", "%h", who.home, "%u", who.name)
	if len(files) == 0 || slices.ContainsFunc(files, func(file string) bool {
		file = tokens.Replace(file)
		if !filepath.IsAbs(file) {
			file = filepath.Join(who.home, file)
		}
		return filepath.Clean(file) == filepath.Join(who.home, authorizedKeys)
	}) {
		return "", ""
	}
	return fmt.Sprintf("the setup puts it into %s of his home directory, and the SSH server reads %s", authorizedKeys, strings.Join(files, " ")),
		fmt.Sprintf("Add %s to that line", authorizedKeys)
}

// algorithms returns the names with which sshd accepts a key. Those of RSA say how it
// signs, and the oldest one is not accepted any more.
func algorithms(key ident.SSHKey) []string {
	if key.Type() == "ssh-rsa" {
		return []string{"rsa-sha2-512", "rsa-sha2-256"}
	}
	return []string{key.Type()}
}

// algorithmAccepted tells whether a list lets a key in. sshd prints all names. In its
// files a list can also add to those that are usual, with "+" or "^", or take some away.
func algorithmAccepted(list string, key ident.SSHKey) bool {
	if strings.HasPrefix(list, "+") || strings.HasPrefix(list, "^") {
		return true
	}
	less, takesAway := strings.CutPrefix(list, "-")
	return slices.ContainsFunc(algorithms(key), func(name string) bool {
		listed := slices.ContainsFunc(strings.Split(less, ","), func(pattern string) bool { return sshd.Match(pattern, name) })
		return listed != takesAway
	})
}

// checkKeyIsRead refuses an SSH server that would not accept the key of the
// administrator where addKey puts it. The setup would otherwise end with somebody who
// cannot log in. limit says if that may be so on some connections. For the key see
// canLogIn.
func (s *Setup) checkKeyIsRead(ctx context.Context, name string, key ident.SSHKey) (limit string, err error) {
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
	ours := key != (ident.SSHKey{})
	who := login{name, user.home, key}
	for _, setting := range keySettings {
		if setting.ours && !ours {
			continue
		}
		values := strings.Fields(conf.Setting(strings.ToLower(setting.name)))
		reason, advice := setting.problem(values, who)
		var always, some []sshd.Line
		for _, line := range lines {
			if !strings.EqualFold(line.Keyword, setting.name) || !line.MayApply(name, groups) {
				continue
			}
			bad, _ := setting.problem(line.Args, who)
			known := conf
			if reason == "" { // here, but maybe not from elsewhere
				known = conf.Anywhere()
			} else if bad == "" || setting.name != "PubkeyAcceptedAlgorithms" && !strings.EqualFold(strings.Join(line.Args, " "), strings.Join(values, " ")) {
				continue // another line comes first. sshd writes the algorithms in another way
			}
			if !line.Uncertain(known) {
				always = append(always, line)
			} else if bad != "" {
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
	if reason, advice := s.distrusted(*user); reason != "" {
		return "", refuse(reason, "Run: "+advice)
	}
	return limit, nil
}

// distrusted says why sshd does not trust the file with the keys of a user, or returns "":
// with StrictModes only he and root may be able to change it and what it is in.
func (s *Setup) distrusted(user account) (reason, advice string) {
	uid, _ := s.owner(user.uid, user.gid)
	root, _ := s.owner(0, 0)
	file := filepath.Join(user.home, authorizedKeys)
	for _, path := range []string{user.home, filepath.Dir(file), file} {
		info, err := os.Stat(s.at(path))
		if err != nil {
			continue // the setup creates it
		}
		if info.Mode().Perm()&0o022 != 0 {
			return "others can write to " + path + ", so the SSH server does not trust what is in it", "chmod go-w " + path
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid && int(st.Uid) != root {
			return path + " belongs to another user, so the SSH server does not trust what is in it", "chown " + user.name + " " + path
		}
	}
	return "", ""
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
