package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	// auditAccess is the action in the audit log for a change of an AccessSpec. The
	// entry says what has changed, the one of the job follows.
	auditAccess = "site.access"

	accessBusy = "A job of this site has not ended yet, so nothing was saved. Send the form again once it has."

	// maxAccessBody has room for as many redirects and blocked addresses of the
	// greatest length as a site can have, every character encoded.
	maxAccessBody = 320 << 10

	// lookupTimeout is for the agent to look up all names of a site.
	lookupTimeout = 8 * time.Second

	// hashTimeout is for the agent to hash a password, which takes a moment.
	hashTimeout = 10 * time.Second
)

// accessForm is the main form of the tab, as the user typed it.
type accessForm struct {
	Redirects string // one per line: from, to and maybe the code
	Blocked   string // separated by spaces, commas or lines

	MainDomainOnly, HTTP3, CloudflareOnly bool

	Errors map[string]string // by field
}

func readAccessForm(values url.Values) accessForm {
	return accessForm{
		Redirects: values.Get("redirects"), Blocked: values.Get("blocked"),
		MainDomainOnly: values.Has("main_domain_only"), HTTP3: values.Has("http3"), CloudflareOnly: values.Has("cloudflare_only"),
	}
}

func accessFormOf(access api.AccessSpec) accessForm {
	return accessForm{
		Redirects: strings.Join(redirectLines(access), "\n"), Blocked: strings.Join(blockedNames(access.BlockedIPs), "\n"),
		MainDomainOnly: access.MainDomainOnly, HTTP3: access.HTTP3, CloudflareOnly: access.CloudflareOnly,
	}
}

func redirectLines(access api.AccessSpec) []string {
	var lines []string
	for _, r := range access.Redirects {
		line := r.From + " " + r.To
		if r.Code != http.StatusMovedPermanently {
			line += " " + strconv.Itoa(r.Code)
		}
		lines = append(lines, line)
	}
	return lines
}

// networkName writes a single address without its length.
func networkName(network netip.Prefix) string {
	if network.IsSingleIP() {
		return network.Addr().String()
	}
	return network.String()
}

func blockedNames(networks []netip.Prefix) []string {
	var names []string
	for _, network := range networks {
		names = append(names, networkName(network))
	}
	return names
}

// fill writes the form into the settings of a site. If a field is wrong, it returns
// false and notes in Errors what is wrong with it. The password is not part of the
// form and stays as it is.
func (f *accessForm) fill(spec *api.SiteSpec) bool {
	f.Errors = map[string]string{}
	access := api.AccessSpec{
		MainDomainOnly: f.MainDomainOnly, HTTP3: f.HTTP3, CloudflareOnly: f.CloudflareOnly, BasicAuth: spec.Access.BasicAuth,
	}
	refuseLine := func(line int, err error) {
		if f.Errors[api.FieldRedirects] == "" {
			f.Errors[api.FieldRedirects] = fmt.Sprintf("Line %d: %s", line, sentence(err))
		}
	}
	var lines []int // of the redirects
	number := 0
	for line := range strings.Lines(f.Redirects) {
		number++
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		if len(words) == 2 {
			words = append(words, "301")
		}
		if len(words) != 3 {
			refuseLine(number, errors.New("write the old path, a space and the new address, for example /old /new"))
			continue
		}
		code, _ := strconv.Atoi(words[2]) // 0 is no code either
		access.Redirects = append(access.Redirects, api.Redirect{From: words[0], To: words[1], Code: code})
		lines = append(lines, number)
	}
	for word := range strings.FieldsFuncSeq(f.Blocked, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' }) {
		network, err := ident.ParseNetwork(word)
		if err != nil {
			f.Errors[api.FieldBlocked] = sentence(err)
			if errors.Is(err, ident.ErrEverybody) {
				f.Errors[api.FieldBlocked] = word + " covers every address, so nobody could open the site. To turn the site off, disable it in its settings."
			}
			break
		}
		if !slices.Contains(access.BlockedIPs, network) {
			access.BlockedIPs = append(access.BlockedIPs, network)
		}
	}
	// One field may be wrong in a way that hides nothing of the other.
	names := append([]ident.Domain{spec.Domain}, spec.Aliases...)
	if err := (api.AccessSpec{Redirects: access.Redirects}).Check(names); err != nil {
		refuseLine(lines[err.Index], err.Reason)
	}
	if err := (api.AccessSpec{BlockedIPs: access.BlockedIPs}).Check(names); err != nil && f.Errors[api.FieldBlocked] == "" {
		f.Errors[api.FieldBlocked] = sentence(err.Reason)
	}
	spec.Access = access
	return len(f.Errors) == 0
}

