package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The rules of the panel are in its store, and every change goes to the agent with
// all of them, as a job of the queue. What the firewall really does is asked for
// every time, because others can change it as well.

const firewallVersionField = "firewall_version" // see store.Applied.Version

var firewallChanged = texts.Of("firewall.changed")

// firewallForm is the form for a rule.
type firewallForm struct {
	Port, Proto, Source, Note string
	Errors                    map[string]texts.Text
}

func readFirewallForm(values url.Values) firewallForm {
	return firewallForm{
		Port: strings.TrimSpace(values.Get("port")), Proto: values.Get("proto"),
		Source: strings.TrimSpace(values.Get("source")), Note: strings.TrimSpace(values.Get("note")),
	}
}

// Protocols returns the choices.
func (f firewallForm) Protocols() []option {
	return []option{{"tcp", "TCP", f.Proto != "udp"}, {"udp", "UDP", f.Proto == "udp"}}
}

// parse returns the rule of the form. ok is false if the form says at its fields
// what is wrong.
func (f *firewallForm) parse() (rule api.FirewallRule, ok bool) {
	f.Errors = map[string]texts.Text{}
	var err error
	rule.Proto, rule.Note = f.Proto, f.Note
	if rule.Port, err = ident.ParsePort(f.Port); f.Port == "" {
		f.Errors["port"] = texts.Of("firewall.port_missing")
	} else if err != nil {
		f.Errors["port"] = texts.Verbatim(sentence(err))
	}
	if f.Proto != "tcp" && f.Proto != "udp" {
		f.Errors["proto"] = texts.Of("firewall.proto_missing")
	}
	if f.Source != "" {
		network, err := ident.ParseNetwork(f.Source)
		switch {
		case errors.Is(err, ident.ErrEverybody):
			f.Errors["source"] = texts.Of("firewall.source_all")
		case err != nil:
			f.Errors["source"] = texts.Verbatim(sentence(err))
		default:
			rule.From = &network
		}
	}
	if err := ident.CheckLine("note", f.Note, api.MaxFirewallNote); err != nil {
		f.Errors["note"] = texts.Verbatim(sentence(err))
	}
	return rule, len(f.Errors) == 0
}

// portName returns, for example, "3000/tcp".
func portName(rule api.FirewallRule) string { return rule.Port.String() + "/" + rule.Proto }

func sourceName(rule api.FirewallRule) string {
	if rule.From == nil {
		return "everybody"
	}
	return networkName(*rule.From)
}

// serviceOn says in a question what listens on the port of a rule.
func serviceOn(state api.FirewallStatus, known bool, rule api.FirewallRule) texts.Text {
	service, listens := listener(state, rule)
	switch {
	case !known || !state.Installed: // without a firewall, the agent looks no further
		return texts.Of("firewall.listener_unknown")
	case !listens:
		return texts.Of("firewall.nothing_listens")
	case service.Local && service.Program == "":
		return texts.Of("firewall.listens_local")
	case service.Local:
		return texts.Of("firewall.listens_local_program", "program", service.Program)
	case service.Program == "":
		return texts.Of("firewall.a_program_listens")
	}
	return texts.Of("firewall.listens", "program", service.Program)
}

// firewallRow is a rule of the panel.
type firewallRow struct {
	store.FirewallRule
	Name    string // the port
	From    string // who can connect, "" for everybody
	ownPort        // its Label is nil if it is not known
	Service texts.Text
}

// firewallView is the data of the page.
type firewallView struct {
	Unknown string // why nothing is known about the server
	State   api.FirewallStatus
	Rows    []firewallRow
	Extra   []extraRule // rules of the panel that the server has and the list has not
	Closing []string    // rules that the next change deletes, see store.FirewallRules
	Left    []leftPort
	Others  []texts.Text // rules that the panel has not made
	Version int64
	Form    firewallForm
	Notice  texts.Text
	Full    bool       // no more rules can be added
	Pending *store.Job // that applies the rules and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Reapply bool       // applying the rules again would help
	Wait    string     // to poll while Pending
}

// extraRule is one that nobody has asked the present panel for.
type extraRule struct {
	Text                texts.Text
	Name, From          string
	Port, Proto, Source string // to delete it; empty if somebody has changed it, so that it cannot be
}

