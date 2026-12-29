package web

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The questions before a change of the firewall say who gets in afterwards and does not now, and the other way round. Package
// reach works that out from all rules, with whatever the same job brings along from earlier changes.

// firewallPlan is a change that somebody is asked about.
type firewallPlan struct {
	Before, After api.FirewallStatus
	reach.Change
	Problem error                   // why nobody knows what the server has, or nil
	List    store.FirewallRules     // before the change
	Going   []api.FirewallRule      // rules that the job is to delete, whether the server has them or not
	Wanted  []api.FirewallRule      // the list after the change
	Adds    *api.FirewallRule       // the rule that is being opened, or nil
	About   *api.FirewallRule       // what the question is about, or nil
	spans   map[string][]reach.Span // by the port
}

// removedBy returns the rules that a job deletes which has not ended, or nil.
func removedBy(job *store.Job) []api.FirewallRule {
	var change api.FirewallApply
	if job == nil || json.Unmarshal(job.Payload, &change) != nil {
		return nil // the store refuses such a job
	}
	return change.Remove
}

// goingAnyway returns the rules that the next change deletes, whatever it is about: see store.FirewallRules.
func goingAnyway(list store.FirewallRules) []api.FirewallRule {
	pending, _ := splitApply(list.Applied)
	return slices.DeleteFunc(append(slices.Clone(list.Closing), removedBy(pending)...), func(rule api.FirewallRule) bool {
		return slices.ContainsFunc(list.Rules, func(known store.FirewallRule) bool { return known.Same(rule) })
	})
}

// planFirewall works out what a job does that adds one rule to the list or deletes one, or does neither.
func planFirewall(state api.FirewallStatus, problem error, list store.FirewallRules, adds, deletes *api.FirewallRule) firewallPlan {
	plan := firewallPlan{Before: state, Problem: problem, List: list, Going: goingAnyway(list), Adds: adds, About: adds, spans: map[string][]reach.Span{}}
	for _, rule := range list.Rules {
		if deletes == nil || !rule.Same(*deletes) {
			plan.Wanted = append(plan.Wanted, rule.FirewallRule)
		}
	}
	if adds != nil {
		plan.Wanted = append(plan.Wanted, *adds)
		plan.Going = slices.DeleteFunc(plan.Going, adds.Same)
	}
	if deletes != nil {
		plan.About = deletes
		plan.Going = append(slices.DeleteFunc(plan.Going, deletes.Same), *deletes)
	}
	plan.After, plan.Change = reach.After(state, plan.Wanted, plan.Going)
	return plan
}

// spansOf returns who gets in at the port of a rule, before and after the change.
func (p firewallPlan) spansOf(rule api.FirewallRule) []reach.Span {
	name := portName(rule)
	if _, ok := p.spans[name]; !ok {
		p.spans[name] = nil
		// The rules that are cut at are those of the port as well as the one that is asked about.
		if p.About != nil && portName(*p.About) == name {
			rule = *p.About
		}
		p.spans[name] = reach.Compare(p.Before, p.After, rule)
	}
	return p.spans[name]
}

// opens reports whether the job adds a rule or a half of one that the server does not have as the list wants it, or whether nobody
// knows that. It counts although somebody else's rule lets the same ones in just now, or the firewall is off: the rule stays there
// when that is over. It also counts if a limit goes away, or if a rule that SSH has left would go on. A rule that is deleted counts
// if somebody may get in more freely without it.
func (p firewallPlan) opens() bool {
	if p.Problem != nil {
		return len(p.Wanted) > 0
	}
	return len(p.Added) > 0 || slices.ContainsFunc(p.Removed, p.isLooser)
}

func (p firewallPlan) isLooser(rule api.FirewallRule) bool {
	return reach.Looser(p.Before, p.After, rule)
}

// lifted returns the rules that the job deletes and that have limited somebody who may get in as often as he likes afterwards.
func (p firewallPlan) lifted() []api.FirewallRule {
	return slices.DeleteFunc(slices.Clone(p.Removed), func(rule api.FirewallRule) bool {
		limits := slices.ContainsFunc(ownRules(p.Before, rule), func(e api.FirewallEntry) bool { return e.Action == "limit" })
		return !limits || !p.isLooser(rule)
	})
}

