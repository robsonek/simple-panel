package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What a site reaches in the network is a part of its settings, see api.NetworkSpec. Three things can differ: the settings
// of the panel, what the agent has applied last, and whether the rules for it are in place. Only the last two say what
// counts, so the label of the tab is about them, and "Closed" is there only if both are known. The forms follow the
// settings, because those are what a job sends.

// networkNow is what counts on the server.
type networkNow struct {
	statusLabel
	Text    texts.Text
	Closed  bool             // for certain
	Reason  string           // what the agent says about it, if the rules are not certain
	Network *api.NetworkSpec // what the agent has applied last, nil if that is not known
	Applied api.SiteSpec     // all settings there, as far as they are known
	Differs bool             // the panel has other settings for what the tab is about
	Waits   bool             // a job is about to bring them
	Stays   bool             // no job of the site is about to change anything
	Warning string           // what is wrong nevertheless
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
// It also tells about the exceptions that only the panel has.
func (s *server) networkOf(ctx context.Context, site store.Site) (networkNow, *api.SiteNetwork) {
	domain := site.Spec.Domain
	unknown := statusLabel{texts.Of("sites_network.not_known"), "status-secondary"}
	answer, err := s.askNetwork(ctx, domain, site.Spec.Network)
	switch {
	case err != nil && s.absent(ctx, domain):
		return networkNow{statusLabel: statusLabel{texts.Of("sites_network.not_there"), "status-secondary"}, Text: texts.Of("sites_network.now_not_there")}, nil
	case err != nil:
		return networkNow{statusLabel: unknown, Text: texts.Of("sites_network.now_no_answer", "reason", agentSays(err))}, nil
	case answer.Rules == "":
		return networkNow{statusLabel: unknown, Text: texts.Of("sites_network.now_not_told")}, nil
	}
	applied := site.Spec
	if answer.Applied != nil {
		applied = *answer.Applied
	}
	applied.Network = answer.Network
	now := networkNow{Network: &answer.Network, Applied: applied, Stays: site.Status() != store.SiteWorking}
	now.Waits = !now.Stays && site.Job.Op == api.OpSiteApply // and not to delete the site, for example
	now.Differs = !sameNetwork(applied.Network, site.Spec.Network) || !sameTarget(applied.Proxy, site.Spec.Proxy) || applied.Enabled != site.Spec.Enabled
	problem := ""
	if answer.Problem != "" {
		problem = sentenceEnd(capital(oneLine(answer.Problem)))
	}
	switch {
	case !answer.Network.Closed && (answer.Rules != api.NetworkRulesUnknown || !s.maybeClosed(ctx, site)):
		now.statusLabel = statusLabel{texts.Of("sites_network.open"), "status-orange"}
		now.Text = texts.Of("sites_network.now_open")
	case !answer.Network.Closed:
		now.statusLabel = statusLabel{texts.Of("sites_network.not_certain"), "status-orange"}
		now.Text, now.Reason = texts.Of("sites_network.now_maybe_closed"), problem
	case answer.Rules == api.NetworkRulesLoaded:
		now.statusLabel, now.Closed = statusLabel{texts.Of("sites_network.closed"), "status-green"}, true
		now.Text = closedText(applied, site.Spec.Network)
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

// maybeClosed reports whether the rules may still be those of a closed site, although the record says that it is open: they
// change after it. A job that has succeeded has seen them.
func (s *server) maybeClosed(ctx context.Context, site store.Site) bool {
	server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	known := err == nil && !server.NetworkUnknown
	settled := siteSettled(site) || known && networkBroken(server) != "" && !s.wasClosed(ctx, site)
	return !networkCertain(api.SiteSpec{Domain: site.Spec.Domain}, server, known, settled)
}

// networkBroken says why the rules for what sites reach are not in place, or returns "". No site can be closed then. That a
// closed site does not start although they are, or that something about one is not known, is no reason.
func networkBroken(server api.ServerStatus) string {
	if server.NetworkInPlace {
		return ""
	}
	return server.NetworkProblem
}

// networkCertain reports whether what a site reaches is what its settings on the server say. known: the agent has told about
// the rules. The rules of a site that is opened change after its record. A job that has succeeded has seen them, see settled.
func networkCertain(spec api.SiteSpec, server api.ServerStatus, known, settled bool) bool {
	problem := networkBroken(server)
	if spec.Network.Closed {
		return known && problem == ""
	}
	if !known {
		return settled
	}
	return (settled || problem == "") && !stillRefused(server, spec.Domain)
}

// stillRefused reports whether the agent names a site among the open ones for which the rules are still those of a closed one.
// It does so in its text about what is wrong with them, and names no other open site there.
func stillRefused(server api.ServerStatus, domain ident.Domain) bool {
	words := strings.FieldsFunc(server.NetworkProblem, func(r rune) bool { return r == ' ' || r == ',' || r == ':' || r == ';' })
	return slices.ContainsFunc(words, func(word string) bool { return strings.TrimSuffix(word, ".") == domain.String() })
}

// wasClosed reports whether the network of a site was closed by its last job that has succeeded, or was to be closed by one
// since. Then a job that has failed can have left it closed, also before the agent has looked, see stillRefused. If somebody
// has closed it behind the panel, only the agent knows. What is not known here counts as closed.
func (s *server) wasClosed(ctx context.Context, site store.Site) bool {
	jobs, err := s.Store.SiteJobs(ctx, site.Spec.Domain, 50)
	if err != nil {
		s.Log.Error("cannot read the jobs of a site", "site", site.Spec.Domain.String(), "error", err)
		return true
	}
	for _, job := range jobs {
		var req api.SiteApply
		if err := json.Unmarshal(job.Payload, &req); err != nil || req.Network.Closed {
			return true
		}
		if job.Status == store.JobSucceeded {
			return false
		}
	}
	return true
}

// stateThere returns the state in which the agent has a site, one of those of api.CheckedSite, or "" if it does not tell.
func (s *server) stateThere(ctx context.Context, domain ident.Domain) string {
	check, err := s.checkSites(ctx)
	if i := slices.IndexFunc(check.Sites, func(site api.CheckedSite) bool { return site.Domain == domain }); err == nil && i >= 0 {
		return check.Sites[i].State
	}
	return ""
}

// closedText says what a closed site reaches. panel is what the settings of the panel allow, which the page lists below.
func closedText(spec api.SiteSpec, panel api.NetworkSpec) texts.Text {
	application, _ := ownTarget(spec)
	exceptions, listed := exceptionNames(spec.Network), sameNetwork(spec.Network, panel)
	waiting := len(exceptions) == 0 && len(panel.Texts()) > 0
	switch {
	case waiting && application == nil:
		return texts.Of("sites_network.now_closed_none_yet")
	case waiting:
		return texts.Of("sites_network.now_closed_none_yet_app")
	case len(exceptions) == 0 && application == nil:
		return texts.Of("sites_network.now_closed")
	case len(exceptions) == 0:
		return texts.Of("sites_network.now_closed_app")
	case listed && application == nil:
		return texts.Of("sites_network.now_closed_here")
	case listed:
		return texts.Of("sites_network.now_closed_here_app")
	case application == nil:
		return texts.Of("sites_network.now_closed_other", "exceptions", exceptions)
	}
	return texts.Of("sites_network.now_closed_other_app", "exceptions", exceptions)
}

// applicationNote says of a proxy site what its owner would expect to be closed as well. It is what somebody breaks into there.
func applicationNote(spec api.SiteSpec) string {
	if spec.Proxy == nil {
		return ""
	}
	return " That is about the SSH sessions and cron jobs of the site. The application behind it, at " + spec.Proxy.String() + ", is no part of the site: nothing here restricts it, and it reaches what it reached before."
}

// ownTarget returns the addresses and the port at which a site reaches the target of its requests without an exception when its
// network is closed, as the agent opens them: exactly these. There are none for a name, which it does not look up, and for an
// address that stands for another one.
func ownTarget(spec api.SiteSpec) (addresses []netip.Addr, port ident.Port) {
	if spec.Proxy == nil {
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
	// notInternet is what a closed site is refused, as the rules of the agent have it.
	notInternet = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3",
		"::/96", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8"}
)

func within(address netip.Addr, networks []string) bool {
	return slices.ContainsFunc(networks, func(network string) bool { return netip.MustParsePrefix(network).Contains(address) })
}

// opensTarget returns what the target of a proxy site opens for it that it does not reach with the settings before, or "".
// Every closed site reaches name servers, the websites and the databases of this server, and the internet. But an address
// that this server has itself is no part of the internet, and no exception for a network opens it. The panel does not know
// which ones it has, so it says "if".
func opensTarget(before, after api.SiteSpec) string {
	addresses, port := ownTarget(after)
	present, presentPort := ownTarget(before)
	number, opens, ifHere := port.String(), false, true
	for _, address := range addresses {
		here, public := address.IsLoopback(), !within(address, notInternet)
		access := api.NetworkAccess{Network: netip.PrefixFrom(address, address.BitLen()), Port: &port}
		covered := slices.ContainsFunc(before.Network.Networks, func(other api.NetworkAccess) bool { return covers(other, access) })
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
		return ""
	case ifHere:
		return applicationName(after) + ", if that is an address of this server"
	}
	return applicationName(after)
}

// websites is what every closed site reaches at the ports 80 and 443 of this server: over TCP, at each of its addresses.
const websites = "the websites on this server (not over HTTP/3)"

// withoutPort says what a closed site reaches at a port of this server without an exception, and what an exception adds to
// that, which is for TCP and UDP and for each address of this server. added is empty if that is everything or nothing.
func withoutPort(spec api.SiteSpec, port ident.Port) (stays, added string) {
	switch port.String() {
	case "53":
		return "name servers", ""
	case "80":
		return "the websites on this server, over TCP", "UDP at this port"
	case "443":
		return "the websites on this server, over TCP", "UDP at this port, which HTTP/3 uses"
	case "3306":
		return "its own databases, over TCP at 127.0.0.1", "the other addresses of this server at this port, and UDP"
	}
	if addresses, own := ownTarget(spec); own == port && slices.ContainsFunc(addresses, netip.Addr.IsLoopback) {
		return "the application behind it, over TCP at " + spec.Proxy.String(), "the other addresses of this server at this port, and UDP"
	}
	return "", ""
}

// withoutAccess is withoutPort for an exception for a network. Without a port, that opens ping as well.
func withoutAccess(spec api.SiteSpec, access api.NetworkAccess) (stays, added string) {
	if access.Port != nil && access.Port.String() == "53" {
		return "name servers", ""
	}
	var parts []string
	if access.Port == nil {
		parts, added = append(parts, "name servers at port 53"), "everything else there"
	}
	if addresses, own := ownTarget(spec); slices.ContainsFunc(addresses, access.Network.Contains) && (access.Port == nil || *access.Port == own) {
		parts = append(parts, "the application behind it, over TCP at "+spec.Proxy.String())
		if added == "" {
			added = "UDP at this port"
			if !access.Network.IsSingleIP() {
				added += ", and the other addresses in this network"
			}
		}
	}
	return enumerate(parts), added
}

// networkOpens says what these settings give to a site in the network that the server refuses it now, or may refuse it, or
// returns "". Whoever sends them needs a code for that, also if it was given for them once: what the server has instead can
// have come from somebody who wanted it closed. What is not known is not taken for open. A site that the server certainly
// does not have loses nothing.
func (s *server) networkOpens(ctx context.Context, site store.Site, after api.SiteSpec) string {
	gives := after.Network.Texts()
	// With nothing else before, for the case that nobody can say.
	if target := opensTarget(api.SiteSpec{}, after); after.Network.Closed && target != "" {
		gives = append(gives, target)
	}
	if after.Network.Closed && len(gives) == 0 {
		return ""
	}
	const reaches = "the site, and whoever has broken into it, then reaches everything on this server and in its private networks."
	spec, err := s.recordOf(ctx, site)
	if spec == nil {
		if s.neverThere(ctx, site.Spec.Domain) {
			if !after.Network.Closed { // its creation has failed, maybe before new ones were closed
				text := "The server does not have this site yet, and this creates it with an open network: " + reaches
				if whyNotClosed(s.serverNow(ctx)) == "" {
					text += " If it is to be closed, as new sites are, choose \"Close the network\" on its tab Network first."
				}
				return text
			}
			return ""
		}
		reason := "The agent cannot tell at present what the server has for this site."
		if err != nil {
			reason = agentProblem(err)
		}
		if !after.Network.Closed {
			return reason + " So it is not known whether the network of the site is closed on the server. If it is, this opens it: " + reaches
		}
		return reason + " So it is not known whether the server refuses the site what the settings of the panel allow: " + enumerate(gives) + ". If it does, this allows it, also for whoever has broken into the site."
	}
	now := spec.Network
	if !now.Closed {
		return ""
	}
	if !after.Network.Closed {
		return "On the server, the network of the site is " + networkInShort(now) + ". This opens it: " + reaches
	}
	var more []string
	for _, port := range after.Network.Ports {
		if !slices.Contains(now.Ports, port) {
			more = append(more, api.NetworkSpec{Ports: []ident.Port{port}}.Texts()...)
		}
	}
	for _, access := range after.Network.Networks {
		if !slices.ContainsFunc(now.Networks, func(other api.NetworkAccess) bool { return covers(other, access) }) {
			more = append(more, access.Text())
		}
	}
	if target := opensTarget(*spec, after); target != "" {
		more = append(more, target)
	}
	if len(more) == 0 {
		return ""
	}
	return "The server refuses the site now what the settings of the panel allow: " + enumerate(more) + ". This allows it, also for whoever has broken into the site."
}

func applicationName(spec api.SiteSpec) string {
	return "the application behind it, at " + spec.Proxy.String()
}

// notRestricted is a line of a question about the network of a proxy site.
func notRestricted(spec api.SiteSpec) string {
	return "- Not restricted: " + applicationName(spec) + ". It is no part of the site, and nothing here restricts it."
}

// prepareSettings is for a form that sends all settings of a site, and that needs no code for its own sake.
func (s *server) prepareSettings(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	if versionOf(r) != site.Version() || site.Status() == store.SiteWorking || s.lockReason(r.Context(), site) != "" {
		visitOf(r).unasked = true
		return "", true, nil // the form does nothing then, and says why
	}
	opens := s.networkOpens(r.Context(), site, site.Spec)
	if opens == "" {
		return "", true, nil
	}
	return "This brings the server to all settings of " + site.Spec.Domain.String() + " in the panel, also those of its network.\n" + opens, true, nil
}

// updateSettings is store.UpdateSite for a form with prepareSettings. If that has not looked at what the settings open,
// because the form could not be used, nothing is changed, although it could be a moment later.
func (s *server) updateSettings(r *http.Request, site store.Site, change func(*api.SiteSpec), title string) (store.Site, error) {
	if visitOf(r).unasked {
		if versionOf(r) != site.Version() {
			return store.Site{}, store.ErrSiteChanged
		}
		return store.Site{}, store.ErrSiteBusy
	}
	return s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), change, title, visitOf(r).session.UserID, time.Now())
}

// opensNetworkFirst answers a form that cannot name what it would open, because it says itself what it does.
const opensNetworkFirst = "Nothing was done, because this would also open what the server refuses the site in the network now, or it is not known at present whether it would. First bring the server to the settings of the panel: \"Try again\" on this page, if it is there, or \"Apply the settings again\" on the overview. That says what it opens and asks for a code. If nothing is wrong there, the agent did not answer for a moment, and you can try this again."

func sameNetwork(a, b api.NetworkSpec) bool {
	return a.Closed == b.Closed && slices.Equal(a.Texts(), b.Texts())
}

func sameTarget(a, b *ident.ProxyTarget) bool { return a == b || a != nil && b != nil && *a == *b }

// networkInShort says in a few words what a site reaches.
func networkInShort(spec api.NetworkSpec) string { return texts.InEnglish(networkSettings(spec)) }

func networkSettings(spec api.NetworkSpec) texts.Text {
	switch exceptions := exceptionNames(spec); {
	case !spec.Closed:
		return texts.Of("sites_network.in_short_open")
	case len(exceptions) == 0:
		return texts.Of("sites_network.in_short_closed")
	default:
		return texts.Of("sites_network.in_short_except", "exceptions", exceptions)
	}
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
	Exceptions  []exceptionRow // of the settings, until the server has told about them
	Full        bool           // there can be no more
	CannotClose texts.Text     // why, if the site is open
	Own         bool           // a closed site reaches the application behind it

	Port, Network, NetworkPort string     // of the forms
	CameBack                   texts.Text // the same in words or what was ticked, if the page has no form for it any more
	Errors                     map[string]texts.Text

	Resend bool   // the forms can be sent again although a job runs
	Locked string // why the forms cannot be used, see lockReason

	Ticked []string     // the boxes of a form that comes back, see networkViewOf
	View   *networkView // what the page asks for afterwards otherwise
	AtOnce string       // the address of the tab with it, for a browser without a script
}

func readNetworkTab(form url.Values) networkTab {
	field := func(name string) string { return strings.TrimSpace(form.Get(name)) }
	return networkTab{Port: field("port"), Network: field("network"), NetworkPort: field("network_port"), Ticked: form["keep"], Errors: map[string]texts.Text{}}
}

// Unfolded reports whether the forms that allow something are to be seen at once: they have come back.
func (tab networkTab) Unfolded() bool { return tab.typed() != nil || len(tab.Errors) > 0 }

// typed says what somebody has entered in one of the two forms, or returns nil.
func (tab networkTab) typed() texts.Text {
	short := func(text string) string {
		if text = oneLine(text); len(text) > 100 {
			return strings.ToValidUTF8(text[:100], "") + " ..."
		}
		return text
	}
	switch port, network, networkPort := short(tab.Port), short(tab.Network), short(tab.NetworkPort); {
	case port != "":
		return texts.Of("sites_network.port_here", "port", port)
	case network != "" && networkPort != "":
		return texts.Of("sites_network.entered_only_port", "address", network, "port", networkPort)
	case network != "":
		return texts.Verbatim(network)
	case networkPort != "":
		return texts.Of("sites_network.entered_no_address", "port", networkPort)
	}
	return nil
}

func (s *server) renderNetwork(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, tab networkTab) error {
	tab.Locked, tab.AtOnce = s.lockReason(r.Context(), site), fmt.Sprintf("/sites/%d/network?now=1", site.ID)
	tab.Exceptions = exceptionRows(site.Spec, networkNow{}, nil)
	own, _ := ownTarget(site.Spec)
	tab.Own = own != nil
	tab.Full = len(tab.Exceptions) >= api.MaxNetworkExceptions
	if !site.Spec.Network.Closed {
		if server := s.serverNow(r.Context()); server != nil && networkBroken(*server) != "" {
			tab.CannotClose = cannotClose(networkBroken(*server))
		}
	}
	if typed := tab.typed(); typed != nil && (!site.Spec.Network.Closed || tab.Full) {
		tab.CameBack = texts.Of("sites_network.came_back_entered", "what", typed)
	} else if ports := tickedPorts(tab.Ticked); site.Spec.Network.Closed && len(ports) > 0 {
		tab.CameBack = texts.Of("sites_network.came_back_ticked", "what", atMost(portNames(ports)))
	}
	if len(tab.Ticked) > 0 || r.Method == http.MethodGet && r.Form.Has("now") { // without a script, nothing is loaded afterwards
		tab.View = new(s.networkViewOf(r.Context(), site, tab.Ticked, tab.Locked != ""))
	}
	return s.renderSite(w, r, status, "sites_network", site, notice, tab)
}

// cannotClose says why no network of a site can be closed at present.
func cannotClose(problem string) texts.Text {
	return texts.Of("sites_network.cannot_close", "problem", sentenceEnd(problem), "command", networkCommand)
}

func (s *server) siteNetworkPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderNetwork(w, r, http.StatusOK, site, nil, networkTab{})
}

// networkLine is what the overview says about the network of a site.
type networkLine struct {
	Site int64
	networkNow
	Refused *networkRefusal // the newest one, nil if there is none
}

// siteNetworkLine is a part of the overview that is loaded separately.
func (s *server) siteNetworkLine(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	now, answer := s.networkOf(r.Context(), site)
	return s.renderBlock(w, "sites_show", "network-line", networkLine{site.ID, now, newestRefusal(answer)})
}

// Exceptions says how many count now.
func (n networkNow) Exceptions() string {
	if !n.Closed || len(n.Network.Texts()) == 0 {
		return ""
	}
	return counted(len(n.Network.Texts()), "exception")
}

// networkChange is what a form of the tab does.
type networkChange struct {
	Title string // of the job
	After api.NetworkSpec
	Lines []string // what the question says about this change
	// Before are the exceptions that nobody was asked about yet although the job brings them, see networkOpens. An opening
	// needs none, because its question says that it opens everything.
	Before *api.NetworkSpec

	Question string // see networkToChange
	// Opens is what comes along that the server refuses now, for a form that needs no code for its own sake. With it, that
	// form needs one too. It is a part of the question.
	Opens string
}

// alongside says for a question what else a job changes that brings these settings of a site to the server, which has now. Of the
// network it only says what the server has and nobody has asked to change.
func alongside(now, panel, sent api.SiteSpec) (lines []string) {
	if panel.Network.Closed && sent.Network.Closed && !now.Network.Closed {
		lines = append(lines, "- Closed as well: the network of the site, which is still open on the server.")
	}
	var forgotten []string
	for _, text := range now.Network.Texts() {
		if !slices.Contains(panel.Network.Texts(), text) && !slices.Contains(sent.Network.Texts(), text) {
			forgotten = append(forgotten, text)
		}
	}
	if len(forgotten) > 0 {
		lines = append(lines, "- Forgotten: what the server still allows, "+enumerate(forgotten)+".")
	}
	now.Network = sent.Network
	if now.Fingerprint() == sent.Fingerprint() {
		return lines
	}
	named := differences(now, sent)
	text := "- Changed as well: the server does not have all settings of the panel for this site yet, and this brings them."
	if len(named) == 0 {
		text += " Which ones differ is not said here: it can be the password, the certificate or the limits of PHP."
	}
	return append(append(lines, text), named...)
}

// differences names what these settings change of a site besides its network, as far as there are words for it.
func differences(now, sent api.SiteSpec) (lines []string) {
	if now.Proxy != nil && !sameTarget(now.Proxy, sent.Proxy) {
		lines = append(lines, "- Replaced: the application behind it at "+now.Proxy.String()+", which gets the requests now.")
	}
	lines = append(lines, siteOpens(now, sent)...)
	if text := otherChanges(now, sent); text != "" {
		lines = append(lines, "- Also: "+text+".")
	}
	return lines
}

// alongside asks the server for that. Whoever has asked about ports in this request has done so before.
func (s *server) alongside(ctx context.Context, site store.Site, sent api.SiteSpec) []string {
	answer, err := s.askNetwork(ctx, site.Spec.Domain, api.NetworkSpec{})
	switch {
	case err == nil && answer.Applied != nil:
		return alongside(*answer.Applied, site.Spec, sent)
	case err != nil && s.neverThere(ctx, site.Spec.Domain):
		return nil
	}
	reason := "The agent does not tell what the server has now."
	if err != nil {
		reason = agentSays(err)
	}
	return []string{"- Not known: what else this changes. It brings all settings of the site in the panel to the server, also the application behind a reverse proxy and whether the site is enabled, and forgets exceptions that only the server has. " + reason}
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
	tab := readNetworkTab(r.PostForm)
	refuse := func(status int, notice texts.Text) (store.Site, networkChange, bool, error) {
		return site, change, false, s.renderNetwork(w, r, status, site, notice, tab)
	}
	switch {
	case versionOf(r) != site.Version():
		return refuse(http.StatusConflict, networkChanged)
	case site.Status() == store.SiteWorking:
		tab.Resend = true
		return refuse(http.StatusConflict, texts.Of("sites_network.job_not_ended"))
	case s.lockReason(r.Context(), site) != "":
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
		return refuse(http.StatusUnprocessableEntity, texts.Of("sites_network.nothing_done", "reason", sentence(err)))
	}
	// The job brings all settings of the site, and not only this change.
	lines := append(change.Lines, s.alongside(r.Context(), site, withNetwork(site.Spec, change.After))...)
	if change.Before != nil {
		if change.Opens = s.networkOpens(r.Context(), site, withNetwork(site.Spec, *change.Before)); change.Opens != "" {
			lines = append(lines, "- At the same time: "+change.Opens)
		}
	}
	change.Question = strings.Join(lines, "\n")
	return site, change, true, nil
}

var networkChanged = texts.Of("sites_network.changed_meanwhile")

// prepareNetwork checks everything about a change except the code, and says what it does.
func (s *server) prepareNetwork(plan networkPlan) prepare {
	return func(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
		_, change, ok, err := s.networkToChange(w, r, plan)
		visitOf(r).needsCode = change.Opens != ""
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
		if change.Opens != "" && !visitOf(r).needsCode { // since a moment ago
			return s.renderNetwork(w, r, http.StatusConflict, site, networkChanged, readNetworkTab(r.PostForm))
		}
		changed, err := s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), func(spec *api.SiteSpec) { spec.Network = change.After },
			change.Title, visitOf(r).session.UserID, time.Now())
		if errors.Is(err, store.ErrSiteChanged) { // a moment ago
			if site, err = s.siteOf(r); err != nil {
				return err
			}
			return s.renderNetwork(w, r, http.StatusConflict, site, networkChanged, readNetworkTab(r.PostForm))
		}
		return s.siteJob(w, r, api.OpSiteApply, change.Title, changed, err)
	}
}

