package agent

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Each certificate that nginx uses is one file of the panel in tlsDir, with the
// key in it. Those of Let's Encrypt are copies of what certbot has below
// /etc/letsencrypt. If nginx read that directly, a renewal would change the files
// under a running nginx as two files that do not match for a moment, untested and
// with no way back. A copy is replaced at once, after a test, together with the
// virtual host that refers to it, and the previous one comes back if nginx
// refuses it. The price is that somebody has to copy: certbot's hook does, see
// CertRenewed, and if that fails the loop, see KeepCertificates.
//
// Two locks order all this. Both are files, because the hook and the commands of
// root are other processes:
//
//   - changeLock is held while the files of a site or of the panel change. The
//     operations on sites hold it from beginning to end, except for deleting and
//     restoring one, see backup.go for these and for the locks of backups. Who has to
//     wait for minutes gives it back meanwhile, see onceFree.
//   - certbotLock is held while DNS is checked and certbot runs. That can take
//     minutes, so the loop does it without changeLock.
//
// Who needs both takes changeLock first. The loop gives certbotLock back before it
// takes changeLock.

const (
	// PanelCertificate has the certificate of the panel and its key.
	PanelCertificate = tlsDir + "/panel/certificate.pem"

	changeLock  = "/run/simple-panel-agent.lock"
	certbotLock = "/run/simple-panel-certbot.lock"

	// checkEvery is how often the agent looks for certificates that are missing.
	checkEvery = 15 * time.Minute
	firstCheck = 10 * time.Second // after the start

	// Operations wait this long for the locks.
	changeLockWait = 2 * time.Minute
	issueLockWait  = 5 * time.Minute  // for certbotLock, if the user has asked for a certificate
	applyLockWait  = 15 * time.Second // the same after a change of the site
)

// lockPoll is how often a lock is tried. Tests replace it.
var lockPoll = 50 * time.Millisecond

func letsencryptPath(domain ident.Domain) string {
	return filepath.Join(tlsDir, domain.String(), "letsencrypt.pem")
}

func customPath(domain ident.Domain) string {
	return filepath.Join(tlsDir, domain.String(), "custom.pem")
}

// tlsMarker is the name of the marker for a change of certificates. It has a
// character that no domain has, and is not that of the site, whose own marker
// says that the site has to be applied again.
func tlsMarker(domain ident.Domain) string { return "tls:" + domain.String() }

const panelMarker = "tls:panel"

// acquire takes a lock that other processes may have. It is free again when
// release is called, or when the process ends.
func (a *Agent) acquire(ctx context.Context, path string) (release func(), err error) {
	return a.acquireAs(ctx, path, syscall.LOCK_EX)
}

// acquireAs is acquire for an exclusive or shared lock: syscall.LOCK_EX or LOCK_SH.
func (a *Agent) acquireAs(ctx context.Context, path string, how int) (release func(), err error) {
	f, err := os.OpenFile(a.at(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}

func (a *Agent) acquireWithin(ctx context.Context, path string, limit time.Duration) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return a.acquire(ctx, path)
}

// exclusively makes an operation hold changeLock. If the client leaves before the
// operation has it, nothing happens.
func exclusively[Req, Resp any](a *Agent, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return exclusivelyWithin(a, changeLockWait, h)
}

// exclusivelyWithin is exclusively for an operation that cannot wait as long.
func exclusivelyWithin[Req, Resp any](a *Agent, wait time.Duration, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return func(ctx context.Context, req Req, p rpc.Progress) (Resp, error) {
		var none Resp
		waiting, begin := rpc.Waiting(ctx)
		release, err := a.acquireWithin(waiting, changeLock, wait)
		if err == nil {
			defer release()
		}
		if gone := begin(); gone != nil {
			return none, gone
		}
		if err != nil {
			return none, rpc.Failed("another command is changing this server, try again in a moment", err)
		}
		return h(ctx, req, p)
	}
}

// occupied is what an operation returns that has changed nothing yet, because something else
// is at work that can take minutes, such as another package manager. See onceFree.
type occupied struct{ error }

func (o occupied) Unwrap() error { return o.error }

// onceFree is exclusively for an operation that can return occupied. changeLock is free while
// wait waits. Then the operation begins again with all of its checks, because everything may
// have changed meanwhile. After limit, the error in occupied is the result. If the client
// leaves during the wait, nothing happens.
func onceFree[Req, Resp any](a *Agent, limit time.Duration, wait func(context.Context) error, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return func(ctx context.Context, req Req, p rpc.Progress) (Resp, error) {
		waiting, begin := rpc.Waiting(ctx)
		waiting, cancel := context.WithTimeout(waiting, limit)
		defer cancel()
		said := map[string]bool{}
		once := func(line string) { // every attempt says the same
			if !said[line] {
				said[line] = true
				p(line)
			}
		}
		for {
			resp, err := exclusively(a, h)(ctx, req, once)
			busy, ok := errors.AsType[occupied](err)
			if !ok {
				return resp, err
			}
			if wait(waiting) != nil || waiting.Err() != nil {
				if gone := begin(); gone != nil {
					return resp, gone
				}
				return resp, busy.error
			}
		}
	}
}

// certificateUse is how a virtual host uses certificates.
type certificateUse struct {
	path     string
	trusted  bool // by browsers, for the domain
	redirect bool // from http to https; only if it is trusted for all names
}

func sourceOf(path string) string {
	switch filepath.Base(path) {
	case "letsencrypt.pem":
		return api.TLSLetsEncrypt
	case "custom.pem":
		return api.TLSCustom
	}
	return api.TLSSelfSigned
}

// loadCertificate returns the certificate in a file, or nil if nginx could not use
// it. One of fresh, which are about to be written, counts instead of the file.
func (a *Agent) loadCertificate(path string, fresh ...file) *x509.Certificate {
	if i := slices.IndexFunc(fresh, func(f file) bool { return f.path == path }); i >= 0 {
		return leafOf(fresh[i].data)
	}
	data, err := os.ReadFile(a.at(path))
	if err != nil {
		return nil
	}
	return leafOf(data)
}

// chooseCertificate returns what a site is to use. If the certificate for its mode
// is missing, that is the self-signed one, which always exists. An expired one
// stays in use, because a self-signed one would be no better.
func (a *Agent) chooseCertificate(spec api.SiteSpec, fresh ...file) certificateUse {
	path := ""
	switch spec.TLS.Mode {
	case api.TLSLetsEncrypt:
		path = letsencryptPath(spec.Domain)
	case api.TLSCustom:
		path = customPath(spec.Domain)
	}
	if path != "" {
		if cert := a.loadCertificate(path, fresh...); cert != nil && cert.VerifyHostname(spec.Domain.String()) == nil {
			trusted := !isSelfSigned(cert) && a.now().Before(cert.NotAfter)
			return certificateUse{path, trusted, trusted && len(uncovered(cert, siteNames(spec))) == 0}
		}
	}
	return certificateUse{path: certificatePath(spec.Domain)}
}

// uncovered returns those of names that a certificate is not for.
func uncovered(cert *x509.Certificate, names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return cert.VerifyHostname(name) == nil })
}

