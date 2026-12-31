package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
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
	// of a worker, of which there is one per CPU. So about eight proxied sites per CPU
	// can be at their limit without harm to others.
	siteConnections = 1000

	// visitorConnections is the same for one address, or a /64 of IPv6. There can be a
	// whole office behind it.
	visitorConnections = 400
)

// Replaced by tests.
var (
	workerDelay = 100 * time.Millisecond
	workerGrace = 10 * time.Second

	// reloadGrace is how long nginx may take until it uses what it was told to reload. If a port is
	// taken, it tries again for two and a half seconds.
	reloadGrace = 4 * time.Second
	// refusedGrace is how long new workers can still prove that a refusal in its log is none.
	refusedGrace = 500 * time.Millisecond

	// statusTest is how long a test of nginx may take for the status of a site. The panel
	// waits two seconds for that.
	statusTest = time.Second
)

// unreachable are the addresses that ident.ParseProxyTarget refuses. nginx and
// everything that runs for a site cannot exchange anything with them.
var unreachable = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("fd00:ec2::254/128"),
}

// unreachableList is unreachable in the notation of systemd.
func unreachableList() string {
	var list []string
	for _, network := range unreachable {
		list = append(list, network.String())
	}
	return strings.Join(list, " ")
}

func vhostPath(domain ident.Domain) string {
	return filepath.Join(vhostDir, domain.String()+".conf")
}

type vhostData struct {
	Domain                ident.Domain // the present name
	Aliases, Former       []ident.Domain
	Kind                  api.SiteKind
	Enabled               bool
	Certificate           string
	Redirect              bool     // from http to https
	Plain                 []string // names for which there is none
	PlainDomain           bool     // Domain is one of them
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

	// See api.AccessSpec.
	User            string // makes the names of variables unique
	CloudflareTrust string
	CloudflareOnly  bool
	Blocked         []netip.Prefix
	MainDomainOnly  bool
	Redirects       []vhostRedirect
	HTTP3           bool
	HSTS            bool   // see api.TLSSpec
	Passwords       string // the file, "" without a password
}

type vhostRedirect struct {
	api.Redirect
	KeepsQuery bool
}

// vhostFile is the nginx configuration of a site.
func vhostFile(spec api.SiteSpec, use certificateUse) file {
	data := vhostData{
		Domain:      spec.Name(),
		Aliases:     spec.Aliases,
		Former:      spec.Former,
		Kind:        spec.Kind,
		Enabled:     spec.Enabled,
		Certificate: use.path,
		Redirect:    use.trusted && spec.Enabled,
		Plain:       use.plain,
		PlainDomain: slices.Contains(use.plain, spec.Name().String()),
		LogDir:      siteLogs(spec.Domain),
		ACMEDir:     acmeDir,
		CustomDir:   filepath.Join(customDir, spec.Domain.String()),
		Connections: siteConnections, VisitorConnections: visitorConnections,
		Root: filepath.Join(siteHome(spec.Domain), spec.PublicDir.String()),

		User:            spec.User.String(),
		CloudflareTrust: cloudflareTrust,
		CloudflareOnly:  spec.Access.CloudflareOnly,
		Blocked:         spec.Access.BlockedIPs,
	}
	if spec.Enabled {
		data.MainDomainOnly = spec.Access.MainDomainOnly && len(spec.Aliases) > 0
		data.HTTP3 = spec.Access.HTTP3 && use.trusted
		data.HSTS = spec.TLS.HSTS && use.trusted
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
func needsLookup(spec api.SiteSpec) bool { return spec.Enabled && toName(spec) }

// toName reports whether a site forwards its requests to a name.
func toName(spec api.SiteSpec) bool {
	if spec.Proxy == nil {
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
	if resolvers, err := a.resolvers(); err != nil || len(resolvers) > 0 {
		return "", err
	}
	return "nginx cannot look up the name in the proxy target: /etc/resolv.conf has no name server that it may use, which leaves out link-local ones such as 169.254.169.254. Enter an IP address instead, or install systemd-resolved and run \"sudo simple-panel setup\" again", nil
}

// checkNginxVersion refuses to go on if the main configuration of nginx lacks what the
// virtual hosts of this version refer to. That is so for a moment after an upgrade, until
// the agent has called RenewFiles.
func (a *Agent) checkNginxVersion() error {
	conf, err := os.ReadFile(a.at(nginxConf))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return rpc.Conflict("the server is not set up for sites yet")
	case err != nil:
		return err
	case slices.ContainsFunc([]string{"site_requests", "site_visitors"}, func(zone string) bool { return !bytes.Contains(conf, []byte(" zone="+zone+":")) }):
		return rpc.Conflict("nginx still has the configuration of an earlier version of the panel. The agent updates it when it starts, so try again in a minute. If that does not help, the page Server says why")
	}
	return nil
}

// lostProxies returns the sites that cannot work because nginx has no name server.
func (a *Agent) lostProxies() ([]string, error) {
	if resolvers, err := a.resolvers(); err != nil || len(resolvers) > 0 {
		return nil, err
	}
	var sites []string
	err := a.eachSpec(func(spec api.SiteSpec) {
		if needsLookup(spec) {
			sites = append(sites, spec.Name().String())
		}
	})
	return sites, err
}

// eachSpec calls f with the last applied spec of every site. If one cannot be read, it goes on
// with the others and returns the error afterwards.
func (a *Agent) eachSpec(f func(api.SiteSpec)) error {
	entries, err := os.ReadDir(a.at(specDir))
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue // a temporary file
		}
		spec, err := a.loadSpec(filepath.Join(specDir, entry.Name()))
		if err != nil {
			errs = append(errs, err)
		} else if spec != nil {
			f(*spec)
		}
	}
	return errors.Join(errs...)
}

