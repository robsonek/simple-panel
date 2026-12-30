// Package agent implements the operations of the root agent. It trusts neither
// the web process, whose requests it validates itself, nor the sites, whose
// directories it only enters through sysrun.SiteFS.
//
// A site consists of a system user, /var/www/<domain>, a virtual host of nginx
// and, for PHP, an own PHP-FPM service. What was last applied is kept in
// /etc/simple-panel/sites/<domain>.json. A site can have databases in MariaDB,
// scheduled jobs, which cron starts as services of their own, programs that run all the time, instances of Redis, and SSH keys. All of
// it but the data in Redis is backed up by commands of root, which use this package as well.
package agent

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	webDir    = api.WebDir
	configDir = "/etc/simple-panel"
	nginxDir  = configDir + "/nginx"
	nginxConf = nginxDir + "/nginx.conf"
	vhostDir  = nginxDir + "/sites"
	tlsDir    = configDir + "/tls"
	fpmDir    = configDir + "/fpm"

	// passwordDir has a file per site with a password, which only nginx can read.
	passwordDir = configDir + "/passwords"

	specDir = configDir + "/sites"
	unitDir = "/etc/systemd/system"

	stateDir      = "/var/lib/simple-panel"
	acmeDir       = stateDir + "/acme"
	unfinishedDir = stateDir + "/unfinished"

	logDir      = "/var/log/simple-panel"
	nginxLogDir = logDir + "/nginx"
	siteLogDir  = api.SiteLogDir

	customDir = api.OwnNginxDir

	// crontabDir belongs to the cron daemon.
	crontabDir = "/etc/cron.d"

	nginxProgram = "/usr/sbin/nginx"
	systemctl    = "/usr/bin/systemctl"
	journalctl   = "/usr/bin/journalctl"

	// webUser runs the nginx workers. Its group has the same name.
	webUser = "www-data"
)