// kept returns the rules of the list that the job must not add, and those that it must not delete if that lifts a limit, because the
// question says nothing about them.
func (p firewallPlan) kept() []api.FirewallRule {
	if p.Problem != nil {
		return slices.Clone(p.Going) // the question says that whatever is missing comes along
	}
	named := append(slices.Clone(p.Added), p.lifted()...)
	return slices.DeleteFunc(slices.Concat(p.Wanted, p.Going), func(rule api.FirewallRule) bool {
		// The rule that is being opened can still be there although a job that waits deletes it.
		return p.Adds != nil && rule.Same(*p.Adds) || slices.ContainsFunc(named, rule.Same)
	})
}

// takesAway reports whether somebody may get in now and not afterwards. It is only false if that is certain.
func (p firewallPlan) takesAway() bool {
	if p.Problem != nil {
		return len(p.Going) > 0
	}
	return slices.ContainsFunc(append(slices.Clone(p.Added), p.Removed...), func(rule api.FirewallRule) bool {
		return slices.ContainsFunc(p.spansOf(rule), reach.Span.Loses)
	})
}

// rulesOf names rules on the server that count for some spans, but for that of the panel which the question is about. perhaps has
// those of which it is not certain for whom they are.
func (p firewallPlan) rulesOf(spans []reach.Span, count func(reach.Span) []int) (certain, perhaps []texts.Text) {
	var found []int
	for _, span := range spans {
		for _, i := range count(span) {
			if e := p.After.Rules[i]; !slices.Contains(found, i) && !(e.Own && p.About != nil && e.Is(*p.About)) {
				found = append(found, i)
			}
		}
	}
	slices.Sort(found)
	for _, i := range found {
		if e := p.After.Rules[i]; e.Match != nil {
			certain = append(certain, ruleName(e))
		} else {
			perhaps = append(perhaps, ruleName(e))
		}
	}
	return certain, perhaps
}

func letsIn(span reach.Span) []int   { return span.By }
func keepsOut(span reach.Span) []int { return span.Against }

// sides divides those who come to the port of a rule into whom it is for and everybody else.
func (p firewallPlan) sides(rule api.FirewallRule) (inside, outside []reach.Span) {
	for _, span := range p.spansOf(rule) {
		if span.Within(rule) {
			inside = append(inside, span)
		} else {
			outside = append(outside, span)
		}
	}
	return inside, outside
}

// ruleName names a rule on the server within a sentence.
func ruleName(e api.FirewallEntry) texts.Text {
	if e.Own && e.Rule != nil && e.Only == "" {
		return portTo(*e.Rule)
	}
	return entryName(e)
}

func ruleNames(rules []api.FirewallRule, except *api.FirewallRule) (names []texts.Text) {
	for _, rule := range rules {
		if except == nil || !rule.Same(*except) {
			names = append(names, portTo(rule))
		}
	}
	return names
}

// rest are the lines of each question about what the job does besides what it is about, and about who loses his way in.
func (p firewallPlan) rest() (lines []string) {
	add := func(is bool, line func() texts.Text) {
		if is {
			lines = append(lines, inQuestion(line()))
		}
	}
	if p.Problem != nil {
		going := ruleNames(p.Going, p.About)
		add(true, func() texts.Text { return texts.Of("firewall.ask_may_come") })
		add(len(going) > 0, func() texts.Text { return texts.Of("firewall.ask_also_closes", "ports", going) })
		add(p.takesAway(), func() texts.Text { return texts.Of("firewall.ask_lockout") })
		return lines
	}
	opens, closes := ruleNames(p.Added, p.About), ruleNames(p.Removed, p.About)
	unlimited, lifted, refused := ruleNames(p.Unlimited, nil), ruleNames(p.lifted(), nil), ruleNames(p.Refused, nil)
	on := p.Before.Installed && p.Before.Active
	add(on && !isFirewallOn(p.Before) && !letsInAll(p.Before), func() texts.Text { return texts.Of("firewall.ask_policy_unknown") })
	add(len(opens) > 0, func() texts.Text { return texts.Of("firewall.ask_also_opens", "ports", opens) })
	add(len(unlimited) > 0, func() texts.Text { return texts.Of("firewall.ask_also_unlimited", "ports", unlimited) })
	add(len(closes) > 0, func() texts.Text { return texts.Of("firewall.ask_also_closes", "ports", closes) })
	add(len(lifted) > 0, func() texts.Text { return texts.Of("firewall.ask_lifts_limit", "ports", lifted) })
	add(len(refused) > 0, func() texts.Text { return texts.Of("firewall.ask_refused", "ports", refused) })
	limits := p.slowedBy()
	add(len(limits) > 0, func() texts.Text { return texts.Of("firewall.ask_slower", "rules", limits) })
	add(p.takesAway(), func() texts.Text { return texts.Of("firewall.ask_lockout") })
	return lines
}