// Unreachable reports whether an address is one of unreachable.
func Unreachable(ip netip.Addr) bool {
	return slices.ContainsFunc(unreachable, func(net netip.Prefix) bool { return net.Contains(ip.Unmap().WithZone("")) })
}

// vhostNames returns the names in the present virtual host of a site, if any. A name can be there more than once.
func (a *Agent) vhostNames(domain ident.Domain) ([]string, error) {
	return a.servedIn(vhostPath(domain))
}

// servedIn returns the names in a virtual host, or nil if the file is not there.
func (a *Agent) servedIn(path string) ([]string, error) {
	data, err := os.ReadFile(a.at(path))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var all []string
	for line := range strings.Lines(string(data)) {
		if names, ok := strings.CutPrefix(strings.TrimSpace(line), "server_name "); ok {
			all = append(all, strings.Fields(strings.TrimSuffix(names, ";"))...)
		}
	}
	return all, nil
}

// testNginx has nginx read the configuration. Its complaint is part of the error.
// To nginx, a name that two sites have is only worth a warning, but one of them
// would not get its requests.
func (a *Agent) testNginx(ctx context.Context) error {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: nginxProgram, Args: []string{"-t", "-q", "-c", nginxConf}})
	var exit *sysrun.ExitError
	switch {
	case errors.As(err, &exit):
		return rpc.Failed("nginx rejected the configuration: "+nginxRefusalOf(err), &refusedError{error: err})
	case err != nil:
		return rpc.Failed("cannot test the configuration of nginx", err)
	case strings.Contains(res.Stderr, "conflicting server name"):
		var names []string
		for _, m := range conflictingName.FindAllString(res.Stderr, -1) {
			if !slices.Contains(names, m) {
				names = append(names, m)
			}
		}
		return rpc.Failed("nginx rejected the configuration: "+tail(strings.Join(names, ", "))+a.conflicts(res.Stderr), nil)
	}
	return nil
}

var (
	conflictingName = regexp.MustCompile(`conflicting server name "([^"]*)"`)
	includedFiles   = regexp.MustCompile(`(?m)^[^#\n]*\binclude\s+([^;\s]+)\s*;`)
	serverNames     = regexp.MustCompile(`(?m)^[^#\n]*\bserver_name\s([^;]*);`)
)

