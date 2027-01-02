package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Whoever is in a site decides what the kernel notes about it, see network.nft.tmpl. So nothing here goes by a note, and the
// list has an end.

const (
	// noteBurst is how many notes a site can add at once. Then it is one an hour.
	noteBurst = 20
	// maxNotes is how many entries the list has at most.
	maxNotes = 100
	// startedFor is the time limit of the element whose rest tells when the kernel got the table.
	startedFor = 3650 * 24 * time.Hour

	// networkAnswers is how many questions are answered at once. nft writes the notes of all sites each time, which can be
	// some megabytes, and the agent and all that it starts have to live with MemoryMax of its unit.
	networkAnswers = 2
	// nftWait is how long nft may take for one answer altogether. The rest of api.SiteNetworkWait is for the turn.
	nftWait = 10 * time.Second
)

// errNoRules says that the kernel does not have the table, and so none of the rules.
var errNoRules = errors.New("the kernel does not have the rules any more")

const (
	rulesAgain   = "The panel makes the rules again by itself, which takes some seconds. If this stays, look at the dashboard"
	rulesRemoved = "somebody has removed the rules. " + rulesAgain
)

// siteNetwork implements api.OpSiteNetwork.
func (a *Agent) siteNetwork(client context.Context, req api.SiteRef, _ rpc.Progress) (answer api.SiteNetwork, err error) {
	turn, cancelTurn := context.WithTimeout(client, api.SiteNetworkWait-nftWait)
	defer cancelTurn()
	select {
	case a.askingNetwork <- struct{}{}:
		defer func() { <-a.askingNetwork }()
	case <-turn.Done():
		return answer, rpc.Conflict("others are asking the server about the network of sites right now. Try again in a minute")
	}
	spec, uid, err := a.createdSite(req.Domain)
	if err != nil {
		return answer, err
	}
	ctx, cancel := context.WithTimeout(client, nftWait)
	defer cancel()
	answer.Applied = spec
	if answer.Rules, answer.Problem, err = a.rulesFor(ctx, spec, uid); err != nil {
		slog.Error("cannot tell whether the rules for what a site reaches in the network are in place", "site", req.Domain.String(), "error", err)
		answer.Rules, answer.Problem = api.NetworkRulesUnknown, "it is not known whether the rules are there"
	}
	if err := a.readRefused(ctx, uid, &answer); err != nil {
		slog.Error("cannot read what a site was refused in the network", "site", req.Domain.String(), "error", err)
		answer.Since, answer.Refused, answer.More = time.Time{}, nil, false
		if errors.Is(err, errNoRules) && answer.Rules == api.NetworkRulesLoaded { // they have gone since rulesFor has looked
			answer.Rules, answer.Problem = api.NetworkRulesMissing, rulesRemoved
		}
	}
	return answer, nil
}

// readRefused adds what the kernel has noted about one user.
func (a *Agent) readRefused(ctx context.Context, uid int, answer *api.SiteNetwork) error {
	now, mine := a.now(), strconv.Itoa(uid)+" "
	elementsOf := func(set string) (elements []string, err error) {
		all, err := a.noteSet(ctx, set)
		for element := range strings.SplitSeq(all, ",") { // those of others are passed over: there can be many
			if element = strings.TrimSpace(element); strings.HasPrefix(element, mine) {
				elements = append(elements, element)
			}
		}
		return elements, err
	}
	var notes []kernelNote
	for _, set := range []string{"refused4", "refused6"} {
		elements, err := elementsOf(set)
		if err != nil {
			return err
		}
		for _, element := range elements {
			note, err := parseNote(element, now)
			if err != nil {
				return fmt.Errorf("the set %s: %w", set, err)
			}
			notes = append(notes, note)
		}
	}
	lost, err := elementsOf("lost")
	if err != nil {
		return err
	}
	own, err := a.interfaces()
	if err != nil {
		return err
	}
	answer.More = len(notes) >= noteBurst || len(lost) > 0
	addresses, port, err := reachableTarget(answer.Applied)
	if err != nil {
		return err
	}
	isTarget := func(n kernelNote) bool { // as the rules have it, so not over UDP
		return n.proto == "tcp" && strconv.Itoa(n.port) == port.String() && slices.Contains(addresses, n.address)
	}
	if answer.Refused, err = mergeNotes(notes, own, isTarget); err != nil {
		return err
	}
	if len(answer.Refused) > maxNotes {
		answer.Refused, answer.More = answer.Refused[:maxNotes], true
	}
	// Last of all: if the table has gone meanwhile, this is not there either.
	if answer.Since, err = a.startOfNotes(ctx, now); err == nil && answer.Since.IsZero() {
		err = errNoRules
	}
	return err
}

