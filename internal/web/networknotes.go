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

	Elsewhere bool // it is so for one of the rows, see api.NetworkUse.Bridge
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
	NotTCP  string       // the protocols, if TCP is not among them
	First   time.Time    // zero for what is only ticked
	Who     []texts.Text // see portInShort and placeInShort
	Allowed bool         // on the server, or in the form that closes the network, by what is sent
	Listed  bool         // the settings of the panel allow it
	Offer   bool         // a button or a box may allow it
	Never   texts.Text   // why nothing allows it
	Ticked  bool         // by somebody whose form has come back

	Stays  texts.Text // for a question, what of it a closed network may allow nevertheless, see partOf
	Part   texts.Text // the same for the tab
	within texts.Text // the name within a sentence of a question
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
	row := noteRow{Name: rowName(note), within: noteName(note), First: note.First, Allowed: note.Allowed}
	if note.Port != nil && !slices.Contains(note.Protocols, "tcp") {
		row.NotTCP = strings.ToUpper(strings.Join(note.Protocols, ", "))
	}
	if note.Port != nil && note.Address == nil {
		row.Port, row.Offer = note.Port.String(), note.Offer
		row.Listed = slices.Contains(site.Network.Ports, *note.Port)
	} else if note.Port != nil {
		access := api.NetworkAccess{Network: netip.PrefixFrom(*note.Address, note.Address.BitLen()), Port: note.Port}
		row.Listed = slices.ContainsFunc(site.Network.Networks, func(other api.NetworkAccess) bool { return other.Covers(access) })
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
		row.Never = texts.OnlyEnglish(sentenceEnd(oneLine(note.Never)))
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

// portToday says what a port of this server is there for, for a question.
func portToday(use api.NetworkUse, site ident.Domain) (says []texts.Text) {
	if use.Panel {
		says = append(says, texts.Of("sites_network.today_panel"))
	}
	if use.SSH {
		says = append(says, texts.Of("sites_network.today_ssh"))
	}
	says = append(says, applications(use, site)...)
	var listeners []texts.Text
	for _, l := range use.Listeners {
		name := texts.Of("sites_network.listener_nameless")
		switch {
		case l.Site != nil && *l.Site == site:
			name = texts.Of("sites_network.listener_own")
		case l.Site != nil:
			name = texts.Of("sites_network.listener_site", "site", l.Site)
		case l.Container:
			name = texts.Of("sites_network.listener_container")
		case listenerName(l) != "":
			name = texts.Verbatim(listenerName(l))
		}
		listeners = append(listeners, name)
	}
	if use.OtherSite && !ofAnotherSite(use, site) { // it has no name
		says = append(says, texts.Of("sites_network.today_other_site"))
	}
	if use.More || use.ListenersUnknown && len(listeners) > 0 {
		listeners = append(listeners, texts.Of("sites_network.listener_others"))
	}
	switch {
	case len(listeners) > 0:
		return append(says, texts.Of("sites_network.today_listening", "who", listeners))
	case use.ListenersUnknown:
		return append(says, texts.Of("sites_network.today_listeners_not_known"))
	}
	return append(says, texts.Of("sites_network.today_nobody"))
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
func applications(use api.NetworkUse, site ident.Domain) (says []texts.Text) {
	for _, domain := range use.TargetOf {
		if domain == site {
			says = append(says, texts.Of("sites_network.today_own_application"))
		} else {
			says = append(says, texts.Of("sites_network.today_application", "site", domain))
		}
	}
	return says
}

// placeToday says what is known about an address in a private network, or about many of them. That is never who listens there.
func placeToday(use api.NetworkUse, site ident.Domain, many bool) []texts.Text {
	says := applications(use, site)
	if use.OtherSite && !ofAnotherSite(use, site) { // it has no name
		says = append(says, texts.Of("sites_network.today_other_site_place"))
	}
	if use.More {
		says = append(says, texts.Of("sites_network.today_more_applications"))
	}
	switch {
	case use.Bridge && many:
		return append(says, texts.Of("sites_network.today_containers"))
	case use.Bridge:
		return append(says, texts.Of("sites_network.today_container"))
	case many:
		return append(says, texts.Of("sites_network.today_addresses_not_known"))
	}
	return append(says, texts.Of("sites_network.today_address_not_known"))
}

// oneLine keeps a text from elsewhere from being more than one line of a question, or from looking like something else.
func oneLine(text string) string { return onOneLine(text, "") }

// ofLanguages are signs that nobody sees and the texts of some languages have: the spaces at which no line ends, such as before
// a French colon, and what parts and joins the letters of Persian and Hindi.
const ofLanguages = "\u00a0\u202f\u200c\u200d"

// ofNotes are those and the marks of a note, see texts.Note.
const ofNotes = ofLanguages + texts.NoteMarks

func onOneLine(text, stays string) string {
	words := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || !unicode.IsPrint(r) && !strings.ContainsRune(stays, r) })
	return strings.Join(words, " ")
}

