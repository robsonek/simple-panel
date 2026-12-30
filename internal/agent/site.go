package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	// releaseLink is the name that Deployer gives its link to the present release.
	// It refuses to work if there is a directory instead.
	releaseLink = "current"

	phpLogMode = 0o640
)

func siteHome(domain ident.Domain) string { return filepath.Join(webDir, domain.String()) }
func siteLogs(domain ident.Domain) string { return filepath.Join(siteLogDir, domain.String()) }
func phpLog(domain ident.Domain) string   { return filepath.Join(siteLogs(domain), "php.log") }
func specPath(domain ident.Domain) string { return filepath.Join(specDir, domain.String()+".json") }

// validate refuses a spec that no server could accept.
func validate(spec api.SiteSpec) error {
	if len(spec.Domain.String()) > api.MaxSiteDomain {
		return rpc.Invalid(fmt.Sprintf("the domain is longer than %d characters", api.MaxSiteDomain))
	}
	if want := ident.DeriveSiteUser(spec.Domain); spec.User != want {
		return rpc.Invalid(fmt.Sprintf("the user of %s must be %s", spec.Domain, want))
	}
	if len(spec.Aliases) > api.MaxAliases {
		return rpc.Invalid(fmt.Sprintf("a site can have at most %d aliases", api.MaxAliases))
	}
	for i, alias := range spec.Aliases {
		if alias == spec.Domain || slices.Contains(spec.Aliases[:i], alias) {
			return rpc.Invalid(fmt.Sprintf("the name %s is given twice", alias))
		}
	}
	switch spec.Kind {
	case api.KindPHP, api.KindStatic, api.KindProxy:
	default:
		return rpc.Invalid("the kind of a site must be php, static or proxy")
	}
	switch spec.TLS.Mode {
	case "", api.TLSSelfSigned, api.TLSLetsEncrypt, api.TLSCustom:
	default:
		return rpc.Invalid("the mode of the certificate must be selfsigned, letsencrypt or custom")
	}
	if err := spec.Access.Check(append([]ident.Domain{spec.Domain}, spec.Aliases...)); err != nil {
		return rpc.Invalid(err.Error())
	}
	if (spec.PHP != nil) != (spec.Kind == api.KindPHP) {
		return rpc.Invalid("PHP settings belong to a site of the kind php and to no other")
	}
	if (spec.Proxy != nil) != (spec.Kind == api.KindProxy) {
		return rpc.Invalid("a proxy target belongs to a site of the kind proxy and to no other")
	}
	if spec.AnyCertificate && (spec.Proxy == nil || !strings.HasPrefix(spec.Proxy.String(), "https://")) {
		return rpc.Invalid("only a proxy to https can accept any certificate")
	}
	if err := spec.Network.Check(); err != nil {
		return rpc.Invalid(err.Error())
	}
	if spec.PHP != nil {
		return validatePHP(*spec.PHP)
	}
	return nil
}

func validatePHP(php api.PHPSpec) error {
	switch php.Preset {
	case api.PresetGeneral, api.PresetWordPress, api.PresetLaravel:
	default:
		return rpc.Invalid("the PHP preset must be general, wordpress or laravel")
	}
	for _, n := range []struct {
		name    string
		value   int
		allowed api.Range
	}{
		{"MemoryMB", php.MemoryMB, api.MemoryMBRange},
		{"UploadMB", php.UploadMB, api.UploadMBRange},
		{"MaxExecSec", php.MaxExecSec, api.MaxExecSecRange},
		{"MaxInputVars", php.MaxInputVars, api.MaxInputVarsRange},
		{"MaxChildren", php.MaxChildren, api.MaxChildrenRange},
	} {
		if !n.allowed.Contains(n.value) {
			return rpc.Invalid(fmt.Sprintf("%s must be from %d to %d", n.name, n.allowed.Min, n.allowed.Max))
		}
	}
	return nil
}

