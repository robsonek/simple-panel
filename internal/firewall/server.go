package firewall

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Path is the file with what the firewall is to have. Only root reads and writes it, with changeLock.
const Path = "/etc/simple-panel/firewall.json"

// Wanted is what the firewall is to have: everybody at the ports of the websites, whoever SSH is for at the ports of sshd, the list of the
// panel, and whoever a database is open to at the port of its server.
type Wanted struct {
	SSH   []netip.Prefix // or everybody, if there is none
	Rules []api.FirewallRule

	// Databases is for whom MariaDB is open, and nobody if there is none.
	Databases []netip.Prefix `json:",omitempty"`
	// Postgres is the same for the PostgreSQL of a site, by its port, which is there only while somebody is let in.
	Postgres map[int][]netip.Prefix `json:",omitempty"`
}

// forDatabases is who gets in at the port of each server of databases that is open to somebody.
func (w Wanted) forDatabases() map[string][]netip.Prefix {
	ports := map[string][]netip.Prefix{}
	if len(w.Databases) > 0 {
		ports[api.MariaDBPort] = w.Databases
	}
	for port, networks := range w.Postgres {
		if len(networks) > 0 { // or it would be everybody
			ports[strconv.Itoa(port)] = networks
		}
	}
	return ports
}

// IsForDatabases reports whether a rule is about the port of a server of databases, which the agent looks after.
func (w Wanted) IsForDatabases(r api.FirewallRule) bool {
	_, open := w.forDatabases()[r.Port.String()]
	return r.Proto == "tcp" && (open || r.Port.String() == api.MariaDBPort)
}

// Server is the firewall of this server, for the agent and for the setup.
type Server struct {
	Root  string // which is / except in tests
	Run   sysrun.Runner
	Write func(path string, data []byte) error
	Say   func(string)
}

// Read returns what the firewall is to have. The setup writes the file, so there is only false before that, or if the file is gone. Then the
// rules of ufw tell whom SSH is for: it must not be open to everybody because of that.
func (s Server) Read() (want Wanted, there bool, err error) {
	data, err := os.ReadFile(filepath.Join(s.Root, Path))
	if errors.Is(err, fs.ErrNotExist) {
		want.SSH, err = s.limitOfSSH()
		return want, false, err
	}
	if err != nil {
		return want, false, err
	}
	if err := want.parse(data); err != nil {
		return Wanted{}, false, &sysrun.DamagedError{Path: Path, Err: err,
			Lost: "SSH stays open to those for whom it is, and your ports are closed until you choose \"Apply the rules again\" on the page Firewall"}
	}
	return want, true, nil
}

func (w *Wanted) parse(data []byte) error {
	if err := json.Unmarshal(data, w); err != nil {
		return err
	}
	return w.check()
}

// check returns what is wrong with what the file says or is to say, or nil.
func (w Wanted) check() error {
	for _, networks := range append(slices.Collect(maps.Values(w.Postgres)), w.SSH, w.Databases) {
		for _, network := range networks {
			if err := ident.CheckNetwork(network); err != nil {
				return err
			}
		}
	}
	for _, r := range w.Rules {
		if err := r.Check(); err != nil {
			return err
		}
	}
	return nil
}

// limitOfSSH returns for whom the rules of the panel let in SSH, or nothing if that is everybody or if there is none.
func (s Server) limitOfSSH() (from []netip.Prefix, err error) {
	f, err := readFiles(s.Root)
	if errors.Is(err, fs.ErrNotExist) { // the setup installs ufw
		return nil, nil
	}
	for _, l := range f.lines {
		if l.comment != sshComment || l.action != "allow" {
			continue
		}
		if l.from == "" {
			return nil, err
		}
		network, badErr := ident.ParseNetwork(l.from)
		if badErr != nil {
			return nil, badErr
		}
		from = append(from, network)
	}
	return ident.Shortest(from), err // as the page writes it
}

