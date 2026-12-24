package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// After an upgrade the agent writes everything that comes from its templates again, see
// written.go. Each part is tested before it is used and rolled back alone if that fails, and
// changeLock is free between two of them. All of it can be repeated: what is as it should be
// costs a look at the file.

const (
	mariadbDropIn = unitDir + "/mariadb.service.d/simple-panel.conf"

	mariadbMarker = "mariadb"

	// renewAgain is how long the agent waits after a failure, which doubles up to renewSlowly.
	// That is also how often it looks if all is well.
	renewAgain  = 5 * time.Minute
	renewSlowly = 6 * time.Hour
)

// MariaDBDropIn is what systemd is told about MariaDB.
func MariaDBDropIn() []byte { return render("mariadb.service", nil) }

// renewal is how the last look at the files went.
type renewal struct {
	Problems []string
	// Sites that could not be brought up to date.
	Sites map[ident.Domain]string
	// NotFiles: there are problems although all files are right, so those say nothing about whether
	// the problems are solved.
	NotFiles bool
	// Broken: it has ended in the middle, so nobody knows about the rest.
	Broken bool
}

func (r *renewal) add(what string, err error) {
	if err != nil {
		slog.Error("files of an earlier version stay", "part", what, "error", err)
		r.Problems = append(r.Problems, what+": "+plain(err))
	}
}

