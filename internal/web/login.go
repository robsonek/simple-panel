package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// LoginFailedFormat is the line that is logged for each login with wrong credentials, with
// the address of the client. fail2ban reads it. Every other line of the log starts
// with something else, and this one contains nothing that the client chose.
const LoginFailedFormat = "%s login failed"

type loginForm struct {
	Login        string
	Error        texts.Text
	PasskeyError texts.Text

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
	return s.render(w, r, status, "login", texts.Of("login.title"), form)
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
	cookie, account, err := s.Auth.LoginKnown(ctx, typed, r.PostForm.Get("password"), r.PostForm.Get("code"), addr, auth.KnownMark(r))
	if err != nil {
		status, message, result, ok := refusal(ctx, err, texts.Of("login.wrong"))
		if !ok {
			return err
		}
		// What was not checked says nothing about who sent it. The text login.refused says what the jails of the setup do with
		// the lines, unless the owner has changed them. See internal/setup/templates/fail2ban-jails.conf.tmpl.
		switch result {
		case resultInvalid:
			s.failedLogins.Printf(LoginFailedFormat, addr)
			message = texts.Of("login.refused", "reason", message)
		case resultTooMany:
			message = texts.Of("login.too_many")
		}
		s.audit(r, actor(account), "login", actor(account), result)
		return s.renderLogin(w, r, status, loginForm{Login: typed, Error: message})
	}
	s.audit(r, actor(account), "login", actor(account), resultOK)
	http.SetCookie(w, cookie)
	s.knowBrowser(w, r, account)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

// knowBrowser gives the browser what LoginKnown wants, for the next sign-in. Without it that goes on as for everybody.
func (s *server) knowBrowser(w http.ResponseWriter, r *http.Request, account string) {
	cookie, err := s.Auth.KnownBrowser(r.Context(), account)
	if err != nil {
		s.Log.Error("the browser gets no attempts of its own", "error", err)
		return
	}
	http.SetCookie(w, cookie)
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