// noteDifferences notes at each field what the site has there now instead.
func (f *accessForm) noteDifferences(now api.AccessSpec) {
	f.Errors = map[string]string{}
	stored := accessFormOf(now)
	list := func(field, typed, stored string, entries []string) {
		switch {
		case strings.Join(strings.Fields(typed), " ") == strings.Join(strings.Fields(stored), " "):
		case len(entries) == 0:
			f.Errors[field] = "The site has nothing here now."
		default:
			f.Errors[field] = "The site has now: " + shortList(entries)
		}
	}
	list(api.FieldRedirects, f.Redirects, stored.Redirects, redirectLines(now))
	list(api.FieldBlocked, f.Blocked, stored.Blocked, blockedNames(now.BlockedIPs))
	for field, on := range map[string][2]bool{
		"main_domain_only": {f.MainDomainOnly, stored.MainDomainOnly}, "http3": {f.HTTP3, stored.HTTP3}, "cloudflare_only": {f.CloudflareOnly, stored.CloudflareOnly},
	} {
		if on[0] != on[1] {
			f.Errors[field] = "The site has this turned " + onOff(on[1]) + " now."
		}
	}
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// shortList writes the first entries of a list, and how many there are besides.
func shortList(entries []string) string {
	const most = 20
	if more := len(entries) - most; more > 0 {
		return strings.Join(entries[:most], ", ") + fmt.Sprintf(" and %d more", more)
	}
	return strings.Join(entries, ", ")
}

const noDifference = "no difference"

// alsoChanges is the end of a question about a form that changes more than what needs the code,
// because the job does all of it.
func alsoChanges(rest string) string {
	if rest == "" {
		return ""
	}
	return "\nThe form also changes: " + rest + "."
}

// accessChanges says for the audit log how settings differ. It has no hash.
func accessChanges(before, after api.AccessSpec) string {
	var changes []string
	compare := func(what string, before, after []string) {
		missing := func(from, in []string) []string {
			return slices.DeleteFunc(slices.Clone(from), func(s string) bool { return slices.Contains(in, s) })
		}
		if added := missing(after, before); len(added) > 0 {
			changes = append(changes, what+" added: "+shortList(added))
		}
		if removed := missing(before, after); len(removed) > 0 {
			changes = append(changes, what+" removed: "+shortList(removed))
		}
	}
	turned := func(what string, before, after bool) {
		if before != after {
			changes = append(changes, what+": "+onOff(after))
		}
	}
	redirects := func(access api.AccessSpec) []string {
		var list []string
		for _, r := range access.Redirects {
			list = append(list, fmt.Sprintf("%s to %s (%d)", r.From, r.To, r.Code))
		}
		return list
	}
	compare("redirects", redirects(before), redirects(after))
	turned("all other names redirect to the domain", before.MainDomainOnly, after.MainDomainOnly)
	turned("HTTP/3", before.HTTP3, after.HTTP3)
	turned("only through Cloudflare", before.CloudflareOnly, after.CloudflareOnly)
	compare("blocked addresses", blockedNames(before.BlockedIPs), blockedNames(after.BlockedIPs))
	switch was, is := before.BasicAuth, after.BasicAuth; {
	case was == nil && is == nil:
	case is == nil:
		changes = append(changes, "password of the user "+was.User+" removed")
	case was == nil || was.Hash != is.Hash:
		changes = append(changes, "password set for the user "+is.User)
	case was.User != is.User:
		changes = append(changes, "user of the password: "+is.User+" instead of "+was.User)
	}
	if len(changes) == 0 {
		return noDifference
	}
	return strings.Join(changes, "; ")
}

// accessTab is the data of the Access tab.
type accessTab struct {
	Form     accessForm
	Warnings []accessWarning // about what the form asks for, which was not saved
	Accept   string          // their kinds, which the form then sends to save it nevertheless

	User          string            // of the form for the password
	PasswordError map[string]string // by field of that form
	CodeError     string            // of the code in that form

	Address     string // of the user
	Unencrypted bool   // the password goes over http
	Resend      bool   // the forms can be sent again although a job runs
	Locked      string // why the forms cannot be used, see lockReason
}

func accessTabOf(site store.Site) accessTab {
	tab := accessTab{Form: accessFormOf(site.Spec.Access)}
	if auth := site.Spec.Access.BasicAuth; auth != nil {
		tab.User = auth.User
	}
	return tab
}

func (s *server) renderAccess(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string, tab accessTab) error {
	tab.Locked = s.lockReason(r.Context(), site)
	tab.Address = visitOf(r).addr.String()
	if site.Spec.Access.BasicAuth != nil && site.Spec.Enabled {
		state, err := callAgent[api.TLSState](r.Context(), s, api.OpTLSStatus, api.SiteRef{Domain: site.Spec.Domain})
		tab.Unencrypted = err == nil && !state.Redirect
	}
	return s.renderSite(w, r, status, "sites_access", site, notice, tab)
}

func (s *server) siteAccessPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderAccess(w, r, http.StatusOK, site, "", accessTabOf(site))
}

