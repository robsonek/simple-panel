package web

import (
	"context"
	"errors"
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
)

// The agent tells what a site has reached or was refused. Whoever is in the site writes these notes, by connecting to
// whatever he wants to have there. So nothing is ticked or allowed because of one, each says what is there and whose it is,
// and what a question says about them is information and nothing that the job does.

// noteList is one of the lists on the tab.
type noteList struct {
	Title   string
	Refused bool // otherwise it is what the site has reached
	Open    bool // the site is, on the server
	Folded  bool
	Since   time.Time
	Days    int    // how long a note stays
	Short   bool   // the notes began later than that
	Young   bool   // the notes began less than a week ago
	Full    bool   // others may be missing
	More    int    // left out between the newest and the oldest
	Unknown bool   // so an empty list says nothing
	Problem string // of the rules, for an open site. A closed one has it at its label
	Rows    []noteRow
	Helpers string // the ports of which nothing else is known, with commas
	helpers int    // how many these are
	Cut     bool   // there can be more ports that programs get by chance, whether some are in Helpers, among the rows or nowhere
	Whose   bool   // nobody can say whose some of these are

	Elsewhere string // see elsewhere, if it is so for one of the rows
}

// Entries is how many it has altogether.
func (l noteList) Entries() int {
	return len(l.Rows) + l.helpers
}

type noteRow struct {
	Name, Protocols string
	First           time.Time // zero for what is only ticked
	There           string    // what is there today
	Allowed         bool      // on the server
	Listed          bool      // the settings of the panel allow it
	Offer           bool      // a button or a box may allow it
	Never           string    // why nothing allows it
	Ticked          bool      // by somebody whose form has come back
	Stays           string    // what of it a closed network may allow nevertheless, see partOf
	InPart          bool      // it does, so this is not simply refused

	Port, Network, NetworkPort string // what to enter in the forms that allow something. Port is the value of a box, too
}

// ByHand reports whether the owner can allow this in one of the forms, and only there.
func (r noteRow) ByHand() bool {
	return !r.Offer && !r.Allowed && !r.Listed && r.Never == "" && (r.Port != "" || r.Network != "")
}

// ByHand reports whether that is so for one of the rows.
func (l noteList) ByHand() bool { return slices.ContainsFunc(l.Rows, noteRow.ByHand) }

// Boxes reports whether there is one to tick.
func (l noteList) Boxes() bool {
	return slices.ContainsFunc(l.Rows, func(row noteRow) bool { return row.Offer && !row.Allowed })
}

// noteName says what a note is about.
func noteName(n api.NetworkNote) string {
	switch {
	case n.Address == nil && n.Port == nil:
		return "ping to this server"
	case n.Address == nil:
		return "port " + n.Port.String() + " of this server"
	case n.Port == nil:
		return "ping to " + n.Address.String()
	}
	return n.Address.String() + " port " + n.Port.String()
}

// notesOf makes a list of the notes about a site, with the newest one first.
func notesOf(notes api.NetworkNotes, answer api.SiteNetwork, site api.SiteSpec, lasting time.Duration, now time.Time) noteList {
	list := noteList{Since: answer.Since, Full: notes.HereFull || notes.AwayFull, More: notes.More, Open: !answer.Network.Closed, Days: int(lasting / (24 * time.Hour))}
	list.Unknown = answer.Rules != api.NetworkRulesLoaded || answer.Since.IsZero()
	if list.Open && answer.Problem != "" {
		list.Problem = sentenceEnd(capital(oneLine(answer.Problem)))
	}
	list.Young = !answer.Since.IsZero() && now.Sub(answer.Since) < 7*24*time.Hour
	list.Short = now.Sub(answer.Since) < lasting
	var helpers []string
	for _, note := range notes.Helpers {
		switch {
		case note.Port == nil || note.Allowed:
		case note.Use != nil && ofSomebodyElse(*note.Use, site.Domain):
			row := noteRowOf(note, site)
			row.Offer, row.Never = false, "It cannot be allowed there, because the system gives this port to any program that asks for one. If the site needs it, let that program use a port below 32768 first."
			list.Rows = append(list.Rows, row)
		default:
			helpers = append(helpers, note.Port.String())
			list.Whose = list.Whose || note.Use == nil || note.Use.ListenersUnknown || note.Use.Bridge
		}
	}
	for _, note := range slices.Concat(notes.Here, notes.Away) {
		list.Rows = append(list.Rows, noteRowOf(note, site))
	}
	for _, note := range slices.Concat(notes.Here, notes.Helpers) {
		if note.Port != nil && note.Use != nil && note.Use.Bridge && slices.ContainsFunc(list.Rows, func(row noteRow) bool { return row.Port == note.Port.String() }) {
			list.Elsewhere = elsewhere
		}
	}
	slices.SortStableFunc(list.Rows, func(a, b noteRow) int { return b.First.Compare(a.First) })
	list.Helpers, list.helpers, list.Cut = shortList(helpers), len(helpers), notes.HelpersFull
	return list
}

