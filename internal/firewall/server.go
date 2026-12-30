package firewall

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Path is the file with what the firewall is to have. Only root reads and writes it, with changeLock.
const Path = "/etc/simple-panel/firewall.json"

// Wanted is what the firewall is to have: everybody at the ports of the websites, whoever SSH is for at the ports of sshd, the list of the
// panel, and whoever a database is open to at the port of MariaDB.
type Wanted struct {
	SSH   []netip.Prefix // or everybody, if there is none
	Rules []api.FirewallRule

	// Databases is for whom MariaDB is open, and nobody if there is none.
	Databases []netip.Prefix `json:",omitempty"`

	// Due says that a change of this has begun and has not come to its end, and Going which rules of somebody else it is to delete.
	Due   bool     `json:",omitempty"`
	Going []string `json:",omitempty"`

	// Loading is true while ufw loads all rules. It turns the firewall off for that, also for the next start of the system.
	Loading bool `json:",omitempty"`
}

// Server is the firewall of this server, for the agent and for the setup.
type Server struct {
	Root  string // which is / except in tests
	Run   sysrun.Runner
	Write func(path string, data []byte) error
	Say   func(string)
}

// Read returns what the firewall is to have. The setup writes the file, so there is only false before that.
func (s Server) Read() (want Wanted, there bool, err error) {
	data, err := os.ReadFile(filepath.Join(s.Root, Path))
	if errors.Is(err, fs.ErrNotExist) {
		return want, false, nil
	}
	if err != nil {
		return want, false, err
	}
	if err := json.Unmarshal(data, &want); err != nil {
		return want, false, fmt.Errorf("%s: %w", Path, err)
	}
	for _, network := range slices.Concat(want.SSH, want.Databases) {
		if err := ident.CheckNetwork(network); err != nil {
			return want, false, fmt.Errorf("%s: %w", Path, err)
		}
	}
	for _, r := range want.Rules {
		if err := r.Check(); err != nil {
			return want, false, fmt.Errorf("%s: %w", Path, err)
		}
	}
	return want, true, nil
}

func (s Server) save(want Wanted) error {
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
	if len(w.Databases) > 0 { // or it would be everybody
		add(api.MariaDBPort, "tcp", dbComment, w.Databases)
	}
	for _, r := range w.Rules {
		if !isFixed(r, ssh) {
			lines = append(lines, linesOf(r, commentOf(r.Note), ipv6)...)
		}
	}
	return lines
}

// isFixed reports whether this server itself uses a port. ssh are the ports of sshd.
func isFixed(r api.FirewallRule, ssh []int) bool {
	port := r.Port.String()
	return port == "443" || r.Proto == "tcp" && (port == "80" || port == api.MariaDBPort || slices.ContainsFunc(ssh, func(at int) bool { return fmt.Sprint(at) == port }))
}

// UnnamedError says that there is a rule of somebody else that nobody was asked about.
type UnnamedError struct{ Rules []string }

func (e *UnnamedError) Error() string {
	return "somebody has added a rule to the firewall since: " + strings.Join(e.Rules, ", ")
}

// Change has the firewall get something else. It is noted before, so that a change that is cut off or fails is finished by the next Keep.
func (s Server) Change(ctx context.Context, want Wanted, ssh []int) error {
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
		case l.isOurs() || slices.Contains(want.Going, name) || slices.Contains(unnamed, name):
		case known[i].isOurs():
			want.Going = append(want.Going, name)
		default:
			unnamed = append(unnamed, name)
		}
	}
	if len(unnamed) > 0 {
		return &UnnamedError{unnamed}
	}
	want.Due = true
	if err := s.save(want); err != nil {
		return err
	}
	return s.bring(ctx, want, ssh, true)
}

// OpenDatabases has MariaDB open for these and nobody else. Rules of somebody else stay.
func (s Server) OpenDatabases(ctx context.Context, want Wanted, networks []netip.Prefix, ssh []int) error {
	want.Databases, want.Due = networks, true
	if err := s.save(want); err != nil {
		return err
	}
	return s.Keep(ctx, want, ssh)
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
	want.Due, want.Going = true, nil
	for _, l := range f.lines {
		if name := l.String(); !l.isOurs() && !slices.Contains(want.Going, name) {
			want.Going = append(want.Going, name)
		}
	}
	if err := s.save(want); err != nil {
		return err
	}
	return s.bring(ctx, want, ssh, true)
}

