package setup

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/reach"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// sshLimits describes the ports of SSH that the firewall only opens for some people, or
// returns "".
func (s *Setup) sshLimits(ctx context.Context) (string, error) {
	state, on, err := s.ufwState(ctx)
	if err != nil || !on || !refusesRest(state) { // otherwise a rule for some keeps nobody else out
		return "", err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return "", err
	}
	present, err := s.rules(ctx)
	if err != nil {
		return "", err
	}
	var found []string
	for _, port := range ports {
		if limit := sshLimit(present, port); limit != "" {
			found = append(found, limit)
		}
	}
	return strings.Join(found, ". "), nil
}

// sshLimit describes a port of SSH that the firewall only opens for some, or returns "". If somebody has chosen them in the panel, it
// names the addresses, and the rules by which others get in as well.
func sshLimit(present firewall.Rules, port int) string {
	name := fmt.Sprintf("%d/tcp", port)
	limit := present.SSH(port).Limit("SSH", name)
	from := senders(present.SSHAt(name).List)
	if limit == "" || len(from) == 0 || !slices.ContainsFunc(present.All, func(r firewall.Rule) bool { return r.Comment == firewall.SSHComment }) {
		return limit
	}
	state := api.FirewallStatus{Installed: true, Active: true, Incoming: "deny", IPv6: present.IPv6, Rules: present.Entries()}
	var texts []string
	for _, network := range from {
		texts = append(texts, firewall.Address(network))
	}
	if others := reach.OthersIn(state, firewall.PortRule(name), from); len(others) > 0 {
		return fmt.Sprintf("These addresses can reach SSH at port %d: %s. Others can as well, or may, because of your firewall rules: %q", port, strings.Join(texts, ", "), others)
	}
	return fmt.Sprintf("Only these addresses can reach SSH at port %d: %s", port, strings.Join(texts, ", "))
}

// nameSSHDoubts tells at the end of the first setup which rules may close SSH although another one
// opens it. If somebody is connected, checkSSHLimits has made sure that he gets in again. This is
// for whoever works at the console, and tries SSH later.
func (s *Setup) nameSSHDoubts(ctx context.Context) error {
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return err
	}
	present, err := s.rules(ctx)
	if err != nil {
		return err
	}
	for _, port := range ports {
		if rule := present.SSH(port).MayClose(); rule != "" {
			s.note(fmt.Sprintf("Your firewall rule %q may keep people from SSH at port %d. The setup leaves it as it is. If you cannot connect, run: ufw delete %s", rule, port, strings.TrimPrefix(rule, "ufw ")))
		}
	}
	return nil
}

// webLimit describes a port of the websites, one of which the panel has as well, that the firewall only opens
// for some people, or returns "".
func webLimit(present firewall.Rules, port string) string {
	what := "the websites"
	if strings.HasPrefix(port, "443/") { // the same words for both, so that a rule about both is named once
		what = "the websites and the panel"
	}
	return present.Web(port).Limit(what, port)
}

// checkSSHLimits returns why turning the firewall on, with the rules that it has, would
// keep somebody out who uses SSH at this moment, or "". The setup respects rules that
// open SSH for some addresses only, or close it for some, and those need not let in the
// one that he comes from. conf is that of sshd, whose ports count.
func (s *Setup) checkSSHLimits(ctx context.Context, conf sshd.Config) (string, error) {
	if ok, err := s.exists(ufw); err != nil || !ok {
		return "", err
	}
	present, err := s.rules(ctx)
	if err != nil {
		return "", err
	}
	ports := map[int]firewall.Access{}
	var rules []firewall.AccessRule
	for _, port := range conf.Ports() {
		ports[port] = present.SSH(port)
		rules = append(rules, ports[port].Rules...)
	}
	closes := func(r firewall.AccessRule) bool { return !r.Opens }
	if present.IPv6 && !slices.ContainsFunc(rules, func(r firewall.AccessRule) bool { return closes(r) || r.Limited() || r.Lost() }) {
		return "", nil
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	if err != nil {
		return "", err
	}
	// If the firewall is on and closes everything else, the setup changes nothing about
	// who gets in, and whoever is connected did. If it lets in everybody that no rule is
	// about, that proves nothing: the setup is going to change it.
	stays := strings.Contains(state, "Status: active\n") && !strings.Contains(state, "\nDefault: allow (incoming)")
	clients, own, err := s.sshClients()
	if err != nil {
		return "", err
	}
	for _, client := range clients {
		does := "do not let that address in"
		if client.IsLoopback() {
			continue
		}
		reaches := false
		for _, access := range ports {
			in, certain := access.LetsIn(client)
			if !certain {
				does = "may not let that address in"
			}
			reaches = reaches || in && certain || !certain && stays
		}
		if reaches {
			continue
		}
		who := fmt.Sprintf("this session comes from %s", client)
		advice := ""
		if !own {
			who = fmt.Sprintf("there is an SSH connection from %s, which may be yours", client)
			advice = " If it is not yours, run this command directly in an SSH session, without tmux or screen."
		}
		if client.Is6() && !present.IPv6 {
			return fmt.Sprintf("you could lock yourself out: %s, and /etc/default/ufw has IPV6=no, with which the firewall closes everything for IPv6. Set it to yes, or connect over IPv4.%s", who, advice), nil
		}
		add := "allow"
		if slices.ContainsFunc(rules, closes) {
			add = "prepend allow" // before the rule that keeps it out
		}
		return fmt.Sprintf("you could lock yourself out: %s, and the rules of the firewall for SSH %s: %s. To let it in, run: ufw %s from %s to any port %d proto tcp.%s",
			who, does, firewall.RuleTexts(rules), add, client, conf.Ports()[0], advice), nil
	}
	return "", nil
}

// doubtsAboutSSH returns why it is not certain that every port of SSH stays open once the
// firewall is on, for everybody or for whoever is connected, or "". It is for a firewall
// that is off, and for the rules that it has after openSSH.
func (s *Setup) doubtsAboutSSH(ctx context.Context) (string, error) {
	present, err := s.rules(ctx)
	if err != nil {
		return "", err
	}
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return "", err
	}
	clients, _, err := s.sshClients()
	if err != nil {
		return "", err
	}
	clients = slices.DeleteFunc(clients, netip.Addr.IsLoopback)
	for _, port := range ports {
		access := present.SSH(port)
		certain, rules := access.Doubts()
		if certain || len(clients) > 0 && !slices.ContainsFunc(clients, func(client netip.Addr) bool {
			in, certain := access.LetsIn(client)
			return !in || !certain
		}) {
			continue
		}
		fix := fmt.Sprintf(". If not, open the port, run: ufw allow %d/tcp", port)
		// A rule against some addresses is there for a reason, for example an attacker.
		if i := slices.IndexFunc(rules, func(r firewall.AccessRule) bool { return !r.Opens && !r.From.IsValid() }); i >= 0 {
			fix = ". If not, remove what closes it, run: ufw delete " + strings.TrimPrefix(rules[i].Text, "ufw ")
		} else if len(rules) > 0 && !slices.ContainsFunc(rules, func(r firewall.AccessRule) bool { return r.Opens }) {
			fix = ""
		}
		return fmt.Sprintf("it is not certain that SSH stays open at port %d with your firewall rules: %s. If you can log in with them, run: ufw enable%s", port, firewall.RuleTexts(rules), fix), nil
	}
	return "", nil
}

