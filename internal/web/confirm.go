package web

import (
	"net/http"
	"net/url"
	"strings"
)

const (
	codeField = "confirm_code" // the code that confirms an operation
	backField = "confirm_back" // where the user came from
	readField = "confirm_read" // the question that the user has read
)

// confirm checks and uses up the code of a request to a route that needs one, and takes it
// out of the form. Unless the request is confirmed, it has answered with a page that asks for
// the code, or returns an error.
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
	// Browsers send the end of a line as CR LF.
	asked, read := r.PostForm.Has(readField), strings.ReplaceAll(r.PostForm.Get(readField), "\r\n", "\n")
	r.PostForm.Del(codeField)
	r.PostForm.Del(backField)
	r.PostForm.Del(readField)
	if rt.prepare != nil && description == "" {
		return true, nil // it needs no code this time
	}

	status, message := http.StatusOK, ""
	switch {
	case code == "" && rt.askAgain != nil:
		status, message = http.StatusUnprocessableEntity, "Enter a new code to confirm this."
	case code == "":
	case asked && read != description:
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
		s.audit(r, session.Login, "confirm", rt.destructive, result)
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
	return false, s.render(w, r, status, "confirm", rt.destructive, struct {
		Action, Description, CodeError, Back string
		Fields                               url.Values
		Destroys                             bool // something that cannot be had back
	}{r.URL.RequestURI(), description, message, back, r.PostForm, strings.HasPrefix(rt.destructive, "Delete") || strings.HasPrefix(rt.destructive, "Remove")})
}

// localPath returns path if it leads to this server, and "" otherwise.
func localPath(path string) string {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.Contains(path, `\`) {
		return ""
	}
	return path
}