// save is the only one that writes the file, and never one that nobody could read.
func (s Server) save(want Wanted) error {
	if err := want.check(); err != nil {
		return fmt.Errorf("this cannot be what the firewall is to have, so nothing was saved: %w", err)
	}
	data, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		return err
	}
	return s.Write(Path, append(data, '\n'))
}

// lines returns the rules in the order in which they are added: SSH first. A port that the server itself uses is not one of the list.
func (w Wanted) lines(ssh []int, ipv6 bool) (lines []line) {
	add := func(port string, proto, comment string, from []netip.Prefix) {
		number, _ := ident.ParsePort(port) // sshd listens at it
		rules := []api.FirewallRule{{Port: number, Proto: proto}}
		if len(from) > 0 {
			rules = nil
		}
		for _, network := range from {
			rules = append(rules, api.FirewallRule{Port: number, Proto: proto, From: &network})
		}
		for _, r := range rules {
			lines = append(lines, linesOf(r, comment, ipv6)...)
		}
	}
	for _, port := range ssh {
		add(fmt.Sprint(port), "tcp", sshComment, w.SSH)
	}
	add("80", "tcp", webComment, nil)
	add("443", "tcp", webComment, nil)
	add("443", "udp", webComment, nil)
	databases := w.forDatabases()
	for _, port := range slices.Sorted(maps.Keys(databases)) {
		add(port, "tcp", dbComment, databases[port])
	}
	for _, r := range w.Rules {
		if !w.isFixed(r, ssh) {
			lines = append(lines, linesOf(r, commentOf(r.Note), ipv6)...)
		}
	}
	return lines
}

// isFixed reports whether this server itself uses a port. ssh are the ports of sshd.
func (w Wanted) isFixed(r api.FirewallRule, ssh []int) bool {
	port := r.Port.String()
	return port == "443" || w.IsForDatabases(r) || r.Proto == "tcp" && (port == "80" || slices.ContainsFunc(ssh, func(at int) bool { return fmt.Sprint(at) == port }))
}

// UnnamedError says that there is a rule of somebody else that nobody was asked about.
type UnnamedError struct{ Rules []string }

func (e *UnnamedError) Error() string {
	return "somebody has added a rule to the firewall since: " + strings.Join(e.Rules, ", ")
}

// ErrNobodyInSSH says that a list for SSH would let in nobody.
var ErrNobodyInSSH = errors.New("only addresses of IPv6 are to reach SSH, and the firewall has no rules for IPv6, so nobody would. Nothing was changed. Let in an address of IPv4 as well, or set IPV6=yes in /etc/default/ufw")

// Change has the firewall get something else. going are the rules of somebody else that go. Nothing is noted: if a change is cut off, the
// next Keep finds the new list, and the rules in going are still those of somebody else.
func (s Server) Change(ctx context.Context, want Wanted, going []string, ssh []int) error {
	f, err := readFiles(s.Root)
	if err != nil {
		return err
	}
	lines, err := want.checked(ssh, f.ipv6)
	if err != nil {
		return err
	}
	before, _, err := s.Read()
	if err != nil {
		return err
	}
	// One by hand in place of a rule of the panel is not named to anybody, see Look. If the list does not have that rule any more, it goes.
	known := adopt(f.lines, slices.Concat(lines, before.lines(ssh, f.ipv6)))
	var unnamed []string
	for i, l := range f.lines {
		switch name := l.String(); {
		case l.isOurs() || slices.Contains(going, name) || slices.Contains(unnamed, name):
		case known[i].isOurs():
			going = append(going, name)
		default:
			unnamed = append(unnamed, name)
		}
	}
	if len(unnamed) > 0 {
		return &UnnamedError{unnamed}
	}
	if err := s.save(want); err != nil {
		return err
	}
	return s.bring(ctx, want, ssh, run{going: going, asked: true, deletes: true})
}

