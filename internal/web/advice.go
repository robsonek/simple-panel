package web

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
)

// Some settings of the server are not those of the panel, but decide how well everything runs. The
// panel says what is wrong with them and what that leads to, and names the command of root that corrects
// it. It changes none of them by itself: see ownsettings.go of the agent.

// advice is about one of these settings.
type advice struct {
	Key   string // one of adviceTopics
	State string // what it advises, see hiddenBy

	Title, Why string

	Command string // for the server, "" if something has to be done first, or in the panel

	Sites []adviceSite // that it is about, if it is about some
}

type adviceSite struct {
	Name string
	Path string // of the tab on which it is followed
}

// Names are those of the sites.
func (a advice) Names() (names []string) {
	for _, site := range a.Sites {
		names = append(names, site.Name)
	}
	return names
}

const (
	clockAdvice   = "clock"
	swapAdvice    = "swap"
	poolAdvice    = "buffer-pool"
	redisAdvice   = "overcommit"
	networkAdvice = "network-rules"
	openAdvice    = "open-sites"
	numbersAdvice = "user-numbers"
	peopleAdvice  = "people"
	sharedAdvice  = "shared-numbers"
	mailAdvice    = "notifications"
)

// adviceTopics are the keys that there are, and what the audit log calls them.
var adviceTopics = map[string]string{clockAdvice: "the clock", swapAdvice: "the swap", poolAdvice: "the memory of MariaDB", redisAdvice: "the memory for Redis", networkAdvice: "the rules for the network", openAdvice: "the network of sites",
	numbersAdvice: "the numbers of new accounts", peopleAdvice: "accounts with a number for sites", sharedAdvice: "accounts with the number of a site", mailAdvice: "the notifications"}

// maxAdviceState is how long the state in a form can be.
const maxAdviceState = 64

// adviceOf returns what should be changed, the most important first. What is not known is left out:
// unknownSettings has that.
func adviceOf(s api.ServerSettings) []advice {
	var all []advice
	if s.ClockKnown && !s.ClockSynced {
		all = append(all, adviceAboutClock)
	}
	if s.SwapMB == 0 {
		all = append(all, adviceAboutSwap(s.FreeMB, s.SwapFile))
	}
	if s.Database != nil && s.MemoryMB > 0 {
		if a, ok := adviceAboutPool(s.MemoryMB, *s.Database); ok {
			all = append(all, a)
		}
	}
	if s.Redis && s.Overcommit == 0 {
		all = append(all, adviceAboutRedis)
	}
	if !s.PeopleUnknown && s.NumbersOfSites {
		all = append(all, adviceAboutNumbers)
	}
	if !s.PeopleUnknown && len(s.People) > 0 {
		all = append(all, adviceAboutPeople(s.People, s.PeopleDoubt))
	}
	if !s.PeopleUnknown && len(s.Shared) > 0 {
		all = append(all, adviceAboutShared(s.Shared))
	}
	return all
}

// knownTopics are the keys about which adviceOf knows enough to say that nothing is to be changed.
func knownTopics(s api.ServerSettings) map[string]bool {
	return map[string]bool{clockAdvice: s.ClockKnown, swapAdvice: s.SwapMB >= 0, poolAdvice: s.Database != nil && s.MemoryMB > 0,
		redisAdvice: !s.Redis || s.Overcommit >= 0, numbersAdvice: !s.PeopleUnknown, peopleAdvice: !s.PeopleUnknown, sharedAdvice: !s.PeopleUnknown}
}