// closeNetwork is a networkPlan.
func (s *server) closeNetwork(ctx context.Context, site store.Site, _ *networkTab, form url.Values) (change networkChange, notice texts.Text) {
	name := site.Spec.Domain.String()
	if site.Spec.Network.Closed {
		return change, texts.Of("sites_network.closed_already")
	}
	if reason := whyNotClosed(s.serverNow(ctx)); reason != "" {
		return change, texts.Of("sites_network.nothing_changed", "reason", reason)
	}
	kept, err := keptExceptions(form)
	if err != nil {
		return change, texts.Of("sites_network.nothing_changed", "reason", sentence(err))
	}
	if reason := s.notOffered(ctx, site.Spec.Domain, kept); reason != nil {
		return change, reason
	}
	stays := "the internet, its databases, " + websites + " and name servers"
	if own, _ := ownTarget(site.Spec); own != nil {
		stays += ", and the application behind it at " + site.Spec.Proxy.String()
	}
	lines := []string{"This closes the network of " + name + ".", "- Stays: " + stays + "."}
	if site.Spec.Proxy != nil {
		lines = append(lines, notRestricted(site.Spec)+" Only the SSH sessions and cron jobs of the site are closed.")
	}
	if allowed := kept.Texts(); len(allowed) > 0 {
		lines = append(lines, "- Allowed as well: "+enumerate(allowed)+", over TCP and UDP. That is whoever is there now or later, and for everything that runs in the site, and so also for whoever has broken into it.")
		lines = append(lines, s.today(ctx, site.Spec.Domain, kept)...)
	}
	lines = append(lines,
		"- Refused from then on: everything else on this server, such as a mail server, SSH, the panel, containers, services that you have set up yourself and the applications behind other sites, and everything in private networks.",
		s.reachedLately(ctx, site, kept, form),
		"- Ends: each connection to one of these that the site has at that moment.",
		"- Try it afterwards: have the site send a mail, such as one for a lost password, and use what needs another server or service.",
		"- If something does not work any more: the tab Network lists what was refused and what the site has reached before, and its log most likely has \"Connection refused\" or \"Could not connect to server\", or for UDP \"Operation not permitted\". Allow just that there, or let the site reach everything again.")
	return networkChange{Title: "Close the network of " + name, Lines: lines, After: kept, Before: &kept}, nil
}

