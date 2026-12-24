package agent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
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

	// authorities are the certificate authorities that the system trusts, from the
	// package ca-certificates.
	authorities = "/etc/ssl/certs/ca-certificates.crt"

	// siteConnections is how many requests nginx serves at once for a site,
	// including open WebSockets. A proxied one takes two of the 16384 connections
	// of a worker, so several sites can be at their limit without harm to others.
	siteConnections = 1000

	// visitorConnections is the same for one address, or a /64 of IPv6. There can be a
	// whole office behind it.
	visitorConnections = 400
)

// Replaced by tests.
var (
	workerDelay = 100 * time.Millisecond
	workerGrace = 10 * time.Second
)

// unreachable are the addresses that ident.ParseProxyTarget refuses. nginx and
// everything that runs for a site cannot exchange anything with them.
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
	LogDir, ACMEDir       string
	CustomDir             string
	Connections           int // see siteConnections
	VisitorConnections    int
	Root                  string
	Preset, Socket        string // for PHP
	BodyMB, ReadTimeout   int    // for PHP
	Proxy, ProxyHost      string
	ProxyByName, ProxyTLS bool
	AnyCertificate        bool   // for ProxyTLS
	Authorities           string // for ProxyTLS
}

// vhostFile is the nginx configuration of a site.
func vhostFile(spec api.SiteSpec) file {
	data := vhostData{
		Domain:      spec.Domain,
		Aliases:     spec.Aliases,
		Kind:        spec.Kind,
		Enabled:     spec.Enabled,
		Certificate: certificatePath(spec.Domain),
		LogDir:      siteLogs(spec.Domain),
		ACMEDir:     acmeDir,
		CustomDir:   filepath.Join(customDir, spec.Domain.String()),
		Connections: siteConnections, VisitorConnections: visitorConnections,
		Root: filepath.Join(siteHome(spec.Domain), spec.PublicDir.String()),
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
		data.ProxyHost, _, _ = net.SplitHostPort(host)
		data.AnyCertificate, data.Authorities = spec.AnyCertificate, authorities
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
			return err == nil && Unreachable(ip)
		})
	}
	return nil
}

