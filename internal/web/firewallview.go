package web

import (
	"cmp"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Firewall shows of the rules of the panel and of what the server has. Whoever takes a port for closed that
// is open leaves a program to strangers, so whatever is not certain is said.

// portRow is a row of one of the lists of the page.
type portRow struct {
	Name  texts.Text
	Code  bool        // the name is a rule as ufw writes it
	State statusLabel // Label is nil if it is not known, or if there is nothing to say
	Facts []texts.Text
	Note  string       // of the owner
	Says  []texts.Text // what is not as usual, a line for each

	Title  texts.Text // the rule for whom hears the button, if there is one
	Rule   int64      // to delete it from the list of the panel, or 0
	Delete *extraRule // to delete one that is not in that list, or nil
}

var (
	portOpenToo   = statusLabel{texts.Of("firewall.open"), "status-orange"} // and not only for whom it should be
	portOpen      = statusLabel{texts.Of("firewall.open"), "status-green"}
	portOpenToAll = statusLabel{texts.Of("firewall.open_to_all"), "status-red"}
	portOpenRest  = statusLabel{texts.Of("firewall.open_to_others"), "status-red"} // only whom the rule is for is kept out
	portOpenMore  = statusLabel{texts.Of("firewall.open_to_others_too"), "status-red"}
	portClosed    = statusLabel{texts.Of("firewall.closed"), "status-orange"}
	portClosedToo = statusLabel{texts.Of("firewall.closed_for_some"), "status-orange"} // others whom the rule is for get in
	portUncertain = statusLabel{texts.Of("firewall.not_certain"), "status-orange"}
)

// isUsual reports whether a port is open for whom it should be, and nothing speaks against that.
func (s statusLabel) isUsual() bool { return s.Class == portOpen.Class }

// toAll reports whether a port is open beyond what the rule about it says: to everybody, or to all but those.
func (s statusLabel) toAll() bool { return s.Class == portOpenToAll.Class }

// isFirewallOn reports whether the firewall refuses what no rule is about. Without that, only what a rule closes is closed.
func isFirewallOn(state api.FirewallStatus) bool {
	return state.Installed && state.Active && (state.Incoming == "deny" || state.Incoming == "reject")
}

// letsInAll reports whether everybody reaches every port that no rule closes, or every port at all.
func letsInAll(state api.FirewallStatus) bool {
	return state.Installed && (!state.Active || state.Incoming == "allow")
}

// whoGetsIn says for whom a rule is.
func whoGetsIn(state api.FirewallStatus, rule api.FirewallRule) texts.Text {
	out, perhaps := keepsSomeOut(state, rule)
	return whoButSome(rule.From, out, perhaps)
}

// whoButSome says for whom a rule is. out is true if another one keeps some of them out, and perhaps if that is not certain.
func whoButSome(from *netip.Prefix, out, perhaps bool) texts.Text {
	switch {
	case from == nil && out:
		return texts.Of("firewall.everybody_but")
	case from == nil && perhaps:
		return texts.Of("firewall.everybody_perhaps_but")
	case from == nil:
		return texts.Of("firewall.everybody")
	case out:
		return texts.Of("firewall.only_but", "from", networkName(*from))
	case perhaps:
		return texts.Of("firewall.only_perhaps_but", "from", networkName(*from))
	}
	return texts.Of("firewall.only", "from", networkName(*from))
}

// keepsSomeOut reports whether another rule keeps some of those out whom a rule is for, or may do that. If it is about all of them,
// the state of the port says it.
func keepsSomeOut(state api.FirewallStatus, rule api.FirewallRule) (certain, perhaps bool) {
	in, out, both := false, false, false
	for _, span := range reach.Compare(state, state, rule) {
		switch {
		case !span.Within(rule) || span.IPv6 && !state.IPv6:
		case len(span.Against) == 0 || span.GetsIn():
			in = in || !span.StaysOut()
		case span.StaysOut():
			out = true
		default:
			both = true
		}
	}
	return out && (in || both), in && both
}

// factsOf says for whom a rule is and what listens there. If everybody gets in whatever the rule says, that is a line of its own,
// so that nobody takes the rule for what counts.
func factsOf(state api.FirewallStatus, known bool, rule api.FirewallRule, toAll bool) (facts, says []texts.Text) {
	listens := listensInShort(state, known, rule)
	switch {
	case !toAll:
		return []texts.Text{whoGetsIn(state, rule), listens}, nil
	case rule.From != nil:
		says = []texts.Text{texts.Of("firewall.only_does_not_count", "from", networkName(*rule.From))}
	}
	return []texts.Text{listens}, says
}

// portTo names a rule within a sentence.
func portTo(rule api.FirewallRule) texts.Text {
	if rule.From == nil {
		return texts.Of("firewall.port_to_everybody", "port", portName(rule))
	}
	return texts.Of("firewall.port_to", "port", portName(rule), "from", networkName(*rule.From))
}

// listener returns what listens on the port of a rule.
func listener(state api.FirewallStatus, rule api.FirewallRule) (service api.Service, listens bool) {
	i := slices.IndexFunc(state.Services, func(s api.Service) bool { return s.Port == rule.Port.String() && s.Proto == rule.Proto })
	if i < 0 {
		return api.Service{}, false
	}
	service = state.Services[i]
	service.Program = oneLine(service.Program) // any program can call itself anything
	return service, true
}

// listensInShort is serviceOn for a row.
func listensInShort(state api.FirewallStatus, known bool, rule api.FirewallRule) texts.Text {
	service, listens := listener(state, rule)
	switch {
	case !known || !state.Installed: // without a firewall, the agent looks no further
		return texts.Of("firewall.row_listener_unknown")
	case !listens:
		return texts.Of("firewall.row_nothing")
	case service.Local && service.Program == "":
		return texts.Of("firewall.row_local")
	case service.Local:
		return texts.Of("firewall.row_local_program", "program", service.Program)
	case service.Program == "":
		return texts.Of("firewall.row_program")
	}
	return texts.Of("firewall.row_listens", "program", service.Program)
}

// fixedPortOf returns the port of the server itself that a rule is about.
func fixedPortOf(state api.FirewallStatus, rule api.FirewallRule) (port api.FixedPort, ok bool) {
	if i := slices.IndexFunc(state.Fixed, func(f api.FixedPort) bool { return f.Is(rule) }); i >= 0 {
		return state.Fixed[i], true
	}
	return api.FixedPort{}, false
}

// ownPort is a rule of the panel, compared with the server.
type ownPort struct {
	State   statusLabel
	Says    []texts.Text
	Lacking bool // the server does not have the rule or only a part of it, and gets it with the next change
	Missing bool // it has nothing of it, and State says that and nothing worse
}

// compareRule says what the server makes of a rule of the panel.
func compareRule(state api.FirewallStatus, rule api.FirewallRule) ownPort {
	_, change := reach.After(state, []api.FirewallRule{rule}, nil)
	is := ownPort{Lacking: len(change.Added) > 0}
	if fixed, ok := fixedPortOf(state, rule); ok {
		is.State = statusLabel{texts.Of("firewall.not_needed"), "status-orange"}
		is.Says = []texts.Text{texts.Of("firewall.used_by_server", "purpose", purposeInText(fixed))}
	}
	switch {
	case !state.Installed: // the page says on top what to do
		return ownPort{State: portOpenToAll}
	case !state.Active:
		if is.State = portOpenToAll; is.Lacking {
			is.Says = []texts.Text{texts.Of("firewall.lacking")}
		}
		return is
	case is.State.Label != nil:
		return is
	case rule.From != nil && rule.From.Addr().Is6() && !state.IPv6:
		if is.State = portClosed; letsInAll(state) {
			is.State = portOpenRest
		}
		is.Says = []texts.Text{texts.Of("firewall.closed_without_ipv6")}
		return is
	}
	own := ownRules(state, rule)
	left := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Left && e.Is(rule) })
	foreign := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return !e.Own && !e.Left && e.Is(rule) })
	by, certain := api.ClosedBy(state.Rules, rule)
	blocked := by >= 0 && !(state.Rules[by].Own && state.Rules[by].Is(rule))
	is.State = portOpen
	switch {
	case blocked && certain:
		is.State = closedFor(state, rule)
		is.say(texts.Of("firewall.closed_by", "rule", state.Rules[by].Text))
	case len(own) == 0 && left >= 0:
		is.State = statusLabel{texts.Of("firewall.open_for_now"), "status-orange"}
		is.say(texts.Of("firewall.only_left"))
	case len(own) == 0 && foreign < 0:
		is.Missing = true
		is.State = statusLabel{texts.Of("firewall.not_on_server"), "status-orange"}
	case slices.ContainsFunc(own, func(e api.FirewallEntry) bool { return !e.Opens() }):
		is.State = closedFor(state, rule)
		is.say(texts.Of("firewall.changed_to_close"))
	case onlyFor(state, rule) != "": // somebody has deleted the other half
		is.State = statusLabel{texts.Of("firewall.only_for", "kind", onlyFor(state, rule)), "status-orange"}
	case blocked:
		is.State = portUncertain
	case slices.ContainsFunc(own, func(e api.FirewallEntry) bool { return e.Action == "limit" }):
		is.State = statusLabel{texts.Of("firewall.limited"), "status-orange"}
		is.say(texts.Of("firewall.changed_to_limit"))
	}
	if blocked && !certain { // whatever else is wrong
		is.say(texts.Of("firewall.maybe_closed_by", "rule", state.Rules[by].Text))
	}
	if foreign >= 0 && !(blocked && certain) {
		is.say(texts.Of("firewall.opened_by_other", "rule", entryName(state.Rules[foreign])))
	}
	is.withOthers(state, rule)
	return is
}