// Agent performs the operations.
type Agent struct {
	run sysrun.Runner

	// Package apt, which tests replace.
	ensureRepo     func(context.Context, apt.Runner, apt.Repo, rpc.Progress) error
	install        func(context.Context, apt.Runner, rpc.Progress, ...string) error
	installMinimal func(context.Context, apt.Runner, rpc.Progress, ...string) error // without what is recommended
	removePackages func(context.Context, apt.Runner, rpc.Progress, ...string) error

	// locked tells whether a package manager holds a lock file, which tests
	// cannot bring about.
	locked func(path string) (bool, error)

	// The internet and the clock for certificates, which tests replace.
	lookup    func(ctx context.Context, name string) ([]netip.Addr, error)
	addresses func() ([]netip.Addr, error) // of this server, the public ones
	// interfaces returns all addresses of this server.
	interfaces func() ([]netip.Addr, error)
	bridges    func() ([]netip.Prefix, error) // see bridgeNetworks
	// asNginx is addressesForNginx.
	asNginx func(ctx context.Context, name string) (addresses []netip.Addr, complete bool)
	fetch   func(ctx context.Context, to netip.Addr, name, path string) (status int, body string, err error)
	now     func() time.Time

	// download returns what a URL answers, which tests replace.
	download func(ctx context.Context, url string) (string, error)

	// greeting returns what a server says first, which tests replace.
	greeting func(ctx context.Context, address string) (string, error)

	// space returns the free and the whole space of a file system, which tests replace.
	space func(path string) (free, total uint64, err error)

	// disk describes the file system of a path and returns its device, which tests replace.
	disk func(path string) (d api.Disk, device uint64, err error)

	disks diskLook

	usage  usageKeeper
	tried  map[ident.Domain]attempt   // only for countSites
	lateAt map[ident.Domain]time.Time // from when on a count is overdue; with mu

	// holdPackages keeps every package manager from beginning, which tests replace. release is
	// nil if one is at work.
	holdPackages func() (release func(), err error)

	launched time.Time // when this process has begun

	packages packageManager
	updates  pendingUpdates
	nginx    nginxAnswer
	updating sync.Mutex // held by the operation that installs updates
	// packageWork is work with packages, also such that nobody waits for any more.
	packageWork sync.WaitGroup
	renewal     *renewal // the last one, nil before there was one; with mu

	// said is what the loop has logged last about the certificate of a domain. Only
	// the loop uses it.
	said map[ident.Domain]string

	// saidSSH is the same for the SSH access, by user. It is used with changeLock.
	saidSSH map[string]string // with "" for finishSSH

	// sshPending: ensureSSHServer has not been called since the start, or was kept from its work, see finishSSH. It is used with
	// changeLock.
	sshPending bool

	uncertain map[string]bool // the names of targets about which the log says that, see newlyUncertain; with mu

	saidTelemetry string                 // the last warning of FollowTelemetry
	saidPeople    string                 // the last error of peopleUIDs; with mu
	searching     atomic.Pointer[string] // where searchNumbers is, while it runs

	changed func(path string) (time.Time, error) // sshd.Changed, whose time tests cannot set

	guard    func(people func() []int) (sparedPeople, error) // guardSites, which needs a kernel
	nameLook func() (nameState, error)                       // lookAtNames, the same

	reserving sync.Mutex // for the change of the ports that the kernel has reserved

	// Tests set these to work in a directory of their own without being root.
	root  string
	owner func(uid, gid int) (int, int)
	// write is sysrun.WriteFile, for the files and records of writeFile.
	write func(path string, data []byte, mode fs.FileMode, uid, gid int) error
	// setTime is os.Chtimes, for what cron is told.
	setTime func(path string, accessed, changed time.Time) error

	mu      sync.Mutex
	busy    ident.Domain // site of the running operation, or the zero value
	started int          // number of operations so far
	// deletions are the sites whose last backup is made, or that wait to be deleted after it.
	deletions map[ident.Domain]bool

	unguarded error        // why GuardSites has failed
	spared    sparedPeople // what GuardSites has seen last
	seenRules seenRules    // see lookAtRules

	rulesGiven bool            // this process has loaded rules for the network
	ofUnit     []api.Unguarded // see KeepGuards

	askingNetwork chan struct{} // has room for whoever is answered by siteNetwork

	guardUnsaid bool // atTheStart, which only KeepGuards calls, has written a record without knowing the start

	readingBackup  chan struct{}                   // has room for whoever reads a backup in networkInBackup
	backupNetworks map[api.SiteRestore]BackupReach // what that has found, with mu

	networkPoke chan struct{} // see networkChanged

	remoteAllowed bool         // see LetIntoDatabases
	opening       atomic.Int32 // how many databases are being opened, see changeRemote

	networkLock    sync.Mutex // for a load of the rules, and all of these:
	networkTable   string     // what the kernel had after the last load, or ""
	networkContent string     // of the rules at the last load that has worked, and
	networkSeen    string     // what the kernel had after it
	networkGiven   string     // what nft may have loaded last, also if nobody has seen it, or "" before the first load
	networkLoads   int        // since the agent has started
	networkBasis   string     // networkFacts of the rules

	// Only for repairNetwork:
	networkRepaired int // see networkRepairs
	networkUnsure   int // how often in a row the kernel has not said what it has

	// With mu:
	networkProblem string   // see renewNetwork
	networkInPlace bool     // networkProblem is not about the rules, which are there
	networkAway    string   // why repairNetwork cannot bring the table back, or ""
	networkLooked  bool     // renewNetwork has said how the rules are
	networkClosed  bool     // a site is closed, or nobody can tell
	networkLoose   string   // the closed sites that could start without the rules
	networkIdle    []string // the closed sites that do not start although the rules are there again
	networkStill   []string // the open sites that the rules still have as closed, because no new ones can be loaded
	networkWaiting string   // the closed sites that were started only after the server, see startNetworkUnit
	networkStart   string   // see startOfServer

	hearNetwork func(ctx context.Context, changed func()) error
}