func newExtraRule(e api.FirewallEntry) extraRule {
	extra := extraRule{Text: entryName(e)}
	if e.Rule != nil && e.Opens() {
		extra.Name, extra.From = portName(*e.Rule), sourceName(*e.Rule)
		extra.Port, extra.Proto = e.Rule.Port.String(), e.Rule.Proto
		if e.Rule.From != nil {
			extra.Source = e.Rule.From.String()
		}
	}
	return extra
}

// leftPort is one that SSH has used before and that is still open.
type leftPort struct {
	Name, From string
	Close      string // the command that closes it
}

func (s *server) firewallState(r *http.Request) (api.FirewallStatus, error) {
	return callAgent[api.FirewallStatus](r.Context(), s, api.OpFirewallStatus, struct{}{})
}

func (s *server) renderFirewall(w http.ResponseWriter, r *http.Request, status int, list store.FirewallRules, notice texts.Text, form firewallForm) error {
	view := firewallView{Version: list.Version(), Form: form, Notice: notice, Full: len(list.Rules) >= api.MaxFirewallRules}
	view.Pending, view.Failed = splitApply(list.Applied)
	view.Reapply = view.Failed != nil
	if view.Pending != nil && r.Method == http.MethodGet {
		view.Wait = fmt.Sprintf("/firewall/wait?job=%d", view.Pending.ID)
	}
	state, err := s.firewallState(r)
	view.State = state
	if err != nil {
		view.Unknown = agentProblem(err) + " It is therefore not known what the firewall really does."
	}
	// While the rules are being applied, a difference is only a matter of time.
	compare := err == nil && state.Installed && view.Pending == nil
	for _, rule := range list.Rules {
		row := firewallRow{FirewallRule: rule, Name: portName(rule.FirewallRule), Service: serviceOn(state, err == nil, rule.FirewallRule)}
		if rule.From != nil {
			row.From = sourceName(rule.FirewallRule)
		}
		if compare {
			row.ownPort = compareRule(state, rule.FirewallRule)
			view.Reapply = view.Reapply || row.Lacking
		}
		view.Rows = append(view.Rows, row)
	}
	for _, e := range state.Rules {
		inList := slices.ContainsFunc(list.Rules, func(rule store.FirewallRule) bool { return e.Is(rule.FirewallRule) })
		switch {
		case e.Left:
			if !inList {
				port := leftPort{Name: portName(*e.Rule), From: "Everybody", Close: "ufw delete " + strings.TrimPrefix(e.Text, "ufw ")}
				if e.Rule.From != nil {
					port.From = networkName(*e.Rule.From)
				}
				view.Left = append(view.Left, port)
			}
		case !e.Own:
			view.Others = append(view.Others, entryName(e))
		case compare && !inList && slices.ContainsFunc(list.Closing, e.Is) && e.Opens():
			view.Closing = append(view.Closing, portName(*e.Rule)+" to "+sourceName(*e.Rule))
		case compare && !inList:
			view.Extra = append(view.Extra, newExtraRule(e))
		}
	}
	return s.render(w, r, status, "firewall", "Firewall", view)
}

func (s *server) firewallPage(w http.ResponseWriter, r *http.Request) error {
	list, err := s.Store.Firewall(r.Context())
	if err != nil {
		return err
	}
	return s.renderFirewall(w, r, http.StatusOK, list, nil, firewallForm{})
}

// firewallToChange returns the rules, if the form of a request was made from their
// present version. Otherwise it has answered.
func (s *server) firewallToChange(w http.ResponseWriter, r *http.Request) (list store.FirewallRules, ok bool, err error) {
	if list, err = s.Store.Firewall(r.Context()); err != nil {
		return list, false, err
	}
	version, err := strconv.ParseInt(r.PostForm.Get(firewallVersionField), 10, 64)
	if err != nil || version != list.Version() {
		return list, false, s.renderFirewall(w, r, http.StatusConflict, list, firewallChanged, readFirewallForm(r.PostForm))
	}
	return list, true, nil
}