// ownRules returns what the server has of a rule of the panel. It is two rules if somebody has changed one half for itself.
func ownRules(state api.FirewallStatus, rule api.FirewallRule) (own []api.FirewallEntry) {
	for _, e := range state.Rules {
		if e.Own && !e.Left && e.Is(rule) {
			own = append(own, e)
		}
	}
	return own
}

// closedFor is the state of a port that a rule closes. It may only close it for some of those whom another rule is for.
func closedFor(state api.FirewallStatus, rule api.FirewallRule) statusLabel {
	if slices.ContainsFunc(reach.Compare(state, state, rule), func(span reach.Span) bool { return span.Within(rule) && !span.StaysOut() }) {
		return portClosedToo
	}
	return portClosed
}

func (is *ownPort) say(what texts.Text) { is.Says = append(is.Says, what) }

// withOthers has the state of a port say it if others get in as well, whom the rule is not for.
func (is *ownPort) withOthers(state api.FirewallStatus, rule api.FirewallRule) {
	usual := is.State.Class == portOpen.Class
	who := whoElse(state, rule)
	switch {
	case letsInAll(state) && who.insideIn && (who.byPolicy || is.Lacking):
		is.Missing = false
		if is.State, is.Says = who.beyond(), nil; is.Lacking {
			is.say(texts.Of("firewall.lacking"))
		}
	case letsInAll(state) && who.byPolicy:
		is.State = portOpenRest
	case who.unknown && usual:
		is.State = portUncertain
	}
	if len(who.others) > 0 {
		is.say(texts.Of("firewall.others_too", "rules", who.others))
	}
	if len(who.perhaps) > 0 {
		is.say(texts.Of("firewall.others_perhaps", "rules", who.perhaps))
	}
	if len(who.others)+len(who.perhaps) > 0 && is.State.Class == portOpen.Class {
		is.State = portOpenToo
	}
}

