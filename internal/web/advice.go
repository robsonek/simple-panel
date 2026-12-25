package web

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
)

// Some settings of the server are not those of the panel, but decide how well everything runs. The
// panel says what is wrong with them and what that leads to, and has the commands that correct it. It
// changes none of them by itself.

// advice is about one of these settings.
type advice struct {
	Key   string // one of adviceTopics
	State string // what it advises, see hiddenBy

	Title, Why string

	// Commands are for somebody with sudo, to be pasted as they are. Nothing is lost if they run
	// twice, or if the server has a part of it already, and whatever fails leaves the server as it was.
	// They are "" if something has to be done first.
	Commands string
}

const (
	clockAdvice = "clock"
	swapAdvice  = "swap"
	poolAdvice  = "buffer-pool"
)

// adviceTopics are the keys that there are, and what the audit log calls them.
var adviceTopics = map[string]string{clockAdvice: "the clock", swapAdvice: "the swap", poolAdvice: "the memory of MariaDB"}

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
	return all
}

// knownTopics are the keys about which adviceOf knows enough to say that nothing is to be changed.
func knownTopics(s api.ServerSettings) map[string]bool {
	return map[string]bool{clockAdvice: s.ClockKnown, swapAdvice: s.SwapMB >= 0, poolAdvice: s.Database != nil && s.MemoryMB > 0}
}

// unknownSettings names what adviceOf would have to know.
func unknownSettings(s api.ServerSettings) []unchecked {
	h := new(health) // only for its list
	switch {
	case s.ClockSoon:
		h.cannotCheck("whether the clock is right", "The server has only just started, and it takes some minutes until the clock is set.")
	case !s.ClockKnown:
		h.cannotCheck("whether the clock is right", inAgentLog)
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
	return h.Unchecked
}

var adviceAboutClock = advice{
	Key: clockAdvice, State: "unsynchronized",
	Title: "The clock of this server is not synchronized",
	Why: "Nothing sets it by the time of the internet, so it goes wrong little by little. Once it is wrong, nobody can sign in to this panel, because the codes of the authenticator app depend on the time. Certificates seem to have expired, cron jobs run at the wrong time, and no old backup is deleted.\n" +
		"After the commands it takes up to a minute until this goes away. If it stays, the network of the server lets no time through: that is NTP, port 123 over UDP.",
	Commands: clockCommands,
}

// swapRoom is what has to be free on the disk, in MB, so that enough is left after the 2 GB.
const swapRoom = 3 * 2048

func adviceAboutSwap(freeMB int, file bool) advice {
	a := advice{
		Key: swapAdvice, Title: "This server has no swap",
		Why: "Swap is a part of the disk that helps out when the memory is full. Without it, the system ends a program as soon as that happens, usually the PHP of a site, and its visitors see errors.\n",
	}
	switch {
	case freeMB >= swapRoom || file:
		a.State, a.Commands = "make", swapCommands
		a.Why += "The commands make the file /swapfile with 2 GB, and have it used now and after every start of the server. If there is such a file already, they use that. The PHP and the cron jobs of a site get at most 512 MB of it. The sites go on meanwhile."
	case freeMB < 0:
		a.State = "unknown-room"
		a.Why += "It would take 2 GB of the disk with /, but it is not known how much of that is free. The commands are here once it is."
	default:
		a.State = "no-room"
		a.Why += fmt.Sprintf("It would take 2 GB of the disk with /, but that has only %s left. Make room first, or get a larger disk: the commands are here once 6 GB are free.", humanSize(int64(freeMB)<<20))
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
		a.Why = fmt.Sprintf("It can keep %s of its data in the memory, but has %s. It reads the rest from the disk again and again, which makes sites slow. The commands give it %s of the %s that this server has.",
			megabytes(db.PoolMB), megabytes(db.DataMB), megabytes(size), megabytes(memoryMB))
	case db.PoolMB*100 > memoryMB*poolLarge && memoryMB-db.PoolMB < poolRest && db.PoolMB > size:
		a.State, a.Title = fmt.Sprintf("%s%d", poolLower, size), "MariaDB may take too much of the memory"
		a.Why = fmt.Sprintf("It may take %s for its data alone, and this server has %s. Then too little is left for the PHP of the sites, and the system ends some of it, so visitors see errors. The commands leave it %s, for %s of data.",
			megabytes(db.PoolMB), megabytes(memoryMB), megabytes(size), megabytes(db.DataMB))
	default:
		return advice{}, false
	}
	a.Why += "\nMariaDB restarts for that: all databases are gone for some seconds, and sites that need one show errors until then. If a backup or a restore is running, the restart waits for its end. Its configuration is tested before, and if it does not start with the new size, the commands put the previous one back.\n" +
		"The file is yours: neither the panel nor an update changes it. If this advice stays, another file in that directory, with a later name, sets innodb_buffer_pool_size as well. Change it there."
	a.Commands = fmt.Sprintf(poolCommands, size)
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
	if h.Settings == nil {
		return
	}
	h.NotKnown = unknownSettings(*h.Settings)
	for _, a := range adviceOf(*h.Settings) {
		if state, ok := hidden[a.Key]; ok && a.hiddenBy(state) {
			h.Hidden = append(h.Hidden, a)
			continue
		}
		h.Advice = append(h.Advice, a)
		if a.Key == clockAdvice { // the others can wait
			h.warn(warning{Kind: "warning", Path: "/server", Section: adviceSection, Title: a.Title, Text: "Once it is wrong, nobody can sign in to this panel any more. The page Server has the commands that correct this."})
		}
	}
}

// forgetSolved ends the hiding of advice that nobody would get any more, so that it is there again if
// the same goes wrong another time. What is not known may still be wrong.
func (s *server) forgetSolved(ctx context.Context, h *health, hidden map[string]string) {
	if h.Settings == nil {
		return
	}
	known := knownTopics(*h.Settings)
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

// advised counts the advice that is no warning, in words, or returns "" if there is none.
func (h *health) advised() string {
	n := 0
	for _, a := range h.Advice {
		if a.Key != clockAdvice {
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
