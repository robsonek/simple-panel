package setup

import (
	"cmp"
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

// sshRule is a rule of the firewall about a port of SSH.
type sshRule struct {
	text  string
	opens bool // or it keeps people out

	from    netip.Prefix // whom it is about, unset for everybody
	unclear bool         // it depends on more than that, such as an interface
	profile bool         // it names an application, which only ufw knows the ports of
	named   bool         // it names the port, be it in a range or by an application

	// Its places among the rules for IPv4 and for IPv6, or -1. Without either, nobody
	// knows for whom it is.
	ipv4, ipv6 int
}

// lost reports whether the rule is in no file of ufw.
func (r sshRule) lost() bool { return r.ipv4 < 0 && r.ipv6 < 0 }

// limited reports whether the rule is not about everybody with its kind of address.
func (r sshRule) limited() bool { return r.from.IsValid() || r.unclear }

// ruleWord splits a rule. The name of an application may have spaces.
var ruleWord = regexp.MustCompile(`'[^']*'|\S+`)

// sshAccess is what the firewall has about a port of the SSH server.
type sshAccess struct {
	rules []sshRule
	ipv6  bool // see firewall.Stored
}

// sshRules returns the rules of the firewall that are or may be about connections to a
// TCP port of the SSH server.
func (a added) sshRules(port int) sshAccess {
	return a.rulesAbout(port, "tcp", func(r *sshRule, _, application string) bool { return r.isFor(application, port) })
}

// webRules is sshRules for a port of the panel or of the websites, given as "443/udp". Before
// the first setup has finished, a rule for some that names no port, for example for a VPN,
// is no decision about these ports.
func (a added) webRules(port string) sshAccess {
	number, proto, _ := strings.Cut(port, "/")
	n, _ := strconv.Atoi(number)
	access := a.rulesAbout(n, proto, func(_ *sshRule, text, _ string) bool {
		return slices.ContainsFunc(a.stored.Ports(text), func(ports string) bool {
			list, p, _ := strings.Cut(ports, "/")
			return (list == "any" || hasPort(list, n)) && (p == "any" || p == proto)
		})
	})
	access.rules = slices.DeleteFunc(access.rules, func(r sshRule) bool { return a.first && !r.named && r.opens && r.limited() })
	return access
}

// rulesAbout returns the rules that are or may be about connections to a port. isFor tells
// that for one that names an application.
func (a added) rulesAbout(port int, proto string, isFor func(r *sshRule, text, application string) bool) sshAccess {
	access := sshAccess{ipv6: a.stored.IPv6}
	for line := range strings.Lines(a.text) {
		text, _, _ := strings.Cut(strings.TrimSpace(line), " comment ")
		words := ruleWord.FindAllString(text, -1)
		if len(words) < 3 || words[0] != "ufw" || !slices.Contains([]string{"allow", "limit", "deny", "reject"}, words[1]) {
			continue
		}
		if r, ok := parseRule(words[2:], port, proto, func(r *sshRule, name string) bool { return isFor(r, text, name) }); ok {
			r.text, r.opens = text, words[1] == "allow" || words[1] == "limit"
			r.ipv4, r.ipv6 = a.stored.Places(text)
			access.rules = append(access.rules, r)
		}
	}
	return access
}

// of returns the rules for the addresses of a kind, in the order in which they count,
// and those of which nobody knows whether they are.
func (a sshAccess) of(ipv6 bool) (rules, lost []sshRule) {
	place := func(r sshRule) int {
		if ipv6 {
			return r.ipv6
		}
		return r.ipv4
	}
	for _, r := range a.rules {
		if r.lost() {
			lost = append(lost, r)
		} else if place(r) >= 0 {
			rules = append(rules, r)
		}
	}
	slices.SortFunc(rules, func(a, b sshRule) int { return cmp.Compare(place(a), place(b)) })
	return rules, lost
}

// parseRule reads what follows the action of a rule: "22/tcp", "OpenSSH", or
// "in on eth0 from ADDRESS port PORT to ADDRESS port PORT proto tcp", of which most
// parts can be missing. It is not ok if the rule is not about this port.
func parseRule(words []string, port int, proto string, isFor func(r *sshRule, application string) bool) (r sshRule, ok bool) {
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
			case !isFor(&r, value):
				return r, false
			}
			r.named = r.named || at != "from"
		case "proto":
			if value != proto {
				return r, false
			}
		default: // the short form
			r.named = true
			if ports, p, _ := strings.Cut(word, "/"); hasPort(ports, port) && (p == "" || p == proto) {
				continue
			}
			if !isFor(&r, strings.Trim(word, "'")) {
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

// closes reports whether the rule keeps out everybody with its kind of address.
func (r sshRule) closes() bool { return !r.opens && !r.limited() && !r.profile }

// closing returns the rule that closes the port for everybody with a kind of addresses and
// comes before any that opens it for them, or "".
func (a sshAccess) closing(ipv6 bool) string {
	rules, _ := a.of(ipv6)
	for _, r := range rules {
		if r.closes() {
			return r.text
		}
		if r.opens && !r.limited() && !r.profile {
			break
		}
	}
	return ""
}

// whoGetsIn tells whether rules open the port for everybody or only for some. The owner
// has chosen those, so the setup does not open it for everybody as well. If both are
// false, it does. That is so if the rule for one kind of addresses is missing, and for the
// application of everybody too, because nobody knows whether it has the right port.
func (a sshAccess) whoGetsIn() (everybody, some bool) {
	everybody = true
	for _, ipv6 := range []bool{false, true} {
		if ipv6 && !a.ipv6 {
			break
		}
		all, perhaps, limited := false, false, false
		rules, lost := a.of(ipv6)
		for _, r := range lost {
			limited = limited || r.opens && r.limited()
		}
		for _, r := range rules {
			if r.closes() {
				break // what comes later does not count
			}
			all = all || r.opens && !r.limited() && !r.profile
			perhaps = perhaps || r.opens && !r.limited() && r.profile
			limited = limited || r.opens && r.limited()
		}
		everybody = everybody && all
		some = some || limited && !all && !perhaps
	}
	return everybody, some
}

// letsIn reports whether a client gets in at a port with these rules once the setup is
// done. The first rule about a client counts. It is not certain if the rules depend on
// more than the address.
func (a sshAccess) letsIn(client netip.Addr) (in, certain bool) {
	if client.Is6() && !a.ipv6 {
		return false, true
	}
	rules, lost := a.of(client.Is6())
	mayOpen, mayClose := false, false
	for _, r := range lost {
		mayOpen, mayClose = mayOpen || r.opens, mayClose || !r.opens
	}
	for _, r := range rules {
		switch {
		case r.from.IsValid() && !r.from.Contains(client):
		case r.unclear || r.profile && !r.limited():
			mayOpen, mayClose = mayOpen || r.opens, mayClose || !r.opens
		case r.opens:
			return true, !mayClose
		default:
			return false, !mayOpen
		}
	}
	if everybody, some := a.whoGetsIn(); everybody || some {
		return false, !mayOpen
	}
	return true, !mayClose // the setup opens it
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
	added, err := s.added(ctx)
	if err != nil {
		return "", err
	}
	var found []string
	for _, port := range ports {
		access := added.sshRules(port)
		if _, some := access.whoGetsIn(); some {
			found = append(found, fmt.Sprintf("Only some addresses can reach SSH at port %d, because of your firewall rules: %s", port, ruleTexts(access.rules)))
		}
	}
	return strings.Join(found, ". "), nil
}

// webLimit describes a port of the panel or of the websites that the firewall only opens
// for some people, or returns "".
func (a added) webLimit(port string) string {
	access := a.webRules(port)
	if _, some := access.whoGetsIn(); !some {
		return ""
	}
	number, _, _ := strings.Cut(port, "/")
	what := "the websites"
	if number == panelPort {
		what = "the panel"
	}
	if !slices.ContainsFunc(access.rules, func(r sshRule) bool { return r.opens && r.from.IsValid() }) { // it may even be everybody
		return fmt.Sprintf("The firewall opens port %s only under conditions, because of your firewall rules: %s", number, ruleTexts(access.rules))
	}
	return fmt.Sprintf("Only some addresses can reach %s at port %s, because of your firewall rules: %s", what, number, ruleTexts(access.rules))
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
	added, err := s.added(ctx)
	if err != nil {
		return "", err
	}
	conf, err := sshd.Effective(ctx, s.run)
	if err != nil {
		return "", nil // checkSSH reports it
	}
	ports := map[int]sshAccess{}
	var rules []sshRule
	for _, port := range conf.Ports() {
		ports[port] = added.sshRules(port)
		rules = append(rules, ports[port].rules...)
	}
	closes := func(r sshRule) bool { return !r.opens }
	if added.stored.IPv6 && !slices.ContainsFunc(rules, func(r sshRule) bool { return closes(r) || r.limited() || r.lost() }) {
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
			in, certain := access.letsIn(client)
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
		if client.Is6() && !added.stored.IPv6 {
			return fmt.Sprintf("you could lock yourself out: %s, and /etc/default/ufw has IPV6=no, with which the firewall closes everything for IPv6. Set it to yes, or connect over IPv4.%s", who, advice), nil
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

// doubts reports whether everybody certainly gets in at the port with these rules as they
// are. If not, it also returns the rules that are the reason.
func (a sshAccess) doubts() (certain bool, reasons []sshRule) {
	certain = true
	for _, ipv6 := range []bool{false, true} {
		if ipv6 && !a.ipv6 {
			break
		}
		open := false
		rules, before := a.of(ipv6) // nobody knows the places of the second ones
		for _, r := range rules {
			if open = r.opens && !r.limited() && !r.profile; open {
				break // what comes later does not count
			}
			before = append(before, r)
		}
		if open { // unless one before it closes the port
			before = slices.DeleteFunc(before, func(r sshRule) bool { return r.opens })
			open = len(before) == 0
		}
		certain, reasons = certain && open, append(reasons, before...)
	}
	return certain, reasons
}

// doubtsAboutSSH returns why it is not certain that every port of SSH stays open once the
// firewall is on, for everybody or for whoever is connected, or "". It is for a firewall
// that is off, and for the rules that it has after openSSH.
func (s *Setup) doubtsAboutSSH(ctx context.Context) (string, error) {
	added, err := s.added(ctx)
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
		access := added.sshRules(port)
		certain, rules := access.doubts()
		if certain || len(clients) > 0 && !slices.ContainsFunc(clients, func(client netip.Addr) bool {
			in, certain := access.letsIn(client)
			return !in || !certain
		}) {
			continue
		}
		fix := fmt.Sprintf(". If not, open the port, run: ufw allow %d/tcp", port)
		// A rule against some addresses is there for a reason, for example an attacker.
		if i := slices.IndexFunc(rules, func(r sshRule) bool { return !r.opens && !r.from.IsValid() }); i >= 0 {
			fix = ". If not, remove what closes it, run: ufw delete " + strings.TrimPrefix(rules[i].text, "ufw ")
		} else if len(rules) > 0 && !slices.ContainsFunc(rules, func(r sshRule) bool { return r.opens }) {
			fix = ""
		}
		return fmt.Sprintf("it is not certain that SSH stays open at port %d with your firewall rules: %s. If you can log in with them, run: ufw enable%s", port, ruleTexts(rules), fix), nil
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
