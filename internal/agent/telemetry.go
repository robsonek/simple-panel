package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// PHP-FPM of packages.sury.org reports the name and the version of its package at every start,
// reload and test, for each site by itself: in one small, encrypted DNS query, sent straight to the
// address of telemetryHost. The answer can bring a warning about a security hole, which PHP writes
// to the system log. There is no setting for it, so nobody is asked. Until root allows it, a line in
// hostsPath leads that name to this server, where nobody answers. PHP starts as well without an
// answer. Nothing else is blocked.

const (
	hostsPath     = "/etc/hosts"
	telemetryHost = "telemetry.sury.org"
	telemetryLine = "0.0.0.0 " + telemetryHost + " # simple-panel: PHP does not report its version, see: sudo simple-panel telemetry"

	// telemetryPattern finds telemetryLine again, also if it was moved or another version has written
	// it. The purge in packaging/postrm has the same.
	telemetryPattern = `^[[:space:]]*0\.0\.0\.0[[:space:]]+telemetry\.sury\.org[[:space:]]*#[[:space:]]*simple-panel:`

	// telemetryAllowed is there if root has allowed the reports. Like everything in configDir it is in
	// the backup of the panel, stays when the package is purged, and is not brought to another server:
	// that begins with the line, until somebody allows the reports there.
	telemetryAllowed = configDir + "/telemetry-allowed"

	// hostsLock is held while hostsPath changes, for no longer than that takes. No other lock is taken
	// with it.
	hostsLock     = "/run/simple-panel-hosts.lock"
	hostsLockWait = 10 * time.Second

	telemetryLater = "Nothing was restarted: the PHP of each site takes this up at its next start or reload."
)

var telemetryOurs = regexp.MustCompile("(?i)" + telemetryPattern)

// telemetry is what becomes of the reports.
type telemetry struct {
	allowed bool   // by root
	ours    bool   // the line of the panel is in hostsPath
	theirs  string // the line of somebody else for the name, or ""
	changed bool   // just now
}

// telemetryLines looks for the lines that say where the name leads to.
func telemetryLines(hosts []byte) (ours bool, theirs string) {
	for line := range bytes.Lines(hosts) {
		if telemetryOurs.Match(line) {
			ours = true
			continue
		}
		entry, _, _ := bytes.Cut(line, []byte("#"))
		fields := strings.Fields(string(entry))
		for i, name := range fields {
			if i > 0 && theirs == "" && strings.EqualFold(name, telemetryHost) {
				theirs = tail(string(line))
			}
		}
	}
	return ours, theirs
}

// withTelemetryLine puts the line at the beginning. So everything else stays as it is, byte for byte,
// also if there is no line break at the end, and what somebody appends later is a line of its own.
func withTelemetryLine(hosts []byte) []byte { return append([]byte(telemetryLine+"\n"), hosts...) }

func withoutTelemetryLine(hosts []byte) []byte {
	left := make([]byte, 0, len(hosts))
	for line := range bytes.Lines(hosts) {
		if !telemetryOurs.Match(line) {
			left = append(left, line...)
		}
	}
	return left
}

// lookAtTelemetry changes nothing.
func (a *Agent) lookAtTelemetry() (t telemetry, hosts []byte, err error) {
	if t.allowed, err = a.exists(telemetryAllowed); err != nil {
		return t, nil, err
	}
	info, err := os.Stat(a.at(hostsPath)) // it can be a link
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil, nil
	}
	if err != nil {
		return t, nil, err
	}
	if !info.Mode().IsRegular() {
		return t, nil, errors.New(hostsPath + " is not a file")
	}
	hosts, err = os.ReadFile(a.at(hostsPath))
	t.ours, t.theirs = telemetryLines(hosts)
	return t, hosts, err
}

// changeTelemetry brings hostsPath to what root wants, after record has written that down.
func (a *Agent) changeTelemetry(ctx context.Context, record func() error) (telemetry, error) {
	release, err := a.acquireWithin(ctx, hostsLock, hostsLockWait)
	if err != nil {
		return telemetry{}, fmt.Errorf("wait for somebody else who changes %s: %w", hostsPath, err)
	}
	defer release()
	if err := record(); err != nil {
		return telemetry{}, err
	}
	t, hosts, err := a.lookAtTelemetry()
	if err != nil {
		return t, err
	}
	switch {
	case t.allowed && t.ours:
		hosts = withoutTelemetryLine(hosts)
	case !t.allowed && !t.ours && t.theirs == "":
		hosts = withTelemetryLine(hosts)
	default:
		return t, nil
	}
	if err := a.writeHosts(hosts); err != nil {
		return t, hostsProblem(err)
	}
	t.ours, t.changed = !t.allowed, true
	return t, nil
}

// writeHosts replaces hostsPath in one step. Where that is not possible, it leaves it alone.
func (a *Agent) writeHosts(hosts []byte) error {
	info, err := os.Lstat(a.at(hostsPath))
	if errors.Is(err, fs.ErrNotExist) {
		uid, gid := a.owner(0, 0)
		return sysrun.WriteFile(a.at(hostsPath), hosts, 0o644, uid, gid)
	}
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return errors.New(hostsPath + " is a link")
	case !info.Mode().IsRegular() || !ok:
		return errors.New(hostsPath + " is not a file")
	case st.Nlink > 1:
		return errors.New(hostsPath + " has another name as well, as a hard link")
	}
	return sysrun.WriteFile(a.at(hostsPath), hosts, info.Mode(), int(st.Uid), int(st.Gid))
}