// whoElse is about everybody whom a rule is not for.
type whoElseGetsIn struct {
	everybody       bool         // whoever it is, he gets in for certain
	insideIn        bool         // whom the rule is for gets in for certain
	byPolicy        bool         // others do because no rule closes the port
	unknown         bool         // nobody knows whether they do because of that
	others, perhaps []texts.Text // rules that let them in. Those of the panel for other addresses are rows of their own.
}

// beyond is the state of a port that lets in more than whom the rule is for, because no rule closes it.
func (who whoElseGetsIn) beyond() statusLabel {
	if who.everybody {
		return portOpenToAll
	}
	return portOpenMore
}

func whoElse(state api.FirewallStatus, rule api.FirewallRule) whoElseGetsIn {
	who := whoElseGetsIn{everybody: true, insideIn: true}
	var found []int
	for _, span := range reach.Compare(state, state, rule) {
		if span.IPv6 && !state.IPv6 {
			continue // the page says that nobody gets in that way
		}
		who.everybody = who.everybody && span.GetsIn()
		switch {
		case span.Within(rule):
			who.insideIn = who.insideIn && span.GetsIn()
			continue
		case span.StaysOut():
			continue
		case len(span.By) == 0:
			who.byPolicy = who.byPolicy || span.GetsIn()
			who.unknown = who.unknown || !span.GetsIn()
		}
		for _, i := range span.By {
			if e := state.Rules[i]; !slices.Contains(found, i) && !(e.Own && e.Rule != nil && e.Rule.From != nil) {
				found = append(found, i)
			}
		}
	}
	slices.Sort(found)
	for _, i := range found {
		if state.Rules[i].Match != nil {
			who.others = append(who.others, ruleName(state.Rules[i]))
		} else {
			who.perhaps = append(who.perhaps, ruleName(state.Rules[i]))
		}
	}
	return who
}