// openNetwork is a networkPlan.
func (s *server) openNetwork(_ context.Context, site store.Site, _ *networkTab, _ url.Values) (change networkChange, notice texts.Text) {
	name := site.Spec.Domain.String()
	if !site.Spec.Network.Closed {
		return change, texts.Of("sites_network.open_already")
	}
	lines := []string{
		"This opens the network of " + name + ". The site, and whoever has broken into it, then reaches everything on this server and in its private networks.",
		"- On this server: also the applications behind other sites, past their passwords, and mail servers, SSH, containers, the panel and everything else that waits for connections, now or later.",
		"- In private networks: every other server and device that this one reaches.",
	}
	if site.Spec.Proxy != nil {
		lines = append(lines, notRestricted(site.Spec))
	}
	if allowed := site.Spec.Network.Texts(); len(allowed) > 0 {
		lines = append(lines, "- Forgotten: what you have allowed one by one, "+enumerate(allowed)+". If you close the network again, it begins without that.")
	}
	return networkChange{Title: "Open the network of " + name, Lines: lines}, nil
}

const forWholeSite = "- For whom: everything that runs in the site, and so also whoever has broken into it."

// allowPort is a networkPlan.
func (s *server) allowPort(ctx context.Context, site store.Site, tab *networkTab, _ url.Values) (change networkChange, notice texts.Text) {
	before := site.Spec.Network
	if notice = noExceptionFor(before); notice != nil {
		return change, notice
	}
	port, err := ident.ParsePort(tab.Port)
	switch {
	case tab.Port == "":
		tab.Errors["port"] = texts.Of("sites_network.port_missing")
	case err != nil:
		tab.Errors["port"] = texts.Verbatim(sentence(err))
	case slices.Contains(before.Ports, port):
		tab.Errors["port"] = texts.Of("sites_network.port_allowed")
	case port.String() == "53":
		tab.Errors["port"] = texts.Of("sites_network.port_of_names")
	default:
		if reason := s.refusedPort(ctx, port); reason != "" {
			tab.Errors["port"] = texts.Verbatim(reason)
		}
	}
	if len(tab.Errors) > 0 {
		return change, nil
	}
	name := site.Spec.Domain.String()
	lines := []string{
		fmt.Sprintf("This lets %s reach port %s of this server, over TCP and UDP.", name, port),
		"- What that opens: whatever waits for connections there, now or later, whoever it belongs to. If it is the application of another site, this one gets to it past its password.",
		forWholeSite,
	}
	lines = slices.Insert(lines, 1, s.today(ctx, site.Spec.Domain, api.NetworkSpec{Ports: []ident.Port{port}})...)
	if stays, added := withoutPort(site.Spec, port); stays != "" {
		lines = append(lines, "- Not needed for: "+stays+". The site reaches that without an exception.", "- What is new: "+added+".")
	}
	after := before
	after.Ports = append(slices.Clone(before.Ports), port)
	return networkChange{Title: fmt.Sprintf("Allow port %s of this server for %s", port, name), Lines: lines, After: after, Before: &before}, nil
}