// conflicts says in which files the names are that nginx complains about, which it does not.
// Somebody may have added one by hand, and nothing about any site can be changed until it
// is gone.
func (a *Agent) conflicts(complaint string) string {
	files := map[string][]string{} // by name
	read := a.readNginxFiles()
	for _, path := range slices.Sorted(maps.Keys(read)) {
		data := read[path]
		for _, m := range serverNames.FindAllStringSubmatch(string(data), -1) {
			for _, name := range strings.Fields(m[1]) {
				if name = strings.ToLower(strings.Trim(name, `"'`)); !slices.Contains(files[name], path) {
					files[name] = append(files[name], path)
				}
			}
		}
	}
	var where strings.Builder
	told := map[string]bool{}
	for _, m := range conflictingName.FindAllStringSubmatch(complaint, -1) {
		name := m[1]
		if told[name] || len(files[name]) == 0 {
			continue
		}
		told[name] = true
		fmt.Fprintf(&where, ". The name %q is in %s", name, strings.Join(files[name], " and "))
		if len(files[name]) == 1 {
			where.WriteString(" more than once")
		} else {
			where.WriteString(". Remove the file that was added by hand, or the name from it")
		}
	}
	return where.String()
}

// mostNginxFile is the size from which on a file of nginx is only named.
const mostNginxFile = 1 << 20

// readNginxFiles returns the files that nginx reads with its configuration, and what is in them. Root
// may have included one of a site, as some plugins for caches want it. That is only named, because
// nothing in webDir may be opened here, and so is what is no regular file or too large.
func (a *Agent) readNginxFiles() map[string][]byte {
	files := map[string][]byte{}
	var read func(path string)
	read = func(path string) {
		if _, seen := files[path]; seen {
			return
		}
		files[path] = nil
		real, ok := a.outsideSites(path)
		if !ok {
			return
		}
		if info, err := os.Lstat(real); err != nil || !info.Mode().IsRegular() || info.Size() > mostNginxFile {
			return
		}
		data, err := os.ReadFile(real)
		if err != nil {
			return
		}
		files[path] = data
		for _, m := range includedFiles.FindAllStringSubmatch(string(data), -1) {
			pattern := strings.Trim(m[1], `"'`)
			if !filepath.IsAbs(pattern) {
				pattern = filepath.Join(filepath.Dir(nginxConf), pattern)
			}
			if pattern = filepath.Clean(pattern); mayBeOfSite(pattern) {
				files[pattern] = nil
				continue
			}
			found, _ := filepath.Glob(a.at(pattern))
			for _, file := range found {
				read(strings.TrimPrefix(file, a.root))
			}
		}
	}
	read(nginxConf)
	return files
}

// mayBeOfSite reports whether a pattern for files can lead into webDir.
func mayBeOfSite(pattern string) bool {
	parts := strings.SplitAfterN(pattern, "/", strings.Count(webDir, "/")+2)
	if len(parts) < strings.Count(webDir, "/")+1 {
		return false
	}
	top := strings.TrimSuffix(strings.Join(parts[:strings.Count(webDir, "/")+1], ""), "/")
	into, err := filepath.Match(top, webDir)
	return into || err != nil
}

// outsideSites returns where a path leads, with all links followed. ok is false if that is a site.
func (a *Agent) outsideSites(path string) (real string, ok bool) {
	real, err := filepath.EvalSymlinks(a.at(path))
	if err != nil {
		return a.at(path), !within(path, webDir)
	}
	sites, err := filepath.EvalSymlinks(a.at(webDir))
	return real, !within(path, webDir) && (err != nil || !within(real, sites))
}

// reloadNginx makes nginx use a tested configuration, and starts it if it does
// not run.
func (a *Agent) reloadNginx(ctx context.Context) error {
	_, err := a.rereadNginx(ctx)
	return err
}

