package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	nginxService = "nginx.service"
	nginxDropIn  = unitDir + "/nginx.service.d/simple-panel.conf"

	// nginxMarker is the name of the marker for EnsureNginxBase. No domain is
	// called that, because it has no dot.
	nginxMarker = "nginx"

	nginxPID = "/run/nginx.pid"

	// siteConnections is how many requests nginx serves at once for a site,
	// including open WebSockets. A proxied one takes two of the 16384 connections
	// of a worker, so several sites can be at their limit without harm to others.
	siteConnections = 1000
)

// Replaced by tests.
var (
	workerDelay = 100 * time.Millisecond
	workerGrace = 10 * time.Second
)

// unreachable are the addresses that ident.ParseProxyTarget refuses. nginx.service
// cannot exchange anything with them.
var unreachable = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("fd00:ec2::254/128"),
}

func vhostPath(domain ident.Domain) string {
	return filepath.Join(vhostDir, domain.String()+".conf")
}

type vhostData struct {
	Domain                ident.Domain
	Aliases               []ident.Domain
	Kind                  api.SiteKind
	Enabled               bool
	Certificate           string
	Redirect              bool // from http to https
	LogDir, ACMEDir       string
	CustomDir             string
	Connections           int
	Root                  string
	Preset, Socket        string // for PHP
	BodyMB, ReadTimeout   int    // for PHP
	Proxy                 string
	ProxyByName, ProxyTLS bool

	// See api.AccessSpec.
	User            string // makes the names of variables unique
	CloudflareTrust string
	CloudflareOnly  bool
	Blocked         []netip.Prefix
	MainDomainOnly  bool
	Redirects       []vhostRedirect
	HTTP3           bool
	Passwords       string // the file, "" without a password
}

type vhostRedirect struct {
	api.Redirect
	KeepsQuery bool
}

// vhostFile is the nginx configuration of a site.
func vhostFile(spec api.SiteSpec, use certificateUse) file {
	data := vhostData{
		Domain:      spec.Domain,
		Aliases:     spec.Aliases,
		Kind:        spec.Kind,
		Enabled:     spec.Enabled,
		Certificate: use.path,
		Redirect:    use.redirect && spec.Enabled,
		LogDir:      siteLogs(spec.Domain),
		ACMEDir:     acmeDir,
		CustomDir:   filepath.Join(customDir, spec.Domain.String()),
		Connections: siteConnections,
		Root:        filepath.Join(siteHome(spec.Domain), spec.PublicDir.String()),

		User:            spec.User.String(),
		CloudflareTrust: cloudflareTrust,
		CloudflareOnly:  spec.Access.CloudflareOnly,
		Blocked:         spec.Access.BlockedIPs,
	}
	if spec.Enabled {
		data.MainDomainOnly = spec.Access.MainDomainOnly && len(spec.Aliases) > 0
		data.HTTP3 = spec.Access.HTTP3 && use.trusted
		if spec.Access.BasicAuth != nil {
			data.Passwords = passwordPath(spec.Domain)
		}
		for _, r := range spec.Access.Redirects {
			data.Redirects = append(data.Redirects, vhostRedirect{r, !strings.ContainsAny(r.To, "?#")})
		}
	}
	if spec.PHP != nil {
		data.Preset = spec.PHP.Preset
		data.Socket = fpmSocket(spec.User.String())
		data.BodyMB = bodyMB(spec.PHP.UploadMB)
		// PHP itself does not count the time it waits for others.
		data.ReadTimeout = spec.PHP.MaxExecSec + 30
	}
	if spec.Proxy != nil {
		data.Proxy = spec.Proxy.String()
		scheme, host, _ := strings.Cut(data.Proxy, "://")
		data.ProxyTLS = scheme == "https"
		data.ProxyByName = isNamed(host)
	}
	return file{path: vhostPath(spec.Domain), data: render("site.conf", data), mode: 0o644}
}

// isNamed reports whether nginx has to look up the target HOST:PORT of a proxy.
// Addresses and localhost, which is in /etc/hosts, always resolve.
func isNamed(host string) bool {
	_, err := netip.ParseAddrPort(host)
	return err != nil && !strings.HasPrefix(host, "localhost:")
}

// needsLookup reports whether nginx has to look up a name for the site.
func needsLookup(spec api.SiteSpec) bool {
	if spec.Proxy == nil || !spec.Enabled {
		return false
	}
	_, host, _ := strings.Cut(spec.Proxy.String(), "://")
	return isNamed(host)
}