// refusedPort asks the agent whether a port is one that nobody can rely on, and returns why it cannot be allowed then. Such a
// port is no target of a proxy either, for the same reason. Without an answer it returns "": the agent looks again when it
// applies the site.
func (s *server) refusedPort(ctx context.Context, port ident.Port) string {
	target, err := ident.ParseProxyTarget("http://127.0.0.1:" + port.String())
	if err != nil {
		return sentence(err)
	}
	verdict, err := callAgent[api.TargetVerdict](ctx, s, api.OpSiteCheckTarget, api.SiteTarget{Target: target})
	if err != nil || verdict.Refusal == "" {
		return ""
	}
	return sentence(errors.New(verdict.Refusal))
}

// allowNetwork is a networkPlan.
func (s *server) allowNetwork(ctx context.Context, site store.Site, tab *networkTab, _ url.Values) (change networkChange, notice texts.Text) {
	before := site.Spec.Network
	if notice = noExceptionFor(before); notice != nil {
		return change, notice
	}
	access, ok := tab.access(before)
	if !ok {
		return change, nil
	}
	name := site.Spec.Domain.String()
	opens := "everything at " + access.Text() + ": each port over TCP and UDP, and ping"
	if access.Port != nil {
		opens = access.Text() + ", over TCP and UDP"
	}
	lines := []string{fmt.Sprintf("This lets %s reach %s.", name, opens)}
	if !access.Network.IsSingleIP() {
		lines = append(lines, fmt.Sprintf("- What that opens: every server and device from %s to %s, now or later.", access.Network.Addr(), lastAddress(access.Network)))
	}
	lines = append(lines, s.today(ctx, site.Spec.Domain, api.NetworkSpec{Networks: []api.NetworkAccess{access}})...)
	containers := "those with an address in that network are opened as well, also at ports that they do not publish."
	if access.Network.IsSingleIP() {
		containers = "if one has this address, now or later, it is opened, also at ports that it does not publish."
	}
	lines = append(lines, forWholeSite, "- Containers on this server: "+containers,
		"- Stays closed: every address of this server itself, also one in that network. That takes a port of this server.")
	var secrets []string
	for _, address := range ident.Metadata {
		if access.Network.Contains(address) {
			secrets = append(secrets, address.String())
		}
	}
	if len(secrets) > 0 {
		lines = append(lines, "- Stays closed as well: "+enumerate(secrets)+", because clouds hand out the secrets of a server there.")
	}
	if stays, added := withoutAccess(site.Spec, access); stays != "" {
		lines = append(lines, "- Not needed for: "+stays+". The site reaches that without an exception.", "- What is new: "+added+".")
	}
	if i := slices.IndexFunc(before.Networks, func(other api.NetworkAccess) bool { return covers(other, access) }); i >= 0 {
		lines = append(lines, "- Changes nothing yet: "+before.Networks[i].Text()+" is allowed already and includes it. It counts once you remove that.")
	}
	after := before
	after.Networks = append(slices.Clone(before.Networks), access)
	return networkChange{Title: "Allow " + access.Text() + " for " + name, Lines: lines, After: after, Before: &before}, nil
}

