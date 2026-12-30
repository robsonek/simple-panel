package firewall

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// SSHAccess is for whom SSH is to be open, at whatever port. Once SSH has moved, the rules cannot tell: some of them may be there already,
// and those at the port before may be about something else by now. So the agent and the setup keep this in a file and write it with
// changeLock. It never says who gets in: that is a question to the rules and to the kernel.
type SSHAccess struct {
	Ports []string // such as "22/tcp": those that have all of it. Any other port of SSH still has to get it

	// Without any of these, SSH is only open by rules that name no port, and so at each one. Unclear says that there is a rule for its port
	// that is about more than addresses, such as an interface. Nobody can tell from that who is to get in.
	Everybody bool        `json:",omitempty"`
	List      []SSHSender `json:",omitempty"`
	Unclear   bool        `json:",omitempty"`
}

// SSHSender is somebody who reaches SSH.
type SSHSender struct {
	From   netip.Prefix
	Action string // "allow" or "limit"
	Text   string `json:"-"` // the rule by which he does now
}

// SSHAccessPath is the file. Only root reads and writes it.
const SSHAccessPath = "/etc/simple-panel/ssh-access.json"

// ReadSSHAccess reads the file below root, which is / except in tests. A server that has none yet, or one that nobody can read as such, is
// not there.
func ReadSSHAccess(root string) (access SSHAccess, there bool, err error) {
	data, err := os.ReadFile(filepath.Join(root, SSHAccessPath))
	if errors.Is(err, fs.ErrNotExist) {
		return access, false, nil
	}
	if err != nil {
		return access, false, err
	}
	if json.Unmarshal(data, &access) != nil || slices.ContainsFunc(access.List, func(s SSHSender) bool { return !s.From.IsValid() || s.Action != "allow" && s.Action != "limit" }) {
		return SSHAccess{}, false, nil //nolint:nilerr // it counts as none
	}
	return access, true, nil
}

// Keep writes the file with write, if it says something else.
func (a SSHAccess) Keep(root string, write func(path string, data []byte) error) error {
	data, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if old, err := os.ReadFile(filepath.Join(root, SSHAccessPath)); err == nil && bytes.Equal(old, data) {
		return nil
	}
	return write(SSHAccessPath, data)
}

// Has reports whether a port has all of it.
func (a SSHAccess) Has(port string) bool { return slices.Contains(a.Ports, port) }

// Says reports whether a rule that names a port says anything.
func (a SSHAccess) Says() bool { return a.Everybody || a.Unclear || len(a.List) > 0 }

// SSHAt returns what the rules say that name one of these ports, also if they are about others besides: whoever has reached SSH by one
// still is to once SSH moves. An address counts once.
func (rules Rules) SSHAt(ports ...string) (access SSHAccess) {
	for _, port := range ports {
		at := rules.SSH(number(port))
		closed := at.Closing(false) != "" && (!rules.IPv6 || at.Closing(true) != "")
		for _, r := range rules.All {
			about := r.Match
			if about == nil {
				about = r.Unclear
			}
			if !r.Opens() || about == nil || len(about.Ports) == 0 || !r.Overlaps(PortRule(port)) {
				continue
			}
			switch {
			case r.Match == nil && slices.ContainsFunc(at.Rules, func(rule AccessRule) bool { return rule.Text == r.Text && rule.Limited() }):
				access.Unclear = true
			case r.Match == nil || r.Match.From == nil:
				access.Everybody = access.Everybody || !closed
			case !slices.ContainsFunc(access.List, func(s SSHSender) bool { return s.From == *r.Match.From }):
				access.List = append(access.List, SSHSender{*r.Match.From, r.Action, r.Text})
			}
		}
	}
	if access.Everybody {
		return SSHAccess{Everybody: true}
	}
	return access
}

// AtSSH reports who gets in at a port of SSH, also by rules that name none. See Access.WhoGetsIn.
func (rules Rules) AtSSH(port string) (everybody, some bool) {
	return rules.SSH(number(port)).WhoGetsIn()
}

// Still leaves out the ports that SSH has left, which may be for something else once it comes back. ports are those of SSH.
func (a SSHAccess) Still(ports []string) SSHAccess {
	a.Ports = slices.DeleteFunc(slices.Clone(a.Ports), func(port string) bool { return !slices.Contains(ports, port) })
	return a
}

// Renewed is what the rules say now at those of its ports that SSH still uses, so that a change with ufw counts. If they say nothing, it
// stays.
func (a SSHAccess) Renewed(rules Rules, ports []string) SSHAccess {
	a = a.Still(ports)
	if now := rules.SSHAt(a.Ports...); now.Says() || slices.ContainsFunc(a.Ports, func(port string) bool { _, some := rules.AtSSH(port); return some }) {
		now.Ports = a.Ports
		return now
	}
	return a
}

// GuessSSHAccess works it out for a server that has no file yet. If SSH has just moved, and the port before still has its rule, that one
// counts as well, and no port has all of it. It is not known if no rule about SSH says anything.
func GuessSSHAccess(rules Rules, ports []string) (access SSHAccess, known bool) {
	all := slices.Clone(ports)
	for _, r := range rules.All {
		if port := r.Rule; r.ForSSH() && !slices.Contains(ports, port.Port.String()+"/tcp") {
			all = append(all, port.Port.String()+"/tcp")
		}
	}
	access = rules.SSHAt(all...)
	if len(all) == len(ports) {
		access.Ports = slices.DeleteFunc(slices.Clone(ports), func(port string) bool { return !rules.SSHAt(port).Says() })
	}
	return access, access.Says()
}

func number(port string) int {
	n, _ := strconv.Atoi(strings.TrimSuffix(port, "/tcp"))
	return n
}

// PortRule is a rule that opens a port, given as "22/tcp", for everybody.
func PortRule(port string) api.FirewallRule {
	number, proto, _ := strings.Cut(port, "/")
	parsed, _ := ident.ParsePort(number) // the server listens at it
	return api.FirewallRule{Port: parsed, Proto: proto}
}