// OpenDatabases has MariaDB and each PostgreSQL open for these and nobody else, by what ufw has now. It touches no other rule.
func (s Server) OpenDatabases(ctx context.Context, mariadb []netip.Prefix, postgres map[int][]netip.Prefix, ssh []int) error {
	want, there, err := s.Read()
	if err != nil {
		return err
	} else if !there {
		return errors.New(Path + " is missing. Run on the server: sudo simple-panel setup")
	}
	if !slices.Equal(want.Databases, mariadb) || !maps.EqualFunc(want.Postgres, postgres, slices.Equal) {
		want.Databases, want.Postgres = mariadb, postgres
		if err := s.save(want); err != nil {
			return err
		}
	}
	return s.Part(ctx, dbComment, ssh)
}

// ErrNoIPv6 is that ufw has no rules for IPv6, so nobody gets in that way, whatever is wanted.
var ErrNoIPv6 = errors.New("the firewall has no rules for IPv6")

// LetsIntoDatabases reports whether the firewall is on and refuses whatever no rule lets in, and whether these get in at the port of a server of databases.
// If a rule of somebody else could keep one of them out or let in others, or the kernel still has one about that port that is gone from the
// files, that is not known. With ErrNoIPv6, those of IPv4 get in.
func (s Server) LetsIntoDatabases(ctx context.Context, port int, networks []netip.Prefix) (on, open bool, err error) {
	if on, err = s.Closes(ctx); err != nil || !on {
		return false, false, err
	}
	f, err := readFiles(s.Root)
	if err != nil {
		return on, false, err
	}
	kernel, _, err := s.kernel(ctx, f.ipv6)
	if err != nil {
		return on, false, err
	}
	lost, left := compare(f.lines, kernel)
	wanted := (Wanted{Postgres: map[int][]netip.Prefix{port: networks}}).lines(nil, f.ipv6)
	for _, l := range slices.Concat(f.lines, left) {
		if !slices.Contains(wanted, l) && l.touches(strconv.Itoa(port), "tcp", networks) {
			return on, false, fmt.Errorf("a rule can keep them out or let in others: %s", l)
		}
	}
	for _, l := range wanted {
		if l.comment == dbComment && (!slices.Contains(f.lines, l) || slices.Contains(lost, l.inKernel()[0])) {
			return on, false, nil
		}
	}
	if !f.ipv6 && slices.ContainsFunc(networks, func(network netip.Prefix) bool { return network.Addr().Is6() }) {
		return on, false, ErrNoIPv6
	}
	return on, true, nil
}

// HasDatabases reports whether the firewall has a rule for that, or is to have one.
func (s Server) HasDatabases() (bool, error) {
	if want, _, err := s.Read(); err != nil || len(want.forDatabases()) > 0 {
		return true, err
	}
	f, err := readFiles(s.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // there is no ufw
	}
	return slices.ContainsFunc(f.lines, func(l line) bool { return l.comment == dbComment }), err
}

// Clean brings the firewall to what is wanted and to nothing else, for the setup.
func (s Server) Clean(ctx context.Context, want Wanted, ssh []int) error {
	f, err := readFiles(s.Root)
	if err != nil {
		return err
	}
	if _, err := want.checked(ssh, f.ipv6); err != nil {
		return err
	}
	if err := s.save(want); err != nil {
		return err
	}
	if on, err := s.On(ctx); err != nil {
		return err
	} else if on && !f.enabled { // ufw does not touch the kernel until it is
		s.Say("Turning on the firewall for the next start of the system as well")
		if _, err := s.ufw(ctx, "--force", "enable"); err != nil {
			return err
		}
	}
	var all []string
	for _, l := range f.lines {
		all = append(all, l.String())
	}
	return s.bring(ctx, want, ssh, run{going: all, asked: true, deletes: true})
}

