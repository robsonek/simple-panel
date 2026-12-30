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

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What a site reaches in the network is a part of its settings, see api.NetworkSpec. Three things can differ: the settings
// of the panel, what the agent has applied last, and whether the rules for it are in place. Only the last says whether the
// site is kept from the rest, so the label of the tab is about it, and "Closed" is there only if it is known. The forms
// follow the settings, because those are what a job sends.

// networkNow is what counts on the server.
type networkNow struct {
	statusLabel
	Text    texts.Text
	Closed  bool          // for certain
	Reason  string        // what the agent says about it, if the rules are not certain
	Applied *api.SiteSpec // the settings there, nil if they are not known
	Differs bool          // the panel has other settings for what the tab is about
	Waits   bool          // a job is about to bring them
	Stays   bool          // no job of the site is about to change anything
	Warning string        // what is wrong nevertheless
}

// recordOf returns the settings of a site that the agent has applied last, or nil if it has none or does not tell.
func (s *server) recordOf(ctx context.Context, site store.Site) (*api.SiteSpec, error) {
	sites, err := s.Store.Sites(ctx)
	if err != nil {
		return nil, err
	}
	var others api.SiteListQuery
	for _, other := range sites {
		if other.Spec.Domain != site.Spec.Domain {
			others.Except = append(others.Except, other.Spec.Domain)
		}
	}
	list, err := callAgent[api.SiteList](ctx, s, api.OpSiteList, others)
	if i := slices.IndexFunc(list.Sites, func(record api.SiteRecord) bool { return record.Spec.Domain == site.Spec.Domain }); err == nil && i >= 0 {
		return &list.Sites[i].Spec, nil
	}
	return nil, err
}

// networkOf asks the agent what a site reaches now. The answer is nil if there is none.
func (s *server) networkOf(ctx context.Context, site store.Site) (networkNow, *api.SiteNetwork) {
	domain := site.Spec.Domain
	unknown := statusLabel{texts.Of("sites_network.not_known"), "status-secondary"}
	answer, err := callAgentWithin[api.SiteNetwork](ctx, s, s.networkTimeout, api.OpSiteNetwork, api.SiteRef{Domain: domain})
	switch {
	case err != nil && s.absent(ctx, domain):
		return networkNow{statusLabel: statusLabel{texts.Of("sites_network.not_there"), "status-secondary"}, Text: texts.Of("common.site_not_there")}, nil
	case err != nil:
		return networkNow{statusLabel: unknown, Text: texts.Of("sites_network.now_no_answer", "reason", agentAnswer(err))}, nil
	}
	applied := answer.Applied
	now := networkNow{Applied: &applied, Stays: site.Status() != store.SiteWorking}
	now.Waits = !now.Stays && site.Job.Op == api.OpSiteApply // and not to delete the site, for example
	now.Differs = !sameNetwork(applied.Network, site.Spec.Network) || !sameTarget(applied.Proxy, site.Spec.Proxy) || applied.Enabled != site.Spec.Enabled
	problem := ""
	if answer.Problem != "" {
		problem = sentenceEnd(capital(oneLine(answer.Problem)))
	}
	switch {
	case answer.Rules == api.NetworkRulesLoaded:
		now.statusLabel, now.Closed = statusLabel{texts.Of("sites_network.closed"), "status-green"}, true
		now.Text = closedText(applied, len(applied.Network.Texts())+len(site.Spec.Network.Texts()) > 0)
		now.Warning = problem
	case answer.Rules == api.NetworkRulesMissing:
		now.statusLabel = statusLabel{texts.Of("sites_network.open_for_now"), "status-red"}
		now.Text, now.Reason = texts.Of("sites_network.now_no_rules"), problem
	case problem != "":
		now.statusLabel = statusLabel{texts.Of("sites_network.not_certain"), "status-orange"}
		now.Text, now.Reason = texts.Of("sites_network.now_maybe_open"), problem
	default:
		now.statusLabel = unknown
		now.Text = texts.Of("sites_network.now_not_known")
	}
	return now, &answer
}

// networkBroken says why the rules for what sites reach are not in place, or returns "". No site can be created then. That a
// site does not start although they are, or that something about one is not known, is no reason.
func networkBroken(server api.ServerStatus) string {
	if server.NetworkInPlace {
		return ""
	}
	return server.NetworkProblem
}

