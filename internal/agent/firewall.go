package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// firewall is ufw, which belongs to the panel: see package firewall. Whoever changes it has changeLock.
func (a *Agent) firewall(p rpc.Progress) firewall.Server {
	return firewall.Server{Root: a.at("/"), Run: a.run, Say: p, Write: func(path string, data []byte) error {
		return a.writeFile(file{path: path, data: data, mode: 0o600})
	}}
}

// wantedFirewall returns what the firewall is to have.
func wantedFirewall(s firewall.Server) (firewall.Wanted, error) {
	want, there, err := s.Read()
	if err == nil && !there {
		err = errors.New(firewall.Path + " is missing")
	}
	if damaged, ok := errors.AsType[*sysrun.DamagedError](err); ok {
		return want, rpc.Failed(damaged.Error(), err)
	}
	if err != nil {
		return want, rpc.Failed("it is not known what the firewall is to have. Run on the server: sudo simple-panel setup", err)
	}
	return want, nil
}

// applyFirewall implements api.OpFirewallApply.
func (a *Agent) applyFirewall(ctx context.Context, req api.FirewallApply, p rpc.Progress) (struct{}, error) {
	if req.Others == nil {
		return struct{}{}, rpc.Invalid("it is missing which rules of somebody else are to go")
	}
	if err := checkFirewallRules(req.Rules); err != nil {
		return struct{}{}, err
	}
	if req.SSH != nil {
		if err := req.SSH.Check(); err != nil {
			return struct{}{}, rpc.Invalid(err.Error())
		}
	}
	if ok, err := a.exists(firewall.Program); err != nil {
		return struct{}{}, err
	} else if !ok {
		return struct{}{}, rpc.Conflict("the firewall ufw is not installed on this server; \"sudo simple-panel setup\" installs it")
	}
	instances, err := a.postgresPorts()
	if err != nil {
		return struct{}{}, err
	}
	for _, r := range req.Rules {
		if domain, is := instances[r.Port.String()]; is && r.Proto == "tcp" {
			return struct{}{}, rpc.Invalid(fmt.Sprintf("port %s/tcp is that of PostgreSQL of %s and only opened for its databases, on its tab Databases", r.Port, a.called(domain)))
		}
	}
	ssh, err := a.sshPorts(ctx)
	if err != nil {
		return struct{}{}, err
	}
	server := a.firewall(p)
	want, err := wantedFirewall(server)
	if err != nil {
		return struct{}{}, err
	}
	if want.Rules = req.Rules; req.SSH != nil {
		want.SSH = req.SSH.From
	}
	if err := ctx.Err(); err != nil {
		return struct{}{}, err
	}
	err = server.Change(ctx, want, req.Others, ssh)
	if unnamed := (*firewall.UnnamedError)(nil); errors.As(err, &unnamed) {
		return struct{}{}, rpc.Conflict("Somebody has added a rule to the firewall since this was asked for, which would go, and nobody has confirmed that: " + strings.Join(unnamed.Rules, ", ") + ". Nothing was changed. Look at the page Firewall again")
	}
	if errors.Is(err, firewall.ErrNobodyInSSH) {
		return struct{}{}, rpc.Conflict(err.Error())
	}
	if err != nil {
		return struct{}{}, rpc.Failed("the firewall does not have all of this yet: "+err.Error()+". The panel adds what is missing when it starts and every six hours. Rules that are still below \"Other rules\" on the page Firewall go with the next change", err)
	}
	if on, err := server.On(ctx); err == nil && !on {
		p("The firewall is off, so every port can be reached, whatever its rules say. To turn it on, run on the server: sudo simple-panel setup")
	}
	return struct{}{}, nil
}

// postgresPorts returns the port of the PostgreSQL of each site that has one.
func (a *Agent) postgresPorts() (map[string]ident.Domain, error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	ports := map[string]ident.Domain{}
	for user, acct := range accts.Users {
		if there, err := a.exists(postgresUnitPath(user)); err != nil {
			return nil, err
		} else if there {
			ports[strconv.Itoa(portOf(acct.UID))] = acct.Domain
		}
	}
	return ports, nil
}

