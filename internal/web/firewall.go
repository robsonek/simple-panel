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
	if f.Port == api.MariaDBPort && f.Proto == "tcp" {
		f.Errors["port"] = texts.Of("firewall.port_of_databases")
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
	return askedAbout(r, state, openingQuestion(state, stateErr, list, rule)), true, nil
}

// portProblem says why a rule cannot be added, or returns nil.
func portProblem(state api.FirewallStatus, list store.FirewallRules, rule api.FirewallRule) texts.Text {
	if slices.ContainsFunc(list.Rules, func(present store.FirewallRule) bool { return present.Same(rule) }) {
		return texts.Of("firewall.rule_exists")
	}
	// Those that never change, in case that the agent does not answer.
	state.Fixed = append(slices.Clone(state.Fixed),
		api.FixedPort{Port: "80", Proto: "tcp", Purpose: "Websites"}, api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites and the panel"},
		api.FixedPort{Port: "443", Proto: "udp", Purpose: "Websites"})
	if fixed, ok := fixedPortOf(state, rule); ok {
		return texts.Of("firewall.port_of_server", "port", portName(rule), "purpose", purposeInText(fixed))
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
	others, ok, err := s.confirmedFirewall(w, r, list)
	if !ok {
		return err
	}
	title := openTitle(rule)
	id, err := s.Store.AddFirewallRule(r.Context(), list.Version(), rule, others, titled(title), visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, id, err)
}

// askedAbout notes what the answer to a question about the firewall does. Opening a port always takes a code. Anything else does if a rule
// of somebody else goes that keeps somebody out.
func askedAbout(r *http.Request, state api.FirewallStatus, question texts.Text) texts.Text {
	v := visitOf(r)
	others, closing := othersOf(state)
	v.needsCode, v.others = len(closing) > 0, append([]string{}, others...)
	return question
}

// confirmedFirewall returns which rules of somebody else go, if somebody was asked about it. Otherwise it has answered. So what is done is
// what the question has named, and not what the server has come to in between.
func (s *server) confirmedFirewall(w http.ResponseWriter, r *http.Request, list store.FirewallRules) (others []string, ok bool, err error) {
	if v := visitOf(r); v.others != nil {
		return v.others, true, nil
	}
	return nil, false, s.renderFirewall(w, r, http.StatusConflict, list, firewallChanged, readFirewallForm(r.PostForm))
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

// prepareClosing only needs a code if somebody gets in by it, see askedAbout. It takes nothing that cannot be had again. But somebody may
// need the port, or have no other way to the server.
func (s *server) prepareClosing(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	list, rule, ok, err := s.ruleToClose(w, r)
	if !ok {
		return nil, false, err
	}
	state, err := s.firewallState(r)
	return askedAbout(r, state, closingQuestion(state, err, list, rule.FirewallRule)), true, nil
}

func (s *server) closePort(w http.ResponseWriter, r *http.Request) error {
	list, rule, ok, err := s.ruleToClose(w, r)
	if !ok {
		return err
	}
	others, ok, err := s.confirmedFirewall(w, r, list)
	if !ok {
		return err
	}
	title := closeTitle(rule.FirewallRule)
	job, err := s.Store.DeleteFirewallRule(r.Context(), list.Version(), rule.ID, others, titled(title), visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, job, err)
}

// prepareFirewall says what a repetition changes. See askedAbout.
func (s *server) prepareFirewall(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return nil, false, err
	}
	state, err := s.firewallState(r)
	return askedAbout(r, state, applyQuestion(state, err, list)), true, nil
}

func (s *server) applyFirewall(w http.ResponseWriter, r *http.Request) error {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return err
	}
	others, ok, err := s.confirmedFirewall(w, r, list)
	if !ok {
		return err
	}
	title := texts.Of("titles.firewall_apply")
	id, err := s.Store.ApplyFirewall(r.Context(), list.Version(), others, titled(title), visitOf(r).session.UserID, time.Now())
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
