package web

import (
	"context"
	"net/http"

	"github.com/robsonek/simple-panel/internal/auth"
)

// LoginFailedFormat is the line that is logged for each failed login, with the
// address of the client. fail2ban reads it. Every other line of the log starts
// with something else, and this one contains nothing that the client chose.
const LoginFailedFormat = "%s login failed"

type loginForm struct{ Login, Error string }

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) error {
	switch _, err := s.Auth.SessionFromRequest(r); err {
	case nil:
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	case auth.ErrNoSession:
		return s.render(w, r, http.StatusOK, "login", "Sign in", loginForm{})
	default:
		return err
	}
}

func (s *server) login(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout)
	defer cancel()
	typed := r.PostForm.Get("login")
	addr := visitOf(r).addr
	cookie, err := s.Auth.Login(ctx, typed, r.PostForm.Get("password"), r.PostForm.Get("code"), addr)
	if err != nil {
		status, message, result, ok := refusal(ctx, err, "Wrong login, password or code.")
		if !ok {
			return err
		}
		if result != resultBusy {
			s.failedLogins.Printf(LoginFailedFormat, addr)
		}
		account := s.accountName(r, typed)
		s.audit(r, account, "login", account, result)
		return s.render(w, r, status, "login", "Sign in", loginForm{typed, message})
	}
	account := s.accountName(r, typed)
	s.audit(r, account, "login", account, resultOK)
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