// onlyFor returns for which kind of address there are rules like this one, if there are none for the other, and otherwise "".
func onlyFor(state api.FirewallStatus, rule api.FirewallRule) string {
	var kinds []string
	for _, ipv6 := range rule.Families() {
		if slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Is(rule) && e.In(ipv6) > 0 }) {
			kinds = append(kinds, api.AddressKind(ipv6))
		}
	}
	if rule.From != nil || !state.IPv6 || len(kinds) != 1 {
		return ""
	}
	return kinds[0]
}

// entryName returns a rule as ufw writes it, which does not say if only one half is left.
func entryName(e api.FirewallEntry) texts.Text {
	if e.Only != "" {
		return texts.Of("firewall.rule_only_for", "rule", e.Text, "kind", e.Only)
	}
	return texts.Verbatim(e.Text)
}

// purposeOf says in the language of the page what the server needs a port for.
func purposeOf(port api.FixedPort) texts.Text {
	switch port.Purpose {
	case "Websites":
		return texts.Of("firewall.websites")
	case "Websites with HTTP/3":
		return texts.Of("firewall.websites_http3")
	case "Websites and the panel":
		return texts.Of("firewall.websites_and_panel")
	}
	return texts.Verbatim(port.Purpose) // SSH
}

// purposeInText is purposeOf within a sentence.
func purposeInText(port api.FixedPort) texts.Text {
	switch port.Purpose {
	case "Websites":
		return texts.Of("firewall.websites_in_text")
	case "Websites with HTTP/3":
		return texts.Of("firewall.websites_http3_in_text")
	case "Websites and the panel":
		return texts.Of("firewall.websites_and_panel_in_text")
	}
	return purposeOf(port)
}

// fixedRows are the ports of the server itself. Those for the same purpose about which the same is said share a row.
func fixedRows(state api.FirewallStatus) (rows []portRow, unusual int) {
	type group struct {
		purpose string
		against bool // see fixedRow
	}
	shared, names := map[group]int{}, map[group][]string{}
	for _, port := range state.Fixed {
		row, name := fixedRow(state, port), port.Port+"/"+port.Proto
		if !row.State.isUsual() {
			if state.Installed && !letsInAll(state) {
				unusual++
			}
			rows = append(rows, row)
			continue
		}
		same := group{port.Purpose, fixedAgainst(state, port)}
		at, ok := shared[same]
		if !ok {
			at = len(rows)
			shared[same], rows = at, append(rows, row)
		}
		names[same] = append(names[same], name)
		rows[at].Name = texts.Of("firewall.ports", "names", names[same])
	}
	return rows, unusual
}

// fixedAgainst reports whether a rule keeps somebody out, or may do that, of a port of the server itself.
func fixedAgainst(state api.FirewallStatus, port api.FixedPort) bool {
	number, err := ident.ParsePort(port.Port)
	return err == nil && slices.ContainsFunc(reach.Compare(state, state, api.FirewallRule{Port: number, Proto: port.Proto}), func(span reach.Span) bool { return len(span.Against) > 0 })
}

func fixedRow(state api.FirewallStatus, port api.FixedPort) portRow {
	row := portRow{Name: texts.Verbatim(port.Port + "/" + port.Proto), Facts: []texts.Text{purposeOf(port)}}
	uncertain := func(label texts.Text) { row.State = statusLabel{label, "status-orange"} }
	switch {
	case !state.Active, letsInAll(state) && !port.Open && port.Closed == "" && port.Limited == "":
		row.State = portOpenToAll
		if state.Active && fixedAgainst(state, port) {
			row.State, row.Facts = statusLabel{texts.Of("firewall.open"), "status-red"}, append(row.Facts, texts.Of("firewall.everybody_but"))
		}
		if state.Active {
			row.Says = append(row.Says, texts.Of("firewall.open_without_rule"))
		}
	case letsInAll(state) && !port.Open && port.Closed == "":
		row.State = portUncertain // the agent only looks at the rules
	case port.Open && port.Unclear != "":
		row.State = portUncertain
		row.Says = append(row.Says, texts.Of("firewall.maybe_closed_by", "rule", port.Unclear))
	case port.Open:
		// Nobody knows whether the rule of the setup stands before one that keeps somebody out.
		if row.State = portOpen; fixedAgainst(state, port) {
			row.Facts = append(row.Facts, texts.Of("firewall.everybody_perhaps_but"))
		} else {
			row.Facts = append(row.Facts, texts.Of("firewall.everybody"))
		}
	case port.Only != "":
		uncertain(texts.Of("firewall.only_for", "kind", port.Only))
		switch {
		case port.Closed != "":
			row.Says = append(row.Says, texts.Of("firewall.setup_leaves_rule", "rule", port.Closed))
		case port.Alone:
			row.Says = append(row.Says, texts.Of("firewall.setup_leaves_ssh"))
		default:
			row.Says = append(row.Says, texts.Of("firewall.setup_opens"))
		}
	case port.Limited != "":
		uncertain(texts.Of("firewall.only_for_some"))
		row.Says = append(row.Says, texts.Of("firewall.setup_leaves_limit", "limit", sentenceEnd(port.Limited)))
	case port.Closed != "":
		row.State = portClosed
		row.Says = append(row.Says, texts.Of("firewall.setup_leaves_rule", "rule", port.Closed))
	default:
		uncertain(texts.Of("firewall.not_to_everybody"))
		row.Says = append(row.Says, texts.Of("firewall.no_rule_opens"))
	}
	return row
}

