package agent

import (
	"bytes"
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
//   - changeLock is held while the files of a site or of the panel change. Deleting and
//     restoring a site hold it only for a part of the time, see backup.go for these and
//     for the locks of backups.
//   - certbotLock is held while DNS is checked and certbot runs. That can take
//     minutes, for which nobody holds changeLock: commands of root would have to wait.
//
// Only the clean-up after a deletion needs both. It takes changeLock first, and does not
// wait for certbotLock. Everybody else gives certbotLock back before he takes changeLock.

const (
	// PanelCertificate has the certificate of the panel and its key.
	PanelCertificate = tlsDir + "/panel/certificate.pem"

	certbotLock = "/run/simple-panel-certbot.lock"

	// checkEvery is how often the agent looks for certificates that are missing.
	checkEvery = 15 * time.Minute
	firstCheck = 10 * time.Second // after the start

	// Operations wait this long for certbotLock.
	issueLockWait = 5 * time.Minute  // if the user has asked for a certificate
	applyLockWait = 15 * time.Second // the same after a change of the site
)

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

// certificateUse is how a virtual host uses certificates.
type certificateUse struct {
	path    string
	trusted bool     // by browsers, for some of the names at least, for which http leads to https then
	plain   []string // the other names, which stay on http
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
		if cert := a.loadCertificate(path, fresh...); coversAny(cert, servedNames(spec)) {
			if isSelfSigned(cert) || !a.now().Before(cert.NotAfter) {
				return certificateUse{path: path}
			}
			return certificateUse{path, true, uncovered(cert, servedNames(spec))}
		}
	}
	return certificateUse{path: certificatePath(spec.Domain)}
}

// coversAny reports whether a certificate, which can be nil, is for one of these names at least. One that leads nowhere must not
// keep it from the others.
func coversAny(cert *x509.Certificate, names []string) bool {
	return cert != nil && len(uncovered(cert, names)) < len(names)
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
	for _, use := range a.certificateUses(spec) {
		if bytes.Equal(vhostFile(spec, use).data, present) {
			return use, a.loadCertificate(use.path) != nil
		}
	}
	return use, false
}

// useCertificates writes files, such as a new certificate, and has nginx use what
// is right for the site then. The caller has changeLock.
func (a *Agent) useCertificates(ctx context.Context, spec api.SiteSpec, files ...file) error {
	return a.changeNginx(ctx, tlsMarker(spec.Domain), append(slices.Clone(files), vhostFile(spec, a.chooseCertificate(spec, files...)))...)
}

// sitePaths are the certificates that a site can have.
func sitePaths(domain ident.Domain) []string {
	return []string{certificatePath(domain), letsencryptPath(domain), customPath(domain)}
}

// certificateUses are all that a virtual host of the panel can have for these settings. It is written together with the certificate, so
// it never knows another one than that on the disk.
func (a *Agent) certificateUses(spec api.SiteSpec) []certificateUse {
	var uses []certificateUse
	for _, path := range sitePaths(spec.Domain) {
		uses = append(uses, certificateUse{path: path})
		if cert := a.loadCertificate(path); coversAny(cert, servedNames(spec)) {
			uses = append(uses, certificateUse{path, true, uncovered(cert, servedNames(spec))})
		}
	}
	return uses
}

// changeNginx writes files that nginx reads. Either it uses them, or the previous
// ones come back.
func (a *Agent) changeNginx(ctx context.Context, marker string, files ...file) error {
	c, err := a.newChange(marker, files...)
	if err != nil || !c.pending() {
		return err
	}
	return c.commit(func() error {
		if err := a.testNginx(ctx); err != nil {
			return err
		}
		// Often nobody has asked for this. An nginx that somebody has stopped stays so, and
		// reads the files when it starts.
		if err := a.forgetNginx(ctx); err != nil {
			return rpc.Failed("nginx does not reload", err)
		}
		return nil
	}, func() error { return nil }, func(ctx context.Context, restore func() error) error {
		// nginx may have read the new files in spite of the failure, also without the
		// agent: a package or logrotate can reload it at any time.
		return errors.Join(restore(), a.afterUndo(c.workers, c.failed, a.forgetNginx(ctx)))
	})
}

