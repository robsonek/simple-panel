package web

import (
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The firewall belongs to the panel, so who gets in after a change is what the list says. A question says what it is about, and names
// whatever goes besides: rules of somebody else, and those of the panel that the list does not have any more.

// contains reports whether one rule lets in all of those whom the other one is for.
func contains(wide, rule api.FirewallRule) bool {
	return portName(wide) == portName(rule) && (wide.From == nil || rule.From != nil && wide.From.Bits() <= rule.From.Bits() && wide.From.Contains(rule.From.Addr()))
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

// extraRules returns the rules of the panel that the server has and the list has not, but for the one that a question is about. While a
// job waits, it deletes them.
func extraRules(state api.FirewallStatus, list store.FirewallRules, about *api.FirewallRule) (extra []api.FirewallRule) {
	if pending, _ := splitApply(list.Applied); pending != nil {
		return nil
	}
	for _, rule := range state.Rules {
		if !slices.ContainsFunc(list.Rules, func(known store.FirewallRule) bool { return known.Same(rule) }) && (about == nil || !about.Same(rule)) {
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

// firewallQuestion is a question about a change of the list. says is about the rule that is opened or closed, if there is one.
func firewallQuestion(state api.FirewallStatus, problem error, list store.FirewallRules, says texts.Text, about *api.FirewallRule, closes bool) texts.Text {
	lines := []texts.Text{says}
	add := func(is bool, line func() texts.Text) {
		if is {
			lines = append(lines, line())
		}
	}
	if problem != nil {
		add(true, func() texts.Text { return texts.Of("firewall.ask_not_known", "problem", aboutAgent(problem)) })
		add(closes, func() texts.Text { return texts.Of("firewall.ask_lockout") })
		return texts.Lines(lines...)
	}
	extra := extraRules(state, list, about)
	others, closing := othersOf(state)
	add(!state.Installed, func() texts.Text { return texts.Of("firewall.ask_apply_none") })
	add(state.Installed && !state.Active, func() texts.Text { return texts.Of("firewall.ask_apply_off") })
	add(state.Active && !state.Refuses, func() texts.Text { return texts.Of("firewall.ask_closes_rest") })
	add(len(extra) > 0, func() texts.Text { return texts.Of("firewall.ask_also_closes", "ports", ruleNames(extra)) })
	add(len(others) > 0, func() texts.Text { return texts.Of("firewall.ask_others_go", "rules", asTheyAre(others)) })
	add(len(closing) > 0, func() texts.Text { return texts.Of("firewall.ask_others_close", "rules", asTheyAre(closing)) })
	add(closes || len(extra)+len(others) > 0, func() texts.Text { return texts.Of("firewall.ask_lockout") })
	return texts.Lines(lines...)
}

func openingQuestion(state api.FirewallStatus, problem error, list store.FirewallRules, rule api.FirewallRule) texts.Text {
	says := []texts.Text{texts.Of("firewall.ask_open_to_all", "port", portName(rule))}
	if rule.From != nil {
		says = []texts.Text{texts.Of("firewall.ask_open_to_some", "port", portName(rule), "from", networkName(*rule.From))}
	} else if problem == nil && state.Installed && !state.IPv6 {
		says = append(says, texts.Of("firewall.ask_without_ipv6"))
	}
	return firewallQuestion(state, problem, list, texts.Sentences(append(says, serviceOn(state, problem == nil, rule))...), &rule, false)
}

func closingQuestion(state api.FirewallStatus, problem error, list store.FirewallRules, rule api.FirewallRule) texts.Text {
	var still []api.FirewallRule // of the list, which let in some of them
	for _, known := range list.Rules {
		if !known.Same(rule) && (contains(known.FirewallRule, rule) || contains(rule, known.FirewallRule)) {
			still = append(still, known.FirewallRule)
		}
	}
	says := texts.Of("firewall.ask_close_to_all", "port", portName(rule))
	fixed, isFixed := fixedPortOf(state, rule)
	switch {
	case isFixed:
		says = texts.Of("firewall.stays_fixed", "purpose", purposeInText(fixed))
	case len(still) > 0 && rule.From == nil:
		says = texts.Of("firewall.ask_close_to_all_but", "port", portName(rule), "rules", ruleNames(still))
	case len(still) > 0:
		says = texts.Of("firewall.ask_close_to_but", "port", portName(rule), "from", networkName(*rule.From), "rules", ruleNames(still))
	case rule.From != nil:
		says = texts.Of("firewall.ask_close_to", "port", portName(rule), "from", networkName(*rule.From))
	}
	return firewallQuestion(state, problem, list, texts.Sentences(says, serviceOn(state, problem == nil, rule)), &rule, !isFixed)
}

func applyQuestion(state api.FirewallStatus, problem error, list store.FirewallRules) texts.Text {
	return firewallQuestion(state, problem, list, texts.Of("firewall.ask_apply"), nil, false)
}
