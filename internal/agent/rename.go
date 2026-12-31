package agent

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A site gets another name without a moment in which somebody meets a certificate that does not fit. The one for the new name is ordered
// while the site is as it was, and nginx gets it together with the new settings, see configure. So whatever goes wrong before that, and
// whoever stops, the site has just what it had. Nothing but the settings, the certificate and the virtual host is about these names:
// everything else of the site goes by SiteSpec.Domain, which never changes.

// applyNamed is applySite with a certificate for the name of the site, if it gets another one. It takes changeLock itself. What follows
// goes on with the context that this returns, also if the client has left meanwhile.
func (a *Agent) applyNamed(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (context.Context, error) {
	defer a.beginName(spec.Domain)()
	ctx, err := a.prepareName(ctx, spec, p)
	if err != nil {
		return ctx, err
	}
	_, err = exclusively(a, a.applySite)(ctx, spec, p)
	a.endNames(ctx, spec.Domain, p)
	return ctx, err
}

// prepareName gets a certificate for the name that spec gives a site, if it needs one. The context is for applyNamed.
func (a *Agent) prepareName(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (context.Context, error) {
	if ctx.Value(newSiteKey{}) != nil {
		return ctx, nil // a site that is here already is another one, which checkState says
	}
	before, err := a.loadSpec(specPath(spec.Domain))
	if err != nil || before == nil || before.Name() == spec.Name() && before.TLS.Mode == spec.TLS.Mode {
		return ctx, err // applySite says what is wrong with settings that cannot be read
	}
	if err := errors.Join(validate(spec), a.checkNames(spec)); err != nil {
		return ctx, err
	}
	name := spec.Name().String()
	covered := func(path string) bool { return coversAny(a.loadCertificate(path), []string{name}) }
	if own := customPath(spec.Domain); spec.TLS.Mode == api.TLSCustom && a.loadCertificate(own) != nil && !covered(own) {
		return ctx, rpc.Conflict(fmt.Sprintf("your certificate is not for %s, so browsers would refuse the site there, and nothing was changed. Upload one that is, or choose Let's Encrypt", name))
	}
	// Without one of Let's Encrypt, there is nothing that the present visitors could lose.
	ordered := before.TLS.Mode == api.TLSLetsEncrypt && spec.TLS.Mode == api.TLSLetsEncrypt
	if before.Name() == spec.Name() || !before.Enabled || !spec.Enabled || !ordered || covered(letsencryptPath(spec.Domain)) {
		return ctx, nil
	}

	if _, err := exclusively(a, a.answerForNames)(ctx, spec, p); err != nil {
		return ctx, err
	}
	ctx = rpc.Begun(ctx)
	message, err := a.certifyName(ctx, *before, spec, p)
	if ctx.Err() != nil {
		return ctx, ctx.Err() // the next start ends the rest
	}
	fresh, freshErr := a.certificateOfName(spec)
	if len(fresh) > 0 {
		return ctx, nil // configure takes it, and ends what answerForNames has done
	}
	a.endNames(ctx, spec.Domain, p)
	if freshErr != nil {
		return ctx, freshErr
	}
	keeps := fmt.Sprintf("the site keeps the name %s, because there is no certificate for %s. %s", before.Name(), name, message)
	if err != nil {
		return ctx, rpc.Failed(keeps, err)
	}
	return ctx, rpc.Conflict(keeps)
}

// namesPath is the virtual host for the names that a site is about to get. No site has this file: there is no such domain.
func namesPath(domain ident.Domain) string {
	return filepath.Join(vhostDir, "new~"+domain.String()+".conf")
}

// namesMarker is that of a change of namesPath.
func namesMarker(domain ident.Domain) string { return "names:" + domain.String() }

// namesFile answers the challenges of Let's Encrypt for names, and nothing else. On port 443 as well, with a certificate that nobody
// trusts: whatever is in front of the server can lead everybody to https. Without names, it does nothing.
func namesFile(domain ident.Domain, names []string) file {
	return file{path: namesPath(domain), data: render("names.conf", map[string]any{"Names": names, "Certificate": certificatePath(domain), "ACMEDir": acmeDir}), mode: 0o644}
}

// answerForNames has nginx answer the challenges for the names that a site gets with spec, once everything that can be known about
// spec is right. The caller has changeLock.
func (a *Agent) answerForNames(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (struct{}, error) {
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
	present, err := a.vhostNames(spec.Domain)
	if err != nil {
		return struct{}{}, err
	}
	names := slices.DeleteFunc(siteNames(spec), func(name string) bool { return slices.Contains(present, name) })
	if err := a.startNginx(ctx, p); err != nil || len(names) == 0 {
		return struct{}{}, err
	}
	return struct{}{}, a.changeNginx(ctx, namesMarker(spec.Domain), namesFile(spec.Domain, names))
}

// forgetNames takes back what answerForNames has done. The caller has changeLock.
func (a *Agent) forgetNames(ctx context.Context, domain ident.Domain, _ rpc.Progress) (struct{}, error) {
	if there, err := a.exists(namesPath(domain)); err != nil {
		return struct{}{}, err
	} else if !there {
		return struct{}{}, a.remove(markerPath(namesMarker(domain))) // of an agent that was killed right before it wrote the file
	}
	if err := a.changeNginx(ctx, namesMarker(domain), namesFile(domain, nil)); err != nil {
		return struct{}{}, err
	}
	return struct{}{}, a.remove(namesPath(domain))
}

// endNames is forgetNames at the end of a change, whatever came of it.
func (a *Agent) endNames(ctx context.Context, domain ident.Domain, p rpc.Progress) {
	if left, err := a.namesLeft(); err == nil && !slices.Contains(left, domain) {
		return
	}
	if _, err := exclusively(a, a.forgetNames)(ctx, domain, p); err != nil {
		slog.Warn("nginx goes on answering challenges for the names that a site was to get, until the next look at the certificates", "site", domain.String(), "error", err)
	}
}

// beginName notes that a site is about to get its settings, and perhaps a name, until end is called. Meanwhile, the loop leaves its
// certificate alone.
func (a *Agent) beginName(domain ident.Domain) (end func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.naming = domain
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.naming = ident.Domain{}
	}
}

func (a *Agent) beingNamed(domain ident.Domain) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.naming == domain
}

// namesLeft returns the sites for which answerForNames has begun and forgetNames has not ended.
func (a *Agent) namesLeft() (sites []ident.Domain, err error) {
	for _, of := range []struct{ dir, before, after string }{{vhostDir, "new~", ".conf"}, {unfinishedDir, "names:", ""}} {
		paths, err := filepath.Glob(a.at(filepath.Join(of.dir, of.before+"*"+of.after)))
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			domain, err := ident.ParseDomain(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), of.before), of.after))
			if err == nil && !slices.Contains(sites, domain) { // or it is a temporary file
				sites = append(sites, domain)
			}
		}
	}
	return sites, nil
}

