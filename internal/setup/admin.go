package setup

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/crypto/ssh"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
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

// ParseEmail checks an address for Let's Encrypt.
func ParseEmail(address string) (string, error) {
	email, err := ident.ParseEmail(address)
	return email.String(), err
}

// Administrator says who the administrator of the server is: whoever has started this run, with sudo or as root, or the
// one of the record once the setup has ended. It comes before the questions and before the first change, so that somebody
// who has meant another one can stop. hasKey: SSH lets him in with a key already.
func (s *Setup) Administrator(ctx context.Context) (name string, hasKey bool, err error) {
	if s.finished() {
		return s.record.AdminUser, true, nil
	}
	name, why := "root", "because nobody has started this with sudo"
	if user := s.getenv("SUDO_USER"); user != "" && user != "root" {
		name, why = user, "who has started this with sudo"
	}
	if s.record != nil && s.record.AdminUser != name {
		why += ", and no longer " + s.record.AdminUser + " as in the earlier run"
	}
	s.note(fmt.Sprintf("The administrator of this server is %s, %s. If that is not right, stop with Ctrl-C, and start it with sudo as the user with whom you log in", name, why))
	if err := s.suitable(name); err != nil {
		return "", false, err
	}
	if _, err := s.canLogIn(ctx, name, ident.SSHKey{}); err != nil {
		return "", false, err
	}
	lines, err := s.presentKeys(ctx, name)
	return name, len(lines) > 0, err
}

// suitable refuses an administrator who has no login.
func (s *Setup) suitable(name string) error {
	fail := func(reason string) error {
		return fmt.Errorf("the user %s cannot be the administrator: %s. Start this with sudo as the user with whom you log in", name, reason)
	}
	user, err := s.lookup(name)
	if err != nil {
		return err
	}
	if user == nil {
		return fail("there is no such user in /etc/passwd")
	}
	if (user.uid == 0) != (name == "root") || user.uid != 0 && user.gid == 0 {
		return fail("he shares the number of root, or his group")
	}
	switch filepath.Base(user.shell) {
	case "nologin", "false":
		return fail("he cannot log in, because his shell is " + user.shell)
	}
	if info, err := os.Stat(s.at(user.home)); err != nil || !info.IsDir() {
		return fail("his home directory " + user.home + " does not exist")
	}
	return nil
}

// authorizedKey is a line of the file with the keys of a user.
type authorizedKey struct {
	number  int
	key     ident.SSHKey
	hinders string // why nobody gets a session of his own with it, or ""
	limited bool   // to some addresses
}

// authorizedLines reads such a file, each key once. sshd takes the first line that has the key and fits the connection: it
// only goes on to another one after a from= that does not fit. So limited can be a warning too many if the same key
// follows without it. What is no key that sshd knows is left out.
func authorizedLines(present []byte) (lines []authorizedKey) {
	number := 0
	for text := range strings.Lines(string(present)) {
		number++
		public, comment, options, _, err := ssh.ParseAuthorizedKey([]byte(text))
		if err != nil {
			continue
		}
		key, err := ident.ParsePresentSSHKey(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))) + " " + comment)
		if err != nil || slices.ContainsFunc(lines, func(l authorizedKey) bool { return isKey(l.key.String(), key) }) {
			continue
		}
		line := authorizedKey{number: number, key: key}
		terminal := true
		for _, option := range options {
			name, _, _ := strings.Cut(strings.ToLower(option), "=")
			switch name {
			case "command":
				line.hinders = "only runs a command, such as the hint of a provider"
			case "expiry-time":
				line.hinders = "ends at some time"
			case "cert-authority":
				line.hinders = "is for certificates"
			case "restrict", "no-pty":
				terminal = false
			case "pty":
				terminal = true
			case "from":
				line.limited = true
			}
		}
		if !terminal && line.hinders == "" {
			line.hinders = "gets no terminal"
		}
		lines = append(lines, line)
	}
	return lines
}

