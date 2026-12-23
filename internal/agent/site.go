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

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	maxAliases = 50

	// maxDomain is what "<domain>.json" leaves of the 255 bytes of a file name.
	maxDomain = 255 - len(".json")

	// panelDir is the directory of the panel within that of a site.
	panelDir = ".sp"
)

func siteHome(domain ident.Domain) string { return filepath.Join(webDir, domain.String()) }
func siteLogs(domain ident.Domain) string { return filepath.Join(siteLogDir, domain.String()) }
func phpLog(domain ident.Domain) string   { return filepath.Join(siteLogs(domain), "php.log") }
func specPath(domain ident.Domain) string { return filepath.Join(specDir, domain.String()+".json") }

// validate refuses a spec that no server could accept.
func validate(spec api.SiteSpec) error {
	if len(spec.Domain.String()) > maxDomain {
		return rpc.Invalid(fmt.Sprintf("the domain is longer than %d characters", maxDomain))
	}
	if want := ident.DeriveSiteUser(spec.Domain); spec.User != want {
		return rpc.Invalid(fmt.Sprintf("the user of %s must be %s", spec.Domain, want))
	}
	if len(spec.Aliases) > maxAliases {
		return rpc.Invalid(fmt.Sprintf("a site can have at most %d aliases", maxAliases))
	}
	for i, alias := range spec.Aliases {
		if alias == spec.Domain || slices.Contains(spec.Aliases[:i], alias) {
			return rpc.Invalid(fmt.Sprintf("the name %s is given twice", alias))
		}
	}
	// It is not readable for nginx, and its content is not for visitors.
	if first, _, _ := strings.Cut(spec.PublicDir.String(), "/"); first == panelDir {
		return rpc.Invalid(panelDir + " cannot be the public directory")
	}
	switch spec.Kind {
	case api.KindPHP, api.KindStatic, api.KindProxy:
	default:
		return rpc.Invalid("the kind of a site must be php, static or proxy")
	}
	if (spec.PHP != nil) != (spec.Kind == api.KindPHP) {
		return rpc.Invalid("PHP settings belong to a site of the kind php and to no other")
	}
	if (spec.Proxy != nil) != (spec.Kind == api.KindProxy) {
		return rpc.Invalid("a proxy target belongs to a site of the kind proxy and to no other")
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
		name            string
		value, min, max int
	}{
		{"MemoryMB", php.MemoryMB, 64, 4096},
		{"UploadMB", php.UploadMB, 1, 2048},
		{"MaxExecSec", php.MaxExecSec, 10, 3600},
		{"MaxInputVars", php.MaxInputVars, 1000, 100000},
		{"MaxChildren", php.MaxChildren, 1, 200},
	} {
		if n.value < n.min || n.value > n.max {
			return rpc.Invalid(fmt.Sprintf("%s must be from %d to %d", n.name, n.min, n.max))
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

// checkNames refuses a domain or alias that another site has.
func (a *Agent) checkNames(spec api.SiteSpec) error {
	entries, err := os.ReadDir(a.at(specDir))
	if err != nil {
		return err
	}
	names := siteNames(spec)
	for _, entry := range entries {
		path := filepath.Join(specDir, entry.Name())
		if filepath.Ext(path) != ".json" || path == specPath(spec.Domain) {
			continue // a temporary file, or the site itself
		}
		other, err := a.loadSpec(path)
		if err != nil {
			return err
		}
		if other == nil {
			continue
		}
		for _, name := range siteNames(*other) {
			if slices.Contains(names, name) {
				return rpc.Conflict(fmt.Sprintf("%s already belongs to the site %s", name, other.Domain))
			}
		}
	}
	return nil
}

// checkState refuses a spec that does not fit the server, before anything is
// changed.
func (a *Agent) checkState(spec api.SiteSpec, accts accounts) error {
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
	if err := a.checkAccount(accts, spec.User, spec.Domain); err != nil {
		return err
	}
	if _, known := accts.Users[spec.User.String()]; !known {
		if ok, err := a.exists(siteHome(spec.Domain)); err != nil {
			return err
		} else if ok {
			return rpc.Conflict(siteHome(spec.Domain) + " exists but was not created by the panel")
		}
	}
	if err := a.checkNames(spec); err != nil {
		return err
	}
	if spec.PHP != nil {
		return a.checkInstalled(spec.PHP.Version)
	}
	return nil
}

func runsPHP(spec api.SiteSpec) bool { return spec.Enabled && spec.PHP != nil }

// siteFiles returns the files of a site except for the certificate, the vhost
// last. Any of them only refers to files before it.
func siteFiles(spec api.SiteSpec, gid int) ([]file, error) {
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, err
	}
	files := []file{{path: specPath(spec.Domain), data: append(data, '\n'), mode: 0o600}}
	if runsPHP(spec) {
		pool, service, socket := fpmFiles(spec, gid)
		files = append(files, pool, socket, service)
	}
	return append(files, vhostFile(spec)), nil
}

// applySite implements api.OpSiteApply.
func (a *Agent) applySite(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (struct{}, error) {
	if err := validate(spec); err != nil {
		return struct{}{}, err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return struct{}{}, err
	}
	if err := a.checkState(spec, accts); err != nil {
		return struct{}{}, err
	}

	p("Preparing the user and the directories of the site")
	uid, err := a.ensureAccount(ctx, accts, spec.User, spec.Domain)
	if err != nil {
		return struct{}{}, rpc.Failed("cannot create the system user of the site", err)
	}
	if err := a.ensureSiteDirs(spec, uid); err != nil {
		return struct{}{}, rpc.Failed("cannot create the directories of the site", err)
	}
	if err := a.prepareHome(ctx, spec, uid, p); err != nil {
		return struct{}{}, err
	}
	return struct{}{}, a.configure(ctx, spec, uid, p)
}

// ensureSiteDirs creates the directories of a site that are in places of root.
func (a *Agent) ensureSiteDirs(spec api.SiteSpec, uid int) error {
	_, groups, err := a.usersAndGroups()
	if err != nil {
		return err
	}
	webGID, ok := groups[webUser]
	if !ok {
		return fmt.Errorf("there is no group %s", webUser)
	}
	// nginx may enter it, other sites may not.
	if err := a.ensureDir(siteHome(spec.Domain), 0o710, uid, webGID); err != nil {
		return err
	}
	if err := a.ensureDir(filepath.Dir(certificatePath(spec.Domain)), 0o700, 0, 0); err != nil {
		return err
	}
	// The site may read its logs, but only write to the one for PHP.
	if err := a.ensureDir(siteLogs(spec.Domain), 0o750, 0, uid); err != nil {
		return err
	}
	if spec.PHP == nil {
		return nil
	}
	path := phpLog(spec.Domain)
	if ok, err := a.exists(path); err != nil || ok {
		return err
	}
	return a.writeFile(file{path: path, mode: 0o640, uid: uid, gid: uid})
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
			if err := home.MkdirAll(ctx, filepath.Join(panelDir, dir), 0o700); err != nil {
				return rpc.Failed(fmt.Sprintf("cannot create %s in the directory of the site; remove what is in its place", filepath.Join(panelDir, dir)), err)
			}
		}
	}
	if public := spec.PublicDir.String(); public != "" {
		// It may be a link that SiteFS does not follow but nginx does, such as an
		// absolute one, so this is no reason to give up.
		if err := home.MkdirAll(ctx, public, 0o755); err != nil {
			slog.Warn("cannot create the public directory", "site", spec.Domain.String(), "error", err)
			p("Could not create the public directory " + public + ", continuing without it")
		}
	}
	return nil
}

// configure writes the files of a site and has nginx and PHP-FPM use them.
func (a *Agent) configure(ctx context.Context, spec api.SiteSpec, uid int, p rpc.Progress) error {
	files, err := siteFiles(spec, uid)
	if err != nil {
		return err
	}
	certificate, _, err := a.certificateFile(spec)
	if err != nil {
		return err
	}
	files = slices.Insert(files, len(files)-1, certificate)
	c, err := a.newChange(spec.Domain.String(), files...)
	if err != nil {
		return err
	}

	user := spec.User.String()
	php := runsPHP(spec)
	changes := fpmChanges{pool: c.changed(poolPath(user)), service: c.changed(servicePath(user)), socket: c.changed(socketPath(user))}
	startPHP := func() error {
		if !php {
			return nil
		}
		if err := a.maskDefaultFPM(ctx, spec.PHP.Version); err != nil {
			return rpc.Failed("cannot turn off the default PHP-FPM service", err)
		}
		if err := a.startFPM(ctx, user, changes); err != nil {
			return rpc.Failed("PHP-FPM does not start", err)
		}
		return nil
	}

	if c.pending() {
		hadFPM, err := a.exists(servicePath(user))
		if err != nil {
			return err
		}
		started := false
		err = c.commit(func() error {
			p("Testing the configuration")
			if php && (changes.pool || changes.service) {
				if err := a.testPool(ctx, spec, uid); err != nil {
					return err
				}
			}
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
				return nil
			}
			p("Reloading nginx")
			if err := a.reloadNginx(ctx); err != nil {
				return rpc.Failed("nginx does not reload", err)
			}
			return nil
		}, func(ctx context.Context, restore func() error) error {
			switch {
			case !started:
				return restore()
			case !hadFPM:
				return errors.Join(a.removeFPM(ctx, user), restore())
			default:
				return errors.Join(restore(), a.startFPM(ctx, user, fpmChanges{true, true, changes.socket}))
			}
		})
		if err != nil {
			return err
		}
	} else if err := startPHP(); err != nil {
		return err
	}

	if !php {
		// Only now, because until here nginx still sent requests there.
		if err := a.removeFPM(ctx, user); err != nil {
			return rpc.Failed("cannot stop PHP-FPM", err)
		}
	}
	return nil
}

