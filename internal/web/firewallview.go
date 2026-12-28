package web

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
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
	portOpen      = statusLabel{texts.Of("firewall.open"), "status-green"}
	portOpenToo   = statusLabel{texts.Of("firewall.open"), "status-orange"} // and it need not be
	portOpenToAll = statusLabel{texts.Of("firewall.open_to_all"), "status-red"}
	portClosed    = statusLabel{texts.Of("firewall.closed"), "status-orange"}
	portUncertain = statusLabel{texts.Of("firewall.not_certain"), "status-orange"}
)

// isUsual reports whether a port is open for whom it should be, and nothing speaks against that.
func (s statusLabel) isUsual() bool { return s.Class == portOpen.Class }

// toAll reports whether everybody gets in, whatever the rules say.
func (s statusLabel) toAll() bool { return s.Class == portOpenToAll.Class }

// isFirewallOn reports whether the firewall refuses what no rule is about. Without that the rules close nothing.
func isFirewallOn(state api.FirewallStatus) bool {
	return state.Installed && state.Active && (state.Incoming == "deny" || state.Incoming == "reject")
}

// letsInAll reports whether everybody reaches every port that no rule closes, or every port at all.
func letsInAll(state api.FirewallStatus) bool {
	return state.Installed && (!state.Active || state.Incoming == "allow")
}

// whoGetsIn says for whom a rule is.
func whoGetsIn(rule api.FirewallRule) texts.Text {
	if rule.From == nil {
		return texts.Of("firewall.everybody")
	}
	return texts.Of("firewall.only", "from", networkName(*rule.From))
}

// factsOf says for whom a rule is and what listens there. If everybody gets in whatever the rule says, that is a line of its own,
// so that nobody takes the rule for what counts.
func factsOf(state api.FirewallStatus, known bool, rule api.FirewallRule, toAll bool) (facts, says []texts.Text) {
	listens := listensInShort(state, known, rule)
	switch {
	case !toAll:
		return []texts.Text{whoGetsIn(rule), listens}, nil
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
	if !state.Installed { // the page says it on top
		return ownPort{}
	}
	if fixed, ok := fixedPortOf(state, rule); ok {
		is := ownPort{State: statusLabel{texts.Of("firewall.not_needed"), "status-orange"}, Says: []texts.Text{texts.Of("firewall.used_by_server", "purpose", purposeOf(fixed))}}
		if !state.Active {
			is.State = portOpenToAll
		}
		return is
	}
	// The agent refuses such a rule, so no change brings it to the server.
	withoutIPv6 := rule.From != nil && rule.From.Addr().Is6() && !state.IPv6
	if withoutIPv6 && !letsInAll(state) {
		return ownPort{State: portClosed, Says: []texts.Text{texts.Of("firewall.closed_without_ipv6")}}
	}
	own := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Own && !e.Left && e.Is(rule) })
	left := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Left && e.Is(rule) })
	foreign := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return !e.Own && !e.Left && e.Is(rule) })
	by, certain := api.ClosedBy(state.Rules, rule)
	blocked := by >= 0 && by != own
	var is ownPort
	closed := false // certainly, by a rule
	switch {
	case blocked && certain:
		is.State, closed = portClosed, true
		is.Says = append(is.Says, texts.Of("firewall.closed_by", "rule", state.Rules[by].Text))
	case own < 0 && left >= 0:
		is.State, is.Lacking = statusLabel{texts.Of("firewall.open_for_now"), "status-orange"}, true
		is.Says = append(is.Says, texts.Of("firewall.only_left"))
	case own < 0 && foreign < 0:
		is.State, is.Lacking = statusLabel{texts.Of("firewall.not_on_server"), "status-orange"}, true
	case own >= 0 && !state.Rules[own].Opens(): // somebody has changed it
		is.State, is.Lacking, closed = portClosed, true, true
	case onlyFor(state, rule) != "": // somebody has deleted the other half
		is.State, is.Lacking = statusLabel{texts.Of("firewall.only_for", "kind", onlyFor(state, rule)), "status-orange"}, true
	case blocked, !isFirewallOn(state) && !closedToOthers(state, rule): // nobody knows about the others
		is.State = portUncertain
	default:
		is.State = portOpen
	}
	if blocked && !certain { // whatever else is wrong
		is.Says = append(is.Says, texts.Of("firewall.maybe_closed_by", "rule", state.Rules[by].Text))
	}
	if foreign >= 0 && !closed {
		is.Says = append(is.Says, texts.Of("firewall.opened_by_other", "rule", entryName(state.Rules[foreign])))
	}
	is.Lacking, is.Missing = is.Lacking && !withoutIPv6, own < 0 && left < 0 && foreign < 0 && !closed && state.Active && !letsInAll(state)
	if !state.Active || letsInAll(state) && !closed && !blocked && (is.Lacking || !closedToOthers(state, rule)) {
		if is.State, is.Says = portOpenToAll, nil; is.Lacking {
			is.Says = []texts.Text{texts.Of("firewall.lacking")}
		}
	}
	return is
}