// usedCertificate returns what the virtual host on the disk uses, if it is the one
// for this spec apart from that. The two may differ for a while from what
// chooseCertificate returns, for example after a certificate has expired.
func (a *Agent) usedCertificate(spec api.SiteSpec) (use certificateUse, ok bool) {
	present, err := os.ReadFile(a.at(vhostPath(spec.Domain)))
	if err != nil {
		return use, false
	}
	for _, path := range []string{certificatePath(spec.Domain), letsencryptPath(spec.Domain), customPath(spec.Domain)} {
		for _, use := range []certificateUse{{path: path}, {path, true, false}, {path, true, true}} {
			if string(vhostFile(spec, use).data) == string(present) {
				return use, a.loadCertificate(path) != nil
			}
		}
	}
	return use, false
}

// useCertificates writes files, such as a new certificate, and has nginx use what
// is right for the site then. The caller has changeLock.
func (a *Agent) useCertificates(ctx context.Context, spec api.SiteSpec, files ...file) error {
	files = append(slices.Clone(files), vhostFile(spec, a.chooseCertificate(spec, files...)))
	return a.changeNginx(ctx, tlsMarker(spec.Domain), files...)
}

// changeNginx writes files that nginx reads. Either it uses them, or the previous
// ones come back.
func (a *Agent) changeNginx(ctx context.Context, marker string, files ...file) error {
	c, err := a.newChange(marker, files...)
	if err != nil || !c.pending() {
		return err
	}
	reloaded := false
	return c.commit(func() error {
		if err := a.testNginx(ctx); err != nil {
			return err
		}
		reloaded = true
		if err := a.reloadNginx(ctx); err != nil {
			return rpc.Failed("nginx does not reload", err)
		}
		return nil
	}, func() error { return nil }, func(ctx context.Context, restore func() error) error {
		err := restore()
		if reloaded {
			// nginx may have read the new files in spite of the failure.
			err = errors.Join(err, a.reloadNginx(ctx))
		}
		return err
	})
}

// certified is something that gets certificates from Let's Encrypt: a site or the
// panel.
type certified struct {
	domain ident.Domain
	names  []string      // the domain first
	site   *api.SiteSpec // nil for the panel
}

func (c certified) path() string {
	if c.site == nil {
		return PanelCertificate
	}
	return letsencryptPath(c.domain)
}

// findCertified returns what gets certificates for a domain, or nil.
func (a *Agent) findCertified(domain ident.Domain) (*certified, error) {
	setup, err := a.panelSetup()
	if err != nil {
		return nil, err
	}
	if setup.Domain == domain {
		return &certified{domain: domain, names: []string{domain.String()}}, nil
	}
	if len(domain.String()) > maxDomain {
		return nil, nil
	}
	spec, err := a.loadSpec(specPath(domain))
	if err != nil || spec == nil || spec.TLS.Mode != api.TLSLetsEncrypt {
		return nil, err
	}
	return &certified{domain: domain, names: siteNames(*spec), site: spec}, nil
}

