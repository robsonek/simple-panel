package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// passkeyField is what the browser has answered to a question for a passkey, as JSON. A script
// fills it in: without one there are no passkeys, and everything goes on with codes.
const passkeyField = "passkey"

// placeOf returns where the browser has the panel open. The reverse proxy only lets the domain of the
// panel and addresses through, and passes the port on.
func placeOf(r *http.Request) auth.Place { return auth.PlaceOf(r.Host) }

// askBrowser sends what a script gives to the browser to ask for a passkey.
func askBrowser(w http.ResponseWriter, options []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(options) // unless the visitor has left
}

// beginPasskeyLogin is a POST, because the panel remembers what it has asked.
func (s *server) beginPasskeyLogin(w http.ResponseWriter, r *http.Request) error {
	options, err := s.Auth.BeginPasskeyLogin(placeOf(r), visitOf(r).addr)
	if errors.Is(err, auth.ErrPasskeysBusy) {
		return &statusError{http.StatusServiceUnavailable, aboutAuth(err)}
	}
	if err != nil {
		return err
	}
	askBrowser(w, options)
	return nil
}

func (s *server) passkeyLogin(w http.ResponseWriter, r *http.Request) error {
	addr := visitOf(r).addr
	cookie, account, name, err := s.Auth.PasskeyLogin(r.Context(), placeOf(r), r.PostForm.Get(passkeyField), addr)
	if err == nil {
		s.audit(r, actor(account), "login", actor(account), byPasskey(name))
		s.knowBrowser(w, r, account)
		http.SetCookie(w, cookie)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}
	status, message, result, ok := passkeyRefusal(r.Context(), err, texts.Of("login.passkey_refused"))
	if !ok {
		return err
	}
	switch result {
	case resultInvalid, resultPasskeyCount:
		s.failedLogins.Printf(LoginFailedFormat, addr)
		message = texts.Of("login.refused", "reason", message)
	case resultTooMany:
		message = texts.Of("login.too_many")
	}
	if result != "" {
		s.audit(r, actor(account), "login", actor(account), result)
	}
	return s.renderLogin(w, r, status, loginForm{PasskeyError: message})
}

// hasPasskey reports whether the user of a session has a passkey that works where the panel is open.
func (s *server) hasPasskey(r *http.Request) (bool, error) {
	session, domain := visitOf(r).session, placeOf(r).Domain()
	if session == nil || domain == "" {
		return false, nil
	}
	list, err := s.Auth.Passkeys(r.Context(), session)
	return slices.ContainsFunc(list, func(p store.Passkey) bool { return p.Domain == domain }), err
}

// byPasskey is the result in the audit log for what somebody has done with a passkey. The name was
// chosen by the owner of the account.
func byPasskey(name string) string { return resultOK + ", with the passkey " + name }

// passkeyRefusal is refusal for a passkey. The result is empty if there is nothing to record: nobody
// has tried anything.
func passkeyRefusal(ctx context.Context, err error, wrong texts.Text) (status int, message texts.Text, result string, ok bool) {
	switch {
	case errors.Is(err, auth.ErrPasskeyExpired):
		return http.StatusUnprocessableEntity, aboutAuth(err), "", true
	case errors.Is(err, auth.ErrPasskeyCount):
		return http.StatusUnprocessableEntity, aboutAuth(err), resultPasskeyCount, true
	}
	return refusal(ctx, err, wrong)
}

// passkeyList is the part of the page Account about the passkeys of whoever looks at it.
type passkeyList struct {
	Domain  string // at which the panel is open, "" if it is an address
	Rows    []store.Passkey
	Name    string     // that was typed for a new one
	Error   texts.Text // about the name
	Refused texts.Text // about the password and the code
	Problem texts.Text // about what the browser has sent
}

// Open reports whether the form for a new passkey is unfolded: it has come back.
func (l passkeyList) Open() bool { return l.Name != "" || l.Error != nil || l.Refused != nil }

// newPasskey is the page on which the browser makes a passkey.
type newPasskey struct {
	Name    string
	Options string // for the script
}