// prepareOpening checks everything about a new rule except the code. The agent
// checks it again.
func (s *server) prepareOpening(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return "", false, err
	}
	form := readFirewallForm(r.PostForm)
	if len(list.Rules) >= api.MaxFirewallRules {
		return "", false, s.renderFirewall(w, r, http.StatusConflict, list, texts.Of("firewall.no_more"), form)
	}
	rule, ok := form.parse()
	state, stateErr := s.firewallState(r)
	known := stateErr == nil
	withoutIPv6 := known && state.Installed && !state.IPv6
	if ok {
		if problem := portProblem(state, list, rule); problem != nil {
			form.Errors["port"], ok = problem, false
		}
		if withoutIPv6 && rule.From != nil && rule.From.Addr().Is6() {
			form.Errors["source"], ok = texts.Of("firewall.source_without_ipv6"), false
		}
	}
	if !ok {
		return "", false, s.renderFirewall(w, r, http.StatusUnprocessableEntity, list, nil, form)
	}
	var first []texts.Text
	if rule.From != nil {
		first = append(first, texts.Of("firewall.ask_open_to", "port", portName(rule), "from", networkName(*rule.From)))
	} else {
		first = append(first, texts.Of("firewall.ask_open_to_all", "port", portName(rule)))
		if withoutIPv6 {
			first = append(first, texts.Of("firewall.ask_without_ipv6"))
		}
	}
	if everybody := (api.FirewallRule{Port: rule.Port, Proto: rule.Proto}); rule.From != nil {
		if i := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Opens() && e.Overlaps(everybody) && !e.Is(rule) }); i >= 0 {
			first = append(first, texts.Of("firewall.ask_open_others", "rule", state.Rules[i].Text))
		}
	}
	if slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Left && e.Is(rule) }) {
		first = append(first, texts.Of("firewall.ask_left"))
	}
	if by, _ := api.ClosedBy(state.Rules, rule); by >= 0 {
		first = append(first, texts.Of("firewall.ask_maybe_closed", "rule", state.Rules[by].Text))
	}
	lines := []string{inQuestion(append(first, serviceOn(state, known, rule))...)}
	switch {
	case !known:
		lines = append(lines, inQuestion(texts.Of("firewall.ask_not_known", "problem", aboutAgent(stateErr))))
	case !state.Installed:
		lines = append(lines, inQuestion(texts.Of("firewall.ask_open_none")))
	case !state.Active:
		lines = append(lines, inQuestion(texts.Of("firewall.ask_open_off")))
	case letsInAll(state):
		lines = append(lines, inQuestion(texts.Of("firewall.ask_open_no_policy")))
	}
	return strings.Join(append(lines, alongWith(state, known, list, &rule)...), "\n"), true, nil
}

// alongWith are the lines of a question about what the job brings besides what the question is about, see comesAlong.
func alongWith(state api.FirewallStatus, known bool, list store.FirewallRules, except *api.FirewallRule) (lines []string) {
	opens, closes := comesAlong(state, known, list, except)
	if len(opens) > 0 {
		lines = append(lines, inQuestion(texts.Of("firewall.ask_also_opens", "ports", opens)))
	}
	if len(closes) > 0 {
		lines = append(lines, inQuestion(texts.Of("firewall.ask_also_closes", "ports", closes)))
	}
	return lines
}

// portProblem says why a rule cannot be added, or returns nil.
func portProblem(state api.FirewallStatus, list store.FirewallRules, rule api.FirewallRule) texts.Text {
	if slices.ContainsFunc(list.Rules, func(present store.FirewallRule) bool { return present.Same(rule) }) {
		return texts.Of("firewall.rule_exists")
	}
	// Those that never change, in case that the agent does not answer.
	state.Fixed = append(slices.Clone(state.Fixed),
		api.FixedPort{Port: "80", Proto: "tcp", Purpose: "Websites"}, api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites"},
		api.FixedPort{Port: "443", Proto: "udp", Purpose: "Websites"}, api.FixedPort{Port: "8443", Proto: "tcp", Purpose: "The panel"})
	if fixed, ok := fixedPortOf(state, rule); ok {
		return texts.Of("firewall.port_of_server", "port", portName(rule), "purpose", purposeOf(fixed))
	}
	taken := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return !e.Own && !e.Left && e.Is(rule) })
	if by, certain := api.ClosedBy(state.Rules, rule); taken < 0 && certain {
		taken = by
	}
	if taken >= 0 {
		return texts.Of("firewall.port_taken", "rule", state.Rules[taken].Text)
	}
	return nil
}

