package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The agent tells what a site has reached or was refused. Whoever is in the site writes these notes, by connecting to
// whatever he wants to have there. So nothing is ticked or allowed because of one, each says what is there and whose it is,
// and what a question says about them is information and nothing that the job does.

// noteList is one of the lists on the tab.
type noteList struct {
	Refused bool // otherwise it is what the site has reached
	Open    bool // the site is, on the server
	Since   time.Time
	Days    int    // how long a note stays
	Short   bool   // the notes began later than that
	Full    bool   // others may be missing
	More    int    // left out between the newest and the oldest
	Unknown bool   // so an empty list says nothing
	Problem string // of the rules, for an open site. A closed one has it at its label
	Rows    []noteRow
	Helpers []string // the ports of which nothing else is known
	Cut     bool     // there can be more ports that programs get by chance, whether some are in Helpers, among the rows or nowhere
	Whose   bool     // nobody can say whose some of these are

	Elsewhere bool // it is so for one of the rows, see elsewhere
}

// Entries is how many it has altogether.
func (l noteList) Entries() int {
	return len(l.Rows) + len(l.Helpers)
}

// HelperPorts are some of the Helpers, and how many more there are.
func (l noteList) HelperPorts() []texts.Text {
	ports := make([]texts.Text, len(l.Helpers))
	for i, port := range l.Helpers {
		ports[i] = texts.Verbatim(port)
	}
	return atMost(ports)
}

// atMost cuts a long list of names, which says then how many more there are.
func atMost(names []texts.Text) []texts.Text {
	const most = 20
	if more := len(names) - most; more > 0 {
		return append(names[:most:most], texts.Of("sites_network.n_more", "n", more))
	}
	return names
}

// Later reports whether a row without a box can still be allowed, in one of the forms.
func (l noteList) Later() bool {
	return slices.ContainsFunc(l.Rows, func(row noteRow) bool { return !row.Offer && !row.Ticked && row.allowable() })
}

// Allowable reports whether a row can be allowed at all.
func (l noteList) Allowable() bool { return slices.ContainsFunc(l.Rows, noteRow.allowable) }

func (r noteRow) allowable() bool { return !r.Allowed && !r.Listed && r.Never == nil }

// Never reports whether nothing can allow one of the rows.
func (l noteList) Never() bool {
	return slices.ContainsFunc(l.Rows, func(row noteRow) bool { return row.Never != nil })
}

// Any reports whether there is something to say about the list, also if it is empty.
func (l noteList) Any() bool { return l.Entries() > 0 || l.Full || l.Cut || l.More > 0 }

type noteRow struct {
	Name    texts.Text
	inText  string       // the name within a sentence of a question
	NotTCP  string       // the protocols, if TCP is not among them
	First   time.Time    // zero for what is only ticked
	Who     []texts.Text // see portInShort and placeInShort
	Allowed bool         // on the server, or in the form that closes the network, by what is sent
	Listed  bool         // the settings of the panel allow it
	Offer   bool         // a button or a box may allow it
	Never   texts.Text   // why nothing allows it
	Ticked  bool         // by somebody whose form has come back

	Stays  string     // for a question, what of it a closed network may allow nevertheless, see partOf
	Part   texts.Text // the same for the tab
	InPart bool       // it does, so this is not simply refused

	Port string // of this server, the value of a box and of a button
}

// Boxes reports whether there is one to tick.
func (l noteList) Boxes() bool {
	return slices.ContainsFunc(l.Rows, func(row noteRow) bool { return row.Offer || row.Ticked })
}

// noteName says what a note is about, within a sentence.
func noteName(n api.NetworkNote) texts.Text {
	switch {
	case n.Address == nil && n.Port == nil:
		return texts.Of("sites_network.ping_here")
	case n.Address == nil:
		return texts.Of("sites_network.port_here", "port", n.Port)
	case n.Port == nil:
		return texts.Of("sites_network.ping", "address", n.Address)
	}
	return texts.Of("sites_network.address_port", "address", n.Address, "port", n.Port)
}

// rowName is noteName for a name that stands on its own.
func rowName(n api.NetworkNote) texts.Text {
	switch {
	case n.Address == nil && n.Port == nil:
		return texts.Of("sites_network.row_ping_here")
	case n.Address == nil:
		return texts.Of("sites_network.row_port_here", "port", n.Port)
	case n.Port == nil:
		return texts.Of("sites_network.row_ping", "address", n.Address)
	}
	return noteName(n)
}