// New returns an Agent that starts programs with r.
func New(r sysrun.Runner) *Agent {
	a := &Agent{
		run: r, guard: guardSites, nameLook: lookAtNames, networkPoke: make(chan struct{}, 1), hearNetwork: hearNetwork, readingBackup: make(chan struct{}, 1), backupNetworks: map[api.SiteRestore]BackupReach{}, askingNetwork: make(chan struct{}, networkAnswers), bridges: bridgeNetworks, ensureRepo: apt.EnsureRepo, install: apt.Install, installMinimal: apt.InstallMinimal, removePackages: apt.Remove,
		addresses: publicAddresses, interfaces: allAddresses, fetch: fetchFrom, download: download, now: time.Now, greeting: sshd.Greeting, space: spaceLeft,
		disk: diskOf, packages: realPackages(),
		tried: map[ident.Domain]attempt{}, said: map[ident.Domain]string{}, saidSSH: map[string]string{}, sshPending: true, uncertain: map[string]bool{}, changed: sshd.Changed,
		owner: func(uid, gid int) (int, int) { return uid, gid }, launched: time.Now(), write: sysrun.WriteFile, setTime: os.Chtimes,
	}
	a.lookup = a.lookupAddresses
	a.asNginx = a.addressesForNginx
	a.locked, a.holdPackages = a.isLocked, a.lockPackages
	return a
}

// Register adds the operations to s.
func (a *Agent) Register(s *rpc.Server) {
	rpc.Handle(s, api.OpSiteApply, a.applyRequested)
	// These take as long as the backup that they begin with, and longer.
	rpc.HandleLong(s, api.OpSiteDelete, a.deleteSite)
	rpc.HandleLong(s, api.OpBackupRestore, a.restoreBackup)
	rpc.HandleLong(s, api.OpSiteRestore, a.restoreMissing)
	rpc.HandleRead(s, api.OpSiteStatus, a.siteStatus)
	rpc.HandleRead(s, api.OpSiteCheck, a.checkSites)
	rpc.HandleRead(s, api.OpSiteUsage, a.siteUsage)
	rpc.HandleRead(s, api.OpSiteNetwork, a.siteNetwork)
	rpc.HandleRead(s, api.OpDiskUsage, a.diskUsage)
	rpc.HandleRead(s, api.OpSiteList, a.listSites)
	rpc.HandleRead(s, api.OpSiteHashPassword, a.hashPassword)
	rpc.HandleRead(s, api.OpSiteCheckTarget, a.checkTarget)
	rpc.HandleRead(s, api.OpSiteCloudflare, a.cloudflareNames)
	// This one, OpSiteApply and the removal of PHP take changeLock themselves.
	rpc.Handle(s, api.OpTLSIssue, a.issueTLS)
	rpc.Handle(s, api.OpTLSUpload, exclusively(a, a.uploadTLS))
	rpc.HandleRead(s, api.OpTLSCheck, a.checkTLS)
	rpc.HandleRead(s, api.OpTLSStatus, a.tlsStatus)
	rpc.HandleRead(s, api.OpPHPList, a.listPHP)
	rpc.HandleLong(s, api.OpPHPInstall, a.installPHP)
	rpc.HandleLong(s, api.OpPHPRemove, a.removePHP)
	rpc.HandleLong(s, api.OpPHPExtensionAdd, a.addPHPExtension)
	rpc.HandleLong(s, api.OpPHPExtensionRemove, a.removePHPExtension)
	rpc.HandleRead(s, api.OpTLSList, a.listCertificates)
	rpc.HandleRead(s, api.OpServerStatus, a.serverStatus)
	rpc.Handle(s, api.OpServerReboot, a.rebootServer)
	rpc.HandleRead(s, api.OpServerSettings, a.serverSettings)
	rpc.HandleRead(s, api.OpServerVersions, a.serverVersions)
	rpc.HandleRead(s, api.OpServerAddresses, a.serverAddresses)
	rpc.HandleRead(s, api.OpServiceList, a.listServices)
	rpc.Handle(s, api.OpServiceRestart, a.restartService)
	rpc.HandleRead(s, api.OpNginxCheck, a.checkNginx)
	rpc.HandleRead(s, api.OpNotifyStatus, a.notifyStatus)
	rpc.HandleRead(s, api.OpUpdatesList, a.listUpdates)
	rpc.HandleLong(s, api.OpUpdatesLook, a.lookForUpdates)
	// Next to the others: it only follows a service that installs.
	rpc.HandleLong(s, api.OpUpdatesInstall, a.installUpdates)
	rpc.Handle(s, api.OpUpdatesMode, exclusively(a, a.setUpdatesMode))
	rpc.HandleRead(s, api.OpFileList, a.listFiles)
	rpc.HandleLong(s, api.OpTLSEmail, a.changeEmail)
	rpc.Handle(s, api.OpPanelGate, a.changeGate)
	rpc.Handle(s, api.OpFilesRepair, a.repairFiles)
	rpc.Handle(s, api.OpFirewallApply, exclusively(a, a.applyFirewall))
	rpc.HandleRead(s, api.OpFirewallStatus, a.firewallStatus)
	rpc.Handle(s, api.OpDBCreate, exclusivelyWithin(a, dbChangeWait, a.createDatabase))
	rpc.Handle(s, api.OpDBDrop, exclusively(a, a.dropDatabase))
	rpc.Handle(s, api.OpDBResetPassword, exclusivelyWithin(a, dbChangeWait, a.resetDatabasePassword))
	rpc.HandleRead(s, api.OpDBList, a.listDatabases)
	rpc.HandleRead(s, api.OpDBOutside, a.outsideDatabases)
	rpc.HandleLong(s, api.OpDBRemote, a.changeRemote)
	rpc.Handle(s, api.OpDBRemotePassword, exclusivelyWithin(a, dbChangeWait, a.resetRemotePassword))
	rpc.Handle(s, api.OpCronApply, exclusively(a, a.applyCron))
	rpc.Handle(s, api.OpCronRun, exclusively(a, a.runCron))
	rpc.Handle(s, api.OpCronStop, exclusively(a, a.stopCron))
	rpc.HandleRead(s, api.OpCronStatus, a.cronStatus)
	rpc.HandleRead(s, api.OpCronOutput, a.cronOutput)
	// It takes its locks itself: the packages and large data need their time.
	rpc.HandleLong(s, api.OpRedisApply, a.applyRedis)
	rpc.HandleRead(s, api.OpRedisStatus, a.redisStatus)
	// It waits for programs that go, without the lock.
	rpc.HandleLong(s, api.OpProgramsApply, a.applyPrograms)
	rpc.Handle(s, api.OpProgramRestart, exclusively(a, a.restartProgram))
	rpc.HandleRead(s, api.OpProgramsStatus, a.programsStatus)
	rpc.HandleRead(s, api.OpProgramOutput, a.programOutput)
	rpc.Handle(s, api.OpSSHKeysApply, exclusively(a, a.applySSHKeys))
	rpc.HandleRead(s, api.OpSSHKeysStatus, a.sshKeysStatus)
	rpc.HandleRead(s, api.OpLogsTail, a.tailLog)
	rpc.Handle(s, api.OpBackupRun, a.runBackup)
	rpc.Handle(s, api.OpBackupSchedule, exclusively(a, a.scheduleBackups))
	rpc.HandleRead(s, api.OpBackupList, a.listBackups)
	rpc.HandleRead(s, api.OpBackupNetwork, a.backupNetwork)
}

