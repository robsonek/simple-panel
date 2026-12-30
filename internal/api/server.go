package api

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/cloudflare"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// OpServerStatus takes an empty object and returns a ServerStatus. Every page asks for
	// it, so it only has what can be had at once.
	OpServerStatus = "server.status"

	// OpServerReboot takes a ServerReboot. It is one of GoingOn: the answer comes after the
	// restart.
	OpServerReboot = "server.reboot"

	// OpServiceList takes an empty object and returns a ServiceList.
	OpServiceList = "service.list"

	// OpServiceRestart takes a ServiceRef. It also starts a service that does not run.
	OpServiceRestart = "service.restart"

	// OpNginxCheck takes an empty object and returns an NginxCheck.
	OpNginxCheck = "nginx.check"

	// OpUpdatesList takes an empty object and returns an UpdatesList.
	OpUpdatesList = "updates.list"

	// OpUpdatesLook takes an empty object. It has apt read the lists of packages now, and installs
	// nothing.
	OpUpdatesLook = "updates.look"

	// OpUpdatesInstall takes an UpdatesInstall. It is one of GoingOn: the packages can restart
	// the agent and the panel.
	OpUpdatesInstall = "updates.install"

	// OpUpdatesMode takes an UpdatesMode.
	OpUpdatesMode = "updates.mode"

	// OpServerSettings takes an empty object and returns a ServerSettings.
	OpServerSettings = "server.settings"

	// OpServerAddresses takes an empty object and returns a ServerAddresses.
	OpServerAddresses = "server.addresses"

	// OpServerVersions takes an empty object and returns a ServerVersions.
	OpServerVersions = "server.versions"

	// OpPanelGate takes a PanelGate.
	OpPanelGate = "panel.gate"

	// OpFileList takes an empty object and returns a FileList.
	OpFileList = "files.list"

	// OpFilesRepair takes a FilesRepair.
	OpFilesRepair = "files.repair"
)

// GoingOn are the operations that go on if the agent or the panel is restarted. The same
// request, sent again, does nothing a second time: it returns the outcome, after all progress
// messages from the start.
var GoingOn = []string{OpServerReboot, OpUpdatesInstall}

// LongRunning are the operations that can take minutes or hours, for a site or a package. The
// agent does them next to all others, see rpc.HandleLong.
var LongRunning = []string{OpSiteDelete, OpBackupRestore, OpSiteRestore, OpUpdatesLook, OpUpdatesInstall, OpPHPInstall, OpPHPRemove, OpPHPExtensionAdd, OpPHPExtensionRemove, OpTLSEmail, OpRedisApply, OpProgramsApply, OpDBRemote}

// FromHereHeader is in the answer of the panel to a request that comes from this server itself, which
// it refuses. So the setup can tell that the panel has answered.
const FromHereHeader = "X-From-This-Server"

// ServerAddresses are those of this server.
type ServerAddresses struct {
	// Own are all from which a program on this server can connect, with 127.0.0.0/8 and ::1.
	Own []netip.Prefix
}

// PanelGate is the user name and password that nginx asks for in front of the panel. That it asks
// for none is said with Off: a request that lacks something must never open the sign-in.
type PanelGate struct {
	Auth *BasicAuth `json:",omitempty"` // without a Hash, the present password stays
	Off  bool       `json:",omitempty"`
	// Except are the addresses that are not asked for it, at most MaxBlockedIPs.
	Except []netip.Prefix `json:",omitempty"`
}

// Check returns what is wrong with it, or nil.
func (g PanelGate) Check() error {
	if g.Off != (g.Auth == nil) {
		return errors.New("say either the password in front of the panel, or that there is none")
	}
	if g.Off && len(g.Except) > 0 {
		return errors.New("there is no password that some addresses are not asked for")
	}
	if g.Auth != nil && g.Auth.Hash == "" {
		if err := CheckSiteUser(g.Auth.User); err != nil {
			return err
		}
	} else if g.Auth != nil {
		if err := g.Auth.check(); err != nil {
			return err
		}
	}
	return CheckGateExcept(g.Except)
}

var loopback4, loopback6 = netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")

