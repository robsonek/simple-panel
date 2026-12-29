package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// deleteSite implements api.OpSiteDelete.
func (a *Agent) deleteSite(ctx context.Context, ref api.SiteRef, p rpc.Progress) (struct{}, error) {
	return struct{}{}, a.DeleteSite(ctx, ref.Domain, DeleteOptions{}, p)
}

// DeleteOptions are for the command of root only.
type DeleteOptions struct {
	// WithoutBackup leaves out the last backup.
	WithoutBackup bool
	// DropPreviousTables: a restore was cut off and could not be undone, and the tables
	// that the site had before may go nevertheless.
	DropPreviousTables bool
}

// DeleteSite deletes a site after a last backup of it.
//
// The backup comes before anything else, while the site still works. So if it fails,
// nothing has happened to the site, and it can go on as before. The price is that what
// the site writes from then on until it is stopped is not in the backup.
//
// Until the backup begins, or the deletion itself if there is none, nothing happens for a
// client that has given up, see rpc.Waiting. From then on it makes no difference.
func (a *Agent) DeleteSite(ctx context.Context, domain ident.Domain, o DeleteOptions, p rpc.Progress) error {
	if len(domain.String()) > api.MaxSiteDomain {
		return nil // there cannot be such a site
	}
	ctx = telling(ctx, p)
	known, err := a.deletable(domain)
	if err != nil {
		return err
	}
	if !known {
		p("There is no site " + domain.String() + " of the panel on this server")
	}
	waiting, begin := rpc.Waiting(ctx)
	// lock takes a lock for the site or the server, as long as somebody waits for it.
	lock := func(take func(context.Context) (func(), error)) (func(), error) { return lockFor(waiting, begin, take) }
	lockSite := func(ctx context.Context) (func(), error) { return a.lockSite(ctx, domain, p) }
	if known && !o.WithoutBackup {
		release, err := lock(lockSite)
		if err != nil {
			return err
		}
		// Otherwise the backup would have a mixture of two states.
		err = a.finishRestore(ctx, domain)
		release() // the backup takes it itself
		if err != nil {
			return rpc.Failed(fmt.Sprintf("a restore of the site was cut off and cannot be undone yet, so there can be no last backup: %s. Root can delete the site without one: sudo simple-panel site delete %s --without-backup", plain(err), domain), err)
		}
		needed, err := a.needsLastBackup(domain)
		if err != nil {
			return err
		}
		if needed {
			if gone := begin(); gone != nil {
				return gone
			}
			waiting, begin = ctx, ctx.Err
			defer a.beginDeletion(domain)()
			p("Making a last backup of the site")
			if err := a.lastBackup(ctx, domain, p); err != nil {
				return err
			}
		}
	}
	releaseSite, err := lock(lockSite)
	if err != nil {
		return err
	}
	defer releaseSite()
	if err := a.finishRestore(ctx, domain); err != nil {
		if !o.WithoutBackup {
			return rpc.Failed("a restore of the site was cut off and could not be undone", err)
		}
		slog.Warn("a site is deleted in the middle of a restore", "site", domain.String(), "error", err)
		if err := a.checkPreviousTables(ctx, domain, o); err != nil {
			return err
		}
	}
	if known {
		if err := a.quietPrograms(ctx, domain, p); err != nil {
			slog.Warn("the programs of a site get no time to finish", "site", domain.String(), "error", err)
		}
	}
	begun := false
	defer func() {
		if known && !begun {
			if err := a.wakePrograms(context.WithoutCancel(ctx), domain); err != nil {
				slog.Error("the programs of a site that was not deleted do not start again", "site", domain.String(), "error", err)
			}
		}
	}()
	release, err := lock(func(ctx context.Context) (func(), error) {
		release, err := a.acquireSaying(ctx, changeLock, operationWait, p)
		if err != nil {
			err = rpc.Failed("another command is changing this server, try again in a moment", err)
		}
		return release, err
	})
	if err != nil {
		return err
	}
	defer release()
	// It can have come while this waited, for example from a backup. Then nobody has confirmed that
	// it goes, and there is no last backup of it.
	if now, err := a.deletable(domain); err != nil {
		return err
	} else if now && !known {
		return rpc.Conflict(fmt.Sprintf("%s has come to this server in the meantime, so nothing was deleted. Look at it first, and delete it again if it can go", domain))
	}
	if known {
		if err := a.beforeRemoval(domain); err != nil { // removeSite asks this as well, but then the programs do not start again
			return err
		}
	}
	begun = true
	if err := a.removeSite(ctx, domain, p); err != nil {
		return err
	}
	a.forgetRestore(domain)
	// What a restore that could not be undone had next to the site.
	j, err := a.loadJournal(domain)
	if err != nil || j == nil {
		return err
	}
	j.Phase = phaseDone
	if err := a.beforeRemoval(domain); err != nil {
		return err
	}
	return errors.Join(a.saveJournal(j), a.removeLeftovers(ctx, j))
}

