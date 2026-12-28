package web

import (
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Firewall shows of the rules of the panel and of what the server has. Whoever takes a port for closed that
// is open leaves a program to strangers, so whatever is not certain is said.

var (
	portOpen      = statusLabel{texts.Of("firewall.open"), "status-green"}
	portOpenToAll = statusLabel{texts.Of("firewall.open_to_all"), "status-red"}
	portClosed    = statusLabel{texts.Of("firewall.closed"), "status-orange"}
	portUncertain = statusLabel{texts.Of("firewall.not_certain"), "status-orange"}
)

// isFirewallOn reports whether the firewall refuses what no rule is about. Without that the rules close nothing.
func isFirewallOn(state api.FirewallStatus) bool {
	return state.Installed && state.Active && (state.Incoming == "deny" || state.Incoming == "reject")
}

// letsInAll reports whether everybody reaches every port that no rule closes, or every port at all.
func letsInAll(state api.FirewallStatus) bool {
	return state.Installed && (!state.Active || state.Incoming == "allow")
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
	is.Lacking = is.Lacking && !withoutIPv6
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