// loadSpec returns the last applied spec of a site, or nil if there is none.
func (a *Agent) loadSpec(path string) (*api.SiteSpec, error) {
	data, err := os.ReadFile(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	spec := new(api.SiteSpec)
	if err := json.Unmarshal(data, spec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := ident.RequireSet(spec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return spec, nil
}

// checkNames refuses a domain or alias that another site or the panel has.
func (a *Agent) checkNames(spec api.SiteSpec) error {
	names := siteNames(spec)
	panel, err := a.panelNames()
	if err != nil {
		return err
	}
	for _, name := range panel {
		if slices.Contains(names, name) {
			return rpc.Conflict(name + " is the address of the panel, so no site can have it")
		}
	}
	owner, conflict, err := a.ownerOf(names, spec.Domain)
	if err != nil || owner == (ident.Domain{}) {
		return err
	}
	return conflict
}

// ownerOf returns the site that has one of these names, or the zero value, and
// what is wrong with giving the name to another one. The site except does not
// count.
func (a *Agent) ownerOf(names []string, except ident.Domain) (owner ident.Domain, conflict *rpc.Error, err error) {
	entries, err := os.ReadDir(a.at(specDir))
	if err != nil {
		return owner, nil, err
	}
	for _, entry := range entries {
		path := filepath.Join(specDir, entry.Name())
		if filepath.Ext(path) != ".json" || path == specPath(except) {
			continue // a temporary file, or the site itself
		}
		other, err := a.loadSpec(path)
		if err != nil {
			return owner, nil, err
		}
		if other == nil {
			continue
		}
		for _, name := range siteNames(*other) {
			if slices.Contains(names, name) {
				return other.Domain, rpc.Conflict(fmt.Sprintf("%s already belongs to the site %s", name, other.Domain)), nil
			}
		}
	}

	// After an interruption nginx may still serve names that are no longer in the
	// stored spec.
	markers, err := os.ReadDir(a.at(unfinishedDir))
	if err != nil {
		return owner, nil, err
	}
	for _, marker := range markers {
		other, err := ident.ParseDomain(marker.Name())
		if err != nil || other == except {
			continue // the marker of nginx itself or of a certificate, or a temporary file
		}
		taken, err := a.vhostNames(other)
		if err != nil {
			return owner, nil, err
		}
		for _, name := range taken {
			if slices.Contains(names, name) {
				return other, rpc.Conflict(fmt.Sprintf("%s still belongs to the site %s, whose last change was interrupted; repeat that one first", name, other)), nil
			}
		}
	}
	return owner, nil, nil
}

// checkState refuses a spec that does not fit the server, before anything is
// changed.
func (a *Agent) checkState(ctx context.Context, spec api.SiteSpec, accts accounts) error {
	if ok, err := a.exists(nginxConf); err != nil {
		return err
	} else if !ok {
		return rpc.Conflict("the server is not set up for sites yet")
	}
	kind, err := a.unfinished(spec.Domain.String())
	if err != nil {
		return err
	}
	if kind == markDelete {
		return rpc.Conflict(fmt.Sprintf("the deletion of %s was interrupted, delete it again first", spec.Domain))
	}
	if a.deletes(spec.Domain) {
		return rpc.Conflict(fmt.Sprintf("the deletion of %s has begun, and goes on once its last backup has ended", spec.Domain))
	}
	if err := a.checkRestored(ctx, spec.Domain); err != nil {
		return err
	}
	if err := a.checkAccount(accts, spec.User, spec.Domain); err != nil {
		return err
	}
	if _, known := accts.Users[spec.User.String()]; !known {
		if ctx.Value(existingKey{}) != nil {
			return rpc.Conflict(fmt.Sprintf("%s is not on this server any more, so nothing was changed: that would create it anew and empty. The page of the site says how to have it back", spec.Domain))
		}
		if ok, err := a.exists(siteHome(spec.Domain)); err != nil {
			return err
		} else if ok {
			return rpc.Conflict(siteHome(spec.Domain) + " exists but was not created by the panel")
		}
	}
	if ctx.Value(newSiteKey{}) != nil && kind == "" { // what was cut off may be this creation
		present, err := a.loadSpec(specPath(spec.Domain))
		if err != nil {
			return err
		}
		if present != nil && present.Fingerprint() != spec.Fingerprint() {
			return rpc.Conflict(fmt.Sprintf("%s is on this server already, with settings of its own, so it was not created and nothing was changed", spec.Domain))
		}
	}
	if err := a.checkNames(spec); err != nil {
		return err
	}
	if spec.PHP != nil {
		return a.checkVersion(ctx, spec.PHP.Version)
	}
	if spec.Kind == api.KindPHP {
		return nil // the caller asks before there is a version, see restoreSite
	}
	if instances, _, err := a.loadRedis(spec.User.String()); err != nil {
		return err
	} else if len(instances) > 0 {
		return rpc.Conflict(fmt.Sprintf("%s has Redis, which only a site with PHP can have. Remove it on the tab Redis first", spec.Domain))
	}
	if programs, _, err := a.loadPrograms(spec.User.String()); err != nil {
		return err
	} else if len(programs) > 0 {
		return rpc.Conflict(fmt.Sprintf("%s has programs, which only a site with PHP can have. Delete them on the tab Programs first", spec.Domain))
	}
	return nil
}

// ownDirectives returns the files with directives of the owner for a site, or "" if
// there are none. The panel never writes there, so they outlive the site.
func (a *Agent) ownDirectives(domain ident.Domain) string {
	pattern := filepath.Join(customDir, domain.String(), "*.conf")
	if files, _ := filepath.Glob(a.at(pattern)); len(files) == 0 {
		return ""
	}
	return pattern
}

func runsPHP(spec api.SiteSpec) bool { return spec.Enabled && spec.PHP != nil }

// specFile is where the agent keeps the spec of a site.
func specFile(spec api.SiteSpec) (file, error) {
	data, err := json.MarshalIndent(spec, "", "  ")
	return file{path: specPath(spec.Domain), data: append(data, '\n'), mode: 0o600}, err
}

// siteFiles returns the files of a site except for certificates, the vhost last.
// Any of them only refers to files before it. gid is the group of the site, webGID
// that of nginx, and programs are those of the site.
func siteFiles(spec api.SiteSpec, gid, webGID int, use certificateUse, programs []api.Program, own ownMail) ([]file, error) {
	record, err := specFile(spec)
	if err != nil {
		return nil, err
	}
	files := []file{record}
	if spec.PHP != nil {
		files = append(files, mailFiles(spec, own)...) // before the pool, which names one
	}
	if runsPHP(spec) {
		pool, service, socket := fpmFiles(spec, gid, own)
		reloadSocket, reloadService := reloadFiles(spec, programs)
		files = append(files, pool, sliceFile(spec.Domain, spec.User.String()), socket, service, reloadService, reloadSocket)
	}
	if auth := spec.Access.BasicAuth; auth != nil {
		files = append(files, passwordFile(spec.Domain, *auth, webGID))
	}
	return append(files, vhostFile(spec, use)), nil
}

// existingKey is for a context in which a site may be changed, but not created.
type existingKey struct{}

// newSiteKey is for a context in which a site may be created, but not get other settings.
type newSiteKey struct{}

// noWiderKey is for a context in which a site does not get more of the network than it has, see api.SiteApply.
type noWiderKey struct{}

// applyRequested implements api.OpSiteApply.
func (a *Agent) applyRequested(ctx context.Context, req api.SiteApply, p rpc.Progress) (struct{}, error) {
	if req.Existing {
		ctx = context.WithValue(ctx, existingKey{}, true)
	}
	if req.New {
		ctx = context.WithValue(ctx, newSiteKey{}, true)
	}
	if req.NoWiderNetwork {
		ctx = context.WithValue(ctx, noWiderKey{}, true)
	}
	return a.applyCertified(ctx, req.SiteSpec, p)
}

// applyCertified is applySite with the certificate. It takes changeLock itself, and not for the time
// that a certificate needs.
func (a *Agent) applyCertified(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (struct{}, error) {
	// Whoever changes something else than the names or the kind of certificate has not asked for one. If the present settings
	// cannot be read, applySite says so.
	when := afterward
	if before, err := a.loadSpec(specPath(spec.Domain)); err != nil || before == nil || before.TLS.Mode != spec.TLS.Mode || !sameNames(siteNames(*before), siteNames(spec)) {
		when = chosen
	}
	// The page of the site shows what somebody has changed, and offers this.
	_, err := exclusively(a, a.applySite)(overwriting(ctx, p), spec, p)
	if _, applied := errors.AsType[notOpened](err); err != nil && !applied {
		return struct{}{}, err
	}
	a.certifyApplied(ctx, spec, when, p)
	return struct{}{}, err
}

// applySite brings the server to a spec. What somebody has changed by hand is only replaced with a
// context of overwriting. The caller has changeLock.
func (a *Agent) applySite(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (_ struct{}, failed error) {
	if err := validate(spec); err != nil {
		return struct{}{}, err
	}
	defer a.begin(spec.Domain)()
	defer a.networkChanged()
	accts, err := a.loadAccounts()
	if err != nil {
		return struct{}{}, err
	}
	if err := a.checkState(ctx, spec, accts); err != nil {
		return struct{}{}, err
	}
	if problem, err := a.proxyProblem(spec); err != nil {
		return struct{}{}, err
	} else if problem != "" {
		return struct{}{}, rpc.Conflict(problem)
	}
	present, err := a.loadSpec(specPath(spec.Domain))
	if err != nil {
		return struct{}{}, err
	}
	if present != nil && ctx.Value(noWiderKey{}) != nil {
		var wider []string
		if spec, wider = withinReach(spec, *present); len(wider) > 0 {
			p("Not opened in the network: " + strings.Join(wider, ", ") + ". The panel allows it and the server did not, and a site that is off gets no more than it had. Enabling the site opens it, and asks for that first")
		}
	}
	before := present // what the site had
	if before == nil && ctx.Value(restoringKey{}) == spec.Domain {
		before = &spec // on the server that the backup is from
	}
	if err := a.refuseTarget(ctx, spec, before); err != nil {
		return struct{}{}, err
	}
	if err := a.refuseExceptions(spec, before); err != nil {
		return struct{}{}, err
	}

	if problem, err := a.filesGone(spec.Domain); err != nil {
		return struct{}{}, err
	} else if problem != "" {
		return struct{}{}, rpc.Conflict(problem)
	}

	// The file may be the work of somebody else, and has nothing to do with this site.
	if err := a.hardenKernel(gently(ctx)); err != nil {
		slog.Error("settings of the kernel that keep sites apart are not in place", "error", err)
	}
	if own := a.ownDirectives(spec.Domain); present == nil && own != "" {
		p("nginx also uses the directives of your own in " + own + " for this site")
	}

	p("Preparing the user and the directories of the site")
	uid, err := a.ensureAccount(ctx, accts, spec.User, spec.Domain)
	if isReported(err) {
		return struct{}{}, err
	}
	if err != nil {
		return struct{}{}, rpc.Failed("cannot create the system user of the site", err)
	}
	// Before anything of the site starts, and with its number known: somebody who is gone may have had it.
	a.GuardSites()
	undoNetwork, err := a.changeNetwork(ctx, spec, uid, present, p)
	if err != nil {
		return struct{}{}, err
	}
	configured := false
	defer func() {
		if !configured {
			failed = saidFull(failed)
			if err := undoNetwork(); err != nil {
				failed = withUndo(failed, err)
			}
		}
	}()
	if err := a.ensureSSHLimits(ctx, uid); err != nil {
		return struct{}{}, rpc.Failed("cannot limit the SSH sessions of the site", err)
	}
	a.prepareSSH(ctx, spec.User.String(), p)
	if err := a.repairSSH(ctx, spec.User.String(), uid, p); err != nil {
		message := "cannot repair the SSH access of the site, apply it again"
		if reported, ok := errors.AsType[*rpc.Error](err); ok {
			message = "cannot repair the SSH access of the site: " + reported.Message
		}
		return struct{}{}, rpc.Failed(message, err)
	}
	if err := a.ensureSiteDirs(spec, uid); err != nil {
		return struct{}{}, rpc.Failed("cannot create the directories of the site", err)
	}
	if err := a.prepareHome(ctx, spec, uid, p); err != nil {
		return struct{}{}, err
	}
	if err := a.configure(ctx, spec, uid, p); err != nil {
		return struct{}{}, err
	}
	configured = true
	// Whatever is wrong with the rules, the rest of the site gets its new settings.
	openErr := a.openNetwork(ctx, spec, uid, present, p)
	if err := a.finishSite(ctx, spec, before, uid); err != nil {
		return struct{}{}, joinReported(err, openErr)
	}
	if openErr != nil {
		return struct{}{}, notOpened{openErr}
	}
	return struct{}{}, nil
}

// saidFull has an error of a site that was not changed say that the disk is full, if that is the reason and nobody has said it.
func saidFull(err error) error {
	if errors.Is(err, syscall.ENOSPC) && !isReported(err) {
		return rpc.Failed("the disk of the server is full, so the site was not changed", err)
	}
	return err
}

// notOpened is the error of applySite if only the rules for the network are missing: a site that is to be open may still be
// closed, and everything else is done.
type notOpened struct{ error }

func (e notOpened) Unwrap() error { return e.error }

// joinReported adds a second reason to an error for the panel.
func joinReported(err, second error) error {
	if second == nil {
		return err
	}
	message := "the site could not be changed completely"
	if isReported(err) {
		message = plain(err)
	}
	return rpc.Failed(message+". Besides, "+plain(second), errors.Join(err, second))
}

// finishSite brings what a site has besides its own files to its new settings. before is what it had, or nil.
func (a *Agent) finishSite(ctx context.Context, spec api.SiteSpec, before *api.SiteSpec, uid int) error {
	// Only a target from before can need it, see refuseTarget. Those of the other sites are the
	// work of ReserveTargets: to look up their names takes too long while everything waits.
	if spec.Proxy != nil && before != nil && before.Proxy != nil && *before.Proxy == *spec.Proxy {
		if err := a.reserveTarget(ctx, *spec.Proxy); err != nil {
			slog.Error("cannot reserve the port that the proxy leads to", "error", err)
		}
	}
	if err := a.followRedis(ctx, spec, uid); err != nil {
		if isReported(err) {
			return err
		}
		return rpc.Failed("cannot set up the Redis of the site, apply it again", err)
	}
	if err := a.followCron(ctx, spec, uid); err != nil {
		return rpc.Failed("cannot set up the cron jobs of the site, apply it again", err)
	}
	if err := a.dropFormerCommand(ctx, spec.User.String()); err != nil {
		return rpc.Failed("cannot delete a command of an earlier version of the panel, apply the site again", err)
	}
	// After the php of the site, which they start with.
	if err := a.followPrograms(ctx, spec, uid); err != nil {
		return rpc.Failed("cannot set up the programs of the site, apply it again", err)
	}
	if err := a.followStatus(ctx, spec); err != nil {
		return rpc.Failed("cannot set up the socket at which the site asks how it is, apply it again", err)
	}
	for _, path := range []string{repairPath(spec.Domain), markerPath(renewMarker(spec.Domain))} {
		if err := a.remove(path); err != nil {
			return err
		}
	}
	a.repeatCertificates(ctx, spec)
	return nil
}

// filesGone says that a site which the server has lacks its directory, or returns "". An empty
// one in its place would look as if all was well, and its backups would soon take the place of
// those that have the files.
func (a *Agent) filesGone(domain ident.Domain) (string, error) {
	home := siteHome(domain)
	if here, err := a.exists(home); err != nil || here {
		return "", err
	}
	if created, err := a.exists(specPath(domain)); err != nil || !created {
		return "", err
	}
	return fmt.Sprintf("the directory %[1]s with all files of the site is gone, and nothing was changed. Is the disk with it not mounted? See what \"findmnt\" says on the server, mount it and apply the site again. "+
		"If the files are really lost, run on the server: sudo mkdir %[1]s, apply the site again, and then restore its files from a backup", home), nil
}

// ensureSiteDirs creates the directories of a site that are in places of root.
func (a *Agent) ensureSiteDirs(spec api.SiteSpec, uid int) error {
	if problem, err := a.filesGone(spec.Domain); err != nil {
		return err
	} else if problem != "" {
		return rpc.Conflict(problem)
	}
	webGID, err := a.webGID()
	if err != nil {
		return err
	}
	// nginx may enter it, other sites may not.
	if err := a.ensureDir(siteHome(spec.Domain), 0o710, uid, webGID); err != nil {
		return err
	}
	if err := a.ensureDir(filepath.Dir(certificatePath(spec.Domain)), 0o700, 0, 0); err != nil {
		return err
	}
	// The setup of an earlier version did not make this one. The agent does when it
	// starts, but a site must not depend on whether that has worked.
	if spec.Access.BasicAuth != nil {
		if err := a.ensureDir(passwordDir, 0o711, 0, 0); err != nil {
			return err
		}
	}
	// The site may read its logs, but only write to the one for PHP.
	if err := a.ensureDir(siteLogs(spec.Domain), 0o750, 0, uid); err != nil {
		return err
	}
	if spec.PHP == nil {
		return nil
	}
	if err := a.ensureSiteBin(spec.User.String(), uid); err != nil {
		return err
	}
	return a.ensureSiteLog(phpLog(spec.Domain), uid)
}

// ensureSiteLog creates a log that the site itself writes.
func (a *Agent) ensureSiteLog(path string, uid int) error {
	if ok, err := a.exists(path); err != nil {
		return err
	} else if !ok {
		return a.writeFile(file{path: path, mode: phpLogMode, uid: uid, gid: uid})
	}
	// The site can change the mode, and then PHP-FPM does not start. It cannot put
	// a link here, because the directory belongs to root.
	if wrong, err := a.checkOwner(path, phpLogMode, uid, uid); err != nil || wrong == "" {
		return err
	}
	return a.setOwner(path, phpLogMode, uid, uid)
}

// webGID returns the group of nginx.
func (a *Agent) webGID() (int, error) {
	_, groups, err := a.usersAndGroups()
	if err != nil {
		return 0, err
	}
	gid, ok := groups[webUser]
	if !ok {
		return 0, fmt.Errorf("there is no group %s", webUser)
	}
	return gid, nil
}

// prepareHome creates what the panel needs inside the directory of a site. The
// site can prevent that, which must not keep anyone from disabling it.
func (a *Agent) prepareHome(ctx context.Context, spec api.SiteSpec, uid int, p rpc.Progress) error {
	if !spec.Enabled || spec.Kind == api.KindProxy {
		return nil
	}
	home, err := sysrun.NewSiteFS(a.run, siteHome(spec.Domain), sysrun.Cred{UID: uint32(uid), GID: uint32(uid)})
	if err != nil {
		return err
	}
	if spec.PHP != nil {
		for _, dir := range []string{"sessions", "tmp"} {
			if err := home.MkdirAll(ctx, filepath.Join(ident.PanelDir, dir), 0o700); err != nil {
				return rpc.Failed(fmt.Sprintf("cannot create %s in the directory of the site; remove what is in its place", filepath.Join(ident.PanelDir, dir)), err)
			}
		}
	}
	public := spec.PublicDir.String()
	if first, _, _ := strings.Cut(public, "/"); public != "" && first != releaseLink {
		// It may be a link that SiteFS does not follow but nginx does, such as an
		// absolute one, so this is no reason to give up.
		if err := home.MkdirAll(ctx, public, 0o755); err != nil {
			slog.Warn("cannot create the public directory", "site", spec.Domain.String(), "error", err)
			p("Could not create the public directory " + public + ", continuing without it")
		}
	}
	return nil
}

// filesOfSite is siteFiles for a change of the site.
func (a *Agent) filesOfSite(spec api.SiteSpec, uid, webGID int) ([]file, error) {
	programs, err := a.programsToReload(spec)
	if err != nil {
		return nil, err
	}
	return siteFiles(spec, uid, webGID, a.chooseCertificate(spec), programs, a.ownMailOf(spec))
}

// configure writes the files of a site and has nginx and PHP-FPM use them.
func (a *Agent) configure(ctx context.Context, spec api.SiteSpec, uid int, p rpc.Progress) error {
	webGID, err := a.webGID()
	if err != nil {
		return err
	}
	files, err := a.filesOfSite(spec, uid, webGID)
	if err != nil {
		return err
	}
	certificate, _, err := a.certificateFile(spec)
	if err != nil {
		return err
	}
	files = slices.Insert(files, len(files)-1, certificate)
	c, err := a.newChange(ctx, spec.Domain.String(), files...)
	if err != nil {
		return err
	}

	user := spec.User.String()
	php := runsPHP(spec)
	changes := fpmChanges{
		pool: c.changed(poolPath(user)), service: c.changed(servicePath(user)), socket: c.changed(socketPath(user)),
		reload: c.changed(reloadServicePath(user)), reloadSocket: c.changed(reloadSocketPath(user)),
	}
	if c.changed(slicePath(user)) {
		changes.swap = a.onlySwapDiffers(sliceFile(spec.Domain, user))
		changes.service = changes.service || !changes.swap
	}
	startPHP := func() error {
		if !php {
			return nil
		}
		if err := a.maskDefaultFPM(ctx, spec.PHP.Version); err != nil {
			return rpc.Failed("cannot turn off the default PHP-FPM service", err)
		}
		err := a.startFPM(ctx, user, changes)
		var reported *rpc.Error
		if err != nil && !errors.As(err, &reported) {
			err = rpc.Failed("cannot set up the PHP-FPM service", err)
		}
		if err != nil {
			return err
		}
		if err := a.startReload(ctx, user, changes.reloadSocket); err != nil {
			return rpc.Failed("cannot set up the socket with which the site reloads its PHP", err)
		}
		return nil
	}

	had, err := a.phpUnitsOf(user)
	if err != nil {
		return err
	}
	repair, err := a.needsFPMSocket(spec, webGID)
	if err != nil {
		return err
	}
	changes.socket = changes.socket || repair
	if !c.pending() && (php || !had.fpm) {
		if err := startPHP(); err != nil {
			return err
		}
		return a.startNginx(ctx, p)
	}
	p("Testing the configuration")
	if php && (changes.pool || changes.service || changes.socket) {
		if err := a.testChangedPool(ctx, c, spec, uid); err != nil {
			return err
		}
	}
	var workers []string // of nginx, before the reload
	started := false
	return c.commit(func() error {
		if err := a.testNginx(ctx); err != nil {
			return err
		}
		started = php
		if php {
			p("Starting PHP")
		}
		if err := startPHP(); err != nil {
			return err
		}
		if !c.changed(vhostPath(spec.Domain), certificate.path) {
			return a.startNginx(ctx, p)
		}
		p("Reloading nginx")
		var err error
		if workers, err = a.nginxWorkers(); err != nil {
			return err
		}
		return a.loadNginx(ctx)
	}, func() error {
		hasPassword, err := a.exists(passwordPath(spec.Domain))
		if err != nil {
			return err
		}
		openToAll := hasPassword && spec.Access.BasicAuth == nil
		stopPHP := !php && (had.fpm || c.interrupted)
		if stopPHP {
			p("Stopping PHP")
		}
		if openToAll || stopPHP {
			// Until the workers with the previous configuration have ended, nginx reads
			// the password for requests, and refuses them without the file, and sends
			// them to PHP. A worker that takes longer only finishes old requests.
			if err := a.waitForWorkers(ctx, workers); err != nil {
				return err
			}
		}
		if openToAll {
			if err := a.remove(passwordPath(spec.Domain)); err != nil {
				return err
			}
		}
		if !stopPHP {
			return nil
		}
		if err := a.removeFPM(ctx, user); err != nil {
			return rpc.Failed("cannot stop PHP-FPM, apply the site again", err)
		}
		return nil
	}, func(ctx context.Context, restore func() error) error {
		var err error
		if started {
			err = a.undoPHP(ctx, user, uid, had, changes, restore)
		} else {
			err = restore()
			if php && had.fpm && changes.pool {
				a.reloadPrevious(ctx, user, uid)
			}
		}
		if c.changed(vhostPath(spec.Domain), certificate.path) {
			// nginx may have read the new files in spite of the failure, also without the
			// agent: a package or logrotate can reload it at any time.
			err = errors.Join(err, a.afterUndo(c.workers, c.failed, a.forgetNginx(ctx)))
		}
		return err
	})
}

// phpUnits says which units a site has, apart from what it should have.
type phpUnits struct{ fpm, reload bool }

func (a *Agent) phpUnitsOf(user string) (had phpUnits, err error) {
	if had.fpm, err = a.exists(servicePath(user)); err != nil {
		return had, err
	}
	had.reload, err = a.exists(reloadSocketPath(user))
	return had, err
}

// undoPHP puts the previous files of a site back with restore, after its PHP may have been started
// with the new ones, and has PHP use them. had is what there was before the change.
func (a *Agent) undoPHP(ctx context.Context, user string, uid int, had phpUnits, changed fpmChanges, restore func() error) error {
	if !had.fpm {
		return errors.Join(a.removeFPM(ctx, user), restore())
	}
	var err error
	if !had.reload {
		err = a.removeReload(ctx, user)
	}
	return errors.Join(err, restore(), a.undoFPM(ctx, user, uid, fpmChanges{pool: true, service: changed.service, socket: changed.socket, reload: true}),
		a.startReload(ctx, user, changed.reloadSocket))
}

// siteStatus implements api.OpSiteStatus.
func (a *Agent) siteStatus(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.SiteState, error) {
	if len(ref.Domain.String()) > api.MaxSiteDomain {
		return api.SiteState{}, nil
	}
	for {
		busy, before := a.running()
		if busy == ref.Domain {
			exists, err := a.exists(specPath(ref.Domain))
			return api.SiteState{Exists: exists, Busy: true}, err
		}
		if a.deletionBegan(ctx, ref.Domain) {
			return api.SiteState{Exists: true, Deleting: true, Attention: "The deletion of this site has begun. Its last backup is being made, and once that has ended, the site goes. Whatever is changed until then goes with it."}, nil
		}
		state, err := a.collectState(ctx, ref.Domain)
		if _, after := a.running(); after == before {
			return state, err
		}
		// An operation has begun meanwhile, so this may be a mixture.
	}
}

// checkSites implements api.OpSiteCheck. It starts no program and looks at a few files per site.
func (a *Agent) checkSites(_ context.Context, _ struct{}, _ rpc.Progress) (api.SiteCheck, error) {
	check := api.SiteCheck{Sites: []api.CheckedSite{}}
	accts, err := a.loadAccounts()
	if err != nil {
		return check, err
	}
	users := map[string]int{}
	if len(accts.Users) > 0 {
		if users, err = a.ids("/etc/passwd"); err != nil {
			return check, err
		}
	}
	for user, acct := range accts.Users {
		site := api.CheckedSite{Domain: acct.Domain}
		var err error
		if site.State, site.Text, err = a.briefState(acct.Domain); err != nil {
			// The others count nevertheless.
			slog.Error("cannot tell how a site is", "site", acct.Domain.String(), "error", err)
			site.State = api.SiteUnknown
		}
		if _, ok := users[user]; !ok && slices.Contains([]string{api.SiteComplete, api.SiteNoFiles, api.SiteCutOff}, site.State) {
			site.State = api.SiteNoUser
		}
		programs, _, err := a.loadPrograms(user)
		if err != nil {
			slog.Error("cannot tell which programs a site has", "site", acct.Domain.String(), "error", err)
			site.ProgramsUnknown = true
		}
		for _, program := range programs {
			site.Programs = append(site.Programs, program.Name)
		}
		if slices.Contains([]string{api.SiteComplete, api.SiteNoUser, api.SiteNoFiles}, site.State) {
			if spec, err := a.loadSpec(specPath(acct.Domain)); err != nil {
				slog.Error("cannot tell what a site reaches in the network", "site", acct.Domain.String(), "error", err)
			} else if spec != nil {
				site.Network = &spec.Network
			}
		}
		check.Sites = append(check.Sites, site)
	}
	return check, nil
}

// briefState is the state of a site for checkSites, but for its user, and what is to be said about it.
func (a *Agent) briefState(domain ident.Domain) (state, text string, err error) {
	if busy, _ := a.running(); busy == domain || a.deletes(domain) {
		return api.SiteBusy, "", nil
	}
	journal, err := a.loadJournal(domain)
	if err != nil {
		return "", "", err
	}
	restoring := journal != nil && journal.unsettled()
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return "", "", err
	}
	if kind != "" || restoring {
		// Root can be at work, in another process.
		if held, err := a.isHeld(siteLock(domain)); err != nil || held {
			return api.SiteBusy, "", err
		}
	}
	if restoring && kind != markDelete {
		return api.SiteRestoring, journal.attention(), nil
	}
	state, err = a.settledState(domain, kind)
	return state, "", err
}

// settledState is briefState for a site that nobody is working on. kind is its mark, see unfinished.
func (a *Agent) settledState(domain ident.Domain, kind string) (string, error) {
	created, err := a.exists(specPath(domain))
	if err != nil {
		return "", err
	}
	home, err := a.exists(siteHome(domain))
	switch {
	case err != nil:
		return "", err
	case kind == markDelete:
		return api.SiteDeletion, nil
	case !created:
		return api.SiteIncomplete, nil
	case !home:
		return api.SiteNoFiles, nil
	case kind != "":
		return api.SiteCutOff, nil
	}
	return api.SiteComplete, nil
}

// collectState describes a site that no operation is changing.
func (a *Agent) collectState(ctx context.Context, domain ident.Domain) (api.SiteState, error) {
	state := api.SiteState{}
	kind, err := a.unfinished(domain.String())
	if err != nil {
		return state, err
	}
	// Before the mark for applying, which undoing can set and which is of no use yet.
	if kind != markDelete {
		journal, err := a.loadJournal(domain)
		if err != nil {
			return state, err
		}
		if journal != nil && journal.unsettled() {
			state.Attention = journal.attention()
			state.Exists = true
			return state, nil // everything else would describe a passing moment
		}
	}
	switch kind {
	case markApply:
		state.Attention = "The last change was interrupted. Apply the site again."
		if reason, err := os.ReadFile(a.at(repairPath(domain))); err == nil {
			state.Attention = "After a restore that failed, " + string(reason) + ". Apply the site again."
		}
	case markDelete:
		state.Deleting = true
		state.Attention = "The deletion was interrupted. Delete the site again."
	}
	spec, err := a.loadSpec(specPath(domain))
	if err != nil {
		return state, err
	}
	if spec == nil {
		accts, err := a.loadAccounts()
		if err != nil {
			return state, err
		}
		acct, ok := accts.Users[ident.DeriveSiteUser(domain).String()]
		if ok && acct.Domain == domain && state.Attention == "" {
			state.Attention = "The site was not completely created. Apply or delete it."
		}
		return state, nil
	}
	state.Exists = true
	if problem, err := a.filesGone(domain); err != nil {
		return state, err
	} else if problem != "" && state.Attention == "" {
		state.Attention = strings.ToUpper(problem[:1]) + strings.Replace(problem[1:], ", and nothing was changed", "", 1) + "."
	}
	if problem, err := a.nginxProblem(ctx); err != nil {
		return state, err
	} else if problem != "" {
		state.Attention = strings.TrimSpace(state.Attention + " " + problem + ".")
	} else if warning := a.brokenNginx(ctx); warning != "" {
		state.Warnings = append(state.Warnings, warning)
	}
	// The name servers can have gone since the site was applied.
	if problem, err := a.proxyProblem(*spec); err != nil {
		return state, err
	} else if problem != "" && state.Attention == "" {
		state.Attention = "The site cannot reach its target: " + problem + "."
	}
	if warning, err := a.looseTarget(ctx, *spec); err != nil {
		return state, err
	} else if warning != "" {
		state.Warnings = append(state.Warnings, warning)
	}
	network := a.networkWarning(*spec)
	if network != "" {
		state.Warnings = append(state.Warnings, network)
	}
	state.Applied = spec.Fingerprint()
	if state.ByHand, err = a.byHandOf(*spec); err != nil {
		return state, err
	}
	state.Empty = a.isEmpty(ctx, *spec)
	if state.Drift, state.OfServer, err = a.drift(ctx, *spec); network != "" {
		state.OfServer = append(state.OfServer, network) // whether a protection is off is nothing for whoever is in the site
	}
	return state, err
}

// isEmpty reports whether a site has nothing to show yet. It is only for a hint, so what is not
// known is no.
func (a *Agent) isEmpty(ctx context.Context, spec api.SiteSpec) bool {
	if spec.Kind == api.KindProxy {
		return false
	}
	_, uid, err := a.createdSite(spec.Domain)
	if err != nil {
		return false
	}
	home, err := a.siteFS(spec.Domain, uid)
	if err != nil {
		return false
	}
	empty, err := home.Empty(ctx, filepath.Join(".", spec.PublicDir.String()))
	if err != nil {
		slog.Debug("cannot tell whether a site has files", "site", spec.Domain.String(), "error", err)
	}
	return err == nil && empty
}

// byHandOf returns the files of a site that somebody has changed, and that applying it replaces.
func (a *Agent) byHandOf(spec api.SiteSpec) (changed []string, err error) {
	programs, _, err := a.loadPrograms(spec.User.String())
	if err != nil {
		return nil, err
	}
	files, err := siteFiles(spec, 0, 0, a.chooseCertificate(spec), programs, ownMail{}) // only the names matter
	if err != nil {
		return nil, err
	}
	if _, uid, err := a.createdSite(spec.Domain); err == nil { // drift says what is wrong with the user
		files = append(files, sshLimits(uid))
		closed, err := a.networkFilesOf(spec, uid)
		if err != nil {
			return nil, err
		}
		files = append(files, closed...)
	}
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return nil, err
	}
	units, table, err := cronFiles(spec, 0, jobs)
	if err != nil {
		return nil, err
	}
	instances, _, err := a.loadRedis(spec.User.String())
	if err != nil {
		return nil, err
	}
	for _, f := range slices.Concat(files, redisFilesOf(spec, 0, instances), units, []file{table}, programFilesOf(spec, programs), statusFiles(spec)) {
		edit, err := a.edited(f.path)
		if err != nil {
			return nil, err
		}
		if edit != "" && !slices.Contains(changed, f.path) {
			changed = append(changed, f.path)
		}
	}
	if _, byHand, err := a.formerCommand(spec.User.String()); err != nil {
		return nil, err
	} else if byHand {
		changed = append(changed, formerCommandPath(spec.User.String()))
	}
	return changed, nil
}

// Let systemd recreate a missing socket or one with the wrong permissions.
// A different file or an unexpected directory needs the owner's attention.
func (a *Agent) needsFPMSocket(spec api.SiteSpec, webGID int) (bool, error) {
	if !runsPHP(spec) {
		return false, nil
	}
	problem, repairable, err := a.checkFPMSocket(spec.User.String(), webGID)
	if err != nil {
		return false, err
	}
	if problem != "" && !repairable {
		return false, rpc.Conflict(problem + ". Check it on the server before applying the settings again.")
	}
	return repairable, nil
}

// Check what nginx actually uses, starting with the directory that holds the socket.
func (a *Agent) checkFPMSocket(user string, webGID int) (problem string, repairable bool, err error) {
	path := fpmSocket(user)
	dir := filepath.Dir(path)
	if exists, err := a.exists(dir); err != nil {
		return "", false, err
	} else if !exists {
		return dir + " is missing", true, nil
	}
	if wrong, err := a.checkOwner(dir, fs.ModeDir|0o755, 0, 0); err != nil || wrong != "" {
		return wrong, false, err
	}
	info, err := os.Lstat(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return path + " is missing", true, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.Mode()&fs.ModeSocket == 0 {
		return path + " is not a socket", false, nil
	}
	wrong, err := a.checkOwner(path, fs.ModeSocket|0o660, 0, webGID)
	return wrong, wrong != "", err
}

// drift lists how the server differs from the spec of a site, and which of that is not about the site alone.
func (a *Agent) drift(ctx context.Context, spec api.SiteSpec) (drift, ofServer []string, err error) {
	add := func(wrong string, err error) error {
		if wrong != "" {
			drift = append(drift, wrong)
		}
		return err
	}
	addServer := func(wrong string, err error) error {
		if wrong != "" {
			ofServer = append(ofServer, wrong)
		}
		return add(wrong, err)
	}
	user := spec.User.String()
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return nil, nil, err
	}
	uid, ok := users[user]
	if !ok {
		return []string{"the system user " + user + " is missing"}, nil, nil
	}

	// The loop for certificates sees to it if this is no longer the right one.
	use, ok := a.usedCertificate(spec)
	if !ok {
		use = a.chooseCertificate(spec)
	}
	if drift, err = a.kernelProblems(); err != nil {
		return nil, nil, err
	}
	ofServer = slices.Clone(drift)
	if err := addServer(a.portsProblem(), nil); err != nil {
		return nil, nil, err
	}
	for _, dir := range []string{webDir, logDir, siteLogDir} {
		if info, err := os.Lstat(a.at(dir)); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			if err := addServer(LinkProblem(dir), nil); err != nil {
				return nil, nil, err
			}
		}
	}
	programs, _, err := a.loadPrograms(user)
	if err != nil {
		return nil, nil, err
	}
	if there, err := a.exists(formerCommandPath(user)); err != nil {
		return nil, nil, err
	} else if there {
		drift = append(drift, formerCommandPath(user)+" is still there from an earlier version of the panel. The command is \"simple-panel site reload\" now")
	}
	files, err := siteFiles(spec, uid, groups[webUser], use, programs, a.ownMailOf(spec))
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		if err := add(a.checkWritten(f)); err != nil {
			return nil, nil, err
		}
	}
	certificate, usable, err := a.certificateFile(spec)
	if err != nil {
		return nil, nil, err
	}
	if !usable {
		add(certificate.path+" is missing or cannot be used", nil)
	} else if err := add(a.checkOwner(certificate.path, certificate.mode, 0, 0)); err != nil {
		return nil, nil, err
	}
	if use.path != certificate.path {
		if err := add(a.checkOwner(use.path, 0o600, 0, 0)); err != nil {
			return nil, nil, err
		}
	}
	if err := add(a.checkOwner(siteHome(spec.Domain), fs.ModeDir|0o710, uid, groups[webUser])); err != nil {
		return nil, nil, err
	}
	if err := add(a.checkOwner(siteLogs(spec.Domain), fs.ModeDir|0o750, 0, uid)); err != nil {
		return nil, nil, err
	}

	if spec.PHP != nil {
		if err := add(a.checkOwner(phpLog(spec.Domain), phpLogMode, uid, uid)); err != nil {
			return nil, nil, err
		}
	}

	if err := a.statusDrift(ctx, spec, add); err != nil {
		return nil, nil, err
	}
	if err := a.redisDrift(ctx, spec, uid, add); err != nil {
		return nil, nil, err
	}
	if err := a.cronDrift(spec, uid, add); err != nil {
		return nil, nil, err
	}
	if err := a.programDrift(ctx, spec, uid, add); err != nil {
		return nil, nil, err
	}
	if err := a.sshDrift(ctx, user, uid, add, addServer); err != nil {
		return nil, nil, err
	}
	closed, err := a.networkFilesOf(spec, uid)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range closed {
		if err := add(a.checkWritten(f)); err != nil {
			return nil, nil, err
		}
	}

	service := fpmUnit(user) + ".service"
	if runsPHP(spec) {
		socket, err := a.unitState(ctx, fpmUnit(user)+".socket")
		if err != nil {
			return nil, nil, err
		}
		unit, err := a.unitState(ctx, service)
		if err != nil {
			return nil, nil, err
		}
		switch {
		// Also during the second before systemd starts it again after it has ended
		// without an error, as the site can tell it to.
		case unit.failing():
			add(service+" keeps failing", nil)
		// Between its end and that second only the socket is there.
		case !socket.running() || !unit.enabled:
			add(service+" is not running", nil)
		default:
			wrong, _, err := a.checkFPMSocket(user, groups[webUser])
			if err := add(wrong, err); err != nil {
				return nil, nil, err
			}
		}
		if err := add(a.reloadProblem(ctx, user)); err != nil {
			return nil, nil, err
		}
	} else if ok, err := a.exists(servicePath(user)); err != nil {
		return nil, nil, err
	} else if ok {
		add(service+" should not exist", nil)
	}
	return drift, ofServer, nil
}
