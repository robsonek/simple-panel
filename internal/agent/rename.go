package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A site gets another name without a moment in which somebody meets a certificate that does not fit. What is on the disk is always one of
// three complete states: the site as it was, the same with the new name as one more alias, and the site with the new name. So a change
// that was cut off leaves a site that works, and goes on when it is asked for again. Nothing but the settings, the certificate and the
// virtual host is about these names: everything else of the site goes by SiteSpec.Domain, which never changes.

// goingKey is for a context in which names are about to leave a site, so that no certificate is ordered for them any more.
type goingKey struct{}

// prepareName has a site answer for the name that spec gives it beside the present ones until there is a certificate for it, if it needs
// one. If that cannot be had, the site is as before. undo is for the caller, if he cannot apply spec afterwards.
func (a *Agent) prepareName(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (undo func() error, err error) {
	undo = func() error { return nil }
	if ctx.Value(newSiteKey{}) != nil {
		return undo, nil // a site that is here already is another one, which checkState says
	}
	before, err := a.loadSpec(specPath(spec.Domain))
	if err != nil || before == nil || before.Name() == spec.Name() && before.TLS.Mode == spec.TLS.Mode {
		return undo, err // applySite says what is wrong with settings that cannot be read
	}
	if err := errors.Join(validate(spec), a.checkNames(spec)); err != nil {
		return undo, err
	}
	name := spec.Name().String()
	covered := func(path string) bool { return coversAny(a.loadCertificate(path), []string{name}) }
	if own := customPath(spec.Domain); spec.TLS.Mode == api.TLSCustom && a.loadCertificate(own) != nil && !covered(own) {
		return undo, rpc.Conflict(fmt.Sprintf("your certificate is not for %s, so browsers would refuse the site there, and nothing was changed. Upload one that is, or choose Let's Encrypt", name))
	}
	// Without one of Let's Encrypt, there is nothing that the present visitors could lose.
	ordered := before.TLS.Mode == api.TLSLetsEncrypt && spec.TLS.Mode == api.TLSLetsEncrypt
	if before.Name() == spec.Name() || !before.Enabled || !spec.Enabled || !ordered || covered(letsencryptPath(spec.Domain)) {
		return undo, nil
	}

	both := *before
	if !slices.Contains(siteNames(both), name) {
		both.Aliases = append(slices.Clone(both.Aliases), spec.Name())
	}
	p("The site answers for " + name + " as well, until there is a certificate for it")
	if _, err := exclusively(a, a.applySite)(ctx, both, p); err != nil {
		return undo, err
	}
	back := func() error {
		if _, err := exclusively(a, a.applySite)(ctx, *before, p); err != nil {
			return rpc.Failed(fmt.Sprintf("the name %s could not be taken from %s again. Apply the settings of the site again", name, before.Name()), err)
		}
		return nil
	}
	going := slices.DeleteFunc(siteNames(*before), func(name string) bool { return slices.Contains(siteNames(spec), name) })
	message, err := a.certifyName(context.WithValue(ctx, goingKey{}, going), spec, p)
	if covered(letsencryptPath(spec.Domain)) {
		return func() error {
			err := back()
			if err == nil {
				a.certifyApplied(ctx, *before, chosen, p) // the new one need not be for the names that were to go
			}
			return err
		}, nil
	}
	if ctx.Err() != nil {
		return undo, ctx.Err() // the site goes on with both names
	}
	if err := back(); err != nil {
		return undo, err
	}
	keeps := fmt.Sprintf("the site keeps the name %s, because there is no certificate for %s. %s", before.Name(), name, message)
	if err != nil {
		return undo, rpc.Failed(keeps, err)
	}
	return undo, rpc.Conflict(keeps)
}

// certifyName orders the certificate, and says what is in the way if there is none.
func (a *Agent) certifyName(ctx context.Context, spec api.SiteSpec, p rpc.Progress) (message string, err error) {
	// That of an agent which was killed goes on without it, and has often ordered just this one.
	for limit := time.Now().Add(orderLimit); time.Now().Before(limit); {
		if locked, err := a.locked(letsencryptDir + certbotOwnLock); err != nil || !locked {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(lockPoll):
		}
	}
	_, message, err = a.certify(ctx, spec.Domain, askedFor, issueLockWait, p)
	if err != nil {
		message = reason(err)
	}
	return message, err
}

// called is what people call a site, for what they read about it.
func (a *Agent) called(site ident.Domain) string {
	if spec, err := a.loadSpec(specPath(site)); err == nil && spec != nil {
		return spec.Name().String()
	}
	return site.String()
}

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
