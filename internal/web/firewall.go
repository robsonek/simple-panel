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
)

// The rules of the panel are in its store, and every change goes to the agent with
// all of them, as a job of the queue. What the firewall really does is asked for
// every time, because others can change it as well.

const (
	firewallVersionField = "firewall_version" // see store.Applied.Version

	noIPv6 = "The firewall of this server has no rules for IPv6"

	firewallChanged = "The rules were changed meanwhile, so nothing was done. What you typed is still in the form."
)

// firewallForm is the form for a rule.
type firewallForm struct {
	Port, Proto, Source, Note string
	Errors                    map[string]string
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
	f.Errors = map[string]string{}
	var err error
	rule.Proto, rule.Note = f.Proto, f.Note
	if rule.Port, err = ident.ParsePort(f.Port); f.Port == "" {
		f.Errors["port"] = "Enter a port from 1 to 65535."
	} else if err != nil {
		f.Errors["port"] = sentence(err)
	}
	if f.Proto != "tcp" && f.Proto != "udp" {
		f.Errors["proto"] = "Choose TCP or UDP."
	}
	if f.Source != "" {
		network, err := ident.ParseNetwork(f.Source)
		switch {
		case errors.Is(err, ident.ErrEverybody):
			f.Errors["source"] = "Leave this empty to let everybody in."
		case err != nil:
			f.Errors["source"] = sentence(err)
		default:
			rule.From = &network
		}
	}
	if err := ident.CheckLine("note", f.Note, api.MaxFirewallNote); err != nil {
		f.Errors["note"] = sentence(err)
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

// serviceOn says what listens on the port of a rule.
func serviceOn(state api.FirewallStatus, err error, rule api.FirewallRule) string {
	if err != nil {
		return "It is not known whether anything listens on this port."
	}
	i := slices.IndexFunc(state.Services, func(s api.Service) bool { return s.Port == rule.Port.String() && s.Proto == rule.Proto })
	if i < 0 {
		return "Nothing listens on this port right now."
	}
	program := state.Services[i].Program
	if program == "" {
		program = "A program"
	}
	if state.Services[i].Local {
		return program + " listens on this port, but only for programs on this server, so the rule changes nothing for it."
	}
	return program + " listens on this port."
}

// firewallRow is a rule of the panel.
type firewallRow struct {
	store.FirewallRule
	Name    string // the port
	From    string // who can connect, "" for everybody
	Label   string // the state, with Class; "" if it is not known
	Class   string
	Left    bool   // only the rule of the setup that SSH has left opens it
	Foreign string // the rule of somebody else that is in its place
	Closed  string // the rule of somebody else that keeps the port closed
	Unclear string // one that may do that
	Service string
}

// firewallView is the data of the page.
type firewallView struct {
	Unknown string // why nothing is known about the server
	State   api.FirewallStatus
	Rows    []firewallRow
	Extra   []extraRule // rules of the panel that the server has and the list has not
	Closing []string    // rules that the next change deletes, see store.FirewallRules
	Left    []leftPort
	Others  []string // rules that the panel has not made
	Version int64
	Form    firewallForm
	Notice  string
	Full    bool       // no more rules can be added
	Pending *store.Job // that applies the rules and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Reapply bool       // applying the rules again would help
	Wait    string     // to poll while Pending
}

// extraRule is one that nobody has asked the present panel for.
type extraRule struct {
	Text, Name, From    string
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

func (s *server) renderFirewall(w http.ResponseWriter, r *http.Request, status int, list store.FirewallRules, notice string, form firewallForm) error {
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
		row := firewallRow{FirewallRule: rule, Name: portName(rule.FirewallRule), Service: serviceOn(state, err, rule.FirewallRule)}
		if rule.From != nil {
			row.From = sourceName(rule.FirewallRule)
		}
		if compare {
			own := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Own && e.Is(rule.FirewallRule) })
			left := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Left && e.Is(rule.FirewallRule) })
			foreign := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return !e.Own && !e.Left && e.Is(rule.FirewallRule) })
			by, certain := api.ClosedBy(state.Rules, rule.FirewallRule)
			blocked := by >= 0 && by != own
			row.Class = "status-orange"
			switch {
			case blocked && certain:
				row.Label, row.Closed = "Closed", state.Rules[by].Text
			case own < 0 && left >= 0:
				row.Label, row.Left = "Open for now", true
				view.Reapply = true
			case own < 0 && foreign < 0:
				row.Label = "Not on the server"
				view.Reapply = true
			case own >= 0 && !state.Rules[own].Opens(): // somebody has changed it
				row.Label = "Closed"
				view.Reapply = true
			case onlyFor(state, rule.FirewallRule) != "": // somebody has deleted the other half
				row.Label = "Only for " + onlyFor(state, rule.FirewallRule)
				view.Reapply = true
			case blocked:
				row.Label, row.Unclear = "Not certain", state.Rules[by].Text
			default:
				row.Label, row.Class = "Open", "status-green"
			}
			if foreign >= 0 && row.Closed == "" {
				row.Foreign = entryName(state.Rules[foreign])
			}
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

// onlyFor returns for which kind of address there are rules like this one, if there are
// none for the other, and otherwise "".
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
func entryName(e api.FirewallEntry) string {
	if e.Only != "" {
		return e.Text + " (only for " + e.Only + ")"
	}
	return e.Text
}