// Keep adds what is missing, and finishes a change that has not come to its end. Otherwise nothing goes, and where somebody has made
// another rule about the same connections, nothing is added: that was on purpose, perhaps over SSH in an emergency.
func (s Server) Keep(ctx context.Context, want Wanted, ssh []int) error {
	return s.bring(ctx, want, ssh, want.Due)
}

// checked returns the lines of what is wanted, or an error if nobody would reach SSH by them.
func (w Wanted) checked(ssh []int, ipv6 bool) ([]line, error) {
	lines := w.lines(ssh, ipv6)
	if len(ssh) > 0 && !slices.ContainsFunc(lines, func(l line) bool { return l.comment == sshComment }) {
		return nil, errors.New("only addresses of IPv6 are to reach SSH, and the firewall has no rules for IPv6, so nobody would. Nothing was changed. Let in an address of IPv4 as well, or set IPV6=yes in /etc/default/ufw")
	}
	return lines, nil
}

// bring brings the firewall to what is wanted. It can be repeated at any time: what is there already stays as it is. At no moment does it
// keep out somebody who is wanted before and afterwards: first everything is added that is missing, the kernel is asked whether it has it,
// and only then something goes, and that is always asked again. What goes, if deletes is true, are rules that the panel has made before,
// such as for a port that SSH has left, and those in want.Going. ssh are the ports of sshd. Without any, nobody knows them. Then nothing
// goes, whatever is due, because it can be the way in, and it stays due. A firewall that is off gets its rules and stays off.
func (s Server) bring(ctx context.Context, want Wanted, ssh []int, deletes bool) error {
	ctx = context.WithoutCancel(ctx) // ufw does each change in several steps
	deletes = deletes && len(ssh) > 0
	if want.Loading {
		if err := s.load(ctx, &want); err != nil {
			return err
		}
	}
	f, err := readFiles(s.Root)
	if err != nil {
		return err
	}
	lines, err := want.checked(ssh, f.ipv6)
	if err != nil {
		return err
	}
	adopted := adopt(f.lines, lines)
	var needed []line // which the firewall must have before anything goes
	var made []string
	goingAway := func(l line) {
		if name := l.String(); !slices.Contains(made, name) { // it can have a second half
			made = append(made, name)
			s.Say("Removing a rule of the firewall: " + name)
		}
	}
	for _, l := range lines {
		if !deletes && slices.ContainsFunc(adopted, func(there line) bool { return !there.isOurs() && there.aboutBoth() == l.aboutBoth() }) {
			continue // see Keep. ufw would change the halves for IPv4 and IPv6 together
		}
		needed = append(needed, l)
		args := append(l.words(false), "comment", l.comment)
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
	if f, err = s.loaded(ctx, &want, needed); err != nil {
		return err
	}
	if deletes && !f.refuses {
		s.Say("The firewall let in whatever no rule was about. Closing that")
		on, err := s.On(ctx)
		if err != nil {
			return err
		}
		if want.Loading = on; on { // once ufw has the policy in its files, nothing else tells that the kernel lacks it
			if err := s.save(want); err != nil {
				return err
			}
		}
		if _, err := s.ufw(ctx, "default", "deny", "incoming"); err != nil {
			return err
		}
		if on {
			if err := s.load(ctx, &want); err != nil {
				return err
			}
		}
	}
	goes := func(l line) bool {
		return deletes && !slices.Contains(lines, l) && (l.isOurs() || slices.Contains(want.Going, l.String()))
	}
	// What keeps somebody out goes first, or he would be out for a moment if a rule before it lets him in.
	for _, closes := range []bool{true, false} {
		for _, l := range f.lines {
			call := strings.Join(l.words(true), " ")
			if l.closes() != closes || !goes(l) || slices.Contains(made, call) {
				continue
			}
			made = append(made, call)
			if _, err := s.loaded(ctx, &want, needed); err != nil {
				return err
			}
			goingAway(l)
			if _, err := s.ufw(ctx, append([]string{"delete"}, l.words(true)...)...); err != nil {
				return err
			}
		}
	}
	if f, err = s.loaded(ctx, &want, needed); err != nil {
		return err
	}
	if i := slices.IndexFunc(f.lines, goes); i >= 0 {
		return fmt.Errorf("ufw has not deleted a rule: %s", f.lines[i])
	}
	if deletes && (want.Due || len(want.Going) > 0) {
		want.Due, want.Going = false, nil
		return s.save(want)
	}
	return nil
}

// loaded makes sure that the files and the kernel have some rules, and that the kernel has none that is not in the files. ufw writes its
// files first, and ends without an error although the kernel has refused a rule.
func (s Server) loaded(ctx context.Context, want *Wanted, needed []line) (files, error) {
	f, differ, err := s.differ(ctx, needed)
	if err != nil || len(differ) == 0 {
		return f, err
	}
	s.Say("Loading all rules of the firewall again, because the kernel does not have what the files say")
	if err := s.load(ctx, want); err != nil {
		return f, err
	}
	if f, differ, err = s.differ(ctx, needed); err != nil || len(differ) == 0 {
		return f, err
	}
	return f, fmt.Errorf("the firewall does not have what it should have, also after loading its rules again: %s", strings.Join(differ, ", "))
}

// differ names the rules that are only there in the files or only in the kernel. If the firewall is off, the kernel has none.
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
	if err != nil || !on {
		return f, differ, err
	}
	kernel, err := s.kernel(ctx, f.ipv6)
	if err != nil {
		return f, nil, err
	}
	var there []line
	for _, l := range f.lines {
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
	for _, l := range needed {
		if k := l.inKernel()[0]; count(kernel, k) < count(there, k) {
			name(l)
		}
	}
	for _, l := range kernel {
		if slices.Contains([]string{"tcp", "udp", ""}, l.proto) && count(kernel, l) > count(there, l) { // nobody has seen how it prints others
			name(l)
		}
	}
	return f, differ, nil
}

func (s Server) kernel(ctx context.Context, ipv6 bool) (lines []line, err error) {
	for program, chain := range map[string]string{"/usr/sbin/iptables": "ufw-user-input", "/usr/sbin/ip6tables": "ufw6-user-input"} {
		if program == "/usr/sbin/ip6tables" && !ipv6 {
			continue
		}
		res, err := s.Run.Run(ctx, sysrun.Cmd{Path: program, Args: []string{"-S", chain}})
		if err != nil {
			return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(res.Stderr))
		}
		lines = append(lines, readKernel(res.Stdout, program == "/usr/sbin/ip6tables")...)
	}
	return lines, nil
}