// unknownSettings names what adviceOf would have to know.
func unknownSettings(s api.ServerSettings) []unchecked {
	h := new(health) // only for its list
	switch {
	case s.ClockSoon:
		h.cannotCheck("whether the clock is right", "The server has only just started, and it takes some minutes until the clock is set.", "clock")
	case !s.ClockKnown:
		h.cannotCheck("whether the clock is right", inAgentLog, "clock")
	}
	if s.SwapMB < 0 {
		h.cannotCheck("the swap", inAgentLog)
	}
	if s.SwapMB == 0 && s.FreeMB < 0 {
		h.cannotCheck("how much of the disk with / is free", inAgentLog)
	}
	if s.MemoryMB == 0 {
		h.cannotCheck("how much memory the server has", inAgentLog)
	}
	if s.Database == nil {
		reason := s.DatabaseUnknown
		if reason == "" {
			reason = inAgentLog
		}
		h.cannotCheck("the memory of MariaDB", reason)
	}
	if s.Redis && s.Overcommit < 0 {
		h.cannotCheck("whether Redis gets the memory to write its data", inAgentLog)
	}
	if s.PeopleUnknown {
		h.cannotCheck("whether an account of a person has a number that is meant for sites", inAgentLog)
	}
	return h.Unchecked
}

const (
	networkTitle   = "The rules for what sites reach in the network are missing or out of date"
	networkCommand = "sudo systemctl status simple-panel-network"

	// What the warnings with the key "network-rules" are about.
	networkMissing = "rules"
	networkFiles   = "files"
	networkStart   = "start"
	networkIdle    = "idle"
)

// adviceAboutNetwork is about rules that cannot be loaded while no site is closed. A server whose kernel has none for such
// rules can only be left as it is, and nothing is lost there. As soon as a site is closed, this is a warning that stays.
func adviceAboutNetwork(s api.ServerStatus) (a advice, ok bool) {
	if networkBroken(s) == "" || s.NetworkClosed {
		return advice{}, false
	}
	return advice{Key: networkAdvice, State: "all-open", Title: networkTitle, Command: networkCommand,
		Why: sentenceEnd(capital(s.NetworkProblem)) + " Nothing that worked before is affected, and all sites run as usual. But no site can be closed, so a new one is open and reaches everything on this server and in its private networks. If the server is one that knows no such rules, there is nothing to repair, and you can hide this. The panel tries it again every few minutes. The command shows more."}, true
}

// adviceAboutOpenSites is about all sites that reach everything on the server, as they are there and not as the panel wants
// them. known is false if there can be others, or if nobody can close one at present: then there is no advice that anybody
// could follow, see adviceAboutNetwork.
func (h *health) adviceAboutOpenSites() (a advice, ok, known bool) {
	if h.Server == nil || h.Check == nil || h.Server.NetworkUnknown || networkBroken(*h.Server) != "" {
		return a, false, false
	}
	known = true
	for _, checked := range h.Check.Sites {
		site := h.site(checked.Domain)
		switch {
		case checked.Network == nil:
			known = false
		case site != nil && !checked.Network.Closed:
			a.Sites = append(a.Sites, adviceSite{checked.Domain.String(), fmt.Sprintf("/sites/%d/network", site.ID)})
		}
	}
	if len(a.Sites) == 0 {
		return a, false, known
	}
	slices.SortFunc(a.Sites, func(x, y adviceSite) int { return strings.Compare(x.Name, y.Name) })
	a.Key, a.State = openAdvice, "open"
	a.Title = counted(len(a.Sites), "site") + " reach everything on this server and in its private network"
	if len(a.Sites) == 1 {
		a.Title = "1 site reaches everything on this server and in its private network"
	}
	a.Why = "So does whoever breaks into a site like that: he gets to the applications behind other sites, past their passwords, to services such as a mail server, and to your other servers. " +
		"Close the network of each site on its tab Network, one after the other, and try it afterwards. What it needs nevertheless, you allow there."
	return a, true, known
}

// warns reports whether the advice is a warning as well, until somebody hides it.
func (a advice) warns() bool { return a.Key == clockAdvice || a.Key == networkAdvice }

var adviceAboutClock = advice{
	Key: clockAdvice, State: "unsynchronized",
	Title:   "The clock of this server is not synchronized",
	Why:     "Nothing sets it by the time of the internet, so it goes wrong little by little. Once it is wrong, nobody can sign in to this panel, and certificates seem to have expired. The command has a program set it. Nothing is interrupted.",
	Command: "sudo simple-panel server clock",
}

