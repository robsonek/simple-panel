package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// SetupPath is where "simple-panel setup" keeps what it was told. The agent only
// reads there.
const SetupPath = configDir + "/setup.json"

// panelSocketUnit is the unit through which nginx reaches the panel.
const panelSocketUnit = "simple-panel.socket"

// maxExceptions is how many exceptions of the SSH server every page lists.
const maxExceptions = 5

// serverStatus implements api.OpServerStatus.
func (a *Agent) serverStatus(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServerStatus, error) {
	server := a.machine()
	conf, err := sshd.Effective(ctx, a.run)
	var exit *sysrun.ExitError
	if errors.As(err, &exit) && exit.Code > 0 && ctx.Err() == nil { // not ended by a signal, as at the end of the agent
		slog.Error("cannot read the configuration of the SSH server", "error", err)
		server.SSH.Broken = true
		return server, nil
	}
	if err != nil {
		return api.ServerStatus{}, rpc.Failed("cannot read the configuration of the SSH server", err)
	}
	status := api.SSHStatus{Passwords: conf.Passwords(), Root: conf.Root, Port: conf.Ports()[0]}
	// sshd leaves out what only holds for some connections.
	lines, err := sshd.Lines(a.root)
	if err != nil {
		slog.Warn("cannot read the files of the SSH server", "error", err)
		status.Unclear = true
	}
	for _, line := range sshd.Exceptions(lines) {
		if len(status.Exceptions) == maxExceptions {
			status.Exceptions = append(status.Exceptions, "and more")
			break
		}
		status.Exceptions = append(status.Exceptions, line.InBlock())
	}
	if status.Stale, err = sshd.Stale(ctx, a.run, a.at("/")); err != nil {
		slog.Warn("cannot tell whether the SSH server has read its files", "error", err)
	}
	server.SSH = status
	return server, nil
}

// machine is what a ServerStatus has besides SSH. What cannot be read is left out. The web
// process cannot see it itself: its service hides that part of /proc.
func (a *Agent) machine() api.ServerStatus {
	s := api.ServerStatus{CPUs: runtime.NumCPU(), Boot: a.bootID(), Reboot: a.rebootNeeded()}
	if setup, err := a.panelSetup(); err != nil {
		slog.Warn("cannot read the record of the setup", "error", err)
		s.EmailUnknown = true
	} else {
		s.Email = setup.Email
	}
	if kind, err := a.unfinished(emailMarker); err != nil {
		slog.Warn("cannot tell whether Let's Encrypt has the e-mail address", "error", err)
		s.EmailUnknown = true
	} else {
		s.EmailPending = kind != ""
	}
	s.MemoryMB, s.FreeMB = a.memoryMB()
	if data, err := os.ReadFile(a.at("/proc/loadavg")); err == nil {
		if fields := strings.Fields(string(data)); len(fields) > 2 {
			for i := range s.Load {
				s.Load[i], _ = strconv.ParseFloat(fields[i], 64)
			}
		}
	}
	if up, err := a.uptime(); err == nil {
		s.Started = a.now().Add(-time.Duration(up) * tick).Truncate(time.Second).UTC()
	}
	s.Disks = a.disks.look(a.findDisks)
	return s
}

// diskLook keeps a disk that does not answer, such as one in the network, from holding up every
// page: nobody waits longer than diskWait, and while one question is open there is no other.
type diskLook struct {
	mu   sync.Mutex
	last chan struct{} // closed once the last question is answered
}

const diskWait = 300 * time.Millisecond

// look returns nil if the disks do not answer in time.
func (l *diskLook) look(find func() []api.Disk) []api.Disk {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last != nil {
		select {
		case <-l.last:
		default:
			return nil
		}
	}
	answered := make(chan struct{})
	l.last = answered
	var disks []api.Disk
	go func() {
		defer close(answered)
		disks = find()
	}()
	select {
	case <-answered:
		return disks
	case <-time.After(diskWait):
		return nil
	}
}

