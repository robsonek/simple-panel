package web

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// Somebody can hide a warning of the dashboard. It is then in no list there, and marked in the report, so that no mail is
// about it. The state is in one table, and health reads it for both. KeepHidden takes an entry out of it once the problem is
// known to be over, so that it is there again when it comes back. If the table cannot be read, nothing is hidden.

// neverHidden are the problems that would hide others: without the agent hardly anything is known, without mails nobody hears of
// anything, and a check that has failed for whatever reason may find next time that backups are lost. The last two say that it
// is not certain that sites are kept from each other.
var neverHidden = []string{"agent-stopped", notify.KeyFailed, notify.KeyStopped, "backup-damaged", "kernel-guard", "network-rules"}

// hiddenLook is how often KeepHidden looks, which is as often as the sender of the mails does.
const hiddenLook = 5 * time.Minute

func (w warning) problem() status.Problem {
	return status.Problem{Key: w.Key, Level: w.Kind, Site: w.Site, Names: w.Names, Title: texts.InEnglish(w.Title), Text: texts.InEnglish(w.Text), Command: w.Command}
}

// entries are those that a warning has in the table, one for each name that a mail tells apart. They have the first name of a site, so what
// is hidden stays hidden when it gets another name, and does not go over to a site that has its name then.
func (h *health) entries(w warning) (all []store.HiddenProblem) {
	names := h.firstNames()
	if w.Key == "backup-failed" && w.Site != "" { // in the report about one site, which says it of each place. The dashboard says it of the site
		return []store.HiddenProblem{{Key: w.Key, Name: names.First(w.Site), Level: w.Kind}}
	}
	for _, name := range notify.NamesOf(w.problem()) {
		all = append(all, store.HiddenProblem{Key: w.Key, Site: names.First(w.Site), Name: names.First(name), Level: w.Kind})
	}
	return all
}

// firstNames are those of the sites that got another name. One that the panel does not list yet is among them.
func (h *health) firstNames() status.FirstNames {
	names := status.FirstNames{}
	add := func(first, called ident.Domain) {
		if called != first {
			names[called.String()] = first.String()
		}
	}
	if h.Check != nil {
		for _, site := range h.Check.Sites {
			add(site.Domain, h.called(site.Domain))
		}
	}
	for _, site := range h.Sites {
		add(site.Spec.Domain, site.Spec.Name())
	}
	return names
}

// ID is what a form says in place of a warning. It is another one with another name or level.
func (w warning) ID() string {
	return fmt.Sprintf("%.16x", sha256.Sum256([]byte(strings.Join(append([]string{w.Key, w.Site, w.Kind}, notify.NamesOf(w.problem())...), "\x00"))))
}

// canHide reports whether a warning has the button. One without a key is only on the dashboard, and in no mail anyway.
func (w warning) canHide() bool { return w.Key != noKey && !slices.Contains(neverHidden, w.Key) }

// Hide is what the button of a warning sends, or "" if it has none.
func (w warning) Hide() string {
	if !w.canHide() {
		return ""
	}
	return w.ID()
}

// hides reports whether somebody has hidden a warning with all of its names, at its level. A new name shows all of it again.
func (h *health) hides(w warning) bool {
	return w.canHide() && !slices.ContainsFunc(h.entries(w), func(e store.HiddenProblem) bool { return !h.hidden[e] })
}

func (s *server) loadHidden(ctx context.Context) map[store.HiddenProblem]bool {
	hidden, err := s.Store.HiddenProblems(ctx)
	if err != nil {
		s.Log.Error("everything is shown, also what somebody has hidden", "error", err)
		return nil
	}
	return hidden
}

// chosenWarnings returns the warnings that a form is about, as they are now, and which of them are hidden.
func (s *server) chosenWarnings(r *http.Request, hidden bool) (h *health, chosen []warning, err error) {
	h, err = s.health(r.Context())
	if err != nil {
		return nil, nil, err
	}
	for _, w := range append(h.sshTroubles(), h.Warnings...) {
		if w.canHide() && h.hides(w) == hidden && r.PostForm.Get("problem") == w.ID() {
			chosen = append(chosen, w)
		}
	}
	return h, chosen, nil
}

// prepareHiding says what no mail is about any more. If there is nothing of it left, it leads back to the dashboard.
func (s *server) prepareHiding(w http.ResponseWriter, r *http.Request) (texts.Text, bool, error) {
	_, chosen, err := s.chosenWarnings(r, false)
	if err != nil {
		return nil, false, err
	}
	if len(chosen) == 0 {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil, false, nil
	}
	lines := []texts.Text{}
	for _, one := range chosen {
		lines = append(lines, texts.Of("dashboard.ask_hide", "title", one.Title))
	}
	return texts.Lines(append(lines, texts.Of("dashboard.ask_hide_until"))...), true, nil
}

func (s *server) hideWarning(w http.ResponseWriter, r *http.Request) error {
	return s.changeHiding(w, r, false, "warning.hide", func(entries []store.HiddenProblem) error { return s.Store.HideProblems(r.Context(), entries...) })
}

func (s *server) showWarning(w http.ResponseWriter, r *http.Request) error {
	return s.changeHiding(w, r, true, "warning.show", func(entries []store.HiddenProblem) error { return s.Store.ShowProblems(r.Context(), entries...) })
}

func (s *server) changeHiding(w http.ResponseWriter, r *http.Request, hidden bool, action string, change func([]store.HiddenProblem) error) error {
	h, chosen, err := s.chosenWarnings(r, hidden)
	if err != nil {
		return err
	}
	for _, one := range chosen {
		if err := change(h.entries(one)); err != nil {
			return err
		}
		s.audit(r, visitOf(r).session.Login, action, texts.InEnglish(one.Title), resultOK)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

// KeepHidden shows a problem again that was over, whether anybody gets mails and opens the dashboard or not, until ctx ends.
func KeepHidden(ctx context.Context, d Deps) {
	s := askedForStatus(d, lookAtServer)
	for {
		if err := s.forgetHidden(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("a hidden problem can stay hidden although it was over", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(hiddenLook):
		}
	}
}

// forgetHidden takes out what is known to be over. One that is still there at another level is not.
func (s *server) forgetHidden(ctx context.Context) error {
	hidden, err := s.Store.HiddenProblems(ctx)
	if err != nil || len(hidden) == 0 {
		return err
	}
	h, err := s.health(ctx)
	if err != nil {
		return err
	}
	there := map[store.HiddenProblem]bool{} // without a level
	r := status.Report{About: status.AboutServer}
	h.addTo(&r)
	for _, p := range r.Problems {
		for _, name := range notify.NamesOf(p) {
			there[store.HiddenProblem{Key: p.Key, Site: r.FirstNames.First(p.Site), Name: r.FirstNames.First(name)}] = true
		}
	}
	var over []store.HiddenProblem
	for e := range hidden {
		// A warning about backups has the site as a name.
		if !there[store.HiddenProblem{Key: e.Key, Site: e.Site, Name: e.Name}] && !r.CanHave(e.Key, r.FirstNames.Called(cmp.Or(e.Site, e.Name))) {
			over = append(over, e)
		}
	}
	return s.Store.ShowProblems(ctx, over...)
}