// CheckGateExcept checks the addresses that are not asked for the password in front of the panel.
func CheckGateExcept(networks []netip.Prefix) error {
	if len(networks) > MaxBlockedIPs {
		return ident.Rule("at most %d addresses and networks can do without the password", MaxBlockedIPs)
	}
	for _, network := range networks {
		if err := ident.CheckNetwork(network); err != nil && !errors.Is(err, ident.ErrEverybody) {
			return err
		}
	}
	if family := ident.CoveredFamily(networks); family != "" {
		return ident.Rule("nobody with an %s address would be asked for the password. Remove the password instead", family)
	}
	for _, network := range networks {
		if network.Overlaps(loopback4) || network.Overlaps(loopback6) { // from there, only sites could come
			return ident.Rule("%s has addresses of this server itself in it, 127.0.0.1 or ::1. Nobody opens the panel from there", network)
		}
		if slices.ContainsFunc(cloudflare.BuiltIn(), network.Overlaps) {
			return ident.Rule("%s has addresses of Cloudflare in it, so nobody who comes through its proxy would be asked", network)
		}
	}
	return nil
}

// PanelAccess says whether nginx asks for a password before anybody sees the sign-in of the panel.
type PanelAccess struct {
	Gate  bool     // it does
	Users []string // the names that it takes, usually one
	// Except are the addresses that are not asked for it.
	Except []netip.Prefix
	// Unclear: nginx may do something else, because it has not read its files yet or somebody has changed them.
	Unclear bool
}

// ServerStatus describes the server as a whole.
type ServerStatus struct {
	SSH      SSHStatus
	MemoryMB int // RAM of the server, 0 if it is not known

	FreeMB int        // of MemoryMB, what programs can still have
	Load   [3]float64 // within the last 1, 5 and 15 minutes, below 0 if it is not known
	CPUs   int
	Disks  []Disk // those that sites, databases and the system are on
	// UnknownDisks are directories whose disk does not answer as it should. If Disks is empty as
	// well, nothing is known about any.
	UnknownDisks []string

	// Boot changes with every start of the system, which was at Started.
	Boot    string
	Started time.Time
	// Reboot, if not nil, says that packages wait for a restart of the server.
	Reboot *RebootNeeded

	// Unguarded is what all sites should be kept from and are not, or were not when the server started.
	Unguarded []Unguarded

	// NetworkProblem says why the rules for what sites reach in the network are not in place, or "". NetworkUnknown: the
	// agent has only just started and has not looked yet. NetworkClosed: a site is closed, or could be, so the rules matter.
	NetworkProblem                string
	NetworkUnknown, NetworkClosed bool
	// NetworkInPlace: there is a NetworkProblem, but the rules are in place and can be changed. It is about closed sites that do
	// not start nevertheless, which NetworkIdle names, or about something that cannot be found out about closed sites.
	NetworkInPlace bool
	NetworkIdle    string
	// NetworkLoose names the closed sites that could start without the rules, because somebody has changed their files.
	NetworkLoose string
	// NetworkWaited names the closed sites that did not start with the server, because the rules were not there. That was
	// repaired since, unless NetworkProblem says something.
	NetworkWaited string

	// ClosedDatabases are open to other addresses, but nobody gets in, because MariaDB has not started with that. ClosedUnknown: nobody can
	// tell whether there are any.
	ClosedDatabases []SiteDatabase
	ClosedUnknown   bool

	// Panel is the domain of the panel, which no site can have. It is unset if there is none, or if
	// it is not known.
	Panel ident.Domain `json:",omitzero"`

	// Email is the address for Let's Encrypt, "" if there is none. EmailUnknown says that nobody can
	// tell, and EmailPending that the account at Let's Encrypt may still have the previous one.
	Email                      string
	EmailUnknown, EmailPending bool
}

// SiteDatabase is a database of a site.
type SiteDatabase struct {
	Site ident.Domain
	Name ident.DBName
}

// Unguarded is one thing that sites are not kept from.
type Unguarded struct {
	About string // what can be done about it depends on this
	What  string // in words, without a full stop
}

// What an Unguarded can be about.
const (
	UnguardedPorts  = "ports"  // the kernel does not take a guard of the ports
	UnguardedKernel = "kernel" // or another one
	UnguardedPeople = "people" // one of them also counts for people, whom it should let alone
	UnguardedModule = "module" // a module is loaded that a restart of the server would leave out
	UnguardedName   = "name"   // a site listens where systemd talks
	UnguardedStart  = "start"  // the unit that does all this first has not done its work
)