// cloudflareReport says where the names of a site lead, for the
// "cloudflare-names" block.
type cloudflareReport struct {
	On       bool     // the site only answers Cloudflare
	Problems []string // what would keep visitors out
}

// cloudflareProblems says why visitors may not reach a site through Cloudflare, or
// returns nothing if they do.
func (s *server) cloudflareProblems(r *http.Request, site store.Site) []string {
	names, err := callAgentWithin[api.CloudflareNames](r.Context(), s, lookupTimeout, api.OpSiteCloudflare, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil {
		return []string{"It could not be checked whether the names of the site lead to Cloudflare."}
	}
	var problems []string
	for _, name := range names.Elsewhere {
		if len(name.Addresses) == 0 {
			problems = append(problems, name.Name+" has no DNS record.")
			continue
		}
		addresses := make([]string, len(name.Addresses))
		for i, address := range name.Addresses {
			addresses[i] = address.String()
		}
		which := ", which is not an address of Cloudflare."
		if len(addresses) > 1 {
			which = ", which are not addresses of Cloudflare."
		}
		problems = append(problems, name.Name+" leads to "+enumerate(addresses)+which)
	}
	for _, name := range names.Unknown {
		problems = append(problems, name+" could not be looked up, because the DNS servers gave no answer.")
	}
	return problems
}

// siteCloudflare is a part of the tab that is loaded separately, because it waits
// for the DNS.
func (s *server) siteCloudflare(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderBlock(w, "sites_access", "cloudflare-names", cloudflareReport{site.Spec.Access.CloudflareOnly, s.cloudflareProblems(r, site)})
}

// accessWarning is about a change that may keep out more people than somebody
// expects. The user accepts it by its Kind: the text can differ a moment later, for
// example in the addresses of a name.
type accessWarning struct{ Kind, Text string }

func (s *server) accessWarnings(r *http.Request, site store.Site, after api.AccessSpec) []accessWarning {
	var warnings []accessWarning
	before, address := site.Spec.Access, visitOf(r).addr
	covers := func(network netip.Prefix) bool { return network.Contains(address) }
	if i := slices.IndexFunc(after.BlockedIPs, covers); i >= 0 && !slices.ContainsFunc(before.BlockedIPs, covers) {
		which := "That is one of the blocked addresses."
		if name := networkName(after.BlockedIPs[i]); name != address.String() {
			which = "It belongs to " + name + ", which is to be blocked."
		}
		warnings = append(warnings, accessWarning{"own-address", fmt.Sprintf("%s is the address that you are using now. %s You could not open the site from here any more. The panel is not affected.", address, which)})
	}
	if after.CloudflareOnly && !before.CloudflareOnly {
		if problems := s.cloudflareProblems(r, site); len(problems) > 0 {
			warnings = append(warnings, accessWarning{"cloudflare", strings.Join(problems, " ") + " As long as a name does not lead to Cloudflare, nobody can open the site with it."})
		}
	}
	return warnings
}

// refuseAccessForm answers a form of the tab that cannot be used now, with what was
// typed. It returns false if it can.
func (s *server) refuseAccessForm(w http.ResponseWriter, r *http.Request, site store.Site, tab accessTab, password bool) (refused bool, err error) {
	again := ""
	if password {
		again = " Enter the password again."
	}
	switch {
	case versionOf(r) != site.Version():
		notice := "This site was changed meanwhile, so nothing was saved." + again
		if !password {
			tab.Form.noteDifferences(site.Spec.Access)
			notice += " The form below still has what you typed, with a note where the site has something else now. If you save it, it replaces that."
		}
		return true, s.renderAccess(w, r, http.StatusConflict, site, notice, tab)
	case site.Status() == store.SiteWorking:
		tab.Resend = true
		return true, s.renderAccess(w, r, http.StatusConflict, site, accessBusy+again, tab)
	case s.lockReason(r.Context(), site) != "":
		return true, s.renderAccess(w, r, http.StatusConflict, site, "", tab)
	}
	return false, nil
}

// storeAccess stores new access settings and starts the job that applies them.
func (s *server) storeAccess(w http.ResponseWriter, r *http.Request, site store.Site, title string, tab accessTab, password bool, change func(*api.SiteSpec)) error {
	title += site.Spec.Domain.String()
	changed, err := s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), change, title, visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrSiteChanged) {
		if site, err = s.siteOf(r); err != nil {
			return err
		}
		_, err := s.refuseAccessForm(w, r, site, tab, password)
		return err
	}
	if err == nil {
		s.audit(r, visitOf(r).session.Login, auditAccess, site.Spec.Domain.String(), accessChanges(site.Spec.Access, changed.Spec.Access))
	}
	return s.siteJob(w, r, api.OpSiteApply, title, changed, err)
}