// rereadNginx is reloadNginx, and says whether nginx certainly uses the configuration now.
func (a *Agent) rereadNginx(ctx context.Context) (used bool, err error) {
	used, err = a.watchReload(ctx)
	if err == nil && !used {
		slog.Warn("it is not known whether nginx uses its new configuration", "log", nginxErrors)
		tell(ctx, "nginx was told to read its configuration again. It is not known yet whether it uses that. If not, the reason is in its log, usually "+nginxErrors)
	}
	return used, err
}

// refusedError is one after which nginx goes on with what it has read before.
type refusedError struct {
	error
	port bool // it could not get a port, which "nginx -t" does not notice
}

func (e *refusedError) Unwrap() error { return e.error }

// afterUndo returns what is left to report of err, with which nginx has answered to the previous
// files after a change that has failed. If it has refused the change, it has never used it. So it is no
// matter if it refuses the previous files as well, because of something that is not of the panel: it
// goes on with just these. Workers that were not there before the change are a sign that somebody
// else has made nginx read the files meanwhile, and then nobody knows what it uses.
func (a *Agent) afterUndo(before []string, failed, err error) error {
	_, never := errors.AsType[*refusedError](failed)
	_, again := errors.AsType[*refusedError](err)
	if !never || !again {
		return err
	}
	now, unknown := a.nginxWorkers()
	if unknown != nil || slices.ContainsFunc(now, func(pid string) bool { return !slices.Contains(before, pid) }) {
		return errors.Join(err, unknown)
	}
	slog.Warn("nginx refuses its present files, and goes on with what it has read before", "error", err)
	return nil
}

// nginxErrors is the log in which nginx says why it goes on as before.
const nginxErrors = nginxLogDir + "/error.log"

// watchReload is reloadNginx, and says whether nginx certainly uses the files now. A reload is only a
// signal, and "nginx -t" does not notice everything, such as a port that something else has. nginx
// then writes that to its log and goes on as before, so a site would still be open that somebody has
// just closed.
func (a *Agent) watchReload(ctx context.Context) (used bool, err error) {
	before, err := a.nginxWorkers()
	if err != nil {
		return false, err
	}
	refusal, err := a.watchRefusal()
	if err != nil {
		return false, err
	}
	defer refusal.close()
	if err := a.systemctl(ctx, "reload-or-restart", nginxService); err != nil || len(before) == 0 {
		return err == nil, err
	}
	for deadline := time.Now().Add(reloadGrace); ; {
		late := !time.Now().Before(deadline)
		// It starts new workers only after it has accepted everything. This comes before the log, in
		// which a visitor can have written, see nginxRefusal.
		now, err := a.nginxWorkers()
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(now, func(pid string) bool { return !slices.Contains(before, pid) }) {
			return true, nil
		}
		if late {
			if refusal.reason != "" {
				return false, rpc.Failed("nginx goes on with its previous configuration: "+withoutValues(refusal.reason), &refusedError{errors.New(refusal.reason), refusal.port})
			}
			return false, nil
		}
		if refusal.read(); refusal.final {
			if soon := time.Now().Add(refusedGrace); soon.Before(deadline) {
				deadline = soon
			}
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(workerDelay):
		}
	}
}

// mostErrors is how much of its log is read at once. Visitors can make it grow quickly, and what is
// left out then is only the reason of a refusal.
const mostErrors = 1 << 20

// nginxRefusal finds out from the log why nginx refuses a configuration. A visitor can have whole
// lines in there: a path with line breaks is written as it is. So only what the main process says
// counts, and only as long as there are no new workers.
type nginxRefusal struct {
	path  string
	level string      // how a line of the main process goes on after the time
	last  os.FileInfo // of the log before the reload, nil if there was none
	log   *os.File
	rest  []byte // of a line without its end

	reason string
	port   bool // it is about a port
	final  bool // nginx does not try any more to get a port
}

// watchRefusal has to be called before the reload.
func (a *Agent) watchRefusal() (*nginxRefusal, error) {
	pid, err := os.ReadFile(a.at(nginxPID))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	main := strings.TrimSpace(string(pid))
	w := &nginxRefusal{path: a.at(nginxErrors), level: " [emerg] " + main + "#" + main + ": "}
	w.last, _ = os.Stat(w.path)
	return w, nil
}

