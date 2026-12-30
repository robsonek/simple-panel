package web

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// Some settings of the server are up to its owner. The panel says what they lead to, and names the command of root that
// changes them. It changes none of them by itself.

// advice is about one of these settings.
type advice struct {
	Key   string // one of adviceTopics
	State string // what it advises. One that is hidden comes back with another one

	Title, Why texts.Text

	Command string // for the server, "" if something has to be done first, or in the panel
}

const (
	numbersAdvice = "user-numbers"
	peopleAdvice  = "people"
	sharedAdvice  = "shared-numbers"
	mailAdvice    = "notifications"
	sshAdvice     = "ssh-passwords"
)

// adviceTopics are the keys that there are, and what the audit log calls them.
var adviceTopics = map[string]string{numbersAdvice: "the numbers of new accounts", peopleAdvice: "accounts with a number for sites", sharedAdvice: "accounts with the number of a site", mailAdvice: "the notifications", sshAdvice: "passwords over SSH"}

// maxAdviceState is how long the state in a form can be.
const maxAdviceState = 64

// adviceOf returns what should be changed, the most important first. What is not known is left out:
// unknownSettings has that.
func adviceOf(s api.ServerSettings) []advice {
	var all []advice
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
	return map[string]bool{numbersAdvice: !s.PeopleUnknown, peopleAdvice: !s.PeopleUnknown, sharedAdvice: !s.PeopleUnknown}
}

// unknownSettings names what adviceOf would have to know.
func unknownSettings(s api.ServerSettings) []unchecked {
	h := new(health) // only for its list
	switch {
	case s.ClockSoon:
		h.cannotCheck(texts.Of("unchecked.clock"), texts.Of("unchecked.clock_soon"), "clock")
	case !s.ClockKnown:
		h.cannotCheck(texts.Of("unchecked.clock"), inAgentLog, "clock")
	}
	if s.PeopleUnknown {
		h.cannotCheck(texts.Of("unchecked.people"), inAgentLog)
	}
	return h.Unchecked
}

const (
	networkCommand = "sudo systemctl status simple-panel-network"

	// What the warnings with the key "network-rules" are about.
	networkMissing = "rules"
	networkFiles   = "files"
	networkStart   = "start"
	networkIdle    = "idle"
)

var (
	adviceAboutNumbers = advice{Key: numbersAdvice, State: "sites", Title: texts.Of("advice.numbers_title"), Why: texts.Of("advice.numbers"), Command: "sudo simple-panel server user-numbers"}
	adviceAboutSSH     = advice{Key: sshAdvice, State: "accepted", Title: texts.Of("advice.ssh_title"), Why: texts.Of("advice.ssh"), Command: "sudo simple-panel ssh confirm"}
	adviceAboutMails   = advice{Key: mailAdvice, State: "none", Title: texts.Of("advice.mails_title"), Why: texts.Of("advice.mails"), Command: "sudo simple-panel notify setup"}
)

// accountsIn names accounts, some at most, and returns a state that changes with each of them.
func accountsIn(names []string) (list texts.Text, state string) {
	const most = 10
	state = fmt.Sprintf("%.16x", sha256.Sum256([]byte(strings.Join(names, ", "))))
	if more := len(names) - most; more > 0 {
		return texts.Of("advice.and_more", "names", texts.Commas(asTheyAre(names[:most])), "n", more), state
	}
	return texts.Commas(asTheyAre(names)), state
}

// adviceAboutPeople has no command: whose files belong to an account, only its owner knows. doubt says why it is
// not certain that everything lets them alone.
func adviceAboutPeople(people []api.Person, doubt string) advice {
	var names []string
	for _, person := range people {
		names = append(names, fmt.Sprintf("%s (%d)", person.Name, person.UID))
	}
	list, state := accountsIn(names)
	a := advice{Key: peopleAdvice, State: state, Title: texts.Of("advice.people_title", "n", len(names)), Why: texts.Of("advice.people", "n", len(names), "names", list)}
	if doubt != "" {
		a.State, a.Why = a.State+"-closed", texts.Of("advice.people_doubt", "n", len(names), "names", list, "doubt", doubt)
	}
	return a
}

func adviceAboutShared(shared []api.SharedNumber) advice {
	var names []string
	for _, s := range shared {
		names = append(names, fmt.Sprintf("%s (%s)", s.Name, s.Site))
	}
	list, state := accountsIn(names)
	return advice{Key: sharedAdvice, State: state, Title: texts.Of("advice.shared_title"), Why: texts.Of("advice.shared", "names", list)}
}

// aboutSettings sorts the advice. hidden has the state in which somebody has hidden it, by key.
func (h *health) aboutSettings(hidden map[string]string) {
	var all []advice
	if h.Server != nil {
		if h.Server.SSH.Passwords {
			all = append(all, adviceAboutSSH)
		}
	}
	if h.Settings != nil {
		h.NotKnown = unknownSettings(*h.Settings)
		if h.Settings.ClockKnown && !h.Settings.ClockSynced {
			h.warn(warning{Key: "clock", Kind: "warning", Path: "/server", Section: stateSection, Title: texts.Of("warnings.clock"), Command: "sudo simple-panel setup", Text: texts.Of("warnings.clock_text")})
		}
		all = append(all, adviceOf(*h.Settings)...)
	}
	if h.Notify != nil && !h.Notify.On {
		all = append(all, adviceAboutMails)
	}
	for _, a := range all {
		if state, ok := hidden[a.Key]; ok && state == a.State {
			h.Hidden = append(h.Hidden, a)
		} else {
			h.Advice = append(h.Advice, a)
		}
	}
}

// forgetSolved ends the hiding of advice that nobody would get any more, so that it is there again if
// the same goes wrong another time. What is not known may still be wrong.
func (s *server) forgetSolved(ctx context.Context, h *health, hidden map[string]string) {
	known := map[string]bool{mailAdvice: h.Notify != nil, sshAdvice: h.Server != nil && !h.Server.SSH.Broken}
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

// hideAdvice needs no code: whoever comes later finds it below the others.
func (s *server) hideAdvice(w http.ResponseWriter, r *http.Request) error {
	key, state := r.PostForm.Get("key"), r.PostForm.Get("state")
	if adviceTopics[key] == "" || state == "" || len(state) > maxAdviceState {
		return &statusError{http.StatusBadRequest, texts.Of("error.no_recommendation")}
	}
	if err := s.Store.HideAdvice(r.Context(), key, state); err != nil {
		return err
	}
	return s.adviceChanged(w, r, "advice.hide", key)
}

func (s *server) showAdvice(w http.ResponseWriter, r *http.Request) error {
	key := r.PostForm.Get("key")
	if adviceTopics[key] == "" {
		return &statusError{http.StatusBadRequest, texts.Of("error.no_recommendation")}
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