// hostsProblem says why hostsPath could not be written, each time in the same words: the error has the
// name of a temporary file.
func hostsProblem(err error) error {
	errno, ok := errors.AsType[syscall.Errno](err)
	switch {
	case !ok:
		return err
	case errno == syscall.EBUSY:
		return errors.New(hostsPath + " is a mount")
	case errno == syscall.EPERM, errno == syscall.EROFS, errno == syscall.EACCES:
		return fmt.Errorf("%s cannot be changed, maybe because of its attributes (lsattr %s): %w", hostsPath, hostsPath, errno)
	}
	return fmt.Errorf("%s could not be written: %w", hostsPath, errno)
}

// FollowTelemetry has PHP report nothing, or lets it if root has allowed that. It is for the agent,
// which nothing here can stop. Before the setup has finished, that does it.
func (a *Agent) FollowTelemetry(ctx context.Context) {
	setup, err := a.panelSetup()
	if err == nil && !setup.Finished {
		return
	}
	var t telemetry
	if err == nil {
		t, err = a.changeTelemetry(ctx, func() error { return nil })
	}
	switch {
	case ctx.Err() != nil:
	case err != nil:
		if err.Error() != a.saidTelemetry {
			slog.Warn(t.unchanged(), "error", err)
		}
		a.saidTelemetry = err.Error()
		return
	case t.changed && t.ours:
		slog.Info("PHP does not report its version any more, because of a line in "+hostsPath, "to allow it", "sudo simple-panel telemetry allow")
	}
	a.saidTelemetry = ""
}

// KeepTelemetry goes on with that until ctx ends. Some clouds write hostsPath anew at every start of
// the server, maybe after the agent has looked, so it looks again soon, and then as often as at its
// other files.
func (a *Agent) KeepTelemetry(ctx context.Context) {
	for pause := renewAgain; ; pause = renewSlowly {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		a.FollowTelemetry(ctx)
	}
}

// SetUpTelemetry is FollowTelemetry for the setup, which calls it before the first package of PHP is
// there. first: the setup has not finished yet, so whoever runs it has to hear about it.
func SetUpTelemetry(ctx context.Context, root string, owner func(uid, gid int) (int, int), first bool, p rpc.Progress) {
	a := New(nil)
	a.root, a.owner = root, owner
	t, err := a.changeTelemetry(ctx, func() error { return nil })
	switch {
	case err != nil:
		p("Warning: " + t.unchanged() + ": " + err.Error())
	case t.ours && (t.changed || first):
		p("PHP does not report its version to the author of its packages, because of a line for " + telemetryHost + " in " + hostsPath + "; to allow it, run: sudo simple-panel telemetry allow")
	case t.theirs != "" && !t.allowed && first:
		p("The line of somebody else for " + telemetryHost + " in " + hostsPath + " stays as it is, and decides whether PHP reports its version")
	}
}

// AllowTelemetry lets PHP report its version, for good.
func (a *Agent) AllowTelemetry(ctx context.Context, p rpc.Progress) error {
	t, err := a.changeTelemetry(ctx, func() error {
		if err := os.MkdirAll(a.at(configDir), 0o711); err != nil {
			return err
		}
		return a.writeFile(file{path: telemetryAllowed, data: []byte("PHP may report its version. To end that, run: sudo simple-panel telemetry block\n"), mode: 0o644})
	})
	if err != nil {
		return fmt.Errorf("%w. If a line for %s is in that file, remove it yourself", err, telemetryHost)
	}
	p(t.String())
	p(telemetryLater)
	return nil
}

// BlockTelemetry ends that.
func (a *Agent) BlockTelemetry(ctx context.Context, p rpc.Progress) error {
	t, err := a.changeTelemetry(ctx, func() error { return a.remove(telemetryAllowed) })
	if err != nil {
		return fmt.Errorf("%w. So PHP can still report its version. To prevent it, add this line yourself: %s", err, telemetryLine)
	}
	p(t.String())
	p(telemetryLater)
	return nil
}

// ShowTelemetry says how it is.
func (a *Agent) ShowTelemetry(_ context.Context, p rpc.Progress) error {
	t, _, err := a.lookAtTelemetry()
	if err != nil {
		return err
	}
	p(t.String())
	switch {
	case t.theirs != "" && !t.ours:
	case t.allowed && t.ours:
		p("To remove it, run: sudo simple-panel telemetry allow")
	case t.allowed:
		p("To end that, run: sudo simple-panel telemetry block")
	case t.ours:
		p("To allow them, run: sudo simple-panel telemetry allow")
	default:
		p("To put it back now, run: sudo simple-panel telemetry block")
	}
	return nil
}

// unchanged says what it means that hostsPath could not be changed.
func (t telemetry) unchanged() string {
	if t.allowed {
		return "PHP does not report its version, although that is allowed, because the line that prevents it could not be removed"
	}
	return "PHP can report its version to " + telemetryHost + ", because the line that prevents it could not be added"
}

func (t telemetry) String() string {
	switch {
	case t.theirs != "" && !t.ours:
		return "A line of somebody else in " + hostsPath + " decides whether PHP reports its version, and the panel leaves it as it is: " + t.theirs
	case t.allowed && t.ours:
		return "The reports of PHP about its version are allowed, but the line that keeps them on this server is still in " + hostsPath + "."
	case t.allowed:
		return "The reports of PHP about its version are allowed: at every start, it sends an encrypted one to " + telemetryHost + ", which can answer with a warning about a security hole."
	case t.ours:
		return "The reports of PHP about its version stay on this server, because of a line for " + telemetryHost + " in " + hostsPath + "."
	}
	return "The reports of PHP about its version can leave this server: the line that keeps them here is not in " + hostsPath + ". The setup adds it, and on a server that is set up the panel puts it back by itself."
}