// ServerSettings has what the panel gives advice about: settings of the server that it does not
// change by itself. It says how they are, and the panel whether that is good.
type ServerSettings struct {
	MemoryMB int // RAM of the server, 0 if it is not known
	SwapMB   int // 0 if there is none, below 0 if that is not known
	FreeMB   int // of the disk with /, what programs can still have, below 0 if it is not known

	SwapFile bool // there is a /swapfile, whether it is used or not

	// ClockSynced: the clock is set by the internet. Nobody can tell unless ClockKnown. ClockSoon says
	// that this is not known because the server has only just started.
	ClockSynced, ClockKnown, ClockSoon bool

	Zone string // in which cron jobs run, "" if it is not known

	// Database is nil if nothing is known about it, and DatabaseUnknown then says why, in sentences.
	Database        *DatabaseMemory
	DatabaseUnknown string

	// Access is what stands in front of the sign-in of the panel, nil if it is not known.
	Access *PanelAccess

	// Redis: a site has an instance of it, or that is not known. Overcommit then is vm.overcommit_memory
	// of the kernel, or below 0 if one of the two is not known.
	Redis      bool
	Overcommit int

	// People are accounts that are no sites and have a number of the range for sites.
	People []Person
	// PeopleDoubt is why it is not certain that nothing which keeps sites from something keeps any of them from it, or "" if that
	// was seen. It begins small and has no full stop.
	PeopleDoubt string
	// Shared are accounts with the number of a site, which count as that site.
	Shared []SharedNumber
	// NumbersOfSites: useradd can give such a number to a new account.
	NumbersOfSites bool
	// PeopleUnknown: one of these could not be found out.
	PeopleUnknown bool
}

// Person is an account of the server that is no site.
type Person struct {
	Name string
	UID  int
}

// SharedNumber is an account with the number of a site.
type SharedNumber struct {
	Person
	Site ident.Domain
}

// DatabaseMemory is what MariaDB keeps in the memory, and what of.
type DatabaseMemory struct {
	PoolMB int // size of the buffer pool of InnoDB
	DataMB int // all tables of InnoDB with their indexes
}

// ServerVersions has the versions of what the sites run on, by its name: "debian", "kernel", which is the one that
// runs, "nginx", "mariadb", "redis", and "php8.4" and the like. What is not installed is missing.
type ServerVersions struct{ Versions map[string]string }

// NginxCheck says whether nginx could start again with its present files. The one that runs goes on
// with what it has read before, so nobody notices a mistake until the next start.
type NginxCheck struct {
	// Problem is what nginx says about a mistake, with the file and the line, or "".
	Problem string
	// Unknown is why that is not known, a sentence, or "".
	Unknown string
}

// Disk is a file system.
type Disk struct {
	Path        string // of the first directory that is on it, for example "/"
	Used, Total uint64 // in bytes. Used and what is left for programs can be less than Total
	Percent     int    // that is used, of space or of files, whichever is more

	Free             uint64 // in bytes, for programs
	Files, FreeFiles uint64 // that there are, and that can still be made. Both are 0 if the disk has no fixed number of them
}

// FullDisk is the Percent from which on the panel warns.
const FullDisk = 90

// RebootNeeded says which packages use what is new only after a restart, such as the kernel.
type RebootNeeded struct {
	Since    time.Time
	Packages []string // can be empty
}

// ServerReboot asks for a restart. Boot is that of the ServerStatus that somebody has seen: if
// the server has restarted since, there is nothing left to do.
type ServerReboot struct{ Boot string }

// Values of ServiceRef.Name. There are no others: the panel must not be able to stop what
// lets people in, such as SSH, or the firewall.
const (
	ServiceNginx    = "nginx"
	ServiceMariaDB  = "mariadb"
	ServiceFail2ban = "fail2ban"
	ServiceCron     = "cron"
	ServicePHP      = "php" // of the site that ServiceRef names
)

// ServiceRef names a service that the panel can restart.
type ServiceRef struct {
	Name string
	Site *ident.Domain // for ServicePHP only
}

// Check returns what is wrong with r.
func (r ServiceRef) Check() error {
	switch r.Name {
	case ServiceNginx, ServiceMariaDB, ServiceFail2ban, ServiceCron:
		if r.Site != nil {
			return fmt.Errorf("the service %s belongs to no site", r.Name)
		}
		return nil
	case ServicePHP:
		if r.Site == nil {
			return errors.New("it is missing whose PHP is meant")
		}
		return nil
	}
	return fmt.Errorf("the panel cannot restart a service %q", r.Name)
}

// Values of ServiceState.State.
const (
	ServiceRuns     = "running"
	ServiceStarting = "starting"
	ServiceStopped  = "stopped" // although it should run
	ServiceFailed   = "failed"
	ServiceOff      = "off" // somebody has disabled it
	ServiceMissing  = "missing"
)