// allCertified returns the domains of the panel and of all sites, except for those
// that only ever have a self-signed certificate.
func (a *Agent) allCertified() ([]ident.Domain, error) {
	var domains []ident.Domain
	if setup, err := a.panelSetup(); err != nil {
		slog.Error("certificates: cannot read the domain of the panel", "error", err)
	} else if setup.Domain != (ident.Domain{}) {
		// While the setup runs, nothing answers for the domain yet.
		if ok, err := a.exists(PanelVhost); err != nil {
			return nil, err
		} else if ok {
			domains = append(domains, setup.Domain)
		}
	}
	specs, err := filepath.Glob(a.at(filepath.Join(specDir, "*.json")))
	if err != nil {
		return nil, err
	}
	for _, path := range specs {
		spec, err := a.loadSpec(filepath.Join(specDir, filepath.Base(path)))
		if err != nil {
			slog.Error("certificates: cannot read a site", "error", err)
		} else if spec != nil && (spec.TLS.Mode == api.TLSLetsEncrypt || spec.TLS.Mode == api.TLSCustom) {
			domains = append(domains, spec.Domain)
		}
	}
	return domains, nil
}

// trusted returns the certificate that c has from Let's Encrypt, or nil.
func (a *Agent) trusted(c certified) *x509.Certificate {
	cert := a.loadCertificate(c.path())
	if cert == nil || isSelfSigned(cert) || cert.VerifyHostname(c.domain.String()) != nil {
		return nil
	}
	return cert
}