// load has ufw load all rules, which turns the firewall on. ufw loads all of them or none, and leaves it off if the kernel refuses one.
func (s Server) load(ctx context.Context, want *Wanted) error {
	on, err := s.On(ctx)
	if err != nil {
		return err
	}
	want.Loading = true
	if err := s.save(*want); err != nil {
		return err
	}
	if on {
		if _, err = s.ufw(ctx, "reload"); err != nil {
			if on, unknown := s.On(ctx); on || unknown != nil { // another ufw runs, for example, and the next run loads them
				return errors.Join(err, unknown)
			}
			on = false
		}
	}
	if !on {
		if _, err := s.ufw(ctx, "--force", "enable"); err != nil {
			return fmt.Errorf("the firewall is off, because it cannot load its rules. Run \"sudo ufw --force enable\" to see why: %w", err)
		}
	}
	want.Loading = false
	return s.save(*want)
}

// Enable turns the firewall on, also for the next start of the system.
func (s Server) Enable(ctx context.Context, want Wanted) error {
	return s.load(context.WithoutCancel(ctx), &want)
}

// On reports whether the firewall is on. An answer that says neither is an error, and not a firewall that is off.
func (s Server) On(ctx context.Context) (bool, error) {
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

// KeepsOut reports whether the firewall is on and refuses whatever no rule lets in.
func (s Server) KeepsOut(ctx context.Context) (bool, error) {
	on, err := s.On(ctx)
	if err != nil || !on {
		return false, err
	}
	f, err := readFiles(s.Root)
	return f.refuses, err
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
	On, Refuses, IPv6 bool

	Missing []api.FirewallRule  // what is wanted and not there, in the files or in the kernel
	Own     []api.FirewallRule  // rules of the list of the panel that are there, whether they are wanted or not
	Others  []api.FirewallOther // all that are not wanted, also from the panel, but not those in Own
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
	state.Refuses, state.IPv6 = f.refuses, f.ipv6
	var kernel []line
	if state.On {
		if kernel, err = s.kernel(ctx, f.ipv6); err != nil {
			return state, err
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
		if at < 0 || state.On && !slices.Contains(kernel, there[at].inKernel()[0]) {
			add(&state.Missing, l)
		} else if strings.HasPrefix(l.comment, ownComment) {
			add(&state.Own, l)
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