// agentAnswer explains an error of an operation whose errors are for people. What the agent says is English in every language,
// and what the panel says about it is not.
func agentAnswer(err error) texts.Text {
	var reported *rpc.Error
	if errors.As(err, &reported) && reported.Code != rpc.CodeUnknownOp && reported.Message != "" {
		return texts.OnlyEnglish(sentenceEnd(capital(oneLine(reported.Message))))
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
	Elsewhere    bool // it is so for one of these, see api.NetworkUse.Bridge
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
	if spec.Network.NoTarget {
		has = append(has, texts.Of("sites_network.in_short_no_target"))
	}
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
	for i, row := range l.Rows {
		if row.Port == port.String() && !row.Allowed && row.NotTCP == "" {
			if l.Rows[i].InPart = here; here {
				l.Rows[i].Stays = texts.Of("sites_network.ask_reached_part_here", "name", row.within, "target", spec.Proxy)
				l.Rows[i].Part = texts.Of("sites_network.part_here", "target", spec.Proxy)
			} else {
				l.Rows[i].Stays = texts.Of("sites_network.ask_reached_part_elsewhere", "name", row.within, "address", addresses[0])
				l.Rows[i].Part = texts.Of("sites_network.part_elsewhere", "address", addresses[0])
			}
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
			allowed := func(other api.NetworkAccess) bool { return other.Covers(access) }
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
	view := s.networkViewOf(r.Context(), site, nil, s.lockReason(r.Context(), site) != nil)
	view.Closes = r.Form.Has("closes")
	return s.renderBlock(w, r, "sites_network", "network-loaded", view)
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
func (s *server) today(ctx context.Context, site ident.Domain, about api.NetworkSpec) []texts.Text {
	if len(about.Texts()) == 0 {
		return nil
	}
	answer, err := s.askNetwork(ctx, site, about)
	if err != nil {
		return []texts.Text{texts.Point(texts.Of("sites_network.today_not_known", "reason", agentAnswer(err)))}
	}
	return todayLines(site, about, answer.Ports, answer.Networks, answer.Unknown)
}

func todayLines(site ident.Domain, about api.NetworkSpec, ports []api.NetworkPort, places []api.NetworkPlace, unknown []string) (lines []texts.Text) {
	notFound := []texts.Text{texts.Of("sites_network.today_not_found")}
	for _, port := range about.Ports {
		says := notFound
		if i := slices.IndexFunc(ports, func(use api.NetworkPort) bool { return use.Port == port }); i >= 0 {
			says = portToday(ports[i].Use, site)
		}
		lines = append(lines, texts.Point(append([]texts.Text{texts.Of("sites_network.today_port", "port", port)}, says...)...))
	}
	if slices.ContainsFunc(ports, func(use api.NetworkPort) bool { return use.Use.Bridge && slices.Contains(about.Ports, use.Port) }) {
		lines = append(lines, texts.Point(texts.Of("sites_network.today_elsewhere")))
	}
	for _, access := range about.Networks {
		says := notFound
		if i := slices.IndexFunc(places, func(place api.NetworkPlace) bool { return place.Network.Text() == access.Text() }); i >= 0 {
			if says = placeToday(places[i].Use, site, !access.Network.IsSingleIP()); places[i].Never != "" {
				says = []texts.Text{texts.OnlyEnglish(sentenceEnd(oneLine(places[i].Never)))}
			}
		}
		lines = append(lines, texts.Point(append([]texts.Text{texts.Of("sites_network.today_network", "network", accessName(access))}, says...)...))
	}
	for _, sentence := range unknown {
		lines = append(lines, texts.Point(texts.Of("sites_network.today_not_certain", "reason", oneLine(sentence))))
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
func (s *server) reachedLately(ctx context.Context, site store.Site, kept api.NetworkSpec, form url.Values) texts.Text {
	was := asItWasAsked(ctx, form, reachedField)
	if was == "" {
		says := s.askReached(ctx, site, kept)
		if was = noteForAnswer(ctx, form, reachedField, says); was == "" {
			return texts.Point(says)
		}
	}
	// The titles that askReached can have.
	return texts.Point(texts.Said(was, texts.Of("sites_network.ask_reached_nothing"), texts.Of("sites_network.ask_reached_not_certain"),
		texts.Of("sites_network.ask_reached_lost", "names", ""), texts.Of("sites_network.ask_reached_not_known")))
}

// asItWasAsked returns what a question has said, from the field of the form that confirms it, or "" if there is nothing. If that
// was in another language, it is worth nothing: the question is asked again then.
func asItWasAsked(ctx context.Context, form url.Values, field string) string {
	tag, words, _ := strings.Cut(form.Get(field), " ")
	if tag != languageIn(ctx).Tag {
		return ""
	}
	return onOneLine(words, ofNotes)
}

// noteForAnswer writes what a question says into a field of its form, with the language before it, and returns the words as
// asItWasAsked will. If they cannot be written it is "": whoever asks then has to put says itself into the question, which is not
// asked because of that.
func noteForAnswer(ctx context.Context, form url.Values, field string, says texts.Text) string {
	language := languageIn(ctx)
	words, err := language.Note(says)
	if err != nil {
		return ""
	}
	form.Set(field, language.Tag+" "+words)
	return onOneLine(words, ofNotes)
}

func (s *server) askReached(ctx context.Context, site store.Site, kept api.NetworkSpec) texts.Text {
	unknown := texts.Of("sites_network.ask_reached_not_known")
	answer, err := s.askNetwork(ctx, site.Spec.Domain, kept)
	if err != nil {
		return texts.Sentences(unknown, agentAnswer(err))
	}
	now := site.Spec
	if answer.Applied != nil {
		now = *answer.Applied
	}
	list := notesOf(afterwards(answer.Reached, now, withNetwork(site.Spec, kept)), answer, site.Spec, api.NetworkReachedFor, s.now())
	list.partOf(site.Spec)
	if list.Unknown && list.Entries() == 0 {
		return texts.Sentences(unknown, texts.Of("sites_network.ask_reached_unread"))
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
	var lost, says []texts.Text
	inPart := false
	for _, row := range rows {
		if row.Stays != nil { // of the one port of the application
			says, inPart = []texts.Text{row.Stays}, row.InPart
		}
		if !row.Allowed && !row.InPart {
			lost = append(lost, row.within)
		}
	}
	begins := texts.Of("sites_network.ask_reached_nothing")
	switch {
	case len(lost) > 0:
		begins = texts.Of("sites_network.ask_reached_lost", "names", atMost(lost))
	case len(list.Helpers) > 0 || inPart:
		begins = texts.Of("sites_network.ask_reached_not_certain")
	}
	if len(list.Helpers) > 0 && list.Whose {
		says = append(says, texts.Of("sites_network.ask_reached_helpers_whose", "ports", list.HelperPorts()))
	} else if len(list.Helpers) > 0 {
		says = append(says, texts.Of("sites_network.ask_reached_helpers", "ports", list.HelperPorts()))
	}
	switch {
	case answer.Since.IsZero():
		says = append(says, texts.Of("sites_network.ask_reached_since_not_known"))
	case list.Short:
		says = append(says, texts.Of("sites_network.ask_reached_since", "time", answer.Since))
	default:
		says = append(says, texts.Of("sites_network.ask_reached_days"))
	}
	if list.Full || list.Cut || list.More > 0 || list.Unknown {
		says = append(says, texts.Of("sites_network.ask_reached_more"))
	}
	return texts.Sentences(append([]texts.Text{begins}, says...)...)
}

// unreadField says why the backup could not be read when the question about a restore was asked. The request that confirms
// it does not try that again: it can take a minute, and the code would have ended.
const unreadField = "network_unread"

// restoredNetwork says for the question before a site is brought back what it reaches then. That is in the backup, which has
// to be read for it. cannotClose says why no network can be closed at present, if so.
func (s *server) restoredNetwork(ctx context.Context, want siteRestore, form url.Values, cannotClose texts.Text) []texts.Text {
	unread := func(reason texts.Text) (lines []texts.Text) {
		if cannotClose != nil {
			lines = append(lines, texts.Point(texts.Of("backups_restore.ask_in_the_way_if", "why", cannotClose)))
		}
		return append(lines, texts.Point(texts.Of("backups_restore.ask_network_unknown", "why", reason)))
	}
	if reason := asItWasAsked(ctx, form, unreadField); reason != "" {
		return unread(texts.Said(reason))
	}
	backup, err := callAgentWithin[api.BackupNetwork](ctx, s, s.backupTimeout, api.OpBackupNetwork, want.SiteRestore)
	if err != nil {
		reason := agentAnswer(err)
		if errors.Is(err, context.DeadlineExceeded) {
			reason = texts.Of("backups_restore.not_read_in_time")
		}
		if words := noteForAnswer(ctx, form, unreadField, reason); words != "" {
			reason = texts.Said(words)
		}
		return unread(reason)
	}
	network := backup.Network
	then := api.SiteSpec{Domain: want.Site, Network: network, Proxy: backup.Target}
	var application []texts.Text // whether the site was open or not
	if then.Proxy != nil {
		application = append(application, texts.Point(notRestricted(then), texts.Of("backups_restore.ask_requests_again")))
	}
	if !network.Closed {
		return append([]texts.Text{texts.Point(texts.Of("backups_restore.ask_open"))}, application...)
	}
	lines := []texts.Text{texts.Point(texts.Of("backups_restore.ask_closed"))}
	if own, _ := ownTarget(then); own != nil {
		lines[0] = texts.Point(texts.Of("backups_restore.ask_closed_proxy", "application", applicationName(then)))
	}
	if cannotClose != nil {
		lines = append(lines, texts.Point(texts.Of("backups_restore.ask_in_the_way", "why", cannotClose)))
	}
	lines = append(lines, application...)
	if allowed := exceptionNames(network); len(allowed) > 0 {
		lines = append(lines, texts.Point(texts.Of("backups_restore.ask_allowed_again", "exceptions", allowed)))
		lines = append(lines, todayLines(want.Site, network, backup.Ports, backup.Networks, backup.Unknown)...)
	}
	return lines
}

// patient lets the answer to a request take longer than the server allows otherwise. nginx waits longer still, see panel.conf.tmpl.
func patient(w http.ResponseWriter, limit time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(limit)) // without it, the answer only comes too late
}