// Keep adds what is missing, and deletes rules of the panel that are not wanted any more, such as for a port that SSH has left. What
// somebody else has made stays, and nothing is added where he has made another rule about the same connections: that was on purpose,
// perhaps over SSH in an emergency.
func (s Server) Keep(ctx context.Context, ssh []int) error {
	want, there, err := s.Read()
	if err != nil {
		return err
	}
	return s.bring(ctx, want, ssh, run{deletes: there}) // without the file nobody knows the list
}

// Part is Keep for the rules with one comment alone, such as those that change often. It touches no other rule. If the firewall is not as it
// should be, that is an error, and left to Keep.
func (s Server) Part(ctx context.Context, comment string, ssh []int) error {
	want, there, err := s.Read()
	if err != nil {
		return err
	}
	f, err := readFiles(s.Root)
	if err != nil {
		return err
	}
	if on, err := s.On(ctx); err != nil {
		return err
	} else if !there || len(ssh) == 0 || f.enabled != on || on && !f.refuses {
		return errors.New("the firewall is not as the panel wants it right now, so nothing was changed")
	}
	return s.bring(ctx, want, ssh, run{deletes: true, part: comment})
}

// Open only adds what is missing, for the commands of root before they refuse or change something about SSH. It deletes, loads and closes
// nothing: nobody has looked yet whether whoever runs the command would still get in.
func (s Server) Open(ctx context.Context, ssh []int) error {
	want, _, err := s.Read()
	if err != nil {
		return err
	}
	return s.bring(ctx, want, ssh, run{onlyAdds: true})
}

// checked returns the lines of what is wanted, or an error if nobody would reach SSH by them.
func (w Wanted) checked(ssh []int, ipv6 bool) ([]line, error) {
	lines := w.lines(ssh, ipv6)
	if len(ssh) > 0 && !slices.ContainsFunc(lines, func(l line) bool { return l.comment == sshComment }) {
		return nil, ErrNobodyInSSH
	}
	return lines, nil
}

// LetsIn reports whether somebody gets in at SSH by what is wanted.
func (s Server) LetsIn(want Wanted, address netip.Addr) (bool, error) {
	f, err := readFiles(s.Root)
	return (address.Is4() || f.ipv6) && (len(want.SSH) == 0 || slices.ContainsFunc(want.SSH, func(n netip.Prefix) bool { return n.Contains(address) })), err
}

// Closes reports whether the firewall is on and refuses whatever no rule is about, in its files and in the kernel.
func (s Server) Closes(ctx context.Context) (bool, error) {
	f, err := readFiles(s.Root)
	if err != nil {
		return false, err
	}
	on, err := s.On(ctx)
	if err != nil || !on || !f.refuses {
		return false, err
	}
	_, refuses, err := s.kernel(ctx, f.ipv6)
	return refuses, err
}

// run says what bring may do besides adding what is missing.
type run struct {
	going    []string // rules of somebody else that go
	asked    bool     // somebody wants this now, so another rule about the same connections is replaced
	deletes  bool
	onlyAdds bool   // see Open
	part     string // the comment of the only rules that it is about, or ""
}

