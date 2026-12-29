package web

import (
	"crypto/rand"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/web/texts"
)

// After a form, the browser is led to a page that says what was done. The address of that page has a number for it, which nobody
// can guess, and only the session that has sent the form hears the note, until a page has shown it. So an address alone, which
// anybody can put into a mail, never makes the panel say that something was done, and a GET changes nothing for whoever does not
// know the number. The notes are only in memory: after a restart of the panel the page says nothing, and shows how it is all the
// same.

const (
	saidField    = "said" // in the address
	saidLife     = 5 * time.Minute
	saidPerOwner = 8 // for one session, of which the oldest gives way
	maxSaid      = 1000
)

type saidNote struct {
	number  string // in the address
	session string // auth.Session.ID
	path    string // of the page
	note    texts.Text
	until   time.Time
}

// saidOnce has the notes that no page has shown yet, the oldest first.
type saidOnce struct {
	mu    sync.Mutex
	notes []saidNote
}

// add keeps a note for a session and returns the address of the page that says it. If all sessions together have too many, that
// is the page alone.
func (o *saidOnce) add(session, path string, note texts.Text, now time.Time) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.notes = slices.DeleteFunc(o.notes, func(n saidNote) bool { return !now.Before(n.until) })
	of := func(n saidNote) bool { return n.session == session }
	own := 0
	for _, n := range o.notes {
		if of(n) {
			own++
		}
	}
	if own >= saidPerOwner {
		oldest := slices.IndexFunc(o.notes, of)
		o.notes = slices.Delete(o.notes, oldest, oldest+1)
	}
	if len(o.notes) >= maxSaid {
		return path
	}
	number := rand.Text()
	o.notes = append(o.notes, saidNote{number, session, path, note, now.Add(saidLife)})
	return path + "?" + saidField + "=" + number
}

// find returns the note with a number, or nil if it is not for this session and page. forget says that a page has shown it.
func (o *saidOnce) find(number, session, path string, now time.Time, forget bool) texts.Text {
	o.mu.Lock()
	defer o.mu.Unlock()
	i := slices.IndexFunc(o.notes, func(n saidNote) bool {
		return n.number == number && n.session == session && n.path == path && now.Before(n.until)
	})
	if i < 0 {
		return nil
	}
	note := o.notes[i].note
	if forget {
		o.notes = slices.Delete(o.notes, i, i+1)
	}
	return note
}

// sayOnce leads to a page that says what was done. session is the ID of the one that hears it.
func (s *server) sayOnce(w http.ResponseWriter, r *http.Request, session, path string, note texts.Text) {
	http.Redirect(w, r, s.said.add(session, path, note, s.now()), http.StatusSeeOther)
}

// wasDone returns what sayOnce has left for this page, or nil. A page that has shown it calls wasSaid. An error, or a state in
// which the page cannot say it, leaves it for the next time that the address is loaded.
func (s *server) wasDone(r *http.Request) texts.Text { return s.findSaid(r, false) }

func (s *server) wasSaid(r *http.Request) { s.findSaid(r, true) }

func (s *server) findSaid(r *http.Request, forget bool) texts.Text {
	return s.said.find(r.Form.Get(saidField), visitOf(r).session.ID(), r.URL.Path, s.now(), forget)
}