// notesOf makes a list of the notes about a site, with the newest one first.
func notesOf(notes api.NetworkNotes, answer api.SiteNetwork, site api.SiteSpec, lasting time.Duration, now time.Time) noteList {
	list := noteList{Since: answer.Since, Full: notes.HereFull || notes.AwayFull, More: notes.More, Open: !answer.Network.Closed, Days: int(lasting / (24 * time.Hour))}
	list.Unknown = answer.Rules != api.NetworkRulesLoaded || answer.Since.IsZero()
	if !answer.Network.Closed && answer.Problem != "" {
		list.Problem = sentenceEnd(capital(oneLine(answer.Problem)))
	}
	list.Short = now.Sub(answer.Since) < lasting
	for _, note := range notes.Helpers {
		switch {
		case note.Port == nil || note.Allowed:
		case note.Use != nil && ofSomebodyElse(*note.Use, site.Domain):
			row := noteRowOf(note, site)
			row.Offer, row.Never = false, texts.Of("sites_network.never_chance")
			list.Rows = append(list.Rows, row)
		default:
			list.Helpers = append(list.Helpers, note.Port.String())
			list.Whose = list.Whose || note.Use == nil || note.Use.ListenersUnknown || note.Use.Bridge
		}
	}
	for _, note := range slices.Concat(notes.Here, notes.Away) {
		list.Rows = append(list.Rows, noteRowOf(note, site))
	}
	for _, note := range slices.Concat(notes.Here, notes.Helpers) {
		if note.Port != nil && note.Use != nil && note.Use.Bridge && slices.ContainsFunc(list.Rows, func(row noteRow) bool { return row.Port == note.Port.String() }) {
			list.Elsewhere = true
		}
	}
	slices.SortStableFunc(list.Rows, func(a, b noteRow) int { return b.First.Compare(a.First) })
	list.Cut = notes.HelpersFull
	return list
}

func noteRowOf(note api.NetworkNote, site api.SiteSpec) noteRow {
	row := noteRow{Name: rowName(note), inText: texts.InEnglish(noteName(note)), First: note.First, Allowed: note.Allowed}
	if note.Port != nil && !slices.Contains(note.Protocols, "tcp") {
		row.NotTCP = strings.ToUpper(strings.Join(note.Protocols, ", "))
	}
	if note.Port != nil && note.Address == nil {
		row.Port, row.Offer = note.Port.String(), note.Offer
		row.Listed = slices.Contains(site.Network.Ports, *note.Port)
	} else if note.Port != nil {
		access := api.NetworkAccess{Network: netip.PrefixFrom(*note.Address, note.Address.BitLen()), Port: note.Port}
		row.Listed = slices.ContainsFunc(site.Network.Networks, func(other api.NetworkAccess) bool { return covers(other, access) })
	}
	use := api.NetworkUse{ListenersUnknown: true}
	if note.Use != nil {
		use = *note.Use
	}
	switch {
	case note.Address != nil && note.Never == "":
		row.Who = placeInShort(use, site.Domain, false)
	case note.Address == nil && note.Port != nil:
		row.Who = portInShort(use, site.Domain, note.Offer)
	}
	switch {
	case note.Allowed:
	case note.Never != "":
		row.Never = texts.Verbatim(sentenceEnd(oneLine(note.Never)))
	case note.Port == nil && note.Address == nil:
		row.Never = texts.Of("sites_network.never_ping_here")
	case note.Port == nil:
		row.Never = texts.Of("sites_network.never_ping")
	}
	return row
}

// ofAnotherSite reports whether another site is named.
func ofAnotherSite(use api.NetworkUse, site ident.Domain) bool {
	return slices.ContainsFunc(use.TargetOf, func(domain ident.Domain) bool { return domain != site }) ||
		slices.ContainsFunc(use.Listeners, func(l api.NetworkListener) bool { return l.Site != nil && *l.Site != site })
}

// ofSomebodyElse reports whether something at a port is known that is not of the site.
func ofSomebodyElse(use api.NetworkUse, site ident.Domain) bool {
	return use.Panel || use.SSH || use.OtherSite || ofAnotherSite(use, site) || slices.ContainsFunc(use.Listeners, func(l api.NetworkListener) bool { return l.Site == nil })
}

// elsewhere is said once in a question about all ports of this server for which NetworkUse.Bridge is set.
const elsewhere = "This server has containers, or rules that forward connections. So behind a port there can be something else than what listens there, also a part of another site."