// renewed returns the certificate that certbot has for a domain as a file for
// nginx, or nil if it has none that can be used.
func (a *Agent) renewed(domain ident.Domain) ([]byte, error) {
	if l, err := a.readLineage(domain); err != nil || !l.exists {
		return nil, err
	}
	var data []byte
	for _, name := range []string{"fullchain.pem", "privkey.pem"} {
		part, err := os.ReadFile(a.at(letsencryptDir + "/live/" + lineageName(domain) + "/" + name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		data = append(data, part...)
	}
	// They do not match while certbot replaces them.
	if cert := leafOf(data); cert == nil || cert.VerifyHostname(domain.String()) != nil {
		return nil, nil
	}
	return data, nil
}

// newerCertificate reports whether nginx has yet to be told about a certificate of
// c. If certbot has a new one, it returns that.
func (a *Agent) newerCertificate(c certified) (fresh []file, due bool, err error) {
	data, err := a.renewed(c.domain)
	if err != nil {
		return nil, false, err
	}
	if data != nil {
		f := file{path: c.path(), data: data, mode: 0o600}
		if wrong, err := a.check(f); err != nil {
			return nil, false, err
		} else if wrong != "" {
			return []file{f}, true, nil
		}
	}
	marker := panelMarker
	if c.site != nil {
		marker = tlsMarker(c.domain)
	}
	if kind, err := a.unfinished(marker); err != nil || kind != "" {
		return nil, kind != "", err
	}
	if c.site == nil {
		return nil, false, nil
	}
	return nil, a.usesAnother(*c.site), nil
}

// usesAnother reports whether the virtual host has yet to follow chooseCertificate.
// Whoever has changed it by hand keeps it until the site is applied.
func (a *Agent) usesAnother(spec api.SiteSpec) bool {
	use, ok := a.usedCertificate(spec)
	// Not everything about the certificate makes a difference for every site.
	return ok && string(vhostFile(spec, use).data) != string(vhostFile(spec, a.chooseCertificate(spec)).data)
}

// correctUse has nginx use an uploaded certificate as it is right by now: an
// expired one ends the redirect.
func (a *Agent) correctUse(ctx context.Context, domain ident.Domain) error {
	// find returns the site if there is something to do.
	find := func() (*api.SiteSpec, error) {
		spec, err := a.loadSpec(specPath(domain))
		if err != nil || spec == nil || spec.TLS.Mode != api.TLSCustom {
			return nil, err
		}
		if kind, err := a.unfinished(domain.String()); err != nil || kind != "" {
			return nil, err // that has to be repeated first, and corrects this as well
		}
		kind, err := a.unfinished(tlsMarker(domain))
		if err != nil || kind == "" && !a.usesAnother(*spec) {
			return nil, err
		}
		return spec, nil
	}
	if spec, err := find(); err != nil || spec == nil {
		return err
	}
	release, err := a.acquire(ctx, changeLock)
	if err != nil {
		return err
	}
	defer release()
	defer a.begin(domain)()
	spec, err := find()
	if err != nil || spec == nil {
		return err
	}
	return a.useCertificates(ctx, *spec)
}

var errInterrupted = errors.New("the last change of the site was interrupted, apply it again first")

// useRenewed makes nginx use the certificate that certbot has for a domain, if it
// does not yet. locked says whether the caller has changeLock.
func (a *Agent) useRenewed(ctx context.Context, domain ident.Domain, locked bool) error {
	c, err := a.findCertified(domain)
	if err != nil || c == nil {
		return err
	}
	if !locked {
		// Without the lock this is only good for not taking it in vain.
		if _, due, err := a.newerCertificate(*c); err != nil || !due {
			return err
		}
		release, err := a.acquire(ctx, changeLock)
		if err != nil {
			return err
		}
		defer release()
		defer a.begin(domain)()
		if c, err = a.findCertified(domain); err != nil || c == nil {
			return err
		}
	}
	fresh, due, err := a.newerCertificate(*c)
	if err != nil || !due {
		return err
	}
	if c.site == nil {
		if fresh == nil { // nginx may not have read the present one
			data, err := os.ReadFile(a.at(PanelCertificate))
			if err != nil {
				return err
			}
			fresh = []file{{path: PanelCertificate, data: data, mode: 0o600}}
		}
		return a.changeNginx(ctx, panelMarker, fresh...)
	}
	if kind, err := a.unfinished(domain.String()); err != nil || kind != "" {
		return errors.Join(err, errInterrupted)
	}
	return a.useCertificates(ctx, *c.site, fresh...)
}

// CertRenewed is what "simple-panel hook cert-renewed" does, which certbot calls
// after each renewal. lineage is the directory of the certificate. It waits until
// no operation changes the server. If ctx ends first, nothing is lost: the loop
// of the agent finds the certificate within checkEvery.
func (a *Agent) CertRenewed(ctx context.Context, lineage string) error {
	name, ok := strings.CutPrefix(filepath.Base(lineage), lineagePrefix)
	if !ok {
		return nil // a certificate of somebody else
	}
	domain, err := ident.ParseDomain(name)
	if err != nil {
		return nil
	}
	return a.useRenewed(ctx, domain, false)
}

// otherServer is a reason of missing. certbot itself would see none to replace the
// certificate then.
const otherServer = "another ACME server was chosen"

// missing says why c needs another certificate than cert, or "". names are those
// that it could have.
func (a *Agent) missing(c certified, cert *x509.Certificate, names []string, server string) (reason string, err error) {
	if cert == nil {
		return "there is none yet", nil
	}
	if left := cert.NotAfter.Sub(a.now()); left < cert.NotAfter.Sub(cert.NotBefore)/4 {
		// certbot renews when a third is left.
		return "the present one was not renewed in time", nil
	}
	if left := uncovered(cert, names); len(left) > 0 {
		return "the present one lacks " + listNames(left), nil
	}
	l, err := a.readLineage(c.domain)
	if err != nil || !l.exists {
		return "", err // it is not from certbot
	}
	if slices.ContainsFunc(cert.DNSNames, func(name string) bool { return !slices.Contains(c.names, name) }) {
		return "the present one has a name that was removed", nil // and one day cannot be renewed
	}
	if l.server != server {
		return otherServer, nil
	}
	return "", nil
}

// occasion is why somebody looks after a certificate.
type occasion int

const (
	askedFor  occasion = iota // by the user, who also wants to know where the names lead now
	afterward                 // after a change, which matters only if something is missing now
	byItself                  // by the loop, which also waits longer after each failure
)

// order checks the names of c and gets a certificate, if one is missing and can be
// had. If one is missing and none was ordered, obstacle says why. The caller has
// certbotLock.
func (a *Agent) order(ctx context.Context, c certified, when occasion, p rpc.Progress) (ordered bool, obstacle string, err error) {
	if len(c.domain.String()) > maxCertifiedName {
		return false, "The name " + c.domain.String() + " is too long for certbot.", nil
	}
	r, err := a.loadRecord(c.domain)
	if err != nil {
		return false, "", err
	}
	server, err := a.acmeServer()
	if err != nil {
		return false, "", err
	}
	cert := a.trusted(c)
	if when != askedFor {
		if reason, err := a.missing(c, cert, c.names, server); err != nil || reason == "" {
			return false, "", err
		}
	}

	p("Checking where the names lead")
	if r.Names, err = a.inspectNames(ctx, c.names); err != nil {
		return false, "", err
	}
	r.Checked = a.now()
	if when != askedFor {
		for i := range r.Names {
			refused, ok := r.Refused[r.Names[i].Name]
			if ok && r.Names[i].Problem == "" && a.now().Sub(refused.At) < refusedFor {
				r.Names[i].Problem = strings.TrimSuffix(refused.Reason, ".")
				r.Names[i].Advice = "The panel tries this name once a day by itself. If you have found the reason, check and order now."
			}
		}
	}
	if err := a.saveRecord(c.domain, r); err != nil {
		return false, "", err
	}
	var names []string
	for i, check := range r.Names {
		switch {
		case check.Problem == "":
			names = append(names, check.Name)
		case i == 0:
			return false, check.Problem + ".", nil
		case check.Unsure && cert != nil && cert.VerifyHostname(check.Name) == nil:
			// An order now would take it out of the certificate.
			return false, check.Problem + ".", nil
		}
	}
	reason, err := a.missing(c, cert, names, server)
	if err != nil || reason == "" {
		return false, "", err
	}
	if until := blockedUntil(r.recent(a.now()), maxFailures); !until.IsZero() {
		return false, fmt.Sprintf("%d orders have failed within an hour. The next one is possible at %s. The last one: %s", maxFailures, until.UTC().Format("15:04 UTC"), r.Error), nil
	}
	all, err := a.serverAttempts()
	if err != nil {
		return false, "", err
	}
	if until := blockedUntil(all, maxServerFailures); !until.IsZero() {
		return false, fmt.Sprintf("%d orders of this server have failed within an hour. The next one is possible at %s.", maxServerFailures, until.UTC().Format("15:04 UTC")), nil
	}
	if until := r.nextByItself(a.now()); when == byItself && !until.IsZero() {
		return false, "The last order failed. The next one is at " + until.UTC().Format("15:04 UTC") + ".", nil
	}

	setup, err := a.panelSetup()
	if err != nil {
		return false, "", err
	}
	for _, check := range r.Names {
		if check.Warning != "" {
			p(check.Warning)
		}
	}
	p("Ordering a certificate from Let's Encrypt for " + strings.Join(names, ", "))
	// It counts from now on: the agent may be killed before it knows the end.
	before := *r
	r.Attempts = append(r.recent(a.now()), a.now())
	r.Failures++
	r.Error = "The order was cut off."
	if err := a.saveRecord(c.domain, r); err != nil {
		return false, "", err
	}
	a.toJournal(ctx, certbotLog, fmt.Sprintf("Ordering a certificate for %s, because %s.", strings.Join(names, " "), reason))
	err = a.runCertbot(ctx, c.domain, names, server, setup.Email, cert != nil && reason == otherServer)
	var failure *orderError
	switch {
	case err == nil:
		r.Attempts, r.Failures, r.Error = before.Attempts, 0, ""
		maps.DeleteFunc(r.Refused, func(name string, _ refusedName) bool {
			return slices.Contains(names, name) || !slices.Contains(c.names, name)
		})
	case errors.As(err, &failure) && failure.free:
		r.Attempts, r.Failures, r.Error = before.Attempts, before.Failures, before.Error
	case errors.As(err, &failure):
		r.Error = failure.message
		// If the domain itself is refused, the aliases hardly are the reason.
		if _, main := failure.names[c.names[0]]; !main {
			for name, reason := range failure.names {
				if r.Refused == nil {
					r.Refused = map[string]refusedName{}
				}
				r.Refused[name] = refusedName{a.now(), reason}
			}
		}
	default:
		r.Error = "certbot could not be run."
	}
	if saveErr := a.saveRecord(c.domain, r); saveErr != nil {
		return err == nil, "", errors.Join(err, saveErr)
	}
	if failure != nil {
		return false, failure.message, nil
	}
	return err == nil, "", err
}

var errCertbotBusy = errors.New("another certificate is being ordered")

const certbotBusy = "Another certificate is being ordered right now. This one follows."

// certify gets a certificate for a domain if one is missing and can be had, and
// has nginx use it. complete reports whether every name is covered; otherwise
// message says what is in the way. locked says whether the caller has changeLock,
// and wait how long this may wait for certbotLock.
func (a *Agent) certify(ctx context.Context, domain ident.Domain, when occasion, locked bool, wait time.Duration, p rpc.Progress) (complete bool, message string, err error) {
	complete, message, err = a.certifyUnlessBusy(ctx, domain, when, locked, wait, p)
	if errors.Is(err, errCertbotBusy) {
		return false, certbotBusy, nil
	}
	return complete, message, err
}

// certifyUnlessBusy is certify, but returns errCertbotBusy if it has not got certbotLock.
func (a *Agent) certifyUnlessBusy(ctx context.Context, domain ident.Domain, when occasion, locked bool, wait time.Duration, p rpc.Progress) (complete bool, message string, err error) {
	if err := a.useRenewed(ctx, domain, locked); err != nil {
		return false, "", err
	}
	release, err := a.acquireWithin(ctx, certbotLock, wait)
	if err != nil {
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
		return false, "", errCertbotBusy
	}
	var c *certified
	ordered, obstacle, err := func() (bool, string, error) {
		defer release()
		// The site may have been deleted while this waited. From here on its deletion
		// leaves the certificate and the record to the loop, see sweep.
		if c, err = a.findCertified(domain); err != nil || c == nil {
			return false, "", err
		}
		if c.site != nil {
			if kind, err := a.unfinished(domain.String()); err != nil || kind != "" {
				return false, "", errors.Join(err, errInterrupted)
			}
		}
		return a.order(ctx, *c, when, p)
	}()
	if err != nil || c == nil {
		return false, "", err
	}
	if ordered {
		if err := a.useRenewed(ctx, domain, locked); err != nil {
			return false, "", fmt.Errorf("the certificate has arrived but cannot be used yet: %w", err)
		}
	}
	return a.describe(*c, obstacle)
}

// describe says how far c has got.
func (a *Agent) describe(c certified, obstacle string) (complete bool, message string, err error) {
	cert := a.trusted(c)
	if cert == nil {
		if obstacle == "" {
			obstacle = "certbot has reported success, but there is no certificate."
		}
		return false, obstacle, nil
	}
	left := uncovered(cert, c.names)
	covered := slices.DeleteFunc(slices.Clone(c.names), func(name string) bool { return slices.Contains(left, name) })
	message = "The certificate of Let's Encrypt covers " + strings.Join(covered, ", ") + "."
	if obstacle != "" {
		return false, message + " " + obstacle, nil
	}
	if len(left) == 0 {
		return true, message, nil
	}
	r, err := a.loadRecord(c.domain)
	if err != nil {
		return false, "", err
	}
	for _, check := range r.Names {
		if check.Problem != "" && slices.Contains(left, check.Name) {
			message += " " + check.Problem + "."
		}
	}
	return false, message, nil
}

const followsByItself = "The panel checks this every 15 minutes and orders the certificate by itself."

// certifyApplied follows up on a change of a site. A certificate never makes that
// fail: the site has another one.
func (a *Agent) certifyApplied(ctx context.Context, spec api.SiteSpec, p rpc.Progress) {
	// An earlier change of certificates may have been cut off.
	if kind, err := a.unfinished(tlsMarker(spec.Domain)); err == nil && kind != "" {
		if err := a.useCertificates(ctx, spec); err != nil {
			slog.Error("cannot repeat the change of certificates", "site", spec.Domain.String(), "error", err)
		}
	}
	if spec.TLS.Mode != api.TLSLetsEncrypt {
		return
	}
	complete, message, err := a.certify(ctx, spec.Domain, afterward, true, applyLockWait, p)
	switch {
	case err != nil:
		slog.Error("no certificate", "site", spec.Domain.String(), "error", err)
		p("There is no new certificate: " + reason(err) + ". The site works with the one it has.")
		p(followsByItself)
	case complete:
		p(message)
	default:
		if a.trusted(certified{domain: spec.Domain, site: &spec}) == nil {
			p("There is no certificate from Let's Encrypt yet, so the site has a self-signed one.")
		}
		p(message)
		p(followsByItself)
	}
}

// reason is what a user may read of an error.
func reason(err error) string {
	var reported *rpc.Error
	var refused *orderError
	switch {
	case errors.As(err, &reported):
		return reported.Message
	case errors.As(err, &refused):
		return refused.message
	case errors.Is(err, errInterrupted):
		return errInterrupted.Error()
	}
	return "the reason is in the log of the agent"
}

// issueTLS implements api.OpTLSIssue.
func (a *Agent) issueTLS(ctx context.Context, ref api.SiteRef, p rpc.Progress) (struct{}, error) {
	return onceFree(a, issueLockWait, func(ctx context.Context) error {
		release, err := a.acquire(ctx, certbotLock)
		if err == nil {
			release() // changeLock comes first
		}
		return err
	}, a.orderTLS)(ctx, ref, p)
}

// orderTLS is issueTLS for a caller with changeLock. It does not wait for certbotLock.
func (a *Agent) orderTLS(ctx context.Context, ref api.SiteRef, p rpc.Progress) (struct{}, error) {
	name := ref.Domain.String()
	if len(name) > maxDomain {
		return struct{}{}, rpc.Conflict("there is no site " + name)
	}
	spec, err := a.loadSpec(specPath(ref.Domain))
	switch {
	case err != nil:
		return struct{}{}, err
	case spec == nil:
		return struct{}{}, rpc.Conflict("there is no site " + name)
	case spec.TLS.Mode != api.TLSLetsEncrypt:
		return struct{}{}, rpc.Conflict(name + " does not use Let's Encrypt")
	}
	if err := a.checkRestored(ctx, ref.Domain); err != nil {
		return struct{}{}, err
	}
	defer a.begin(ref.Domain)()
	complete, message, err := a.certifyUnlessBusy(ctx, ref.Domain, askedFor, true, lockPoll, p)
	if errors.Is(err, errCertbotBusy) {
		p("Waiting until another certificate is ordered")
		return struct{}{}, occupied{rpc.Conflict(certbotBusy)}
	}
	if err != nil {
		return struct{}{}, rpc.Failed("There is no new certificate: "+reason(err), err)
	}
	r, err := a.loadRecord(ref.Domain)
	if err != nil {
		return struct{}{}, err
	}
	cert := a.trusted(certified{domain: ref.Domain, site: spec})
	if !complete && (cert == nil || r.Error != "") {
		return struct{}{}, rpc.Conflict(message)
	}
	p(message)
	return struct{}{}, nil
}

// uploadTLS implements api.OpTLSUpload.
func (a *Agent) uploadTLS(ctx context.Context, req api.TLSUpload, p rpc.Progress) (api.TLSUploaded, error) {
	name := req.Domain.String()
	if len(name) > maxDomain {
		return api.TLSUploaded{}, rpc.Conflict("there is no site " + name)
	}
	spec, err := a.loadSpec(specPath(req.Domain))
	if err != nil {
		return api.TLSUploaded{}, err
	}
	if spec == nil {
		return api.TLSUploaded{}, rpc.Conflict("there is no site " + name)
	}
	if kind, err := a.unfinished(name); err != nil {
		return api.TLSUploaded{}, err
	} else if kind != "" {
		return api.TLSUploaded{}, rpc.Conflict(errInterrupted.Error())
	}
	if err := a.checkRestored(ctx, req.Domain); err != nil {
		return api.TLSUploaded{}, err
	}
	// The panel does not offer the form then. This is for a page that is still open.
	if blocked, err := a.uploadsBlocked(); err != nil {
		return api.TLSUploaded{}, err
	} else if blocked != "" {
		return api.TLSUploaded{}, rpc.Conflict(blocked)
	}
	up, refused := readCertificate(req.Certificate, req.Key, name, a.now())
	if refused != nil {
		return api.TLSUploaded{Field: refused.field, Refusal: refused.reason}, nil
	}
	defer a.begin(req.Domain)()
	spec.TLS.Mode = api.TLSCustom
	record, err := specFile(*spec)
	if err != nil {
		return api.TLSUploaded{}, err
	}
	p("Testing the certificate")
	if err := a.useCertificates(ctx, *spec, file{path: customPath(req.Domain), data: up.pem, mode: 0o600}, record); err != nil {
		return api.TLSUploaded{}, err
	}
	return api.TLSUploaded{Certificate: describeCertificate(api.TLSCustom, up.leaf)}, nil
}

// tlsStatus implements api.OpTLSStatus.
func (a *Agent) tlsStatus(_ context.Context, ref api.SiteRef, _ rpc.Progress) (api.TLSState, error) {
	var state api.TLSState
	if len(ref.Domain.String()) > maxDomain {
		return state, nil
	}
	spec, err := a.loadSpec(specPath(ref.Domain))
	if err != nil || spec == nil {
		return state, err
	}
	if state.UploadsBlocked, err = a.uploadsBlocked(); err != nil {
		return state, err
	}
	state.Mode = spec.TLS.Mode
	use, ok := a.usedCertificate(*spec)
	if !ok {
		use = a.chooseCertificate(*spec)
	}
	state.Redirect = use.redirect && spec.Enabled
	cert := a.loadCertificate(use.path)
	if cert != nil {
		described := describeCertificate(sourceOf(use.path), cert)
		state.Certificate = &described
	}
	if data, err := os.ReadFile(a.at(customPath(ref.Domain))); err == nil {
		if custom := leafOf(data); custom != nil {
			described := describeCertificate(api.TLSCustom, custom)
			state.Uploaded = &described
		}
		if use.path == customPath(ref.Domain) {
			state.Warnings = uploadWarnings(data, siteNames(*spec))
		}
	}
	r := new(certificateRecord)
	if spec.TLS.Mode == api.TLSLetsEncrypt {
		if r, err = a.loadRecord(ref.Domain); err != nil {
			return state, err
		}
		state.Checked, state.Error, state.Next = r.Checked, r.Error, r.nextByItself(a.now())
	}
	for _, name := range siteNames(*spec) {
		n := api.TLSName{Name: name, Covered: cert != nil && sourceOf(use.path) != api.TLSSelfSigned && cert.VerifyHostname(name) == nil}
		if i := slices.IndexFunc(r.Names, func(c nameCheck) bool { return c.Name == name }); i >= 0 {
			n.Problem, n.Advice, n.Warning = r.Names[i].Problem, r.Names[i].Advice, r.Names[i].Warning
		}
		state.Names = append(state.Names, n)
	}
	return state, nil
}

// KeepCertificates gets the certificates that are missing, until ctx ends. It
// runs next to the operations. They only have to wait for it while nginx is told
// about a new certificate, or if they need certbot as well.
func (a *Agent) KeepCertificates(ctx context.Context) {
	for wait := firstCheck; ; wait = checkEvery {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			a.tendCertificates(ctx)
		}
	}
}

// tendCertificates looks after all certificates once.
func (a *Agent) tendCertificates(ctx context.Context) {
	domains, err := a.allCertified()
	if err != nil {
		slog.Error("certificates: cannot list the sites", "error", err)
		return
	}
	for _, domain := range domains {
		if ctx.Err() != nil {
			return
		}
		a.tendCertificate(ctx, domain)
	}
	if err := a.sweep(ctx); err != nil && ctx.Err() == nil {
		slog.Error("certificates: cannot clean up after deleted sites", "error", err)
	}
}

func (a *Agent) tendCertificate(ctx context.Context, domain ident.Domain) {
	// It must not end the agent.
	defer func() {
		if v := recover(); v != nil {
			slog.Error("certificates: panic", "domain", domain.String(), "panic", v)
		}
	}()
	complete, message, err := a.keepCertificate(ctx, domain)
	switch {
	case ctx.Err() != nil:
		return
	case err != nil:
		message = err.Error()
	case complete:
		message = ""
	}
	// Only news.
	if a.said[domain] != message {
		if a.said[domain] = message; message != "" {
			slog.Warn("a certificate is missing or incomplete", "domain", domain.String(), "reason", message)
		}
	}
}

func (a *Agent) keepCertificate(ctx context.Context, domain ident.Domain) (complete bool, message string, err error) {
	if err := a.useRenewed(ctx, domain, false); err != nil {
		return false, "", err
	}
	c, err := a.findCertified(domain)
	if err != nil {
		return false, "", err
	}
	if c == nil {
		return true, "", a.correctUse(ctx, domain)
	}
	server, err := a.acmeServer()
	if err != nil {
		return false, "", err
	}
	if what, err := a.missing(*c, a.trusted(*c), c.names, server); err != nil || what == "" {
		return true, "", err
	}
	// Whoever waits for the lock gets it between two sites.
	time.Sleep(4 * lockPoll)
	return a.certify(ctx, domain, byItself, false, issueLockWait, func(string) {})
}

// sweep deletes what is left of sites that are gone, and of the previous domain of
// the panel: certificates of certbot, which it would try to renew for ever, and
// records whose attempts no longer count.
func (a *Agent) sweep(ctx context.Context) error {
	domains, err := a.recordedDomains()
	if err != nil {
		return err
	}
	paths, err := filepath.Glob(a.at(letsencryptDir + "/renewal/" + lineagePrefix + "*.conf"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), lineagePrefix), ".conf")
		if domain, err := ident.ParseDomain(name); err == nil && domain.String() == name && !slices.Contains(domains, domain) {
			domains = append(domains, domain)
		}
	}
	var errs []error
	for _, domain := range domains {
		if err := a.sweepDomain(ctx, domain); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", domain, err))
		}
	}
	return errors.Join(errs...)
}