// proxyProblem says why nginx can never look up the target of a proxy, or returns
// "".
func (a *Agent) proxyProblem(spec api.SiteSpec) (string, error) {
	if !needsLookup(spec) {
		return "", nil
	}
	conf, err := os.ReadFile(a.at(nginxConf))
	if err != nil || len(presentResolvers(conf)) > 0 {
		return "", err
	}
	return "nginx cannot look up the name in the proxy target: when nginx was set up, /etc/resolv.conf had no name server that it may use, which leaves out link-local ones such as 169.254.169.254. Enter an IP address instead, or install systemd-resolved and run \"simple-panel setup\" again", nil
}

// checkNginxVersion refuses to go on if the main configuration of nginx lacks what the
// virtual hosts of this version refer to. That is so for a moment after an upgrade, until
// the agent has called UpdateNginxBase.
func (a *Agent) checkNginxVersion() error {
	conf, err := os.ReadFile(a.at(nginxConf))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return rpc.Conflict("the server is not set up for sites yet")
	case err != nil:
		return err
	case !bytes.Contains(conf, []byte(" zone=site_requests:")):
		return rpc.Conflict("nginx still has the configuration of an earlier version of the panel. The agent updates it when it starts, so try again in a minute. If that does not help, the reason is in the journal: sudo journalctl -u simple-panel-agent")
	}
	return nil
}

// lostProxies returns the sites that cannot work if nginx has just these name
// servers.
func (a *Agent) lostProxies(resolvers []string) ([]string, error) {
	if len(resolvers) > 0 {
		return nil, nil
	}
	var sites []string
	err := a.eachSpec(func(spec api.SiteSpec) {
		if needsLookup(spec) {
			sites = append(sites, spec.Domain.String())
		}
	})
	return sites, err
}

// eachSpec calls f with the last applied spec of every site.
func (a *Agent) eachSpec(f func(api.SiteSpec)) error {
	entries, err := os.ReadDir(a.at(specDir))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue // a temporary file
		}
		spec, err := a.loadSpec(filepath.Join(specDir, entry.Name()))
		if err != nil {
			return err
		}
		if spec != nil {
			f(*spec)
		}
	}
	return nil
}

// presentResolvers returns the name servers in a main configuration of nginx that
// it may use.
func presentResolvers(conf []byte) []string {
	for line := range strings.Lines(string(conf)) {
		servers, ok := strings.CutPrefix(strings.TrimSpace(line), "resolver ")
		if !ok {
			continue
		}
		return slices.DeleteFunc(strings.Fields(strings.TrimSuffix(servers, ";")), func(server string) bool {
			ip, err := netip.ParseAddr(strings.Trim(server, "[]"))
			return err == nil && isUnreachable(ip)
		})
	}
	return nil
}

func isUnreachable(ip netip.Addr) bool {
	return slices.ContainsFunc(unreachable, func(net netip.Prefix) bool { return net.Contains(ip.Unmap().WithZone("")) })
}

// vhostNames returns the names in the present virtual host of a site, if any.
func (a *Agent) vhostNames(domain ident.Domain) ([]string, error) {
	data, err := os.ReadFile(a.at(vhostPath(domain)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		if names, ok := strings.CutPrefix(strings.TrimSpace(line), "server_name "); ok {
			return strings.Fields(strings.TrimSuffix(names, ";")), nil
		}
	}
	return nil, nil
}

// testNginx has nginx read the configuration. Its complaint is part of the error.
// To nginx, a name that two sites have is only worth a warning, but one of them
// would not get its requests.
func (a *Agent) testNginx(ctx context.Context) error {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: nginxProgram, Args: []string{"-t", "-q", "-c", nginxConf}})
	var exit *sysrun.ExitError
	switch {
	case errors.As(err, &exit):
		return rpc.Failed("nginx rejected the configuration: "+complaint(err), err)
	case err != nil:
		return rpc.Failed("cannot test the configuration of nginx", err)
	case strings.Contains(res.Stderr, "conflicting server name"):
		return rpc.Failed("nginx rejected the configuration: "+tail(res.Stderr), nil)
	}
	return nil
}

// reloadNginx makes nginx use a tested configuration, and starts it if it does
// not run.
func (a *Agent) reloadNginx(ctx context.Context) error {
	return a.systemctl(ctx, "reload-or-restart", nginxService)
}

// ApplyNginx changes files that nginx uses besides those of the sites. change
// writes them through the transaction. If nginx rejects the result or does not
// reload, the previous files come back.
func ApplyNginx(ctx context.Context, r sysrun.Runner, change func(*sysrun.Txn) error) error {
	return New(r).applyNginx(ctx, change)
}