// sshClients returns the address from which the SSH session of this process comes. If
// there is none, or it cannot be told, own is false and the addresses are all that may be
// it: those of all connections to the SSH server.
func (s *Setup) sshClients() (clients []netip.Addr, own bool, err error) {
	ports, err := s.runningSSH()
	if err != nil {
		return nil, false, err
	}
	connections, err := s.connections(ports)
	if err != nil {
		return nil, false, err
	}
	// The processes of sshd above this one have the socket of the session.
	for pid := s.self; pid > 1; pid = s.parent(pid) {
		links, _ := filepath.Glob(s.at(fmt.Sprintf("/proc/%d/fd/*", pid)))
		for _, link := range links {
			target, _ := os.Readlink(link)
			if client, ok := connections[target]; ok {
				return []netip.Addr{client}, true, nil
			}
		}
	}
	for _, client := range connections {
		if !slices.Contains(clients, client) {
			clients = append(clients, client)
		}
	}
	// In tmux and screen this is the address of the connection that has started them, and
	// the one that is attached now may come from elsewhere. With mosh there is no
	// connection any more. So this is one more that may be it.
	if fields := strings.Fields(s.getenv("SSH_CONNECTION")); len(fields) > 0 {
		if client, err := netip.ParseAddr(fields[0]); err == nil {
			if client = client.Unmap().WithZone(""); !slices.Contains(clients, client) {
				clients = append(clients, client)
			}
			own = len(clients) == 1
		}
	}
	slices.SortFunc(clients, netip.Addr.Compare)
	return clients, own, nil
}

// parent returns the PID of the parent of a process, or 0.
func (s *Setup) parent(pid int) int {
	status, err := os.ReadFile(s.at(fmt.Sprintf("/proc/%d/status", pid)))
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(status)) {
		if value, ok := strings.CutPrefix(line, "PPid:"); ok {
			parent, _ := strconv.Atoi(strings.TrimSpace(value))
			return parent
		}
	}
	return 0
}

// connections returns the clients that are connected to these ports, by what the links
// in /proc/PID/fd say about the socket.
func (s *Setup) connections(ports []int) (map[string]netip.Addr, error) {
	found := map[string]netip.Addr{}
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(s.at(path))
		if errors.Is(err, os.ErrNotExist) {
			continue // no IPv6
		}
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "01" { // TCP_ESTABLISHED
				continue
			}
			_, local, _ := strings.Cut(fields[1], ":")
			port, err := strconv.ParseUint(local, 16, 16)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if !slices.Contains(ports, int(port)) {
				continue
			}
			remote, _, _ := strings.Cut(fields[2], ":")
			client, err := parseProcAddress(remote)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			found["socket:["+fields[9]+"]"] = client
		}
	}
	return found, nil
}

// parseProcAddress reads an address as the kernel prints it on the architectures that
// Debian calls amd64 and arm64: in words of four bytes, the last one first.
func parseProcAddress(text string) (netip.Addr, error) {
	data, err := hex.DecodeString(text)
	if err != nil || len(data)%4 != 0 {
		return netip.Addr{}, fmt.Errorf("%q is not an address", text)
	}
	for word := range slices.Chunk(data, 4) {
		slices.Reverse(word)
	}
	address, ok := netip.AddrFromSlice(data)
	if !ok {
		return netip.Addr{}, fmt.Errorf("%q is not an address", text)
	}
	return address.Unmap(), nil
}