func (a *Agent) sweepDomain(ctx context.Context, domain ident.Domain) error {
	if left, err := a.abandoned(domain); err != nil || !left {
		return err
	}
	release, err := a.acquire(ctx, changeLock)
	if err != nil {
		return err
	}
	defer release()
	if left, err := a.abandoned(domain); err != nil || !left {
		return err
	}
	return a.forgetCertificate(ctx, domain)
}

// abandoned reports whether something about a domain can be deleted that neither a
// site nor the panel needs.
func (a *Agent) abandoned(domain ident.Domain) (bool, error) {
	setup, err := a.panelSetup()
	if err != nil || setup.Domain == domain {
		return false, err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return false, err
	}
	// Also a site that was not completely created, or deleted.
	for _, acct := range accts.Users {
		if acct.Domain == domain {
			return false, nil
		}
	}
	if own, err := a.ownLineage(domain); err != nil || own {
		return own, err
	}
	if ok, err := a.exists(recordPath(domain)); err != nil || !ok {
		return false, err
	}
	r, err := a.loadRecord(domain)
	return err != nil || len(r.recent(a.now())) == 0, nil // what cannot be read counts for nothing
}

// ownLineage reports whether certbot has a certificate that the panel has ordered.
func (a *Agent) ownLineage(domain ident.Domain) (bool, error) {
	l, err := a.readLineage(domain)
	return l.exists && l.webroot == acmeDir, err
}

