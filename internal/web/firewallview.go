package web

import (
	"encoding/json"
	"net/netip"
	"slices"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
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
	Sites []store.Site // on whose tab Databases it is opened and closed

	Form *firewallForm // that changes who gets in, or nil
	Open bool          // it has come back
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

// stateOf says what becomes of ports that are to be open, such as "3000/tcp". there is true if the server has their rules.
func stateOf(state api.FirewallStatus, there, waits bool, names ...string) statusLabel {
	switch {
	case letsInAll(state):
		return portOpenToAll
	case !there && waits:
		return portWaits
	case !there:
		return portMissing
	case slices.ContainsFunc(names, func(name string) bool { return slices.Contains(state.Unsure, name) }):
		return portUncertain
	}
	return portOpen
}

func whoGetsIn(from []netip.Prefix) texts.Text {
	return byWhom(from, texts.Of("firewall.everybody"), texts.Of("firewall.only", "from", aFew(from)))
}

// portTo names a rule within a sentence.
func portTo(rule api.FirewallRule) texts.Text {
	if rule.From == nil {
		return texts.Of("firewall.port_to_everybody", "port", portName(rule))
	}
	return texts.Of("firewall.port_to", "port", portName(rule), "from", networkName(*rule.From))
}

// listener returns what listens on a port.
func listener(state api.FirewallStatus, port store.FirewallPort) (service api.Service, listens bool) {
	i := slices.IndexFunc(state.Services, func(s api.Service) bool { return s.Port+"/"+s.Proto == port.Name() })
	if i < 0 {
		return api.Service{}, false
	}
	service = state.Services[i]
	service.Program = oneLine(service.Program) // any program can call itself anything
	return service, true
}

// listensInShort is serviceOn for a row.
func listensInShort(state api.FirewallStatus, known bool, port store.FirewallPort) texts.Text {
	service, listens := listener(state, port)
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

// fixedPortOf returns the port of the server itself that is the same as one of the list.
func fixedPortOf(state api.FirewallStatus, port store.FirewallPort) (fixed api.FixedPort, ok bool) {
	if i := slices.IndexFunc(state.Fixed, func(f api.FixedPort) bool { return f.Port+"/"+f.Proto == port.Name() }); i >= 0 {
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
	case api.DatabasesPurpose:
		if port.Port == api.MariaDBPort {
			return texts.Verbatim(api.MariaDB.String())
		}
		return texts.Verbatim(api.PostgreSQL.String())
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

// fixedRows are the ports of the server itself, a row for each purpose. ssh is the form for who reaches SSH, or nil, and back whether it has
// come back. sites are all. Each PostgreSQL has a row of its own, because it has its own addresses.
func fixedRows(state api.FirewallStatus, waits bool, ssh *firewallForm, back bool, sites []store.Site) (rows []portRow, unusual int) {
	for i := 0; i < len(state.Fixed); {
		var names []string
		port, there := state.Fixed[i], true
		for ; i < len(state.Fixed) && state.Fixed[i].Purpose == port.Purpose && (names == nil || port.Purpose != api.DatabasesPurpose); i++ {
			names, there = append(names, state.Fixed[i].Port+"/"+state.Fixed[i].Proto), there && state.Fixed[i].Open
		}
		row := portRow{Name: texts.Of("firewall.ports", "names", names), State: stateOf(state, there, waits, names...), Facts: []texts.Text{purposeOf(port), whoGetsIn(nil)}}
		if port.Purpose == api.SSHPurpose {
			row.Facts[1], row.Form, row.Open = whoGetsIn(state.SSH), ssh, back
		}
		isForDatabases := port.Purpose == api.DatabasesPurpose
		if isForDatabases {
			networks, of := state.Databases, state.DatabaseSites
			if at := slices.IndexFunc(state.Postgres, func(p api.OpenPostgres) bool { return p.Port == port.Port }); at >= 0 {
				networks, of = state.Postgres[at].From, []ident.Domain{state.Postgres[at].Site}
			}
			row.Facts[1] = whoGetsIn(networks)
			row.Sites = slices.DeleteFunc(slices.Clone(sites), func(site store.Site) bool { return !slices.Contains(of, site.Spec.Domain) })
			is := func(kind func(netip.Addr) bool) bool {
				return slices.ContainsFunc(networks, func(network netip.Prefix) bool { return kind(network.Addr()) })
			}
			if isFirewallOn(state) && !state.IPv6 && is(netip.Addr.Is6) { // as on the tab
				row.Says = []texts.Text{texts.Of("sites_databases.direct_no_ipv6")}
				if !is(netip.Addr.Is4) {
					row.State = statusLabel{texts.Of("firewall.port_closed"), "status-orange"}
				}
			}
		}
		if isFirewallOn(state) && !row.State.isUsual() && row.State != portWaits {
			unusual++
		}
		if !there && isFirewallOn(state) && !waits && !isForDatabases { // the tabs of these say why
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
	Form    firewallForm // for a new port
	Open    bool         // it has come back
	Notice  texts.Text
	Kept    bool       // one of the forms has come back
	Full    bool       // no more rules can be added
	Pending *store.Job // that applies the rules and has not ended
	Failed  *store.Job // the one that applied them last, if it did not succeed
	Wait    string     // to poll while Pending
}

// On reports whether the firewall refuses what no rule is about.
func (v firewallView) On() bool { return v.Unknown == nil && isFirewallOn(v.State) }

// Off reports whether a bar on top says that the firewall closes nothing, or that there is none.
func (v firewallView) Off() bool { return v.Unknown == nil && !isFirewallOn(v.State) }

// hasSSHOf reports whether SSH is open for those for whom a job was to open it, or whether the job was not about that.
func hasSSHOf(job *store.Job, state api.FirewallStatus) bool {
	var req api.FirewallApply
	if job == nil {
		return true
	}
	err := json.Unmarshal(job.Payload, &req)
	return err == nil && (req.SSH == nil || slices.Equal(req.SSH.From, state.SSH))
}

// newFirewallView makes the page. sites are all, sent is a form that has come back, or empty, and address that of
// the user.
func newFirewallView(state api.FirewallStatus, problem error, list store.FirewallPorts, sites []store.Site, sent firewallForm, address string) firewallView {
	view := firewallView{State: state, Version: list.Version(), Full: len(list.Rules()) >= api.MaxFirewallRules}
	view.Pending, view.Failed = splitApply(list.Applied)
	known, waits := problem == nil, view.Pending != nil
	if !known {
		view.State, state = api.FirewallStatus{}, api.FirewallStatus{}
		view.Unknown = texts.Of("firewall.unknown", "problem", aboutAgent(problem))
	}
	// formFor returns the form for a port, as it was sent if it has come back.
	formFor := func(kind formKind, port store.FirewallPort) (form firewallForm, back bool) {
		form = firewallFormOf(kind, port, address)
		if back = sent.Errors != nil && sent.ID() == form.ID(); back {
			form, view.Kept = sent, true
		}
		form.Address = address
		return form, back
	}
	if view.Form, view.Open = formFor(formNew, store.FirewallPort{}); !view.Open {
		view.Form.Port, view.Form.Who = "", whoSome
	}
	unusual := 0 // ports of the list
	for _, port := range list.Ports {
		form, back := formFor(formPort, port)
		row := portRow{Name: texts.Verbatim(port.Name()), Note: port.Note, Facts: []texts.Text{whoGetsIn(port.From), listensInShort(state, known, port)}, Form: &form, Open: back}
		there := !slices.ContainsFunc(port.Rules(), func(rule api.FirewallRule) bool { return !slices.ContainsFunc(state.Rules, rule.Same) })
		if fixed, isFixed := fixedPortOf(state, port); isFixed {
			row.State, row.Says = portNotNeeded, []texts.Text{texts.Of("firewall.used_by_server", "purpose", purposeInText(fixed))}
		} else if state.Installed {
			row.State = stateOf(state, there, waits, port.Name())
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
	var ssh *firewallForm
	var back bool
	if !waits { // nobody knows yet who reaches SSH afterwards
		var form firewallForm
		form, back = formFor(formSSH, store.FirewallPort{From: state.SSH})
		ssh = &form
	}
	view.Fixed, strange = fixedRows(state, waits, ssh, back, sites)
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

	if isFirewallOn(state) && !view.Lacking && strange == 0 && len(view.Others) == 0 && hasSSHOf(view.Failed, state) {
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