func checkFirewallRules(rules []api.FirewallRule) error {
	if len(rules) > api.MaxFirewallRules {
		return rpc.Invalid(fmt.Sprintf("the firewall can have at most %d rules of the panel", api.MaxFirewallRules))
	}
	for i, r := range rules {
		if err := r.Check(); err != nil {
			return rpc.Invalid(fmt.Sprintf("rule %d: %v", i+1, err))
		}
		if r.Port.String() == api.MariaDBPort && r.Proto == "tcp" {
			return rpc.Invalid("port 3306/tcp is only opened for the databases of a site, on its tab Databases")
		}
		if slices.ContainsFunc(rules[:i], r.Same) {
			return rpc.Invalid("there are two rules for port " + r.Port.String() + "/" + r.Proto)
		}
	}
	return nil
}

// keepFirewall adds what the firewall lacks, and removes what is left of the panel. Rules of somebody else stay: he may have made them in an
// emergency.
func (a *Agent) keepFirewall(ctx context.Context) error {
	if ok, err := a.exists(firewall.Program); err != nil || !ok {
		return err
	}
	release, err := a.acquire(ctx, changeLock)
	if err != nil {
		return err
	}
	defer release()
	server := a.firewall(func(text string) { slog.Info("the firewall gets what it is to have", "progress", text) })
	if _, err := wantedFirewall(server); err != nil {
		return err
	}
	ssh, err := a.sshPorts(ctx)
	if err != nil {
		return err
	}
	return server.Keep(ctx, ssh)
}

// firewallStatus implements api.OpFirewallStatus.
func (a *Agent) firewallStatus(ctx context.Context, _ struct{}, p rpc.Progress) (api.FirewallStatus, error) {
	var status api.FirewallStatus
	var err error
	if status.Installed, err = a.exists(firewall.Program); err != nil || !status.Installed {
		return status, err
	}
	ssh, err := a.sshPorts(ctx)
	if err != nil {
		return status, err
	}
	server := a.firewall(p)
	want, err := wantedFirewall(server)
	if err != nil {
		return status, err
	}
	state, err := server.Look(ctx, want, ssh)
	if err != nil {
		return status, rpc.Failed("cannot read the rules of the firewall", err)
	}
	status.Active, status.Refuses, status.IPv6 = state.On, state.Refuses, state.IPv6
	status.Unsure, status.Differs = state.Unsure, state.Differs
	status.SSH, status.Databases, status.Others = want.SSH, want.Databases, state.Others
	isMissing := func(r api.FirewallRule) bool { return slices.ContainsFunc(state.Missing, r.Same) } // the kernel may not have it
	status.Rules = slices.DeleteFunc(state.Own, isMissing)
	fixed := []api.FixedPort{{Port: "80", Proto: "tcp", Purpose: "Websites"}, {Port: "443", Proto: "tcp", Purpose: "Websites and the panel"}, {Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3"}}
	for _, port := range slices.Backward(ssh) {
		fixed = slices.Insert(fixed, 0, api.FixedPort{Port: strconv.Itoa(port), Proto: "tcp", Purpose: api.SSHPurpose})
	}
	instances, err := a.postgresPorts()
	if err != nil {
		return status, err
	}
	status.PostgresPorts = slices.Sorted(maps.Keys(instances))
	if len(want.Databases) > 0 {
		fixed = append(fixed, api.FixedPort{Port: api.MariaDBPort, Proto: "tcp", Purpose: api.DatabasesPurpose})
		dbs, err := a.loadDatabases()
		if err != nil {
			return status, rpc.Failed("cannot read the record of the databases", err)
		}
		status.DatabaseSites = dbs.ofKind(api.MariaDB).openSites()
	}
	for _, port := range slices.Sorted(maps.Keys(want.Postgres)) {
		number := strconv.Itoa(port)
		fixed = append(fixed, api.FixedPort{Port: number, Proto: "tcp", Purpose: api.DatabasesPurpose})
		status.Postgres = append(status.Postgres, api.OpenPostgres{Port: number, Site: instances[number], From: want.Postgres[port]})
	}
	for _, f := range fixed {
		f.Open = !slices.ContainsFunc(state.Missing, f.Is)
		status.Fixed = append(status.Fixed, f)
	}
	status.Services, err = a.services()
	return status, err
}

// sshPorts are the ports of the running SSH server and of its configuration.
func (a *Agent) sshPorts(ctx context.Context) ([]int, error) {
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		return nil, rpc.Failed("cannot read the configuration of the SSH server", err)
	}
	running, err := sshd.Processes(a.at("/"))
	if err != nil {
		return nil, err
	}
	ports := append(conf.Ports(), sshd.RunningPorts(running)...)
	socket, _, err := a.sshSocket(ctx)
	if err != nil {
		return nil, err
	}
	ports = append(ports, socket...)
	slices.Sort(ports)
	return slices.Compact(ports), nil
}

// sshSocket returns the ports at which systemd listens for SSH, and whether it does. sshd
// knows nothing of them, and the setup leaves such a server alone. The panel could close a
// port that is missing here, so this does not depend on how systemd divides its lines, and
// fails for what it cannot read.
func (a *Agent) sshSocket(ctx context.Context) (ports []int, active bool, err error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"show", "--property=ActiveState,Listen", "ssh.socket"}})
	if err != nil {
		return nil, false, rpc.Failed("cannot ask systemd about SSH", withStderr(err))
	}
	unreadable := func(what string) error {
		return rpc.Failed("cannot read what systemd says about ssh.socket", fmt.Errorf("%s in %q", what, res.Stdout))
	}
	state, property := "", ""
	var listen []string
	for line := range strings.Lines(res.Stdout) {
		value := strings.TrimSpace(line)
		if m := unitProperty.FindStringSubmatch(value); m != nil {
			property, value = m[1], m[2]
		}
		switch property {
		case "ActiveState":
			state += value
		case "Listen": // such as "[::]:22 (Stream)"
			listen = append(listen, strings.Fields(value)...)
		}
	}
	switch state {
	case "":
		return nil, false, unreadable("no state")
	case "inactive", "failed":
		return nil, false, nil
	}
	if len(listen) == 0 {
		return nil, false, unreadable("no address")
	}
	other := false // within something that is no address of the network, up to its kind
	for _, word := range listen {
		port, ok := socketPort(word)
		switch {
		case ok:
			ports = append(ports, port)
		case strings.HasPrefix(word, "("):
			other = false
		case strings.HasPrefix(word, "/"), strings.HasPrefix(word, "@"), strings.HasPrefix(word, "vsock:"):
			other = true
		case !other:
			return nil, false, unreadable(fmt.Sprintf("no address with a port: %q", word))
		}
	}
	return ports, true, nil
}