// newAccess reads the main form of the tab. ok is false if it has answered.
func (s *server) newAccess(w http.ResponseWriter, r *http.Request) (site store.Site, tab accessTab, after api.AccessSpec, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	tab = accessTabOf(site)
	tab.Form = readAccessForm(r.PostForm)
	if refused, err := s.refuseAccessForm(w, r, site, tab, false); refused || err != nil {
		return site, tab, after, false, err
	}
	spec := site.Spec
	if !tab.Form.fill(&spec) {
		return site, tab, after, false, s.renderAccess(w, r, http.StatusUnprocessableEntity, site, "", tab)
	}
	return site, tab, spec.Access, true, nil
}

// accessOpens says what a change lets in or leads away that was kept before, one per line. For
// the rest, which it returns in the words of accessChanges, nobody needs a code.
//
// Every redirect that is new counts, also one within the site: it can lead to a file that a
// visitor has uploaded, or to an alias, whose DNS may lead to any server.
func accessOpens(domain ident.Domain, before, after api.AccessSpec) (opens []string, rest string) {
	if before.CloudflareOnly && !after.CloudflareOnly {
		opens = append(opens, "Everybody can reach the site directly, past Cloudflare and the rules there.")
		before.CloudflareOnly = false
	}
	free := slices.DeleteFunc(slices.Clone(before.BlockedIPs), func(network netip.Prefix) bool {
		return slices.ContainsFunc(after.BlockedIPs, func(n netip.Prefix) bool { return n.Bits() <= network.Bits() && n.Contains(network.Addr()) })
	})
	if len(free) > 0 {
		opens = append(opens, "These are no longer blocked: "+shortList(blockedNames(free))+".")
		before.BlockedIPs = slices.DeleteFunc(slices.Clone(before.BlockedIPs), func(n netip.Prefix) bool { return slices.Contains(free, n) })
	}
	for _, r := range after.Redirects {
		if slices.Contains(before.Redirects, r) {
			continue
		}
		where := "."
		if r.LeadsElsewhere(domain) {
			where = ", which is not under " + domain.String() + "."
		}
		opens = append(opens, fmt.Sprintf("Whoever opens %s is sent to %s (%d)%s", r.From, r.To, r.Code, where))
	}
	after.Redirects = slices.DeleteFunc(slices.Clone(after.Redirects), func(r api.Redirect) bool { return !slices.Contains(before.Redirects, r) })
	if rest = accessChanges(before, after); rest == noDifference {
		rest = ""
	}
	return opens, rest
}