func (w *nginxRefusal) close() {
	if w.log != nil {
		w.log.Close()
	}
}

// open opens the log at the position from before, or at the start if it was begun anew.
func (w *nginxRefusal) open() bool {
	log, err := os.Open(w.path)
	if err != nil {
		return false
	}
	now, err := log.Stat()
	if err == nil && w.last != nil && os.SameFile(w.last, now) && w.last.Size() <= now.Size() {
		_, err = log.Seek(w.last.Size(), io.SeekStart)
	}
	if err != nil {
		log.Close()
		return false
	}
	w.log = log
	return true
}

// read reads what is new. If that is too much, it leaves out the beginning.
func (w *nginxRefusal) read() {
	if w.final || w.log == nil && !w.open() {
		return
	}
	if info, err := w.log.Stat(); err == nil {
		if at, err := w.log.Seek(0, io.SeekCurrent); err == nil && info.Size()-at > mostErrors {
			if _, err := w.log.Seek(info.Size()-mostErrors, io.SeekStart); err != nil {
				return
			}
			w.rest = nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(w.log, mostErrors))
	if err != nil {
		return
	}
	data = append(w.rest, data...)
	end := bytes.LastIndexByte(data, '\n') + 1
	w.rest = nil
	if len(data)-end < 4<<10 { // no line of nginx is as long
		w.rest = bytes.Clone(data[end:])
	}
	for line := range bytes.Lines(data[:end]) {
		if w.line(string(line)); w.final {
			return
		}
	}
}

// line looks at a line such as "2026/12/25 03:00:25 [emerg] 12#12: bind() to 0.0.0.0:80 failed".
func (w *nginxRefusal) line(line string) {
	const date = "2006/01/02 15:04:05"
	if len(line) < len(date) {
		return
	}
	if _, err := time.Parse(date, line[:len(date)]); err != nil {
		return
	}
	message, ok := strings.CutPrefix(line[len(date):], w.level)
	if message = strings.TrimSpace(message); !ok {
		return
	}
	if strings.HasPrefix(message, "still could not bind") {
		w.final = true
		return
	}
	w.port = strings.HasPrefix(message, "bind() to ")
	w.reason, w.final = tail(message), !w.port
}

// ApplyNginx changes files that nginx uses besides those of the sites. change
// writes them through the transaction. If nginx rejects the result or does not
// reload, the previous files come back. It must be called within Exclusively, because
// nginx reads the files of the sites as well. used is false if it is not known yet whether nginx
// has taken them.
func ApplyNginx(ctx context.Context, r sysrun.Runner, change func(*sysrun.Txn) error) (used bool, err error) {
	return New(r).applyNginx(ctx, change)
}

func (a *Agent) applyNginx(ctx context.Context, change func(*sysrun.Txn) error) (used bool, err error) {
	var txn sysrun.Txn
	before, _ := a.nginxWorkers() // see afterUndo: without them, those of later count as new
	err = change(&txn)
	if err == nil {
		err = a.testNginx(ctx)
	}
	if err == nil {
		used, err = a.useNginx(ctx)
	}
	if err == nil {
		return used, nil
	}
	// The end of ctx may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	// nginx may have read the new files in spite of the failure.
	return false, errors.Join(err, txn.Rollback(), a.afterUndo(before, err, a.forgetNginx(ctx)))
}

// loadNginx makes nginx use a tested configuration for a site that somebody wants to be
// reached: it reloads an nginx that runs, and starts one that does not.
func (a *Agent) loadNginx(ctx context.Context) error {
	_, err := a.useNginx(ctx)
	return err
}

// useNginx is loadNginx, and says whether nginx certainly uses the configuration now.
func (a *Agent) useNginx(ctx context.Context) (used bool, err error) {
	unit, err := a.unitState(ctx, nginxService)
	if err != nil {
		return false, err
	}
	if !unit.stopped() {
		if used, err = a.rereadNginx(ctx); err != nil {
			return false, rpc.Failed("nginx does not reload: "+plain(err), err)
		}
		return used, nil
	}
	// systemd refuses to start a service that was started a few times within seconds.
	if err := a.systemctl(ctx, "reset-failed", nginxService); err != nil {
		slog.Warn("cannot reset the state of nginx", "error", err)
	}
	began := time.Now()
	if err := a.systemctl(ctx, "start", nginxService); err != nil {
		return false, rpc.Failed("nginx does not start: "+a.journal(ctx, nginxService, began), err)
	}
	return true, nil
}

// ReloadNginx is for root, who has changed directives of his own: nginx uses the present files if
// they are right, and goes on with those that it has read if not.
func (a *Agent) ReloadNginx(ctx context.Context, p rpc.Progress) error {
	_, err := exclusively(a, func(ctx context.Context, _ struct{}, p rpc.Progress) (struct{}, error) {
		if err := a.testNginx(ctx); err != nil {
			reason := plain(err)
			if all := complaint(err); all != "" { // root may see all of it
				reason = "nginx rejected the configuration: " + all
			}
			return struct{}{}, rpc.Failed(reason+"\nNothing was reloaded. nginx goes on with what it has read before, but it cannot start again until this is corrected", err)
		}
		unit, err := a.unitState(ctx, nginxService)
		if err != nil {
			return struct{}{}, err
		}
		if unit.stopped() {
			if err := a.loadNginx(ctx); err != nil {
				return struct{}{}, err
			}
			p("The configuration is right. nginx did not run, and was started")
			a.noteNginxRead()
			return struct{}{}, nil
		}
		switch used, err := a.watchReload(ctx); {
		case err != nil:
			reason := plain(err)
			if refused, ok := errors.AsType[*refusedError](err); ok {
				reason = "nginx goes on with its previous configuration: " + refused.Error()
			}
			return struct{}{}, rpc.Failed("nginx does not reload: "+reason, err)
		case used:
			p("The configuration is right, and nginx uses it")
		default:
			p("The configuration is right, and nginx was told to use it. Whether it does is not known yet. If not, the reason is in its log, usually " + nginxErrors)
		}
		a.noteNginxRead()
		return struct{}{}, nil
	})(ctx, struct{}{}, p)
	return err
}

// noteNginxRead ends a warning on the first page at once, see nginxStamp.
func (a *Agent) noteNginxRead() {
	if err := a.writeFile(file{path: nginxRead, data: []byte(a.now().UTC().Format(time.RFC3339Nano) + "\n"), mode: 0o600}); err != nil {
		slog.Warn("a mistake that is gone may be shown for some seconds more", "error", err)
	}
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
	return "nginx does not run, so nobody can reach this site or any other one on this server. Apply the settings of the site again to start it", nil
}

// brokenNginx warns if the nginx that runs could not start again with its present files, or
// returns "". Nobody tests the directives of the owner before the next change of a site.
func (a *Agent) brokenNginx(ctx context.Context) string {
	complaintOf := func() string {
		ctx, cancel := context.WithTimeout(ctx, statusTest)
		defer cancel()
		_, err := a.run.Run(ctx, sysrun.Cmd{Path: nginxProgram, Args: []string{"-t", "-q", "-c", nginxConf}})
		return nginxRefusalOf(err)
	}
	if complaintOf() == "" {
		return ""
	}
	// A command of root may be in the middle of a change.
	release, err := a.acquireWithin(ctx, changeLock, statusTest/2)
	if err != nil {
		return ""
	}
	defer release()
	text := complaintOf()
	if text == "" {
		return ""
	}
	return "nginx refuses its present files: " + strings.TrimSuffix(text, ".") + ". It goes on with what it has read before, but it cannot start again, for example after a restart of the server, " +
		"and then neither this site nor any other one nor the panel can be reached. Correct what it names. This shows everything that nginx says, and has it use the files once they are right: sudo simple-panel nginx reload"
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
	{passwordDir, 0o711},
	{stateDir, 0o711},
	{acmeDir, 0o755},
	{unfinishedDir, 0o700},
	{logDir, 0o711},
	{siteLogDir, 0o711},
	{nginxLogDir, 0o700},
	{filepath.Dir(nginxDropIn), 0o755},
	{customDir, 0o755}, // for the owner, with a directory for each site, and one for all, whose name can be no domain
	{customDir + "/all", 0o755},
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
	if err := a.hardenKernel(); err != nil {
		slog.Error("settings of the kernel that keep sites apart are not in place", "error", err)
		p("Warning: could not change settings of the kernel that keep sites apart: " + err.Error())
	}
	a.GuardSites()
	for _, problem := range a.guardProblems() {
		p("Warning: " + problem.What)
	}
	if lost, err := a.lostProxies(); err != nil {
		return err
	} else if len(lost) > 0 {
		p("Warning: nginx may use no name server of /etc/resolv.conf, so the proxies to a name do not work: " + strings.Join(lost, ", "))
	}
	files, err := a.nginxBaseFiles()
	if err != nil {
		return err
	}
	c, err := a.newChange(nginxMarker, files...)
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
func (a *Agent) nginxBaseFiles() ([]file, error) {
	resolvers, err := a.resolvers()
	if err == nil && len(resolvers) == 0 { // maybe for a moment only, so nginx goes on with those that it has
		resolvers, err = a.presentResolvers()
	}
	if err != nil {
		return nil, err
	}
	if len(resolvers) == 0 {
		// That of systemd-resolved, whose /etc/resolv.conf can be missing while the server starts. nginx does not mind one
		// that never answers, and proxyProblem says so.
		resolvers = []string{"127.0.0.53"}
	}
	return append(cloudflareFiles(a.cloudflare()),
		file{path: nginxConf, mode: 0o644, data: render("nginx.conf", map[string]any{
			"LogDir": nginxLogDir, "VhostDir": vhostDir, "Resolvers": resolvers, "CloudflareRanges": cloudflareRanges,
		})},
		file{path: nginxDropIn, mode: 0o644, data: render("nginx.service", map[string]any{"Conf": nginxConf})},
	), nil
}

// restartNginx makes nginx use another unit as well. The caller has tested the files.
func (a *Agent) restartNginx(ctx context.Context) error {
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := a.nginxComesBack(ctx); err != nil {
		return err
	}
	return a.systemctl(ctx, "restart", nginxService)
}

// nginxComesBack finds out what a test of the files does not notice and what would keep nginx from
// coming back from a restart. Both have to come right before every restart of an nginx that runs,
// under changeLock: systemd stops it first, and without it nobody reaches any site or the panel. An
// nginx that runs, be it with old files, is better than none.
func (a *Agent) nginxComesBack(ctx context.Context) error {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--property=Environment", nginxService}})
	if err != nil {
		return rpc.Failed("cannot ask systemd about nginx", withStderr(err))
	}
	for line := range strings.Lines(res.Stdout) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "Environment="); ok && !slices.Contains(strings.Fields(value), "CONFFILE="+nginxConf) {
			return rpc.Failed("nginx was not restarted, because systemd would start it with other files than those of the panel. Look at "+nginxDropIn+", and then run: sudo systemctl daemon-reload", nil)
		}
	}
	workers, err := a.nginxWorkers()
	if err != nil || len(workers) == 0 {
		return err
	}
	// Only a reload tells whether another program has one of the ports. Whatever else nginx says is no
	// matter: after an upgrade, the program that runs may not know what the new one knows.
	_, err = a.watchReload(ctx)
	if refused, ok := errors.AsType[*refusedError](err); ok && refused.port {
		// nginx itself has the port if somebody has changed the address in a "listen" of his own.
		return rpc.Failed(plain(err)+". If nginx itself has this port, with another address, only a restart helps: sudo systemctl restart nginx. This shows whose it is: sudo ss -tulnp", refused)
	}
	if err != nil {
		slog.Warn("nginx does not reload before its restart", "error", err)
	}
	return ctx.Err()
}