// rulesFor says whether the kernel has the rules that the panel has made, and in them this site with just these settings. While
// a site is changed, the rules can be ahead of its record.
func (a *Agent) rulesFor(ctx context.Context, spec api.SiteSpec, uid int) (rules, problem string, err error) {
	known, inPlace, _, _ := a.networkTrouble()
	if inPlace {
		known = "" // it is about the next start of the sites, see networkWarning
	}
	for range 3 {
		before, content, ok := a.tableAfterLoad(ctx)
		if !ok {
			return api.NetworkRulesUnknown, "the rules are being loaded right now", nil
		}
		// Without the lock: the repair must not wait for this.
		table, err := a.listNetwork(ctx)
		if err != nil {
			return api.NetworkRulesUnknown, "", err
		}
		if after, now, ok := a.tableAfterLoad(ctx); !ok || after != before || now != content {
			continue // they were loaded meanwhile
		}
		switch {
		case table == "":
			return api.NetworkRulesMissing, cmp.Or(known, rulesRemoved), nil
		case before == "":
			return api.NetworkRulesUnknown, cmp.Or(known, "the panel has not looked at the rules yet, because it has only just started"), nil
		case table != before:
			return api.NetworkRulesUnknown, cmp.Or(known, "somebody has changed the rules. "+rulesAgain), nil
		}
		if as, err := a.rulesHave(content, spec, uid); err != nil {
			return api.NetworkRulesUnknown, "", err
		} else if !as {
			return api.NetworkRulesUnknown, cmp.Or(known, "the rules do not have the settings of this site yet. "+rulesAgain), nil
		}
		return api.NetworkRulesLoaded, known, nil
	}
	return api.NetworkRulesUnknown, "the rules are being loaded right now", nil
}