// Unreachable reports whether an address is one of unreachable.
func Unreachable(ip netip.Addr) bool {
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
// reload, the previous files come back. It must be called within Exclusively, because
// nginx reads the files of the sites as well.
func ApplyNginx(ctx context.Context, r sysrun.Runner, change func(*sysrun.Txn) error) error {
	return New(r).applyNginx(ctx, change)
}

func (a *Agent) applyNginx(ctx context.Context, change func(*sysrun.Txn) error) error {
	var txn sysrun.Txn
	err := change(&txn)
	if err == nil {
		err = a.testNginx(ctx)
	}
	if err == nil {
		err = a.loadNginx(ctx)
	}
	if err == nil {
		return nil
	}
	// The end of ctx may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	// nginx may have read the new files in spite of the failure.
	return errors.Join(err, txn.Rollback(), a.forgetNginx(ctx))
}

// loadNginx makes nginx use a tested configuration for a site that somebody wants to be
// reached: it reloads an nginx that runs, and starts one that does not.
func (a *Agent) loadNginx(ctx context.Context) error {
	unit, err := a.unitState(ctx, nginxService)
	if err != nil {
		return err
	}
	if !unit.stopped() {
		if err := a.reloadNginx(ctx); err != nil {
			return rpc.Failed("nginx does not reload", err)
		}
		return nil
	}
	// systemd refuses to start a service that was started a few times within seconds.
	if err := a.systemctl(ctx, "reset-failed", nginxService); err != nil {
		slog.Warn("cannot reset the state of nginx", "error", err)
	}
	began := time.Now()
	if err := a.systemctl(ctx, "start", nginxService); err != nil {
		return rpc.Failed("nginx does not start: "+a.journal(ctx, nginxService, began), err)
	}
	return nil
}

// startNginx starts nginx if it does not run, for a site for which nothing changes that
// nginx has to read.
func (a *Agent) startNginx(ctx context.Context, p rpc.Progress) error {
	if unit, err := a.unitState(ctx, nginxService); err != nil || !unit.stopped() {
		return err
	}
	p("Starting nginx, which does not run")
	if err := a.testNginx(ctx); err != nil {
		return err
	}
	return a.loadNginx(ctx)
}

// forgetNginx has nginx read files again that no longer have what it may have loaded.
// One that does not run has loaded nothing and stays as it is.
func (a *Agent) forgetNginx(ctx context.Context) error {
	if unit, err := a.unitState(ctx, nginxService); err != nil || unit.stopped() {
		return err
	}
	return a.reloadNginx(ctx)
}

// nginxProblem says that nobody can reach any site, or returns "".
func (a *Agent) nginxProblem(ctx context.Context) (string, error) {
	unit, err := a.unitState(ctx, nginxService)
	if err != nil || !unit.stopped() {
		return "", err
	}
	return "nginx does not run, so nobody can reach this site or any other one on this server. Apply the site again to start it", nil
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

// EnsureNginxBase prepares the server for sites: the directories they share, a
// main configuration for nginx that the package does not know, so that an update
// never asks about it, and a default server that refuses unknown names. nginx
// must be installed. If nothing needs to change, nothing is written or
// restarted. p may be nil. As with ApplyNginx, it belongs into Exclusively.
func EnsureNginxBase(ctx context.Context, r sysrun.Runner, p rpc.Progress) error {
	return New(r).ensureNginxBase(ctx, p)
}

// baseDirs all belong to root. Site users can pass through some of them, but not list
// them. That does not hide which sites there are: /etc/passwd and the units of systemd
// name them all.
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
	{stateDir, 0o711},
	{acmeDir, 0o755},
	{unfinishedDir, 0o700},
	{logDir, 0o711},
	{siteLogDir, 0o711},
	{nginxLogDir, 0o700},
	{filepath.Dir(nginxDropIn), 0o755},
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
	for _, dir := range baseDirs {
		if err := a.ensureDir(dir.path, dir.mode, 0, 0); err != nil {
			return err
		}
	}
	if err := a.limitPtrace(); err != nil {
		slog.Error("processes of the same user can attach to each other", "error", err)
		p("Warning: could not set kernel.yama.ptrace_scope: " + err.Error())
	}
	a.GuardPorts()
	if problem := a.portsProblem(); problem != "" {
		p("Warning: " + problem)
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
	conf := file{path: nginxConf, mode: 0o644, data: render("nginx.conf", map[string]any{
		"LogDir": nginxLogDir, "VhostDir": vhostDir, "Resolvers": resolvers,
	})}
	dropIn := file{path: nginxDropIn, mode: 0o644, data: render("nginx.service", map[string]any{"Conf": nginxConf, "Unreachable": unreachable})}

	c, err := a.newChange(nginxMarker, conf, dropIn)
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
	restart := func(ctx context.Context) error {
		if err := a.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
		return a.systemctl(ctx, "restart", nginxService)
	}
	// How nginx is told about the files. It may read them by itself as soon as they are
	// there: a package or logrotate can reload it at any time.
	reread := restart
	if active && !c.changed(nginxDropIn) {
		reread = a.reloadNginx
	}
	return c.commit(func() error {
		if err := a.testNginx(ctx); err != nil {
			return err
		}
		return reread(ctx)
	}, func() error {
		return a.systemctl(ctx, "enable", nginxService)
	}, func(ctx context.Context, restore func() error) error {
		err := restore()
		if active {
			err = errors.Join(err, reread(ctx))
		}
		return err
	})
}

// NameServers returns the name servers in a file such as /etc/resolv.conf, which need not
// exist.
func NameServers(path string) ([]netip.Addr, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var servers []netip.Addr
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if ip, err := netip.ParseAddr(fields[1]); err == nil {
			servers = append(servers, ip)
		}
	}
	return servers, nil
}

// resolvers returns the name servers of the system in the notation of nginx,
// without those that it cannot reach.
func (a *Agent) resolvers() ([]string, error) {
	all, err := NameServers(a.at("/etc/resolv.conf"))
	if err != nil {
		return nil, err
	}
	var servers []string
	for _, ip := range all {
		switch {
		case Unreachable(ip):
		case ip.Is6():
			servers = append(servers, "["+ip.String()+"]")
		default:
			servers = append(servers, ip.String())
		}
	}
	return servers, nil
}