// stateOf says whether a rule that nobody has asked this panel for lets in whom it is for, and why not. closed is only true if
// another one certainly keeps them out.
func stateOf(state api.FirewallStatus, e api.FirewallEntry) (label statusLabel, says []texts.Text, closed bool) {
	switch {
	case !state.Active:
		return portOpenToAll, nil, false
	case e.Match == nil:
		return portUncertain, []texts.Text{texts.Of("firewall.cannot_tell")}, false
	case e.Rule == nil && letsInAll(state) && e.Match.From != nil: // others get in as well, at each port by other rules
		return portUncertain, nil, false
	}
	is := standingOf(state, e)
	if !is.known {
		return portUncertain, nil, false
	}
	var who whoElseGetsIn
	if e.Rule != nil && letsInAll(state) {
		who = whoElse(state, *e.Rule)
	}
	switch {
	case is.out && !is.in && !is.both && !is.fixed:
		says = []texts.Text{texts.Of("firewall.closed_by", "rule", state.Rules[is.against].Text)}
		if who.byPolicy {
			return portOpenRest, says, false
		}
		return portClosed, says, true
	case !is.in && is.against < 0: // ufw does not load it, for example without rules for IPv6
		return portUncertain, nil, false
	case !is.in: // it depends on what nobody can tell
		if label = portUncertain; who.byPolicy {
			label = who.beyond()
		}
		return label, []texts.Text{texts.Of("firewall.maybe_closed_by", "rule", state.Rules[is.against].Text)}, false
	case who.byPolicy:
		return who.beyond(), nil, false
	case letsInAll(state) && e.Only != "" && who.everybody: // the rest gets in by the policy
		return portOpenToAll, nil, false
	case !letsInAll(state) && e.Only != "" && e.Rule != nil:
		return statusLabel{texts.Of("firewall.only_for", "kind", e.Only), "status-orange"}, nil, false
	}
	return portOpenToo, nil, false
}

// leftRow is a port that SSH has used before. closed is true if another rule certainly keeps everybody out.
func leftRow(state api.FirewallStatus, e api.FirewallEntry) (row portRow, closed bool) {
	row = portRow{Name: texts.Verbatim(portName(*e.Rule)), Facts: []texts.Text{texts.Of("firewall.left"), whoGetsIn(state, *e.Rule)}}
	if row.State, row.Says, closed = stateOf(state, e); row.State.toAll() {
		row.Facts = row.Facts[:1] // whomever the rule is for
	}
	row.Says = append(row.Says, texts.Of("firewall.left_close", "command", deleteCommand(e)))
	return row, closed
}

func deleteCommand(e api.FirewallEntry) string {
	return "ufw delete " + strings.TrimPrefix(e.Text, "ufw ")
}

// otherRows divides the rules that the panel has not made into those that can let somebody in and the rest. open is how
// many of them are not certainly closed by another one.
func otherRows(state api.FirewallStatus) (opening []portRow, rest []texts.Text, open int) {
	for _, e := range state.Rules {
		if e.Own || e.Left {
			continue
		}
		about := cmp.Or(e.Match, e.Unclear) // nil if it is about the other direction
		if !e.Opens() || about == nil {
			rest = append(rest, entryName(e))
			continue
		}
		row := portRow{Name: entryName(e), Code: true}
		var closed bool
		row.State, row.Says, closed = stateOf(state, e)
		if !row.State.toAll() && (e.Match != nil || about.From != nil) {
			row.Facts = append(row.Facts, whoseRule(state, e))
		}
		if e.Rule != nil {
			row.Facts = append(row.Facts, listensInShort(state, true, *e.Rule))
		}
		if !closed {
			open++
		}
		opening = append(opening, row)
	}
	return opening, rest, open
}