// closedToOthers reports whether a rule keeps out everybody whom this one does not let in, or whether it lets in everybody.
func closedToOthers(state api.FirewallStatus, rule api.FirewallRule) bool {
	if rule.From == nil {
		return true
	}
	rule.From = nil
	_, certain := api.ClosedBy(state.Rules, rule)
	return certain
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
	case "The panel":
		return texts.Of("firewall.the_panel")
	}
	return texts.Verbatim(port.Purpose) // SSH
}

// fixedRows are the ports of the server itself. Those for the same purpose that everybody reaches share a row.
func fixedRows(state api.FirewallStatus) (rows []portRow, unusual int) {
	shared, names := map[string]int{}, map[string][]string{}
	for _, port := range state.Fixed {
		row, name := fixedRow(state, port), port.Port+"/"+port.Proto
		if !row.State.isUsual() {
			if state.Installed && !letsInAll(state) {
				unusual++
			}
			rows = append(rows, row)
			continue
		}
		at, ok := shared[port.Purpose]
		if !ok {
			at = len(rows)
			shared[port.Purpose], rows = at, append(rows, row)
		}
		names[port.Purpose] = append(names[port.Purpose], name)
		rows[at].Name = texts.Of("firewall.ports", "names", names[port.Purpose])
	}
	return rows, unusual
}