// certified is something that gets certificates from Let's Encrypt: a site or the
// panel.
type certified struct {
	domain ident.Domain
	names  []string      // the domain first, of which each can be in a certificate without the others
	keeps  []string      // for prepareName: what the site is called if there is no certificate for the first of names. nil otherwise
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
	if len(domain.String()) > api.MaxSiteDomain {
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
	if !coversAny(cert, c.names) || isSelfSigned(cert) {
		return nil
	}
	return cert
}

// renewed returns the certificate that certbot has for c as a file for nginx, or nil if it has none that can be used.
func (a *Agent) renewed(c certified) ([]byte, error) {
	if l, err := a.readLineage(c.domain); err != nil || !l.exists {
		return nil, err
	}
	var data []byte
	for _, name := range []string{"fullchain.pem", "privkey.pem"} {
		part, err := os.ReadFile(a.at(letsencryptDir + "/live/" + lineageName(c.domain) + "/" + name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		data = append(data, part...)
	}
	// They do not match while certbot replaces them.
	if !coversAny(leafOf(data), c.names) {
		return nil, nil // the loop looks again
	}
	return data, nil
}

// newerCertificate reports whether nginx has yet to be told about a certificate of
// c. If certbot has a new one, it returns that.
func (a *Agent) newerCertificate(c certified) (fresh []file, due bool, err error) {
	data, err := a.renewed(c)
	if err != nil {
		return nil, false, err
	}
	if data != nil && !a.forAnotherName(c, leafOf(data)) {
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
// does not yet. The caller does not have changeLock.
func (a *Agent) useRenewed(ctx context.Context, domain ident.Domain) error {
	c, err := a.findCertified(domain)
	if err != nil || c == nil {
		return err
	}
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
		return nil //nolint:nilerr // of somebody else as well
	}
	return a.useRenewed(ctx, domain)
}

// otherServer is a reason of missing. certbot itself would see none to replace the
// certificate then.
const otherServer = "another ACME server was chosen"

// endsSoon reports whether cert should have been renewed: certbot does that when a third is left.
func (a *Agent) endsSoon(cert *x509.Certificate) bool {
	return cert.NotAfter.Sub(a.now()) < cert.NotAfter.Sub(cert.NotBefore)/4
}

// missing says why c needs another certificate than cert, or "". names are those
// that it could have.
func (a *Agent) missing(c certified, cert *x509.Certificate, names []string, server string) (reason string, err error) {
	if cert == nil {
		return "there is none yet", nil
	}
	if a.endsSoon(cert) {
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
	chosen                    // by the user as well, with something else, which matters only if something is missing now
	afterward                 // after another change, which waits after a failure as the loop does
	byItself                  // by the loop
)

func (o occasion) waits() bool { return o == afterward || o == byItself }

// forgetFailure ends the last failure in a record, because the certificate covers every
// name now: that which made the order fail is gone.
func (a *Agent) forgetFailure(c certified, r *certificateRecord) error {
	if r.Error == "" && r.Failures == 0 {
		return nil
	}
	r.succeeded()
	return a.saveRecord(c.domain, r)
}

// stays reports whether a name that cert covers has to stay in it although a check has found a problem, so that nothing may be ordered now.
// Whoever opens the site at that name would meet a certificate that is for others, and browsers that were told to use only https
// let nobody past that. So the name only goes if it is certain that it leads elsewhere, for the loop at two checks in a row,
// or if cert is about to end for the other names as well. before are the names as the check before has found them.
func (a *Agent) stays(check nameCheck, cert *x509.Certificate, before []nameCheck, when occasion) bool {
	if !coversAny(cert, []string{check.Name}) || cert.NotAfter.Sub(a.now()) < cert.NotAfter.Sub(cert.NotBefore)/8 {
		return false
	}
	again := slices.ContainsFunc(before, func(b nameCheck) bool { return b.Name == check.Name && b.Problem != "" && !b.Unsure })
	return check.Unsure || when.waits() && !again
}

// order checks the names of c and gets a certificate for those that lead here, if one is missing and can be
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
		if reason, err := a.missing(c, cert, c.names, server); err != nil {
			return false, "", err
		} else if reason == "" {
			if err := a.forgetFailure(c, r); err != nil || when != byItself || r.settled() {
				return false, "", err
			}
		}
	}

	p("Checking where the names lead")
	before := r.Names
	checks, err := a.inspectNames(ctx, c.names)
	if err != nil {
		return false, "", err
	}
	if a.inspectCloudflare(ctx, checks, before); ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	for i := range checks {
		if when == askedFor && (c.keeps == nil || i == 0) {
			continue
		}
		refused, ok := r.Refused[checks[i].Name]
		if ok && checks[i].Problem == "" && a.now().Sub(refused.At) < refusedFor {
			checks[i].Problem, checks[i].Unsure = strings.TrimSuffix(refused.Reason, "."), true
			checks[i].Advice = "The panel tries this name once a day by itself. If you have found the reason, check and order now."
		}
	}
	checked := a.now()
	if c.keeps == nil { // otherwise the site does not have these names yet
		r.Names, r.Checked = checks, checked
		if err := a.saveRecord(c.domain, r); err != nil {
			return false, "", err
		}
	} else if checks[0].Problem != "" {
		return false, checks[0].Problem + ".", nil
	}
	var names []string
	lost := "" // what is wrong with a name in the certificate
	for _, check := range checks {
		switch {
		case check.Problem == "":
			names = append(names, check.Name)
		case c.keeps != nil: // it only has to be for the first one, and the site has another one until then
		case a.stays(check, cert, before, when):
			return false, check.Problem + ".", nil
		case lost == "" && coversAny(cert, []string{check.Name}):
			lost = check.Problem + "."
		}
	}
	if len(names) == 0 {
		return false, checks[0].Problem + ".", nil
	}
	reason, err := a.missing(c, cert, names, server)
	if err != nil {
		return false, "", err
	}
	if reason == "" {
		if len(names) == len(c.names) {
			err = a.forgetFailure(c, r)
		}
		return false, lost, err
	}
	if until := r.nextByItself(a.now(), c.names); when.waits() && !until.IsZero() {
		message := "The last order failed. The next one is at " + until.UTC().Format("2 Jan 2006, 15:04 UTC") + "."
		if c.site != nil {
			message += " \"Check and order now\" on the tab Certificate does not wait."
		}
		return false, message, nil
	}

	for _, check := range checks {
		if check.Warning != "" {
			p(check.Warning)
		}
	}
	p("Ordering a certificate from Let's Encrypt for " + strings.Join(names, ", "))
	// It counts from now on: the agent may be killed before it knows the end.
	last := *r
	all := c.names // what the site has if this fails
	if c.keeps != nil {
		all = c.keeps
	}
	if !r.isFor(all) {
		r.succeeded() // what was is about something else
	}
	r.Tried, r.For = a.now(), all
	if when.waits() || r.Failures == 0 {
		r.Failures++ // whoever tries again and again does not have the agent wait longer for that
	}
	fails := func(words string) {
		if c.keeps == nil { // the job says it, and the page would go on about a name that the site does not have
			r.Error = words
		}
	}
	fails("The order was cut off.")
	if err := a.saveRecord(c.domain, r); err != nil {
		return false, "", err
	}
	a.toJournal(ctx, certbotLog, fmt.Sprintf("Ordering a certificate for %s, because %s.", strings.Join(names, " "), reason))
	err = a.runCertbot(ctx, c.domain, names, server, cert != nil && reason == otherServer)
	var failure *orderError
	switch {
	case err == nil:
		r.succeeded()
		r.Names, r.Checked = checks, checked
		maps.DeleteFunc(r.Refused, func(name string, _ refusedName) bool {
			return slices.Contains(names, name) || !slices.Contains(c.names, name)
		})
	case errors.As(err, &failure) && failure.free:
		r.Tried, r.For, r.Failures, r.Error, r.Until = last.Tried, last.For, last.Failures, last.Error, last.Until
	case errors.As(err, &failure):
		fails(failure.message)
		switch {
		case !failure.until.IsZero():
			r.Until = failure.until
			if latest := a.now().Add(longestRefusal); r.Until.After(latest) {
				r.Until = latest
			}
		case len(failure.names) > 0:
			r.Until = time.Time{} // it has looked at the names, so it does not refuse orders any more
		}
		// If all of them are refused, none of them is the reason.
		if len(failure.names) < len(names) {
			for name, reason := range failure.names {
				if r.Refused == nil {
					r.Refused = map[string]refusedName{}
				}
				r.Refused[name] = refusedName{a.now(), reason}
			}
		}
	default:
		fails("certbot could not be run.")
	}
	if saveErr := a.saveRecord(c.domain, r); saveErr != nil {
		return err == nil, "", errors.Join(err, saveErr)
	}
	if failure != nil {
		return false, failure.message, nil //nolint:nilerr // the message says it
	}
	return err == nil, "", err
}

const (
	certbotBusy     = "Another certificate is being ordered right now. This one follows."
	waitsForCertbot = "Waiting until another certificate is ordered"
)

// certify gets a certificate for a domain if one is missing and can be had, and
// has nginx use it. complete reports whether every name is covered; otherwise
// message says what is in the way. The caller does not have changeLock. wait says how long
// this may wait for certbotLock.
func (a *Agent) certify(ctx context.Context, domain ident.Domain, when occasion, wait time.Duration, p rpc.Progress) (complete bool, message string, err error) {
	if err := a.useRenewed(ctx, domain); err != nil {
		return false, "", err
	}
	release, err := a.acquireWithin(ctx, certbotLock, wait)
	if err != nil {
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
		return false, certbotBusy, nil
	}
	var c *certified
	ordered, obstacle, err := func() (bool, string, error) {
		defer release()
		// The site may have been deleted while this waited. From here on its deletion
		// leaves the certificate and the record to the loop, see sweep. And certbot has only one certificate for a site, which
		// may just have become that for its next name.
		if when == byItself && a.beingNamed(domain) {
			return false, "", nil
		}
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
		if err := a.useRenewed(ctx, domain); err != nil {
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

// repeatCertificates finishes a change of the certificates of a site that was cut off. The
// caller has changeLock.
func (a *Agent) repeatCertificates(ctx context.Context, spec api.SiteSpec) {
	if kind, err := a.unfinished(tlsMarker(spec.Domain)); err == nil && kind != "" {
		if err := a.useCertificates(ctx, spec); err != nil {
			slog.Error("cannot repeat the change of certificates", "site", spec.Domain.String(), "error", err)
		}
	}
}

// certifyApplied follows up on a change of a site. A certificate never makes that
// fail: the site has another one. The caller does not have changeLock.
func (a *Agent) certifyApplied(ctx context.Context, spec api.SiteSpec, when occasion, p rpc.Progress) {
	if spec.TLS.Mode != api.TLSLetsEncrypt {
		return
	}
	complete, message, err := a.certify(ctx, spec.Domain, when, applyLockWait, p)
	switch {
	case err != nil:
		slog.Error("no certificate", "site", spec.Domain.String(), "error", err)
		p("There is no new certificate: " + reason(err) + ". The site works with the one it has.")
		p(followsByItself)
	case complete:
		p(message)
	default:
		if a.trusted(certified{domain: spec.Domain, names: siteNames(spec), site: &spec}) == nil {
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

// issueTLS implements api.OpTLSIssue. It takes changeLock itself, and not for the time that
// certbot needs.
func (a *Agent) issueTLS(ctx context.Context, ref api.SiteRef, p rpc.Progress) (struct{}, error) {
	spec, err := onceFree(a, issueLockWait, func(ctx context.Context) error {
		release, err := a.acquire(ctx, certbotLock)
		if err == nil {
			release() // changeLock comes first
		}
		return err
	}, a.prepareOrder)(ctx, ref, p)
	if err != nil {
		return struct{}{}, err
	}
	complete, message, err := a.certify(ctx, ref.Domain, askedFor, issueLockWait, p)
	if err != nil {
		return struct{}{}, rpc.Failed("There is no new certificate: "+reason(err), err)
	}
	r, err := a.loadRecord(ref.Domain)
	if err != nil {
		return struct{}{}, err
	}
	cert := a.trusted(certified{domain: ref.Domain, names: siteNames(spec), site: &spec})
	if !complete && (cert == nil || r.Error != "") {
		return struct{}{}, rpc.Conflict(message)
	}
	p(message)
	return struct{}{}, nil
}

// prepareOrder makes sure that a site can get a certificate from Let's Encrypt, and returns
// its spec.
func (a *Agent) prepareOrder(ctx context.Context, ref api.SiteRef, p rpc.Progress) (api.SiteSpec, error) {
	name := ref.Domain.String()
	if len(name) > api.MaxSiteDomain {
		return api.SiteSpec{}, rpc.Conflict("there is no site " + a.called(ref.Domain))
	}
	spec, err := a.loadSpec(specPath(ref.Domain))
	switch {
	case err != nil:
		return api.SiteSpec{}, err
	case spec == nil:
		return api.SiteSpec{}, rpc.Conflict("there is no site " + a.called(ref.Domain))
	case spec.TLS.Mode != api.TLSLetsEncrypt:
		return api.SiteSpec{}, rpc.Conflict(spec.Name().String() + " does not use Let's Encrypt")
	}
	if err := a.checkRestored(ctx, ref.Domain); err != nil {
		return api.SiteSpec{}, err
	}
	// Whoever leaves while another order is at work wants none any more.
	release, err := a.acquireWithin(ctx, certbotLock, lockPoll)
	if err != nil {
		p(waitsForCertbot)
		return api.SiteSpec{}, occupied{rpc.Conflict(certbotBusy)}
	}
	release()
	defer a.begin(ref.Domain)()
	// Let's Encrypt asks it for the proof.
	return *spec, a.startNginx(ctx, p)
}

// readUpload checks a certificate for a site without changing anything. The result says why it
// is refused, or describes it. An error is about the site or the server.
func (a *Agent) readUpload(ctx context.Context, req api.TLSUpload) (spec *api.SiteSpec, up uploaded, res api.TLSUploaded, err error) {
	name := req.Domain.String()
	if len(name) > api.MaxSiteDomain {
		return nil, up, res, rpc.Conflict("there is no site " + a.called(req.Domain))
	}
	if spec, err = a.loadSpec(specPath(req.Domain)); err != nil {
		return nil, up, res, err
	}
	if spec == nil {
		return nil, up, res, rpc.Conflict("there is no site " + a.called(req.Domain))
	}
	if kind, err := a.unfinished(name); err != nil {
		return nil, up, res, err
	} else if kind != "" {
		return nil, up, res, rpc.Conflict(errInterrupted.Error())
	}
	if err := a.checkRestored(ctx, req.Domain); err != nil {
		return nil, up, res, err
	}
	// The panel does not offer the form then. This is for a page that is still open.
	if blocked, err := a.uploadsBlocked(); err != nil {
		return nil, up, res, err
	} else if blocked != "" {
		return nil, up, res, rpc.Conflict(blocked)
	}
	up, refused := readCertificate(req.Certificate, req.Key, spec.Name().String(), a.now())
	if refused != nil {
		return spec, up, api.TLSUploaded{Field: refused.field, Refusal: refused.reason}, nil
	}
	return spec, up, api.TLSUploaded{Certificate: describeCertificate(api.TLSCustom, up.leaf)}, nil
}

// checkTLS implements api.OpTLSCheck.
func (a *Agent) checkTLS(ctx context.Context, req api.TLSUpload, _ rpc.Progress) (api.TLSUploaded, error) {
	_, _, res, err := a.readUpload(ctx, req)
	return res, err
}

// uploadTLS implements api.OpTLSUpload.
func (a *Agent) uploadTLS(ctx context.Context, req api.TLSUpload, p rpc.Progress) (api.TLSUploaded, error) {
	spec, up, res, err := a.readUpload(ctx, req)
	if err != nil || res.Refusal != "" {
		return res, err
	}
	defer a.begin(req.Domain)()
	spec.TLS.Mode = api.TLSCustom
	record, err := specFile(*spec)
	if err != nil {
		return api.TLSUploaded{}, err
	}
	// Before anything changes: whoever uploads a certificate wants the site to be reached.
	if err := a.startNginx(ctx, p); err != nil {
		return api.TLSUploaded{}, err
	}
	p("Testing the certificate")
	if err := a.useCertificates(ctx, *spec, file{path: customPath(req.Domain), data: up.pem, mode: 0o600}, record); err != nil {
		return api.TLSUploaded{}, err
	}
	return res, nil
}

// listCertificates implements api.OpTLSList.
func (a *Agent) listCertificates(context.Context, struct{}, rpc.Progress) (api.TLSList, error) {
	var list api.TLSList
	add := func(site *api.SiteSpec, path string) {
		var used api.UsedCertificate
		if site != nil {
			used.Site = &site.Domain
		}
		if cert := a.loadCertificate(path); cert != nil {
			used.NotForDomain = site != nil && cert.VerifyHostname(site.Name().String()) != nil
			used.NotAfter = cert.NotAfter.UTC()
			used.SelfSigned = cert.Issuer.String() == cert.Subject.String()
		}
		list.Certificates = append(list.Certificates, used)
	}
	if ok, err := a.exists(PanelVhost); err != nil {
		return list, err
	} else if ok {
		add(nil, PanelCertificate)
	}
	if ok, err := a.exists(specDir); err != nil || !ok {
		return list, err
	}
	err := a.eachSpec(func(spec api.SiteSpec) {
		if !spec.Enabled {
			return
		}
		use, ok := a.usedCertificate(spec)
		if !ok {
			use = a.chooseCertificate(spec)
		}
		add(&spec, use.path)
	})
	return list, err
}

// tlsStatus implements api.OpTLSStatus.
func (a *Agent) tlsStatus(_ context.Context, ref api.SiteRef, _ rpc.Progress) (api.TLSState, error) {
	var state api.TLSState
	if len(ref.Domain.String()) > api.MaxSiteDomain {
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
	state.Redirect = use.trusted && spec.Enabled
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
			state.Warnings = append(state.Warnings, uploadWarnings(data, siteNames(*spec))...)
		}
	}
	r := new(certificateRecord)
	if spec.TLS.Mode == api.TLSLetsEncrypt {
		if r, err = a.loadRecord(ref.Domain); err != nil {
			return state, err
		}
		state.Checked, state.Error, state.Next = r.Checked, r.Error, r.nextByItself(a.now(), siteNames(*spec))
	}
	for _, name := range siteNames(*spec) {
		n := api.TLSName{Name: name, Covered: cert != nil && sourceOf(use.path) != api.TLSSelfSigned && cert.VerifyHostname(name) == nil}
		if i := slices.IndexFunc(r.Names, func(c nameCheck) bool { return c.Name == name }); i >= 0 {
			n.Problem, n.Advice, n.Warning, n.NoCloudflare = r.Names[i].Problem, r.Names[i].Advice, r.Names[i].Warning, r.Names[i].NoCloudflare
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
	if err := a.forgetLeftNames(ctx); err != nil && ctx.Err() == nil { // first, because somebody may want such a name
		slog.Error("certificates: cannot end what a change of a name has left", "error", err)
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
	if a.beingNamed(domain) {
		return true, "", nil // the next look is soon enough
	}
	if err := a.useRenewed(ctx, domain); err != nil {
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
	r, err := a.loadRecord(domain)
	if err != nil {
		return false, "", err
	}
	if what, err := a.missing(*c, a.trusted(*c), c.names, server); err != nil || what == "" && r.settled() {
		return true, "", err
	}
	// Whoever waits for the lock gets it between two sites.
	time.Sleep(4 * lockPoll)
	return a.certify(ctx, domain, byItself, issueLockWait, func(string) {})
}

// sweep deletes what is left of sites that are gone, and of the previous domain of
// the panel: certificates of certbot, which it would try to renew for ever, and
// records.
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
	return a.exists(recordPath(domain))
}

// ownLineage reports whether certbot has a certificate that the panel has ordered.
func (a *Agent) ownLineage(domain ident.Domain) (bool, error) {
	l, err := a.readLineage(domain)
	return l.exists && l.webroot == acmeDir, err
}

// forgetCertificate deletes what certbot and the agent have about a domain. The
// caller has changeLock.
func (a *Agent) forgetCertificate(ctx context.Context, domain ident.Domain) error {
	release, err := a.acquireWithin(ctx, certbotLock, time.Second)
	if err != nil {
		return errors.New("certbot is at work")
	}
	defer release()
	if err := a.remove(recordPath(domain)); err != nil {
		return err
	}
	return a.deleteLineage(ctx, domain)
}

// certifyPanel gets a certificate for the domain of the panel, if there is one and
// it can be had. message says what came of it. The caller does not have changeLock.
// Only commands of root do this, and nobody can ask for that certificate in another way.
func (a *Agent) certifyPanel(ctx context.Context, p rpc.Progress) (complete bool, message string, err error) {
	setup, err := a.panelSetup()
	if err != nil {
		return false, "", err
	}
	if setup.Domain == (ident.Domain{}) {
		return false, "The panel has no domain, and Let's Encrypt has no certificate for an address.", nil
	}
	return a.certify(ctx, setup.Domain, chosen, issueLockWait, p)
}

// CertifyPanel gets a certificate from Let's Encrypt for the domain in SetupPath,
// if that leads to this server. If not, message says why.
func CertifyPanel(ctx context.Context, r sysrun.Runner, p rpc.Progress) (complete bool, message string, err error) {
	return New(r).certifyPanel(ctx, p)
}

// NameOwner returns the site that a name belongs to, or "".
func NameOwner(r sysrun.Runner, name ident.Domain) (site string, err error) {
	return New(r).nameOwner(name)
}

func (a *Agent) nameOwner(name ident.Domain) (string, error) {
	owner, _, err := a.ownerOf([]string{name.String()}, ident.Domain{})
	if err != nil {
		return "", err
	}
	if owner != (ident.Domain{}) {
		return a.called(owner), nil
	}
	// The certificates of a site go by its first name, which nobody else must have, whatever the site is called now.
	accts, err := a.loadAccounts()
	if err != nil {
		return "", err
	}
	for _, acct := range accts.Users {
		if acct.Domain == name {
			return a.called(name) + ", which had it first", nil
		}
	}
	return "", nil
}