// portToday says what a port of this server is there for.
func portToday(use api.NetworkUse, site ident.Domain) string {
	var there []string
	if use.Panel {
		there = append(there, "the panel itself")
	}
	if use.SSH {
		there = append(there, "SSH")
	}
	there = append(there, applications(use, site)...)
	var listeners []string
	for _, l := range use.Listeners {
		name := "a program of which the name is not known"
		switch {
		case l.Site != nil && *l.Site == site:
			name = "a program of this site"
		case l.Site != nil:
			name = "a program of the site " + l.Site.String()
		case l.Container:
			name = "a container"
		case listenerName(l) != "":
			name = listenerName(l)
		}
		listeners = append(listeners, name)
	}
	if use.OtherSite && !ofAnotherSite(use, site) { // it has no name
		there = append(there, "a program of another site")
	}
	if use.More || use.ListenersUnknown && len(listeners) > 0 {
		listeners = append(listeners, "perhaps others")
	}
	text := ""
	if len(there) > 0 {
		text = capital(strings.Join(there, "; ")) + ". "
	}
	switch {
	case len(listeners) > 0:
		return text + "Listening there today: " + enumerate(listeners) + "."
	case use.ListenersUnknown:
		return text + "It is not known who listens there today."
	}
	return text + "The panel sees nobody listening there today."
}

// listenerName names a program by its service and its process, or returns "". It is one line, but nothing else is certain about it.
func listenerName(l api.NetworkListener) string {
	service, program := oneLine(l.Service), oneLine(l.Program)
	switch {
	case service == "":
		return program
	case program == "" || program == service:
		return service
	}
	return service + " (" + program + ")"
}

// portInShort says in a few words what a port of this server is there for, each a thing of its own. The question before the port
// is allowed has all of it, see portToday. mail: the agent is certain that only the mail server is there.
func portInShort(use api.NetworkUse, site ident.Domain, mail bool) []texts.Text {
	var there []texts.Text
	if use.Panel {
		there = append(there, texts.Of("sites_network.who_panel"))
	}
	if use.SSH {
		there = append(there, texts.Of("sites_network.who_ssh"))
	}
	there = append(there, applicationsInShort(use, site)...)
	if use.OtherSite && !ofAnotherSite(use, site) { // it has no name
		there = append(there, texts.Of("sites_network.who_other_site"))
	}
	for _, l := range use.Listeners {
		switch name := listenerName(l); {
		case l.Site != nil && *l.Site == site:
			there = append(there, texts.Of("sites_network.who_own"))
		case l.Site != nil:
			there = append(there, texts.Of("sites_network.who_site", "site", l.Site))
		case l.Container:
			there = append(there, texts.Of("sites_network.who_container"))
		case use.Panel && l.Service == "nginx" || use.SSH && l.Service == "ssh": // is named already
		case name == "":
			there = append(there, texts.Of("sites_network.who_nameless"))
		case mail:
			there = append(there, texts.Of("sites_network.who_mail", "name", cmp.Or(oneLine(l.Service), name)))
		case oneLine(l.Service) == "": // it can call itself "SSH"
			there = append(there, texts.Of("sites_network.who_program", "name", name))
		default:
			there = append(there, texts.Verbatim(name))
		}
	}
	switch {
	case use.More || use.ListenersUnknown && len(use.Listeners) > 0:
		there = append(there, texts.Of("sites_network.who_others"))
	case use.ListenersUnknown:
		there = append(there, texts.Of("sites_network.who_not_known"))
	case len(use.Listeners) == 0:
		there = append(there, texts.Of("sites_network.who_nobody"))
	}
	return there
}

// placeInShort is portInShort for an address in a private network, or for many of them.
func placeInShort(use api.NetworkUse, site ident.Domain, many bool) []texts.Text {
	there := applicationsInShort(use, site)
	if use.OtherSite && !ofAnotherSite(use, site) { // it has no name
		there = append(there, texts.Of("sites_network.who_other_site_place"))
	}
	if use.More {
		there = append(there, texts.Of("sites_network.who_more_applications"))
	}
	switch {
	case use.Bridge && many:
		return append(there, texts.Of("sites_network.who_containers"))
	case use.Bridge:
		return append(there, texts.Of("sites_network.who_most_likely_container"))
	}
	return append(there, texts.Of("sites_network.who_not_known_place"))
}

func applicationsInShort(use api.NetworkUse, site ident.Domain) (names []texts.Text) {
	for _, domain := range use.TargetOf {
		if domain == site {
			names = append(names, texts.Of("sites_network.who_own_application"))
		} else {
			names = append(names, texts.Of("sites_network.who_application", "site", domain))
		}
	}
	return names
}

// applications names those that are at a place. The agent also counts one whose target is a name that cannot be looked up now,
// and does not say which that is.
func applications(use api.NetworkUse, site ident.Domain) (names []string) {
	for _, domain := range use.TargetOf {
		if domain == site {
			names = append(names, "the application of this site")
		} else {
			names = append(names, "the application of "+domain.String()+" as far as the panel can tell, which is reached here past the password of that site")
		}
	}
	return names
}

