package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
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
		return &statusError{http.StatusServiceUnavailable, sentence(err)}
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
		s.audit(r, actor(account), "login", actor(account), fmt.Sprintf("%s, with the passkey %s", resultOK, name))
		http.SetCookie(w, cookie)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}
	status, message, result, ok := passkeyRefusal(r.Context(), err, "The panel does not accept this passkey. If it was removed from your account, delete it in your password manager as well.")
	if !ok {
		return err
	}
	switch result {
	case resultInvalid, resultPasskeyCount:
		s.failedLogins.Printf(LoginFailedFormat, addr)
		message += banNote
	case resultTooMany:
		message = tooManyLogins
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

// passkeyRefusal is refusal for a passkey. The result is empty if there is nothing to record: nobody
// has tried anything.
func passkeyRefusal(ctx context.Context, err error, wrong string) (status int, message, result string, ok bool) {
	switch {
	case errors.Is(err, auth.ErrPasskeyExpired):
		return http.StatusUnprocessableEntity, sentence(err), "", true
	case errors.Is(err, auth.ErrPasskeyCount):
		return http.StatusUnprocessableEntity, sentence(err), resultPasskeyCount, true
	}
	return refusal(ctx, err, wrong)
}

// passkeyList is the part of the page Account about the passkeys of whoever looks at it.
type passkeyList struct {
	Domain  string // at which the panel is open, "" if it is an address
	Rows    []store.Passkey
	Note    string // what has just been done
	Name    string // that was typed for a new one
	Error   string // about the name
	Problem string // about what the browser has sent
}

// newPasskey is the page on which the browser makes a passkey.
type newPasskey struct {
	Name    string
	Options string // for the script
}

// passkeyNotes are what the page Account says after something was done, by the query of its address.
var passkeyNotes = map[string]string{
	"passkey-added":   "The passkey was added. Try it: sign out, and sign in with it.",
	"passkey-removed": "The passkey was removed. Whoever had signed in with it somewhere else is signed out. Delete it in your password manager as well, or it goes on offering it. If you have lost the device, change your password too: that ends the sessions that were opened with a code.",
}

// prepareNewPasskey is asked before a passkey can be made, which is a way in that stays.
func (s *server) prepareNewPasskey(w http.ResponseWriter, r *http.Request) (string, bool, error) {
	place, session := placeOf(r), visitOf(r).session
	if place.Domain() == "" {
		return "", false, &statusError{http.StatusConflict, "Passkeys do not work at an IP address. Open the panel at its domain."}
	}
	typed := r.PostForm.Get("name")
	name, err := auth.PasskeyLabel(typed)
	if err == nil {
		err = s.Auth.CheckNewPasskey(r.Context(), session, place, name)
	}
	for _, known := range []error{auth.ErrPasskeyLabel, auth.ErrPasskeyName, auth.ErrTooManyPasskeys} {
		if errors.Is(err, known) {
			return "", false, s.renderAccount(w, r, http.StatusUnprocessableEntity, accountForm{Passkeys: passkeyList{Name: typed, Error: sentence(err)}})
		}
	}
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("This makes the passkey \"%s\" for the account %s at %s.\nWhoever can unlock the device or the password manager that keeps it can then sign in without your password and confirm everything without a code, until you remove it.",
		name, session.Login, place.Domain()), true, nil
}

// addPasskey comes after the code. What it sends the browser is the permission to add one passkey.
func (s *server) addPasskey(w http.ResponseWriter, r *http.Request) error {
	name, err := auth.PasskeyLabel(r.PostForm.Get("name"))
	if err != nil {
		return err
	}
	options, err := s.Auth.BeginPasskeyCreation(r.Context(), visitOf(r).session, placeOf(r), name)
	if errors.Is(err, auth.ErrPasskeysBusy) {
		return &statusError{http.StatusServiceUnavailable, sentence(err)}
	}
	if err != nil {
		return err
	}
	return s.render(w, r, http.StatusOK, "account_passkey", "Create the passkey", newPasskey{name, string(options)})
}

// createPasskey stores what the browser has made. It asks for no code, because it only takes the answer
// to what addPasskey has sent to this session.
func (s *server) createPasskey(w http.ResponseWriter, r *http.Request) error {
	s.refusals.flush(time.Now()) // so that what came before stands before it, see audit
	_, err := s.Auth.CreatePasskey(r.Context(), visitOf(r).session, placeOf(r), r.PostForm.Get(passkeyField), visitOf(r).addr)
	for _, known := range []error{auth.ErrPasskeyExpired, auth.ErrPasskeyFormat, auth.ErrPasskeyKnown, auth.ErrPasskeyName, auth.ErrTooManyPasskeys} {
		if errors.Is(err, known) {
			return s.renderAccount(w, r, http.StatusUnprocessableEntity, accountForm{Passkeys: passkeyList{Problem: "No passkey was added: " + err.Error() + ". Your device may have kept one nevertheless. The next one that you add takes its place, or you delete it there."}})
		}
	}
	if err != nil {
		return err
	}
	http.Redirect(w, r, "/account?passkey-added", http.StatusSeeOther)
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

func (s *server) preparePasskeyRemoval(_ http.ResponseWriter, r *http.Request) (string, bool, error) {
	p, err := s.passkeyOf(r)
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("This removes the passkey \"%s\" of your account, which was added on %s. Nobody can sign in with it any more, and all other sessions that were opened with it end. You can still sign in with your password and a code.",
		p.Name, p.CreatedAt.UTC().Format("2 Jan 2006, 15:04 UTC")), true, nil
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
	http.Redirect(w, r, "/account?passkey-removed", http.StatusSeeOther)
	return nil
}
