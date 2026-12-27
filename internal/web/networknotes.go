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
	Young   bool // the notes began less than a week ago
	Full    bool
	Unknown bool   // so an empty list says nothing
	Problem string // of the rules, for an open site. A closed one has it at its label
	Rows    []noteRow
	Helpers string // the ports, with commas
	More    int
}

type noteRow struct {
	Name, Protocols string
	First           time.Time
	There           string // what is at a port of this server
	Allowed         bool
	Offer           bool
	Without         string // why there is no button
	Keep            string // the value of its box, see keptException

	Port, Network, NetworkPort string // for the forms that allow something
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

// notesOf makes a list of the notes. site is the one that they are about.
func notesOf(notes api.NetworkNotes, answer api.SiteNetwork, site ident.Domain, now time.Time) noteList {
	list := noteList{Since: answer.Since, Full: notes.HereFull || notes.AwayFull, More: notes.More, Open: !answer.Network.Closed}
	list.Unknown = answer.Rules != api.NetworkRulesLoaded || answer.Since.IsZero()
	if list.Open && answer.Problem != "" {
		list.Problem = sentenceEnd(capital(oneLine(answer.Problem)))
	}
	list.Young = !answer.Since.IsZero() && now.Sub(answer.Since) < 7*24*time.Hour
	for _, note := range slices.Concat(notes.Here, notes.Away) {
		row := noteRow{Name: noteName(note), Protocols: enumerate(note.Protocols), First: note.First, Allowed: note.Allowed, Offer: note.Offer}
		row.Protocols = strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(row.Protocols, "icmp", "ping"), " and ", ", "))
		if note.Port != nil && note.Address == nil {
			row.Port, row.Keep = note.Port.String(), note.Port.String()
		} else if note.Port != nil {
			row.Network, row.NetworkPort = note.Address.String(), note.Port.String()
			row.Keep = row.Network + " " + row.NetworkPort
		}
		if note.Address == nil && note.Use != nil {
			row.There = thereToday(*note.Use, site)
		}
		if !note.Allowed && !note.Offer {
			row.Without = withoutOffer(note, len(answer.Unknown) > 0, list.Open)
		}
		list.Rows = append(list.Rows, row)
	}
	slices.SortStableFunc(list.Rows, func(a, b noteRow) int { return b.First.Compare(a.First) })
	var helpers []string
	for _, note := range notes.Helpers {
		if note.Port != nil && !note.Allowed {
			helpers = append(helpers, note.Port.String())
		}
	}
	if list.Helpers = shortList(helpers); notes.HelpersFull && len(helpers) > 0 {
		list.Helpers += " and others"
	}
	return list
}

// withoutOffer says why nothing allows what a note is about with a button.
func withoutOffer(note api.NetworkNote, unclear, open bool) string {
	byHand := "enter it by hand."
	if open {
		byHand = "enter it by hand once the network is closed."
	}
	switch {
	case note.Port == nil && note.Address == nil:
		return "A ping to this server cannot be allowed."
	case note.Port == nil:
		return "Only an exception for the whole address, without a port, allows a ping."
	case note.Address != nil:
		access := api.NetworkAccess{Network: netip.PrefixFrom(*note.Address, note.Address.BitLen()), Port: note.Port}
		if err := access.Check(); err != nil {
			return sentence(err)
		}
	case unclear:
		return "It is not certain enough what is there. If the site needs it nevertheless, " + byHand
	}
	return "This does not belong to the site. If it needs it nevertheless, " + byHand
}

// thereToday says what a port of this server is there for.
func thereToday(use api.NetworkUse, site ident.Domain) string {
	var there []string
	if use.Panel {
		there = append(there, "the panel itself")
	}
	if use.SSH {
		there = append(there, "SSH")
	}
	for _, domain := range use.TargetOf {
		if domain == site {
			there = append(there, "the application of this site")
		} else {
			there = append(there, "the application of "+domain.String()+", which is reached here past the password of that site")
		}
	}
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
			name = service
			if service == "" {
				name = program
			}
		}
		listeners = append(listeners, name)
	}
	if use.More {
		listeners = append(listeners, "others")
	}
	text := ""
	if len(there) > 0 {
		text = capital(strings.Join(there, "; ")) + ". "
	}
	if len(listeners) == 0 {
		return text + "The panel sees nobody listening there today, but a container could be there nevertheless."
	}
	return text + "Listening there today: " + enumerate(listeners) + "."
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
	Uses         []string // what is at the ports that the site is allowed
	Unclear      []string
	Lists        []noteList
	Boxes        bool // the site can be closed here, and what it goes on reaching is ticked
	Allow        bool // more can be allowed here
	Disabled     bool
}

