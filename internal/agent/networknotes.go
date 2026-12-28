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

// Whoever is in a site decides what the kernel notes about it, see network.nft.tmpl. So nothing here goes by a note alone,
// each list has an end, and what is not known about a port takes away the button for it.

const (
	// noteBurst and helperBurst are how many notes a site can add at once. Then it is one an hour.
	noteBurst, helperBurst = 20, 5
	// startedFor is the time limit of the element whose rest tells when the kernel got the table.
	startedFor = 3650 * 24 * time.Hour

	// networkAnswers is how many questions are answered at once. nft writes the notes of all sites each time, which can be
	// some megabytes, and the agent and all that it starts have to live with MemoryMax of its unit.
	networkAnswers = 2
	// networkTurn is how long somebody waits for one of these places. The rest of api.SiteNetworkWait is for his own answer:
	// otherwise a program would seem not to answer that has not had the time.
	networkTurn = api.SiteNetworkWait - nftWait - noteLookups - sshPortsWait - chainsWait - listenersWait
	// nftWait is how long nft may take for one answer altogether.
	nftWait = 10 * time.Second
)

// siteNetwork implements api.OpSiteNetwork.
func (a *Agent) siteNetwork(client context.Context, req api.NetworkQuery, _ rpc.Progress) (api.SiteNetwork, error) {
	var answer api.SiteNetwork
	if err := req.Check(); err != nil {
		return answer, rpc.Invalid(err.Error())
	}
	ctx, cancel := context.WithTimeout(client, api.SiteNetworkWait)
	defer cancel()
	turn, cancelTurn := context.WithTimeout(ctx, networkTurn)
	defer cancelTurn()
	select {
	case a.askingNetwork <- struct{}{}:
		defer func() { <-a.askingNetwork }()
	case <-turn.Done():
		return answer, rpc.Conflict("others are asking the server about the network of sites right now. Try again in a minute")
	}
	spec, noted, err := a.settledNetwork(ctx, req.Site, &answer)
	if err != nil {
		return answer, err
	}

	place := a.whereabouts()
	sorting, err := a.sorting(spec, place)
	if err != nil {
		return answer, err
	}
	if answer.Reached, err = sorting.lists(noted.reached, true, noted.lost); err != nil {
		return answer, err
	}
	if answer.Refused, err = sorting.lists(noted.refused, false, noted.lost); err != nil {
		return answer, err
	}

	asked := networkAsked{site: req.Site, ports: slices.Concat(spec.Network.Ports, req.Ports), networks: slices.Concat(spec.Network.Networks, req.Networks)}
	lists := []*api.NetworkNotes{&answer.Reached, &answer.Refused}
	var others networkAsked // what the notes are about
	for _, list := range lists {
		for _, note := range slices.Concat(list.Here, list.Helpers, list.Away) {
			switch {
			case note.Port == nil:
			case note.Address == nil:
				others.ports = append(others.ports, *note.Port)
			default:
				others.networks = append(others.networks, accessOf(note))
			}
		}
	}
	uses := a.usesOf(ctx, place, asked, others)
	answer.Unknown = uses.unknown
	answer.Ports, answer.Networks = uses.tell(asked)
	for _, list := range lists {
		for _, notes := range [][]api.NetworkNote{list.Here, list.Helpers, list.Away} {
			for i := range notes {
				uses.describe(&notes[i], req.Site)
			}
		}
	}
	return answer, nil
}

// accessOf is the exception that a note about a network asks for. It has no port for a ping.
func accessOf(note api.NetworkNote) api.NetworkAccess {
	return api.NetworkAccess{Network: netip.PrefixFrom(*note.Address, note.Address.BitLen()), Port: note.Port}
}