// addPasskey sends the browser the permission to add one passkey. That is a way in that stays, so the form
// asks for the password and a code, as the one for a new password does, and there is no question that
// something else could answer.
func (s *server) addPasskey(w http.ResponseWriter, r *http.Request) error {
	place, session := placeOf(r), visitOf(r).session
	if place.Domain() == "" {
		return &statusError{http.StatusConflict, texts.Of("account.not_at_address")}
	}
	form := passkeyList{Name: r.PostForm.Get("name")}
	again := func(status int) error { return s.renderAccount(w, r, status, accountForm{Passkeys: form}) }
	if r.PostForm.Get(confirmPasskeyField) != "" {
		// No script of the panel sends that. Whatever it is, it must not go on with a code that is beside it.
		form.Refused = texts.Of("account.not_with_passkey")
		return again(http.StatusUnprocessableEntity)
	}
	name, err := auth.PasskeyLabel(form.Name)
	var options []byte
	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout)
	defer cancel()
	if err == nil {
		options, err = s.Auth.BeginPasskeyCreation(ctx, session, place, name, r.PostForm.Get("current"), r.PostForm.Get("code"))
	}
	for _, known := range []error{auth.ErrPasskeyLabel, auth.ErrPasskeyName, auth.ErrTooManyPasskeys} {
		if errors.Is(err, known) {
			form.Error = aboutAuth(err)
			return again(http.StatusUnprocessableEntity)
		}
	}
	if errors.Is(err, auth.ErrPasskeysBusy) {
		form.Refused = texts.Of("account.too_many_at_once")
		return again(http.StatusServiceUnavailable)
	}
	if err != nil {
		status, message, result, ok := refusal(ctx, err, texts.Of("account.wrong_for_passkey"))
		if !ok {
			return err
		}
		s.audit(r, session.Login, "passkey.add", session.Login, result)
		form.Refused = message
		return again(status)
	}
	return s.render(w, r, http.StatusOK, "account_passkey", texts.Of("account_passkey.title"), newPasskey{name, string(options)})
}

// createPasskey stores what the browser has made. It asks for nothing, because it only takes the answer
// to what addPasskey has sent to this session.
func (s *server) createPasskey(w http.ResponseWriter, r *http.Request) error {
	s.refusals.flush(time.Now()) // so that what came before stands before it, see audit
	name, err := s.Auth.CreatePasskey(r.Context(), visitOf(r).session, placeOf(r), r.PostForm.Get(passkeyField), visitOf(r).addr)
	if errors.Is(err, auth.ErrPasskeyFormat) && name != "" {
		// A page at another address may have got the browser to do this.
		s.audit(r, visitOf(r).session.Login, "passkey.add", name, "refused")
	}
	for _, known := range []error{auth.ErrPasskeyExpired, auth.ErrPasskeyFormat, auth.ErrPasskeyKnown, auth.ErrPasskeyName, auth.ErrTooManyPasskeys} {
		if errors.Is(err, known) {
			return s.renderAccount(w, r, http.StatusUnprocessableEntity, accountForm{Passkeys: passkeyList{Problem: texts.Of("account.not_added", "reason", aboutAuth(err))}})
		}
	}
	if err != nil {
		return err
	}
	s.sayOnce(w, r, visitOf(r).session.ID(), "/account", texts.Of("account.passkey_added"))
	return nil
}

// passkeyOf returns the passkey in the path of a request. It has to belong to the user.
func (s *server) passkeyOf(r *http.Request) (store.Passkey, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.Passkey{}, store.ErrNotFound
	}
	list, err := s.Auth.Passkeys(r.Context(), visitOf(r).session)
	if err != nil {
		return store.Passkey{}, err
	}
	i := slices.IndexFunc(list, func(p store.Passkey) bool { return p.ID == id })
	if i < 0 {
		return store.Passkey{}, store.ErrNotFound
	}
	return list[i], nil
}

func (s *server) preparePasskeyRemoval(_ http.ResponseWriter, r *http.Request) (texts.Text, bool, error) {
	p, err := s.passkeyOf(r)
	if err != nil {
		return nil, false, err
	}
	return texts.Of("account.ask_remove", "name", texts.Quoted(p.Name), "time", p.CreatedAt), true, nil
}

func (s *server) removePasskey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.passkeyOf(r)
	if err != nil {
		return err
	}
	s.refusals.flush(time.Now())
	if err := s.Auth.RemovePasskey(r.Context(), visitOf(r).session, p, visitOf(r).addr); err != nil {
		return err
	}
	s.sayOnce(w, r, visitOf(r).session.ID(), "/account", texts.Of("account.passkey_removed", "password", "#change-password"))
	return nil
}
