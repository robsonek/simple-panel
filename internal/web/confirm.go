package web

import (
	"net/http"
	"net/url"
	"strings"
)

const (
	codeField = "confirm_code" // the code that confirms a destructive operation
	backField = "confirm_back" // where the user came from
)

// confirm checks and uses up the code of a request to a destructive route, and
// takes it out of the form. Unless the request is confirmed, it has answered
// with a page that asks for the code, or returns an error.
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
	r.PostForm.Del(codeField)
	r.PostForm.Del(backField)

	status, message := http.StatusOK, ""
	if code != "" {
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
	}{r.URL.RequestURI(), description, message, back, r.PostForm})
}

// localPath returns path if it leads to this server, and "" otherwise.
func localPath(path string) string {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.Contains(path, `\`) {
		return ""
	}
	return path
}
