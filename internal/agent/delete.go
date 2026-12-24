package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// deleteSite implements api.OpSiteDelete. Every step can be repeated, and the
// record of the account, by which the panel knows that the site is its own, goes
// last. An interrupted deletion therefore continues when it is requested again.
func (a *Agent) deleteSite(ctx context.Context, ref api.SiteRef, p rpc.Progress) (struct{}, error) {
	domain := ref.Domain
	if len(domain.String()) > api.MaxSiteDomain {
		return struct{}{}, nil // there cannot be such a site
	}
	defer a.begin(domain)()
	user := ident.DeriveSiteUser(domain).String()
	accts, err := a.loadAccounts()
	if err != nil {
		return struct{}{}, err
	}
	acct, ok := accts.Users[user]
	if !ok || acct.Domain != domain {
		// Whatever has these names is not from the panel, except for the marker of
		// a deletion that was interrupted at its very end.
		return struct{}{}, a.remove(markerPath(domain.String()))
	}
	home := siteHome(domain)
	mounts, err := a.mountsIn(home)
	if err != nil {
		return struct{}{}, err
	}
	if len(mounts) > 0 {
		return struct{}{}, rpc.Conflict(fmt.Sprintf("%s is a mount point, unmount it first", mounts[0]))
	}

	if err := a.mark(domain.String(), markDelete); err != nil {
		return struct{}{}, err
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
		{"Removing the cron jobs", func() error { return a.removeCron(ctx, ref.Domain) }},
		{"Ending the SSH access of the site", func() error { return a.removeSSH(ctx, user, acct.UID) }},
		{"Ending the processes of the site", func() error { return a.killAll(ctx, acct.UID) }},
		// Nothing of the site runs any more, and its data is still complete: a
		// last backup belongs here, before the next two steps.
		{"Deleting the databases of the site", func() error { return a.dropSiteDatabases(ctx, domain) }},
		{"Deleting the files of the site", func() error { return a.removeTree(ctx, home) }},
		{"Deleting the system user", func() error { return a.removeAccount(ctx, user) }},
		{"", func() error { return a.removeSSHLimits(ctx, acct.UID) }},
		// These belong to root, so the site could not put anything into them.
		{"Deleting logs and certificates", removeAll(siteLogs(domain))},
		{"", removeAll(filepath.Dir(certificatePath(domain)))},
		{"", func() error { return a.remove(passwordPath(domain)) }},
		{"", func() error { return a.remove(markerPath(tlsMarker(domain))) }},
		{"", func() error {
			if err := a.forgetCertificate(ctx, domain); err != nil {
				slog.Warn("cannot delete a certificate of certbot yet", "site", domain.String(), "error", err)
				p("certbot still has the certificate of the site. The panel deletes it later by itself.")
			}
			return nil
		}},
		{"", func() error { return a.remove(specPath(domain)) }},
		{"", func() error {
			delete(accts.Users, user)
			return a.saveAccounts(accts)
		}},
		// A marker without a record is harmless, while a record without a marker
		// would look like a site that was not completely created.
		{"", func() error { return a.remove(markerPath(domain.String())) }},
	} {
		if step.progress != "" {
			p(step.progress)
		}
		err := step.do()
		var reported *rpc.Error
		if err != nil && !errors.As(err, &reported) {
			err = rpc.Failed("the deletion did not finish, delete the site again", fmt.Errorf("step %d: %w", i+1, err))
		}
		if err != nil {
			return struct{}{}, err
		}
	}
	if own := a.ownDirectives(domain); own != "" {
		p("The directives of your own for nginx in " + own + " stay. A new site with this name would use them again.")
	}
	return struct{}{}, nil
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

// killAll kills every process of a user, so that none can still change files.
func (a *Agent) killAll(ctx context.Context, uid int) error {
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
		a.run.Run(killCtx, sysrun.Cmd{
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

// findProcesses returns the processes whose /proc/PID/status matches, except for
// ended ones that their parent has not noticed yet.
func (a *Agent) findProcesses(match func(status map[string][]string) bool) ([]string, error) {
	paths, err := filepath.Glob(a.at("/proc/[0-9]*/status"))
	if err != nil {
		return nil, err
	}
	var pids []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue // it has ended
		}
		status := map[string][]string{}
		for line := range strings.Lines(string(data)) {
			key, value, _ := strings.Cut(line, ":")
			status[key] = strings.Fields(value)
		}
		if zombie := slices.Contains(status["State"], "Z"); !zombie && match(status) {
			pids = append(pids, filepath.Base(filepath.Dir(path)))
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
	data, err := os.ReadFile(a.at("/proc/self/mountinfo"))
	if err != nil {
		return nil, err
	}
	// Special characters are octal: \040 is a space.
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var mounts []string
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if mount := unescape.Replace(fields[4]); mount == path || strings.HasPrefix(mount, path+"/") {
			mounts = append(mounts, mount)
		}
	}
	return mounts, nil
}