func (s *server) siteNetworkNow(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	now, answer := s.networkOf(r.Context(), site)
	view := networkView{Site: site, Now: now, Settled: siteSettled(site), Disabled: site.Status() == store.SiteWorking}
	view.Boxes = !site.Spec.Network.Closed
	view.Allow = site.Spec.Network.Closed && len(site.Spec.Network.Texts()) < api.MaxNetworkExceptions
	if now.Differs {
		view.Here, view.Wanted = networkInShort(*now.Network), networkInShort(site.Spec.Network)
	}
	if answer != nil {
		name := site.Spec.Domain
		for _, port := range answer.Ports {
			view.Uses = append(view.Uses, "Port "+port.Port.String()+": "+thereToday(port.Use, name))
		}
		for _, sentence := range answer.Unknown {
			view.Unclear = append(view.Unclear, oneLine(sentence))
		}
		reached := notesOf(answer.Reached, *answer, name, s.now())
		reached.Title = "What it has reached lately"
		if answer.Network.Closed {
			refused := notesOf(answer.Refused, *answer, name, s.now())
			refused.Title, refused.Refused = "Refused lately", true
			view.Lists = append(view.Lists, refused)
			reached.Title, reached.Folded = "What it has reached while its network was open", true
			if len(reached.Rows) > 0 || reached.Helpers != "" {
				view.Lists = append(view.Lists, reached)
			}
		} else {
			view.Lists = append(view.Lists, reached)
		}
	}
	return s.renderBlock(w, "sites_network", "network-now", view)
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

// portsToday asks what is at these ports of the server, for a question. There is a line for each.
func (s *server) portsToday(ctx context.Context, site ident.Domain, ports []ident.Port) []string {
	if len(ports) == 0 {
		return nil
	}
	answer, err := callAgentWithin[api.SiteNetwork](ctx, s, s.networkTimeout, api.OpSiteNetwork, api.NetworkQuery{Site: site, Ports: ports})
	if err != nil {
		return []string{"- Not known: who listens there today. " + agentSays(err)}
	}
	return portLines(site, ports, answer.Ports, answer.Unknown)
}

func portLines(site ident.Domain, ports []ident.Port, uses []api.NetworkPort, unknown []string) (lines []string) {
	for _, port := range ports {
		text := "it could not be found out."
		if i := slices.IndexFunc(uses, func(use api.NetworkPort) bool { return use.Port == port }); i >= 0 {
			text = thereToday(uses[i].Use, site)
		}
		lines = append(lines, "- At port "+port.String()+": "+text)
	}
	for _, sentence := range unknown {
		lines = append(lines, "- Not certain: "+oneLine(sentence))
	}
	return lines
}

// keptException reads the value of a box: a port of this server, or an address and a port.
func keptException(value string) (port *ident.Port, access *api.NetworkAccess, err error) {
	host, number, away := strings.Cut(value, " ")
	if !away {
		number = host
	}
	parsed, err := ident.ParsePort(number)
	if err != nil {
		return nil, nil, err
	}
	if !away {
		return &parsed, nil, nil
	}
	network, err := ident.ParseNetwork(host)
	if err != nil {
		return nil, nil, err
	}
	return nil, &api.NetworkAccess{Network: network, Port: &parsed}, nil
}

// keptExceptions reads what somebody has ticked before the network of a site is closed.
func keptExceptions(form url.Values) (kept api.NetworkSpec, err error) {
	kept.Closed = true
	for _, value := range form["keep"] {
		port, access, err := keptException(value)
		switch {
		case err != nil:
			return kept, err
		case port != nil:
			kept.Ports = append(kept.Ports, *port)
		default:
			kept.Networks = append(kept.Networks, *access)
		}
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
	answer, err := callAgentWithin[api.SiteNetwork](ctx, s, s.networkTimeout, api.OpSiteNetwork, api.NetworkQuery{Site: site.Spec.Domain})
	if err != nil {
		return unknown + agentSays(err)
	}
	list := notesOf(answer.Reached, answer, site.Spec.Domain, s.now())
	if list.Unknown && len(list.Rows) == 0 {
		return unknown + "The panel has no notes about it at present."
	}
	var lost []string
	for _, row := range list.Rows {
		if !row.Allowed && !slices.Contains(kept.Texts(), row.Name) {
			lost = append(lost, row.Name)
		}
	}
	text := "Reached lately and refused from then on: "
	switch {
	case len(lost) == 0:
		text += "nothing that the panel knows of."
	default:
		text += shortList(lost) + "."
	}
	if list.Full || list.More > 0 {
		text += " There can be more, because the list was full."
	}
	return text
}

// unreadField says why the backup could not be read when the question about a restore was asked. The request that confirms
// it does not try that again: it can take a minute, and the code would have ended.
const unreadField = "network_unread"

// restoredNetwork says for the question before a site is brought back what it reaches then. That is in the backup, which has
// to be read for it.
func (s *server) restoredNetwork(ctx context.Context, want siteRestore, form url.Values) []string {
	unread := func(reason string) []string {
		return []string{"- Not known: what the site reaches in the network then. " + reason + " If its network was closed, its exceptions count again, also if port 3000 or 10.0.0.5 is something else here today. If you bring it back, look at its tab Network afterwards."}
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
	if !network.Closed {
		return []string{"- Reaches in the network: everything on this server and in its private networks. It was open then."}
	}
	texts := network.Texts()
	if len(texts) == 0 {
		return []string{"- Reaches in the network: nothing else on this server and in private networks. It was closed then, without exceptions."}
	}
	lines := []string{"- Allowed again: " + enumerate(texts) + ". Its network was closed then, with these exceptions. They count at once, also if something else is there today, for example because this is another server."}
	return append(lines, portLines(want.Site, network.Ports, backup.Ports, backup.Unknown)...)
}

// patient lets the answer to a request take longer than the server allows otherwise. nginx waits for 75 seconds.
func patient(w http.ResponseWriter, limit time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(limit)) // without it, the answer only comes too late
}
