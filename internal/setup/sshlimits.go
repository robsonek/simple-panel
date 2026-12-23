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

	"github.com/robsonek/simple-panel/internal/sshd"
)

// limitedRule is a rule of the firewall that lets only some people in at a port. The
// owner has chosen them, so the setup does not open the port for everybody as well.
type limitedRule struct {
	text string
	from netip.Prefix // unset if the rule depends on more than the address of the client
}

// ruleWord splits a rule. The name of an application may have spaces.
var ruleWord = regexp.MustCompile(`'[^']*'|\S+`)

// whoGetsIn looks for the rules in the output of "ufw show added" that let people in at
// a TCP port: everybody, or those of the limited rules.
func whoGetsIn(added string, port int) (everybody bool, limited []limitedRule) {
	for line := range strings.Lines(added) {
		text, _, _ := strings.Cut(strings.TrimSpace(line), " comment ")
		words := ruleWord.FindAllString(text, -1)
		if len(words) < 3 || words[0] != "ufw" || words[1] != "allow" && words[1] != "limit" {
			continue
		}
		covers, open, from, ok := parseWho(words[2:], port)
		switch {
		case !ok || !covers:
		case open:
			everybody = true
		default:
			limited = append(limited, limitedRule{text, from})
		}
	}
	return everybody, limited
}

// parseWho reads what follows the action of a rule: "22/tcp", "OpenSSH", or
// "in on eth0 from ADDRESS port PORT to ADDRESS port PORT proto tcp", of which most
// parts can be missing. It is not ok if the rule is not about connections to this
// server.
func parseWho(words []string, port int) (covers, everybody bool, from netip.Prefix, ok bool) {
	covers, everybody = true, true
	known := true // from tells everything
	at := ""      // "from" or "to", whichever came last
	for i := 0; i < len(words); i++ {
		value := ""
		if i+1 < len(words) {
			value = strings.Trim(words[i+1], "'")
		}
		switch word := words[i]; word {
		case "out":
			return false, false, from, false
		case "in", "log", "log-all":
			continue
		case "on":
			everybody, known = false, false
		case "from":
			at = word
			if value != "any" {
				everybody = false
				network, err := netip.ParsePrefix(value)
				if err != nil {
					var address netip.Addr
					if address, err = netip.ParseAddr(value); err == nil {
						network = netip.PrefixFrom(address, address.BitLen())
					}
				}
				from, known = network, known && err == nil
			}
		case "to":
			at = word
			if value != "any" {
				everybody, known = false, false
			}
		case "port", "app":
			switch {
			case at == "from":
				everybody, known = false, false
			case word == "port":
				covers = covers && hasPort(value, port)
			default:
				covers = covers && isSSHProfile(value)
			}
		case "proto":
			covers = covers && value == "tcp"
		default: // the short form
			ports, proto, _ := strings.Cut(word, "/")
			covers = covers && proto != "udp" && (hasPort(ports, port) || isSSHProfile(strings.Trim(word, "'")))
			continue
		}
		i++ // the value
	}
	if !known {
		from = netip.Prefix{}
	}
	return covers, everybody, from, true
}

// isSSHProfile reports whether an application of ufw is an SSH server. That of Debian is
// called OpenSSH.
func isSSHProfile(name string) bool { return strings.Contains(strings.ToLower(name), "ssh") }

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
	added, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return "", err
	}
	var found []string
	for _, port := range ports {
		if everybody, limited := whoGetsIn(added, port); !everybody && len(limited) > 0 {
			found = append(found, fmt.Sprintf("Only some addresses can reach SSH at port %d, because of your firewall rules: %s", port, ruleTexts(limited)))
		}
	}
	return strings.Join(found, ". "), nil
}

func ruleTexts(rules []limitedRule) string {
	var texts []string
	for _, rule := range rules {
		texts = append(texts, strconv.Quote(rule.text))
	}
	return strings.Join(texts, ", ")
}

// checkSSHLimits returns why turning the firewall on, with the rules that it has, would
// keep somebody out who uses SSH at this moment, or "". The setup respects rules that
// open SSH for some addresses only, and those need not have the one that he comes from.
func (s *Setup) checkSSHLimits(ctx context.Context) (string, error) {
	if ok, err := s.exists(ufw); err != nil || !ok {
		return "", err
	}
	added, err := s.command(ctx, ufw, "show", "added")
	if err != nil {
		return "", err
	}
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return "", nil // checkSSH reports it
	}
	var rules []limitedRule
	for _, port := range conf.Ports() {
		everybody, limited := whoGetsIn(added, port)
		if everybody || len(limited) == 0 {
			return "", nil // open for all, or about to be opened
		}
		rules = append(rules, limited...)
	}
	state, err := s.command(ctx, ufw, "status", "verbose")
	if err != nil {
		return "", err
	}
	unclear := slices.ContainsFunc(rules, func(r limitedRule) bool { return !r.from.IsValid() })
	if unclear && strings.Contains(state, "Status: active\n") {
		return "", nil // whoever is connected got in by one of these rules
	}
	clients, own, err := s.sshClients()
	if err != nil {
		return "", err
	}
	for _, client := range clients {
		if client.IsLoopback() || slices.ContainsFunc(rules, func(r limitedRule) bool { return r.from.IsValid() && r.from.Contains(client) }) {
			continue
		}
		who := fmt.Sprintf("this session comes from %s", client)
		advice := ""
		if !own {
			who = fmt.Sprintf("there is an SSH connection from %s, which may be yours", client)
			advice = " If it is not yours, run this command directly in an SSH session, without tmux or screen."
		}
		does := "do not let that address in"
		if unclear {
			does = "may not let that address in"
		}
		return fmt.Sprintf("you could lock yourself out: %s, and the rules of the firewall for SSH %s: %s. To let it in, run: ufw allow from %s to any port %d proto tcp.%s",
			who, does, ruleTexts(rules), client, conf.Ports()[0], advice), nil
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