// checkPreviousTables refuses to delete the tables that a site had before a restore, which
// nobody would expect in another database.
func (a *Agent) checkPreviousTables(ctx context.Context, domain ident.Domain, o DeleteOptions) error {
	j, err := a.loadJournal(domain)
	if err != nil || j == nil || o.DropPreviousTables {
		return err
	}
	parked, err := a.parkedTables(ctx, j)
	if err != nil {
		return rpc.Failed("a restore of the site was cut off, and MariaDB does not tell whether tables of the site are still in another database. Start MariaDB first. To delete the site nevertheless, add --drop-previous-tables", err)
	}
	if len(parked) == 0 {
		return nil
	}
	var copies []string
	for _, name := range parked {
		copies = append(copies, fmt.Sprintf("sudo mariadb-dump %s > %s.sql", name, name))
	}
	return rpc.Conflict(fmt.Sprintf("a restore of the site was cut off and could not be undone. The tables that the site had before are still in %s, and nowhere else. This deletion would delete them. To keep a copy, run first: %s. Then add --drop-previous-tables", strings.Join(parked, ", "), strings.Join(copies, "; ")))
}

// needsLastBackup reports whether there is something to back up before a site is
// deleted. Of a site that was not completely created there may be nothing. An interrupted
// deletion had its backup, and now half of the site may be gone. But as long as its
// virtual host is there, which goes first, the site has worked since then.
func (a *Agent) needsLastBackup(domain ident.Domain) (bool, error) {
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return false, err
	}
	if kind == markDelete {
		return a.exists(vhostPath(domain))
	}
	if ok, err := a.exists(specPath(domain)); ok || err != nil {
		return ok, err
	}
	dbs, err := a.loadDatabases()
	return len(dbs.of(domain)) > 0, err
}

// deletable reports whether the panel has created a site, and refuses if it cannot be
// deleted.
func (a *Agent) deletable(domain ident.Domain) (bool, error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return false, err
	}
	acct, ok := accts.Users[ident.DeriveSiteUser(domain).String()]
	if !ok || acct.Domain != domain {
		return false, nil
	}
	if err := a.refuseOthers(ident.DeriveSiteUser(domain).String(), acct.UID); err != nil {
		return true, err
	}
	mounts, err := a.mountsIn(siteHome(domain))
	if err == nil && len(mounts) > 0 {
		err = rpc.Conflict(fmt.Sprintf("%s is a mount point, unmount it first", mounts[0]))
	}
	return true, err
}

// stoppedAfter is where a process can end, after each step of removeSite. Replaced by tests.
var stoppedAfter = func(int) error { return nil }

