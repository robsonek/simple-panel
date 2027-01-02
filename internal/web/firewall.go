package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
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

// The ports of the panel are in its store, and every change goes to the agent with
// all of them, as a job of the queue. What the firewall really has, and who reaches
// SSH, is asked for every time.

const firewallVersionField = "firewall_version" // see store.Applied.Version

var firewallChanged = texts.Of("firewall.changed")

// firewallForm is the form for who reaches a port.
type firewallForm struct {
	Kind              formKind
	Port, Proto, Note string
	Who               string // whoAll or whoSome
	Source            string // the addresses, as typed
	Errors            map[string]texts.Text

	Address string // from which somebody uses the panel, or "" if it does not see that
}

// formKind says what a form is about.
type formKind string

const (
	formNew  formKind = ""     // a port that is not in the list
	formPort formKind = "port" // one of the list
	formSSH  formKind = "ssh"

	whoAll, whoSome = "all", "some"
)

func readFirewallForm(kind formKind, values url.Values) firewallForm {
	return firewallForm{
		Kind: kind, Port: strings.TrimSpace(values.Get("port")), Proto: values.Get("proto"), Who: values.Get("who"),
		Source: values.Get("source"), Note: strings.TrimSpace(values.Get("note")),
	}
}

// firewallFormOf is the form that changes who reaches a port. The address of the user is a proposal if it is open to everybody.
func firewallFormOf(kind formKind, port store.FirewallPort, address string) firewallForm {
	form := firewallForm{Kind: kind, Port: port.Port.String(), Proto: port.Proto, Note: port.Note, Who: whoSome, Source: strings.Join(blockedNames(port.From), "\n")}
	if len(port.From) == 0 {
		form.Who, form.Source = whoAll, address
	}
	return form
}

// ID ends the IDs of its fields. That for a new port has none: whatever is typed there must not make it another one.
func (f firewallForm) ID() string {
	switch f.Kind {
	case formNew:
		return ""
	case formSSH:
		return "-ssh"
	}
	return "-" + f.Port + "-" + f.Proto
}

func (f firewallForm) SourceID() string { return "source" + f.ID() }
func (f firewallForm) NoteID() string   { return "note" + f.ID() }

// ForSSH reports whether it changes who reaches SSH.
func (f firewallForm) ForSSH() bool { return f.Kind == formSSH }

// Protocols returns the choices.
func (f firewallForm) Protocols() []option {
	return []option{{Value: "tcp", Label: "TCP", Selected: f.Proto != "udp"}, {Value: "udp", Label: "UDP", Selected: f.Proto == "udp"}}
}

// networks returns who gets in, or nobody if that is everybody or if the form says at its field what is wrong.
func (f *firewallForm) networks(ipv6 bool) []netip.Prefix {
	if f.Who == whoAll {
		return nil
	}
	networks, _, err := parseNetworks(f.Source)
	if err == nil {
		networks = ident.Shortest(networks)
		err = api.CheckFirewallNetworks(networks)
	}
	switch {
	case errors.Is(err, ident.ErrEverybody):
		f.Errors["source"] = texts.Of("firewall.source_all")
	case err != nil:
		f.Errors["source"] = ruleText(err)
	case f.Who != whoSome || len(networks) == 0: // a form that lacks something must not open a port to everybody
		f.Errors["source"] = texts.Of("firewall.who_missing")
	case !ipv6 && slices.ContainsFunc(networks, func(network netip.Prefix) bool { return network.Addr().Is6() }):
		f.Errors["source"] = texts.Of("firewall.source_without_ipv6")
	}
	return networks
}

// access returns what the form about a port wants, if it says at none of its fields what is wrong.
func (f *firewallForm) access(ipv6 bool) (port store.FirewallPort) {
	port = store.FirewallPort{Proto: f.Proto, From: f.networks(ipv6), Note: f.Note}
	var err error
	if port.Port, err = ident.ParsePort(f.Port); f.Port == "" {
		f.Errors["port"] = texts.Of("firewall.port_missing")
	} else if err != nil {
		f.Errors["port"] = ruleText(err)
	}
	if f.Port == api.MariaDBPort && f.Proto == "tcp" {
		f.Errors["port"] = texts.Of("firewall.port_of_databases", "port", f.Port)
	}
	if f.Proto != "tcp" && f.Proto != "udp" {
		f.Errors["proto"] = texts.Of("firewall.proto_missing")
	}
	if err := ident.CheckLine("note", f.Note, api.MaxFirewallNote); err != nil {
		f.Errors["note"] = ruleText(err)
	}
	return port
}