// stateThere returns the state in which the agent has a site, one of those of api.CheckedSite, or "" if it does not tell.
func (s *server) stateThere(ctx context.Context, domain ident.Domain) string {
	check, err := s.checkSites(ctx)
	if i := slices.IndexFunc(check.Sites, func(site api.CheckedSite) bool { return site.Domain == domain }); err == nil && i >= 0 {
		return check.Sites[i].State
	}
	return ""
}

// closedText says what a site reaches. listed: the exceptions stand right below.
func closedText(spec api.SiteSpec, listed bool) texts.Text {
	application, _ := ownTarget(spec)
	switch {
	case listed && application == nil:
		return texts.Of("sites_network.now_closed_here")
	case listed:
		return texts.Of("sites_network.now_closed_here_app")
	case application == nil:
		return texts.Of("sites_network.now_closed")
	}
	return texts.Of("sites_network.now_closed_app")
}

// applicationNote says of a proxy site what its owner would expect to be closed as well. It is what somebody breaks into there.
func applicationNote(spec api.SiteSpec) texts.Text {
	if spec.Proxy == nil {
		return nil
	}
	return texts.Of("sites_network.ask_application", "target", spec.Proxy)
}

// ownTarget returns the addresses and the port at which a site reaches the target of its requests without an exception, as the agent opens them: exactly these. There are none for a name, which it does not look up, and for an
// address that stands for another one.
func ownTarget(spec api.SiteSpec) (addresses []netip.Addr, port ident.Port) {
	if spec.Proxy == nil || spec.Network.NoTarget {
		return nil, port
	}
	target, err := url.Parse(spec.Proxy.String())
	if err != nil {
		return nil, port
	}
	number := target.Port()
	if number == "" {
		number = map[string]string{"http": "80", "https": "443"}[target.Scheme]
	}
	if port, err = ident.ParsePort(number); err != nil {
		return nil, port
	}
	here := []netip.Addr{localhost, netip.IPv6Loopback()}
	if target.Hostname() == "localhost" {
		return here, port
	}
	address, err := netip.ParseAddr(target.Hostname())
	if address = address.Unmap(); err != nil || slices.Contains(ident.Metadata, address) || address == ident.AzurePlatform || within(address, translatedNetworks) {
		return nil, port
	}
	if address.IsUnspecified() {
		return here, port
	}
	return []netip.Addr{address}, port
}

var (
	localhost = netip.AddrFrom4([4]byte{127, 0, 0, 1})

	translatedNetworks = []string{"64:ff9b::/32", "2002::/16"}
	// notInternet is what a site is refused, as the rules of the agent have it.
	notInternet = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3",
		"::/96", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8"}
)

func within(address netip.Addr, networks []string) bool {
	return slices.ContainsFunc(networks, func(network string) bool { return netip.MustParsePrefix(network).Contains(address) })
}

// opensTarget returns what the target of a proxy site opens for it that it does not reach with the settings before, or nil.
// Every site reaches name servers, the websites and the databases of this server, and the internet. But an address
// that this server has itself is no part of the internet, and no exception for a network opens it. The panel does not know
// which ones it has, so it says "if".
func opensTarget(before, after api.SiteSpec) texts.Text {
	addresses, port := ownTarget(after)
	present, presentPort := ownTarget(before)
	number, opens, ifHere := port.String(), false, true
	for _, address := range addresses {
		here, public := address.IsLoopback(), !within(address, notInternet)
		access := api.NetworkAccess{Network: netip.PrefixFrom(address, address.BitLen()), Port: &port}
		covered := slices.ContainsFunc(before.Network.Networks, func(other api.NetworkAccess) bool { return other.Covers(access) })
		switch {
		case number == "53" || (here || public) && (number == "80" || number == "443") || address == localhost && number == "3306":
		case presentPort == port && slices.Contains(present, address):
		case (here || public || covered) && slices.Contains(before.Network.Ports, port):
		default:
			opens, ifHere = true, ifHere && (public || covered)
		}
	}
	switch {
	case !opens:
		return nil
	case ifHere:
		return texts.Of("sites_network.application_if_here", "target", after.Proxy)
	}
	return texts.Of("sites_network.application_at", "target", after.Proxy)
}

