package web

import (
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Firewall shows of the list of the panel and of what the server has. Whoever takes a port for closed that is open leaves a
// program to strangers, so whatever is not certain is said.

// portRow is a row of one of the lists of the page.
type portRow struct {
	Name  texts.Text
	Code  bool        // the name is a rule as ufw writes it
	State statusLabel // Label is nil if it is not known, or if there is nothing to say
	Facts []texts.Text
	Note  string       // of the owner
	Says  []texts.Text // what is not as usual, a line for each

	Title texts.Text // the rule for whom hears the button, if there is one
	Rule  int64      // to delete it from the list of the panel, or 0
}

var (
	portOpen      = statusLabel{texts.Of("firewall.open"), "status-green"}
	portOpenToAll = statusLabel{texts.Of("firewall.open_to_all"), "status-red"}
	portUncertain = statusLabel{texts.Of("firewall.not_certain"), "status-orange"}
	portMissing   = statusLabel{texts.Of("firewall.not_on_server"), "status-orange"}
	portWaits     = statusLabel{texts.Of("firewall.not_there_yet"), "status-blue"}
	portNotNeeded = statusLabel{texts.Of("firewall.not_needed"), "status-orange"}
)

// isUsual reports whether a port is open for whom it should be, and nothing speaks against that.
func (s statusLabel) isUsual() bool { return s.Class == portOpen.Class }

// isFirewallOn reports whether the firewall refuses what no rule is about.
func isFirewallOn(state api.FirewallStatus) bool {
	return state.Installed && state.Active && state.Refuses
}

// letsInAll reports whether everybody reaches every port that no rule closes, or every port at all.
func letsInAll(state api.FirewallStatus) bool {
	return state.Installed && !(state.Active && state.Refuses)
}

// stateOf says what becomes of a port that is to be open. there is true if the server has its rules.
func stateOf(state api.FirewallStatus, there, waits bool) statusLabel {
	_, closing := othersOf(state)
	switch {
	case letsInAll(state):
		return portOpenToAll
	case !there && waits:
		return portWaits
	case !there:
		return portMissing
	case len(closing) > 0: // nobody looks at whom these keep out: they go with the next change
		return portUncertain
	}
	return portOpen
}

func whoGetsIn(from ...string) texts.Text {
	if len(from) == 0 {
		return texts.Of("firewall.everybody")
	}
	return texts.Of("firewall.only", "from", asTheyAre(from))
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

// containerPorts are those that Docker has opened to everybody. It forwards them before the rules of ufw count.
func containerPorts(state api.FirewallStatus) (ports []string) {
	for _, service := range state.Services {
		if service.Program == "docker-proxy" && !service.Local {
			ports = append(ports, service.Port+"/"+service.Proto)
		}
	}
	return ports
}

// fixedRows are the ports of the server itself. Those for the same purpose that are open share a row.
func fixedRows(state api.FirewallStatus, waits bool) (rows []portRow, unusual int) {
	at, names := map[string]int{}, map[string][]string{} // the row of a purpose
	for _, port := range state.Fixed {
		name := port.Port + "/" + port.Proto
		row := portRow{Name: texts.Verbatim(name), State: stateOf(state, port.Open, waits), Facts: []texts.Text{purposeOf(port), whoGetsIn()}}
		if port.Purpose == api.SSHPurpose {
			row.Facts[1] = whoGetsIn(blockedNames(state.SSH)...)
		}
		if row.State.isUsual() {
			names[port.Purpose] = append(names[port.Purpose], name)
			if len(names[port.Purpose]) > 1 {
				rows[at[port.Purpose]].Name = texts.Of("firewall.ports", "names", names[port.Purpose])
				continue
			}
			at[port.Purpose] = len(rows)
		} else if isFirewallOn(state) && row.State != portWaits {
			unusual++
		}
		if !port.Open && isFirewallOn(state) && !waits {
			row.Says = []texts.Text{texts.Of("firewall.no_rule_opens")}
		}
		rows = append(rows, row)
	}
	return rows, unusual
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
	Fixed      []portRow
	Others     []portRow // rules that go with the next change
	Lacking    bool      // the server lacks a rule of the list, or has only done half of a change, and applying them would help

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
func (v firewallView) Off() bool { return v.Unknown == nil && !isFirewallOn(v.State) }

func newFirewallView(state api.FirewallStatus, problem error, list store.FirewallRules) firewallView {
	view := firewallView{State: state, Version: list.Version(), Full: len(list.Rules) >= api.MaxFirewallRules}
	view.Pending, view.Failed = splitApply(list.Applied)
	known, waits := problem == nil, view.Pending != nil
	if !known {
		view.State, state = api.FirewallStatus{}, api.FirewallStatus{}
		view.Unknown = texts.Of("firewall.unknown", "problem", aboutAgent(problem))
	}
	unusual := 0 // ports of the list
	for _, rule := range list.Rules {
		row := portRow{Name: texts.Verbatim(portName(rule.FirewallRule)), Note: rule.Note, Title: portTo(rule.FirewallRule), Rule: rule.ID, Facts: []texts.Text{whoGetsIn(), listensInShort(state, known, rule.FirewallRule)}}
		if rule.From != nil {
			row.Facts[0] = whoGetsIn(networkName(*rule.From))
		}
		there := slices.ContainsFunc(state.Rules, rule.Same)
		if fixed, isFixed := fixedPortOf(state, rule.FirewallRule); isFixed {
			row.State, row.Says = portNotNeeded, []texts.Text{texts.Of("firewall.used_by_server", "purpose", purposeInText(fixed))}
		} else if state.Installed {
			row.State = stateOf(state, there, waits)
			view.Lacking = view.Lacking || !there && !waits
		}
		if isFirewallOn(state) && !row.State.isUsual() && row.State != portWaits {
			unusual++
		}
		view.Ports = append(view.Ports, row)
	}
	halfDone := len(state.Differs) > 0 && !waits
	view.Lacking = view.Lacking || halfDone
	var strange int
	view.Fixed, strange = fixedRows(state, waits)
	for _, rule := range extraRules(state, list, nil) {
		view.Others = append(view.Others, portRow{Name: portTo(rule), Facts: []texts.Text{texts.Of("firewall.extra_what")}})
	}
	for _, other := range state.Others {
		row := portRow{Name: texts.Verbatim(other.Text), Code: true}
		if other.Closes {
			row.Facts = []texts.Text{texts.Of("firewall.keeps_out")}
		}
		view.Others = append(view.Others, row)
	}

	if isFirewallOn(state) && !view.Lacking && strange == 0 && len(view.Others) == 0 {
		view.Failed = nil // the agent has finished it since
	}

	doubt := func(is bool, says texts.Text) {
		if is {
			view.Doubts = append(view.Doubts, says)
		}
	}
	if containers := containerPorts(state); len(containers) > 0 {
		view.Containers = texts.Of("firewall.doubt_containers", "ports", containers)
	}
	doubt(waits, texts.Of("firewall.doubt_waits"))
	doubt(view.Failed != nil, texts.Of("firewall.doubt_failed"))
	doubt(halfDone, texts.Of("firewall.doubt_differs", "rules", asTheyAre(state.Differs)))
	doubt(unusual > 0, texts.Of("firewall.doubt_ports", "n", unusual, "ports", "#own-title"))
	doubt(strange > 0, texts.Of("firewall.doubt_fixed", "n", strange, "fixed", "#fixed-title"))
	doubt(len(view.Others) > 0, texts.Of("firewall.doubt_others", "n", len(view.Others), "others", "#others-title"))
	doubt(view.Containers != nil, view.Containers)
	switch {
	case !known:
		view.Now = statusLabel{texts.Of("firewall.not_known"), "status-orange"}
	case !state.Installed:
		view.Now = statusLabel{texts.Of("firewall.none"), "status-red"}
	case !state.Active:
		view.Now = statusLabel{texts.Of("firewall.off"), "status-red"}
	case !state.Refuses:
		view.Now = statusLabel{texts.Of("firewall.lets_in_all"), "status-red"}
	default:
		view.Now = statusLabel{texts.Of("firewall.on"), "status-green"}
		view.Calm = len(view.Doubts) == 0
	}
	return view
}