// whoseRule says for whom a rule is that somebody has made on the server. It can be for several ports, for every one, or for what
// the panel cannot read.
func whoseRule(state api.FirewallStatus, e api.FirewallEntry) texts.Text {
	from := cmp.Or(e.Match, e.Unclear).From
	var out, perhaps bool
	if e.Match != nil {
		is := standingOf(state, e)
		out, perhaps = is.out && is.in && !is.fixed, !is.known || (is.both || is.out) && is.in
	} else {
		perhaps = slices.ContainsFunc(state.Rules, func(other api.FirewallEntry) bool {
			return !other.Opens() && (isPlaced(e, false) && comesBefore(other, e, false) || isPlaced(e, true) && comesBefore(other, e, true))
		})
	}
	return whoButSome(from, out, perhaps)
}

// standing says who of those whom a rule is for gets in at its ports, by this rule and by those before it.
type standing struct {
	in, out, both bool // there are some who get in, some who do not, and some about whom it is not certain
	fixed         bool // a port of the server itself is among them. Nobody knows where the rule of the setup for it stands
	against       int  // a rule that keeps somebody out, or -1
	known         bool
}

const maxEarlier = 20 // rules before one that are compared with it

// standingOf looks at each part of a rule for several ports that the rules before it treat alike.
func standingOf(state api.FirewallStatus, e api.FirewallEntry) standing {
	is := standing{against: -1, known: true, fixed: slices.ContainsFunc(state.Fixed, func(f api.FixedPort) bool {
		number, err := ident.ParsePort(f.Port)
		return err == nil && isAboutPort(*e.Match, number, f.Proto)
	})}
	some := state // with those rules alone, and this one, which comes after them
	some.Fixed, some.Rules, some.Incoming = nil, nil, "deny"
	var places []int // of these rules in state
	for i, other := range state.Rules {
		if comesBefore(other, e, false) && isPlaced(e, false) || comesBefore(other, e, true) && isPlaced(e, true) {
			some.Rules, places = append(some.Rules, other), append(places, i)
		}
	}
	if len(some.Rules) > maxEarlier {
		return standing{against: -1}
	}
	some.Rules = append(some.Rules, e)
	protos := []string{e.Match.Proto}
	if e.Match.Proto == "" {
		protos = []string{"tcp", "udp"}
	}
	for _, port := range firstPorts(*e.Match, some.Rules) {
		for _, proto := range protos {
			rule := api.FirewallRule{Port: port, Proto: proto, From: e.Match.From}
			for _, span := range reach.Compare(some, some, rule) {
				if !span.Within(rule) || !isPlaced(e, span.IPv6) || span.IPv6 && !state.IPv6 || rule.From != nil && rule.From.Addr().Is6() != span.IPv6 {
					continue
				}
				is.in, is.out, is.both = is.in || span.GetsIn(), is.out || span.StaysOut(), is.both || !span.GetsIn() && !span.StaysOut()
				if len(span.Against) > 0 && is.against < 0 {
					is.against = places[span.Against[0]]
				}
			}
		}
	}
	return is
}

// isAboutPort reports whether a rule is about a port at all.
func isAboutPort(match api.FirewallMatch, port ident.Port, proto string) bool {
	return overlap(match, api.FirewallMatch{Ports: []api.PortRange{{First: portNumber(port), Last: portNumber(port)}}, Proto: proto})
}

func portNumber(port ident.Port) int {
	number, _ := strconv.Atoi(port.String()) // it is one
	return number
}

// firstPorts returns the first port of each range that all rules treat alike, of those that one is about.
func firstPorts(about api.FirewallMatch, rules []api.FirewallEntry) (ports []ident.Port) {
	ranges := about.Ports
	if len(ranges) == 0 {
		ranges = []api.PortRange{{First: 1, Last: 65535}}
	}
	var starts []int
	for _, one := range ranges {
		starts = append(starts, one.First)
		for _, e := range rules {
			for _, other := range cmp.Or(e.Match, e.Unclear).Ports {
				for _, start := range []int{other.First, other.Last + 1} {
					if one.First < start && start <= one.Last {
						starts = append(starts, start)
					}
				}
			}
		}
	}
	slices.Sort(starts)
	for _, start := range slices.Compact(starts) {
		if port, err := ident.ParsePort(strconv.Itoa(start)); err == nil {
			ports = append(ports, port)
		}
	}
	return ports
}