// opensInNetwork says what these settings give to a site in the network that the server refuses it now, or may refuse it, or
// nothing. Whoever sends them needs a code for that, also if it was given for them once: what the server has instead can
// have come from somebody who wanted it closed. What is not known is not taken for open. A site that the server certainly
// does not have loses nothing.
func (s *server) opensInNetwork(ctx context.Context, site store.Site, after api.SiteSpec) []texts.Text {
	gives := exceptionNames(after.Network)
	// With nothing else before, for the case that nobody can say.
	if target := opensTarget(api.SiteSpec{}, after); target != nil {
		gives = append(gives, target)
	}
	if len(gives) == 0 {
		return nil
	}
	spec, err := s.recordOf(ctx, site)
	if spec == nil {
		if s.neverThere(ctx, site.Spec.Domain) {
			return nil
		}
		reason := texts.Of("sites_network.opens_not_told")
		if err != nil {
			reason = aboutAgent(err)
		}
		return []texts.Text{texts.Of("sites_network.opens_maybe_more", "reason", reason, "exceptions", gives)}
	}
	now := spec.Network
	var more []texts.Text
	for _, port := range after.Network.Ports {
		if !slices.Contains(now.Ports, port) {
			more = append(more, texts.Of("sites_network.port_here", "port", port))
		}
	}
	for _, access := range after.Network.Networks {
		if !slices.ContainsFunc(now.Networks, func(other api.NetworkAccess) bool { return other.Covers(access) }) {
			more = append(more, accessName(access))
		}
	}
	if target := opensTarget(*spec, after); target != nil {
		more = append(more, target)
	}
	if len(more) == 0 {
		return nil
	}
	return []texts.Text{texts.Of("sites_network.opens_more", "exceptions", more)}
}

func applicationName(spec api.SiteSpec) texts.Text {
	return texts.Of("sites_network.application_at", "target", spec.Proxy)
}

// notRestricted is for a point of a question about the network of a proxy site.
func notRestricted(spec api.SiteSpec) texts.Text {
	return texts.Of("sites_network.ask_not_restricted", "target", spec.Proxy)
}

func sameNetwork(a, b api.NetworkSpec) bool {
	return a.NoTarget == b.NoTarget && slices.Equal(a.Texts(), b.Texts())
}

func sameTarget(a, b *ident.ProxyTarget) bool { return a == b || a != nil && b != nil && *a == *b }

// networkSettings says in a few words what a site reaches.
func networkSettings(spec api.NetworkSpec) texts.Text {
	if exceptions := exceptionNames(spec); len(exceptions) > 0 {
		return texts.Of("sites_network.in_short_except", "exceptions", exceptions)
	}
	return texts.Of("sites_network.in_short_closed")
}

// exceptionNames is api.NetworkSpec.Texts for a page.
func exceptionNames(spec api.NetworkSpec) (names []texts.Text) {
	for _, port := range spec.Ports {
		names = append(names, texts.Of("sites_network.port_here", "port", port))
	}
	for _, access := range spec.Networks {
		names = append(names, accessName(access))
	}
	return names
}

func accessName(access api.NetworkAccess) texts.Text {
	address := access
	if address.Port = nil; access.Port == nil {
		return texts.Verbatim(access.Text())
	}
	return texts.Of("sites_network.address_port", "address", address.Text(), "port", access.Port)
}

// networkTab is the data of the tab.
type networkTab struct {
	Exceptions []exceptionRow // of the settings, until the server has told about them
	Full       bool           // there can be no more

	Port, Network, NetworkPort string // of the forms
	Errors                     map[string]texts.Text

	Resend bool       // the forms can be sent again although a job runs
	Locked texts.Text // why the forms cannot be used, see lockReason

	View   *networkView // what the page asks for afterwards otherwise
	AtOnce string       // the address of the tab with it, for a browser without a script
}

func readNetworkTab(form url.Values) networkTab {
	field := func(name string) string { return strings.TrimSpace(form.Get(name)) }
	return networkTab{Port: field("port"), Network: field("network"), NetworkPort: field("network_port"), Errors: map[string]texts.Text{}}
}