// forgetCertificate deletes what certbot and the agent have about a domain. Only
// the attempts stay as long as they count, or a site that is deleted and created
// again would start at zero. The caller has changeLock.
func (a *Agent) forgetCertificate(ctx context.Context, domain ident.Domain) error {
	release, err := a.acquireWithin(ctx, certbotLock, time.Second)
	if err != nil {
		return errors.New("certbot is at work")
	}
	defer release()
	r, err := a.loadRecord(domain)
	if err != nil {
		slog.Warn("certificates: the record of a site cannot be read and is deleted", "domain", domain.String(), "error", err)
		r = new(certificateRecord)
	}
	if attempts := r.recent(a.now()); len(attempts) > 0 {
		err = a.saveRecord(domain, &certificateRecord{Attempts: attempts, Error: r.Error})
	} else {
		err = a.remove(recordPath(domain))
	}
	if err != nil {
		return err
	}
	return a.deleteLineage(ctx, domain)
}

// certifyPanel gets a certificate for the domain of the panel, if there is one and
// it can be had. message says what came of it. The caller does not have changeLock.
func (a *Agent) certifyPanel(ctx context.Context, p rpc.Progress) (complete bool, message string, err error) {
	setup, err := a.panelSetup()
	if err != nil {
		return false, "", err
	}
	if setup.Domain == (ident.Domain{}) {
		return false, "The panel has no domain, and Let's Encrypt has no certificate for an address.", nil
	}
	return a.certify(ctx, setup.Domain, afterward, false, issueLockWait, p)
}

// CertifyPanel gets a certificate from Let's Encrypt for the domain in SetupPath,
// if that leads to this server. If not, message says why.
func CertifyPanel(ctx context.Context, r sysrun.Runner, p rpc.Progress) (complete bool, message string, err error) {
	return New(r).certifyPanel(ctx, p)
}

// Exclusively waits until no operation of the agent changes a site and calls
// change. None begins before that has returned.
func Exclusively(ctx context.Context, r sysrun.Runner, change func() error) error {
	release, err := New(r).acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return fmt.Errorf("wait for the agent, which is changing a site: %w", err)
	}
	defer release()
	return change()
}

// NameOwner returns the site that a name belongs to, or "".
func NameOwner(r sysrun.Runner, name ident.Domain) (site string, err error) {
	return New(r).nameOwner(name)
}

func (a *Agent) nameOwner(name ident.Domain) (string, error) {
	owner, _, err := a.ownerOf([]string{name.String()}, ident.Domain{})
	if err != nil || owner == (ident.Domain{}) {
		return "", err
	}
	return owner.String(), nil
}