func (s *server) firewallPage(w http.ResponseWriter, r *http.Request) error {
	list, err := s.Store.Firewall(r.Context())
	if err != nil {
		return err
	}
	return s.renderFirewall(w, r, http.StatusOK, list, "", firewallForm{})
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
		return "", false, s.renderFirewall(w, r, http.StatusConflict, list, "Nothing was added, because there can be no more rules.", form)
	}
	rule, ok := form.parse()
	state, stateErr := s.firewallState(r)
	if ok {
		if problem := portProblem(state, list, rule); problem != "" {
			form.Errors["port"], ok = problem, false
		}
		if stateErr == nil && state.Installed && !state.IPv6 && rule.From != nil && rule.From.Addr().Is6() {
			form.Errors["source"], ok = noIPv6+", so nothing can be opened for this address.", false
		}
	}
	if !ok {
		return "", false, s.renderFirewall(w, r, http.StatusUnprocessableEntity, list, "", form)
	}
	description = fmt.Sprintf("This opens port %s to %s and nobody else.", portName(rule), sourceName(rule))
	if rule.From == nil {
		description = fmt.Sprintf("This opens port %s to everybody on the internet. Open ports are found within minutes, so the program behind it has to keep strangers out by itself.", portName(rule))
		if stateErr == nil && state.Installed && !state.IPv6 {
			description += " " + noIPv6 + ", so nobody gets in over IPv6."
		}
	}
	if slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Left && e.Is(rule) }) {
		description += " SSH has used this port before, and it is still open. With this rule, the next setup does not close it."
	}
	if by, _ := api.ClosedBy(state.Rules, rule); by >= 0 {
		description += " It is not certain whether this rule keeps the port closed: " + state.Rules[by].Text + "."
	}
	return description + " " + serviceOn(state, stateErr, rule), true, nil
}

// portProblem says why a rule cannot be added, or returns "".
func portProblem(state api.FirewallStatus, list store.FirewallRules, rule api.FirewallRule) string {
	if slices.ContainsFunc(list.Rules, func(present store.FirewallRule) bool { return present.Same(rule) }) {
		return "There is such a rule already."
	}
	// Those that never change, in case that the agent does not answer.
	fixed := append(slices.Clone(state.Fixed),
		api.FixedPort{Port: "80", Proto: "tcp", Purpose: "Websites"}, api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites"},
		api.FixedPort{Port: "443", Proto: "udp", Purpose: "Websites"}, api.FixedPort{Port: "8443", Proto: "tcp", Purpose: "The panel"})
	if i := slices.IndexFunc(fixed, func(f api.FixedPort) bool { return f.Is(rule) }); i >= 0 {
		return fmt.Sprintf("Port %s is used by this server itself (%s). The setup manages it, so it needs no rule here.", portName(rule), fixed[i].Purpose)
	}
	taken := slices.IndexFunc(state.Rules, func(e api.FirewallEntry) bool { return !e.Own && !e.Left && e.Is(rule) })
	if by, certain := api.ClosedBy(state.Rules, rule); taken < 0 && certain {
		taken = by
	}
	if taken >= 0 {
		return "The firewall has a rule about this already, which the panel has not made and leaves alone: " + state.Rules[taken].Text
	}
	return ""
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
		return s.renderFirewall(w, r, http.StatusUnprocessableEntity, list, "", form)
	}
	title := fmt.Sprintf("Open port %s to %s", portName(rule), sourceName(rule))
	id, err := s.Store.AddFirewallRule(r.Context(), list.Version(), rule, title, visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, id, err)
}

func (s *server) closePort(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("rule"), 10, 64)
	missing := &statusError{http.StatusNotFound, "This rule does not exist. It may have been deleted."}
	if err != nil {
		return missing
	}
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return err
	}
	i := slices.IndexFunc(list.Rules, func(rule store.FirewallRule) bool { return rule.ID == id })
	if i < 0 {
		return missing
	}
	rule := list.Rules[i].FirewallRule
	title := fmt.Sprintf("Close port %s to %s", portName(rule), sourceName(rule))
	job, err := s.Store.DeleteFirewallRule(r.Context(), list.Version(), id, title, visitOf(r).session.UserID, time.Now())
	return s.firewallQueued(w, r, title, job, err)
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

// closeUnlisted deletes a rule that the panel has made and does not know any more. Somebody may
// need the port, so nothing else does that. As with closePort it needs no code.
func (s *server) closeUnlisted(w http.ResponseWriter, r *http.Request) error {
	list, ok, err := s.firewallToChange(w, r)
	if !ok {
		return err
	}
	form := readFirewallForm(r.PostForm)
	rule, ok := form.parse()
	if !ok {
		return &statusError{http.StatusBadRequest, "This is no rule of the firewall."}
	}
	state, err := s.firewallState(r)
	if err != nil {
		return s.renderFirewall(w, r, http.StatusServiceUnavailable, list, agentProblem(err)+" So nothing was deleted.", firewallForm{})
	}
	listed := slices.ContainsFunc(list.Rules, func(known store.FirewallRule) bool { return known.Same(rule) })
	if listed || !slices.ContainsFunc(state.Rules, func(e api.FirewallEntry) bool { return e.Own && !e.Left && e.Opens() && e.Is(rule) }) {
		return s.renderFirewall(w, r, http.StatusConflict, list, "This rule is not there any more, or it is in your list now. Nothing was deleted.", firewallForm{})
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