// placeToday says what is known about an address in a private network, or about many of them. That is never who listens there.
func placeToday(use api.NetworkUse, site ident.Domain, many bool) string {
	names := applications(use, site)
	if use.OtherSite && !ofAnotherSite(use, site) { // it has no name
		names = append(names, "something of another site")
	}
	if use.More {
		names = append(names, "applications of more sites")
	}
	text := ""
	if len(names) > 0 {
		text = capital(strings.Join(names, "; ")) + ". "
	}
	switch {
	case use.Bridge && many:
		return text + "Some of these addresses are behind a bridge of this server, so most likely there are containers, which can also be a part of another site."
	case use.Bridge:
		return text + "It is behind a bridge of this server, so it is most likely a container, which can also be a part of another site."
	case many:
		return text + "The panel does not know who is at all of these addresses."
	}
	return text + "The panel does not know who is at this address."
}

// oneLine keeps a text from elsewhere from being more than one line of a question, or from looking like something else.
func oneLine(text string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, text)), " ")
}

// agentSays is agentAnswer for what stays English.
func agentSays(err error) string { return texts.InEnglish(agentAnswer(err)) }

// agentAnswer explains an error of an operation whose errors are for people. What the agent says is English in every language,
// and what the panel says about it is not.
func agentAnswer(err error) texts.Text {
	var reported *rpc.Error
	if errors.As(err, &reported) && reported.Code != rpc.CodeUnknownOp && reported.Message != "" {
		return texts.Verbatim(sentenceEnd(capital(oneLine(reported.Message))))
	}
	return aboutAgent(err)
}

// exceptionRow is an exception of the settings of the panel, or of the server.
type exceptionRow struct {
	Value   string // of the form that removes it, see api.NetworkSpec.Texts
	Name    texts.Text
	Who     []texts.Text // see portInShort and placeInShort, nil while nobody has asked
	Missing bool         // the server does not have it yet
	Extra   bool         // only the server has it
}

// exceptionRows lists the exceptions of the panel and of the server. answer is nil if nobody has asked who is there.
func exceptionRows(panel api.SiteSpec, now networkNow, answer *api.SiteNetwork) (rows []exceptionRow) {
	var there api.NetworkSpec
	if now.Network != nil {
		there = *now.Network
	}
	add := func(network api.NetworkSpec, skip []string, extra bool) {
		for i, text := range network.Texts() {
			if slices.Contains(skip, text) {
				continue
			}
			row := exceptionRow{Value: text, Extra: extra, Missing: now.Network != nil && !slices.Contains(there.Texts(), text)}
			if i < len(network.Ports) {
				row.Name = texts.Of("sites_network.row_port_here", "port", network.Ports[i])
			} else {
				row.Name = accessName(network.Networks[i-len(network.Ports)])
			}
			if answer != nil && i < len(network.Ports) {
				at := slices.IndexFunc(answer.Ports, func(port api.NetworkPort) bool { return port.Port == network.Ports[i] })
				if row.Who = []texts.Text{texts.Of("sites_network.who_not_known")}; at >= 0 {
					row.Who = portInShort(answer.Ports[at].Use, panel.Domain, answer.Ports[at].Offer)
				}
			} else if answer != nil {
				at := slices.IndexFunc(answer.Networks, func(place api.NetworkPlace) bool { return place.Network.Text() == text })
				if row.Who = []texts.Text{texts.Of("sites_network.who_not_known_place")}; at >= 0 {
					row.Who = placeInShort(answer.Networks[at].Use, panel.Domain, !answer.Networks[at].Network.Network.IsSingleIP())
				}
			}
			rows = append(rows, row)
		}
	}
	add(panel.Network, nil, false)
	add(there, panel.Network.Texts(), true)
	return rows
}

// networkView is the part of the tab that is loaded separately, because the agent may take its time.
type networkView struct {
	store.Site
	Now          networkNow
	Here, Wanted []texts.Text // on the server and in the panel, if they differ
	Settled      bool         // the overview has the button that applies the settings
	Exceptions   []exceptionRow
	Elsewhere    bool // it is so for one of these, see elsewhere
	Unclear      []string
	Open         bool     // the settings of the panel open the network, so it can be closed here
	Own          bool     // a closed site reaches the application behind it
	Stops        noteList // what does not go on then, for the form that closes it
	Refused      *noteList
	Used         *noteList // what the site has reached, if there is no form that closes it
	Allow        bool      // more can be allowed here
	Disabled     bool
	Closes       bool // the page that waits for it has the form that closes the network
}