// slowedBy names the rules that let somebody in only so often afterwards who gets in as often as he likes now.
func (p firewallPlan) slowedBy() []texts.Text {
	var slowed []reach.Span
	done := map[string]bool{}
	for _, rule := range append(slices.Clone(p.Added), p.Removed...) {
		if name := portName(rule); !done[name] {
			done[name] = true
			slowed = append(slowed, slices.DeleteFunc(slices.Clone(p.spansOf(rule)), func(span reach.Span) bool { return !span.Slows() })...)
		}
	}
	return p.limitsOf(slowed)
}

// limitsOf names the rules that let somebody of these in only so often.
func (p firewallPlan) limitsOf(spans []reach.Span) []texts.Text {
	certain, perhaps := p.rulesOf(spans, func(span reach.Span) []int {
		return slices.DeleteFunc(slices.Clone(span.By), func(i int) bool { return p.After.Rules[i].Action != "limit" })
	})
	return append(certain, perhaps...)
}

// openingQuestion says what it means to add a rule to the list.
func openingQuestion(state api.FirewallStatus, problem error, list store.FirewallRules, rule api.FirewallRule) string {
	plan := planFirewall(state, problem, list, &rule, nil)
	port := portName(rule)
	known, on := problem == nil, problem == nil && state.Installed && state.Active
	var first []texts.Text
	inside, outside := plan.sides(rule)
	switch others, perhaps := plan.rulesOf(outside, letsIn); {
	case rule.From == nil:
		first = append(first, texts.Of("firewall.ask_open_to_all", "port", port))
		if on && !state.IPv6 {
			first = append(first, texts.Of("firewall.ask_without_ipv6"))
		}
	case !on || letsInAll(state):
		first = append(first, texts.Of("firewall.ask_open_to_some", "port", port, "from", networkName(*rule.From)))
	case len(others)+len(perhaps) == 0 && isFirewallOn(state):
		first = append(first, texts.Of("firewall.ask_open_to", "port", port, "from", networkName(*rule.From)))
	default:
		first = append(first, texts.Of("firewall.ask_open_to_some", "port", port, "from", networkName(*rule.From)))
		if len(others) > 0 {
			first = append(first, texts.Of("firewall.ask_open_others", "rules", others))
		}
		if len(perhaps) > 0 {
			first = append(first, texts.Of("firewall.ask_open_others_perhaps", "rules", perhaps))
		}
	}
	if slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Left && e.Is(rule) }) {
		first = append(first, texts.Of("firewall.ask_left"))
	}
	against, perhaps := plan.rulesOf(inside, keepsOut)
	if len(against) > 0 {
		first = append(first, texts.Of("firewall.ask_not_for", "rules", against))
	}
	if len(perhaps) > 0 {
		first = append(first, texts.Of("firewall.ask_maybe_closed", "rules", perhaps))
	}
	if limits := plan.limitsOf(inside); on && len(limits) > 0 {
		first = append(first, texts.Of("firewall.ask_open_limited", "rules", limits))
	}
	lines := []string{inQuestion(append(first, serviceOn(state, known, rule))...)}
	switch {
	case !known:
		lines = append(lines, inQuestion(texts.Of("firewall.ask_not_known", "problem", aboutAgent(problem))))
	case !state.Installed:
		lines = append(lines, inQuestion(texts.Of("firewall.ask_open_none")))
	case !state.Active:
		lines = append(lines, inQuestion(texts.Of("firewall.ask_open_off")))
	case letsInAll(state):
		lines = append(lines, inQuestion(texts.Of("firewall.ask_open_no_policy")))
	}
	return strings.Join(append(lines, plan.rest()...), "\n")
}