// bring brings the firewall to what is wanted. It looks at what is there and goes on from that, also after a run that was cut off. At no
// moment does it keep out somebody who is wanted before and afterwards: first everything is added that is missing, the kernel is asked
// whether it has it, and only then something goes, and that is always asked again. ssh are the ports of sshd. Without any, nobody knows
// them. Then nothing goes and nothing is loaded, because that can close the way in. Any other run but that of Open ends with a policy that
// refuses whatever no rule is about. A firewall that is off gets its rules and stays off.
func (s Server) bring(ctx context.Context, want Wanted, ssh []int, may run) error {
	ctx = context.WithoutCancel(ctx) // ufw does each change in several steps
	f, err := readFiles(s.Root)
	if err != nil {
		return err
	}
	lines, err := want.checked(ssh, f.ipv6)
	if err != nil {
		return err
	}
	// A rule of the list that is not wanted because a server of databases has its port would let in others there, so it goes with these.
	databases := want.forDatabases()
	isPart := func(l line) bool {
		_, taken := databases[l.port]
		return may.part == "" || l.comment == may.part || may.part == dbComment && taken && l.proto == "tcp" && l.isOurs()
	}
	lines = slices.DeleteFunc(lines, func(l line) bool { return !isPart(l) })
	known := len(ssh) > 0
	if !known {
		may = run{part: may.part}
	}
	adopted := adopt(f.lines, lines)
	byHand := func(is func(there line) bool) bool {
		return !may.asked && slices.ContainsFunc(adopted, func(there line) bool { return !there.isOurs() && is(there) })
	}
	var needed []line // which the firewall must have before anything goes
	for _, l := range lines {
		if !byHand(func(there line) bool { return there.about() == l.about() }) { // see Keep
			needed = append(needed, l)
		}
	}
	if on, err := s.On(ctx); err != nil {
		return err
	} else if f.enabled && !on { // ufw was cut off while it loaded the rules. It adds none until the kernel has some
		if !known || may.onlyAdds {
			return nil
		}
		// If one is missing, the kernel lets in everybody until it is there.
		if err := s.load(ctx, !slices.ContainsFunc(needed, func(l line) bool { return !slices.Contains(adopted, l) })); err != nil {
			return err
		}
	}
	var made []string
	goingAway := func(l line) {
		if name := l.String(); !slices.Contains(made, name) { // it can have a second half
			made = append(made, name)
			s.Say("Removing a rule of the firewall: " + name)
		}
	}
	for _, l := range needed {
		// ufw makes the rules for IPv4 and IPv6 together, unless it is told one of them.
		half := byHand(func(there line) bool { return there.aboutBoth() == l.aboutBoth() })
		args := append(l.words(half), "comment", l.comment)
		if call := strings.Join(args, " "); slices.Contains(f.lines, l) || slices.Contains(made, call) { // one is for both kinds of addresses
			continue
		} else {
			made = append(made, call)
		}
		for _, other := range adopted {
			if !other.isOurs() && other.about() == l.about() { // ufw replaces it
				goingAway(other)
			}
		}
		if !slices.Contains(adopted, l) {
			s.Say("Opening port " + l.port + "/" + l.proto + " for " + cmp.Or(l.from, "everybody"))
		}
		if _, err := s.ufw(ctx, args...); err != nil {
			return err
		}
	}
	if !known || may.onlyAdds {
		return nil
	}
	if f, err = s.loaded(ctx, needed); err != nil {
		return err
	}
	if !f.refuses {
		s.Say("The firewall let in whatever no rule was about. Closing that")
		if err := s.load(ctx, true); err != nil {
			return err
		}
	}
	// Beside a rule of somebody else that keeps people out, one of the panel that is not wanted any more can be all that lets them in: the
	// wanted one is behind it, or was not added. Then they go together, with the next change.
	if !may.asked && may.part == "" && slices.ContainsFunc(f.lines, func(l line) bool { return l.action != "allow" }) {
		may.deletes = false
	}
	goes := func(l line) bool {
		return may.deletes && isPart(l) && !slices.Contains(lines, l) && (l.isOurs() || slices.Contains(may.going, l.String()))
	}
	// What keeps somebody out goes first, or he would be out for a moment if a rule before it lets him in.
	for _, closes := range []bool{true, false} {
		for _, l := range f.lines {
			call := strings.Join(l.words(true), " ")
			if l.closes() != closes || !goes(l) || slices.Contains(made, call) {
				continue
			}
			made = append(made, call)
			if _, err := s.loaded(ctx, needed); err != nil {
				return err
			}
			goingAway(l)
			if _, err := s.ufw(ctx, append([]string{"delete"}, l.words(true)...)...); err != nil {
				return err
			}
		}
	}
	if f, err = s.loaded(ctx, needed); err != nil {
		return err
	}
	if i := slices.IndexFunc(f.lines, goes); i >= 0 {
		return fmt.Errorf("ufw has not deleted a rule: %s", f.lines[i])
	}
	return nil
}

