package firewall

import (
	"cmp"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// AccessRule is a rule of the firewall about a port of this server.
type AccessRule struct {
	Text  string
	Opens bool // or it keeps people out

	From    netip.Prefix // whom it is about, unset for everybody
	Unclear bool         // it depends on more than that, such as an interface
	Profile bool         // it names an application, which only ufw knows the ports of
	Named   bool         // it names the port, be it in a range or by an application

	// Its places among the rules for IPv4 and for IPv6, or -1. Without either, nobody
	// knows for whom it is.
	IPv4, IPv6 int
}

// Lost reports whether the rule is in no file of ufw.
func (r AccessRule) Lost() bool { return r.IPv4 < 0 && r.IPv6 < 0 }

// Limited reports whether the rule is not about everybody with its kind of address.
func (r AccessRule) Limited() bool { return r.From.IsValid() || r.Unclear }

// ruleWord splits a rule. The name of an application may have spaces.
var ruleWord = regexp.MustCompile(`'[^']*'|\S+`)

// Access is what the firewall has about a port of this server: of SSH, of the websites or of
// the panel. The setup and the page of the panel both judge the rules with it.
type Access struct {
	Rules []AccessRule
	IPv6  bool // see Stored
}

// SSH returns the rules of the firewall that are or may be about connections to a
// TCP port of the SSH server.
func (rules Rules) SSH(port int) Access {
	return rules.about(port, "tcp", func(r *AccessRule, text, application string) bool {
		// One that the owner has made can have any name. ufw has written its ports into the rule.
		return r.isFor(application, port) || application != "OpenSSH" && rules.covers(text, port, "tcp")
	})
}

// covers reports whether a rule that names an application is about a port, by the files of ufw.
func (rules Rules) covers(text string, port int, proto string) bool {
	return slices.ContainsFunc(rules.stored.Ports(text), func(ports string) bool {
		list, p, _ := strings.Cut(ports, "/")
		return (list == "any" || hasPort(list, port)) && (p == "any" || p == proto)
	})
}

// Web is SSH for a port of the panel or of the websites, given as "443/udp". Before
// the first setup has finished, a rule for some that names no port, for example for a VPN,
// is no decision about these ports.
func (rules Rules) Web(port string) Access {
	number, proto, _ := strings.Cut(port, "/")
	n, _ := strconv.Atoi(number)
	access := rules.about(n, proto, func(_ *AccessRule, text, _ string) bool { return rules.covers(text, n, proto) })
	access.Rules = slices.DeleteFunc(access.Rules, func(r AccessRule) bool { return rules.First && !r.Named && r.Opens && r.Limited() })
	return access
}

// about returns the rules that are or may be about connections to a port. isFor tells
// that for one that names an application.
func (rules Rules) about(port int, proto string, isFor func(r *AccessRule, text, application string) bool) Access {
	access := Access{IPv6: rules.IPv6}
	for line := range strings.Lines(rules.text) {
		text, _, _ := strings.Cut(strings.TrimSpace(line), " comment ")
		words := ruleWord.FindAllString(text, -1)
		if len(words) < 3 || words[0] != "ufw" || !slices.Contains([]string{"allow", "limit", "deny", "reject"}, words[1]) {
			continue
		}
		if r, ok := parseRule(words[2:], port, proto, func(r *AccessRule, name string) bool { return isFor(r, text, name) }); ok {
			r.Text, r.Opens = text, words[1] == "allow" || words[1] == "limit"
			r.IPv4, r.IPv6 = rules.stored.Places(text)
			access.Rules = append(access.Rules, r)
		}
	}
	return access
}

// of returns the rules for the addresses of a kind, in the order in which they count,
// and those of which nobody knows whether they are.
func (a Access) of(ipv6 bool) (rules, lost []AccessRule) {
	place := func(r AccessRule) int {
		if ipv6 {
			return r.IPv6
		}
		return r.IPv4
	}
	for _, r := range a.Rules {
		if r.Lost() {
			lost = append(lost, r)
		} else if place(r) >= 0 {
			rules = append(rules, r)
		}
	}
	slices.SortFunc(rules, func(a, b AccessRule) int { return cmp.Compare(place(a), place(b)) })
	return rules, lost
}

// parseRule reads what follows the action of a rule: "22/tcp", "OpenSSH", or
// "in on eth0 from ADDRESS port PORT to ADDRESS port PORT proto tcp", of which most
// parts can be missing. It is not ok if the rule is not about this port.
func parseRule(words []string, port int, proto string, isFor func(r *AccessRule, application string) bool) (r AccessRule, ok bool) {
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
			r.Unclear = true
		case "from":
			at = word
			if value != "any" {
				network, err := parseNetwork(value)
				r.From, r.Unclear = network, r.Unclear || err != nil
			}
		case "to":
			at = word
			r.Unclear = r.Unclear || value != "any"
		case "port", "app":
			switch {
			case at == "from":
				r.Unclear = true
			case word == "port":
				if !hasPort(value, port) {
					return r, false
				}
			case !isFor(&r, value):
				return r, false
			}
			r.Named = r.Named || at != "from"
		case "proto":
			if value != proto {
				return r, false
			}
		default: // the short form
			r.Named = true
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
func (r *AccessRule) isFor(application string, port int) bool {
	r.Profile = true
	if application == "OpenSSH" {
		return port == 22
	}
	r.Unclear = r.Unclear || r.From.IsValid()
	return strings.Contains(strings.ToLower(application), "ssh")
}

func parseNetwork(text string) (netip.Prefix, error) {
	if address, err := netip.ParseAddr(text); err == nil {
		return netip.PrefixFrom(address, address.BitLen()), nil
	}
	return netip.ParsePrefix(text)
}

// Closes reports whether the rule keeps out everybody with its kind of address.
func (r AccessRule) Closes() bool { return !r.Opens && !r.Limited() && !r.Profile }

// Closing returns the rule that closes the port for everybody with a kind of addresses and
// comes before any that opens it for them, or "".
func (a Access) Closing(ipv6 bool) string {
	rules, _ := a.of(ipv6)
	for _, r := range rules {
		if r.Closes() {
			return r.Text
		}
		if r.Opens && !r.Limited() && !r.Profile {
			break
		}
	}
	return ""
}

// WhoGetsIn tells whether rules open the port for everybody or only for some. The owner
// has chosen those, so the setup does not open it for everybody as well. If both are
// false, it does. That is so if the rule for one kind of addresses is missing, and for the
// application of everybody too, because nobody knows whether it has the right port.
func (a Access) WhoGetsIn() (everybody, some bool) {
	everybody = true
	for _, ipv6 := range []bool{false, true} {
		if ipv6 && !a.IPv6 {
			break
		}
		all, perhaps, limited := false, false, false
		rules, lost := a.of(ipv6)
		for _, r := range lost {
			limited = limited || r.Opens && r.Limited()
		}
		for _, r := range rules {
			if r.Closes() {
				break // what comes later does not count
			}
			all = all || r.Opens && !r.Limited() && !r.Profile
			perhaps = perhaps || r.Opens && !r.Limited() && r.Profile
			limited = limited || r.Opens && r.Limited()
		}
		everybody = everybody && all
		some = some || limited && !all && !perhaps
	}
	return everybody, some
}

// Limit describes a port, given as "443/tcp", that is only open for some, or returns "". what
// is behind it.
func (a Access) Limit(what, port string) string {
	if _, some := a.WhoGetsIn(); !some {
		return ""
	}
	number, _, _ := strings.Cut(port, "/")
	if !slices.ContainsFunc(a.Rules, func(r AccessRule) bool { return r.Opens && r.From.IsValid() }) { // it may even be everybody
		return fmt.Sprintf("The firewall opens port %s only under conditions, because of your firewall rules: %s", number, RuleTexts(a.Rules))
	}
	return fmt.Sprintf("Only some addresses can reach %s at port %s, because of your firewall rules: %s", what, number, RuleTexts(a.Rules))
}

// RuleTexts lists rules for people.
func RuleTexts(rules []AccessRule) string {
	var texts []string
	for _, rule := range rules {
		if text := strconv.Quote(rule.Text); !slices.Contains(texts, text) {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, ", ")
}

// LetsIn reports whether a client gets in at a port with these rules once the setup is
// done. The first rule about a client counts. It is not certain if the rules depend on
// more than the address.
func (a Access) LetsIn(client netip.Addr) (in, certain bool) {
	if client.Is6() && !a.IPv6 {
		return false, true
	}
	rules, lost := a.of(client.Is6())
	mayOpen, mayClose := false, false
	for _, r := range lost {
		mayOpen, mayClose = mayOpen || r.Opens, mayClose || !r.Opens
	}
	for _, r := range rules {
		switch {
		case r.From.IsValid() && !r.From.Contains(client):
		case r.Unclear || r.Profile && !r.Limited():
			mayOpen, mayClose = mayOpen || r.Opens, mayClose || !r.Opens
		case r.Opens:
			return true, !mayClose
		default:
			return false, !mayOpen
		}
	}
	if everybody, some := a.WhoGetsIn(); everybody || some {
		return false, !mayOpen
	}
	return true, !mayClose // the setup opens it
}

// Doubts reports whether everybody certainly gets in at the port with these rules as they
// are. If not, it also returns the rules that are the reason.
func (a Access) Doubts() (certain bool, reasons []AccessRule) {
	certain = true
	for _, ipv6 := range []bool{false, true} {
		if ipv6 && !a.IPv6 {
			break
		}
		open := false
		rules, before := a.of(ipv6) // nobody knows the places of the second ones
		for _, r := range rules {
			if open = r.Opens && !r.Limited() && !r.Profile; open {
				break // what comes later does not count
			}
			before = append(before, r)
		}
		if open { // unless one before it closes the port
			before = slices.DeleteFunc(before, func(r AccessRule) bool { return r.Opens })
			open = len(before) == 0
		}
		certain, reasons = certain && open, append(reasons, before...)
	}
	return certain, reasons
}

// MayClose returns a rule that may keep out people although everybody gets in with the
// others, for example one for an interface, or "". One that names whom it keeps out raises no
// doubt about the rest.
func (a Access) MayClose() string {
	certain, reasons := a.Doubts()
	if i := slices.IndexFunc(reasons, func(r AccessRule) bool { return !r.Opens && !r.From.IsValid() }); !certain && i >= 0 {
		return reasons[i].Text
	}
	return ""
}

// SSHList returns the rules with SSHComment, one for each address, if they let only some reach SSH. If one of them is for
// everybody, or there are none, it returns nothing.
func (rules Rules) SSHList() (list []Rule) {
	for _, r := range rules.All {
		if r.Comment != SSHComment || !r.Opens() || r.Rule == nil || r.Rule.Proto != "tcp" {
			continue
		}
		if r.Rule.From == nil {
			return nil
		}
		if !slices.ContainsFunc(list, func(other Rule) bool { return *other.Rule.From == *r.Rule.From }) {
			list = append(list, r)
		}
	}
	return list
}

// SSHLimit is Limit for a port of SSH. If all rules about it have SSHComment, it names the addresses and not the rules.
func (rules Rules) SSHLimit(port int) string {
	access := rules.SSH(port)
	limit := access.Limit("SSH", strconv.Itoa(port)+"/tcp")
	var from []string
	for _, r := range access.Rules {
		if !slices.ContainsFunc(rules.All, func(made Rule) bool {
			return made.Text == r.Text && made.Comment == SSHComment && made.Opens() && made.Rule != nil && made.Rule.From != nil
		}) {
			return limit
		}
		if address := addressOf(r.From); !slices.Contains(from, address) {
			from = append(from, address)
		}
	}
	if limit == "" {
		return ""
	}
	return fmt.Sprintf("Only these addresses can reach SSH at port %d: %s", port, strings.Join(from, ", "))
}

// addressOf writes a network as ufw does: a single address without its length.
func addressOf(network netip.Prefix) string {
	if network.IsSingleIP() {
		return network.Addr().String()
	}
	return network.String()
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

// general is a rule for a port that is about nobody in particular.
var general = regexp.MustCompile(`^ufw (allow|limit|deny|reject)(?: (?:log|log-all))? ([\d,:]+)(?:/(tcp|udp))?$`)

// PortState is what the general rules say about a port.
type PortState struct {
	Open bool // for everybody

	// Closing is a rule that keeps out everybody with an address of this kind, see
	// Access.Closing.
	Closing, Kind string

	// Missing are the kinds of addresses for which no rule is about the port, as ufw calls
	// all of them.
	Missing []string

	// like is the action of a rule for exactly this port that is there for one kind only,
	// with its log and its comment.
	like []string
	note string
}

// Port looks at the rules for a port, given as "22/tcp". ufw replaces a rule by a new one
// for the same port, even if that says the opposite or has no limit, so the setup must
// know what is there.
func (rules Rules) Port(port string) PortState {
	number, proto, _ := strings.Cut(port, "/")
	n, err := strconv.Atoi(number)
	state := PortState{Open: err == nil}
	access := rules.Web(port) // which is exact for the ports of SSH as well
	for i, kind := range []string{"IPv4", "IPv6"} {
		all := []string{"0.0.0.0/0", "::/0"}[i]
		if i == 1 && !rules.IPv6 {
			break
		}
		first, found := len(rules.text), false
		var opens bool
		for line := range strings.Lines(rules.text) {
			text, note, _ := strings.Cut(strings.TrimSpace(line), " comment ")
			m := general.FindStringSubmatch(text)
			if m == nil || !hasPort(m[2], n) || m[3] != "" && m[3] != proto {
				continue
			}
			ipv4, ipv6 := rules.stored.Places(text)
			place := []int{ipv4, ipv6}[i]
			if place < 0 || place > first {
				continue
			}
			first, found = place, true
			opens = m[1] == "allow" || m[1] == "limit"
			if opens && m[2]+"/"+m[3] == port {
				words := strings.Fields(text)
				state.like, state.note = words[1:len(words)-1], strings.Trim(note, "'")
			}
		}
		closing := access.Closing(i == 1)
		state.Open = state.Open && found && opens && closing == ""
		if !found {
			state.Missing = append(state.Missing, all)
		}
		if closing != "" && state.Closing == "" {
			state.Closing, state.Kind = closing, kind
		}
	}
	return state
}

// Opening returns the arguments for ufw that open the port, with the comment of the setup
// unless there is a rule like it. If only one kind of addresses is missing, the rule is
// about that one alone: ufw would replace a rule of the owner for the other kind, even one
// that has no effect behind others.
func (rules Rules) Opening(state PortState, port, note string) []string {
	number, proto, _ := strings.Cut(port, "/")
	action := []string{"allow"}
	if state.like != nil {
		action, note = state.like, state.note
	}
	args := append(slices.Clone(action), port)
	if len(state.Missing) == 1 && rules.IPv6 {
		args = append(slices.Clone(action), "proto", proto, "from", state.Missing[0], "to", "any", "port", number)
	}
	if note != "" {
		args = append(args, "comment", note)
	}
	return args
}

// Has reports whether nothing is to be done about a port, given as "22/tcp", because
// everybody gets in, or because the owner has chosen to let in only some addresses, which
// must not become everybody.
func (rules Rules) Has(ssh bool, port string) bool {
	if rules.Port(port).Open {
		return true
	}
	if !ssh {
		everybody, some := rules.Web(port).WhoGetsIn()
		if port == "443/udp" && !everybody && !some { // the same websites, over HTTP/3
			_, some = rules.Web("443/tcp").WhoGetsIn()
		}
		return everybody || some
	}
	number, _, _ := strings.Cut(port, "/")
	n, err := strconv.Atoi(number)
	everybody, some := rules.SSH(n).WhoGetsIn()
	return err == nil && (everybody || some)
}