func fixedRow(state api.FirewallStatus, port api.FixedPort) portRow {
	row := portRow{Name: texts.Verbatim(port.Port + "/" + port.Proto), Facts: []texts.Text{purposeOf(port)}}
	uncertain := func(label texts.Text) { row.State = statusLabel{label, "status-orange"} }
	switch {
	case !state.Active, letsInAll(state) && !port.Open && port.Closed == "" && port.Limited == "":
		row.State = portOpenToAll
	case letsInAll(state) && !port.Open && port.Closed == "":
		row.State = portUncertain // the agent only looks at the rules
	case port.Open && port.Unclear != "":
		row.State = portUncertain
		row.Says = append(row.Says, texts.Of("firewall.maybe_closed_by", "rule", port.Unclear))
	case port.Open:
		row.State, row.Facts = portOpen, append(row.Facts, texts.Of("firewall.everybody"))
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

// reach says whether a rule that nobody has asked this panel for lets in whom it is for, and why not. closed is only true if
// another one certainly keeps them out.
func reach(state api.FirewallStatus, e api.FirewallEntry) (is statusLabel, says []texts.Text, closed bool) {
	if !state.Active {
		return portOpenToAll, nil, false
	}
	if e.Match == nil {
		return portUncertain, []texts.Text{texts.Of("firewall.cannot_tell")}, false
	}
	if e.Rule == nil { // for several ports, which other rules can close one by one
		if letsInAll(state) && e.Match.From != nil {
			return portUncertain, nil, false
		}
		return portOpenToo, nil, false
	}
	switch by, certain := api.ClosedBy(state.Rules, *e.Rule); {
	case by >= 0 && certain:
		return portClosed, []texts.Text{texts.Of("firewall.closed_by", "rule", state.Rules[by].Text)}, true
	case by >= 0:
		return portUncertain, []texts.Text{texts.Of("firewall.maybe_closed_by", "rule", state.Rules[by].Text)}, false
	case letsInAll(state) && (e.Only != "" || !closedToOthers(state, *e.Rule)):
		return portOpenToAll, nil, false
	case e.Only != "":
		return statusLabel{texts.Of("firewall.only_for", "kind", e.Only), "status-orange"}, nil, false
	}
	return portOpenToo, nil, false
}

// leftRow is a port that SSH has used before and that is still open.
func leftRow(state api.FirewallStatus, e api.FirewallEntry) portRow {
	row := portRow{Name: texts.Verbatim(portName(*e.Rule)), Facts: []texts.Text{texts.Of("firewall.left"), whoGetsIn(*e.Rule)}}
	if row.State, row.Says, _ = reach(state, e); row.State.toAll() {
		row.Facts = row.Facts[:1] // whomever the rule is for
	}
	row.Says = append(row.Says, texts.Of("firewall.left_close", "command", "ufw delete "+strings.TrimPrefix(e.Text, "ufw ")))
	return row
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
		row.State, row.Says, closed = reach(state, e)
		if !row.State.toAll() && (e.Match != nil || about.From != nil) {
			row.Facts = append(row.Facts, whoGetsIn(api.FirewallRule{From: about.From}))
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

// extraRule is one that nobody has asked the present panel for.
type extraRule struct{ Port, Proto, Source string }

func extraRow(state api.FirewallStatus, e api.FirewallEntry) portRow {
	if e.Rule == nil || !e.Opens() {
		return portRow{Name: entryName(e), Code: true, Says: []texts.Text{texts.Of("firewall.extra_changed")}}
	}
	row := portRow{Name: texts.Verbatim(portName(*e.Rule)), Title: portTo(*e.Rule), Delete: &extraRule{Port: e.Rule.Port.String(), Proto: e.Rule.Proto}}
	var says []texts.Text
	row.State, says, _ = reach(state, e)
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

// comesAlong returns what the next change of the rules brings to the server besides what it is about: rules of the list that
// the server lacks, and those that an earlier change was to delete. except is the rule that it is about, or nil. If known is
// false, nobody knows what the server has.
func comesAlong(state api.FirewallStatus, known bool, list store.FirewallRules, except *api.FirewallRule) (opens, closes []texts.Text) {
	if !known || !state.Installed {
		for _, rule := range list.Closing {
			if except == nil || !rule.Same(*except) {
				closes = append(closes, portTo(rule))
			}
		}
		return nil, closes
	}
	for _, rule := range list.Rules {
		if (except == nil || !rule.Same(*except)) && compareRule(state, rule.FirewallRule).Lacking {
			opens = append(opens, portTo(rule.FirewallRule))
		}
	}
	for _, rule := range list.Closing {
		if (except == nil || !rule.Same(*except)) && slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Own && e.Opens() && e.Is(rule) }) {
			closes = append(closes, portTo(rule))
		}
	}
	return opens, closes
}

// firewallView is the data of the page.
type firewallView struct {
	Unknown texts.Text // why nothing is known about the server
	State   api.FirewallStatus
	Now     statusLabel
	Calm    bool // nothing speaks against "It lets in only what is below"
	Doubts  []texts.Text
	Ports   []portRow // of the list of the panel
	Extra   []portRow // rules of the panel that the server has and the list has not
	Fixed   []portRow
	Opening []portRow    // by rules that the panel has not made
	Rest    []texts.Text // the other ones of these
	Closing []texts.Text // rules that the next change deletes, see store.FirewallRules
	Lacking bool         // the server lacks a rule of the list, and applying them would help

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

// removedBy returns the rules that a job deletes which has not ended, or nil.
func removedBy(job *store.Job) []api.FirewallRule {
	var change api.FirewallApply
	if job == nil || json.Unmarshal(job.Payload, &change) != nil {
		return nil // then they are shown as long as they are there
	}
	return change.Remove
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
	compare := known && state.Installed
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
	_, view.Closing = comesAlong(state, known, list, nil)
	goes := append(slices.Clone(list.Closing), removedBy(view.Pending)...)
	left := 0
	for _, e := range state.Rules {
		inList := slices.ContainsFunc(list.Rules, func(rule store.FirewallRule) bool { return e.Is(rule.FirewallRule) })
		switch {
		case inList:
		case e.Left:
			left++
			view.Fixed = append(view.Fixed, leftRow(state, e))
		case !e.Own || e.Opens() && slices.ContainsFunc(goes, e.Is):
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
	containers := containerPorts(state)
	doubt(view.Pending != nil, texts.Of("firewall.doubt_waits"))
	doubt(view.Failed != nil, texts.Of("firewall.doubt_failed"))
	doubt(unusual > 0, texts.Of("firewall.doubt_ports", "n", unusual, "ports", "#own-title"))
	doubt(len(view.Extra) > 0, texts.Of("firewall.doubt_extra", "n", len(view.Extra), "extra", "#extra-title"))
	doubt(isFirewallOn(state) && len(state.Fixed) == 0, texts.Of("firewall.doubt_no_fixed"))
	doubt(strange > 0, texts.Of("firewall.doubt_fixed", "n", strange, "fixed", "#fixed-title"))
	doubt(left > 0, texts.Of("firewall.doubt_left", "fixed", "#fixed-title"))
	doubt(others > 0, texts.Of("firewall.doubt_others", "n", others, "others", "#others-title"))
	doubt(len(containers) > 0, texts.Of("firewall.doubt_containers", "ports", containers))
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