func (a *Agent) findDisks() (disks []api.Disk) {
	seen := map[uint64]bool{}
	for _, path := range diskPaths {
		disk, device, err := a.disk(a.at(path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			slog.Warn("cannot tell how full a disk is", "path", path, "error", err)
			continue
		}
		if disk.Path = path; !seen[device] {
			seen[device] = true
			disks = append(disks, disk)
		}
	}
	return disks
}

// diskPaths are the directories that can have a disk of their own and that nothing works
// without, the most important ones first.
var diskPaths = []string{"/", "/var", "/var/www", "/var/lib/mysql", "/var/log", "/var/backups", "/boot"}

// diskOf describes the file system of path, and returns the number of its device.
func diskOf(path string) (d api.Disk, device uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return d, 0, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return d, 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return d, 0, fmt.Errorf("%s: device unknown", path)
	}
	size := uint64(st.Bsize)
	d.Total, d.Used = uint64(st.Blocks)*size, (uint64(st.Blocks)-uint64(st.Bfree))*size
	// Like df: what is reserved for root is neither used nor left. A file system without a
	// fixed number of files says 0.
	d.Percent = max(percent(d.Used, d.Used+uint64(st.Bavail)*size), percent(uint64(st.Files)-uint64(st.Ffree), uint64(st.Files)))
	return d, uint64(stat.Dev), nil
}

// percent rounds up, or a disk without any space left could have 99.
func percent(part, whole uint64) int {
	if whole == 0 {
		return 0
	}
	return int((part*100 + whole - 1) / whole)
}

// memoryMB returns the RAM of the server and what is left of it for programs, or 0 if that
// cannot be read.
func (a *Agent) memoryMB() (total, free int) {
	data, err := os.ReadFile(a.at("/proc/meminfo"))
	if err != nil {
		return 0, 0
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kB, _ := strconv.Atoi(fields[1])
		switch fields[0] {
		case "MemTotal:":
			total = kB / 1024
		case "MemAvailable:":
			free = kB / 1024
		}
	}
	return total, free
}