// presentKeys returns the keys with which SSH lets a user in already, those from everywhere first.
func (s *Setup) presentKeys(ctx context.Context, name string) (lines []authorizedKey, err error) {
	user, _, err := s.loginOf(name)
	if err != nil {
		return nil, err
	}
	present, err := s.keysOf(ctx, *user)
	if err != nil {
		return nil, err
	}
	for _, line := range authorizedLines(present) {
		if line.hinders != "" {
			continue
		}
		if _, err := s.canLogIn(ctx, name, line.key); err == nil {
			lines = append(lines, line)
		}
	}
	slices.SortStableFunc(lines, func(a, b authorizedKey) int { return cmp.Compare(btoi(a.limited), btoi(b.limited)) })
	return lines, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// adminKey returns the key with which the administrator gets in: the one he has given, or one that he had. limited says
// that it only counts from some addresses, or "".
func (s *Setup) adminKey(ctx context.Context, answers Answers) (key ident.SSHKey, limited string, err error) {
	name := answers.AdminUser
	user, _, err := s.loginOf(name)
	if err != nil {
		return key, "", err
	}
	file := filepath.Join(user.home, authorizedKeys)
	about := func(line authorizedKey) string {
		if !line.limited {
			return ""
		}
		return fmt.Sprintf("The key in line %d of %s lets %s in from some addresses only. Make sure that yours is one of them", line.number, file, name)
	}
	another := "" // is only for root, whom somebody else can have become
	if name == "root" {
		another = ", or start this with sudo as the user with whom you log in"
	}
	if answers.AdminKey == (ident.SSHKey{}) {
		lines, err := s.presentKeys(ctx, name)
		if err != nil {
			return key, "", err
		}
		if len(lines) == 0 {
			return key, "", fmt.Errorf("SSH finds no key of %s with which he could log in, and none was given; use --admin-key", name)
		}
		return lines[0].key, about(lines[0]), nil
	}
	present, err := s.keysOf(ctx, *user)
	if err != nil {
		return key, "", err
	}
	for _, line := range authorizedLines(present) {
		if !isKey(line.key.String(), answers.AdminKey) {
			continue
		}
		if line.hinders != "" {
			return key, "", fmt.Errorf("%s could not log in with this key: line %d of %s has it already, and there it %s. Remove that line%s", name, line.number, file, line.hinders, another)
		}
		limited = about(line)
	}
	return answers.AdminKey, limited, nil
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
	if name == "root" {
		if err := s.rootCanLogIn(ctx); err != nil {
			return nil, err
		}
	}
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

// rootCanLogIn returns an error if sshd does not let root in with a key.
func (s *Setup) rootCanLogIn(ctx context.Context) error {
	conf, err := s.sshConfig(ctx, "root")
	if err != nil {
		return err
	}
	switch value := conf.Setting("permitrootlogin"); value {
	case "no", "forced-commands-only":
		return fmt.Errorf("SSH does not let root log in (PermitRootLogin %s). Start this with sudo as the user with whom you log in", value)
	}
	return nil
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
	present, err := s.keysOf(ctx, *user)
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
// and otherwise what limits him to some addresses, or "".
func (s *Setup) sshAccess(ctx context.Context, name string) (limit string, err error) {
	_, groups, err := s.loginOf(name)
	if err != nil {
		return "", err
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
	return sshd.EffectiveFrom(ctx, s.run, name, from, conf.Ports()[0])
}

// loginOf returns an account and its groups.
func (s *Setup) loginOf(name string) (*account, []string, error) {
	user, err := s.lookup(name)
	if err != nil {
		return nil, nil, err
	}
	if user == nil {
		return nil, nil, fmt.Errorf("there is no user %s in /etc/passwd", name)
	}
	groups, err := s.groupsOf(*user)
	return user, groups, err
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
		groups = []string{user.name} // the primary one has no line
	}
	return groups, nil
}

// admin makes sure that the administrator gets in with a key, and notes whether he has a password for the console. Nothing
// else of his account changes. Once the setup has finished, his keys are his: one that he has replaced must not come back.
func (s *Setup) admin(ctx context.Context) error {
	if err := s.keepNumbers(); err != nil {
		return err
	}
	if err := s.recordSites(s.run, !s.finished()); err != nil {
		if !s.finished() {
			return err
		}
		text := err.Error()
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			text = strings.TrimSpace(reported.Message + ". The reason: " + fmt.Sprint(errors.Unwrap(reported)))
		}
		s.named["accounts"] = text // the sites go on, and so do the other steps
	}
	if s.record.Finished {
		return s.sudo(ctx)
	}
	name := s.record.AdminUser
	user, _, err := s.loginOf(name)
	if err != nil {
		return err
	}
	if usable, err := s.hasPassword(name); err != nil {
		return err
	} else if !usable && !s.record.EmergencyPassword {
		next := *s.record
		next.EmergencyPassword = true
		if err := s.save(next); err != nil {
			return err
		}
	}
	if s.record.AdminKey != (ident.SSHKey{}) {
		if err := s.addKey(ctx, *user, s.record.AdminKey); err != nil {
			return fmt.Errorf("add the SSH key of %s: %w", name, err)
		}
	}
	// Once more: minutes have passed since the start.
	key, _, err := s.adminKey(ctx, s.record.Answers)
	if err != nil {
		return err
	}
	if _, err := s.canLogIn(ctx, name, key); err != nil {
		return err
	}
	return s.sudo(ctx)
}

// sudo lets "simple-panel ssh confirm" see how the session was opened. What somebody has added to the file stays, if sudo
// can read it.
func (s *Setup) sudo(ctx context.Context) error {
	check := func(rules []byte) error {
		_, err := s.run.Run(ctx, sysrun.Cmd{Path: "/usr/sbin/visudo", Args: []string{"--check", "--file=-"}, Stdin: strings.NewReader(string(rules))})
		return err
	}
	rules := render("sudoers", nil)
	present, err := os.ReadFile(s.at(sudoersPath))
	var exit *sysrun.ExitError
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := check(present); err == nil {
			rules = present
		} else if errors.As(err, &exit) {
			s.note(sudoersPath + " is damaged, so sudo does not read it. Writing it again")
		} else {
			return err
		}
	}
	if err := check(rules); err != nil {
		return withStderr(err)
	}
	_, err = s.ensure(sudoersPath, rules, 0o440, 0)
	return err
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
	user, groups, err := s.loginOf(name)
	if err != nil {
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

// keysOf returns the authorized keys of a user. It works with the permissions of the user, whose home directory may have
// anything in it. In that of root only root can write.
func (s *Setup) keysOf(ctx context.Context, user account) ([]byte, error) {
	switch info, err := os.Lstat(s.at(filepath.Join(user.home, authorizedKeys))); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case info.Size() > maxAuthorizedKeys:
		return nil, fmt.Errorf("%s is larger than %d bytes", authorizedKeys, maxAuthorizedKeys)
	}
	if user.uid == 0 {
		return os.ReadFile(s.at(filepath.Join(user.home, authorizedKeys)))
	}
	home, err := s.homeOf(user)
	if err != nil {
		return nil, err
	}
	return home.ReadTail(ctx, authorizedKeys, maxAuthorizedKeys)
}

func (s *Setup) homeOf(user account) (sysrun.SiteFS, error) {
	return sysrun.NewSiteFS(s.run, user.home, sysrun.Cred{UID: uint32(user.uid), GID: uint32(user.gid)})
}

// isKey reports whether a line of the authorized keys has a key, without any options.
func isKey(line string, key ident.SSHKey) bool {
	fields, wanted := strings.Fields(line), strings.Fields(key.String())
	return len(fields) >= 2 && len(wanted) >= 2 && slices.Equal(fields[:2], wanted[:2])
}

// addKey adds a key to those that the user has.
func (s *Setup) addKey(ctx context.Context, user account, key ident.SSHKey) error {
	present, err := s.keysOf(ctx, user)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(authorizedLines(present), func(line authorizedKey) bool { return isKey(line.key.String(), key) }) {
		return nil // adminKey has looked at its options
	}
	if len(present) > 0 && present[len(present)-1] != '\n' {
		present = append(present, '\n')
	}
	present = append(present, key.String()+"\n"...)
	s.note("Adding the SSH key to those of " + user.name)
	if user.uid == 0 {
		file := filepath.Join(user.home, authorizedKeys)
		if err := os.MkdirAll(s.at(filepath.Dir(file)), 0o700); err != nil {
			return err
		}
		_, err := s.ensure(file, present, 0o600, user.gid)
		return err
	}
	home, err := s.homeOf(user)
	if err != nil {
		return err
	}
	if err := home.MkdirAll(ctx, filepath.Dir(authorizedKeys), 0o700); err != nil {
		return err
	}
	return home.WriteFile(ctx, authorizedKeys, present, 0o600)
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