var adviceAboutRedis = advice{
	Key: redisAdvice, State: "guess",
	Title:   "Redis may be unable to write its data to the disk",
	Why:     "A second process does that. It needs hardly any memory of its own, but Linux can refuse to start it when Redis is large. Then a crash loses what came since the last time, or the files of Redis grow and grow. The command has Linux always start it, and interrupts nothing.",
	Command: "sudo simple-panel server overcommit",
}

var adviceAboutNumbers = advice{
	Key: numbersAdvice, State: "sites",
	Title:   "A new account can get a number that is meant for sites",
	Why:     "Every account of a server has a number, and those from 20000 to 29999 are for sites. useradd gives a new account the highest number and one more, so after the first site that is one of these. The command has it stay below them, with two lines in /etc/login.defs, and changes no account that is there already.",
	Command: "sudo simple-panel server user-numbers",
}

// accountsIn names accounts, some at most, and returns a state that changes with each of them.
func accountsIn(names []string) (list, state string) {
	const most = 10
	state = fmt.Sprintf("%.16x", sha256.Sum256([]byte(strings.Join(names, ", "))))
	if len(names) > most {
		names = append(names[:most:most], fmt.Sprintf("%d more", len(names)-most))
	}
	return strings.Join(names, ", "), state
}

// adviceAboutPeople has no command: whose files belong to an account, only its owner knows. doubt says why it is
// not certain that everything lets them alone.
func adviceAboutPeople(people []api.Person, doubt string) advice {
	var names []string
	for _, person := range people {
		names = append(names, fmt.Sprintf("%s (%d)", person.Name, person.UID))
	}
	list, state := accountsIn(names)
	a := advice{Key: peopleAdvice, State: state, Title: "An account has a number that is meant for sites", Why: "The account " + list + " is no site, but has a number from 20000 to 29999, which are for sites. "}
	if len(names) > 1 {
		a.Title, a.Why = "Some accounts have a number that is meant for sites", "These accounts are no sites, but have a number from 20000 to 29999, which are for sites: "+list+". "
	}
	if doubt == "" {
		a.Why += "Nothing is wrong: the panel makes an exception for that, everything works as before, and no site gets such a number. You can hide this."
	} else {
		a.State += "-closed"
		a.Why += "The panel makes an exception for that, which takes up to five minutes for a new account. It is not certain at present that this works everywhere, so ports of its own or services of this server can be closed there: " + doubt + "; if this is all right for you, hide it."
	}
	a.Why += " If you would rather have a number below 20000 there, the documentation says how to change it, under Settings of your own."
	return a
}

func adviceAboutShared(shared []api.SharedNumber) advice {
	var names []string
	for _, s := range shared {
		names = append(names, fmt.Sprintf("%s (%s)", s.Name, s.Site))
	}
	list, state := accountsIn(names)
	return advice{Key: sharedAdvice, State: state, Title: "An account has the same number as a site",
		Why: "For the system, whoever has the number of a site is that site, so these accounts can do what the site can and no more, and own its files: " + list + ". Its SSH sessions end with those of the site, and the site can neither be deleted nor restored as long as that is so. The documentation says how to change it, under Settings of your own."}
}

var adviceAboutMails = advice{
	Key: mailAdvice, State: "none",
	Title:   "Nobody gets a mail when something needs you",
	Why:     "What is wrong is only on the dashboard, so whoever does not look there learns of missing backups or a full disk too late. The command asks for a mailbox at any mail provider and for your address, and sends a test mail.",
	Command: "sudo simple-panel notify setup",
}

// swapRoom is what has to be free on the disk, in MB, so that enough is left after the 2 GB.
const swapRoom = 3 * 2048

func adviceAboutSwap(freeMB int, file bool) advice {
	a := advice{
		Key: swapAdvice, Title: "This server has no swap",
		Why: "When its memory is full, the system ends a program, usually the PHP of a site, and visitors see errors. Swap is a part of the disk that helps out then. ",
	}
	switch {
	case freeMB >= swapRoom || file:
		a.State, a.Command = "make", "sudo simple-panel server swap"
		a.Why += "The command makes a file with 2 GB for it. Nothing is interrupted."
	case freeMB < 0:
		a.State = "unknown-room"
		a.Why += "It takes 2 GB of the disk with /, but it is not known how much of that is free. The command is here once it is."
	default:
		a.State = "no-room"
		a.Why += fmt.Sprintf("It takes 2 GB of the disk with /, but that has only %s left. The command is here once 6 GB are free.", humanSize(int64(freeMB)<<20))
	}
	return a
}

