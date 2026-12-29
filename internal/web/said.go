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
// can guess, and only the session that has sent the form hears the note, until a page has shown it, and one page alone. So an address alone, which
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
	by      *http.Request // which is making the page that says it, or nil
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
	o.notes = append(o.notes, saidNote{number, session, path, note, now.Add(saidLife), nil})
	return path + "?" + saidField + "=" + number
}

// reserve returns the note with a number for the request that makes the page, or nil if it is not for this session and page, or
// if another request is making that page with it.
func (o *saidOnce) reserve(number, session, path string, now time.Time, by *http.Request) texts.Text {
	o.mu.Lock()
	defer o.mu.Unlock()
	i := slices.IndexFunc(o.notes, func(n saidNote) bool {
		return n.number == number && n.session == session && n.path == path && now.Before(n.until)
	})
	// The context of a request ends with it, also if its browser has left or its page was never finished.
	if i < 0 || o.notes[i].by != nil && o.notes[i].by.Context().Err() == nil {
		return nil
	}
	o.notes[i].by = by
	return o.notes[i].note
}

// settle ends the reservation of a request. The note is forgotten if the page has said it.
func (o *saidOnce) settle(by *http.Request, said bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	i := slices.IndexFunc(o.notes, func(n saidNote) bool { return n.by == by })
	switch {
	case i < 0: // it is settled, or another request has it by now
	case said:
		o.notes = slices.Delete(o.notes, i, i+1)
	default:
		o.notes[i].by = nil
	}
}

// sayOnce leads to a page that says what was done. session is the ID of the one that hears it.
func (s *server) sayOnce(w http.ResponseWriter, r *http.Request, session, path string, note texts.Text) {
	http.Redirect(w, r, s.said.add(session, path, note, s.now()), http.StatusSeeOther)
}

// wasDone returns what sayOnce has left for this page, or nil, and keeps it from every other request until giveBack, which is
// called when the handler returns. A page that has shown the note calls wasSaid before that. After an error, or in a state in which
// the page cannot say it, it is there for the next time that the address is loaded. Whoever only asks for the head of a page sees
// no note.
func (s *server) wasDone(r *http.Request) (note texts.Text, giveBack func()) {
	giveBack = func() { s.said.settle(r, false) }
	if r.Method != http.MethodGet {
		return nil, giveBack
	}
	return s.said.reserve(r.Form.Get(saidField), visitOf(r).session.ID(), r.URL.Path, s.now(), r), giveBack
}

// wasSaid forgets the note of a page that was sent. If the page was cut off on its way, the note stays. What nginx has taken and
// the browser has not, nobody can know here.
func (s *server) wasSaid(w http.ResponseWriter, r *http.Request) {
	if err := http.NewResponseController(w).Flush(); err == nil && r.Context().Err() == nil {
		s.said.settle(r, true)
	}
}