// openPort runs after prepareOpening and with a valid code.
func (s *server) openPort(w http.ResponseWriter, r *http.Request) error {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return err
	}
	form := readFirewallForm(r.PostForm)
	rule, ok := form.parse()
	if !ok {
		return s.renderFirewall(w, r, http.StatusUnprocessableEntity, list, nil, form)
	}
	title := fmt.Sprintf("Open port %s to %s", portName(rule), sourceName(rule))
	id, err := s.Store.AddFirewallRule(r.Context(), list.Version(), rule, title, visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, id, err)
}

// ruleToClose returns the rule of the list that a request is about, if its form was made from the present list. Otherwise
// it has answered, or returns an error.
func (s *server) ruleToClose(w http.ResponseWriter, r *http.Request) (list store.FirewallRules, rule store.FirewallRule, ok bool, err error) {
	missing := &statusError{http.StatusNotFound, "This rule does not exist. It may have been deleted."}
	id, err := strconv.ParseInt(r.PathValue("rule"), 10, 64)
	if err != nil {
		return list, rule, false, missing
	}
	if list, ok, err = s.firewallToChange(w, r); !ok {
		return list, rule, false, err
	}
	i := slices.IndexFunc(list.Rules, func(rule store.FirewallRule) bool { return rule.ID == id })
	if i < 0 {
		return list, rule, false, missing
	}
	return list, list.Rules[i], true, nil
}

// prepareClosing needs no code: it takes nothing that cannot be had again, and never a port of the server itself. But
// somebody may need the port, or have no other way to the server.
func (s *server) prepareClosing(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	list, rule, ok, err := s.ruleToClose(w, r)
	if !ok {
		return "", false, err
	}
	state, err := s.firewallState(r)
	return closingQuestion(state, err, list, rule.FirewallRule), true, nil
}

// closingQuestion says what it means to delete a rule of the panel.
func closingQuestion(state api.FirewallStatus, problem error, list store.FirewallRules, rule api.FirewallRule) string {
	known := problem == nil
	stays, lacks := stillOpen(state, list, rule), false
	if pending, _ := splitApply(list.Applied); known && state.Installed && pending == nil {
		lacks = !slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Own && !e.Left && e.Is(rule) })
	}
	closes := !known || stays == nil && !lacks
	var first []texts.Text
	switch {
	case closes && rule.From == nil:
		first = append(first, texts.Of("firewall.ask_close_to_all", "port", portName(rule)))
	case closes:
		first = append(first, texts.Of("firewall.ask_close_to", "port", portName(rule), "from", networkName(*rule.From)))
	case rule.From == nil:
		first = append(first, texts.Of("firewall.ask_delete_to_all", "port", portName(rule)))
	default:
		first = append(first, texts.Of("firewall.ask_delete_to", "port", portName(rule), "from", networkName(*rule.From)))
	}
	switch {
	case !known:
		first = append(first, texts.Of("firewall.ask_not_known", "problem", aboutAgent(problem)))
	case stays != nil:
		first = append(first, stays)
	case lacks:
		first = append(first, texts.Of("firewall.ask_close_lacks"))
	}
	lines := []string{inQuestion(append(first, serviceOn(state, known, rule))...)}
	if closes {
		lines = append(lines, inQuestion(texts.Of("firewall.ask_close_lockout")))
	}
	return strings.Join(append(lines, alongWith(state, known, list, &rule)...), "\n")
}

// stillOpen says why at least some can reach a port after a rule of the panel is gone, or returns nil. The agent looks at
// the same afterwards, see sayStillOpen there.
func stillOpen(state api.FirewallStatus, list store.FirewallRules, rule api.FirewallRule) texts.Text {
	if fixed, ok := fixedPortOf(state, rule); ok {
		return texts.Of("firewall.stays_fixed", "purpose", purposeOf(fixed))
	}
	switch {
	case !state.Installed:
		return texts.Of("firewall.stays_none")
	case !state.Active:
		return texts.Of("firewall.stays_off")
	}
	goes := func(e api.FirewallEntry) bool {
		return e.Own && !e.Left && (e.Is(rule) || slices.ContainsFunc(list.Closing, e.Is))
	}
	others := slices.DeleteFunc(slices.Clone(state.Rules), goes)
	if _, certain := api.ClosedBy(others, rule); certain {
		return nil
	}
	if i := slices.IndexFunc(others, func(e api.FirewallEntry) bool { return e.Opens() && e.Overlaps(rule) }); i >= 0 {
		return texts.Of("firewall.stays_by_rule", "rule", others[i].Text)
	}
	if letsInAll(state) {
		return texts.Of("firewall.stays_no_policy")
	}
	return nil
}