// prepareAccess checks everything about new settings except the code, which is only needed for
// some of them.
func (s *server) prepareAccess(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, tab, after, ok, err := s.newAccess(w, r)
	if !ok {
		return "", false, err
	}
	// Asked once: the form that asks has the kinds of what it asks about.
	tab.Warnings = s.accessWarnings(r, site, after)
	accepted, asks := strings.Fields(r.PostForm.Get("accept")), false
	for _, warning := range tab.Warnings {
		tab.Accept = strings.TrimSpace(tab.Accept + " " + warning.Kind)
		asks = asks || !slices.Contains(accepted, warning.Kind)
	}
	if asks {
		return "", false, s.renderAccess(w, r, http.StatusOK, site, "Nothing was saved yet. Read the warning at the end of the form first.", tab)
	}
	opens, rest := accessOpens(site.Spec.Domain, site.Spec.Access, after)
	if network := s.networkOpens(r.Context(), site, site.Spec); network != "" {
		opens = append(opens, network)
	}
	if len(opens) == 0 {
		return "", true, nil
	}
	return "This changes who gets into " + site.Spec.Domain.String() + " and where its visitors are led:\n" + strings.Join(opens, "\n") + alsoChanges(rest), true, nil
}

// changeAccess runs after prepareAccess.
func (s *server) changeAccess(w http.ResponseWriter, r *http.Request) error {
	site, tab, _, ok, err := s.newAccess(w, r)
	if !ok {
		return err
	}
	return s.storeAccess(w, r, site, "Change the access settings of ", tab, false, func(spec *api.SiteSpec) { tab.Form.fill(spec) })
}

// newSitePassword reads the form for the user name and password. ok is false if it has
// answered. If the password stays, it returns "" for it.
func (s *server) newSitePassword(w http.ResponseWriter, r *http.Request) (site store.Site, tab accessTab, password string, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	password = r.PostForm.Get("password")
	tab = accessTabOf(site)
	tab.User = strings.TrimSpace(r.PostForm.Get("user"))
	if refused, err := s.refuseAccessForm(w, r, site, tab, true); refused || err != nil {
		return site, tab, "", false, err
	}
	tab.PasswordError = map[string]string{}
	if err := api.CheckSiteUser(tab.User); err != nil {
		tab.PasswordError["user"] = sentence(err)
	}
	switch {
	case password == "" && site.Spec.Access.BasicAuth != nil:
	case password == "":
		tab.PasswordError["password"] = "Enter a password."
	default:
		if err := api.CheckSitePassword(password); err != nil {
			tab.PasswordError["password"] = sentence(err)
		} else if len(tab.PasswordError) > 0 {
			tab.PasswordError["password"] = passwordAgain
		}
	}
	if len(tab.PasswordError) > 0 {
		return site, tab, "", false, s.renderAccess(w, r, http.StatusUnprocessableEntity, site, "", tab)
	}
	return site, tab, password, true, nil
}

const passwordAgain = "Enter the password again."