// isPlaced reports whether a rule is, or may be, among those for a kind of address.
func isPlaced(e api.FirewallEntry, ipv6 bool) bool {
	return e.In(ipv6) > 0 || e.IPv4 == 0 && e.IPv6 == 0
}

// comesBefore reports whether a rule counts before another one, or may do so, for something that both are about.
func comesBefore(other, e api.FirewallEntry, ipv6 bool) bool {
	what := cmp.Or(other.Match, other.Unclear)
	late := other.In(ipv6) > 0 && e.In(ipv6) > 0 && other.In(ipv6) >= e.In(ipv6)
	return what != nil && isPlaced(other, ipv6) && !late && overlap(*what, *cmp.Or(e.Match, e.Unclear))
}

// overlap reports whether there can be connections that both are about.
func overlap(a, b api.FirewallMatch) bool {
	ports := len(a.Ports) == 0 || len(b.Ports) == 0 || slices.ContainsFunc(a.Ports, func(one api.PortRange) bool {
		return slices.ContainsFunc(b.Ports, func(other api.PortRange) bool { return one.First <= other.Last && other.First <= one.Last })
	})
	return ports && (a.Proto == "" || b.Proto == "" || a.Proto == b.Proto) && (a.From == nil || b.From == nil || a.From.Overlaps(*b.From))
}

// extraRule is one that nobody has asked the present panel for.
type extraRule struct{ Port, Proto, Source string }

func extraRow(state api.FirewallStatus, e api.FirewallEntry) portRow {
	if e.Rule == nil || !e.Opens() { // somebody has changed it, so the panel cannot delete it
		row := portRow{Name: entryName(e), Code: true}
		if !e.Opens() {
			row.Says = []texts.Text{texts.Of("firewall.extra_closes")}
			return row
		}
		row.State, row.Says, _ = stateOf(state, e)
		if e.Match != nil && !row.State.toAll() {
			row.Facts = append(row.Facts, whoseRule(state, e))
		}
		row.Says = append(row.Says, texts.Of("firewall.extra_changed", "command", deleteCommand(e)))
		return row
	}
	row := portRow{Name: texts.Verbatim(portName(*e.Rule)), Title: portTo(*e.Rule), Delete: &extraRule{Port: e.Rule.Port.String(), Proto: e.Rule.Proto}}
	var says []texts.Text
	row.State, says, _ = stateOf(state, e)
	row.Facts, row.Says = factsOf(state, true, *e.Rule, row.State.toAll())
	row.Says = append(row.Says, says...)
	if e.Rule.From != nil {
		row.Delete.Source = e.Rule.From.String()
	}
	return row
}

// containerPorts are those that Docker has opened to everybody. It forwards them before the rules of ufw count.
func containerPorts(state api.FirewallStatus) (ports []string) {
	for _, service := range state.Services {
		if service.Program == "docker-proxy" && !service.Local {
			ports = append(ports, service.Port+"/"+service.Proto)
		}
	}
	return ports
}

// firewallView is the data of the page.
type firewallView struct {
	Unknown texts.Text // why nothing is known about the server
	State   api.FirewallStatus
	Now     statusLabel
	Calm    bool // nothing speaks against "It lets in only what is below"
	Doubts  []texts.Text
	// Containers is one of the doubts. It is said beside a louder warning as well, because it stays when that is gone.
	Containers texts.Text
	Ports      []portRow // of the list of the panel
	Extra      []portRow // rules of the panel that the server has and the list has not
	Fixed      []portRow
	Opening    []portRow    // by rules that the panel has not made
	Rest       []texts.Text // the other ones of these
	Closing    []texts.Text // rules that the next change deletes, see store.FirewallRules
	Lacking    bool         // the server lacks a rule of the list, and applying them would help

	Version int64
	Form    firewallForm
	Notice  texts.Text
	Full    bool       // no more rules can be added
	Pending *store.Job // that applies the rules and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Wait    string     // to poll while Pending
}

// Unfolded reports whether the form is to be seen at once: it has come back.
func (v firewallView) Unfolded() bool { return v.Form.typed() || len(v.Form.Errors) > 0 }

// On reports whether the firewall refuses what no rule is about.
func (v firewallView) On() bool { return v.Unknown == nil && isFirewallOn(v.State) }

// Off reports whether a bar on top says that the firewall closes nothing, or that there is none.
func (v firewallView) Off() bool {
	return v.Unknown == nil && (!v.State.Installed || letsInAll(v.State))
}