// networkMistake says what is wrong with what somebody has entered as a network, which he may have from a log, or returns nil.
func networkMistake(typed string) texts.Text {
	bare := strings.TrimSuffix(strings.TrimPrefix(typed, "["), "]")
	if both, err := netip.ParseAddrPort(typed); err == nil {
		return texts.Of("sites_network.network_with_port", "address", both.Addr(), "port", both.Port())
	} else if _, err := netip.ParseAddr(bare); err == nil && bare != typed {
		return texts.Of("sites_network.network_in_brackets", "address", bare)
	}
	network, err := ident.ParseNetwork(typed)
	switch {
	case typed == "":
		return texts.Of("sites_network.network_missing")
	case errors.Is(err, ident.ErrEverybody):
		return texts.Of("sites_network.network_all")
	case err != nil:
		return texts.Verbatim(sentence(err))
	}
	address := network.Addr()
	if err := (api.NetworkAccess{Network: network}).Check(); err != nil && !address.IsPrivate() && !address.IsLoopback() && !address.IsUnspecified() && !address.IsLinkLocalUnicast() && !slices.Contains(ident.Metadata, address) && address != ident.AzurePlatform {
		return texts.Of("sites_network.network_public", "reason", strings.TrimSuffix(sentence(err), " What is in the internet, a site reaches without an exception."))
	} else if err != nil {
		return texts.Verbatim(sentence(err))
	}
	return nil
}