// loaded makes sure that the files and the kernel have some rules, and that the kernel has none that is not in the files, and the same
// policy. ufw writes its files first, and ends without an error although the kernel has refused a rule.
func (s Server) loaded(ctx context.Context, needed []line) (files, error) {
	f, differ, err := s.differ(ctx, needed)
	if err != nil || len(differ) == 0 {
		return f, err
	}
	s.Say("Loading all rules of the firewall again, because the kernel does not have what the files say")
	if err := s.load(ctx, true); err != nil {
		return f, err
	}
	if f, differ, err = s.differ(ctx, needed); err != nil || len(differ) == 0 {
		return f, err
	}
	return f, fmt.Errorf("the firewall does not have what it should have, also after loading its rules again: %s", strings.Join(differ, ", "))
}

// differ names what is only there in the files or only in the kernel. If the firewall is off, the kernel has nothing.
func (s Server) differ(ctx context.Context, needed []line) (f files, differ []string, err error) {
	if f, err = readFiles(s.Root); err != nil {
		return f, nil, err
	}
	name := func(l line) {
		if text := l.String(); !slices.Contains(differ, text) {
			differ = append(differ, text)
		}
	}
	for _, l := range needed {
		if !slices.Contains(f.lines, l) {
			name(l)
		}
	}
	on, err := s.On(ctx)
	if err != nil {
		return f, nil, err
	}
	if !on {
		if f.enabled {
			differ = append(differ, "that it is on")
		}
		return f, differ, nil
	}
	kernel, refuses, err := s.kernel(ctx, f.ipv6)
	if err != nil {
		return f, nil, err
	}
	if f.refuses && !refuses {
		differ = append(differ, "the policy for what no rule is about")
	}
	lost, left := compare(f.lines, kernel)
	for _, l := range needed {
		if slices.Contains(lost, l.inKernel()[0]) {
			name(l)
		}
	}
	for _, l := range left {
		name(l)
	}
	return f, differ, nil
}

// compare returns which rules of the files the kernel lacks, and which it has that are not in the files, as the kernel has them. A run asks
// it before each step, and the page as well, or the page could say that all is well while a run knows better.
func compare(files, kernel []line) (lost, left []line) {
	var there []line
	for _, l := range files {
		there = append(there, l.inKernel()...)
	}
	// Each as often as in the files. A rule of somebody else can be the same for the kernel, such as "allow 3000" for "allow 3000/tcp", and
	// would hide that ours is missing, or stay when it goes.
	count := func(lines []line, l line) (n int) {
		for _, other := range lines {
			if other == l {
				n++
			}
		}
		return n
	}
	for _, l := range slices.Concat(there, kernel) {
		if !slices.Contains([]string{"tcp", "udp", ""}, l.proto) { // nobody has seen how the kernel prints others
			continue
		}
		if n := count(kernel, l) - count(there, l); n < 0 && !slices.Contains(lost, l) {
			lost = append(lost, l)
		} else if n > 0 && !slices.Contains(left, l) {
			left = append(left, l)
		}
	}
	return lost, left
}

// kernel returns the rules of the kernel, and whether it refuses whatever none of them is about. While ufw loads its rules, chains are missing or
// everybody is let in for a moment. So an answer like that only counts once ufw has answered as well, which waits for the other one.
func (s Server) kernel(ctx context.Context, ipv6 bool) (lines []line, refuses bool, err error) {
	if lines, refuses, err = s.askKernel(ctx, ipv6); err == nil && refuses {
		return lines, refuses, nil
	}
	if _, unknown := s.ufw(ctx, "status"); unknown != nil {
		return lines, refuses, errors.Join(err, unknown)
	}
	return s.askKernel(ctx, ipv6)
}

