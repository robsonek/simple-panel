package setup

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// sshRule is a rule of the firewall about a port of SSH.
type sshRule struct {
	text  string
	opens bool // or it keeps people out

	from     netip.Prefix // whom it is about, unset for everybody
	unclear  bool         // it depends on more than that, such as an interface
	profile  bool         // it names an application, which only ufw knows the ports of
	onlyIPv6 bool         // see api.FirewallEntry
}

// limited reports whether the rule is not about everybody.
func (r sshRule) limited() bool { return r.from.IsValid() || r.unclear }

// partly reports whether the rule may leave out some connections of those that it is
// about.
func (r sshRule) partly() bool { return r.profile || r.onlyIPv6 }

// ruleWord splits a rule. The name of an application may have spaces.
var ruleWord = regexp.MustCompile(`'[^']*'|\S+`)

// sshRules returns the rules that are or may be about connections to a TCP port of the
// SSH server. Unlike those of api.FirewallMatch they know the applications.
func sshRules(added firewall.Rules, port int) []sshRule {
	var rules []sshRule
	for _, rule := range added {
		if r, ok := parseSSHRule(ruleWord.FindAllString(rule.Text, -1)[2:], port); ok {
			r.text, r.opens, r.onlyIPv6 = rule.Text, rule.Opens(), rule.IPv6
			rules = append(rules, r)
		}
	}
	return rules
}

// parseSSHRule reads what follows the action of a rule: "22/tcp", "OpenSSH", or
// "in on eth0 from ADDRESS port PORT to ADDRESS port PORT proto tcp", of which most
// parts can be missing. It is not ok if the rule is not about this port.
func parseSSHRule(words []string, port int) (r sshRule, ok bool) {
	at := "" // "from" or "to", whichever came last
	for i := 0; i < len(words); i++ {
		value := ""
		if i+1 < len(words) {
			value = strings.Trim(words[i+1], "'")
		}
		switch word := words[i]; word {
		case "out":
			return r, false
		case "in", "log", "log-all":
			continue
		case "on":
			r.unclear = true
		case "from":
			at = word
			if value != "any" {
				network, err := parseNetwork(value)
				r.from, r.unclear = network, r.unclear || err != nil
			}
		case "to":
			at = word
			r.unclear = r.unclear || value != "any"
		case "port", "app":
			switch {
			case at == "from":
				r.unclear = true
			case word == "port":
				if !hasPort(value, port) {
					return r, false
				}
			case !r.isFor(value, port):
				return r, false
			}
		case "proto":
			if value != "tcp" {
				return r, false
			}
		default: // the short form
			if ports, proto, _ := strings.Cut(word, "/"); hasPort(ports, port) && proto != "udp" {
				continue
			}
			if !r.isFor(strings.Trim(word, "'"), port) {
				return r, false
			}
			continue
		}
		i++ // the value
	}
	return r, true
}

// isFor notes that the rule names an application, and reports whether that may be an SSH
// server at this port. The one of Debian is OpenSSH, at port 22.
func (r *sshRule) isFor(application string, port int) bool {
	r.profile = true
	if application == "OpenSSH" {
		return port == 22
	}
	r.unclear = r.unclear || r.from.IsValid()
	return strings.Contains(strings.ToLower(application), "ssh")
}

func parseNetwork(text string) (netip.Prefix, error) {
	if address, err := netip.ParseAddr(text); err == nil {
		return netip.PrefixFrom(address, address.BitLen()), nil
	}
	return netip.ParsePrefix(text)
}

// whoGetsIn tells whether rules open the port for everybody or only for some. The owner
// has chosen those, so the setup does not open it for everybody as well. If both are
// false, it does. That is so for the application of everybody too, because nobody knows
// whether it has the right port. What comes after a rule that closes the port for
// everybody does not count.
func whoGetsIn(rules []sshRule) (everybody, some bool) {
	wide := false
	for _, r := range rules {
		switch {
		case !r.opens && (r.limited() || r.partly()):
		case !r.opens:
			return everybody, some && !everybody && !wide
		case r.limited():
			some = true
		case r.partly():
			wide = true
		default:
			everybody = true
		}
	}
	return everybody, some && !everybody && !wide
}