// closingQuestion says what it means to delete a rule of the panel.
func closingQuestion(state api.FirewallStatus, problem error, list store.FirewallRules, rule api.FirewallRule) string {
	plan := planFirewall(state, problem, list, nil, &rule)
	port, known := portName(rule), problem == nil
	inside, _ := plan.sides(rule)
	var first []texts.Text
	if closes := !known || slices.ContainsFunc(inside, reach.Span.Loses); !closes {
		first = append(first, deletesRule(rule), plan.whyNothingCloses(rule, inside))
	} else if fixed, ok := fixedPortOf(state, rule); ok {
		against, perhaps := plan.rulesOf(inside, keepsOut)
		first = append(first, deletesRule(rule), texts.Of("firewall.ask_fixed_against", "purpose", purposeOf(fixed), "rules", append(against, perhaps...)))
	} else {
		var others, perhaps []texts.Text
		if known {
			others, perhaps = plan.rulesOf(inside, letsIn)
		}
		switch {
		case rule.From == nil && len(others) > 0:
			first = append(first, texts.Of("firewall.ask_close_to_all_but", "port", port, "rules", others))
		case rule.From == nil:
			first = append(first, texts.Of("firewall.ask_close_to_all", "port", port))
		case len(others) > 0:
			first = append(first, texts.Of("firewall.ask_close_to_but", "port", port, "from", networkName(*rule.From), "rules", others))
		default:
			first = append(first, texts.Of("firewall.ask_close_to", "port", port, "from", networkName(*rule.From)))
		}
		if len(perhaps) > 0 {
			first = append(first, texts.Of("firewall.ask_close_perhaps", "rules", perhaps))
		}
		if !known {
			first = append(first, texts.Of("firewall.ask_not_known", "problem", aboutAgent(problem)))
		}
	}
	return strings.Join(append([]string{inQuestion(append(first, serviceOn(state, known, rule))...)}, plan.rest()...), "\n")
}

func deletesRule(rule api.FirewallRule) texts.Text {
	if rule.From == nil {
		return texts.Of("firewall.ask_delete_to_all", "port", portName(rule))
	}
	return texts.Of("firewall.ask_delete_to", "port", portName(rule), "from", networkName(*rule.From))
}

// whyNothingCloses says why nobody whom a rule is for loses anything if it is deleted.
func (p firewallPlan) whyNothingCloses(rule api.FirewallRule, inside []reach.Span) texts.Text {
	if fixed, ok := fixedPortOf(p.Before, rule); ok {
		return texts.Of("firewall.stays_fixed", "purpose", purposeOf(fixed))
	}
	switch {
	case !p.Before.Installed:
		return texts.Of("firewall.stays_none")
	case !p.Before.Active:
		return texts.Of("firewall.stays_off")
	}
	others, _ := p.rulesOf(inside, letsIn)
	own := ownRules(p.Before, rule)
	pending, _ := splitApply(p.List.Applied)
	all := func(is func(reach.Span) bool) bool {
		return !slices.ContainsFunc(inside, func(span reach.Span) bool { return !is(span) })
	}
	switch {
	case len(own) > 0 && !slices.ContainsFunc(own, api.FirewallEntry.Opens):
		return texts.Of("firewall.stays_changed")
	case all(reach.Span.GetsIn) && len(others) > 0:
		return texts.Of("firewall.stays_by_rule", "rules", others)
	case all(reach.Span.GetsIn):
		return texts.Of("firewall.stays_no_policy")
	case len(own) == 0 && pending != nil:
		return texts.Of("firewall.stays_waiting")
	case len(own) == 0:
		return texts.Of("firewall.ask_close_lacks")
	}
	if by, certain := api.ClosedBy(p.Before.Rules, rule); by >= 0 && certain {
		return texts.Of("firewall.stays_closed", "rule", p.Before.Rules[by].Text)
	}
	return texts.Of("firewall.stays_same")
}

// applyQuestion says what it means to apply the rules of the list again.
func applyQuestion(state api.FirewallStatus, problem error, list store.FirewallRules) string {
	plan := planFirewall(state, problem, list, nil, nil)
	first := []texts.Text{texts.Of("firewall.ask_apply")}
	switch {
	case problem != nil:
		first = append(first, texts.Of("firewall.ask_not_known", "problem", aboutAgent(problem)))
	case !state.Installed:
		return inQuestion(texts.Of("firewall.ask_apply_none"))
	case len(plan.Added)+len(plan.Removed)+len(plan.Refused) == 0:
		first = append(first, texts.Of("firewall.ask_apply_nothing"))
	}
	switch {
	case problem != nil:
	case !state.Active:
		first = append(first, texts.Of("firewall.ask_apply_off"))
	case letsInAll(state):
		first = append(first, texts.Of("firewall.ask_apply_no_policy"))
	}
	return strings.Join(append([]string{inQuestion(first...)}, plan.rest()...), "\n")
}