// begin notes that an operation changes a site, until end is called. There is only one
// at a time, because the caller has changeLock.
func (a *Agent) begin(domain ident.Domain) (end func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.busy = domain
	a.started++
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.busy = ident.Domain{}
	}
}

// beginDeletion notes that a site is going to be deleted, until end is called. The deletion goes on
// for a client that has left, whoever that is, so everybody else has to know.
func (a *Agent) beginDeletion(domain ident.Domain) (end func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deletions == nil {
		a.deletions = map[ident.Domain]bool{}
	}
	a.deletions[domain] = true
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.deletions, domain)
	}
}

// deletionBegan reports whether a site is going to be deleted. A command of root is another
// process, of which only the last backup can be seen.
func (a *Agent) deletionBegan(ctx context.Context, domain ident.Domain) bool {
	if a.deletes(domain) {
		return true
	}
	unit := backupUnit("last-backup", domain)
	shown, err := a.showUnits(ctx, "Id,ActiveState,Job", []string{unit})
	return err == nil && jobRuns(shown[unit])
}

// deletes is deletionBegan for this process alone.
func (a *Agent) deletes(domain ident.Domain) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deletions[domain]
}

// running returns the site of the running operation and how many operations have
// begun so far.
func (a *Agent) running() (domain ident.Domain, started int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.busy, a.started
}