func (a *Agent) applyNginx(ctx context.Context, change func(*sysrun.Txn) error) error {
	var txn sysrun.Txn
	err := change(&txn)
	if err == nil {
		err = a.testNginx(ctx)
	}
	if err != nil {
		return errors.Join(err, txn.Rollback())
	}
	if err = a.reloadNginx(ctx); err == nil {
		return nil
	}
	// The end of ctx may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	// nginx may have read the new files in spite of the failure.
	return errors.Join(err, txn.Rollback(), a.reloadNginx(ctx))
}

// nginxWorkers returns the worker processes of nginx.
func (a *Agent) nginxWorkers() ([]string, error) {
	data, err := os.ReadFile(a.at(nginxPID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // it does not run
	}
	if err != nil {
		return nil, err
	}
	parent := strings.TrimSpace(string(data))
	return a.findProcesses(func(status map[string][]string) bool {
		return slices.Equal(status["PPid"], []string{parent})
	})
}

// waitForWorkers waits until those worker processes have ended that a reload
// replaced. They still serve requests by the previous configuration, some of them
// for hours, such as a WebSocket of any site, so this does not wait for long.
func (a *Agent) waitForWorkers(ctx context.Context, replaced []string) error {
	for deadline := time.Now().Add(workerGrace); time.Now().Before(deadline); {
		now, err := a.nginxWorkers()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(replaced, func(pid string) bool { return slices.Contains(now, pid) }) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(workerDelay):
		}
	}
	return nil
}

// EnsureNginxBase prepares the server for sites: the directories they share, the
// rotation of logs, a main configuration for nginx that the package does not know,
// so that an update never asks about it, and a default server that refuses unknown
// names. nginx must be installed. If nothing needs to change, nothing is written or
// restarted. p may be nil.
func EnsureNginxBase(ctx context.Context, r sysrun.Runner, p rpc.Progress) error {
	return New(r).ensureNginxBase(ctx, p)
}

// baseDirs all belong to root. Site users can pass through some of them, but
// see no names except those they already know.
var baseDirs = []struct {
	path string
	mode fs.FileMode
}{
	{webDir, 0o711},
	{configDir, 0o711},
	{fpmDir, 0o711},
	{nginxDir, 0o700},
	{vhostDir, 0o700},
	{specDir, 0o700},
	{tlsDir, 0o700},
	{passwordDir, 0o711},
	{stateDir, 0o711},
	{acmeDir, 0o755},
	{unfinishedDir, 0o700},
	{logDir, 0o711},
	{siteLogDir, 0o711},
	{nginxLogDir, 0o700},
	{filepath.Dir(nginxDropIn), 0o755},
}

