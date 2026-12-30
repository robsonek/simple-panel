// Package setup turns a clean Debian 13 into a server with the panel. It also
// has the commands with which root changes who gets into the panel and who logs
// in over SSH. Everything here runs as root.
package setup

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	configDir = "/etc/simple-panel"

	systemctl = "/usr/bin/systemctl"

	// webGroup is the group that nginx runs as.
	webGroup = "www-data"
)

// Answers are what the administrator is asked for.
type Answers struct {
	Domain    ident.Domain `json:",omitzero"` // of the panel; unset if it only has an address
	Email     string       // for Let's Encrypt
	AdminUser string       // who has started the setup, see Administrator
	AdminKey  ident.SSHKey `json:",omitzero"` // that he has given; unset if he had one
}

// record is the content of agent.SetupPath. It has no secrets.
type record struct {
	Answers
	// EmergencyPassword: the administrator had no password, so the setup gives
	// him one at its end.
	EmergencyPassword bool
	// SSHConfirmed: ConfirmSSH has turned off passwords, and logins of root unless he is the administrator.
	SSHConfirmed bool
	// NoGate: nginx asks for no password in front of the panel. The agent changes this as well, with
	// SetupLock. It is this way round so that a record without a word about it never takes a password away.
	NoGate bool
	// Ungated are the addresses that are not asked for it. The agent changes this as well.
	Ungated agent.Ungated `json:",omitempty"`
	// Finished: every step was done and the secrets were shown.
	Finished bool
	// SSHPorts are the ports, such as "22/tcp", at which the firewall says who reaches SSH, since every one of them has the whole
	// list. If the owner has made each rule of it himself, nothing else knows where they are once SSH has moved.
	SSHPorts []string `json:",omitempty"`
	// Unfinished are parts whose files a later run has changed, but whose services may
	// not have read them. See mark.
	Unfinished []string `json:",omitempty"`
	// ShownKey tells which recovery key somebody has seen, see keyID. A run that has made
	// one can fail before it shows it, and then a later one has to.
	ShownKey string `json:",omitempty"`
}

// Setup prepares the server it runs on.
type Setup struct {
	run sysrun.Runner
	out io.Writer

	record  *record // nil before the first run
	stepNow int
	steps   []step

	named       map[string]string // what the owner has changed, by a key: see Run
	failed      []string          // steps of a later run that ended with an error
	rulesLoaded bool              // the kernel has the rules of the firewall since this run

	firewallLeftOff bool // see leftOff

	// sshWaits are the ports that cannot have the list of addresses for SSH because of a rule of the owner, see openSSHForSome.
	sshWaits map[string]error

	// sshAlone are the reasons for which a later run changes nothing about SSH and its ports
	// in the firewall: the owner runs it in a way that the setup does not understand.
	sshAlone []string

	// Tests replace these.
	root       string
	owner      func(uid, gid int) (int, int)
	ensureRepo func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error
	install    func(context.Context, apt.Runner, rpc.Progress, ...string) error
	minimal    func(context.Context, apt.Runner, rpc.Progress, ...string) error // install without recommended packages
	nginxBase  func(context.Context, sysrun.Runner, rpc.Progress) error
	network    func(context.Context, sysrun.Runner) (problem string, err error) // agent.EnsureNetwork
	// forPackages returns what apt has to use. If packages of MariaDB are only half installed, apt
	// finishes them with whatever it does, and no backup and no restore may need MariaDB then.
	forPackages func(ctx context.Context, r sysrun.Runner) (apt.Runner, error)
	// spareMariaDB calls restart while no backup and no restore needs MariaDB.
	spareMariaDB func(ctx context.Context, r sysrun.Runner, restart func() error) error
	// exclusively calls change while the agent changes no site. Whatever has nginx read
	// its files belongs in there.
	exclusively func(ctx context.Context, r sysrun.Runner, change func() error) error

	// changeNginx is agent.ApplyNginx.
	changeNginx func(ctx context.Context, r sysrun.Runner, change func(*sysrun.Txn) error) (used bool, err error)
	nameOwner   func(r sysrun.Runner, name ident.Domain) (site string, err error)
	certify     func(context.Context, sysrun.Runner, rpc.Progress) (complete bool, message string, err error)
	setEmail    func(context.Context, sysrun.Runner, ident.Email, rpc.Progress) error
	address     func() (netip.Addr, error)
	request     func(ctx context.Context, password string) (status int, err error)
	behindGate  func(ctx context.Context) (status int, err error)
	addresses   func(ctx context.Context, name string) ([]netip.Addr, error)
	greeting    func(ctx context.Context, address string) (string, error)
	changedAt   func(path string) (time.Time, error) // sshd.Changed, whose time tests cannot set
	getenv      func(string) string
	self        int // the PID of this process
	backupsOn   func(context.Context, sysrun.Runner, rpc.Progress) (agent.LocalBackups, error)
	backupsWork func(context.Context, sysrun.Runner) error

	recoveryKey string // of the backups on this server
	backupsKept string // for how long
}