func (s Server) askKernel(ctx context.Context, ipv6 bool) (lines []line, refuses bool, err error) {
	refuses = true
	for program, chain := range map[string]string{"/usr/sbin/iptables": "ufw-user-input", "/usr/sbin/ip6tables": "ufw6-user-input"} {
		if program == "/usr/sbin/ip6tables" && !ipv6 {
			continue
		}
		for _, chain := range []string{chain, "INPUT"} {
			res, err := s.Run.Run(ctx, sysrun.Cmd{Path: program, Args: []string{"-S", chain}})
			if err != nil {
				return nil, false, fmt.Errorf("%w: %s", err, strings.TrimSpace(res.Stderr))
			}
			if chain != "INPUT" {
				lines = append(lines, readKernel(res.Stdout, program == "/usr/sbin/ip6tables")...)
				continue
			}
			drops, accepts := strings.HasPrefix(res.Stdout, "-P INPUT DROP\n"), strings.HasPrefix(res.Stdout, "-P INPUT ACCEPT\n")
			if drops == accepts {
				return nil, false, fmt.Errorf("%s does not say its policy: %q", program, res.Stdout)
			}
			refuses = refuses && drops
		}
	}
	return lines, refuses, nil
}

// load sets the policy, and with that ufw loads all rules. "ufw reload" would mark the firewall for a moment as one that somebody has
// turned off, and a run that is cut off then would leave it so. Setting the policy leaves the mark: ufw is to be on, and is not.
func (s Server) load(ctx context.Context, refuse bool) error {
	policy := map[bool]string{true: "deny", false: "allow"}[refuse]
	if _, err := s.ufw(ctx, "default", policy, "incoming"); err != nil {
		if on, unknown := s.On(ctx); on || unknown != nil { // another ufw runs, for example
			return errors.Join(err, unknown)
		}
		return fmt.Errorf("the firewall is off, because it cannot load its rules: %w", err)
	}
	return nil
}

// Enable turns the firewall on, also for the next start of the system, and looks whether the kernel has everything.
func (s Server) Enable(ctx context.Context, want Wanted, ssh []int) error {
	if _, err := s.ufw(context.WithoutCancel(ctx), "--force", "enable"); err != nil {
		return err
	}
	return s.Clean(ctx, want, ssh)
}

// On reports whether the firewall is on. If the kernel has the chains of ufw, it is: "ufw status" goes by them as well. But that waits as long as
// another ufw is at work, also one that asks somebody a question, and has taken half a minute on a server with far too much to do. So it is only
// asked if a chain is missing, as while ufw loads its rules: then it has ended. An answer that says neither is an error, and not a firewall that
// is off.
func (s Server) On(ctx context.Context) (bool, error) {
	has := func(program, chain string) bool {
		_, err := s.Run.Run(ctx, sysrun.Cmd{Path: program, Args: []string{"-S", chain}})
		return err == nil
	}
	if f, err := readFiles(s.Root); err == nil && has("/usr/sbin/iptables", "ufw-user-input") && (!f.ipv6 || has("/usr/sbin/ip6tables", "ufw6-user-input")) {
		return true, nil
	}
	state, err := s.ufw(ctx, "status")
	if err != nil {
		return false, err
	}
	on, off := strings.Contains(state, "Status: active\n"), strings.Contains(state, "Status: inactive\n")
	if on == off {
		return false, fmt.Errorf("ufw does not say whether the firewall is on: %q", state)
	}
	return on, nil
}