// KeepFiles goes on with what RenewFiles has not managed, until ctx ends. done is what that has
// returned. If all is well it looks now and then nevertheless: a site can have been in the middle
// of a restore, and the port of SSH, which fail2ban has to know, can change.
func (a *Agent) KeepFiles(ctx context.Context, done bool) {
	for wait := renewAgain; ; { // after a failure
		pause := wait
		if done {
			pause = renewSlowly
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		before := done
		if done = a.RenewFiles(ctx); done {
			wait = renewAgain
		} else if !before {
			wait = min(2*wait, renewSlowly)
		}
	}
}

// RenewFiles does that once and reports whether everything is up to date, apart from what
// somebody has changed.
func (a *Agent) RenewFiles(ctx context.Context) (done bool) {
	return a.RenewFilesAnd(ctx, func() {})
}

// RenewFilesAnd is RenewFiles, and calls server once the files are done that no single site has,
// whatever came of them. From then on others can apply sites: their virtual hosts need what is in
// the main configuration of nginx. The sites themselves can take long.
func (a *Agent) RenewFilesAnd(ctx context.Context, server func()) (done bool) {
	ready := sync.OnceFunc(server)
	defer ready()
	defer func() {
		if v := recover(); v != nil { // it must not end the agent
			slog.Error("files of an earlier version stay: panic", "panic", v)
			done = false
			a.mu.Lock()
			defer a.mu.Unlock()
			a.renewal = &renewal{Broken: true}
		}
	}()
	r := &renewal{Sites: map[ident.Domain]string{}}
	switch setup, err := a.panelSetup(); {
	case err != nil:
		r.add("the record of the setup", err)
	case setup.Finished: // otherwise the setup writes them all
		a.renewServer(gently(ctx), r, nil)
		ready()
		a.renewSites(gently(ctx), r)
	}
	if len(r.Problems) > 0 {
		if _, stale, _, err := a.compareServer(ctx); err == nil {
			r.NotFiles = !stale
		}
	}
	if ctx.Err() != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.renewal = r
	return len(r.Problems)+len(r.Sites) == 0
}

// renewServer writes the files that no single site has. ctx is from gently. If only is not nil, it
// leaves out every part without one of these files: each is tested and used as a whole.
func (a *Agent) renewServer(ctx context.Context, r *renewal, only []api.ChangedFile) {
	part := func(what string, do func() error, places ...string) {
		wanted := only == nil || slices.ContainsFunc(only, func(f api.ChangedFile) bool {
			return slices.ContainsFunc(places, func(place string) bool { return strings.HasPrefix(f.Path, place) })
		})
		if ctx.Err() != nil || !wanted {
			return
		}
		err := func() error {
			release, err := a.acquire(ctx, changeLock)
			if err != nil {
				return err
			}
			defer release()
			return do()
		}()
		if ctx.Err() == nil {
			r.add(what, err)
		}
	}
	part("the rotation of logs", func() error { return a.ensureLogRotation(ctx) }, rotationPath, rotationTimer)
	part("the settings of the kernel", func() error { return a.hardenKernel(ctx) }, kernelConf)
	part("nginx", func() error {
		changed, err := a.renewNginx(ctx)
		if changed {
			slog.Info("nginx has the configuration of this version now")
		}
		return err
	}, nginxDir+"/", nginxDropIn)
	part("fail2ban", func() error { return a.renewJails(ctx, func(m string) { slog.Info(m) }) }, "/etc/fail2ban/")
	part("MariaDB", func() error { return a.renewMariaDB(ctx) }, MariaDBConf, mariadbDropIn)
	part("automatic updates", func() error { return a.renewAutomatic(ctx) }, apt.AutomaticConf)
	part("the hook of certbot", func() error { return a.renewHook(ctx) }, renewalHook)
}

// renewMariaDB does not restart MariaDB: what is new counts from its next start on.
func (a *Agent) renewMariaDB(ctx context.Context) error {
	files, err := a.mariadbFiles()
	if err != nil || len(files) == 0 {
		return err
	}
	// The running MariaDB has to get this as well.
	if err := a.raiseConnections(ctx); err != nil {
		return err
	}
	c, err := a.newChange(ctx, mariadbMarker, files...)
	if err != nil || !c.pending() {
		return err
	}
	if err := a.ensureDir(filepath.Dir(mariadbDropIn), 0o755, 0, 0); err != nil {
		return err
	}
	return c.commit(func() error { return a.testMariaDB(ctx) }, func() error { return a.systemctl(ctx, "daemon-reload") },
		func(_ context.Context, restore func() error) error { return restore() })
}

func (a *Agent) mariadbFiles() ([]file, error) {
	if ok, err := a.exists(MariaDBConf); err != nil {
		return nil, err
	} else if !ok {
		// Either the setup has left MariaDB to the owner, or somebody has deleted the file, or
		// MariaDB with it.
		known, err := a.hashesOf(MariaDBConf)
		if err != nil || len(known) == 0 {
			return nil, err
		}
		if ok, err := a.exists(mariadbProgram); err != nil || !ok {
			return nil, err
		}
	}
	return []file{{path: MariaDBConf, data: []byte(MariaDBOptions), mode: 0o644}, {path: mariadbDropIn, data: MariaDBDropIn(), mode: 0o644}}, nil
}

func (a *Agent) automaticFile() (file, error) {
	repos, manual, unclear, err := a.updateRepos()
	f := file{path: apt.AutomaticConf, data: apt.RenderAutomatic(repos, manual), mode: 0o644}
	if err != nil || unclear == "" {
		return f, err
	}
	// Without the repository of the panel, its updates would no longer be installed by
	// themselves. The page names its file.
	present, err := os.ReadFile(a.at(f.path))
	if err == nil {
		f.data, f.byHand = present, true // whosever it is
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return f, err
}

func (a *Agent) renewAutomatic(ctx context.Context) error {
	f, err := a.automaticFile()
	if err != nil {
		return err
	}
	due, err := a.mustWrite(ctx, &f)
	if err != nil || !due {
		return err
	}
	if err := a.recordFile(f); err != nil {
		return err
	}
	var txn sysrun.Txn
	if err := txn.Write(a.at(f.path), f.data, f.mode); err != nil {
		return err
	}
	if _, err := apt.ReadAutomatic(ctx, a.run); err != nil {
		return errors.Join(err, txn.Rollback())
	}
	return nil
}

// hasHook reports whether there is a hook of certbot, or was one: it comes with the first
// certificate.
func (a *Agent) hasHook() (bool, error) {
	if ok, err := a.exists(renewalHook); err != nil || ok {
		return ok, err
	}
	known, err := a.hashesOf(renewalHook)
	return len(known) > 0, err
}

func (a *Agent) renewHook(ctx context.Context) error {
	if ok, err := a.hasHook(); err != nil || !ok {
		return err
	}
	hook := hookFile()
	due, err := a.mustWrite(ctx, &hook)
	if err != nil || !due {
		return err
	}
	return a.writeFile(hook)
}

// renewNginx writes the main configuration of nginx, the virtual host of the panel and those of
// the sites, all at once, so that nginx reads them only once. If it refuses that, it gets the
// first two alone, and the sites follow one by one. nginx is not started by this. The caller has
// changeLock.
//
// The pools and units of the sites follow later, one site after the other, and some may fail. So
// a new version must not change something here that both name, such as the path of a socket,
// without having the old name work as well.
func (a *Agent) renewNginx(ctx context.Context) (changed bool, err error) {
	// This version may need some that the setup of an earlier one did not make.
	if err := a.ensureBaseDirs(); err != nil {
		return false, err
	}
	base, err := a.nginxServerFiles()
	if err != nil {
		return false, err
	}
	if conf := base[slices.IndexFunc(base, func(f file) bool { return f.path == nginxConf })]; len(presentResolvers(conf.data)) == 0 {
		if lost, err := a.lostProxies(nil); err != nil {
			slog.Error("cannot tell whether proxies need a name server", "error", err)
		} else if len(lost) > 0 {
			slog.Error("nginx may use no name server of /etc/resolv.conf, so the proxies to a name do not work", "sites", lost)
		}
	}
	sites, err := a.staleHosts()
	if err != nil { // renewSites reports it with the site; the others must not wait for that one
		slog.Error("the virtual hosts of some sites cannot be compared", "error", err)
	}
	changed, err = a.changeNginxServer(ctx, append(slices.Clone(base), sites...))
	if err == nil || len(sites) == 0 || ctx.Err() != nil {
		return changed, err
	}
	slog.Warn("nginx refuses the files of this version, trying them one by one", "error", err)
	return a.changeNginxServer(ctx, base)
}

// nginxServerFiles are the files of nginx that no single site has. Those that the sites refer to
// come first.
func (a *Agent) nginxServerFiles() ([]file, error) {
	setup, err := a.panelSetup() // the domain cannot change any more
	if err != nil {
		return nil, err
	}
	present, err := os.ReadFile(a.at(nginxConf))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// Those of the system may be missing while it starts, and are no matter of the
	// version. The setup looks at them. But an earlier version may have used some
	// that nginx cannot reach any more.
	resolvers := presentResolvers(present)
	if len(resolvers) == 0 {
		if resolvers, err = a.resolvers(); err != nil {
			return nil, err
		}
	}
	return append(a.nginxBaseFiles(resolvers), panelVhostFile(setup)), nil
}

func (a *Agent) changeNginxServer(ctx context.Context, files []file) (changed bool, err error) {
	c, err := a.newChange(ctx, nginxMarker, files...)
	if err != nil || !c.pending() {
		return false, err
	}
	unit, err := a.unitState(ctx, nginxService)
	if err != nil {
		return false, err
	}
	active, newUnit := unit.running(), c.changed(nginxDropIn)
	reread := func(ctx context.Context) error {
		switch {
		case active && newUnit:
			return a.restartNginx(ctx)
		case active:
			return a.reloadNginx(ctx)
		case newUnit:
			return a.systemctl(ctx, "daemon-reload")
		}
		return nil // it reads the files when it starts
	}
	err = a.commitNginxBase(ctx, c, active, reread, func() error { return nil })
	return err == nil, err
}

// staleHosts returns the virtual hosts of sites that are still those of an earlier version, as
// they should be now. Sites that are in the middle of something are left out.
//
// One that somebody has changed by hand stays. Only one from before there were records gets the
// present limits, see withPresentLimits.
func (a *Agent) staleHosts() ([]file, error) {
	var files []file
	var errs []error
	err := a.eachSpec(func(spec api.SiteSpec) {
		present, err := os.ReadFile(a.at(vhostPath(spec.Domain)))
		if err != nil {
			return // renewSite looks at it
		}
		if ok, err := a.settled(spec.Domain, false); err != nil || !ok {
			errs = append(errs, err)
			return
		}
		if _, current := a.usedCertificate(spec); current {
			return
		}
		f := vhostFile(spec, a.chooseCertificate(spec))
		known, err := a.hashesOf(f.path)
		if err != nil {
			errs = append(errs, err)
			return
		}
		if slices.Contains(known, hashOf(present)) {
			files = append(files, f)
		} else if limited := withPresentLimits(present); len(known) == 0 && !bytes.Equal(limited, present) {
			files = append(files, file{path: f.path, data: limited, mode: 0o644, byHand: true})
		}
	})
	return files, errors.Join(append(errs, err)...)
}

// settled reports whether nothing is unfinished about a site, so that nobody has to act first.
// renewing: it was being renewed, which leaves the marker of a change behind.
func (a *Agent) settled(domain ident.Domain, renewing bool) (bool, error) {
	if kind, err := a.unfinished(domain.String()); err != nil || kind != "" && !(renewing && kind == markApply) {
		return false, err
	}
	journal, err := a.loadJournal(domain)
	return err == nil && (journal == nil || !journal.unsettled()), err
}

// renewSites writes the files and units of sites again, one site at a time. PHP of a site is
// only restarted if its unit has changed, and nginx not at all here in the usual case.
func (a *Agent) renewSites(ctx context.Context, r *renewal) {
	var domains []ident.Domain
	if err := a.eachSpec(func(spec api.SiteSpec) { domains = append(domains, spec.Domain) }); err != nil {
		r.add("sites", err)
	}
	for _, domain := range domains {
		if ctx.Err() != nil {
			return
		}
		if err := a.renewSite(ctx, domain); err != nil && ctx.Err() == nil {
			slog.Error("a site keeps files of an earlier version", "site", domain.String(), "error", err)
			r.Sites[domain] = plain(err)
		}
		// Whoever waits for the lock gets it between two sites.
		time.Sleep(4 * lockPoll)
	}
}

func (a *Agent) renewSite(ctx context.Context, domain ident.Domain) error {
	// Without the lock this is only good for not taking it in vain.
	if due, err := a.staleSite(ctx, domain); err != nil || !due {
		return err
	}
	release, err := a.acquire(ctx, changeLock)
	if err != nil {
		return err
	}
	defer release()
	if due, err := a.staleSite(ctx, domain); err != nil || !due {
		return err
	}
	if unit, err := a.unitState(ctx, nginxService); err != nil {
		return err
	} else if unit.stopped() {
		return errors.New("nginx does not run, so it cannot be tried whether the site works with the files of this version")
	}
	defer a.begin(domain)()
	spec, uid, err := a.createdSite(domain)
	if err != nil {
		return err
	}
	// With its marker, so that the next start knows who has left the site unfinished.
	return a.once(renewMarker(domain), true, func() error {
		// The site can have taken away the mode of its log, and then PHP does not start. It must
		// not get out of a stricter sandbox that way.
		if err := a.ensureSiteDirs(spec, uid); err != nil {
			return err
		}
		if err := a.configure(ctx, spec, uid, func(string) {}); err != nil {
			return err
		}
		if err := a.ensureSSHLimits(ctx, uid); err != nil {
			return err
		}
		if err := a.followCron(ctx, spec, uid); err != nil {
			return err
		}
		slog.Info("a site has the files of this version now", "site", domain.String())
		return nil
	})
}

// renewMarker is that of a site whose files are being written again.
func renewMarker(domain ident.Domain) string { return "renew:" + domain.String() }

// staleSite reports whether a site has a file that has to be written again.
func (a *Agent) staleSite(ctx context.Context, domain ident.Domain) (due bool, err error) {
	mine, err := a.unfinished(renewMarker(domain))
	if err != nil {
		return false, err
	}
	if ok, err := a.settled(domain, mine != ""); err != nil || !ok {
		return false, err
	}
	spec, err := a.loadSpec(specPath(domain))
	if err != nil || spec == nil {
		return false, err
	}
	if mine != "" {
		return true, nil
	}
	files, err := a.templateFiles(*spec)
	if err != nil {
		return false, err
	}
	for _, f := range files {
		must, err := a.mustWrite(ctx, &f)
		if err != nil {
			return false, err
		}
		due = due || must
	}
	return due, nil
}

// templateFiles are all files of a site that come from templates.
func (a *Agent) templateFiles(spec api.SiteSpec) ([]file, error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	acct, ok := accts.Users[spec.User.String()]
	if !ok {
		return nil, nil
	}
	webGID, err := a.webGID()
	if err != nil {
		return nil, err
	}
	use, ok := a.usedCertificate(spec)
	if !ok {
		use = a.chooseCertificate(spec)
	}
	files, err := siteFiles(spec, acct.UID, webGID, use)
	if err != nil {
		return nil, err
	}
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return nil, err
	}
	cron, table, err := cronFiles(spec, acct.UID, jobs)
	if err != nil {
		return nil, err
	}
	if files = append(files, cron...); table.data != nil {
		files = append(files, table)
	}
	return slices.DeleteFunc(append(files, sshLimits(acct.UID)), func(f file) bool { return !fromTemplate(f.path) }), nil
}

// serverFiles are all files from templates that no single site has and that can be written again
// alone. Those of the SSH server are missing: whatever is changed there closes the sites, and
// they are written again in any case, see prepareSSH.
func (a *Agent) serverFiles(ctx context.Context) ([]file, error) {
	files := append(rotationFiles(), kernelFile())
	nginx, err := a.nginxServerFiles()
	if err != nil {
		return nil, err
	}
	jails, err := a.jailFiles(ctx)
	if err != nil {
		return nil, err
	}
	mariadb, err := a.mariadbFiles()
	if err != nil {
		return nil, err
	}
	automatic, err := a.automaticFile()
	if err != nil {
		return nil, err
	}
	files = append(slices.Concat(files, nginx, jails, mariadb), automatic)
	if ok, err := a.hasHook(); err != nil {
		return nil, err
	} else if ok {
		files = append(files, hookFile())
	}
	return files, nil
}

// compareServer compares the files that no single site has with those of this version. changed are
// those that somebody has changed. stale says that something is still to be done by itself, and
// since what that is for files that are no longer as the last look has left them.
func (a *Agent) compareServer(ctx context.Context) (changed []api.ChangedFile, stale bool, since []string, err error) {
	files, err := a.serverFiles(ctx)
	if err != nil {
		return nil, false, nil, rpc.Failed("the files of the panel cannot be compared: "+plain(err), err)
	}
	for _, marker := range []string{nginxMarker, jailsMarker, mariadbMarker, rotationMarker} {
		if kind, err := a.unfinished(marker); err != nil {
			return nil, false, nil, err
		} else if kind != "" {
			stale = true
		}
	}
	for _, f := range files {
		if wrong, err := a.check(f); err != nil {
			return nil, false, nil, err
		} else if wrong == "" {
			continue
		}
		same, err := a.untouched(f)
		if err != nil {
			return nil, false, nil, err
		}
		if same {
			stale, since = true, append(since, f.path+" does not fit this server any more. The agent looks every few hours and when it starts, and writes it again")
			continue
		}
		hash, err := a.presentHash(f.path)
		if err != nil {
			return nil, false, nil, err
		}
		changed = append(changed, api.ChangedFile{Path: f.path, Hash: hash})
	}
	if err := a.eachSpec(func(api.SiteSpec) {}); err != nil {
		stale, since = true, append(since, "sites: "+plain(err)) // renewSites cannot get at a site
	}
	return changed, stale, since, nil
}

// listFiles implements api.OpFileList.
func (a *Agent) listFiles(ctx context.Context, _ struct{}, _ rpc.Progress) (api.FileList, error) {
	var list api.FileList
	setup, err := a.panelSetup()
	if err != nil || !setup.Finished {
		return list, err
	}
	changed, stale, since, err := a.compareServer(ctx)
	if err != nil {
		return list, err
	}
	list.Changed = changed
	a.mu.Lock()
	last := a.renewal // nobody changes one that is there
	a.mu.Unlock()
	if last == nil {
		list.Looking = true
		return list, nil
	}
	// The next attempt can be hours away. What somebody has solved meanwhile is no problem.
	if stale || last.NotFiles {
		list.Problems = slices.Clone(last.Problems)
	}
	if len(list.Problems) == 0 {
		list.Problems = since
	}
	const kernel = "the settings of the kernel: "
	if now, err := a.kernelProblems(); err != nil {
		return list, err
	} else if len(now) > 0 && !slices.ContainsFunc(list.Problems, func(p string) bool { return strings.HasPrefix(p, kernel) }) {
		list.Problems = append(list.Problems, kernel+strings.Join(now, "; "))
	}
	if last.Broken {
		list.Problems = append(list.Problems, "The last look at the files has ended in the middle. The reason is in the log of the agent: sudo journalctl -u simple-panel-agent")
	}
	for _, domain := range slices.SortedFunc(maps.Keys(last.Sites), func(x, y ident.Domain) int { return strings.Compare(x.String(), y.String()) }) {
		if due, err := a.staleSite(ctx, domain); err != nil || due {
			list.Problems = append(list.Problems, domain.String()+": "+last.Sites[domain])
		}
	}
	return list, nil
}

// repairFiles implements api.OpFilesRepair. It writes just the files that somebody has seen and
// confirmed. The caller does not have changeLock.
func (a *Agent) repairFiles(ctx context.Context, req api.FilesRepair, p rpc.Progress) (struct{}, error) {
	var none struct{}
	known, err := a.serverFiles(ctx)
	if err != nil {
		return none, rpc.Failed("the files of the panel cannot be compared: "+plain(err), err)
	}
	if len(req.Files) == 0 {
		return none, rpc.Invalid("it is missing which files are meant")
	}
	for _, asked := range req.Files {
		if !slices.ContainsFunc(known, func(f file) bool { return f.path == asked.Path }) {
			return none, rpc.Invalid(fmt.Sprintf("%q is no file of the panel that can be written again", asked.Path))
		}
	}
	// All of them before the first one is written, and each once more right before that.
	waiting, begin := rpc.Waiting(ctx)
	release, err := a.acquireSaying(waiting, changeLock, operationWait, p)
	if gone := begin(); gone != nil {
		if err == nil {
			release()
		}
		return none, gone
	}
	if err != nil {
		return none, rpc.Failed("another command is changing this server, try again in a moment", err)
	}
	for _, asked := range req.Files {
		if err = a.asSeen(asked); err != nil {
			break
		}
	}
	release()
	if err != nil {
		return none, err
	}
	for _, asked := range req.Files {
		p("Writing " + asked.Path + " again")
		if asked.Path == MariaDBConf || asked.Path == mariadbDropIn {
			p("It counts from the next start of MariaDB on")
		}
	}
	r := &renewal{Sites: map[ident.Domain]string{}}
	a.renewServer(gently(ctx, req.Files...), r, req.Files)
	if len(r.Problems) > 0 {
		return none, rpc.Failed("not everything could be written again; what failed is as before: "+strings.Join(r.Problems, "; "), nil)
	}
	var left []string
	for _, f := range known {
		if !slices.ContainsFunc(req.Files, func(asked api.ChangedFile) bool { return asked.Path == f.path }) {
			continue
		}
		if wrong, err := a.check(f); err != nil {
			return none, err
		} else if wrong != "" {
			left = append(left, wrong)
		}
	}
	if len(left) > 0 {
		return none, rpc.Failed("still not as it should be: "+strings.Join(left, "; "), nil)
	}
	return none, nil
}