func (a *Agent) ensureBaseDirs() error {
	for _, dir := range baseDirs {
		if err := a.ensureDir(dir.path, dir.mode, 0, 0); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) ensureNginxBase(ctx context.Context, p rpc.Progress) error {
	if p == nil {
		p = func(string) {}
	}
	if ok, err := a.exists(nginxProgram); err != nil {
		return err
	} else if !ok {
		return errors.New("nginx is not installed")
	}
	if err := a.ensureBaseDirs(); err != nil {
		return err
	}
	if err := a.ensureLogRotation(ctx); err != nil {
		return err
	}
	resolvers, err := a.resolvers()
	if err != nil {
		return err
	}
	if lost, err := a.lostProxies(resolvers); err != nil {
		return err
	} else if len(lost) > 0 {
		p("Warning: nginx may use no name server of /etc/resolv.conf, so the proxies to a name do not work: " + strings.Join(lost, ", "))
	}
	c, err := a.newChange(nginxMarker, a.nginxBaseFiles(resolvers)...)
	if err != nil {
		return err
	}
	unit, err := a.unitState(ctx, nginxService)
	if err != nil {
		return err
	}
	active := unit.running()
	if active && unit.enabled && !c.pending() {
		return nil
	}
	p("Configuring nginx")
	reread := a.restartNginx
	if active && !c.changed(nginxDropIn) {
		reread = a.reloadNginx
	}
	return a.commitNginxBase(ctx, c, active, reread, func() error { return a.systemctl(ctx, "enable", nginxService) })
}

// nginxBaseFiles are the main configuration of nginx and the unit that uses it.
func (a *Agent) nginxBaseFiles(resolvers []string) []file {
	return append(cloudflareFiles(a.cloudflare()),
		file{path: nginxConf, mode: 0o644, data: render("nginx.conf", map[string]any{
			"LogDir": nginxLogDir, "VhostDir": vhostDir, "Resolvers": resolvers, "CloudflareRanges": cloudflareRanges,
		})},
		file{path: nginxDropIn, mode: 0o644, data: render("nginx.service", map[string]any{"Conf": nginxConf, "Unreachable": unreachable})},
	)
}

// restartNginx makes nginx use another unit as well.
func (a *Agent) restartNginx(ctx context.Context) error {
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	return a.systemctl(ctx, "restart", nginxService)
}

// commitNginxBase writes the files of c and has nginx read them with reread. If
// that fails, the previous ones come back, which nginx reads again if it was
// active.
func (a *Agent) commitNginxBase(ctx context.Context, c *change, active bool, reread func(context.Context) error, finish func() error) error {
	told := false
	return c.commit(func() error {
		if err := a.testNginx(ctx); err != nil {
			return err
		}
		told = true
		return reread(ctx)
	}, finish, func(ctx context.Context, restore func() error) error {
		err := restore()
		if told && active {
			err = errors.Join(err, reread(ctx))
		}
		return err
	})
}

// UpdateNginxBase gives a server that was set up by an earlier version of the panel
// the directories and the main configuration of this one, the virtual host of the panel
// itself, and those of the sites, see updatedSites. The agent calls it when it starts.
func (a *Agent) UpdateNginxBase(ctx context.Context) {
	switch changed, err := a.updateNginxBase(ctx); {
	case err != nil && ctx.Err() == nil:
		slog.Error("nginx keeps the configuration of an earlier version", "error", err)
	case changed:
		slog.Info("nginx has the configuration of this version now")
	}
}

// The line of a virtual host that counts its requests, as an earlier version wrote it
// and as this one does.
var (
	oldLimit = fmt.Appendf(nil, "\n    limit_conn sites %d;\n", siteConnections)
	newLimit = fmt.Appendf(nil, "\n    limit_conn site_requests %d;\n", siteConnections)
)

// updatedSites returns the virtual hosts of sites that still have oldLimit, with
// newLimit instead. That is all that has changed in them since: they are then those
// of this version again, and nobody takes them for changed by hand.
//
// A file that somebody did change by hand gets the new line as well and keeps
// everything else. If they have changed that very line, such as the number in it, it
// stays: the zone that it names is still there.
func (a *Agent) updatedSites() ([]file, error) {
	paths, err := filepath.Glob(a.at(filepath.Join(vhostDir, "*.conf")))
	if err != nil {
		return nil, err
	}
	var files []file
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if bytes.Contains(data, oldLimit) {
			files = append(files, file{path: filepath.Join(vhostDir, filepath.Base(path)), data: bytes.ReplaceAll(data, oldLimit, newLimit), mode: 0o644})
		}
	}
	return files, nil
}

func (a *Agent) updateNginxBase(ctx context.Context) (changed bool, err error) {
	if setup, err := a.panelSetup(); err != nil || !setup.Finished {
		return false, err
	}
	release, err := a.acquire(ctx, changeLock)
	if err != nil {
		return false, err
	}
	defer release()
	// This version may need some that the setup of an earlier one did not make.
	if err := a.ensureBaseDirs(); err != nil {
		return false, err
	}
	if err := a.ensureLogRotation(ctx); err != nil {
		return false, err
	}
	setup, err := a.panelSetup() // the domain cannot change any more
	if err != nil {
		return false, err
	}
	present, err := os.ReadFile(a.at(nginxConf))
	if err != nil {
		return false, err
	}
	// Those of the system may be missing while it starts, and are no matter of the
	// version. The setup looks at them. But an earlier version may have used some
	// that nginx cannot reach any more.
	resolvers := presentResolvers(present)
	if len(resolvers) == 0 {
		if resolvers, err = a.resolvers(); err != nil {
			return false, err
		}
	}
	if lost, err := a.lostProxies(resolvers); err != nil {
		slog.Error("cannot tell whether proxies need a name server", "error", err)
	} else if len(lost) > 0 {
		slog.Error("nginx may use no name server of /etc/resolv.conf, so the proxies to a name do not work", "sites", lost)
	}
	sites, err := a.updatedSites()
	if err != nil {
		return false, err
	}
	// The files of the sites refer to what is in the main configuration.
	files := append(a.nginxBaseFiles(resolvers), panelVhostFile(setup))
	c, err := a.newChange(nginxMarker, append(files, sites...)...)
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

// resolvers returns the name servers of the system in the notation of nginx,
// without those that it cannot reach.
func (a *Agent) resolvers() ([]string, error) {
	found, err := a.nameServers("/etc/resolv.conf")
	if err != nil {
		return nil, err
	}
	var servers []string
	for _, ip := range found {
		switch {
		case isUnreachable(ip) || ip.Zone() != "": // nginx does not know zones, as in fd00::1%eth0
		case ip.Is6():
			servers = append(servers, "["+ip.String()+"]")
		default:
			servers = append(servers, ip.String())
		}
	}
	return servers, nil
}