func noteRowOf(note api.NetworkNote, site api.SiteSpec) noteRow {
	row := noteRow{Name: noteName(note), First: note.First, Allowed: note.Allowed}
	row.Protocols = strings.ToUpper(strings.ReplaceAll(strings.Join(note.Protocols, ", "), "icmp", "ping"))
	if note.Port != nil && note.Address == nil {
		row.Port, row.Offer = note.Port.String(), note.Offer
		row.Listed = slices.Contains(site.Network.Ports, *note.Port)
	} else if note.Port != nil {
		row.Network, row.NetworkPort = note.Address.String(), note.Port.String()
		access := api.NetworkAccess{Network: netip.PrefixFrom(*note.Address, note.Address.BitLen()), Port: note.Port}
		row.Listed = slices.ContainsFunc(site.Network.Networks, func(other api.NetworkAccess) bool { return covers(other, access) })
	}
	use := api.NetworkUse{ListenersUnknown: true}
	if note.Use != nil {
		use = *note.Use
	}
	switch {
	case note.Address != nil && note.Never == "":
		row.There = placeToday(use, site.Domain, false)
	case note.Address == nil && note.Port != nil:
		row.There = portToday(use, site.Domain)
	}
	switch {
	case note.Allowed:
	case note.Never != "":
		row.Never = sentenceEnd(oneLine(note.Never))
	case note.Port == nil && note.Address == nil:
		row.Never = "A ping to this server cannot be allowed."
	case note.Port == nil:
		row.Never = "Only an exception for the whole address, without a port, allows a ping."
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

// elsewhere is said once about all ports of this server for which NetworkUse.Bridge is set.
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
		service, program := oneLine(l.Service), oneLine(l.Program)
		switch {
		case l.Site != nil && *l.Site == site:
			name = "a program of this site"
		case l.Site != nil:
			name = "a program of the site " + l.Site.String()
		case l.Container:
			name = "a container"
		case service != "" && program != "" && program != service:
			name = service + " (" + program + ")"
		case service+program != "":
			name = service + program
			if service != "" {
				name = service
			}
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

// agentSays explains an error of an operation whose errors are for people.
func agentSays(err error) string {
	var reported *rpc.Error
	if errors.As(err, &reported) && reported.Code != rpc.CodeUnknownOp && reported.Message != "" {
		return sentenceEnd(capital(oneLine(reported.Message)))
	}
	return agentProblem(err)
}

// networkView is the part of the tab that is loaded separately, because the agent may take its time.
type networkView struct {
	store.Site
	Now          networkNow
	Here, Wanted string   // on the server and in the panel, if they differ
	Settled      bool     // the overview has the button that applies the settings
	Uses         []string // what is at the ports and in the networks that the site is allowed
	Elsewhere    string   // see elsewhere, if it is so for one of these ports
	Unclear      []string
	Lists        []noteList
	Boxes        bool // the site can be closed here, and what it goes on reaching is ticked
	Allow        bool // more can be allowed here
	Disabled     bool
	Loaded       bool // it comes on its own, to a page that waits for it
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
func settingsInShort(spec, other api.SiteSpec) string {
	text := networkInShort(spec.Network)
	if !sameTarget(spec.Proxy, other.Proxy) {
		if spec.Proxy == nil {
			text += "; no application behind the site"
		} else {
			text += "; the application behind the site is at " + spec.Proxy.String()
		}
	}
	if spec.Enabled != other.Enabled {
		text += map[bool]string{true: "; enabled", false: "; disabled"}[spec.Enabled]
	}
	return text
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
	text := "a closed network allows only the application behind the site at " + spec.Proxy.String() + ", over TCP. What was reached at another address of this server, or over UDP, is refused, and the notes do not tell these apart."
	if !here {
		text = "a closed network allows nothing, unless " + addresses[0].String() + " is this server itself: then it allows the application behind the site there, over TCP."
	}
	for i, row := range l.Rows {
		if row.Port == port.String() && !row.Allowed && strings.Contains(row.Protocols, "TCP") {
			l.Rows[i].Stays, l.Rows[i].InPart = text, here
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
	view.Loaded = true
	return s.renderBlock(w, "sites_network", "network-now", view)
}

// networkViewOf asks the agent. ticked are the values of the boxes that somebody has ticked in a form that comes back.
func (s *server) networkViewOf(ctx context.Context, site store.Site, ticked []string, locked bool) networkView {
	now, answer := s.networkOf(ctx, site)
	view := networkView{Site: site, Now: now, Settled: siteSettled(site), Disabled: locked || site.Status() == store.SiteWorking}
	view.Boxes = !site.Spec.Network.Closed
	view.Allow = site.Spec.Network.Closed && len(site.Spec.Network.Texts()) < api.MaxNetworkExceptions
	if now.Differs {
		view.Here, view.Wanted = settingsInShort(now.Applied, site.Spec), settingsInShort(site.Spec, now.Applied)
	}
	reached := noteList{Title: "What it has reached lately", Unknown: true, Open: true}
	if answer != nil {
		name := site.Spec.Domain
		for _, port := range answer.Ports {
			if slices.Contains(answer.Network.Ports, port.Port) {
				view.Uses = append(view.Uses, "Port "+port.Port.String()+": "+portToday(port.Use, name))
				if port.Use.Bridge {
					view.Elsewhere = elsewhere
				}
			}
		}
		for _, place := range answer.Networks {
			if slices.ContainsFunc(answer.Network.Networks, func(access api.NetworkAccess) bool { return access.Text() == place.Network.Text() }) {
				view.Uses = append(view.Uses, place.Network.Text()+": "+placeToday(place.Use, name, !place.Network.Network.IsSingleIP()))
			}
		}
		for _, sentence := range answer.Unknown {
			view.Unclear = append(view.Unclear, oneLine(sentence))
		}
		notes := answer.Reached
		if !answer.Network.Closed { // then the list is about what stays once it is closed
			notes = afterwards(notes, now.Applied, withNetwork(site.Spec, api.NetworkSpec{Closed: true}))
		}
		reached = notesOf(notes, *answer, site.Spec, api.NetworkReachedFor, s.now())
		reached.Title = "What it has reached lately"
		if answer.Network.Closed {
			reached.partOf(now.Applied)
		} else {
			reached.partOf(site.Spec)
		}
		if answer.Network.Closed {
			refused := notesOf(answer.Refused, *answer, site.Spec, api.NetworkRefusedFor, s.now())
			refused.Title, refused.Refused = "Refused lately", true
			refused.partOf(now.Applied)
			view.Lists = append(view.Lists, refused)
			reached.Title, reached.Folded = "What it has reached while its network was open", len(ticked) == 0 && reached.Entries() > 0
		}
	}
	if view.Boxes {
		reached.tick(ticked)
	}
	if reached.Entries() > 0 || answer != nil && (!answer.Network.Closed || reached.Full || reached.Cut || reached.More > 0) {
		view.Lists = append(view.Lists, reached)
	}
	return view
}

// tick ticks the boxes of a form again that has come back. What the list has not any more gets a line of its own, so that
// nothing that somebody has chosen gets lost without a word.
func (l *noteList) tick(values []string) {
	for _, value := range values {
		if i := slices.IndexFunc(l.Rows, func(row noteRow) bool { return row.Port == value && value != "" }); i >= 0 {
			l.Rows[i].Ticked = true
			continue
		}
		if name := tickedNames([]string{value}); name != "" { // otherwise no box has this
			l.Rows = append(l.Rows, noteRow{Name: name, Port: value, Ticked: true})
		}
	}
}

// networkRefusal is what the overview says about the newest note of a closed site.
type networkRefusal struct {
	Name  string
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

// notOffered says which of the ticked ports a box may not allow at this moment, or returns "". Somebody else can be there
// since the list was made. Whoever wants it nevertheless allows it by hand, with a code.
func (s *server) notOffered(ctx context.Context, site ident.Domain, kept api.NetworkSpec) string {
	if len(kept.Texts()) == 0 {
		return ""
	}
	answer, err := s.askNetwork(ctx, site, kept)
	if err != nil {
		return "What you have ticked could not be checked. " + agentSays(err) + " Nothing was changed. Try it again in a moment, or close the network without a tick."
	}
	var not []string
	for _, port := range kept.Ports {
		if !slices.ContainsFunc(answer.Ports, func(use api.NetworkPort) bool { return use.Port == port && use.Offer }) {
			not = append(not, "port "+port.String()+" of this server")
		}
	}
	if len(not) == 0 {
		return ""
	}
	return "This cannot stay allowed with a tick, because it is not certain any more that nobody else is there: " + enumerate(not) + ". Nothing was changed. Take the tick away, and allow it by hand afterwards if the site needs it."
}

// tickedNames says in words what somebody has ticked. The value of a box is a port of this server.
func tickedNames(values []string) string {
	var names []string
	for _, value := range values {
		if port, err := ident.ParsePort(value); err == nil { // otherwise no box has this
			names = append(names, "port "+port.String()+" of this server")
		}
	}
	return shortList(names)
}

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
			stays, inPart = " Of "+row.Name+", "+row.Stays, row.InPart
		}
		if !row.Allowed && !row.InPart {
			lost = append(lost, row.Name)
		}
	}
	text := "Reached lately and refused from then on: nothing that the panel has noted."
	switch {
	case len(lost) > 0:
		text = "Reached lately and refused from then on: " + shortList(lost) + "."
	case list.Helpers != "" || inPart:
		text = "Reached lately and refused from then on: nothing of which that is certain."
	}
	text += stays
	if list.Helpers != "" {
		text += " The site also reached ports that programs get by chance: " + list.Helpers + ". "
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
	if texts := network.Texts(); len(texts) > 0 {
		lines = append(lines, "- Allowed again: "+enumerate(texts)+". These exceptions count at once, also if something else is there today, for example because this is another server.")
		lines = append(lines, todayLines(want.Site, network, backup.Ports, backup.Networks, backup.Unknown)...)
	}
	return lines
}

// patient lets the answer to a request take longer than the server allows otherwise. nginx waits longer still, see panel.conf.tmpl.
func patient(w http.ResponseWriter, limit time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(limit)) // without it, the answer only comes too late
}