// prepareSitePassword checks everything about a new password except the code. The form itself
// says what happens.
func (s *server) prepareSitePassword(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, tab, _, ok, err := s.newSitePassword(w, r)
	if ok && s.networkOpens(r.Context(), site, site.Spec) != "" {
		return "", false, s.renderAccess(w, r, http.StatusConflict, site, texts.InEnglish(opensNetworkFirst), tab)
	}
	return "This sets the password of " + site.Spec.Domain.String() + ".", ok, err
}

// askSitePasswordAgain shows the form again if the code is missing or wrong.
func (s *server) askSitePasswordAgain(w http.ResponseWriter, r *http.Request, status int, codeError string) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	tab := accessTabOf(site)
	tab.User, tab.CodeError = strings.TrimSpace(r.PostForm.Get("user")), codeError
	if r.PostForm.Get("password") != "" {
		tab.PasswordError = map[string]string{"password": passwordAgain}
	}
	return s.renderAccess(w, r, status, site, "", tab)
}

// setSitePassword runs after prepareSitePassword and with a valid code. It has the agent hash
// a password, directly: what goes through the job queue is stored. The password is never
// shown, stored or logged here.
func (s *server) setSitePassword(w http.ResponseWriter, r *http.Request) error {
	site, tab, password, ok, err := s.newSitePassword(w, r)
	r.PostForm.Del("password")
	if !ok {
		return err
	}
	auth := api.BasicAuth{User: tab.User}
	if password == "" {
		auth.Hash = site.Spec.Access.BasicAuth.Hash
	} else if auth.Hash, err = s.hashSitePassword(r.Context(), password); err != nil {
		s.Log.Warn("a password of a site was not hashed", "site", site.Spec.Domain.String(), "error", err)
		return s.renderAccess(w, r, http.StatusBadGateway, site, "The server agent could not hash the password, so nothing was changed. Enter it again in a moment.", tab)
	}
	return s.storeAccess(w, r, site, "Set the password of ", tab, true, func(spec *api.SiteSpec) { spec.Access.BasicAuth = &auth })
}

func (s *server) hashSitePassword(ctx context.Context, password string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, hashTimeout)
	defer cancel()
	res, err := rpc.Call[api.SitePassword, api.SitePasswordHash](ctx, s.Agent, api.OpSiteHashPassword, api.SitePassword{Password: password}, nil)
	if err == nil && res.Hash == "" {
		err = errors.New("the agent returned no hash")
	}
	return res.Hash, err
}

// protectedSite returns the site whose password a form is to remove. ok is false if it has
// answered.
func (s *server) protectedSite(w http.ResponseWriter, r *http.Request) (site store.Site, tab accessTab, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	tab = accessTabOf(site)
	if versionOf(r) != site.Version() {
		return site, tab, false, s.renderAccess(w, r, http.StatusConflict, site, "This site was changed meanwhile, so nothing was done. This is its current state.", tab)
	}
	if refused, err := s.refuseAccessForm(w, r, site, tab, false); refused || err != nil {
		return site, tab, false, err
	}
	if site.Spec.Access.BasicAuth == nil {
		return site, tab, false, s.renderAccess(w, r, http.StatusConflict, site, "This site has no password.", tab)
	}
	return site, tab, true, nil
}

// preparePasswordRemoval checks everything about a removal except the code.
func (s *server) preparePasswordRemoval(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, ok, err := s.protectedSite(w, r)
	if !ok {
		return "", false, err
	}
	network := s.networkOpens(r.Context(), site, site.Spec)
	if network != "" {
		network = "\n" + network
	}
	return fmt.Sprintf("This removes the password of %s, which visitors have to enter with the user name %s now. Everybody on the internet can open the site then, as far as its other access settings let them.",
		site.Spec.Domain, site.Spec.Access.BasicAuth.User) + network, true, nil
}

// removeSitePassword runs after preparePasswordRemoval and with a valid code.
func (s *server) removeSitePassword(w http.ResponseWriter, r *http.Request) error {
	site, tab, ok, err := s.protectedSite(w, r)
	if !ok {
		return err
	}
	return s.storeAccess(w, r, site, "Remove the password of ", tab, false, func(spec *api.SiteSpec) { spec.Access.BasicAuth = nil })
}