// siteStatus implements api.OpSiteStatus.
func (a *Agent) siteStatus(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.SiteState, error) {
	if len(ref.Domain.String()) > maxDomain {
		return api.SiteState{}, nil
	}
	state := api.SiteState{}
	kind, err := a.unfinished(ref.Domain.String())
	if err != nil {
		return state, err
	}
	switch kind {
	case markApply:
		state.Attention = "The last change was interrupted. Apply the site again."
	case markDelete:
		state.Attention = "The deletion was interrupted. Delete the site again."
	}
	spec, err := a.loadSpec(specPath(ref.Domain))
	if err != nil {
		return state, err
	}
	if spec == nil {
		accts, err := a.loadAccounts()
		if err != nil {
			return state, err
		}
		acct, ok := accts.Users[ident.DeriveSiteUser(ref.Domain).String()]
		if ok && acct.Domain == ref.Domain && state.Attention == "" {
			state.Attention = "The site was not completely created. Apply or delete it."
		}
		return state, nil
	}
	state.Exists = true
	state.Drift, err = a.drift(ctx, *spec)
	return state, err
}

// drift lists how the server differs from the spec of a site.
func (a *Agent) drift(ctx context.Context, spec api.SiteSpec) ([]string, error) {
	var drift []string
	add := func(wrong string, err error) error {
		if wrong != "" {
			drift = append(drift, wrong)
		}
		return err
	}
	user := spec.User.String()
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return nil, err
	}
	uid, ok := users[user]
	if !ok {
		return []string{"the system user " + user + " is missing"}, nil
	}

	files, err := siteFiles(spec, uid)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := add(a.check(f)); err != nil {
			return nil, err
		}
	}
	certificate, usable, err := a.certificateFile(spec)
	if err != nil {
		return nil, err
	}
	if !usable {
		add(certificate.path+" is missing or cannot be used", nil)
	} else if err := add(a.checkOwner(certificate.path, certificate.mode, 0, 0)); err != nil {
		return nil, err
	}
	if err := add(a.checkOwner(siteHome(spec.Domain), fs.ModeDir|0o710, uid, groups[webUser])); err != nil {
		return nil, err
	}
	if err := add(a.checkOwner(siteLogs(spec.Domain), fs.ModeDir|0o750, 0, uid)); err != nil {
		return nil, err
	}

	service := fpmUnit(user) + ".service"
	if runsPHP(spec) {
		// PHP-FPM may have ended without an error, as the site can tell it to. Then
		// the socket starts it again when it is needed.
		active, _, err := a.unitState(ctx, fpmUnit(user)+".socket")
		if err != nil {
			return nil, err
		}
		_, enabled, err := a.unitState(ctx, service)
		if err != nil {
			return nil, err
		}
		if !active || !enabled {
			add(service+" is not running", nil)
		}
	} else if ok, err := a.exists(servicePath(user)); err != nil {
		return nil, err
	} else if ok {
		add(service+" should not exist", nil)
	}
	return drift, nil
}