// Unfolded reports whether the forms that allow something are to be seen at once: they have come back.
func (tab networkTab) Unfolded() bool {
	return tab.Port+tab.Network+tab.NetworkPort != "" || len(tab.Errors) > 0
}

func (s *server) renderNetwork(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, tab networkTab) error {
	tab.Locked, tab.AtOnce = s.lockReason(r.Context(), site), fmt.Sprintf("/sites/%d/network?now=1", site.ID)
	tab.Exceptions = exceptionRows(site.Spec.Network, nil)
	tab.Full = len(tab.Exceptions) >= api.MaxNetworkExceptions
	if r.Method == http.MethodGet && r.Form.Has("now") { // without a script, nothing is loaded afterwards
		tab.View = new(s.networkViewOf(r.Context(), site, tab.Locked != nil))
	}
	return s.renderSite(w, r, status, "sites_network", site, notice, tab)
}

func (s *server) siteNetworkPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderNetwork(w, r, http.StatusOK, site, nil, networkTab{})
}

// networkChange is what a form of the tab does.
type networkChange struct {
	Title texts.Text // of the job
	After api.NetworkSpec
	Lines []texts.Text // what the question says about this change
	// Before are the exceptions that nobody was asked about yet although the job brings them, see networkOpens.
	Before api.NetworkSpec

	Question texts.Text // see networkToChange
	// Opens reports that something comes along that the server refuses now. With it, a form that needs no code for its own sake
	// needs one too. The question says what it is.
	Opens bool
}

// alongside says for a question what else a job changes that brings these settings of a site to the server, which has now. Of the
// network it only says what the server has and nobody has asked to change.
func alongside(now, panel, sent api.SiteSpec) (lines []texts.Text) {
	var forgotten []texts.Text
	names := exceptionNames(now.Network)
	for i, text := range now.Network.Texts() {
		if !slices.Contains(panel.Network.Texts(), text) && !slices.Contains(sent.Network.Texts(), text) {
			forgotten = append(forgotten, names[i])
		}
	}
	if len(forgotten) > 0 {
		lines = append(lines, texts.Point(texts.Of("sites_network.ask_also_forgotten", "exceptions", forgotten)))
	}
	now.Network = sent.Network
	if now.Fingerprint() == sent.Fingerprint() {
		return lines
	}
	named := differences(now, sent)
	changed := texts.Of("sites_network.ask_also_changed")
	if len(named) == 0 {
		return append(lines, texts.Point(changed, texts.Of("sites_network.ask_also_unnamed")))
	}
	return append(append(lines, texts.Point(changed)), named...)
}

// differences names what these settings change of a site besides its network, as far as there are words for it.
func differences(now, sent api.SiteSpec) (lines []texts.Text) {
	if now.Proxy != nil && !sameTarget(now.Proxy, sent.Proxy) {
		lines = append(lines, texts.Point(texts.Of("sites_network.ask_also_replaced", "target", now.Proxy)))
	}
	return slices.Concat(lines, siteOpens(now, sent), otherChanges(now, sent))
}

// alongside asks the server for that.
func (s *server) alongside(ctx context.Context, site store.Site, sent api.SiteSpec) []texts.Text {
	record, err := s.recordOf(ctx, site)
	switch {
	case record != nil:
		return append(alongside(*record, site.Spec, sent), s.programsRestart(ctx, *record, sent)...)
	case s.neverThere(ctx, site.Spec.Domain):
		return nil
	}
	reason := texts.Of("sites_network.ask_also_not_told")
	if err != nil {
		reason = agentAnswer(err)
	}
	return []texts.Text{texts.Point(texts.Of("sites_network.ask_also_not_known", "reason", reason))}
}

// neverThere reports whether the server certainly has no settings of a site.
func (s *server) neverThere(ctx context.Context, domain ident.Domain) bool {
	return s.absent(ctx, domain) || s.stateThere(ctx, domain) == api.SiteIncomplete
}

func withNetwork(spec api.SiteSpec, network api.NetworkSpec) api.SiteSpec {
	spec.Network = network
	return spec
}

// networkPlan says what a form does to the network of a site. It returns a notice if there is nothing to do or it cannot be
// done, and what is wrong with a field in the Errors of the tab.
type networkPlan func(ctx context.Context, site store.Site, tab *networkTab, form url.Values) (change networkChange, notice texts.Text)