// New returns a Setup that starts programs with r and tells the user on out what
// it does.
func New(r sysrun.Runner, out io.Writer) *Setup {
	s := &Setup{
		run: r, out: out, named: map[string]string{},
		owner:        func(uid, gid int) (int, int) { return uid, gid },
		ensureRepo:   apt.EnsureRepo,
		install:      apt.Install,
		minimal:      apt.InstallMinimal,
		nginxBase:    agent.EnsureNginxBase,
		network:      agent.EnsureNetwork,
		exclusively:  agent.Exclusively,
		changeNginx:  agent.ApplyNginx,
		forPackages:  agent.RunnerForPackages,
		spareMariaDB: agent.WhileNobodyNeedsMariaDB,
		nameOwner:    agent.NameOwner,
		certify:      agent.CertifyPanel,
		setEmail:     agent.SetEmail,
		address:      serverAddress,
		addresses: func(ctx context.Context, name string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", name)
		},
		greeting:  sshd.Greeting,
		changedAt: sshd.Changed,
		getenv:    os.Getenv,
		self:      os.Getpid(),
		backupsOn: func(ctx context.Context, r sysrun.Runner, p rpc.Progress) (agent.LocalBackups, error) {
			return agent.New(r).SetUpBackups(ctx, p)
		},
		backupsWork: func(ctx context.Context, r sysrun.Runner) error { return agent.New(r).CheckLocalBackups(ctx) },
	}
	s.request, s.behindGate = s.requestPanel, s.requestSocket
	s.steps = []step{
		{"Adding the package repositories of PHP, nginx and MariaDB", s.repositories},
		{"Installing the firewall, fail2ban and other tools", s.tools},
		{"Closing all ports except those of SSH and the websites", s.firewall},
		{"Preparing the administrator account", s.admin},
		{"Letting SSH sessions tell how they were opened", s.sshSessions},
		{"Turning on automatic security updates", s.updates},
		{"Installing nginx", s.nginx},
		{"Installing PHP", s.php}, // on a later run it may be another version than ident.DefaultPHP
		{"Installing MariaDB, for programs on this server only", s.mariadb},
		{"Turning on daily backups", s.backups},
		{"Making the panel answer", s.panel},
		{"Blocking addresses that guess passwords", s.fail2ban},
		{"Checking that the panel answers", s.finish},
	}
	return s
}

type step struct {
	title string
	do    func(context.Context) error
}

// begin prints the title of the next step. The first one is Check.
func (s *Setup) begin(title string) {
	s.stepNow++
	fmt.Fprintf(s.out, "[%2d/%d] %s\n", s.stepNow, len(s.steps)+1, title)
}

// note prints a detail of the present step.
func (s *Setup) note(message string) {
	// One line per package is enough.
	if !strings.HasPrefix(message, "Unpacking ") {
		fmt.Fprintf(s.out, "        %s\n", message)
	}
}

// Earlier returns the answers of an earlier run, or nil. Check must have been
// called.
func (s *Setup) Earlier() *Answers {
	if s.record == nil {
		return nil
	}
	return &s.record.Answers
}