func newFirewallView(state api.FirewallStatus, problem error, list store.FirewallRules) firewallView {
	view := firewallView{State: state, Version: list.Version(), Full: len(list.Rules) >= api.MaxFirewallRules}
	view.Pending, view.Failed = splitApply(list.Applied)
	known := problem == nil
	if !known {
		view.State, state = api.FirewallStatus{}, api.FirewallStatus{}
		view.Unknown = texts.Of("firewall.unknown", "problem", aboutAgent(problem))
	}
	// While the rules are being applied, a rule that is not there is only a matter of time. Whatever else is wrong is said.
	compare := known
	unusual := 0 // ports of the list
	for _, rule := range list.Rules {
		row := portRow{Name: texts.Verbatim(portName(rule.FirewallRule)), Note: rule.Note, Title: portTo(rule.FirewallRule), Rule: rule.ID}
		var says []texts.Text
		if compare {
			is := compareRule(state, rule.FirewallRule)
			row.State = is.State
			view.Lacking = view.Lacking || is.Lacking && view.Pending == nil
			waits := is.Missing && view.Pending != nil
			if waits {
				row.State = statusLabel{texts.Of("firewall.not_there_yet"), "status-blue"}
			}
			if !waits && !is.State.isUsual() || len(is.Says) > 0 {
				unusual++
			}
			says = is.Says
		}
		row.Facts, row.Says = factsOf(state, known, rule.FirewallRule, row.State.toAll())
		row.Says = append(row.Says, says...)
		view.Ports = append(view.Ports, row)
	}
	var strange int
	view.Fixed, strange = fixedRows(state)
	plan := planFirewall(state, problem, list, nil, nil)
	if view.Closing = ruleNames(plan.Removed, nil); !known || !state.Installed {
		view.Closing = ruleNames(plan.Going, nil)
	}
	left := 0
	for _, e := range state.Rules {
		inList := slices.ContainsFunc(list.Rules, func(rule store.FirewallRule) bool { return e.Is(rule.FirewallRule) })
		switch {
		case inList:
		case e.Left:
			row, closed := leftRow(state, e)
			if view.Fixed = append(view.Fixed, row); !closed {
				left++
			}
		case !e.Own || slices.ContainsFunc(plan.Removed, e.Is):
		default:
			view.Extra = append(view.Extra, extraRow(state, e))
		}
	}
	var others int
	view.Opening, view.Rest, others = otherRows(state)

	doubt := func(is bool, says texts.Text) {
		if is {
			view.Doubts = append(view.Doubts, says)
		}
	}
	if containers := containerPorts(state); len(containers) > 0 {
		view.Containers = texts.Of("firewall.doubt_containers", "ports", containers)
	}
	doubt(view.Pending != nil, texts.Of("firewall.doubt_waits"))
	doubt(view.Failed != nil || state.Unfinished, texts.Of("firewall.doubt_failed"))
	doubt(unusual > 0, texts.Of("firewall.doubt_ports", "n", unusual, "ports", "#own-title"))
	doubt(len(view.Extra) > 0, texts.Of("firewall.doubt_extra", "n", len(view.Extra), "extra", "#extra-title"))
	doubt(isFirewallOn(state) && len(state.Fixed) == 0, texts.Of("firewall.doubt_no_fixed"))
	doubt(strange > 0, texts.Of("firewall.doubt_fixed", "n", strange, "fixed", "#fixed-title"))
	doubt(left > 0, texts.Of("firewall.doubt_left", "fixed", "#fixed-title"))
	doubt(others > 0, texts.Of("firewall.doubt_others", "n", others, "others", "#others-title"))
	doubt(view.Containers != nil, view.Containers)
	switch {
	case !known:
		view.Now = statusLabel{texts.Of("firewall.not_known"), "status-orange"}
	case !state.Installed:
		view.Now = statusLabel{texts.Of("firewall.none"), "status-red"}
	case !state.Active:
		view.Now = statusLabel{texts.Of("firewall.off"), "status-red"}
	case letsInAll(state):
		view.Now = statusLabel{texts.Of("firewall.lets_in_all"), "status-red"}
	case !isFirewallOn(state):
		view.Now = portUncertain
		view.Doubts = slices.Insert(view.Doubts, 0, texts.Of("firewall.doubt_policy"))
	default:
		view.Now = statusLabel{texts.Of("firewall.on"), "status-green"}
		view.Calm = len(view.Doubts) == 0
	}
	return view
}
