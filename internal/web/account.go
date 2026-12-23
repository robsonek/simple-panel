package web

import (
	"context"
	"net/http"

	"github.com/robsonek/simple-panel/internal/auth"
)

type accountForm struct {
	Changed bool              // the password has just been changed
	Error   string            // about the form as a whole
	Errors  map[string]string // by field
}

func (s *server) accountPage(w http.ResponseWriter, r *http.Request) error {
	return s.render(w, r, http.StatusOK, "account", "Account", accountForm{Changed: r.Form.Has("changed")})
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request) error {
	again := func(status int, form accountForm) error {
		return s.render(w, r, status, "account", "Account", form)
	}
	next := r.PostForm.Get("password")
	if next != r.PostForm.Get("password2") {
		return again(http.StatusUnprocessableEntity, accountForm{Errors: map[string]string{"password2": passwordsDiffer}})
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout)
	defer cancel()
	session := visitOf(r).session
	cookie, err := s.Auth.ChangePassword(ctx, session, r.PostForm.Get("current"), next, r.PostForm.Get("code"))
	if err == auth.ErrPasswordLength {
		return again(http.StatusUnprocessableEntity, accountForm{Errors: map[string]string{"password": sentence(err)}})
	}
	if err != nil {
		status, message, result, ok := refusal(ctx, err, "Wrong current password or code. Each code works once, so wait for a new one if you have just used it.")
		if !ok {
			return err
		}
		s.audit(r, session.Login, "password.change", session.Login, result)
		return again(status, accountForm{Error: message})
	}
	s.audit(r, session.Login, "password.change", session.Login, resultOK)
	http.SetCookie(w, cookie) // the session goes on with another token
	http.Redirect(w, r, "/account?changed", http.StatusSeeOther)
	return nil
}