// networkToChange returns the site of a form and what the form does. ok is false if it has answered.
func (s *server) networkToChange(w http.ResponseWriter, r *http.Request, plan networkPlan) (site store.Site, change networkChange, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	visitOf(r).bringsNetwork = true
	tab := readNetworkTab(r.PostForm)
	refuse := func(status int, notice texts.Text) (store.Site, networkChange, bool, error) {
		return site, change, false, s.renderNetwork(w, r, status, site, notice, tab)
	}
	switch {
	case versionOf(r) != site.Version():
		return refuse(http.StatusConflict, networkChanged)
	case site.Status() == store.SiteWorking:
		tab.Resend = true
		return refuse(http.StatusConflict, texts.Of("common.site_busy_nothing_done"))
	case s.lockReason(r.Context(), site) != nil:
		return refuse(http.StatusConflict, nil)
	}
	change, notice := plan(r.Context(), site, &tab, r.PostForm)
	switch {
	case notice != nil:
		return refuse(http.StatusConflict, notice)
	case len(tab.Errors) > 0:
		return refuse(http.StatusUnprocessableEntity, nil)
	}
	if err := change.After.Check(); err != nil {
		return refuse(http.StatusUnprocessableEntity, texts.Of("sites_network.nothing_done", "reason", ruleText(err)))
	}
	// The job brings all settings of the site, and not only this change.
	lines := append(change.Lines, s.alongside(r.Context(), site, withNetwork(site.Spec, change.After))...)
	if opens := s.opensInNetwork(r.Context(), site, withNetwork(site.Spec, change.Before)); len(opens) > 0 {
		change.Opens = true
		lines = append(lines, texts.Point(append([]texts.Text{texts.Of("sites_network.ask_also_opens")}, opens...)...))
	}
	after := withNetwork(site.Spec, change.After)
	if opens, _ := s.opensForVisitors(r.Context(), site, after, nil, func(*api.SiteSpec) {}); len(opens) > 0 {
		change.Opens = true
		for _, line := range opens {
			if !isSaid(lines, line) {
				lines = append(lines, line)
			}
		}
	}
	change.Question = texts.Lines(lines...)
	return site, change, true, nil
}

var networkChanged = texts.Of("common.site_changed_meanwhile")

// prepareNetwork checks everything about a change except the code, and says what it does.
func (s *server) prepareNetwork(plan networkPlan) prepare {
	return func(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
		_, change, ok, err := s.networkToChange(w, r, plan)
		visitOf(r).needsCode = change.Opens
		return change.Question, ok, err
	}
}

// changeNetwork runs after prepareNetwork. What it stores was made from the version of the site that the question was about,
// and only that version gets it.
func (s *server) changeNetwork(plan networkPlan) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		site, change, ok, err := s.networkToChange(w, r, plan)
		if !ok {
			return err
		}
		if change.Opens && !visitOf(r).needsCode { // since a moment ago
			return s.renderNetwork(w, r, http.StatusConflict, site, networkChanged, readNetworkTab(r.PostForm))
		}
		changed, err := s.updateSite(r, site, func(spec *api.SiteSpec) { spec.Network = change.After }, change.Title)
		if errors.Is(err, store.ErrSiteChanged) { // a moment ago
			if site, err = s.siteOf(r); err != nil {
				return err
			}
			return s.renderNetwork(w, r, http.StatusConflict, site, networkChanged, readNetworkTab(r.PostForm))
		}
		return s.siteJob(w, r, api.OpSiteApply, change.Title, changed, err)
	}
}

