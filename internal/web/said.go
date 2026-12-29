package web

import (
	"crypto/rand"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/web/texts"
)

// After a form, the browser is led to a page that says what was done. The address of that page has a number for it, which nobody
// can guess, and only the session that has sent the form hears the note, once. So an address alone, which anybody can put into a
// mail, never makes the panel say that something was done, and a GET changes nothing for whoever does not know the number. The
// notes are only in memory: after a restart of the panel the page says nothing, and shows how it is all the same.

const (
	saidField = "said" // in the address
	saidLife  = 5 * time.Minute
	maxSaid   = 1000 // for all sessions together
)

type saidNote struct {
	session string // auth.Session.ID
	path    string // of the page
	note    texts.Text
	until   time.Time
}

type saidOnce struct {
	mu    sync.Mutex
	notes map[string]saidNote // by the number in the address
}

// add keeps a note for a session and returns the address of the page that says it. If there are too many, that is the page alone.
func (o *saidOnce) add(session, path string, note texts.Text, now time.Time) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	maps.DeleteFunc(o.notes, func(_ string, n saidNote) bool { return !now.Before(n.until) })
	if len(o.notes) >= maxSaid {
		return path
	}
	if o.notes == nil {
		o.notes = map[string]saidNote{}
	}
	number := rand.Text()
	o.notes[number] = saidNote{session, path, note, now.Add(saidLife)}
	return path + "?" + saidField + "=" + number
}

// take returns the note with a number and forgets it, or nil if it is not for this session and page.
func (o *saidOnce) take(number, session, path string, now time.Time) texts.Text {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, ok := o.notes[number]
	if !ok || n.session != session || n.path != path || !now.Before(n.until) {
		return nil
	}
	delete(o.notes, number)
	return n.note
}

// sayOnce leads to a page that says what was done. session is the ID of the one that hears it.
func (s *server) sayOnce(w http.ResponseWriter, r *http.Request, session, path string, note texts.Text) {
	http.Redirect(w, r, s.said.add(session, path, note, s.now()), http.StatusSeeOther)
}

// wasDone returns what sayOnce has left for this page, or nil.
func (s *server) wasDone(r *http.Request) texts.Text {
	return s.said.take(r.Form.Get(saidField), visitOf(r).session.ID(), r.URL.Path, s.now())
}