// at returns where a path of the server is, which only differs in tests.
func (a *Agent) at(path string) string { return filepath.Join(a.root, path) }

// exists reports whether there is anything at path, without following it if it
// is a link.
func (a *Agent) exists(path string) (bool, error) {
	_, err := os.Lstat(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

//go:embed templates
var templateFiles embed.FS

var templates = template.Must(template.New("").Option("missingkey=error").Funcs(template.FuncMap{"pattern": regexp.QuoteMeta, "unreachable": unreachableList}).ParseFS(templateFiles, "templates/*.tmpl"))

// render fills in a template. The values are validated identifiers, addresses,
// numbers and constants, so they need no escaping.
func render(name string, data any) []byte {
	var b bytes.Buffer
	if err := templates.ExecuteTemplate(&b, name+".tmpl", data); err != nil {
		panic(err) // the template does not fit its data
	}
	return b.Bytes()
}

// file is a file as it should be. It is in a directory that belongs to root.
type file struct {
	path     string
	data     []byte
	mode     fs.FileMode
	uid, gid int
	// byHand: the content is not one of the panel, but that of somebody else with a small change.
	byHand bool
	// replaces is the hash of the work of somebody that this may replace, see mustWrite.
	replaces string
}

// check returns how the file on disk differs from f, or "".
func (a *Agent) check(f file) (string, error) {
	data, err := os.ReadFile(a.at(f.path))
	if errors.Is(err, fs.ErrNotExist) {
		return f.path + " is missing", nil
	}
	if err != nil {
		return "", err
	}
	if !bytes.Equal(data, f.data) {
		return f.path + " was changed", nil
	}
	return a.checkOwner(f.path, f.mode, f.uid, f.gid)
}

// checkOwner returns what is wrong with the owner and mode of path, or "".
func (a *Agent) checkOwner(path string, mode fs.FileMode, uid, gid int) (string, error) {
	info, err := os.Lstat(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return path + " is missing", nil
	}
	if err != nil {
		return "", err
	}
	uid, gid = a.owner(uid, gid)
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("%s: owner unknown", path)
	}
	if info.Mode() != mode || int(st.Uid) != uid || int(st.Gid) != gid {
		return path + " has another owner or mode", nil
	}
	return "", nil
}

// LinkProblem says why there must be no link in the place of a directory of the panel. What the
// directories above it lead to does not matter, as long as only root can change that.
//
// The directory must not be open to the sites under its other name as well, because their sandboxes
// only hide it here, see otherWay.
func LinkProblem(path string) string {
	name := filepath.Base(path)
	return path + " is a link, and the panel needs a directory there. To have it on another disk, mount that disk at " + path + ". If the disk has other things as well, mount a directory of it, and put that into one that only root can enter, or sites could get to each other through it: " +
		"sudo mkdir -m 700 /mnt/disk/panel; sudo mkdir /mnt/disk/panel/" + name + "; and a line in /etc/fstab: /mnt/disk/panel/" + name + " " + path + " none bind 0 0"
}

// otherWay returns another path at which the directories of all sites are, and which a site can
// enter, or "". That is so if a directory of a disk is mounted at webDir and the disk somewhere else
// as well.
func (a *Agent) otherWay() (string, error) {
	mounts, err := a.mounts()
	if err != nil {
		return "", err
	}
	var here mount // the last one that webDir is in
	for _, m := range mounts {
		if within(webDir, m.path) && len(m.path) >= len(here.path) {
			here = m
		}
	}
	on := filepath.Join(here.root, strings.TrimPrefix(webDir, here.path)) // that file system
	for _, m := range mounts {
		if m.device != here.device || !within(on, m.root) {
			continue
		}
		path := filepath.Join(m.path, strings.TrimPrefix(on, m.root))
		// The sandboxes hide these as well.
		if path == webDir || within(path, "/home") || within(path, "/root") || within(path, "/run/user") || !a.openToAll(path) {
			continue
		}
		return path, nil
	}
	return "", nil
}

func within(path, dir string) bool {
	return dir == "/" || path == dir || strings.HasPrefix(path, dir+"/")
}

// openToAll reports whether everybody can go through a directory and those above it.
func (a *Agent) openToAll(path string) bool {
	for ; ; path = filepath.Dir(path) {
		if info, err := os.Stat(a.at(path)); err != nil || info.Mode().Perm()&0o001 == 0 {
			return false
		}
		if path == "/" {
			return true
		}
	}
}

// ensureDir creates a directory with this owner and mode, or gives them to the
// existing one. Nobody but root may be able to change its parent.
func (a *Agent) ensureDir(path string, mode fs.FileMode, uid, gid int) error {
	full := a.at(path)
	err := os.Mkdir(full, 0o700)
	if errors.Is(err, fs.ErrExist) {
		info, statErr := os.Lstat(full)
		if statErr != nil {
			return statErr
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return rpc.Failed(LinkProblem(path), nil)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", path)
		}
		wrong, checkErr := a.checkOwner(path, fs.ModeDir|mode, uid, gid)
		if checkErr != nil || wrong == "" {
			return checkErr
		}
	} else if err != nil {
		return err
	}
	return a.setOwner(path, mode, uid, gid)
}

// setOwner changes a file or directory that nobody but root can replace.
func (a *Agent) setOwner(path string, mode fs.FileMode, uid, gid int) error {
	uid, gid = a.owner(uid, gid)
	if err := os.Lchown(a.at(path), uid, gid); err != nil {
		return err
	}
	return os.Chmod(a.at(path), mode)
}

// writeFile writes a single file outside of any transaction.
func (a *Agent) writeFile(f file) error {
	if err := a.recordFile(f); err != nil {
		return err
	}
	uid, gid := a.owner(f.uid, f.gid)
	err := a.write(a.at(f.path), f.data, f.mode, uid, gid)
	if err := errors.Join(err, a.tellCron(f.path)); err != nil || f.byHand {
		return err
	}
	return a.isThere(f.path)
}

// remove deletes a file. It is not an error if there is none.
func (a *Agent) remove(path string) error {
	if err := a.removeAlone(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !fromTemplate(path) {
		return nil
	}
	// Afterwards, or somebody would seem to have changed a file that is still there.
	if err := os.Remove(a.at(writtenPath(path))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeAlone deletes a file, whose record stays. So it counts as deleted by somebody.
func (a *Agent) removeAlone(path string) error {
	if err := os.Remove(a.at(path)); err != nil {
		return err
	}
	return a.tellCron(path)
}

// systemctl runs systemctl, which must succeed.
func (a *Agent) systemctl(ctx context.Context, args ...string) error {
	_, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: args})
	return withStderr(err)
}

// withStderr adds what a program complained about. It is only for programs that
// know nothing secret.
func withStderr(err error) error {
	if msg := complaint(err); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}

// complaint is the end of what a failed program wrote to stderr.
func complaint(err error) string {
	var exit *sysrun.ExitError
	if !errors.As(err, &exit) {
		return ""
	}
	return tail(exit.Stderr)
}

// counted writes a number of things: "1 site" or "2 sites".
func counted(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// tail returns the end of a message for the user, without control characters.
func tail(msg string) string {
	msg = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, msg))
	if len(msg) > 2000 {
		msg = "..." + msg[len(msg)-2000:]
	}
	return strings.ToValidUTF8(msg, "")
}

// An operation that was interrupted leaves a marker in unfinishedDir. Files that
// look right are then no proof that the services have read them.
const (
	markApply  = "apply"
	markDelete = "delete"
)

func markerPath(name string) string { return filepath.Join(unfinishedDir, name) }

// unfinished returns the kind of the interrupted operation, or "".
func (a *Agent) unfinished(name string) (string, error) {
	data, err := os.ReadFile(a.at(markerPath(name)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

func (a *Agent) mark(name, kind string) error {
	return a.writeFile(file{path: markerPath(name), data: []byte(kind), mode: 0o600})
}