var unitProperty = regexp.MustCompile(`^([A-Za-z0-9]+)=(.*)$`)

// socketPort returns the port of an address as systemd writes it. The interface of one that
// needs it follows the address or the port.
func socketPort(address string) (int, bool) {
	if i := strings.LastIndex(address, "]:"); i >= 0 {
		port, _, _ := strings.Cut(address[i:], "%")
		address = address[:i] + port
	}
	at, err := netip.ParseAddrPort(address)
	return int(at.Port()), err == nil && at.Port() > 0
}

// services returns what listens on the ports of this server, by port.
func (a *Agent) services() ([]api.Service, error) {
	type key struct {
		port  int
		proto string
	}
	found := map[key]api.Service{}
	for proto, read := range map[string]func(string) ([]sshd.Listener, error){"tcp": sshd.Listeners, "udp": sshd.UDPListeners} {
		sockets, err := read(a.at("/"))
		if err != nil {
			return nil, err
		}
		for _, socket := range sockets {
			k := key{socket.Port, proto}
			s, ok := found[k]
			if !ok {
				s = api.Service{Port: strconv.Itoa(socket.Port), Proto: proto, Local: true}
			}
			s.Local = s.Local && socket.Local()
			// Any program can call itself anything.
			s.Program = cmp.Or(s.Program, tail(strings.ToValidUTF8(socket.Program, "")))
			found[k] = s
		}
	}
	keys := make([]key, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int { return cmp.Or(cmp.Compare(a.port, b.port), cmp.Compare(a.proto, b.proto)) })
	services := make([]api.Service, len(keys))
	for i, k := range keys {
		services[i] = found[k]
	}
	return services, nil
}
