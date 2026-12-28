package notify

import (
	"testing"

	"github.com/robsonek/simple-panel/internal/status"
)

// Walk is walk for the tests in package notify_test, which can use package web.
type Walk struct{ *walk }

func NewWalk(t *testing.T) Walk { return Walk{newWalk(t)} }

// Look returns the titles and the text of the mail after a look, or "" and "".
func (w Walk) Look(r status.Report) (titles, text string) {
	if titles = w.look(r); titles != "" {
		_, text = tells(w.last, "web1", "", false)
	}
	return titles, text
}

// OfServer returns how many problems count for the server and not for a site.
func (w Walk) OfServer() int { return newRoom(w.m.Things).sites[""] }