// allowPort is a networkPlan.
func (s *server) allowPort(ctx context.Context, site store.Site, tab *networkTab, _ url.Values) (change networkChange, notice texts.Text) {
	before := site.Spec.Network
	if len(before.Texts()) >= api.MaxNetworkExceptions {
		return change, texts.Of("sites_network.no_more")
	}
	port, err := ident.ParsePort(tab.Port)
	switch {
	case tab.Port == "":
		tab.Errors["port"] = texts.Of("sites_network.port_missing")
	case err != nil:
		tab.Errors["port"] = ruleText(err)
	case slices.Contains(before.Ports, port):
		tab.Errors["port"] = texts.Of("sites_network.port_allowed")
	case port.String() == "3306":
		tab.Errors["port"] = texts.Of("sites_network.port_databases")
	case slices.Contains([]string{"53", "80", "443"}, port.String()): // names and the websites
		tab.Errors["port"] = texts.Of("sites_network.port_needs_none")
	default:
		if reason := s.refusedPort(ctx, port); reason != nil {
			tab.Errors["port"] = reason
		}
	}
	if len(tab.Errors) > 0 {
		return change, nil
	}
	name := site.Spec.Domain.String()
	lines := []texts.Text{
		texts.Of("sites_network.ask_port", "site", name, "port", port),
		texts.Point(texts.Of("sites_network.ask_port_opens")),
		texts.Point(texts.Of("sites_network.whole_site")),
	}
	after := before
	after.Ports = append(slices.Clone(before.Ports), port)
	return networkChange{Title: texts.Of("titles.network_allow_port", "port", port, "site", name), Lines: lines, After: after, Before: before}, nil
}

// refusedPort asks the agent whether a port is one that nobody can rely on, and returns why it cannot be allowed then. Such a
// port is no target of a proxy either, for the same reason. Without an answer it returns nil: the agent looks again when it
// applies the site.
func (s *server) refusedPort(ctx context.Context, port ident.Port) texts.Text {
	target, err := ident.ParseProxyTarget("http://127.0.0.1:" + port.String())
	if err != nil {
		return ruleText(err)
	}
	verdict, err := callAgent[api.TargetVerdict](ctx, s, api.OpSiteCheckTarget, api.SiteTarget{Target: target})
	if err != nil || verdict.Refusal == "" {
		return nil
	}
	return texts.OnlyEnglish(sentence(errors.New(verdict.Refusal)))
}

// allowNetwork is a networkPlan.
func (s *server) allowNetwork(_ context.Context, site store.Site, tab *networkTab, _ url.Values) (change networkChange, notice texts.Text) {
	before := site.Spec.Network
	if len(before.Texts()) >= api.MaxNetworkExceptions {
		return change, texts.Of("sites_network.no_more")
	}
	access, ok := tab.access(before)
	if !ok {
		return change, nil
	}
	name := site.Spec.Domain.String()
	opens := texts.Of("sites_network.ask_network", "site", name, "network", accessName(access))
	if access.Port != nil {
		opens = texts.Of("sites_network.ask_network_port", "site", name, "network", accessName(access))
	}
	lines := []texts.Text{opens, texts.Point(texts.Of("sites_network.whole_site"))}
	if !access.Network.IsSingleIP() {
		lines = append(lines, texts.Point(texts.Of("sites_network.ask_network_opens", "first", access.Network.Addr(), "last", lastAddress(access.Network))),
			texts.Point(texts.Of("sites_network.ask_network_containers")), texts.Point(texts.Of("sites_network.ask_network_stays")))
	}
	var secrets []string
	for _, address := range ident.Metadata {
		if access.Network.Contains(address) {
			secrets = append(secrets, address.String())
		}
	}
	if len(secrets) > 0 {
		lines = append(lines, texts.Point(texts.Of("sites_network.ask_network_secrets", "addresses", secrets)))
	}
	after := before
	after.Networks = append(slices.Clone(before.Networks), access)
	return networkChange{Title: texts.Of("titles.network_allow", "network", accessName(access), "site", name), Lines: lines, After: after, Before: before}, nil
}

// addressAndPort takes apart what stands together in the list of the tab, in any language, and in most logs, such as
// "10.0.0.5 port 5432" and "10.0.0.5:5432", also with the time behind it. Anything else is returned as it is, without a port.
func addressAndPort(typed string) (network, port string) {
	if both, err := netip.ParseAddrPort(typed); err == nil {
		return both.Addr().String(), strconv.Itoa(int(both.Port()))
	}
	for _, word := range strings.Fields(typed) {
		if _, err := strconv.Atoi(word); err == nil && port == "" {
			port = word
		} else if _, err := ident.ParseNetwork(word); err == nil && network == "" {
			network = word
		}
	}
	if network == "" || port == "" {
		return typed, ""
	}
	return network, port
}