// portName returns, for example, "3000/tcp".
func portName(rule api.FirewallRule) string { return rule.Port.String() + "/" + rule.Proto }

// byWhom returns all if everybody gets in, and else some.
func byWhom(from []netip.Prefix, all, some texts.Text) texts.Text {
	if len(from) == 0 {
		return all
	}
	return some
}

// aFew names the first of some networks, for a line.
func aFew(from []netip.Prefix) []texts.Text { return atMostOf(networkTexts(from), 3) }

func networkTexts(networks []netip.Prefix) []texts.Text { return asTheyAre(blockedNames(networks)) }

// serviceOn says in a question what listens on a port.
func serviceOn(state api.FirewallStatus, known bool, port store.FirewallPort) texts.Text {
	service, listens := listener(state, port)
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

func (s *server) renderFirewall(w http.ResponseWriter, r *http.Request, status int, list store.FirewallPorts, notice texts.Text, form firewallForm) error {
	state, err := s.firewallState(r)
	sites, storeErr := s.Store.Sites(r.Context())
	if storeErr != nil {
		return storeErr
	}
	view := newFirewallView(state, err, list, sites, form, usualNetwork(visitOf(r).addr))
	if view.Notice = notice; view.Kept && notice == firewallChanged {
		view.Notice = texts.Sentences(notice, texts.Of("firewall.still_in_form"))
	}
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

// firewallRequest is a form about the firewall, and what it is about.
type firewallRequest struct {
	list    store.FirewallPorts
	form    firewallForm
	state   api.FirewallStatus
	problem error // of the agent, which could not tell the state

	refuse func(status int, notice texts.Text) (texts.Text, bool, error) // with the page, which has the form again
}

// firewallToChange reads a form, if it was made from the present version of the rules. Otherwise it has answered.
func (s *server) firewallToChange(w http.ResponseWriter, r *http.Request, kind formKind) (req firewallRequest, ok bool, err error) {
	if req.list, err = s.Store.Firewall(r.Context()); err != nil {
		return req, false, err
	}
	req.form = readFirewallForm(kind, r.PostForm)
	req.form.Errors = map[string]texts.Text{}
	version, err := strconv.ParseInt(r.PostForm.Get(firewallVersionField), 10, 64)
	if err != nil || version != req.list.Version() {
		return req, false, s.renderFirewall(w, r, http.StatusConflict, req.list, firewallChanged, req.form)
	}
	req.state, req.problem = s.firewallState(r)
	req.refuse = func(status int, notice texts.Text) (texts.Text, bool, error) {
		return nil, false, s.renderFirewall(w, r, status, req.list, notice, req.form)
	}
	return req, true, nil
}

// ipv6 reports whether the firewall can let somebody in over IPv6. If nobody knows, the agent does.
func (req firewallRequest) ipv6() bool {
	return req.problem != nil || !req.state.Installed || req.state.IPv6
}

// firewallJob is what a question about the firewall was about. After it was confirmed, this is done and nothing else, and not what the
// server has come to in between.
type firewallJob struct {
	title   texts.Text
	enqueue func(ctx context.Context, others []string, title store.Title, actorID int64) (int64, error)
	others  []string // the rules of somebody else that go, which the question names
	form    firewallForm
}

// lacking returns the rules of a port that the server does not have. One that it uses itself needs none.
func (req firewallRequest) lacking(port store.FirewallPort) []api.FirewallRule {
	if _, isFixed := fixedPortOf(req.state, port); isFixed {
		return nil
	}
	return slices.DeleteFunc(port.Rules(), func(rule api.FirewallRule) bool { return slices.ContainsFunc(req.state.Rules, rule.Same) })
}

// opensAgain returns those of the other ports of the list: the job brings all of it to the server.
func (req firewallRequest) opensAgain() (rules []api.FirewallRule) {
	for _, port := range req.list.Ports {
		if req.form.Kind != formPort || port.Name() != req.form.Port+"/"+req.form.Proto {
			rules = append(rules, req.lacking(port)...)
		}
	}
	return rules
}

// hasAll reports whether it is known that the server has all other rules that are to be there now.
func (req firewallRequest) hasAll() bool {
	return req.problem == nil && req.state.Installed && len(req.opensAgain()) == 0 && !slices.ContainsFunc(req.state.Fixed, func(f api.FixedPort) bool { return !f.Open })
}

// ask notes what the answer to a question does. It takes a code unless it is certain that nobody gets in who does not now: opens says that of
// the change itself, a rule of somebody else that keeps somebody out does it by going, and whatever the server lacks of the list and of SSH
// opens again with each change.
func (req firewallRequest) ask(r *http.Request, opens bool, question texts.Text, job firewallJob) (texts.Text, bool, error) {
	v := visitOf(r)
	others, closing := othersOf(req.state)
	job.others, job.form = others, req.form
	v.needsCode, v.firewall = opens || len(closing) > 0 || !req.hasAll(), &job
	return question, true, nil
}

// portChange is ChangePort or ClosePort of the store.
type portChange func(ctx context.Context, version int64, port store.FirewallPort, others []string, title store.Title, actorID int64, now time.Time) (int64, error)

// changePort is the job that changes a port of the list.
func (s *server) changePort(req firewallRequest, port store.FirewallPort, change portChange, title texts.Text) firewallJob {
	return firewallJob{title: title, enqueue: func(ctx context.Context, others []string, title store.Title, actorID int64) (int64, error) {
		return change(ctx, req.list.Version(), port, others, title, actorID, time.Now())
	}}
}

// applyJob brings the list to the server again, and changes who reaches SSH if that is not nil.
func (s *server) applyJob(req firewallRequest, ssh *api.FirewallSSH, title texts.Text) firewallJob {
	return firewallJob{title: title, enqueue: func(ctx context.Context, others []string, title store.Title, actorID int64) (int64, error) {
		return s.Store.ApplyFirewall(ctx, req.list.Version(), ssh, others, title, actorID, time.Now())
	}}
}

// prepareOpening checks everything about a new port except the code. The agent
// checks it again.
func (s *server) prepareOpening(w http.ResponseWriter, r *http.Request) (question texts.Text, ok bool, err error) {
	req, ok, err := s.firewallToChange(w, r, formNew)
	if !ok {
		return nil, false, err
	}
	port := req.form.access(req.ipv6())
	if problem := portProblem(req.state, req.list, port); problem != nil && req.form.Errors["port"] == nil {
		req.form.Errors["port"] = problem
	}
	switch {
	case len(req.list.Rules())+len(port.Rules()) > api.MaxFirewallRules:
		return req.refuse(http.StatusConflict, texts.Of("firewall.no_more"))
	case len(req.form.Errors) > 0:
		return req.refuse(http.StatusUnprocessableEntity, nil)
	}
	title := byWhom(port.From, texts.Of("titles.port_open", "port", port.Name()), texts.Of("titles.port_open_to", "port", port.Name(), "from", aFew(port.From)))
	return req.ask(r, true, req.openingQuestion(port), s.changePort(req, port, s.Store.ChangePort, title))
}

// portProblem says why a port cannot be added, or returns nil.
func portProblem(state api.FirewallStatus, list store.FirewallPorts, port store.FirewallPort) texts.Text {
	if slices.ContainsFunc(list.Ports, func(there store.FirewallPort) bool { return there.Name() == port.Name() }) {
		return texts.Of("firewall.port_in_list")
	}
	if port.Proto == "tcp" && slices.Contains(state.PostgresPorts, port.Port.String()) {
		return texts.Of("firewall.port_of_databases", "port", port.Port)
	}
	// Those that never change, in case that the agent does not answer.
	state.Fixed = append(slices.Clone(state.Fixed),
		api.FixedPort{Port: "80", Proto: "tcp", Purpose: "Websites"}, api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites and the panel"},
		api.FixedPort{Port: "443", Proto: "udp", Purpose: "Websites"})
	if fixed, ok := fixedPortOf(state, port); ok {
		return texts.Of("firewall.port_of_server", "port", port.Name(), "purpose", purposeInText(fixed))
	}
	return nil
}

// ofList returns the port of the list that the form is about.
func (req firewallRequest) ofList() (port store.FirewallPort, ok bool) {
	i := slices.IndexFunc(req.list.Ports, func(port store.FirewallPort) bool { return port.Name() == req.form.Port+"/"+req.form.Proto })
	if i < 0 {
		return port, false
	}
	return req.list.Ports[i], true
}

var noSuchPort = &statusError{http.StatusNotFound, texts.Of("error.no_firewall_rule")}

// preparePortChange only takes a code if somebody gets in who does not now, see ask. To let in fewer takes nothing that cannot be had
// again.
func (s *server) preparePortChange(w http.ResponseWriter, r *http.Request) (question texts.Text, ok bool, err error) {
	req, ok, err := s.firewallToChange(w, r, formPort)
	if !ok {
		return nil, false, err
	}
	before, ok := req.ofList()
	if !ok {
		return nil, false, noSuchPort
	}
	port := req.form.access(req.ipv6())
	switch {
	case len(req.list.Rules())-len(before.Rules())+len(port.Rules()) > api.MaxFirewallRules:
		return req.refuse(http.StatusConflict, texts.Of("firewall.no_more"))
	case len(req.form.Errors) > 0:
		return req.refuse(http.StatusUnprocessableEntity, nil)
	}
	title := byWhom(port.From, texts.Of("titles.port_change", "port", port.Name()), texts.Of("titles.port_change_to", "port", port.Name(), "from", aFew(port.From)))
	return req.ask(r, opens(before.From, port.From) || len(req.lacking(before)) > 0, req.changeQuestion(before, port), s.changePort(req, port, s.Store.ChangePort, title))
}

func (s *server) prepareClosing(w http.ResponseWriter, r *http.Request) (question texts.Text, ok bool, err error) {
	req, ok, err := s.firewallToChange(w, r, formPort)
	if !ok {
		return nil, false, err
	}
	port, ok := req.ofList()
	if !ok {
		return nil, false, noSuchPort
	}
	title := byWhom(port.From, texts.Of("titles.port_close", "port", port.Name()), texts.Of("titles.port_close_to", "port", port.Name(), "from", aFew(port.From)))
	return req.ask(r, false, req.closingQuestion(port), s.changePort(req, port, s.Store.ClosePort, title))
}

// prepareSSHChange takes a code as preparePortChange does. Whoever locks himself out can change it here again.
func (s *server) prepareSSHChange(w http.ResponseWriter, r *http.Request) (question texts.Text, ok bool, err error) {
	req, ok, err := s.firewallToChange(w, r, formSSH)
	if !ok {
		return nil, false, err
	}
	from := req.form.networks(req.ipv6())
	pending, _ := splitApply(req.list.Applied)
	switch {
	case pending != nil: // the server still has what was so before, so nobody can say who is new, nor whether that takes a code
		return req.refuse(http.StatusConflict, texts.Of("firewall.nothing_changed", "problem", texts.Of("firewall.waits")))
	case req.problem != nil: // only the server knows who reaches it now
		return req.refuse(http.StatusServiceUnavailable, texts.Of("firewall.nothing_changed", "problem", aboutAgent(req.problem)))
	case len(req.form.Errors) > 0:
		return req.refuse(http.StatusUnprocessableEntity, nil)
	}
	sites, err := s.Store.SitesWithSSHKeys(r.Context())
	if err != nil {
		return nil, false, err
	}
	ssh := &api.FirewallSSH{From: append([]netip.Prefix{}, from...)} // it must not be missing
	title := byWhom(from, texts.Of("titles.ssh_reach"), texts.Of("titles.ssh_reach_to", "from", aFew(from)))
	return req.ask(r, opens(req.state.SSH, from), req.sshQuestion(from, visitOf(r).addr, sites), s.applyJob(req, ssh, title))
}

// prepareFirewall says what a repetition changes.
func (s *server) prepareFirewall(w http.ResponseWriter, r *http.Request) (question texts.Text, ok bool, err error) {
	req, ok, err := s.firewallToChange(w, r, formNew)
	if !ok {
		return nil, false, err
	}
	return req.ask(r, false, req.question(req.list.Rules(), false, texts.Of("firewall.ask_apply")), s.applyJob(req, nil, texts.Of("titles.firewall_apply")))
}

// changeFirewall does what was confirmed, for each of the forms.
func (s *server) changeFirewall(w http.ResponseWriter, r *http.Request) error {
	v := visitOf(r)
	var form firewallForm
	err := store.ErrFirewallChanged // nobody was asked
	var id int64
	if job := v.firewall; job != nil {
		form = job.form
		if id, err = job.enqueue(r.Context(), job.others, titled(job.title), v.session.UserID); err == nil {
			return s.listQueued(w, r, api.OpFirewallApply, texts.InEnglish(job.title), id, nil)
		}
	}
	if !errors.Is(err, store.ErrFirewallChanged) && !errors.Is(err, store.ErrTooManyFirewallRules) {
		return err
	}
	list, err := s.Store.Firewall(r.Context())
	if err != nil {
		return err
	}
	return s.renderFirewall(w, r, http.StatusConflict, list, firewallChanged, form)
}