// removeSite deletes everything of a site. Every step can be repeated, and the record of
// the account, by which the panel knows that the site is its own, goes last. An
// interrupted deletion therefore continues when it is requested again. The caller has
// changeLock.
func (a *Agent) removeSite(ctx context.Context, domain ident.Domain, p rpc.Progress) error {
	defer a.begin(domain)()
	defer a.networkChanged()
	known, err := a.deletable(domain)
	if err != nil {
		return err
	}
	if !known {
		// Whatever has these names is not from the panel, except for the markers of
		// a deletion that was interrupted at its very end. If the record of all sites is lost, they can be all that still
		// says a number or that there was a site, so they stay until that is written down.
		for _, name := range []string{endedMarker(domain), domain.String()} {
			if there, err := a.exists(markerPath(name)); err != nil {
				return err
			} else if there {
				if err := a.beforeRemoval(domain); err != nil {
					return err
				}
				break
			}
		}
		if err := a.remove(markerPath(endedMarker(domain))); err != nil {
			return err
		}
		return a.remove(markerPath(domain.String()))
	}
	if err := a.beforeRemoval(domain); err != nil {
		return err
	}
	user := ident.DeriveSiteUser(domain).String()
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	acct := accts.Users[user]
	home := siteHome(domain)

	if err := a.mark(domain.String(), markDelete); err != nil {
		return err
	}
	removeAll := func(path string) func() error {
		return func() error { return os.RemoveAll(a.at(path)) }
	}
	for i, step := range []struct {
		progress string
		do       func() error
	}{
		{"Removing the site from nginx", func() error { return a.removeVhost(ctx, domain) }},
		{"Stopping PHP", func() error { return a.removeFPM(ctx, user) }},
		{"", func() error { return a.removeStatus(ctx, user) }},
		{"", func() error { return a.removeSitePrograms(ctx, domain) }}, // before what they need
		{"", func() error { return a.removeRedis(ctx, user, ident.RedisNames()) }},
		{"Removing the cron jobs", func() error { return a.removeCron(ctx, domain) }},
		{"Ending the SSH access of the site", func() error { return a.removeSSH(ctx, user, acct.UID) }},
		{"Ending the processes of the site", func() error {
			if gone, err := a.gone(user, acct.UID); err == nil && gone {
				p("Its number belongs to somebody else by now, so nothing is ended by it. An earlier attempt has done that")
			}
			return a.killAll(ctx, user, acct.UID)
		}},
		{"", func() error { return a.mark(endedMarker(domain), strconv.Itoa(acct.UID)) }},
		{"Deleting the databases of the site", func() error { return a.dropSiteDatabases(ctx, domain) }},
		{"Deleting the files of the site", func() error { return a.removeTree(ctx, home) }},
		{"Deleting the system user", func() error { return a.removeAccount(ctx, user) }},
		{"", func() error { return a.removeNetworkDropIns(user, acct.UID) }}, // systemd hears of it in the next step
		{"", func() error { return a.removeSSHLimits(ctx, acct.UID) }},
		// These belong to root, so the site could not put anything into them.
		{"Deleting logs and certificates", removeAll(siteLogs(domain))},
		{"", removeAll(filepath.Dir(certificatePath(domain)))},
		{"", func() error { return a.remove(passwordPath(domain)) }},
		{"", func() error { return a.remove(markerPath(tlsMarker(domain))) }},
		{"", func() error { return a.remove(markerPath(renewMarker(domain))) }},
		{"", func() error {
			if err := a.forgetCertificate(ctx, domain); err != nil {
				slog.Warn("cannot delete a certificate of certbot yet", "site", domain.String(), "error", err)
				p("certbot still has the certificate of the site. The panel deletes it later by itself.")
			}
			return nil
		}},
		{"", func() error { return a.remove(repairPath(domain)) }},
		{"", func() error { return a.remove(usagePath(domain)) }},
		{"", func() error { return a.remove(specPath(domain)) }},
		{"", func() error {
			delete(accts.Users, user)
			return a.saveAccounts(accts)
		}},
		// Only now: as long as the record is there, this proves that its number may be somebody else's.
		{"", func() error { return a.remove(markerPath(endedMarker(domain))) }},
		// A marker without a record is harmless, while a record without a marker
		// would look like a site that was not completely created.
		{"", func() error { return a.remove(markerPath(domain.String())) }},
	} {
		if step.progress != "" {
			p(step.progress)
		}
		err := step.do()
		if err == nil {
			err = stoppedAfter(i)
		}
		var reported *rpc.Error
		if err != nil && !errors.As(err, &reported) {
			err = rpc.Failed("the deletion did not finish, delete the site again", fmt.Errorf("step %d: %w", i+1, err))
		}
		if err != nil {
			return err
		}
	}
	if own := a.ownDirectives(domain); own != "" {
		p("The directives of your own for nginx in " + own + " stay. A new site with this name would use them again.")
	}
	return nil
}