const (
	poolStep  = 128  // MB, the smallest one; that is also what MariaDB has by default
	poolLarge = 60   // percent of the memory, from which on there may be too little for the rest
	poolRest  = 8192 // MB that are enough for the rest, whatever the share of MariaDB is
)

// poolSteps returns the size of the steps in which the pool is advised around a size: between a
// sixteenth and an eighth of it, so that a larger one does not change with everything that is added.
func poolSteps(size int) int {
	step := poolStep
	for step*16 <= size {
		step *= 2
	}
	return step
}

// adviceAboutPool compares the memory of MariaDB with its data. The size that it advises is never more
// than a quarter of the memory, because the PHP of all sites needs the rest.
//
// It is the data and a quarter, but more is only advised once there is half as much data again as the
// pool can hold. So whoever follows it has peace until the data has almost doubled.
func adviceAboutPool(memoryMB int, db api.DatabaseMemory) (a advice, ok bool) {
	roomy, most := (db.DataMB*5+3)/4, memoryMB/4
	step := poolSteps(roomy)
	size := max(poolStep, min((roomy+step-1)/step*step, most/poolSteps(most)*poolSteps(most)))
	megabytes := func(n int) string { return humanSize(int64(n) << 20) }
	a.Key = poolAdvice
	switch {
	case db.DataMB*2 > db.PoolMB*3 && size*4 >= db.PoolMB*5:
		a.State, a.Title = fmt.Sprintf("%s%d", poolRaise, size), "MariaDB has too little memory for its data"
		a.Why = fmt.Sprintf("It can keep %s of its data in the memory, but has %s. It reads the rest from the disk again and again, which makes sites slow. The command gives it %s and restarts it: for some seconds, sites have no database.",
			megabytes(db.PoolMB), megabytes(db.DataMB), megabytes(size))
	case db.PoolMB*100 > memoryMB*poolLarge && memoryMB-db.PoolMB < poolRest && db.PoolMB > size:
		a.State, a.Title = fmt.Sprintf("%s%d", poolLower, size), "MariaDB may take too much of the memory"
		a.Why = fmt.Sprintf("It may take %s of the %s that this server has. Then too little is left for the PHP of the sites, the system ends some of it, and visitors see errors. The command leaves it %s and restarts it: for some seconds, sites have no database.",
			megabytes(db.PoolMB), megabytes(memoryMB), megabytes(size))
	default:
		return advice{}, false
	}
	a.Command = fmt.Sprintf("sudo simple-panel server mariadb-memory %dM", size)
	return a, true
}

// How the state of the advice about the pool begins, before the size.
const poolRaise, poolLower = "raise-", "lower-"

// hiddenBy reports whether somebody has hidden this advice, or one that is nearly the same, when it was
// in this state. Data that grows a little every day must not bring it back every week.
func (a advice) hiddenBy(state string) bool {
	if a.Key != poolAdvice {
		return state == a.State
	}
	if before, ok := strings.CutPrefix(state, poolRaise); ok {
		then, err := strconv.Atoi(before)
		now, nowErr := strconv.Atoi(strings.TrimPrefix(a.State, poolRaise))
		return err == nil && nowErr == nil && now < 2*then
	}
	return strings.HasPrefix(state, poolLower) && strings.HasPrefix(a.State, poolLower)
}