// ServiceState is a service as systemd sees it.
type ServiceState struct {
	ServiceRef
	State string
	Since time.Time // when it came into this state, zero if that is not known
	// Disabled: it runs, but does not start again with the server.
	Disabled bool
	// OldSince is when a restart after an upgrade was refused, because of OldReason: it still runs the
	// program from before. Zero if that is not so. The agent tries it again by itself.
	OldSince  time.Time
	OldReason string
	// Instead is the package that somebody has installed in place of a missing one, or "". Only
	// cron can be replaced: others of Debian read the same files.
	Instead string
}

// ServiceList has the services of the server and those of enabled PHP sites.
type ServiceList struct {
	Services []ServiceState
	// OldUnknown: nobody can tell which of them have an OldSince.
	OldUnknown bool `json:",omitempty"`
}

// Names of sources of updates, in Update.Source. All other values are the host of a repository
// that the panel does not know, or "" in SourceProblem if apt does not tell.
const (
	SourceSecurity = "security" // security updates of Debian
	SourceDebian   = "debian"   // everything else from Debian
	SourceSury     = "sury"
	SourceNginx    = "nginx"
	SourceMariaDB  = "mariadb"
	SourceRedis    = "redis" // once a site has wanted an instance
	SourcePanel    = "panel"
	SourceOther    = "other"
)

// ManualSources are those for which UpdatesMode can turn automatic updates off. Those of
// Debian are not among them.
var ManualSources = []string{SourceSury, SourceNginx, SourceMariaDB, SourceRedis, SourcePanel}

// FileList is about the files of the panel that no single site has, such as the main
// configuration of nginx.
type FileList struct {
	// Changed are those that somebody has changed or deleted. They stay like that, also after an
	// upgrade.
	Changed []ChangedFile
	// Problems say why files of an earlier version are still in use, those of sites included.
	// The agent tries again by itself.
	Problems []string
	// Notes are other things about these files that somebody should know, sentences without a full
	// stop at the end.
	Notes []string
	// Looking is true as long as the agent has not looked at all of them since it has started.
	Looking bool
	// Unclear: there can be more Problems or Notes, but nobody can tell.
	Unclear bool `json:",omitempty"`
}

// ChangedFile is a file of the panel as somebody has left it.
type ChangedFile struct {
	Path string
	Hash string // of its content, "" if it is gone
}

// FilesRepair has files of FileList.Changed written again. What somebody has changed in them is
// lost, and that is what somebody has seen: one with another content by now stays.
type FilesRepair struct{ Files []ChangedFile }

// Update is a package with a newer version.
type Update struct {
	Name     string
	From, To string // From is empty for a package that others newly need
	Source   string
}

// UpdatesList is what is known about updates.
type UpdatesList struct {
	Pending []Update
	Unknown string // why Pending is not known, or ""
	Looking bool   // it is only not known yet
	// Kept are packages with an update that is not installed, because somebody holds the
	// package or because others would have to be removed for it.
	Kept []string
	// Held are those of them that somebody holds on purpose.
	Held []string
	// KeptSince is since when one of the others has been waiting, if that is longer than
	// OverdueAfter.
	KeptSince time.Time
	// Unfinished are packages that dpkg has only partly, and Unmet says that the versions of
	// installed packages do not go together. Both come from an installation that was cut off, and
	// as long as there is an Unmet, Pending is not known and nothing else can be installed.
	// OpUpdatesInstall finishes it, for which it needs Repair.
	Unfinished []string
	Unmet      bool
	Repair     []Update
	// RepairProblem is why it is not known what the repair needs, or "".
	RepairProblem string
	// Busy: packages are being installed or removed right now, so the rest is about to change.
	Busy bool
	// Script is what these packages run right now, or nil if that is not known.
	Script *PackageScript

	Refreshed time.Time // when all package lists were last read, zero if never
	Tried     time.Time // when that was last tried
	Soon      bool      // that was never tried, but is about to be for the first time
	Problems  []SourceProblem

	Sources []UpdateSource
	// Security: those of Debian are installed by themselves.
	Security bool
	// Off says what keeps everything from being installed by itself.
	Off []string
	// Days are those to which the owner has limited that, and Only patterns of the only packages
	// that he has it done for, in files of his own.
	Days, Only []string
	// Overdue are security updates of Debian that should have been installed by themselves long
	// ago, see OverdueAfter, also by what the owner has set. OverdueSince is when the first one
	// came.
	Overdue      []string
	OverdueSince time.Time
	// Left are patterns of packages that the owner has left out in files of his own.
	Left []string

	Last *UpdatesRun // the last installation from the panel
}

// OverdueAfter is how long a security update of Debian can be pending without anything being wrong,
// and OverdueAfterDays the same if the owner has them installed only on some days of the week.
const (
	OverdueAfter     = 3 * 24 * time.Hour
	OverdueAfterDays = 8 * 24 * time.Hour
)