// networkMistake says what is wrong with what somebody has entered as a network, which he may have from a log, or returns nil.
func networkMistake(typed string) texts.Text {
	bare := strings.TrimSuffix(strings.TrimPrefix(typed, "["), "]")
	if _, err := netip.ParseAddr(bare); err == nil && bare != typed {
		return texts.Of("sites_network.network_in_brackets", "address", bare)
	}
	network, err := ident.ParseNetwork(typed)
	switch {
	case errors.Is(err, ident.ErrEverybody):
		return texts.Of("sites_network.network_all")
	case err != nil: // or nothing was entered
		return texts.Of("sites_network.network_missing")
	}
	address := network.Addr()
	if err := (api.NetworkAccess{Network: network}).Check(); err != nil && !address.IsPrivate() && !address.IsLoopback() && !address.IsUnspecified() && !address.IsLinkLocalUnicast() && !slices.Contains(ident.Metadata, address) && address != ident.AzurePlatform {
		return texts.Of("sites_network.network_public", "network", network)
	} else if err != nil {
		return ruleText(err)
	}
	return nil
}

// access reads the exception for a network. ok is false if the tab says at a field what is wrong.
func (tab *networkTab) access(before api.NetworkSpec) (access api.NetworkAccess, ok bool) {
	if tab.NetworkPort == "" {
		tab.Network, tab.NetworkPort = addressAndPort(tab.Network)
	}
	if mistake := networkMistake(tab.Network); mistake != nil {
		tab.Errors["network"] = mistake
	} else if network, err := ident.ParseNetwork(tab.Network); err != nil {
		tab.Errors["network"] = ruleText(err)
	} else {
		access.Network = network
	}
	if tab.NetworkPort != "" {
		port, err := ident.ParsePort(tab.NetworkPort)
		if err != nil {
			tab.Errors["network_port"] = ruleText(err)
		} else if port.String() == "53" {
			tab.Errors["network_port"] = texts.Of("sites_network.port_needs_none")
		}
		access.Port = &port
	}
	if i := slices.IndexFunc(before.Networks, func(other api.NetworkAccess) bool { return other.Covers(access) }); len(tab.Errors) == 0 && i >= 0 {
		tab.Errors["network"] = texts.Of("sites_network.network_allowed", "exception", accessName(before.Networks[i]))
	}
	return access, len(tab.Errors) == 0
}

func lastAddress(network netip.Prefix) netip.Addr {
	address := network.Addr().AsSlice()
	for bit := network.Bits(); bit < 8*len(address); bit++ {
		address[bit/8] |= 0x80 >> (bit % 8)
	}
	last, _ := netip.AddrFromSlice(address) // it has the length of an address
	return last
}

// removeException is a networkPlan.
func (s *server) removeException(_ context.Context, site store.Site, _ *networkTab, form url.Values) (change networkChange, notice texts.Text) {
	before, name := site.Spec.Network, site.Spec.Domain.String()
	exceptions := before.Texts()
	i := slices.Index(exceptions, form.Get("exception"))
	if i < 0 {
		return change, texts.Of("sites_network.gone")
	}
	after, covered := before, -1
	if at := i - len(before.Ports); at < 0 {
		after.Ports = slices.Delete(slices.Clone(before.Ports), i, i+1)
	} else {
		after.Networks = slices.Delete(slices.Clone(before.Networks), at, at+1)
		covered = slices.IndexFunc(after.Networks, func(other api.NetworkAccess) bool { return other.Covers(before.Networks[at]) })
	}
	exception := exceptionNames(before)[i]
	lines := []texts.Text{texts.Of("sites_network.ask_remove", "site", name, "exception", exception), texts.Point(texts.Of("sites_network.ends_there"))}
	if covered >= 0 {
		lines = []texts.Text{texts.Of("sites_network.ask_remove_covered", "site", name, "exception", exception, "other", accessName(after.Networks[covered]))}
	}
	if left := exceptionNames(after); len(left) > 0 {
		lines = append(lines, texts.Point(texts.Of("sites_network.ask_remove_left", "exceptions", left)))
	} else {
		lines = append(lines, texts.Point(texts.Of("sites_network.ask_remove_none_left")))
	}
	return networkChange{Title: texts.Of("titles.network_remove", "exception", exception, "site", name), Lines: lines, After: after, Before: after}, nil
}