// settledNetwork reads the settings of a site and what the kernel has about it, and both again if the settings have changed
// meanwhile: otherwise the exceptions of one moment would be said to be in the rules of another.
func (a *Agent) settledNetwork(ctx context.Context, site ident.Domain, answer *api.SiteNetwork) (spec api.SiteSpec, noted siteNotes, err error) {
	limited, cancel := context.WithTimeout(ctx, nftWait)
	defer cancel()
	spec, uid, err := a.createdSite(site)
	for range 3 {
		if err != nil {
			return spec, noted, err
		}
		*answer = api.SiteNetwork{Network: spec.Network, Target: spec.Proxy, Disabled: !spec.Enabled}
		noted = a.askKernel(ctx, limited, spec, uid, answer)
		before := spec.Fingerprint()
		if spec, uid, err = a.createdSite(site); err == nil && spec.Fingerprint() == before {
			return spec, noted, nil
		}
	}
	answer.Network, answer.Target, answer.Disabled = spec.Network, spec.Proxy, !spec.Enabled
	answer.Rules, answer.Problem = api.NetworkRulesUnknown, "the settings of the site are being changed right now"
	return spec, noted, err
}

// askKernel has nft say everything that is needed of it, until limited ends. What it does not say, the answer names, and
// everything else in the answer does not depend on it.
func (a *Agent) askKernel(ctx, limited context.Context, spec api.SiteSpec, uid int, answer *api.SiteNetwork) siteNotes {
	unknown := func(what string, err error) {
		if ctx.Err() == nil { // otherwise nobody is there any more who has asked
			slog.Error("not everything is known about what a site reaches in the network", "site", spec.Domain.String(), "problem", what, "error", err)
		}
		if limited.Err() != nil {
			what = "nft, which knows the rules and what they have noted, does not answer"
		}
		answer.Rules, answer.Problem = api.NetworkRulesUnknown, cmp.Or(answer.Problem, what)
	}
	var err error
	if answer.Rules, answer.Problem, err = a.rulesFor(limited, spec, uid); err != nil {
		unknown("it is not known whether the rules are there", err)
	}
	noted, err := a.allNotes(limited, uid)
	const lost = "what the kernel has noted about the site cannot be read, so the lists are empty"
	switch {
	case err != nil:
		unknown(lost, err)
		return siteNotes{}
	case noted.since.IsZero() && answer.Rules == api.NetworkRulesLoaded: // somebody has removed the table since
		unknown(lost, errors.New("the kernel does not have the rules any more"))
		return siteNotes{}
	case noted.left > 0:
		answer.Problem = cmp.Or(answer.Problem, fmt.Sprintf("%s of the kernel about the site cannot be read and %s missing in the lists", counted(noted.left, "note"), map[bool]string{true: "is", false: "are"}[noted.left == 1]))
	}
	answer.Since = noted.since
	return noted
}