// PackageScript is a script of a package, or dpkg itself. As long as it does not end, nobody can
// install anything.
type PackageScript struct {
	Package string // "" if that is not known
	Command string
	Waits   string // the command that it waits for, or ""
	PID     string // "" if this is dpkg itself, which nobody should end
	Since   time.Time
}

// SourceProblem says why the package list of a source could not be read or verified, or why its
// key could not be renewed.
type SourceProblem struct{ Source, Message string }

// UpdateSource is a repository of ManualSources that the server has.
type UpdateSource struct {
	Name string
	Host string
	Auto bool // what the panel was told
	// Really is what unattended-upgrades does. The owner may have changed that in files of
	// his own. Pattern is then the one that lets it install from the repository, if there is
	// one.
	Really  bool
	Pattern string
	// Altered is a file of the repository that is gone or was changed, or "". The panel does
	// not renew its key then. If that file does not say where the repository is, Host is
	// empty and nothing else is known.
	Altered string
	// KeyEnds is when its key ends, or zero if that is not soon or a newer one will come.
	// KeyProblem is why there is none.
	KeyEnds    time.Time
	KeyProblem string
}

// UpdatesRun is an installation of updates.
type UpdatesRun struct {
	Sources []string
	Began   time.Time
	Ended   time.Time // zero if it goes on or was cut off
	Running bool
	Error   string
	Updates []Update // that it was about
}

// UpdatesInstall asks for the installation of those updates that somebody has seen. Without
// Sources it only finishes what was cut off, see UpdatesList.Unfinished.
type UpdatesInstall struct {
	// ID tells one installation from another, see GoingOn.
	ID string
	// Sources are those whose updates are installed.
	Sources []string
	// Listed are all updates that were on the page, or without Sources the UpdatesList.Repair.
	// Whatever else is pending or needed since then is not installed.
	Listed []Update
}

// Check returns what is wrong with r.
func (r UpdatesInstall) Check() error {
	if len(r.ID) < 16 || len(r.ID) > 64 {
		return errors.New("the installation needs an ID")
	}
	for _, c := range r.ID {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return errors.New("the ID of the installation has other characters than letters and digits")
		}
	}
	if len(r.Sources) > 0 && len(r.Listed) == 0 {
		return errors.New("it is missing what is to be updated")
	}
	for i, source := range r.Sources {
		if !slices.Contains(ManualSources, source) && !slices.Contains([]string{SourceSecurity, SourceDebian, SourceOther}, source) {
			return fmt.Errorf("there are no updates from %q", source)
		}
		if slices.Contains(r.Sources[:i], source) {
			return fmt.Errorf("%s is there twice", source)
		}
	}
	return nil
}

// UpdatesMode says whether updates of a source are installed by themselves.
type UpdatesMode struct {
	Source string // one of ManualSources
	Auto   bool
}

// Check returns what is wrong with m.
func (m UpdatesMode) Check() error {
	if !slices.Contains(ManualSources, m.Source) {
		return fmt.Errorf("automatic updates of %q cannot be turned off", m.Source)
	}
	return nil
}

// SSHStatus says where the SSH server is, how it goes, and whether anybody can log in without a key. That is possible until
// "simple-panel ssh confirm" has turned it off.
type SSHStatus struct {
	Passwords bool // whoever knows the password of a user
	Port      int  // the lowest one, if there are several

	// Exceptions are settings that allow passwords or root for some connections, although
	// Passwords only tells what holds for all others. Nobody can say for whom
	// they count: that can depend on the address of the client.
	Exceptions []string
	// Unclear means that the agent cannot tell whether there are Exceptions, or whether the server
	// is Stale.
	Unclear bool
	// Down means that no SSH server runs.
	Down bool
	// Broken means that the server cannot read its configuration, so nothing else is known but ShutOut.
	Broken bool
	// ShutOut are the sites with SSH keys that nobody gets into, because it is not certain that the SSH server keeps their
	// sessions apart. The answer to OpSSHKeysStatus says why and what to do. ShutOutUnknown: nobody can tell.
	ShutOut        []ident.Domain `json:",omitempty"`
	ShutOutUnknown bool           `json:",omitempty"`
	// Stale means that all of this is what the files say, and that they were changed after
	// the running server has read them.
	Stale bool
	// OtherPort: the files have other ports than those at which the running server listens, or nobody can tell. If it reads
	// them, the firewall may let nobody in any more, so the setup has to look at that first.
	OtherPort bool `json:",omitempty"`
}