// commitNginxBase writes the files of c and has nginx read them with reread. If
// that fails, the previous ones come back, which nginx reads again if it was active: a
// package or logrotate can reload it at any time, also while the new files are there. It is
// only restarted if it may have the new unit and accepts the previous files.
func (a *Agent) commitNginxBase(ctx context.Context, c *change, active bool, reread func(context.Context) error, finish func() error) error {
	return c.commit(func() error {
		if err := a.testNginx(ctx); err != nil {
			return err
		}
		return reread(ctx)
	}, finish, func(ctx context.Context, restore func() error) error {
		err := restore()
		if !active {
			return err
		}
		if !c.changed(nginxDropIn) {
			return errors.Join(err, a.afterUndo(c.workers, c.failed, a.reloadNginx(ctx)))
		}
		if _, never := errors.AsType[*refusedError](c.failed); never {
			return errors.Join(err, a.systemctl(ctx, "daemon-reload"), a.afterUndo(c.workers, c.failed, a.reloadNginx(ctx)))
		}
		if unit, unknown := a.unitState(ctx, nginxService); unknown == nil && unit.stopped() {
			// There is nothing to lose, whatever the previous unit starts nginx with.
			return errors.Join(err, a.systemctl(ctx, "daemon-reload"), a.systemctl(ctx, "restart", nginxService))
		}
		if refused := a.testNginx(ctx); refused != nil {
			return errors.Join(err, a.systemctl(ctx, "daemon-reload"), refused)
		}
		return errors.Join(err, a.restartNginx(ctx))
	})
}

