package web

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	codeField = "confirm_code" // the code that confirms an operation
	backField = "confirm_back" // where the user came from
	readField = "confirm_read" // which question the user has read, see questionID

	// codeHint is beside every field for a code but that of the login.
	codeHint = "From your authenticator app, or one of your recovery codes. Each code works once, and a new one comes every 30 seconds."
)

// confirm checks and uses up the code of a request to a route that needs one, and takes it
// out of the form. Unless the request is confirmed, it has answered with a page that asks for
// the code, or returns an error. For a route that only asks, whoever has read the question has
// confirmed it.
func (s *server) confirm(w http.ResponseWriter, r *http.Request, rt route) (confirmed bool, err error) {
	var description string
	if rt.prepare != nil {
		var ok bool
		if description, ok, err = rt.prepare(w, r); !ok || err != nil {
			return false, err
		}
	}
	code := r.PostForm.Get(codeField)
	back := localPath(r.PostForm.Get(backField))
	asked, read := r.PostForm.Has(readField), r.PostForm.Get(readField)
	r.PostForm.Del(codeField)
	r.PostForm.Del(backField)
	r.PostForm.Del(readField)
	if rt.prepare != nil && description == "" {
		return true, nil // it needs no code this time
	}

	status, message := http.StatusOK, ""
	onlyAsks := rt.asks != "" && !visitOf(r).needsCode
	switch {
	case onlyAsks && asked && read == questionID(description):
		return true, nil
	case rt.asks != "" && asked && read != questionID(description) && code == "":
		status, message = http.StatusConflict, "What this does has changed since you have read it. Read it again, and then confirm it."
	case onlyAsks:
	case code == "" && rt.askAgain != nil:
		status, message = http.StatusUnprocessableEntity, "Enter a new code to confirm this."
	case code == "":
	case asked && read != questionID(description):
		status, message = http.StatusConflict, "What this does has changed since you have read it. Read it again, and then confirm it. Your code was not used."
	default:
		session := visitOf(r).session
		err := s.Auth.Reauth(r.Context(), session, code)
		if err == nil {
			return true, nil
		}
		var result string
		var ok bool
		if status, message, result, ok = refusal(r.Context(), err, "Wrong code. Each code works once, so wait for a new one if you have just used it."); !ok {
			return false, err
		}
		s.audit(r, session.Login, "confirm", rt.destructive+rt.asks, result)
	}
	if rt.askAgain != nil {
		return false, rt.askAgain(w, r, status, message)
	}
	if back == "" {
		if from, err := url.Parse(r.Referer()); err == nil && from.Host == r.Host {
			back = localPath(from.RequestURI())
		}
	}
	for _, name := range rt.unechoed {
		r.PostForm.Del(name)
	}
	destroys := slices.ContainsFunc([]string{"Delete ", "Remove ", "Restore "}, func(verb string) bool { return strings.HasPrefix(rt.destructive, verb) })
	return false, s.render(w, r, status, "confirm", rt.destructive+rt.asks, struct {
		Action, Description, CodeError, Back string
		NeedsCode                            bool
		Read                                 string
		Fields                               url.Values
		Destroys                             bool // something that cannot be had back
	}{r.URL.RequestURI(), description, message, back, !onlyAsks, questionID(description), r.PostForm, destroys})
}

// questionPart is a paragraph of a question, or a list.
type questionPart struct {
	Text   string
	Points []questionPoint
}

type questionPoint struct{ Title, Text string }

// questionParts splits a question into its lines. Those that begin with "- " and a title are the
// points of a list: "- Stays: its settings."
func questionParts(description string) []questionPart {
	var parts []questionPart
	for line := range strings.FieldsFuncSeq(description, func(r rune) bool { return r == '\n' }) {
		point, isPoint := strings.CutPrefix(line, "- ")
		title, text, titled := strings.Cut(point, ": ")
		if !isPoint || !titled {
			parts = append(parts, questionPart{Text: line})
			continue
		}
		if len(parts) == 0 || parts[len(parts)-1].Points == nil {
			parts = append(parts, questionPart{})
		}
		last := &parts[len(parts)-1]
		last.Points = append(last.Points, questionPoint{title, text})
	}
	return parts
}

// questionID tells a question from any other one. The text itself can be too long to be sent
// back together with the form that it is about.
func questionID(description string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(description)))
}

// localPath returns path if it leads to this server, and "" otherwise.
func localPath(path string) string {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.Contains(path, `\`) {
		return ""
	}
	return path
}