// aboutSettings sorts the advice. hidden has the state in which somebody has hidden it, by key.
func (h *health) aboutSettings(hidden map[string]string) {
	var all []advice
	if h.Server != nil {
		if a, ok := adviceAboutNetwork(*h.Server); ok {
			all = append(all, a)
		}
	}
	if h.Settings != nil {
		h.NotKnown = unknownSettings(*h.Settings)
		all = append(all, adviceOf(*h.Settings)...)
	}
	if a, ok, _ := h.adviceAboutOpenSites(); ok {
		all = append(all, a)
	}
	if h.Notify != nil && !h.Notify.On {
		all = append(all, adviceAboutMails)
	}
	for _, a := range all {
		if state, ok := hidden[a.Key]; ok && a.hiddenBy(state) {
			h.Hidden = append(h.Hidden, a)
			if a.warns() {
				h.skip("", adviceTopics[a.Key], "Somebody has hidden that on the page Server.", a.Key)
			}
			continue
		}
		h.Advice = append(h.Advice, a)
		switch a.Key { // the others can wait
		case networkAdvice:
			h.warn(warning{Key: networkAdvice, Names: []string{networkMissing}, Kind: "warning", Path: "/server", Section: adviceSection, Title: a.Title, Command: a.Command, Text: a.Why})
		case clockAdvice:
			h.warn(warning{Key: "clock", Kind: "warning", Path: "/server", Section: adviceSection, Title: a.Title, Command: a.Command,
				Text: "Once it is wrong, nobody can sign in to this panel any more. To have a program set it, run on the server:"})
		}
	}
}

// forgetSolved ends the hiding of advice that nobody would get any more, so that it is there again if
// the same goes wrong another time. What is not known may still be wrong.
func (s *server) forgetSolved(ctx context.Context, h *health, hidden map[string]string) {
	known := map[string]bool{networkAdvice: h.Server != nil && !h.Server.NetworkUnknown, mailAdvice: h.Notify != nil}
	_, _, known[openAdvice] = h.adviceAboutOpenSites()
	if h.Settings != nil {
		maps.Copy(known, knownTopics(*h.Settings))
	}
	for key := range hidden {
		about := func(a advice) bool { return a.Key == key }
		if !known[key] || slices.ContainsFunc(h.Advice, about) || slices.ContainsFunc(h.Hidden, about) {
			continue
		}
		if err := s.Store.ShowAdvice(ctx, key); err != nil { // the next page tries again
			s.Log.Error("advice stays hidden although it was followed", "about", key, "error", err)
		}
	}
}

// OpenSites is the advice about them for the dashboard, or nil if there is none or somebody has hidden it.
func (h *health) OpenSites() *advice {
	if i := slices.IndexFunc(h.Advice, func(a advice) bool { return a.Key == openAdvice }); i >= 0 {
		return &h.Advice[i]
	}
	return nil
}

// advised counts the advice that is no warning, in words, or returns "" if there is none.
func (h *health) advised() string {
	n := 0
	for _, a := range h.Advice {
		if !a.warns() {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return counted(n, "recommendation")
}

// hideAdvice needs no code: whoever comes later finds it below the others.
func (s *server) hideAdvice(w http.ResponseWriter, r *http.Request) error {
	key, state := r.PostForm.Get("key"), r.PostForm.Get("state")
	if adviceTopics[key] == "" || state == "" || len(state) > maxAdviceState {
		return &statusError{http.StatusBadRequest, "The panel has no such recommendation."}
	}
	if err := s.Store.HideAdvice(r.Context(), key, state); err != nil {
		return err
	}
	return s.adviceChanged(w, r, "advice.hide", key)
}

func (s *server) showAdvice(w http.ResponseWriter, r *http.Request) error {
	key := r.PostForm.Get("key")
	if adviceTopics[key] == "" {
		return &statusError{http.StatusBadRequest, "The panel has no such recommendation."}
	}
	if err := s.Store.ShowAdvice(r.Context(), key); err != nil {
		return err
	}
	return s.adviceChanged(w, r, "advice.show", key)
}

func (s *server) adviceChanged(w http.ResponseWriter, r *http.Request, action, key string) error {
	s.audit(r, visitOf(r).session.Login, action, adviceTopics[key], resultOK)
	http.Redirect(w, r, "/server#"+adviceSection, http.StatusSeeOther)
	return nil
}