// tableAfterLoad returns what the kernel had after the last load, or "", and the rules that were loaded. A load can take half a
// minute, so it is not waited for.
func (a *Agent) tableAfterLoad(ctx context.Context) (table, content string, ok bool) {
	for range 40 {
		if a.networkLock.TryLock() {
			defer a.networkLock.Unlock()
			return a.networkTable, a.networkContent, true
		}
		select {
		case <-ctx.Done():
			return "", "", false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "", "", false
}

// rulesHave reports whether rules have everything about a site that its settings ask for, and nothing else: its
// exceptions, the application that it forwards to, and its PostgreSQL.
func (a *Agent) rulesHave(content string, spec api.SiteSpec, uid int) (bool, error) {
	postgres, err := a.hasPostgres(spec)
	if err != nil {
		return false, err
	}
	wanted, err := a.networkFile(networkSites{all: []networkSite{{spec: spec, uid: uid, postgres: postgres}}})
	if err != nil {
		return false, err
	}
	about := func(rules string) (lines []string) {
		for line := range strings.Lines(rules) {
			line, _, _ = strings.Cut(line, " #")
			if words := strings.Fields(line); len(words) > 6 && words[0] == "add" && words[1] == "element" && words[6] == strconv.Itoa(uid) {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
		return lines
	}
	return slices.Equal(about(content), about(string(wanted.data))), nil
}

// kernelNote is an element of a set of notes.
type kernelNote struct {
	address netip.Addr
	proto   string // "tcp" or "udp"
	port    int
	first   time.Time
}

// markerElement is the element of the set started as nft writes it.
var markerElement = regexp.MustCompile(`^1 (?:timeout \S+ )?expires (\S+)$`)

// parseNFTTime reads a duration such as 6d23h59m56s980ms.
func parseNFTTime(text string) (sum time.Duration, err error) {
	wrong := fmt.Errorf("nft writes a time as %q", text)
	rest := text
	if days, hours, found := strings.Cut(text, "d"); found {
		n, err := strconv.ParseUint(days, 10, 16)
		if err != nil {
			return 0, wrong
		}
		sum, rest = time.Duration(n)*24*time.Hour, hours
		if rest == "" {
			return sum, nil
		}
	}
	left, err := time.ParseDuration(rest)
	if err != nil || left < 0 {
		return 0, wrong
	}
	return sum + left, nil
}

// noteSet has nft write a set and returns its elements, without the table none.
func (a *Agent) noteSet(ctx context.Context, set string) (elements string, err error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: nftProgram, Args: []string{"list", "set", "inet", networkTable, set}})
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && strings.Contains(exit.Stderr, "No such file or directory") {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("the set %s: %w", set, withStderr(err))
	}
	if !strings.Contains(res.Stdout, "set "+set+" {") {
		return "", fmt.Errorf("nft says about the set %s: %s", set, tail(res.Stdout))
	}
	_, elements, any := strings.Cut(res.Stdout, "elements = {")
	elements, _, whole := strings.Cut(elements, "}")
	if any && !whole {
		return "", fmt.Errorf("nft has not written all of the set %s", set)
	}
	return strings.TrimSpace(elements), nil
}

// startOfNotes returns when the kernel got the rules, or zero if it does not have them.
func (a *Agent) startOfNotes(ctx context.Context, now time.Time) (time.Time, error) {
	element, err := a.noteSet(ctx, "started")
	if err != nil || element == "" {
		return time.Time{}, err
	}
	parts := markerElement.FindStringSubmatch(element)
	if parts == nil {
		return time.Time{}, fmt.Errorf("the set started has the element %q", tail(element))
	}
	left, err := parseNFTTime(parts[1])
	return addedAt(now, startedFor, left), err
}

// addedAt is when an element was added that stays for lasting and is there for the time that is left.
func addedAt(now time.Time, lasting, left time.Duration) time.Time {
	return now.Add(min(left-lasting, 0)).UTC()
}

// parseNote reads an element of a set of notes. nft writes it as
// "20001 . 127.0.0.1 . tcp . 3000 expires 6d23h", and sometimes with "timeout 7d" before the word expires.
func parseNote(element string, now time.Time) (note kernelNote, err error) {
	words := strings.Fields(element)
	if len(words) == 11 && words[7] == "timeout" {
		words = slices.Delete(words, 7, 9)
	}
	if len(words) != 9 || words[1] != "." || words[3] != "." || words[5] != "." || words[7] != "expires" {
		return note, fmt.Errorf("the element %q", tail(element))
	}
	address, addressErr := netip.ParseAddr(words[2])
	port, portErr := strconv.ParseUint(words[6], 10, 16)
	left, leftErr := parseNFTTime(words[8])
	note = kernelNote{address: address, proto: words[4], port: int(port), first: addedAt(now, api.NetworkRefusedFor, left)}
	return note, errors.Join(addressErr, portErr, leftErr)
}

// isHere reports whether an address is one of this server, of which own are those of its interfaces.
func isHere(address netip.Addr, own []netip.Addr) bool {
	return address.IsLoopback() || address.IsUnspecified() || slices.Contains(own, address)
}

// mergeNotes makes one note of those about the same port, with the newest one first. For this server, it is the same whichever
// of its addresses it was, because an exception opens the port at all of them.
func mergeNotes(notes []kernelNote, own []netip.Addr, isTarget func(kernelNote) bool) (merged []api.NetworkNote, err error) {
	type target struct {
		address netip.Addr // the zero one for this server
		port    int
	}
	about := map[target]*api.NetworkNote{}
	for _, n := range notes {
		if n.port == 0 {
			continue // no program listens there, and it cannot be allowed
		}
		to := target{n.address, n.port}
		if isHere(n.address, own) {
			to.address = netip.Addr{}
		}
		note := about[to]
		if note == nil {
			port, err := ident.ParsePort(strconv.Itoa(n.port))
			if err != nil {
				return nil, err
			}
			note = &api.NetworkNote{First: n.first, Port: port, Target: true}
			if to.address.IsValid() {
				note.Address = &to.address
			}
			about[to] = note
		}
		note.Target = note.Target && isTarget(n)
		if n.first.Before(note.First) {
			note.First = n.first
		}
		if !slices.Contains(note.Protocols, n.proto) {
			note.Protocols = append(note.Protocols, n.proto)
			slices.Sort(note.Protocols)
		}
	}
	for _, note := range about {
		merged = append(merged, *note)
	}
	slices.SortFunc(merged, func(a, b api.NetworkNote) int {
		return cmp.Or(b.First.Compare(a.First), cmp.Compare(textOf(a.Address), textOf(b.Address)), cmp.Compare(a.Port.String(), b.Port.String()))
	})
	return merged, nil
}

func textOf[T fmt.Stringer](value *T) string {
	if value == nil {
		return ""
	}
	return (*value).String()
}