// forgetLeftNames takes back what an agent that was killed has left.
func (a *Agent) forgetLeftNames(ctx context.Context) error {
	sites, err := a.namesLeft()
	if err != nil {
		return err
	}
	var errs []error
	for _, domain := range sites {
		_, err := exclusively(a, func(ctx context.Context, domain ident.Domain, p rpc.Progress) (struct{}, error) {
			if a.beingNamed(domain) {
				return struct{}{}, nil
			}
			return a.forgetNames(ctx, domain, p)
		})(ctx, domain, func(string) {})
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// certifyName orders the certificate, and says what is in the way if there is none.
func (a *Agent) certifyName(ctx context.Context, before, spec api.SiteSpec, p rpc.Progress) (message string, err error) {
	release, err := a.acquireWithin(ctx, certbotLock, quietWait)
	if err != nil && ctx.Err() == nil {
		p(waitsForCertbot)
		release, err = a.acquireWithin(ctx, certbotLock, issueLockWait)
	}
	if err != nil {
		return "Another certificate was being ordered all the time. Try again in a few minutes.", nil
	}
	defer release()
	// That of an agent which was killed goes on without it, and has often ordered just this one.
	said := false
	for limit := time.Now().Add(orderLimit); time.Now().Before(limit); {
		if locked, err := a.locked(letsencryptDir + certbotOwnLock); err != nil || !locked {
			break
		}
		if !said {
			said = true
			p(waitsForCertbot)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(lockPoll):
		}
	}
	c := certified{domain: spec.Domain, names: siteNames(spec), site: &spec, keeps: siteNames(before)}
	for again := false; ; again = true {
		was, err := a.loadRecord(spec.Domain)
		if err != nil {
			return reason(err), err
		}
		ordered, message, err := a.order(ctx, c, askedFor, p)
		if err != nil {
			return reason(err), err
		}
		now, err := a.loadRecord(spec.Domain)
		if err != nil {
			return reason(err), err
		}
		// If Let's Encrypt has just refused some of the other names, it goes without them.
		if name := c.names[0]; ordered || again || maps.Equal(was.Refused, now.Refused) || was.Refused[name] != now.Refused[name] {
			return message, nil
		}
	}
}

// takeNames returns the files that a site needs for its names before its virtual host: the certificate that waits for a new name, the
// end of what answerForNames has done, once the virtual host has the names, and the self-signed certificate. Whoever writes the files of
// the site with its present names meanwhile, such as RenewFiles, leaves the challenges alone.
func (a *Agent) takeNames(spec api.SiteSpec) ([]file, error) {
	files, err := a.certificateOfName(spec)
	if err != nil {
		return nil, err
	}
	waiting, err := a.servedIn(namesPath(spec.Domain))
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(waiting, func(name string) bool { return slices.Contains(siteNames(spec), name) }) {
		files = append(files, namesFile(spec.Domain, nil))
	}
	certificate, _, err := a.certificateFile(spec)
	return append(files, certificate), err
}

// certificateOfName returns the certificate that certbot has for the name of a site, if the one that nginx has is not for it: the site
// gets that name just now.
func (a *Agent) certificateOfName(spec api.SiteSpec) ([]file, error) {
	name := []string{spec.Name().String()}
	if spec.TLS.Mode != api.TLSLetsEncrypt || coversAny(a.loadCertificate(letsencryptPath(spec.Domain)), name) {
		return nil, nil
	}
	data, err := a.renewed(certified{domain: spec.Domain, names: name, site: &spec})
	if err != nil || data == nil || !a.now().Before(leafOf(data).NotAfter) {
		return nil, err
	}
	return []file{{path: letsencryptPath(spec.Domain), data: data, mode: 0o600}}, nil
}

// forAnotherName reports whether the certificate that certbot has got is for a name that the site does not have, because a change of
// its name was refused at the end or cut off. The present one can lack in it, so that stays as long as it is good.
func (a *Agent) forAnotherName(c certified, fresh *x509.Certificate) bool {
	present := a.trusted(c)
	return c.site != nil && present != nil && (!a.endsSoon(present) || a.beingNamed(c.domain)) &&
		slices.ContainsFunc(fresh.DNSNames, func(name string) bool { return !slices.Contains(c.names, name) })
}

// Called is called for the commands of root.
func (a *Agent) Called(site ident.Domain) string { return a.called(site) }

// called is what people call a site, for what they read about it.
func (a *Agent) called(site ident.Domain) string {
	if spec, err := a.loadSpec(specPath(site)); err == nil && spec != nil {
		return spec.Name().String()
	}
	return site.String()
}

// calledAll is called for a list of api.SiteSpec.Domain.
func (a *Agent) calledAll(sites []string) []string {
	names := make([]string, len(sites))
	for i, site := range sites {
		names[i] = site
		if domain, err := ident.ParseDomain(site); err == nil {
			names[i] = a.called(domain)
		}
	}
	slices.Sort(names)
	return names
}

// commandFor is a command that root can copy, about a site: with what the site is called now, or with its first name if it is not on this
// server or its settings cannot be read. Another site can have that name by now, so --first-name has to say which one is meant. Every
// command that the program prints for a certain site comes from here.
func (a *Agent) commandFor(command string, site ident.Domain, options ...string) string {
	name, more := "--first-name "+site.String(), ""
	if spec, err := a.loadSpec(specPath(site)); err == nil && spec != nil {
		name = spec.Name().String()
		if command != deletesSite {
			name = "--site " + name
		}
	}
	for _, option := range options {
		if option != "" {
			more += " " + option
		}
	}
	return fmt.Sprintf("sudo simple-panel %s %s%s", command, name, more)
}

const deletesSite = "site delete" // the only command of commandFor that has no --site

// SiteCalled returns SiteSpec.Domain of the site that somebody means with a name, for the commands of root. A name that no site here has
// is returned as it is, because there can be backups of one.
func (a *Agent) SiteCalled(name ident.Domain) (site ident.Domain, err error) {
	site = name
	var now ident.Domain // of the site that was created with this name
	found := false
	if there, err := a.exists(specDir); err != nil || !there {
		return site, err
	}
	err = a.eachSpec(func(spec api.SiteSpec) {
		switch {
		case spec.Name() == name:
			site, found = spec.Domain, true
		case spec.Domain == name:
			now = spec.Name()
		}
	})
	if !found && now != (ident.Domain{}) {
		return name, rpc.Conflict(fmt.Sprintf("%s is called %s now, so say that name", name, now))
	}
	if err != nil {
		slog.Warn("the settings of a site cannot be read, so it can only be meant by its first name", "error", err)
	}
	return site, nil
}

// checkName implements api.OpSiteCheckName.
func (a *Agent) checkName(ctx context.Context, req api.SiteName, _ rpc.Progress) (api.NameVerdict, error) {
	var verdict api.NameVerdict
	name := req.Name.String()
	panel, err := a.panelNames()
	if err != nil {
		return verdict, err
	}
	owner, conflict, err := a.ownerOf([]string{name}, req.Site)
	if err != nil {
		return verdict, err
	}
	if conflict != nil {
		verdict.Owner = a.called(owner)
	}
	if conflict != nil || slices.Contains(panel, name) {
		verdict.State = api.NameTaken
		return verdict, nil //nolint:nilerr // the verdict says it
	}
	verdict.State = api.NameUnknown
	if verdict.Server, err = a.addresses(); err != nil {
		slog.Warn("cannot read the addresses of this server", "error", err)
	}
	if verdict.Addresses, err = a.lookup(ctx, name); err != nil {
		slog.Info("DNS lookup failed", "name", name, "error", err)
		return verdict, nil
	}
	proxies := a.cloudflare()
	var edge, other []netip.Addr
	for _, address := range verdict.Addresses {
		switch {
		case proxies.Contains(address):
			edge = append(edge, address)
		case !slices.Contains(verdict.Server, address):
			other = append(other, address)
		}
	}
	switch {
	case len(verdict.Addresses) == 0:
		verdict.State = api.NameNowhere
	case slices.ContainsFunc(other, func(address netip.Addr) bool { return hasLike(address, verdict.Server) }):
		verdict.State = api.NameElsewhere
	case len(other) > 0: // perhaps a router leads here
	case len(edge) == 0:
		verdict.State = api.NameHere
	case a.askEdge(ctx, edge, name) == edgeRefuses:
		verdict.State = api.NameNoCloudflare
	default:
		verdict.State = api.NameCloudflare
	}
	return verdict, nil
}