func (s *server) closePort(w http.ResponseWriter, r *http.Request) error {
	list, rule, ok, err := s.ruleToClose(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Close port %s to %s", portName(rule.FirewallRule), sourceName(rule.FirewallRule))
	job, err := s.Store.DeleteFirewallRule(r.Context(), list.Version(), rule.ID, title, visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, job, err)
}

// prepareFirewall says what a repetition changes. It needs no code: it only brings what somebody has confirmed before.
func (s *server) prepareFirewall(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return "", false, err
	}
	state, err := s.firewallState(r)
	known := err == nil
	lines := []string{inQuestion(texts.Of("firewall.ask_apply"))}
	along := alongWith(state, known, list, nil)
	switch {
	case !known:
		lines[0] = inQuestion(texts.Of("firewall.ask_apply"), texts.Of("firewall.ask_not_known", "problem", aboutAgent(err)))
	case len(along) == 0:
		lines[0] = inQuestion(texts.Of("firewall.ask_apply"), texts.Of("firewall.ask_apply_nothing"))
	}
	return strings.Join(append(lines, along...), "\n"), true, nil
}

func (s *server) applyFirewall(w http.ResponseWriter, r *http.Request) error {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return err
	}
	const title = "Apply the firewall rules"
	id, err := s.Store.ApplyFirewall(r.Context(), list.Version(), nil, title, visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, id, err)
}

// unlistedToClose returns the rule that a request is about, which the panel has made and does not know any more. If the
// server does not have it, or the list has it, this has answered.
func (s *server) unlistedToClose(w http.ResponseWriter, r *http.Request) (list store.FirewallRules, state api.FirewallStatus, rule api.FirewallRule, ok bool, err error) {
	if list, ok, err = s.firewallToChange(w, r); !ok {
		return list, state, rule, false, err
	}
	form := readFirewallForm(r.PostForm)
	if rule, ok = form.parse(); !ok {
		return list, state, rule, false, &statusError{http.StatusBadRequest, "This is no rule of the firewall."}
	}
	if state, err = s.firewallState(r); err != nil {
		return list, state, rule, false, s.renderFirewall(w, r, http.StatusServiceUnavailable, list, texts.Of("firewall.nothing_deleted", "problem", aboutAgent(err)), firewallForm{})
	}
	listed := slices.ContainsFunc(list.Rules, func(known store.FirewallRule) bool { return known.Same(rule) })
	if listed || !slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Own && !e.Left && e.Opens() && e.Is(rule) }) {
		return list, state, rule, false, s.renderFirewall(w, r, http.StatusConflict, list, texts.Of("firewall.not_there"), firewallForm{})
	}
	return list, state, rule, true, nil
}

func (s *server) prepareUnlisted(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	list, state, rule, ok, err := s.unlistedToClose(w, r)
	if !ok {
		return "", false, err
	}
	return closingQuestion(state, nil, list, rule), true, nil
}

// closeUnlisted deletes a rule that the panel has made and does not know any more. Somebody may
// need the port, so nothing else does that. As with closePort it needs no code.
func (s *server) closeUnlisted(w http.ResponseWriter, r *http.Request) error {
	list, _, rule, ok, err := s.unlistedToClose(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Close port %s to %s", portName(rule), sourceName(rule))
	id, err := s.Store.ApplyFirewall(r.Context(), list.Version(), []api.FirewallRule{rule}, title, visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, id, err)
}

// firewallQueued finishes a request that was to change the rules, with what the
// store returned.
func (s *server) firewallQueued(w http.ResponseWriter, r *http.Request, title string, id int64, err error) error {
	if errors.Is(err, store.ErrFirewallChanged) || errors.Is(err, store.ErrFirewallRuleExists) || errors.Is(err, store.ErrTooManyFirewallRules) {
		list, err := s.Store.Firewall(r.Context())
		if err != nil {
			return err
		}
		return s.renderFirewall(w, r, http.StatusConflict, list, firewallChanged, readFirewallForm(r.PostForm))
	}
	return s.listQueued(w, r, api.OpFirewallApply, title, id, err)
}
