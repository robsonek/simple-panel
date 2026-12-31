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

	Errors map[string]texts.Text // by field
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

// parseNetworks reads a field with addresses and networks, each once, until the first that is wrong.
func parseNetworks(typed string) (networks []netip.Prefix, wrong string, err error) {
	for word := range strings.FieldsFuncSeq(typed, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' }) {
		network, err := ident.ParseNetwork(word)
		if err != nil {
			return networks, word, err
		}
		if !slices.Contains(networks, network) {
			networks = append(networks, network)
		}
	}
	return networks, "", nil
}

// fill writes the form into the settings of a site. If a field is wrong, it returns
// false and notes in Errors what is wrong with it. The password is not part of the
// form and stays as it is.
func (f *accessForm) fill(spec *api.SiteSpec) bool {
	f.Errors = map[string]texts.Text{}
	access := api.AccessSpec{
		MainDomainOnly: f.MainDomainOnly, HTTP3: f.HTTP3, CloudflareOnly: f.CloudflareOnly, BasicAuth: spec.Access.BasicAuth,
	}
	refuseLine := func(line int, err error) { // nil if it has not two or three words
		if f.Errors[api.FieldRedirects] == nil {
			reason := texts.Of("sites_access.redirect_parts")
			if err != nil {
				reason = ruleText(err)
			}
			f.Errors[api.FieldRedirects] = texts.Of("sites_access.line", "line", line, "reason", reason)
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
			refuseLine(number, nil)
			continue
		}
		code, _ := strconv.Atoi(words[2]) // 0 is no code either
		access.Redirects = append(access.Redirects, api.Redirect{From: words[0], To: words[1], Code: code})
		lines = append(lines, number)
	}
	blocked, wrong, err := parseNetworks(f.Blocked)
	if access.BlockedIPs = blocked; errors.Is(err, ident.ErrEverybody) {
		f.Errors[api.FieldBlocked] = texts.Of("sites_access.blocks_all", "network", wrong)
	} else if err != nil {
		f.Errors[api.FieldBlocked] = ruleText(err)
	}
	// One field may be wrong in a way that hides nothing of the other.
	names := append([]ident.Domain{spec.Domain}, spec.Aliases...)
	if err := (api.AccessSpec{Redirects: access.Redirects}).Check(names); err != nil {
		refuseLine(lines[err.Index], err.Reason)
	}
	if err := (api.AccessSpec{BlockedIPs: access.BlockedIPs}).Check(names); err != nil && f.Errors[api.FieldBlocked] == nil {
		f.Errors[api.FieldBlocked] = ruleText(err.Reason)
	}
	spec.Access = access
	return len(f.Errors) == 0
}

// sameWords compares two fields. A browser sends other ends of lines than those of the page.
func sameWords(a, b string) bool { return slices.Equal(strings.Fields(a), strings.Fields(b)) }

