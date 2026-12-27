package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
)

type accountForm struct {
	Changed bool              // the password has just been changed
	Error   string            // about the form as a whole
	Errors  map[string]string // by field

	Passkeys passkeyList

	Accounts []store.Account
	Links    []store.Invitation
}

// renderAccount shows the page with all accounts of the panel.
func (s *server) renderAccount(w http.ResponseWriter, r *http.Request, status int, form accountForm) error {
	var err error
	if form.Accounts, form.Links, err = s.Auth.Accounts(r.Context()); err != nil {
		return err
	}
	form.Passkeys.Domain = placeOf(r).Domain()
	if form.Passkeys.Rows, err = s.Auth.Passkeys(r.Context(), visitOf(r).session); err != nil {
		return err
	}
	return s.render(w, r, status, "account", "Account", form)
}

func (s *server) accountPage(w http.ResponseWriter, r *http.Request) error {
	form := accountForm{Changed: r.Form.Has("changed")}
	for query, note := range passkeyNotes {
		if r.Form.Has(query) {
			form.Passkeys.Note = note
		}
	}
	return s.renderAccount(w, r, http.StatusOK, form)
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request) error {
	again := func(status int, form accountForm) error {
		return s.renderAccount(w, r, status, form)
	}
	next := r.PostForm.Get("password")
	if next != r.PostForm.Get("password2") {
		return again(http.StatusUnprocessableEntity, accountForm{Errors: map[string]string{"password2": passwordsDiffer}})
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout)
	defer cancel()
	session := visitOf(r).session
	const what = "Change the password"
	current, code, signed := r.PostForm.Get("current"), r.PostForm.Get("code"), r.PostForm.Get(confirmPasskeyField)
	r.PostForm.Del("code")
	r.PostForm.Del(confirmPasskeyField)
	if signed == beginPasskey {
		return s.beginConfirmation(w, r, what, "")
	}
	var cookie *http.Cookie
	result := resultOK
	var err error
	switch {
	case code == "" && (signed == "" || signed == askQuestion):
		// Nobody has tried to guess anything.
		return again(http.StatusUnprocessableEntity, accountForm{Error: "Enter a new code to confirm this."})
	case code == "":
		var name string
		cookie, name, err = s.Auth.ChangePasswordWithPasskey(ctx, session, current, next, passkeyAnswer(r, what, "", signed))
		result = byPasskey(name)
	default:
		cookie, err = s.Auth.ChangePassword(ctx, session, current, next, code)
	}
	if errors.Is(err, auth.ErrPasswordLength) {
		return again(http.StatusUnprocessableEntity, accountForm{Errors: map[string]string{"password": sentence(err)}})
	}
	if err != nil {
		wrong := "Wrong current password or code. Each code works once, so wait for a new one if you have just used it."
		if code == "" {
			wrong = "Wrong current password, or the panel does not accept this passkey here."
		}
		status, message, result, ok := passkeyRefusal(ctx, err, wrong)
		if !ok {
			return err
		}
		if result != "" {
			s.audit(r, session.Login, "password.change", session.Login, result)
		}
		return again(status, accountForm{Error: message})
	}
	s.audit(r, session.Login, "password.change", session.Login, result)
	http.SetCookie(w, cookie) // the session goes on with another token
	http.Redirect(w, r, "/account?changed", http.StatusSeeOther)
	return nil
}
