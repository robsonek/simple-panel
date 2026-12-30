package web

import (
	"context"
	"net/http"
	"slices"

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
	mailAdvice = "notifications"
	sshAdvice  = "ssh-passwords"
)

// adviceTopics are the keys that there are, and what the audit log calls them.
var adviceTopics = map[string]string{mailAdvice: "the notifications", sshAdvice: "passwords over SSH"}

// maxAdviceState is how long the state in a form can be.
const maxAdviceState = 64

// unknownSettings names what the page would have to know.
func unknownSettings(s api.ServerSettings) []unchecked {
	h := new(health) // only for its list
	switch {
	case s.ClockSoon:
		h.cannotCheck(texts.Of("unchecked.clock"), texts.Of("unchecked.clock_soon"), "clock")
	case !s.ClockKnown:
		h.cannotCheck(texts.Of("unchecked.clock"), inAgentLog, "clock")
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
	adviceAboutSSH   = advice{Key: sshAdvice, State: "accepted", Title: texts.Of("advice.ssh_title"), Why: texts.Of("advice.ssh"), Command: "sudo simple-panel ssh confirm"}
	adviceAboutMails = advice{Key: mailAdvice, State: "none", Title: texts.Of("advice.mails_title"), Why: texts.Of("advice.mails"), Command: "sudo simple-panel notify setup"}
)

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