// bootID is another one after each start of the system, or "" if it cannot be read.
func (a *Agent) bootID() string {
	data, err := os.ReadFile(a.at("/proc/sys/kernel/random/boot_id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// rebootFile is what packages create that need a restart of the system.
const rebootFile = "/run/reboot-required"

// rebootNeeded returns nil if nothing waits for a restart.
func (a *Agent) rebootNeeded() *api.RebootNeeded {
	info, err := os.Stat(a.at(rebootFile))
	if err != nil {
		return nil
	}
	needed := &api.RebootNeeded{Since: info.ModTime().UTC().Truncate(time.Second)}
	data, err := os.ReadFile(a.at(rebootFile + ".pkgs"))
	if err != nil {
		return needed
	}
	for name := range strings.FieldsSeq(string(data)) {
		if packageName.MatchString(name) && !slices.Contains(needed.Packages, name) && len(needed.Packages) < 50 {
			needed.Packages = append(needed.Packages, name)
		}
	}
	return needed
}

var packageName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.:-]*$`)

// rebootWait is how long the agent waits to be stopped by the restart that it has asked for.
// Replaced by tests.
var rebootWait = 5 * time.Minute

// rebootServer implements api.OpServerReboot. The one who has asked for it gets the answer from
// the agent that runs after the restart: only that knows that there was one.
func (a *Agent) rebootServer(ctx context.Context, req api.ServerReboot, p rpc.Progress) (struct{}, error) {
	boot := a.bootID()
	switch {
	case req.Boot == "":
		return struct{}{}, rpc.Invalid("it is missing which start of the server is meant")
	case boot == "":
		return struct{}{}, rpc.Failed("the server does not tell when it was started, so it would not be known whether it has restarted. Restart it over SSH: sudo systemctl reboot", nil)
	}
	const asked = "Restarting the server. That takes a minute or two, in which neither the sites nor this page answer"
	if boot != req.Boot {
		p(asked) // as before, see api.GoingOn
		p("The server has restarted since this was confirmed")
		return struct{}{}, nil
	}
	if _, err := exclusively(a, func(ctx context.Context, _ struct{}, p rpc.Progress) (struct{}, error) {
		if err := a.mayReboot(ctx); err != nil {
			return struct{}{}, err
		}
		p(asked)
		if err := a.systemctl(ctx, "reboot"); err != nil && ctx.Err() == nil {
			return struct{}{}, rpc.Failed("the server does not restart: "+complaint(err), err)
		}
		return struct{}{}, nil
	})(ctx, struct{}{}, p); err != nil {
		return struct{}{}, err
	}
	stopping, _ := rpc.Waiting(ctx) // before ctx ends, so that nothing holds up the restart
	select {
	case <-stopping.Done():
		return struct{}{}, &rpc.Error{Code: rpc.CodeGoesOn, Message: "the server restarts"}
	case <-time.After(rebootWait):
		return struct{}{}, rpc.Failed(fmt.Sprintf("the server has not restarted within %s. Something may hold it up; on the server, \"systemctl list-jobs\" says what", rebootWait), nil)
	}
}

// mayReboot refuses a restart that would cut something off, or after which nobody would get in.
// The caller has changeLock, so nothing changes the sites meanwhile.
func (a *Agent) mayReboot(ctx context.Context) error {
	const force = ". If you want to restart it nevertheless, run on the server: sudo systemctl reboot"
	if ticks, err := a.uptime(); err != nil {
		return rpc.Failed("it cannot be told how long the server has been running, so it was not restarted"+force, err)
	} else if up := time.Duration(ticks) * tick; up < api.RebootAfter {
		return rpc.Conflict(fmt.Sprintf("the server was not restarted, because it has only been running for %s. The panel waits until %d minutes after a start, so that there is always time to log in over SSH%s", up.Truncate(time.Second), api.RebootAfter/time.Minute, force))
	}
	if what, err := a.longWork(ctx); err != nil {
		return rpc.Failed("it cannot be told whether something would be cut off, so the server was not restarted"+force, err)
	} else if what != "" {
		return rpc.Conflict("the server was not restarted, because " + what + ". Try again once that has ended" + force)
	}
	// Without its boot loader, its kernel or the initramfs of that, it may not come back.
	if broken, err := a.packages.unfinished(ctx, a.run); err != nil {
		return rpc.Failed("it cannot be told whether packages are only half installed, so the server was not restarted"+force, err)
	} else if len(broken) > 0 {
		return rpc.Conflict("the server was not restarted, because these packages are only half installed, and it may not start without them: " + strings.Join(broken, ", ") + ". Choose \"Finish the installation\" on the page Server first" + force)
	}
	units, err := a.showUnits(ctx, "Id,LoadState,UnitFileState", []string{nginxService, panelSocketUnit})
	if err != nil {
		return rpc.Failed("systemd does not answer, so the server was not restarted"+force, err)
	}
	for _, unit := range []string{nginxService, panelSocketUnit} {
		if !startsAlone(units[unit]) {
			return rpc.Conflict(fmt.Sprintf("the server was not restarted, because %[1]s would not start with it, and then nobody could reach this panel. To change that, run on the server: sudo systemctl enable %[1]s", unit))
		}
	}
	if err := a.testNginxPatiently(ctx); err != nil {
		return rpc.Failed("the server was not restarted, because nginx would not start again, and then nobody could reach the sites or this panel: "+plain(err)+force, err)
	}
	var exit *sysrun.ExitError
	if _, err := sshd.Effective(ctx, a.run); errors.As(err, &exit) {
		return rpc.Failed("the server was not restarted, because the SSH server would not start again: "+complaint(err)+force, err)
	} else if err != nil {
		return rpc.Failed("it cannot be told whether the SSH server would start again, so the server was not restarted"+force, err)
	}
	return nil
}

// panelSetup is what the agent needs of SetupPath. Before the setup it is empty.
type panelSetup struct {
	Domain ident.Domain `json:",omitzero"` // at which the panel answers, or unset
	Email  string       // for Let's Encrypt
	// Finished: the setup has done everything at least once.
	Finished bool
}

func (a *Agent) panelSetup() (panelSetup, error) {
	var setup panelSetup
	data, err := os.ReadFile(a.at(SetupPath))
	if errors.Is(err, fs.ErrNotExist) {
		return setup, nil
	}
	if err != nil {
		return setup, err
	}
	if err := json.Unmarshal(data, &setup); err != nil {
		return panelSetup{}, fmt.Errorf("%s: %w", SetupPath, err)
	}
	return setup, nil
}