// access reads the exception for a network. ok is false if the tab says at a field what is wrong.
func (tab *networkTab) access(before api.NetworkSpec) (access api.NetworkAccess, ok bool) {
	if mistake := networkMistake(tab.Network); mistake != nil {
		tab.Errors["network"] = mistake
	} else if network, err := ident.ParseNetwork(tab.Network); err != nil {
		tab.Errors["network"] = texts.Verbatim(sentence(err))
	} else {
		access.Network = network
	}
	if tab.NetworkPort != "" {
		port, err := ident.ParsePort(tab.NetworkPort)
		if err != nil {
			tab.Errors["network_port"] = texts.Verbatim(sentence(err))
		} else if port.String() == "53" {
			tab.Errors["network_port"] = texts.Of("sites_network.port_of_names")
		}
		access.Port = &port
	}
	if len(tab.Errors) == 0 && slices.ContainsFunc(before.Networks, func(other api.NetworkAccess) bool { return other.Text() == access.Text() }) {
		tab.Errors["network"] = texts.Of("sites_network.network_allowed", "exception", accessName(access))
	}
	return access, len(tab.Errors) == 0
}

func noExceptionFor(network api.NetworkSpec) texts.Text {
	switch {
	case !network.Closed:
		return texts.Of("sites_network.open_needs_none")
	case len(network.Texts()) >= api.MaxNetworkExceptions:
		return texts.Of("sites_network.no_more")
	}
	return nil
}