func (s Server) ufw(ctx context.Context, args ...string) (string, error) {
	res, err := s.Run.Run(ctx, sysrun.Cmd{Path: Program, Args: args})
	if err != nil {
		return "", fmt.Errorf("ufw %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, nil
}

// State is what the firewall has.
type State struct {
	On, StaysOn   bool // now, and after the next start of the system
	Refuses, IPv6 bool

	Missing []api.FirewallRule  // what is wanted and not there, in the files or in the kernel
	Own     []api.FirewallRule  // rules of the list of the panel that are there, whether they are wanted or not
	Others  []api.FirewallOther // all that are not wanted, also from the panel, but not those in Own
	Unsure  []string            // ports that are wanted and that another rule touches, such as "3000/tcp"
	Differs []string            // rules that only the files have or only the kernel, as somebody can give them to ufw
}

// Look returns what the firewall has. It changes nothing.
func (s Server) Look(ctx context.Context, want Wanted, ssh []int) (state State, err error) {
	if state.On, err = s.On(ctx); err != nil {
		return state, err
	}
	f, err := readFiles(s.Root)
	if err != nil {
		return state, err
	}
	state.StaysOn, state.Refuses, state.IPv6 = f.enabled, f.refuses, f.ipv6
	var lost, left []line // which the kernel lacks, and which it has too many
	if state.On {
		kernel, refuses, err := s.kernel(ctx, f.ipv6)
		if err != nil {
			return state, err
		}
		state.Refuses = state.Refuses && refuses
		lost, left = compare(f.lines, kernel)
		for _, l := range slices.Concat(lost, left) {
			if name := l.String(); !slices.Contains(state.Differs, name) {
				state.Differs = append(state.Differs, name)
			}
		}
	}
	rule := func(l line) (r api.FirewallRule, ok bool) {
		if r.Port, err = ident.ParsePort(l.port); err != nil {
			return r, false
		}
		if r.Proto = l.proto; l.from != "" {
			network, err := ident.ParseNetwork(l.from)
			if err != nil {
				return r, false
			}
			r.From = &network
		}
		return r, r.Check() == nil
	}
	add := func(to *[]api.FirewallRule, l line) bool {
		r, ok := rule(l)
		if ok && !slices.ContainsFunc(*to, r.Same) {
			*to = append(*to, r)
		}
		return ok
	}
	wanted := want.lines(ssh, f.ipv6)
	there := adopt(f.lines, wanted)
	for _, l := range wanted {
		// A limit of somebody else lets in the same people.
		at := slices.IndexFunc(there, func(other line) bool { return other == l || other.action == "limit" && other.about() == l.about() })
		if at < 0 || slices.Contains(lost, there[at].inKernel()[0]) {
			add(&state.Missing, l)
		} else if strings.HasPrefix(l.comment, ownComment) {
			add(&state.Own, l)
		}
	}
	open := map[string][]netip.Prefix{}
	for _, l := range want.lines(ssh, true) { // also those of IPv6 that ufw does not make
		from, err := ident.ParseNetwork(l.from)
		if err != nil {
			from = netip.MustParsePrefix(everybody(l.ipv6))
		}
		open[l.port+"/"+l.proto] = append(open[l.port+"/"+l.proto], from)
	}
	others := append(slices.DeleteFunc(slices.Clone(there), func(l line) bool { return slices.Contains(wanted, l) }), left...)
	for _, name := range slices.Sorted(maps.Keys(open)) {
		port, proto, _ := strings.Cut(name, "/")
		networks := ident.Shortest(open[name])
		if ident.CoveredFamily(networks) != "" {
			networks = nil
		}
		if slices.ContainsFunc(others, func(l line) bool { return l.touches(port, proto, networks) }) {
			state.Unsure = append(state.Unsure, name)
		}
	}
	for _, l := range there {
		if l.isOurs() && l.comment != sshComment && l.comment != webComment && l.comment != dbComment && l.action == "allow" && l.network+l.to+l.fromPort == "" && add(&state.Own, l) || slices.Contains(wanted, l) {
			continue
		}
		if other := (api.FirewallOther{Text: l.String(), Closes: l.action != "allow"}); !slices.Contains(state.Others, other) {
			state.Others = append(state.Others, other)
		}
	}
	return state, nil
}