// letsIn reports whether a client gets in at a port with these rules once the setup is
// done. The first rule about a client counts. It is not certain if the rules depend on
// more than the address, or if nobody knows which is the first: see api.FirewallEntry.
func letsIn(rules []sshRule, client netip.Addr) (in, certain bool) {
	var first *sshRule
	mayOpen, mayClose := false, false
	for _, onlyIPv6 := range []bool{false, true} {
		if onlyIPv6 && client.Is4() {
			break
		}
		i := slices.IndexFunc(rules, func(r sshRule) bool {
			if r.onlyIPv6 != onlyIPv6 || r.from.IsValid() && !r.from.Contains(client) {
				return false
			}
			if r.unclear || r.profile && !r.limited() {
				mayOpen, mayClose = mayOpen || r.opens, mayClose || !r.opens
				return false
			}
			return true
		})
		if i < 0 {
			continue
		}
		if first != nil && first.opens != rules[i].opens {
			return false, false
		}
		first = &rules[i]
	}
	_, some := whoGetsIn(rules)
	if first != nil && first.opens || first == nil && !some {
		return true, !mayClose
	}
	return false, !mayOpen
}

// hasPort reports whether a list such as "80,443,3000:3010" has a port.
func hasPort(list string, port int) bool {
	for part := range strings.SplitSeq(list, ",") {
		first, last, isRange := strings.Cut(part, ":")
		if !isRange {
			last = first
		}
		a, errFirst := strconv.Atoi(first)
		b, errLast := strconv.Atoi(last)
		if errFirst == nil && errLast == nil && a <= port && port <= b {
			return true
		}
	}
	return false
}

// sshLimits describes the ports of SSH that the firewall only opens for some people, or
// returns "".
func (s *Setup) sshLimits(ctx context.Context) (string, error) {
	ports, err := s.sshPorts(ctx)
	if err != nil {
		return "", err
	}
	added, err := s.rules(ctx)
	if err != nil {
		return "", err
	}
	var found []string
	for _, port := range ports {
		rules := sshRules(added, port)
		if _, some := whoGetsIn(rules); some {
			found = append(found, fmt.Sprintf("Only some addresses can reach SSH at port %d, because of your firewall rules: %s", port, ruleTexts(rules)))
		}
	}
	return strings.Join(found, ". "), nil
}

func ruleTexts(rules []sshRule) string {
	var texts []string
	for _, rule := range rules {
		if text := strconv.Quote(rule.text); !slices.Contains(texts, text) {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, ", ")
}

// checkSSHLimits returns why turning the firewall on, with the rules that it has, would
// keep somebody out who uses SSH at this moment, or "". The setup respects rules that
// open SSH for some addresses only, or close it for some, and those need not let in the
// one that he comes from.
func (s *Setup) checkSSHLimits(ctx context.Context) (string, error) {
	if ok, err := s.exists(ufw); err != nil || !ok {
		return "", err
	}
	added, err := s.rules(ctx)
	if err != nil {
		return "", err
	}
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return "", nil // checkSSH reports it
	}
	ports := map[int][]sshRule{}
	var rules []sshRule
	for _, port := range conf.Ports() {
		ports[port] = sshRules(added, port)
		rules = append(rules, ports[port]...)
	}
	closes := func(r sshRule) bool { return !r.opens }
	if !slices.ContainsFunc(rules, func(r sshRule) bool { return closes(r) || r.limited() }) {
		return "", nil
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	if err != nil {
		return "", err
	}
	active := strings.Contains(state, "Status: active\n")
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
		for _, rules := range ports {
			in, certain := letsIn(rules, client)
			if !certain {
				does = "may not let that address in"
			}
			// If the firewall is on already, whoever is connected got in.
			reaches = reaches || in && certain || !certain && active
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
		add := "allow"
		if slices.ContainsFunc(rules, closes) {
			add = "prepend allow" // before the rule that keeps it out
		}
		return fmt.Sprintf("you could lock yourself out: %s, and the rules of the firewall for SSH %s: %s. To let it in, run: ufw %s from %s to any port %d proto tcp.%s",
			who, does, ruleTexts(rules), add, client, conf.Ports()[0], advice), nil
	}
	return "", nil
}

// sshClients returns the address from which the SSH session of this process comes. If
// there is none, or it cannot be told, own is false and the addresses are those of all
// connections to the SSH server.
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
	if fields := strings.Fields(s.getenv("SSH_CONNECTION")); len(fields) > 0 {
		if client, err := netip.ParseAddr(fields[0]); err == nil {
			return []netip.Addr{client.Unmap().WithZone("")}, true, nil
		}
	}
	for _, client := range connections {
		if !slices.Contains(clients, client) {
			clients = append(clients, client)
		}
	}
	slices.SortFunc(clients, netip.Addr.Compare)
	return clients, false, nil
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
