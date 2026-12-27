package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/robsonek/simple-panel/internal/auth"
)

// LoginFailedFormat is the line that is logged for each login with wrong credentials, with
// the address of the client. fail2ban reads it. Every other line of the log starts
// with something else, and this one contains nothing that the client chose.
const LoginFailedFormat = "%s login failed"

// banNote says what the jails of the setup do with those lines, unless the owner has
// changed them. See internal/setup/templates/fail2ban-jails.conf.tmpl.
const banNote = " After five failures within ten minutes, the server can close the panel to your address for an hour. SSH stays open."

const tooManyLogins = "This was not checked, because too many attempts have failed before it. Try again in 15 minutes. If the panel stops answering you, it answers your address again within an hour."

type loginForm struct {
	Login, Error string
	PasskeyError string

	Passkeys  bool // there are some for the domain at which the panel is open
	Elsewhere bool // there are only some for another one
}

// renderLogin shows the page for the sign-in. That there are passkeys, but not for whom, is known to
// everybody who gets here.
func (s *server) renderLogin(w http.ResponseWriter, r *http.Request, status int, form loginForm) error {
	var err error
	if form.Passkeys, form.Elsewhere, err = s.Auth.PasskeysWork(r.Context(), placeOf(r)); err != nil {
		return err
	}
	return s.render(w, r, status, "login", "Sign in", form)
}

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) error {
	switch _, err := s.Auth.SessionFromRequest(r); {
	case err == nil:
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	case errors.Is(err, auth.ErrNoSession):
		if loadAgain(w, r) {
			return nil
		}
		return s.renderLogin(w, r, http.StatusOK, loginForm{})
	default:
		return err
	}
}

func (s *server) login(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout)
	defer cancel()
	typed := r.PostForm.Get("login")
	addr := visitOf(r).addr
	cookie, account, err := s.Auth.Login(ctx, typed, r.PostForm.Get("password"), r.PostForm.Get("code"), addr)
	if err != nil {
		status, message, result, ok := refusal(ctx, err, "Wrong login, password or code.")
		if !ok {
			return err
		}
		// What was not checked says nothing about who sent it.
		switch result {
		case resultInvalid:
			s.failedLogins.Printf(LoginFailedFormat, addr)
			message += banNote
		case resultTooMany:
			message = tooManyLogins
		}
		s.audit(r, actor(account), "login", actor(account), result)
		return s.renderLogin(w, r, status, loginForm{Login: typed, Error: message})
	}
	s.audit(r, actor(account), "login", actor(account), resultOK)
	http.SetCookie(w, cookie)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) error {
	session := visitOf(r).session
	if err := s.Auth.Logout(r.Context(), session); err != nil {
		return err
	}
	s.audit(r, session.Login, "logout", session.Login, resultOK)
	http.SetCookie(w, auth.ExpiredCookie())
	http.Redirect(w, r, "/login", http.StatusSeeOther)
	return nil
}