// rulesFor says whether the kernel has the rules that the panel has made, and in them this site with just these settings. While
// a site is changed, the rules can be ahead of its record.
func (a *Agent) rulesFor(ctx context.Context, spec api.SiteSpec, uid int) (rules, problem string, err error) {
	known, inPlace, _, _ := a.networkTrouble()
	if inPlace {
		known = "" // it is about the next start of closed sites, see networkWarning
	}
	const again = "The panel makes the rules again by itself, which takes some seconds. If this stays, look at the dashboard"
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
			return api.NetworkRulesMissing, cmp.Or(known, "somebody has removed the rules. "+again), nil
		case before == "":
			return api.NetworkRulesUnknown, cmp.Or(known, "the panel has not looked at the rules yet, because it has only just started"), nil
		case table != before:
			return api.NetworkRulesUnknown, cmp.Or(known, "somebody has changed the rules. "+again), nil
		}
		if as, err := a.rulesHave(content, spec, uid); err != nil {
			return api.NetworkRulesUnknown, "", err
		} else if !as {
			return api.NetworkRulesUnknown, cmp.Or(known, "the rules do not have the settings of this site yet. "+again), nil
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

// rulesHave reports whether rules have everything about a site that its settings ask for, and nothing else: whether it is open,
// its exceptions, and the application that it forwards to.
func (a *Agent) rulesHave(content string, spec api.SiteSpec, uid int) (bool, error) {
	alone := networkSites{open: []networkSite{{spec: spec, uid: uid}}}
	if spec.Network.Closed {
		alone = networkSites{closed: alone.open}
	}
	wanted, err := a.networkFile(alone)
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
	proto   string // "tcp", "udp" or "icmp"
	port    int    // 0 for a ping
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

// noteSet has nft write a set and returns its elements. A set that is not there has none: the rules have those for closed
// sites only once there is one.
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

// siteNotes is what the kernel has noted about a site.
type siteNotes struct {
	since            time.Time // zero if there are no rules
	reached, refused []kernelNote
	lost             bool // the kernel had no room for one, because of all sites together
	left             int  // how many could not be read
}

func (a *Agent) allNotes(ctx context.Context, uid int) (noted siteNotes, err error) {
	now := a.now()
	if err := a.notesOf(ctx, "seen", uid, api.NetworkReachedFor, now, &noted.reached, &noted.left); err != nil {
		return noted, err
	}
	if err := a.notesOf(ctx, "refused", uid, api.NetworkRefusedFor, now, &noted.refused, &noted.left); err != nil {
		return noted, err
	}
	lost, err := a.noteSet(ctx, "lost")
	if err != nil {
		return noted, err
	}
	noted.lost = slices.ContainsFunc(strings.Split(lost, ","), func(element string) bool {
		return strings.HasPrefix(strings.TrimSpace(element), strconv.Itoa(uid)+" ")
	})
	// Last of all: if the table has gone meanwhile, this is not there either.
	noted.since, err = a.startOfNotes(ctx, now)
	return noted, err
}

// notesOf adds the notes about one user in both sets of a kind. Those of others are passed over: there can be many.
func (a *Agent) notesOf(ctx context.Context, kind string, uid int, lasting time.Duration, now time.Time, notes *[]kernelNote, left *int) error {
	mine := strconv.Itoa(uid) + " . "
	for _, set := range []string{kind + "4", kind + "6"} {
		elements, err := a.noteSet(ctx, set)
		if err != nil {
			return err
		}
		for element := range strings.SplitSeq(elements, ",") {
			element = strings.TrimSpace(element)
			if !strings.HasPrefix(element, mine) {
				continue
			}
			note, err := parseNote(element, lasting, now)
			if err != nil {
				slog.Error("a note about what a site reaches in the network is left out", "set", set, "error", err)
				*left++
				continue
			}
			*notes = append(*notes, note)
		}
	}
	return nil
}

// parseNote reads an element of a set of notes, which stays for lasting after it was added. nft writes it as
// "20001 . 127.0.0.1 . tcp . 3000 expires 6d23h", and sometimes with "timeout 7d" before the word expires.
func parseNote(element string, lasting time.Duration, now time.Time) (note kernelNote, err error) {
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
	note = kernelNote{address: address, proto: words[4], port: int(port), first: addedAt(now, lasting, left)}
	if note.proto == "ipv6-icmp" {
		note.proto = "icmp"
	}
	return note, errors.Join(addressErr, portErr, leftErr)
}

// usedUp reports whether whoever has added these notes had no room for another one at some time. The kernel counts by what
// kind of address it is, and does not say how much is left, but the times of the notes tell it. Those that are gone by now
// are so old that all of their room is back.
func usedUp(notes []kernelNote, burst float64) bool {
	notes = slices.SortedFunc(slices.Values(notes), func(a, b kernelNote) int { return a.first.Compare(b.first) })
	left := burst
	for i, note := range notes {
		if i > 0 {
			left = min(burst, left+note.first.Sub(notes[i-1].first).Hours())
		}
		if left--; left < 1 {
			return true
		}
	}
	return false
}

// noteSorting is what it takes to make lists of the notes about a site.
type noteSorting struct {
	spec        api.SiteSpec
	place       serverPlace
	first, last int // the ports that the kernel chooses

	target     []netip.Addr // of the site itself, if it is a proxy
	targetPort ident.Port
}

func (a *Agent) sorting(spec api.SiteSpec, place serverPlace) (s noteSorting, err error) {
	s.spec, s.place = spec, place
	if s.first, s.last, err = a.localRange(); err != nil {
		return s, err
	}
	if s.last == 0 {
		s.first, s.last = 32768, 60999 // as in networkFile
	}
	s.target, s.targetPort, err = reachableTarget(spec)
	return s, err
}

// allows reports whether a closed site with the exceptions of this one reaches what a note is about.
func (s noteSorting) allows(n kernelNote, here bool) bool {
	port := strconv.Itoa(n.port)
	if n.proto == "tcp" && port == s.targetPort.String() && slices.Contains(s.target, n.address) {
		return true
	}
	if here {
		return n.port != 0 && slices.ContainsFunc(s.spec.Network.Ports, func(p ident.Port) bool { return p.String() == port })
	}
	if n.address.IsLinkLocalUnicast() || slices.Contains(ident.Metadata, n.address) {
		return false // the rules refuse it before they come to the exceptions
	}
	return slices.ContainsFunc(s.spec.Network.Networks, func(access api.NetworkAccess) bool {
		return access.Network.Contains(n.address) && (access.Port == nil || access.Port.String() == port)
	})
}

// lists sorts notes. Who is there, and whether a button may allow it, is not known here.
func (s noteSorting) lists(all []kernelNote, reached, lost bool) (lists api.NetworkNotes, err error) {
	var here, helpers, away, many []kernelNote
	for _, note := range all {
		switch {
		case !s.place.isHere(note.address) && note.address.IsMulticast():
			many = append(many, note)
		case !s.place.isHere(note.address):
			away = append(away, note)
		case note.port >= s.first && note.port <= s.last:
			helpers = append(helpers, note)
		default:
			here = append(here, note)
		}
	}
	// The kernel counts what goes to many by itself.
	lists.AwayFull = lost || usedUp(away, noteBurst) || usedUp(many, noteBurst)
	if reached {
		lists.HereFull, lists.HelpersFull = lost || usedUp(here, noteBurst), lost || usedUp(helpers, helperBurst)
	} else {
		lists.HereFull = lost || usedUp(slices.Concat(here, helpers), noteBurst)
	}
	for _, list := range []struct {
		to    *[]api.NetworkNote
		notes []kernelNote
	}{{&lists.Here, here}, {&lists.Away, slices.Concat(away, many)}, {&lists.Helpers, helpers}} {
		merged, err := s.merge(list.notes)
		if err != nil {
			return lists, err
		}
		if more := len(merged) - api.MaxNetworkNotes; more > 0 {
			// What the site has needed for long must not go because of what an intruder tries now.
			lists.More += more
			merged = slices.Delete(merged, api.MaxNetworkNotes/2, api.MaxNetworkNotes/2+more)
		}
		*list.to = merged
	}
	return lists, nil
}

// merge makes one note of those about the same port, with the newest one first. For this server, it is the same whichever of
// its addresses it was, because an exception opens the port at all of them.
func (s noteSorting) merge(notes []kernelNote) (merged []api.NetworkNote, err error) {
	type target struct {
		address netip.Addr // the zero one for this server
		port    int
	}
	about := map[target][]kernelNote{}
	for _, note := range notes {
		if note.port == 0 && note.proto != "icmp" {
			continue // no program listens at port 0, and it cannot be allowed
		}
		to := target{note.address, note.port}
		if s.place.isHere(note.address) {
			to.address = netip.Addr{}
		}
		about[to] = append(about[to], note)
	}
	for to, notes := range about {
		note := api.NetworkNote{First: notes[0].first, Allowed: true}
		if to.port != 0 {
			port, err := ident.ParsePort(strconv.Itoa(to.port))
			if err != nil {
				return nil, err
			}
			note.Port = &port
		}
		if to.address.IsValid() {
			note.Address = &to.address
		}
		for _, n := range notes {
			if n.first.Before(note.First) {
				note.First = n.first
			}
			note.Allowed = note.Allowed && s.allows(n, note.Address == nil)
		}
		for _, proto := range []string{"tcp", "udp", "icmp"} {
			if slices.ContainsFunc(notes, func(n kernelNote) bool { return n.proto == proto }) {
				note.Protocols = append(note.Protocols, proto)
			}
		}
		merged = append(merged, note)
	}
	slices.SortFunc(merged, func(a, b api.NetworkNote) int {
		return cmp.Or(b.First.Compare(a.First), cmp.Compare(textOf(a.Address), textOf(b.Address)), cmp.Compare(textOf(a.Port), textOf(b.Port)))
	})
	return merged, nil
}

func textOf[T fmt.Stringer](value *T) string {
	if value == nil {
		return ""
	}
	return (*value).String()
}