// Listed reports whether the exceptions stand right below what the site reaches, as a part of that sentence.
func (v networkView) Listed() bool {
	return v.Now.Closed && len(v.Exceptions) > 0 && (sameNetwork(*v.Now.Network, v.Spec.Network) || len(v.Now.Network.Texts()) == 0)
}

// Overview is the address of the overview of the site.
func (v networkView) Overview() string { return fmt.Sprintf("/sites/%d", v.ID) }

// Restricted says of a proxy site that its application is not closed, where nothing else on the page does.
func (v networkView) Restricted() string {
	if v.Now.Network == nil || v.Now.Applied.Proxy == nil || v.Open && !v.Now.Network.Closed {
		return ""
	}
	return v.Now.Applied.Proxy.String()
}

// askNetwork asks what a site reaches, and what is at these ports and in these networks. It asks once per request: the answer
// has everything else as well.
func (s *server) askNetwork(ctx context.Context, site ident.Domain, about api.NetworkSpec) (api.SiteNetwork, error) {
	v, ok := ctx.Value(visitKey{}).(*visit)
	if !ok {
		v = new(visit)
	}
	v.askingNetwork.Do(func() {
		v.networkAnswer, v.networkError = callAgentWithin[api.SiteNetwork](ctx, s, s.networkTimeout, api.OpSiteNetwork, api.NetworkQuery{Site: site, Ports: about.Ports, Networks: about.Networks})
	})
	return v.networkAnswer, v.networkError
}

// settingsInShort says how a site is, as far as the tab is about it and other has something else.
func settingsInShort(spec, other api.SiteSpec) []texts.Text {
	has := []texts.Text{networkSettings(spec.Network)}
	switch {
	case sameTarget(spec.Proxy, other.Proxy):
	case spec.Proxy == nil:
		has = append(has, texts.Of("sites_network.in_short_no_application"))
	default:
		has = append(has, texts.Of("sites_network.in_short_application", "target", spec.Proxy))
	}
	switch {
	case spec.Enabled == other.Enabled:
	case spec.Enabled:
		has = append(has, texts.Of("sites_network.in_short_enabled"))
	default:
		has = append(has, texts.Of("sites_network.in_short_disabled"))
	}
	return has
}

// partOf says at a row about the port of the application behind a site what of it is reached without an exception. A note does
// not say at which addresses of this server the site has been, and the rules open just that of the application, over TCP. So a
// row that is not allowed as a whole can have it in it. Only a loopback address is certainly one of this server: any other can
// be on another one, and then this port has nothing to do with it.
func (l *noteList) partOf(spec api.SiteSpec) {
	addresses, port := ownTarget(spec)
	if len(addresses) == 0 {
		return
	}
	here := addresses[0].IsLoopback()
	part := texts.Of("sites_network.part_here", "target", spec.Proxy)
	text := "a closed network allows only the application behind the site at " + spec.Proxy.String() + ", over TCP. What was reached at another address of this server, or over UDP, is refused, and the notes do not tell these apart."
	if !here {
		text = "a closed network allows nothing, unless " + addresses[0].String() + " is this server itself: then it allows the application behind the site there, over TCP."
		part = texts.Of("sites_network.part_elsewhere", "address", addresses[0])
	}
	for i, row := range l.Rows {
		if row.Port == port.String() && !row.Allowed && row.NotTCP == "" {
			l.Rows[i].Stays, l.Rows[i].Part, l.Rows[i].InPart = text, part, here
		}
	}
}

// afterwards returns notes in which Allowed says what a closed site goes on reaching with the settings that are sent, and not
// with those that the server has now. The agent knows at which addresses of this server the site has been and only tells whether
// all of them are allowed, so that counts for the same target only, see partOf for another one.
func afterwards(notes api.NetworkNotes, now, sent api.SiteSpec) api.NetworkNotes {
	addresses, own := ownTarget(sent)
	stays := func(note api.NetworkNote) bool {
		if note.Port == nil {
			return note.Allowed && sameNetwork(now.Network, sent.Network)
		}
		var exception bool // of the server now
		if note.Address == nil {
			if slices.Contains(sent.Network.Ports, *note.Port) {
				return true
			}
			exception = slices.Contains(now.Network.Ports, *note.Port)
		} else {
			access := api.NetworkAccess{Network: netip.PrefixFrom(*note.Address, note.Address.BitLen()), Port: note.Port}
			allowed := func(other api.NetworkAccess) bool { return covers(other, access) }
			if slices.ContainsFunc(sent.Network.Networks, allowed) || own == *note.Port && slices.Contains(addresses, *note.Address) && slices.Equal(note.Protocols, []string{"tcp"}) {
				return true
			}
			exception = slices.ContainsFunc(now.Network.Networks, allowed)
		}
		return note.Allowed && !exception && sameTarget(now.Proxy, sent.Proxy)
	}
	for _, list := range []*[]api.NetworkNote{&notes.Here, &notes.Away, &notes.Helpers} {
		*list = slices.Clone(*list) // the answer has others who read it
		for i, note := range *list {
			(*list)[i].Allowed = stays(note)
		}
	}
	return notes
}