// Run does everything that remains to be done after Check. If it fails or is
// interrupted, another run continues.
//
// The first run is strict: it ends at the first error, and only a server on which
// everything is as it should be is ready. On a server where the setup has finished, a run
// checks and repairs, and every step has to follow this:
//
//   - Look at what really runs, not only at files, and repair what is broken: a service
//     that has stopped, a file that is damaged or gone, a rule that the kernel lacks.
//   - Respect what the owner has changed on purpose, such as a service that is disabled or
//     a setting in a file of his own. Do not change it back, but put it into s.named with
//     what it means and how to undo it. Never take a right or a key as broken that he may
//     have taken away.
//   - Do not end at the first deviation. Whatever a step cannot do goes on the list, and
//     the other steps still come: they may repair what is more urgent.
//
// Such a run ends with "ready, except for" what is in s.named. It ends with an error if
// something stays broken, if the panel cannot work, or if the server is not protected as
// the setup has promised.
func (s *Setup) Run(ctx context.Context, answers Answers) error {
	if err := s.accept(ctx, answers); err != nil {
		return err
	}
	later := s.finished()
	for _, step := range s.steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.begin(step.title)
		if err := step.do(ctx); err != nil {
			err = fmt.Errorf("step %d of %d, %q: %w", s.stepNow, len(s.steps)+1, step.title, err)
			if !later || ctx.Err() != nil || s.stepNow > len(s.steps) {
				return err
			}
			s.note("This failed: " + err.Error())
			s.failed = append(s.failed, err.Error())
		}
	}
	return nil
}

// accept checks the answers against the server and records them.
func (s *Setup) accept(ctx context.Context, answers Answers) error {
	old := s.record
	if old != nil && old.Finished {
		if answers == old.Answers {
			return nil
		}
		return errors.New("the setup of this server has finished with other values. To change the domain, run: sudo simple-panel domain NAME. To change the e-mail address, run: sudo simple-panel email ADDRESS. Run the setup without these flags to check the server")
	}
	if err := s.suitable(answers.AdminUser); err != nil {
		return err
	}
	key, limited, err := s.adminKey(ctx, answers)
	if err != nil {
		return err
	}
	if limited != "" {
		s.note(limited)
	}
	if err := s.admits(ctx, answers.AdminUser, key); err != nil {
		return err
	}
	// A new server asks for no password in front of the panel. If one has a password and no record, nobody has said
	// that everybody may see the sign-in now.
	hasPassword, err := s.exists(gatePasswords)
	if err != nil {
		return err
	}
	next := record{Answers: answers, NoGate: !hasPassword}
	if old != nil {
		next.NoGate, next.Ungated = old.NoGate, old.Ungated
	}
	if old != nil {
		next.ShownKey = old.ShownKey
	}
	if old != nil && old.AdminUser == answers.AdminUser {
		next.EmergencyPassword = old.EmergencyPassword
	}
	if old != nil && old.AdminKey != (ident.SSHKey{}) && (old.AdminUser != answers.AdminUser || !isKey(old.AdminKey.String(), answers.AdminKey)) {
		s.note(fmt.Sprintf("The SSH key %s of the earlier run may let somebody in as %s. If you do not want that, remove it from %s of his home directory", old.AdminKey, old.AdminUser, authorizedKeys))
	}
	if err := os.MkdirAll(s.at(configDir), 0o711); err != nil {
		return err
	}
	return s.save(next)
}

func (r record) encode() ([]byte, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	return append(data, '\n'), err
}

func (s *Setup) save(r record) error {
	data, err := r.encode()
	if err != nil {
		return err
	}
	if _, err := s.ensure(agent.SetupPath, data, 0o600, 0); err != nil {
		return err
	}
	s.record = &r
	return nil
}