// noteDifferences notes at each field what the site has there now instead.
func (f *accessForm) noteDifferences(now api.AccessSpec) {
	f.Errors = map[string]texts.Text{}
	stored := accessFormOf(now)
	list := func(field, typed, stored string, entries []string) {
		switch {
		case sameWords(typed, stored):
		case len(entries) == 0:
			f.Errors[field] = texts.Of("sites_access.has_nothing")
		default:
			f.Errors[field] = texts.Of("sites_access.has_now", "entries", plain(entries))
		}
	}
	list(api.FieldRedirects, f.Redirects, stored.Redirects, redirectLines(now))
	list(api.FieldBlocked, f.Blocked, stored.Blocked, blockedNames(now.BlockedIPs))
	for field, on := range map[string][2]bool{
		"main_domain_only": {f.MainDomainOnly, stored.MainDomainOnly}, "http3": {f.HTTP3, stored.HTTP3}, "cloudflare_only": {f.CloudflareOnly, stored.CloudflareOnly},
	} {
		switch {
		case on[0] == on[1]:
		case on[1]:
			f.Errors[field] = texts.Of("sites_access.has_on")
		default:
			f.Errors[field] = texts.Of("sites_access.has_off")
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

// missingIn returns those of from that are not in others.
func missingIn[T comparable](from, others []T) []T {
	return slices.DeleteFunc(slices.Clone(from), func(s T) bool { return slices.Contains(others, s) })
}

// redirectNames is for the audit log, and redirectTexts for a page.
func redirectNames(access api.AccessSpec) []string {
	var list []string
	for _, r := range access.Redirects {
		list = append(list, fmt.Sprintf("%s to %s (%d)", r.From, r.To, r.Code))
	}
	return list
}

func redirectTexts(redirects []api.Redirect) []texts.Text {
	list := make([]texts.Text, len(redirects))
	for i, r := range redirects {
		list[i] = texts.Of("sites_access.redirect", "from", r.From, "to", r.To, "code", r.Code)
	}
	return list
}

// accessChanges says for the audit log how settings differ. It has no hash.
func accessChanges(before, after api.AccessSpec) string {
	var changes []string
	compare := func(what string, before, after []string) {
		if added := missingIn(after, before); len(added) > 0 {
			changes = append(changes, what+" added: "+shortList(added))
		}
		if removed := missingIn(before, after); len(removed) > 0 {
			changes = append(changes, what+" removed: "+shortList(removed))
		}
	}
	turned := func(what string, before, after bool) {
		if before != after {
			changes = append(changes, what+": "+onOff(after))
		}
	}
	compare("redirects", redirectNames(before), redirectNames(after))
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
	Stored   accessForm      // what the panel has
	Warnings []accessWarning // about what the form asks for, which was not saved
	Accept   string          // their kinds, which the form then sends to save it nevertheless

	User          string                // of the form for the password
	PasswordError map[string]texts.Text // by field of that form
	CodeError     texts.Text            // of the code in that form
	PasswordTyped bool                  // that form comes back
	PasswordOpens []texts.Text          // what its job also opens
	PasswordRead  string                // says that this was read, see questionID

	Address string     // of the user
	Now     *accessNow // nil if it is loaded afterwards
	AtOnce  string     // where the tab has it without JavaScript
	Resend  bool       // the forms can be sent again although a job runs
	Locked  texts.Text // why the forms cannot be used, see lockReason
}

// OpenBlocked reports whether the blocked addresses are unfolded: something in the field is not what the panel has.
func (tab accessTab) OpenBlocked() bool {
	return tab.Form.Errors[api.FieldBlocked] != nil || !sameWords(tab.Form.Blocked, tab.Stored.Blocked)
}

// OpenRedirects does the same for the redirects.
func (tab accessTab) OpenRedirects() bool {
	return tab.Form.Errors[api.FieldRedirects] != nil || !sameWords(tab.Form.Redirects, tab.Stored.Redirects)
}

func accessTabOf(site store.Site) accessTab {
	form := accessFormOf(site.Spec.Access)
	tab := accessTab{Form: form, Stored: form}
	if auth := site.Spec.Access.BasicAuth; auth != nil {
		tab.User = auth.User
	}
	return tab
}

func (s *server) renderAccess(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, tab accessTab) error {
	tab.Locked = s.lockReason(r.Context(), site)
	tab.Address = visitOf(r).addr.String()
	tab.AtOnce = sitePathOf(site) + "/access?now=1"
	if r.Method == http.MethodGet && r.Form.Has("now") { // without a script, nothing is loaded afterwards
		tab.Now = new(s.accessOf(r, site, false))
	}
	return s.renderSite(w, r, status, "sites_access", site, notice, tab)
}

func (s *server) siteAccessPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderAccess(w, r, http.StatusOK, site, nil, accessTabOf(site))
}

// cloudflareReport says where the names of a site lead, for the
// "cloudflare-names" block.
type cloudflareReport struct {
	On       bool         // the site only answers Cloudflare
	Problems []texts.Text // what would keep visitors out
}

// cloudflareProblems says why visitors may not reach a site through Cloudflare, or
// returns nothing if they do.
func (s *server) cloudflareProblems(r *http.Request, site store.Site) []texts.Text {
	names, err := callAgentWithin[api.CloudflareNames](r.Context(), s, lookupTimeout, api.OpSiteCloudflare, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil {
		return []texts.Text{texts.Of("sites_access.names_not_checked")}
	}
	var problems []texts.Text
	for _, name := range names.Elsewhere {
		switch len(name.Addresses) {
		case 0:
			problems = append(problems, texts.Of("sites_access.name_nowhere", "name", name.Name))
		case 1:
			problems = append(problems, texts.Of("sites_access.name_elsewhere", "name", name.Name, "address", name.Addresses[0]))
		default:
			addresses := make([]texts.Text, len(name.Addresses))
			for i, address := range name.Addresses {
				addresses[i] = texts.Verbatim(address.String())
			}
			problems = append(problems, texts.Of("sites_access.name_elsewhere_all", "name", name.Name, "addresses", addresses))
		}
	}
	for _, name := range names.Unknown {
		problems = append(problems, texts.Of("sites_access.name_not_known", "name", name))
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
	return s.renderBlock(w, r, "sites_access", "cloudflare-names", cloudflareReport{site.Spec.Access.CloudflareOnly, s.cloudflareProblems(r, site)})
}

// accessWarning is about a change that may keep out more people than somebody
// expects. The user accepts it by its Kind: the text can differ a moment later, for
// example in the addresses of a name.
type accessWarning struct {
	Kind string
	Text []texts.Text
}

func (s *server) accessWarnings(r *http.Request, site store.Site, after api.AccessSpec) []accessWarning {
	var warnings []accessWarning
	before, address := site.Spec.Access, visitOf(r).addr
	covers := func(network netip.Prefix) bool { return network.Contains(address) }
	if i := slices.IndexFunc(after.BlockedIPs, covers); i >= 0 && !slices.ContainsFunc(before.BlockedIPs, covers) {
		text := texts.Of("sites_access.blocks_you", "address", address)
		if name := networkName(after.BlockedIPs[i]); name != address.String() {
			text = texts.Of("sites_access.blocks_your_network", "address", address, "network", name)
		}
		warnings = append(warnings, accessWarning{"own-address", []texts.Text{text}})
	}
	if after.CloudflareOnly && !before.CloudflareOnly {
		if problems := s.cloudflareProblems(r, site); len(problems) > 0 {
			warnings = append(warnings, accessWarning{"cloudflare", append(problems, texts.Of("sites_access.names_needed"))})
		}
	}
	return warnings
}

// refuseAccessForm answers a form of the tab that cannot be used now, with what was
// typed. It returns false if it can.
func (s *server) refuseAccessForm(w http.ResponseWriter, r *http.Request, site store.Site, tab accessTab, password bool) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version() && password:
		return true, s.renderAccess(w, r, http.StatusConflict, site, texts.Of("sites_access.changed_password"), tab)
	case versionOf(r) != site.Version():
		tab.Form.noteDifferences(site.Spec.Access)
		return true, s.renderAccess(w, r, http.StatusConflict, site, texts.Of("sites_access.changed"), tab)
	case site.Status() == store.SiteWorking:
		notice := texts.Of("common.site_busy_nothing_saved")
		if password {
			notice = texts.Of("sites_access.busy_password")
		}
		tab.Resend = true
		return true, s.renderAccess(w, r, http.StatusConflict, site, notice, tab)
	case s.lockReason(r.Context(), site) != nil:
		return true, s.renderAccess(w, r, http.StatusConflict, site, nil, tab)
	}
	return false, nil
}

// storeAccess stores new access settings and starts the job that applies them.
func (s *server) storeAccess(w http.ResponseWriter, r *http.Request, site store.Site, title texts.Text, tab accessTab, password bool, change func(*api.SiteSpec)) error {
	changed, err := s.updateSite(r, site, change, title)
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
		return site, tab, after, false, s.renderAccess(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	return site, tab, spec.Access, true, nil
}

// prepareAccess checks everything about new settings except the code, which is only needed for
// some of them.
func (s *server) prepareAccess(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, tab, after, ok, err := s.newAccess(w, r)
	if !ok {
		return nil, false, err
	}
	// Asked once: the form that asks has the kinds of what it asks about.
	tab.Warnings = s.accessWarnings(r, site, after)
	accepted, asks := strings.Fields(r.PostForm.Get("accept")), false
	for _, warning := range tab.Warnings {
		tab.Accept = strings.TrimSpace(tab.Accept + " " + warning.Kind)
		asks = asks || !slices.Contains(accepted, warning.Kind)
	}
	if asks {
		return nil, false, s.renderAccess(w, r, http.StatusOK, site, texts.Of("sites_access.read_first"), tab)
	}
	before := site.Spec.Access
	opens := accessOpens(site.Spec.Domain, before, after)
	opens = append(opens, s.opensOnServer(r.Context(), site, withAccess(site.Spec, after), opens)...)
	if len(opens) == 0 {
		return nil, true, nil
	}
	lines := append([]texts.Text{texts.Of("sites_access.ask_change", "site", site.Spec.Domain)}, opens...)
	if rest := accessRest(before, after); len(rest) > 0 {
		lines = append(append(lines, texts.Of("sites_access.ask_also")), rest...)
	}
	return texts.Lines(lines...), true, nil
}

// changeAccess runs after prepareAccess.
func (s *server) changeAccess(w http.ResponseWriter, r *http.Request) error {
	site, tab, _, ok, err := s.newAccess(w, r)
	if !ok {
		return err
	}
	return s.storeAccess(w, r, site, texts.Of("titles.access_change", "site", site.Spec.Domain), tab, false, func(spec *api.SiteSpec) { tab.Form.fill(spec) })
}

// newSitePassword reads the form for the user name and password. ok is false if it has
// answered. If the password stays, it returns "" for it.
func (s *server) newSitePassword(w http.ResponseWriter, r *http.Request) (site store.Site, tab accessTab, password string, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	password = r.PostForm.Get("password")
	tab = accessTabOf(site)
	tab.User, tab.PasswordTyped = strings.TrimSpace(r.PostForm.Get("user")), true
	if refused, err := s.refuseAccessForm(w, r, site, tab, true); refused || err != nil {
		return site, tab, "", false, err
	}
	tab.PasswordError = map[string]texts.Text{}
	if problem := userNameProblem(tab.User); problem != nil {
		tab.PasswordError["user"] = problem
	}
	switch {
	case password == "" && site.Spec.Access.BasicAuth != nil:
	case password == "":
		tab.PasswordError["password"] = texts.Of("sites_access.password_missing")
	default:
		if err := api.CheckSitePassword(password); err != nil {
			tab.PasswordError["password"] = ruleText(err)
		} else if len(tab.PasswordError) > 0 {
			tab.PasswordError["password"] = passwordAgain
		}
	}
	if len(tab.PasswordError) > 0 {
		opens, description := s.passwordOpens(r.Context(), site)
		tab.say(r, opens, description)
		return site, tab, "", false, s.renderAccess(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	return site, tab, password, true, nil
}

var passwordAgain = texts.Of("sites_access.password_again")

// userNameProblem says what is wrong with the name that goes with the password of a site or in front of the panel, or returns nil.
func userNameProblem(user string) texts.Text {
	if user == "" {
		return texts.Of("sites_access.user_missing")
	}
	if err := api.CheckSiteUser(user); err != nil {
		return ruleText(err)
	}
	return nil
}

func withAccess(spec api.SiteSpec, access api.AccessSpec) api.SiteSpec {
	spec.Access = access
	return spec
}

// say has the form for the password show what else it opens, and send that this was read. It needs that each time that it comes
// back, or whoever has read it already would have to do so again.
func (tab *accessTab) say(r *http.Request, opens []texts.Text, description texts.Text) {
	if len(opens) > 0 {
		tab.PasswordOpens, tab.PasswordRead = opens, readID(r, description)
	}
}

// passwordOpens says what else the job of a new password opens, and with what the form says that this was read.
func (s *server) passwordOpens(ctx context.Context, site store.Site) (opens []texts.Text, description texts.Text) {
	opens = s.opensBesidesPassword(ctx, site, site.Spec)
	return opens, texts.Lines(append([]texts.Text{texts.Of("sites_access.ask_password", "site", site.Spec.Domain)}, opens...)...)
}

// prepareSitePassword checks everything about a new password except the code. The form itself
// says what happens. If the job opens something else, the form comes back with that, and never leads elsewhere: whoever wants a
// password must not open the site first.
func (s *server) prepareSitePassword(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, tab, _, ok, err := s.newSitePassword(w, r)
	if !ok {
		return nil, false, err
	}
	opens, description := s.passwordOpens(r.Context(), site)
	switch {
	case !unread(r, opens, description):
		return description, true, nil
	case r.PostForm.Get(confirmPasskeyField) == beginPasskey: // the script sends the form then
		askBrowser(w, []byte(`{"ask":true}`))
		return nil, false, nil
	}
	tab.say(r, opens, description)
	tab.PasswordError["password"] = passwordAgain
	return nil, false, s.renderAccess(w, r, http.StatusConflict, site, texts.Of("common.also_opens"), tab)
}

// askSitePasswordAgain shows the form again if the code is missing or wrong.
func (s *server) askSitePasswordAgain(w http.ResponseWriter, r *http.Request, status int, codeError texts.Text) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	tab := accessTabOf(site)
	tab.User, tab.CodeError, tab.PasswordTyped = strings.TrimSpace(r.PostForm.Get("user")), codeError, true
	if r.PostForm.Get("password") != "" {
		tab.PasswordError = map[string]texts.Text{"password": passwordAgain}
	}
	opens, description := s.passwordOpens(r.Context(), site)
	tab.say(r, opens, description)
	return s.renderAccess(w, r, status, site, nil, tab)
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
		opens, description := s.passwordOpens(r.Context(), site)
		tab.say(r, opens, description)
		return s.renderAccess(w, r, http.StatusBadGateway, site, texts.Of("sites_access.not_hashed"), tab)
	}
	return s.storeAccess(w, r, site, texts.Of("titles.access_password", "site", site.Spec.Domain), tab, true, func(spec *api.SiteSpec) { spec.Access.BasicAuth = &auth })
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
		return site, tab, false, s.renderAccess(w, r, http.StatusConflict, site, texts.Of("common.site_changed_meanwhile"), tab)
	}
	if refused, err := s.refuseAccessForm(w, r, site, tab, false); refused || err != nil {
		return site, tab, false, err
	}
	if site.Spec.Access.BasicAuth == nil {
		return site, tab, false, s.renderAccess(w, r, http.StatusConflict, site, texts.Of("sites_access.no_password"), tab)
	}
	return site, tab, true, nil
}

// preparePasswordRemoval checks everything about a removal except the code.
func (s *server) preparePasswordRemoval(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, _, ok, err := s.protectedSite(w, r)
	if !ok {
		return nil, false, err
	}
	auth, after := site.Spec.Access.BasicAuth, site.Spec
	after.Access.BasicAuth = nil
	first := texts.Of("sites_access.ask_remove", "site", site.Spec.Domain, "user", auth.User)
	if record, err := s.recordOf(r.Context(), site); err == nil && record != nil && record.Access.BasicAuth != nil && *record.Access.BasicAuth == *auth && record.Enabled {
		first = texts.Of("sites_access.ask_remove_now", "site", site.Spec.Domain, "user", auth.User)
	}
	lines := append([]texts.Text{texts.Sentences(first, texts.Of("sites_access.ask_remove_opens"))}, s.opensBesidesPassword(r.Context(), site, after)...)
	return texts.Lines(lines...), true, nil
}

// removeSitePassword runs after preparePasswordRemoval and with a valid code.
func (s *server) removeSitePassword(w http.ResponseWriter, r *http.Request) error {
	site, tab, ok, err := s.protectedSite(w, r)
	if !ok {
		return err
	}
	return s.storeAccess(w, r, site, texts.Of("titles.access_password_remove", "site", site.Spec.Domain), tab, false, func(spec *api.SiteSpec) { spec.Access.BasicAuth = nil })
}