// resolverLine is the one of nginx.conf with the name servers that nginx asks.
var resolverLine = regexp.MustCompile(`(?m)^ *resolver .*$`)

// presentResolvers returns the name servers that nginx.conf has now, as far as they are addresses.
func (a *Agent) presentResolvers() ([]string, error) {
	conf, err := os.ReadFile(a.at(nginxConf))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var present []netip.Addr
	for _, word := range strings.Fields(strings.TrimSuffix(string(resolverLine.Find(conf)), ";")) {
		if ip, err := netip.ParseAddr(strings.Trim(word, "[]")); err == nil {
			present = append(present, ip)
		}
	}
	return forNginx(present), nil
}

// asksOthers reports whether nginx has to ask other name servers than those that it has, see nginxBaseFiles.
func (a *Agent) asksOthers() (bool, error) {
	conf, err := os.ReadFile(a.at(nginxConf))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // the server is not set up yet
	}
	if err != nil {
		return false, err
	}
	files, err := a.nginxBaseFiles()
	if err != nil {
		return false, err
	}
	wanted := files[slices.IndexFunc(files, func(f file) bool { return f.path == nginxConf })]
	return !bytes.Equal(resolverLine.Find(conf), resolverLine.Find(wanted.data)), nil
}

// renewResolvers has nginx ask the name servers of /etc/resolv.conf if it asks others, so that whatever is said about the
// target of a proxy is true for nginx as well. The caller has changeLock.
func (a *Agent) renewResolvers(ctx context.Context) error {
	if others, err := a.asksOthers(); err != nil || !others {
		return err
	}
	files, err := a.nginxBaseFiles()
	if err != nil {
		return err
	}
	_, err = a.changeNginxServer(ctx, files)
	return err
}

// notForNginx reports whether nginx cannot ask a name server. It does not know zones, as in fd00::1%eth0.
func notForNginx(server netip.Addr) bool { return Unreachable(server) || server.Zone() != "" }

// resolvers returns the name servers of the system in the notation of nginx,
// without those that it cannot reach.
func (a *Agent) resolvers() ([]string, error) {
	found, err := NameServers(a.at("/etc/resolv.conf"))
	return forNginx(found), err
}

func forNginx(found []netip.Addr) (servers []string) {
	for _, ip := range found {
		switch {
		case notForNginx(ip):
		case ip.Is6():
			servers = append(servers, "["+ip.String()+"]")
		default:
			servers = append(servers, ip.String())
		}
	}
	return servers
}