// load reads the record of an earlier run into s.record.
func (s *Setup) load() error {
	data, err := os.ReadFile(s.at(agent.SetupPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	r := new(record)
	if err := json.Unmarshal(data, r); err != nil {
		return fmt.Errorf("%s: %w", agent.SetupPath, err)
	}
	s.record = r
	return nil
}

// loadFinished is for commands that need a server that is set up.
func (s *Setup) loadFinished() error {
	if err := s.load(); err != nil {
		return err
	}
	if s.record == nil || !s.record.Finished {
		return errors.New("this server is not set up yet; run: sudo simple-panel setup")
	}
	return nil
}

var lockPath = agent.SetupLock // replaced by tests

// lock keeps the locked file open: an unreachable one would be closed.
var lock *os.File //nolint:unused // nobody has to read it

// Lock keeps two commands from changing the server at the same time, until the
// process ends.
func Lock() error {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errors.New("another simple-panel command is changing this server; wait until it ends")
	}
	lock = f
	return err
}

// at returns where a path of the server is, which only differs in tests.
func (s *Setup) at(path string) string { return filepath.Join(s.root, path) }

func (s *Setup) exists(path string) (bool, error) {
	_, err := os.Lstat(s.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ensure writes a file of root unless it is there with this content, mode and
// group.
func (s *Setup) ensure(path string, data []byte, mode fs.FileMode, gid int) (changed bool, err error) {
	if changed, err = s.differs(path, data, mode, gid); err != nil || !changed {
		return false, err
	}
	if err := s.wrote(path, data); err != nil {
		return false, err
	}
	uid, gid := s.owner(0, gid)
	if err := sysrun.WriteFile(s.at(path), data, mode, uid, gid); err != nil {
		return true, err
	}
	return true, s.wrote(path, data)
}

// wrote records what is about to be written, and that it is there, so that the agent can tell after an upgrade whether
// somebody has changed it since.
func (s *Setup) wrote(path string, data []byte) error {
	return agent.RecordWritten(s.root, s.owner, path, data)
}

// differs reports whether ensure has to write a file.
func (s *Setup) differs(path string, data []byte, mode fs.FileMode, gid int) (bool, error) {
	uid, gid := s.owner(0, gid)
	info, err := os.Lstat(s.at(path))
	if err != nil || info.Mode() != mode {
		return true, nil //nolint:nilerr // if it cannot be written either, that tells why
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != uid || int(st.Gid) != gid {
		return true, nil
	}
	old, err := os.ReadFile(s.at(path))
	return !bytes.Equal(old, data), err
}

// put writes the configuration of a part of the server, given as the content of its
// files by path, and reports whether the services have to read it. If they have, done
// must follow once they did.
func (s *Setup) put(part string, files map[string][]byte) (due bool, err error) {
	changed := false
	for path, data := range files {
		differs, err := s.differs(path, data, 0o644, 0)
		if err != nil {
			return false, err
		}
		changed = changed || differs
	}
	if changed {
		if err := s.mark(part); err != nil {
			return false, err
		}
	}
	for path, data := range files {
		if _, err := s.ensure(path, data, 0o644, 0); err != nil {
			return false, err
		}
	}
	return s.due(part, changed), nil
}

// mark notes, before the first file of a part changes, that its services will have to
// read them. If they do not get to it, because that fails or this program is killed,
// the files look right to the next run, which only then knows that the work is not
// done. Until the setup has finished for the first time, every run does everything.
func (s *Setup) mark(part string) error {
	if !s.finished() || slices.Contains(s.record.Unfinished, part) {
		return nil
	}
	next := *s.record
	next.Unfinished = append(slices.Clone(next.Unfinished), part)
	return s.save(next)
}

// done takes the note of mark back.
func (s *Setup) done(part string) error {
	if s.record == nil || !slices.Contains(s.record.Unfinished, part) {
		return nil
	}
	next := *s.record
	next.Unfinished = slices.DeleteFunc(slices.Clone(next.Unfinished), func(p string) bool { return p == part })
	return s.save(next)
}

// finished reports whether the setup has been completed at least once.
func (s *Setup) finished() bool { return s.record != nil && s.record.Finished }

// due reports whether the services of a part have to read their configuration again:
// if it has changed now, or if an earlier run may not have got that far.
func (s *Setup) due(part string, changed bool) bool {
	return changed || !s.finished() || slices.Contains(s.record.Unfinished, part)
}

// command runs a program that is given nothing secret, and returns its output.
func (s *Setup) command(ctx context.Context, path string, args ...string) (string, error) {
	res, err := s.run.Run(ctx, sysrun.Cmd{Path: path, Args: args})
	return res.Stdout, withStderr(err)
}

// withStderr adds what a program complained about. It is only for programs that
// know nothing secret.
func withStderr(err error) error {
	var exit *sysrun.ExitError
	if errors.As(err, &exit) && strings.TrimSpace(exit.Stderr) != "" {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(exit.Stderr))
	}
	return err
}

// Replaced by tests.
var (
	pollDelay  = 200 * time.Millisecond
	reloadWait = 20 * time.Second
)

// poll waits until ok returns nil, and gives its last error up after reloadWait.
func poll(ctx context.Context, ok func() error) error {
	deadline := time.Now().Add(reloadWait)
	for {
		err := ok()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollDelay):
		}
	}
}

//go:embed templates
var templateFiles embed.FS

var templates = template.Must(template.New("").Option("missingkey=error").Funcs(template.FuncMap{"pattern": regexp.QuoteMeta}).ParseFS(templateFiles, "templates/*.tmpl"))

// render fills in a template with validated values, numbers and constants.
func render(name string, data any) []byte {
	var b bytes.Buffer
	if err := templates.ExecuteTemplate(&b, name+".tmpl", data); err != nil {
		panic(err) // the template does not fit its data
	}
	return b.Bytes()
}