func (s *server) siteNetworkNow(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	view := s.networkViewOf(r.Context(), site, nil, s.lockReason(r.Context(), site) != "")
	view.Closes = r.Form.Has("closes")
	return s.renderBlock(w, "sites_network", "network-loaded", view)
}

// networkViewOf asks the agent. ticked are the values of the boxes that somebody has ticked in a form that comes back.
func (s *server) networkViewOf(ctx context.Context, site store.Site, ticked []string, locked bool) networkView {
	now, answer := s.networkOf(ctx, site)
	view := networkView{Site: site, Now: now, Settled: siteSettled(site), Disabled: locked || site.Status() == store.SiteWorking}
	view.Open = !site.Spec.Network.Closed
	view.Allow = site.Spec.Network.Closed && len(site.Spec.Network.Texts()) < api.MaxNetworkExceptions
	own, _ := ownTarget(site.Spec)
	view.Own = own != nil
	if now.Differs {
		view.Here, view.Wanted = settingsInShort(now.Applied, site.Spec), settingsInShort(site.Spec, now.Applied)
	}
	about := answer
	if about == nil {
		about = new(api.SiteNetwork) // so that it is said to be not known
	}
	view.Exceptions = exceptionRows(site.Spec, now, about)
	view.Stops.Unknown = true
	if answer != nil {
		view.Elsewhere = len(view.Exceptions) > 0 && slices.ContainsFunc(answer.Ports, func(port api.NetworkPort) bool { return port.Use.Bridge })
		for _, sentence := range answer.Unknown {
			view.Unclear = append(view.Unclear, oneLine(sentence))
		}
		view.lists(*answer, s.now())
	}
	if view.Open {
		view.Stops.tick(ticked)
	}
	return view
}

// lists has what the site was refused, and what it has reached where that belongs: in the form that closes the network, or on
// its own.
func (v *networkView) lists(answer api.SiteNetwork, now time.Time) {
	site, there := v.Spec, v.Now.Applied
	if answer.Network.Closed {
		refused := notesOf(answer.Refused, answer, site, api.NetworkRefusedFor, now)
		refused.Refused = true
		refused.partOf(there)
		v.Refused = &refused
	}
	notes := answer.Reached
	if v.Open || !answer.Network.Closed { // then the list is about what goes on once it is closed
		notes, there = afterwards(notes, there, withNetwork(site, api.NetworkSpec{Closed: true})), site
	}
	reached := notesOf(notes, answer, site, api.NetworkReachedFor, now)
	reached.partOf(there)
	if v.Open {
		v.Stops = reached
		v.Stops.Rows = slices.DeleteFunc(reached.Rows, func(row noteRow) bool { return row.Allowed })
	} else if !answer.Network.Closed || reached.Any() {
		v.Used = &reached
	}
}

// tick ticks the boxes of a form again that has come back. What the list has not any more gets a line of its own, so that
// nothing that somebody has chosen gets lost without a word.
func (l *noteList) tick(values []string) {
	for _, value := range values {
		if i := slices.IndexFunc(l.Rows, func(row noteRow) bool { return row.Port == value && value != "" }); i >= 0 {
			l.Rows[i].Ticked = true
			continue
		}
		for _, port := range tickedPorts([]string{value}) {
			l.Rows = append(l.Rows, noteRow{Name: texts.Of("sites_network.row_port_here", "port", port), Port: value, Ticked: true})
		}
	}
}

// networkRefusal is what the overview says about the newest note of a closed site.
type networkRefusal struct {
	Name  texts.Text
	First time.Time
}

func newestRefusal(answer *api.SiteNetwork) *networkRefusal {
	if answer == nil || !answer.Network.Closed {
		return nil
	}
	var newest *networkRefusal
	for _, note := range slices.Concat(answer.Refused.Here, answer.Refused.Away, answer.Refused.Helpers) {
		if !note.Allowed && (newest == nil || note.First.After(newest.First)) {
			newest = &networkRefusal{noteName(note), note.First}
		}
	}
	return newest
}