// removeVhost makes nginx forget a site. It reloads nginx also if the file is gone, because
// an attempt may have been interrupted right after it was removed.
func (a *Agent) removeVhost(ctx context.Context, domain ident.Domain) error {
	var txn sysrun.Txn
	if err := txn.Remove(a.at(vhostPath(domain))); err != nil {
		return err
	}
	if err := a.testNginx(ctx); err != nil {
		return errors.Join(err, txn.Rollback())
	}
	return a.forgetNginx(ctx)
}

// killAll kills every process of the user of a site, so that none can still change files.
func (a *Agent) killAll(ctx context.Context, user string, uid int) error {
	if gone, err := a.gone(user, uid); err != nil || gone {
		return err
	}
	for range 50 {
		pids, err := a.processes(uid)
		if err != nil || len(pids) == 0 {
			return err
		}
		// Started as the user itself, kill reaches all of its processes in one
		// system call. One by one, a process that keeps forking could escape. It
		// kills itself as well, or may be stopped by the others, so what counts is
		// who is left.
		killCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = a.run.Run(killCtx, sysrun.Cmd{
			Path: "/usr/bin/kill", Args: []string{"-KILL", "--", "-1"},
			As: &sysrun.Cred{UID: uint32(uid), GID: uint32(uid)},
		})
		cancel()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("processes of the user %d do not end", uid)
}

// processes returns the processes that have uid as one of their user IDs.
func (a *Agent) processes(uid int) ([]string, error) {
	return a.findProcesses(func(status map[string][]string) bool {
		return slices.Contains(status["Uid"], strconv.Itoa(uid))
	})
}

// ofProcess reads a file of a process, or returns "" if that has ended. Another error is not taken for that.
func (a *Agent) ofProcess(pid, name string) (string, error) {
	data, err := os.ReadFile(a.at(filepath.Join("/proc", pid, name)))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", nil
	}
	return string(data), err
}

// linkOfProcess is ofProcess for a link.
func (a *Agent) linkOfProcess(pid, name string) (string, error) {
	target, err := os.Readlink(a.at(filepath.Join("/proc", pid, name)))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", nil
	}
	return target, err
}

// findProcesses returns the processes whose /proc/PID/status matches, except for
// ended ones that their parent has not noticed yet.
func (a *Agent) findProcesses(match func(status map[string][]string) bool) ([]string, error) {
	entries, err := os.ReadDir(a.at("/proc"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // which only a test does not have
		return nil, err
	}
	var pids []string
	for _, entry := range entries {
		pid := entry.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		data, err := a.ofProcess(pid, "status")
		if err != nil {
			return nil, err // nobody knows whose it is
		}
		if data == "" {
			continue
		}
		status := map[string][]string{}
		for line := range strings.Lines(data) {
			key, value, _ := strings.Cut(line, ":")
			status[key] = strings.Fields(value)
		}
		if zombie := slices.Contains(status["State"], "Z"); !zombie && match(status) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// removeTree deletes the directory of a site as root. The site decided what is
// in there, but none of its processes is left. rm works relative to open
// directories, does not follow links and copes with any depth.
func (a *Agent) removeTree(ctx context.Context, path string) error {
	_, err := a.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/rm", Args: []string{"-rf", "--one-file-system", "--", path}})
	return withStderr(err)
}

// mountsIn returns the mount points at and below path. rm notices only those of
// another file system, but root may also have mounted a directory of the same
// one in there.
func (a *Agent) mountsIn(path string) ([]string, error) {
	all, err := a.mounts()
	var mounts []string
	for _, m := range all {
		if within(m.path, path) {
			mounts = append(mounts, m.path)
		}
	}
	return mounts, err
}

// mount is a directory of a file system, root, that is mounted at path.
type mount struct{ device, root, path string }

func (a *Agent) mounts() ([]mount, error) {
	data, err := os.ReadFile(a.at("/proc/self/mountinfo"))
	if err != nil {
		return nil, err
	}
	// Special characters are octal: \040 is a space.
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var mounts []mount
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) >= 5 {
			mounts = append(mounts, mount{fields[2], unescape.Replace(fields[3]), unescape.Replace(fields[4])})
		}
	}
	return mounts, nil
}
