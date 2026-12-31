package web

import (
	"net/netip"
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The firewall belongs to the panel, so who gets in after a change is what the list says. A question says what it is about, and names
// whatever goes besides: rules of somebody else, and those of the panel that the list does not have any more.

// newOnes returns those of a list that another one does not let in. Both are for some, and in their shortest form.
func newOnes(before, after []netip.Prefix) []netip.Prefix {
	return slices.DeleteFunc(slices.Clone(after), func(network netip.Prefix) bool { return ident.Covers(before, network) })
}

// whoIsNew says who gets in after a change who does not now, and who does not any more, if both are for some.
func whoIsNew(before, after []netip.Prefix) (says []texts.Text) {
	if len(before) == 0 || len(after) == 0 {
		return nil
	}
	if comes := newOnes(before, after); len(comes) > 0 {
		says = append(says, texts.Of("firewall.ask_new", "from", networkTexts(comes)))
	}
	if goes := newOnes(after, before); len(goes) > 0 {
		says = append(says, texts.Of("firewall.ask_no_longer", "from", networkTexts(goes)))
	}
	return says
}

// opens reports whether somebody gets in afterwards who does not before. An empty list is everybody.
func opens(before, after []netip.Prefix) bool {
	return len(before) > 0 && (len(after) == 0 || len(newOnes(before, after)) > 0)
}

// othersOf returns the rules of somebody else as the job has to name them, and those that keep somebody out.
func othersOf(state api.FirewallStatus) (all, closing []string) {
	for _, other := range state.Others {
		if all = append(all, other.Text); other.Closes {
			closing = append(closing, other.Text)
		}
	}
	return all, closing
}

// extraRules returns the rules of the panel that the server has, and that neither the list has nor a change of it. While a job waits, it
// deletes them.
func extraRules(state api.FirewallStatus, list store.FirewallPorts, after []api.FirewallRule) (extra []api.FirewallRule) {
	if pending, _ := splitApply(list.Applied); pending != nil {
		return nil
	}
	wanted := slices.Concat(list.Rules(), after)
	for _, rule := range state.Rules {
		if !slices.ContainsFunc(wanted, rule.Same) {
			extra = append(extra, rule)
		}
	}
	return extra
}

func ruleNames(rules []api.FirewallRule) (names []texts.Text) {
	for _, rule := range rules {
		names = append(names, portTo(rule))
	}
	return names
}

// question is about a change: what says says, and whatever else becomes of the server. after are rules that the change brings, and loses
// is true if somebody does not get in any more.
func (req firewallRequest) question(after []api.FirewallRule, loses bool, says ...texts.Text) texts.Text {
	state := req.state
	var extra []api.FirewallRule
	var others, closing []string
	add := func(is bool, line texts.Text) {
		if is {
			says = append(says, line)
		}
	}
	if req.problem != nil {
		add(true, texts.Of("firewall.ask_not_known", "problem", aboutAgent(req.problem)))
	} else {
		extra = extraRules(state, req.list, after)
		others, closing = othersOf(state)
		add(!state.Installed, texts.Of("firewall.ask_apply_none"))
		add(state.Installed && !state.Active, texts.Of("firewall.ask_apply_off"))
		add(state.Active && !state.Refuses, texts.Of("firewall.ask_closes_rest"))
		add(len(extra) > 0, texts.Of("firewall.ask_also_closes", "ports", ruleNames(extra)))
		if pending, _ := splitApply(req.list.Applied); pending == nil { // or it opens them anyway
			again := req.opensAgain()
			add(len(again) > 0, texts.Of("firewall.ask_opens_again", "ports", ruleNames(again)))
		}
		add(len(others) > 0, texts.Of("firewall.ask_others_go", "rules", asTheyAre(others)))
		add(len(closing) > 0, texts.Of("firewall.ask_others_close", "rules", asTheyAre(closing)))
	}
	add(loses || len(extra)+len(others) > 0, texts.Of("firewall.ask_lockout"))
	return texts.Lines(says...)
}

// withoutIPv6 is a sentence for a port that is open to everybody, or nil.
func (req firewallRequest) withoutIPv6(says ...texts.Text) texts.Text {
	if !req.ipv6() {
		says = append(says, texts.Of("firewall.ask_without_ipv6"))
	}
	return texts.Sentences(says...)
}

func (req firewallRequest) openingQuestion(port store.FirewallPort) texts.Text {
	says := texts.Of("firewall.ask_open_to", "port", port.Name(), "from", networkTexts(port.From))
	if len(port.From) == 0 {
		says = req.withoutIPv6(texts.Of("firewall.ask_open_to_all", "port", port.Name()))
	}
	return req.question(port.Rules(), false, texts.Sentences(says, serviceOn(req.state, req.problem == nil, port)))
}

func (req firewallRequest) changeQuestion(before, port store.FirewallPort) texts.Text {
	says := []texts.Text{texts.Of("firewall.ask_change_only", "port", port.Name(), "from", networkTexts(port.From))}
	if len(port.From) == 0 {
		says[0] = req.withoutIPv6(texts.Of("firewall.ask_change_all", "port", port.Name()))
	}
	return req.question(port.Rules(), opens(port.From, before.From), append(says, whoIsNew(before.From, port.From)...)...)
}

func (req firewallRequest) closingQuestion(port store.FirewallPort) texts.Text {
	says := texts.Of("firewall.ask_close_to_all", "port", port.Name())
	fixed, isFixed := fixedPortOf(req.state, port)
	if isFixed {
		says = texts.Of("firewall.stays_fixed", "purpose", purposeInText(fixed))
	} else if len(port.From) > 0 {
		says = texts.Of("firewall.ask_close_to", "port", port.Name(), "from", networkTexts(port.From))
	}
	return req.question(nil, !isFixed, texts.Sentences(says, serviceOn(req.state, req.problem == nil, port)))
}

// sshQuestion warns of what locks somebody out: the panel only knows the address of the browser, and sites are used from elsewhere.
func (req firewallRequest) sshQuestion(from []netip.Prefix, address netip.Addr, sites []ident.Domain) texts.Text {
	address = address.Unmap()
	ports := sshPorts(req.state)
	if len(from) == 0 {
		return req.question(nil, false, req.withoutIPv6(texts.Of("firewall.ask_ssh_all", "ports", ports)))
	}
	says := append([]texts.Text{texts.Of("firewall.ask_ssh_only", "ports", ports, "from", networkTexts(from))}, whoIsNew(req.state.SSH, from)...)
	add := func(is bool, line texts.Text) {
		if is {
			says = append(says, line)
		}
	}
	seen := usualNetwork(address) != ""
	add(!seen, texts.Of("firewall.ask_ssh_unseen"))
	add(seen && !ident.Covers(from, netip.PrefixFrom(address, address.BitLen())), texts.Of("firewall.ask_ssh_you", "address", address))
	add(!slices.ContainsFunc(from, func(network netip.Prefix) bool { return network.Addr().Is4() }), texts.Of("firewall.ask_ssh_no_ipv4"))
	add(len(sites) > 0 && opens(from, req.state.SSH), texts.Of("firewall.ask_ssh_keys", "sites", sites))
	stays := texts.Of("firewall.ask_ssh_stays")
	if len(extraRules(req.state, req.list, nil))+len(req.state.Others) > 0 {
		stays = nil // the question says it of everybody
	}
	add(true, texts.Sentences(stays, texts.Of("firewall.ask_ssh_address")))
	return req.question(nil, false, says...)
}

// sshPorts returns those of the SSH server, such as "22".
func sshPorts(state api.FirewallStatus) (ports []string) {
	for _, port := range state.Fixed {
		if port.Purpose == api.SSHPurpose {
			ports = append(ports, port.Port)
		}
	}
	return ports
}