// today asks what is at these ports of the server and in these networks, for a question. There is a line for each.
func (s *server) today(ctx context.Context, site ident.Domain, about api.NetworkSpec) []string {
	if len(about.Texts()) == 0 {
		return nil
	}
	answer, err := s.askNetwork(ctx, site, about)
	if err != nil {
		return []string{"- Not known: who is there today. " + agentSays(err)}
	}
	return todayLines(site, about, answer.Ports, answer.Networks, answer.Unknown)
}

func todayLines(site ident.Domain, about api.NetworkSpec, ports []api.NetworkPort, places []api.NetworkPlace, unknown []string) (lines []string) {
	const notFound = "it could not be found out."
	for _, port := range about.Ports {
		text := notFound
		if i := slices.IndexFunc(ports, func(use api.NetworkPort) bool { return use.Port == port }); i >= 0 {
			text = portToday(ports[i].Use, site)
		}
		lines = append(lines, "- At port "+port.String()+": "+text)
	}
	if slices.ContainsFunc(ports, func(use api.NetworkPort) bool { return use.Use.Bridge && slices.Contains(about.Ports, use.Port) }) {
		lines = append(lines, "- Not certain: "+elsewhere)
	}
	for _, access := range about.Networks {
		text := notFound
		if i := slices.IndexFunc(places, func(place api.NetworkPlace) bool { return place.Network.Text() == access.Text() }); i >= 0 {
			if text = placeToday(places[i].Use, site, !access.Network.IsSingleIP()); places[i].Never != "" {
				text = sentenceEnd(oneLine(places[i].Never))
			}
		}
		lines = append(lines, "- At "+access.Text()+": "+text)
	}
	for _, sentence := range unknown {
		lines = append(lines, "- Not certain: "+oneLine(sentence))
	}
	return lines
}

// notOffered says which of the ticked ports a box may not allow at this moment, or returns nil. Somebody else can be there
// since the list was made. Whoever wants it nevertheless allows it by hand, with a code.
func (s *server) notOffered(ctx context.Context, site ident.Domain, kept api.NetworkSpec) texts.Text {
	if len(kept.Texts()) == 0 {
		return nil
	}
	answer, err := s.askNetwork(ctx, site, kept)
	if err != nil {
		return texts.Of("sites_network.ticks_not_checked", "reason", agentAnswer(err))
	}
	var not []ident.Port
	for _, port := range kept.Ports {
		if !slices.ContainsFunc(answer.Ports, func(use api.NetworkPort) bool { return use.Port == port && use.Offer }) {
			not = append(not, port)
		}
	}
	if len(not) == 0 {
		return nil
	}
	return texts.Of("sites_network.ticks_not_offered", "ports", portNames(not))
}

// tickedPorts returns what somebody has ticked. The value of a box is a port of this server.
func tickedPorts(values []string) (ports []ident.Port) {
	for _, value := range values {
		if port, err := ident.ParsePort(value); err == nil { // otherwise no box has this
			ports = append(ports, port)
		}
	}
	return ports
}

func portNames(ports []ident.Port) []texts.Text { return exceptionNames(api.NetworkSpec{Ports: ports}) }

// keptExceptions reads what somebody has ticked before the network of a site is closed.
func keptExceptions(form url.Values) (kept api.NetworkSpec, err error) {
	kept.Closed = true
	for _, value := range form["keep"] {
		port, err := ident.ParsePort(value)
		if err != nil {
			return kept, err
		}
		kept.Ports = append(kept.Ports, port)
	}
	return kept, kept.Check()
}

// reachedField has what the question before a closing has said about the list, for the request that confirms it. A site that
// connects to something new again and again could otherwise keep its network from being closed: each time, the question would
// be another one.
const reachedField = "reached_lately"

// reachedLately says in one line for a question what the site has reached and loses.
func (s *server) reachedLately(ctx context.Context, site store.Site, kept api.NetworkSpec, form url.Values) string {
	if form.Has(reachedField) {
		return "- " + oneLine(form.Get(reachedField))
	}
	line := s.askReached(ctx, site, kept)
	form.Set(reachedField, line)
	return "- " + line
}

