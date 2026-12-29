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

// typed reports whether somebody has filled in something.
func (f firewallForm) typed() bool { return f.Port != "" || f.Source != "" || f.Note != "" }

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
		f.Errors["port"] = ruleText(err)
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
			f.Errors["source"] = ruleText(err)
		default:
			rule.From = &network
		}
	}
	if err := ident.CheckLine("note", f.Note, api.MaxFirewallNote); err != nil {
		f.Errors["note"] = ruleText(err)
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

func openTitle(rule api.FirewallRule) texts.Text {
	if rule.From == nil {
		return texts.Of("titles.port_open", "port", portName(rule))
	}
	return texts.Of("titles.port_open_to", "port", portName(rule), "from", networkName(*rule.From))
}

func closeTitle(rule api.FirewallRule) texts.Text {
	if rule.From == nil {
		return texts.Of("titles.port_close", "port", portName(rule))
	}
	return texts.Of("titles.port_close_to", "port", portName(rule), "from", networkName(*rule.From))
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

func (s *server) firewallState(r *http.Request) (api.FirewallStatus, error) {
	return callAgent[api.FirewallStatus](r.Context(), s, api.OpFirewallStatus, struct{}{})
}

func (s *server) renderFirewall(w http.ResponseWriter, r *http.Request, status int, list store.FirewallRules, notice texts.Text, form firewallForm) error {
	state, err := s.firewallState(r)
	view := newFirewallView(state, err, list)
	view.Form, view.Notice = form, notice
	if view.Pending != nil && r.Method == http.MethodGet {
		view.Wait = fmt.Sprintf("/firewall/wait?job=%d", view.Pending.ID)
	}
	return s.render(w, r, status, "firewall", texts.Of("firewall.title"), view)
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
func (s *server) prepareOpening(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return nil, false, err
	}
	form := readFirewallForm(r.PostForm)
	if len(list.Rules) >= api.MaxFirewallRules {
		return nil, false, s.renderFirewall(w, r, http.StatusConflict, list, texts.Of("firewall.no_more"), form)
	}
	rule, ok := form.parse()
	state, stateErr := s.firewallState(r)
	withoutIPv6 := stateErr == nil && state.Installed && !state.IPv6
	if ok {
		if problem := portProblem(state, list, rule); problem != nil {
			form.Errors["port"], ok = problem, false
		}
		if withoutIPv6 && rule.From != nil && rule.From.Addr().Is6() {
			form.Errors["source"], ok = texts.Of("firewall.source_without_ipv6"), false
		}
	}
	if !ok {
		return nil, false, s.renderFirewall(w, r, http.StatusUnprocessableEntity, list, nil, form)
	}
	return askedAbout(r, planFirewall(state, stateErr, list, &rule, nil), openingQuestion(state, stateErr, list, rule)), true, nil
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
		return texts.Of("firewall.port_of_server", "port", portName(rule), "purpose", purposeInText(fixed))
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
	kept, ok, err := s.confirmedFirewall(w, r, list)
	if !ok {
		return err
	}
	title := openTitle(rule)
	id, err := s.Store.AddFirewallRule(r.Context(), list.Version(), rule, kept, titled(title), visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, id, err)
}

// askedAbout notes what the answer to a question about the firewall does, from what the server has when the answer comes. Somebody
// may have closed a port on the server on purpose since the list got it, or limited it. So whatever is added there or loses its limit
// needs a code, whoever has confirmed it before, and the job does nothing of that which the question has not named.
func askedAbout(r *http.Request, plan firewallPlan, question texts.Text) texts.Text {
	v := visitOf(r)
	v.needsCode, v.firewall = plan.opens(), &firewallAnswer{question, plan.kept()}
	return question
}

// firewallAnswer is what somebody has to confirm before a job about the firewall.
type firewallAnswer struct {
	question texts.Text
	kept     []api.FirewallRule // which the job must not add or rid of a limit, because the question does not name them
}

// confirmedFirewall returns what firewallPlan.kept says about a job, if somebody has confirmed the question about it. Otherwise it has
// answered. So what is done is what was asked, and not what the server has come to in between.
func (s *server) confirmedFirewall(w http.ResponseWriter, r *http.Request, list store.FirewallRules) (kept []api.FirewallRule, ok bool, err error) {
	v := visitOf(r)
	if v.firewall == nil || !v.confirms(v.firewall.question) {
		return nil, false, s.renderFirewall(w, r, http.StatusConflict, list, firewallChanged, readFirewallForm(r.PostForm))
	}
	return v.firewall.kept, true, nil
}

// ruleToClose returns the rule of the list that a request is about, if its form was made from the present list. Otherwise
// it has answered, or returns an error.
func (s *server) ruleToClose(w http.ResponseWriter, r *http.Request) (list store.FirewallRules, rule store.FirewallRule, ok bool, err error) {
	missing := &statusError{http.StatusNotFound, texts.Of("error.no_firewall_rule")}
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

// prepareClosing only needs a code if the job also opens something, see askedAbout: it takes nothing that cannot be had again, and
// never a port of the server itself. But somebody may need the port, or have no other way to the server.
func (s *server) prepareClosing(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	list, rule, ok, err := s.ruleToClose(w, r)
	if !ok {
		return nil, false, err
	}
	state, err := s.firewallState(r)
	return askedAbout(r, planFirewall(state, err, list, nil, &rule.FirewallRule), closingQuestion(state, err, list, rule.FirewallRule)), true, nil
}

func (s *server) closePort(w http.ResponseWriter, r *http.Request) error {
	list, rule, ok, err := s.ruleToClose(w, r)
	if !ok {
		return err
	}
	kept, ok, err := s.confirmedFirewall(w, r, list)
	if !ok {
		return err
	}
	title := closeTitle(rule.FirewallRule)
	job, err := s.Store.DeleteFirewallRule(r.Context(), list.Version(), rule.ID, kept, titled(title), visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, job, err)
}

// prepareFirewall says what a repetition changes. It needs a code if that opens something, see askedAbout.
func (s *server) prepareFirewall(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return nil, false, err
	}
	state, err := s.firewallState(r)
	return askedAbout(r, planFirewall(state, err, list, nil, nil), applyQuestion(state, err, list)), true, nil
}

func (s *server) applyFirewall(w http.ResponseWriter, r *http.Request) error {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return err
	}
	kept, ok, err := s.confirmedFirewall(w, r, list)
	if !ok {
		return err
	}
	title := texts.Of("titles.firewall_apply")
	id, err := s.Store.ApplyFirewall(r.Context(), list.Version(), nil, kept, titled(title), visitOf(r).session.UserID, time.Now())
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
		return list, state, rule, false, &statusError{http.StatusBadRequest, texts.Of("error.no_rule")}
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

func (s *server) prepareUnlisted(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	list, state, rule, ok, err := s.unlistedToClose(w, r)
	if !ok {
		return nil, false, err
	}
	return askedAbout(r, planFirewall(state, nil, list, nil, &rule), closingQuestion(state, nil, list, rule)), true, nil
}

// closeUnlisted deletes a rule that the panel has made and does not know any more. Somebody may
// need the port, so nothing else does that. For the code it is as with closePort.
func (s *server) closeUnlisted(w http.ResponseWriter, r *http.Request) error {
	list, _, rule, ok, err := s.unlistedToClose(w, r)
	if !ok {
		return err
	}
	kept, ok, err := s.confirmedFirewall(w, r, list)
	if !ok {
		return err
	}
	title := closeTitle(rule)
	id, err := s.Store.ApplyFirewall(r.Context(), list.Version(), []api.FirewallRule{rule}, kept, titled(title), visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, id, err)
}

// firewallQueued finishes a request that was to change the rules, with what the
// store returned.
func (s *server) firewallQueued(w http.ResponseWriter, r *http.Request, title texts.Text, id int64, err error) error {
	if errors.Is(err, store.ErrFirewallChanged) || errors.Is(err, store.ErrFirewallRuleExists) || errors.Is(err, store.ErrTooManyFirewallRules) {
		list, err := s.Store.Firewall(r.Context())
		if err != nil {
			return err
		}
		return s.renderFirewall(w, r, http.StatusConflict, list, firewallChanged, readFirewallForm(r.PostForm))
	}
	return s.listQueued(w, r, api.OpFirewallApply, texts.InEnglish(title), id, err)
}