// covers reports whether whole opens all that part opens.
func covers(whole, part api.NetworkAccess) bool {
	if whole.Port != nil && (part.Port == nil || *whole.Port != *part.Port) {
		return false
	}
	return whole.Network.Bits() <= part.Network.Bits() && whole.Network.Contains(part.Network.Addr())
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
	after := before
	var part *api.NetworkAccess
	var stays, added string
	if i < len(before.Ports) {
		stays, added = withoutPort(site.Spec, before.Ports[i])
		after.Ports = slices.Delete(slices.Clone(before.Ports), i, i+1)
	} else {
		part = &before.Networks[i-len(before.Ports)]
		stays, added = withoutAccess(site.Spec, *part)
		after.Networks = slices.Delete(slices.Clone(before.Networks), i-len(before.Ports), i-len(before.Ports)+1)
	}
	left := "nothing else"
	if rest := after.Texts(); len(rest) > 0 {
		left = enumerate(rest)
	}
	if part != nil {
		if by := slices.IndexFunc(after.Networks, func(other api.NetworkAccess) bool { return covers(other, *part) }); by >= 0 {
			stays, added = "all of it, because "+after.Networks[by].Text()+" is allowed as well", ""
		}
	}
	lines := []string{fmt.Sprintf("From then on, %s does not reach %s any more.", name, exceptions[i])}
	all := stays != "" && added == ""
	switch {
	case all:
		lines[0] = fmt.Sprintf("This removes the exception for %s. That changes nothing now: the site goes on reaching %s.", exceptions[i], stays)
	case stays != "":
		lines[0] = fmt.Sprintf("From then on, %s does not reach %s any more, except for what needs no exception.", name, exceptions[i])
		lines = append(lines, "- Goes on without an exception: "+stays+".")
	}
	if !all {
		lines = append(lines, "- Ends: each other connection there that the site has at that moment. What needs it gets \"Connection refused\" or \"Could not connect to server\", or over UDP \"Operation not permitted\".")
	}
	lines = append(lines, "- Still allowed one by one: "+left+".")
	return networkChange{Title: "No longer allow " + exceptions[i] + " for " + name, Lines: lines, After: after, Before: &after}, nil
}