func (s *server) askReached(ctx context.Context, site store.Site, kept api.NetworkSpec) string {
	const unknown = "Not known: what the site has reached lately, and so what may stop working. "
	answer, err := s.askNetwork(ctx, site.Spec.Domain, kept)
	if err != nil {
		return unknown + agentSays(err)
	}
	now := site.Spec
	if answer.Applied != nil {
		now = *answer.Applied
	}
	list := notesOf(afterwards(answer.Reached, now, withNetwork(site.Spec, kept)), answer, site.Spec, api.NetworkReachedFor, s.now())
	list.partOf(site.Spec)
	if list.Unknown && list.Entries() == 0 {
		return unknown + "The panel cannot read its notes about that at present."
	}
	// First the mail server, if a box is there for it, and what was reached first: that is most likely what the site needs.
	rows := slices.Clone(list.Rows)
	slices.Reverse(rows)
	slices.SortStableFunc(rows, func(a, b noteRow) int {
		switch {
		case a.Offer == b.Offer:
			return 0
		case a.Offer:
			return -1
		}
		return 1
	})
	var lost []string
	stays, inPart := "", false
	for _, row := range rows {
		if row.Stays != "" { // of the one port of the application
			stays, inPart = " Of "+row.inText+", "+row.Stays, row.InPart
		}
		if !row.Allowed && !row.InPart {
			lost = append(lost, row.inText)
		}
	}
	text := "Reached lately and refused from then on: nothing that the panel has noted."
	switch {
	case len(lost) > 0:
		text = "Reached lately and refused from then on: " + shortList(lost) + "."
	case len(list.Helpers) > 0 || inPart:
		text = "Reached lately and refused from then on: nothing of which that is certain."
	}
	text += stays
	if len(list.Helpers) > 0 {
		text += " The site also reached ports that programs get by chance: " + shortList(list.Helpers) + ". "
		if list.Whose {
			text += "It is not known whose these were: helpers of the site itself go on working, and everybody else is refused."
		} else {
			text += "Most likely these were its own helpers, which go on working."
		}
	}
	switch {
	case answer.Since.IsZero():
		text += " It is not known since when the panel has notes, so more can stop working."
	case list.Short:
		text += " The panel has notes since " + backupTime(answer.Since) + ", so what runs more rarely is not among them."
	default:
		text += " The panel has notes about the last 30 days, so what runs more rarely is not among them."
	}
	if list.Full || list.Cut || list.More > 0 || list.Unknown {
		text += " There can be more, because the list is not complete."
	}
	return text
}

// unreadField says why the backup could not be read when the question about a restore was asked. The request that confirms
// it does not try that again: it can take a minute, and the code would have ended.
const unreadField = "network_unread"

// restoredNetwork says for the question before a site is brought back what it reaches then. That is in the backup, which has
// to be read for it. cannotClose says why no network can be closed at present, if so.
func (s *server) restoredNetwork(ctx context.Context, want siteRestore, form url.Values, cannotClose string) []string {
	unread := func(reason string) (lines []string) {
		if cannotClose != "" {
			lines = append(lines, "- In the way, if its network was closed: "+cannotClose+" The restore fails then until that is repaired.")
		}
		return append(lines, "- Not known: what the site reaches in the network then. "+reason+" If its network was closed, its exceptions count again, also if port 3000 or 10.0.0.5 is something else here today. If it was open, it reaches everything on this server and in its private networks again. If you bring it back, look at its tab Network afterwards. If it was a reverse proxy, the application behind it is the one of that time again. That is no part of the site, and nothing here restricts it.")
	}
	if reason := oneLine(form.Get(unreadField)); reason != "" {
		return unread(reason)
	}
	backup, err := callAgentWithin[api.BackupNetwork](ctx, s, s.backupTimeout, api.OpBackupNetwork, want.SiteRestore)
	if err != nil {
		reason := agentSays(err)
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "The backup could not be read in time."
		}
		form.Set(unreadField, reason)
		return unread(reason)
	}
	network := backup.Network
	then := api.SiteSpec{Domain: want.Site, Network: network, Proxy: backup.Target}
	var application []string // whether the site was open or not
	if then.Proxy != nil {
		application = append(application, notRestricted(then)+" Requests to the site go there again.")
	}
	if !network.Closed {
		return append([]string{"- Reaches in the network: everything on this server and in its private networks. It was open then."}, application...)
	}
	reaches := []string{"the internet", "its databases", websites, "name servers"}
	if own, _ := ownTarget(then); own != nil {
		reaches = append(reaches, applicationName(then))
	}
	lines := []string{"- Reaches in the network: " + enumerate(reaches) + ". It was closed then."}
	if cannotClose != "" {
		lines = append(lines, "- In the way: "+cannotClose+" The restore fails until that is repaired.")
	}
	lines = append(lines, application...)
	if allowed := network.Texts(); len(allowed) > 0 {
		lines = append(lines, "- Allowed again: "+enumerate(allowed)+". These exceptions count at once, also if something else is there today, for example because this is another server.")
		lines = append(lines, todayLines(want.Site, network, backup.Ports, backup.Networks, backup.Unknown)...)
	}
	return lines
}

// patient lets the answer to a request take longer than the server allows otherwise. nginx waits longer still, see panel.conf.tmpl.
func patient(w http.ResponseWriter, limit time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(limit)) // without it, the answer only comes too late
}
