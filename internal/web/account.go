package web

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// fewCodes is how many recovery codes an account can have left before its owner should get new ones.
const fewCodes = 3

type accountForm struct {
	Note   texts.Text            // what has just been done
	Error  texts.Text            // about the form for the password as a whole
	Errors map[string]texts.Text // by its fields

	OtherSessions int // of whoever looks at the page, besides this one
	Codes         int // recovery codes that he has left

	Passkeys passkeyList

	Languages     []option // none if there is nothing to choose
	LanguageError texts.Text

	Accounts []store.Account
	Links    []store.Invitation
}

// PasswordOpen reports whether the form for the password is unfolded: it has come back.
func (f accountForm) PasswordOpen() bool { return f.Error != nil || len(f.Errors) > 0 }

func (f accountForm) FewCodes() bool { return f.Codes <= fewCodes }

func (f accountForm) CodesLeft() texts.Text {
	switch {
	case f.Codes == 0:
		return texts.Of("account.codes_none")
	case f.FewCodes():
		return texts.Of("account.codes_few", "n", f.Codes)
	}
	return texts.Of("account.codes_left", "n", f.Codes)
}

// Language is the chosen one of the list.
func (f accountForm) Language() any {
	for _, o := range f.Languages {
		if o.Selected {
			return o.Label
		}
	}
	return nil // there is always one, see languageOptions
}

// languageOptions lists the languages that an account can have. setting is what it has now.
func (s *server) languageOptions(setting string) []option {
	if len(s.languages) == 1 {
		return nil
	}
	// Also for a language that this version of the panel does not have, because it has the same effect.
	list := []option{{Value: "", Label: texts.Of("account.as_the_browser"), Selected: !s.offered(setting)}}
	for _, o := range s.languages {
		label := texts.Verbatim(o.Name)
		if !o.Finished {
			label = texts.Of("account.unfinished_language", "name", o.Name)
		}
		list = append(list, option{o.Tag, label, o.Tag == setting})
	}
	return list
}

const (
	// Each change of the language has the questions that are open asked again. Somebody with a session alone could keep the owner
	// of the account from confirming anything by going on with that, so an account can change it only so often. Looking through
	// all languages of the list stays below that.
	maxLanguageChanges   = 60
	languageChangePeriod = 10 * time.Minute

	// Nobody may be stuck in a language that he cannot read, so the ways back, to English and to that of the browser, are open after
	// that too. This limit is only against a script: whoever meets it has one of these two already.
	maxLanguageReturns = 600
)

// languageChanges has the times of the last changes of each account, by its ID, and of those that are being stored.
type languageChanges struct {
	mu    sync.Mutex
	times map[int64][]time.Time
}

// begin takes a place for a change that is about to be stored, so that several at the same time do not get past the limit, unless
// there were too many. Whoever could not store it calls undo, and it does not count.
func (c *languageChanges) begin(account int64, tag string, now time.Time) (undo func(), ok bool) {
	limit := maxLanguageChanges
	if tag == "" || tag == texts.English().Tag {
		limit = maxLanguageReturns
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	recent := slices.DeleteFunc(slices.Clone(c.times[account]), func(at time.Time) bool { return now.Sub(at) >= languageChangePeriod })
	if len(recent) >= limit {
		return nil, false
	}
	if c.times == nil {
		c.times = map[int64][]time.Time{}
	}
	c.times[account] = append(recent, now)
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if i := slices.IndexFunc(c.times[account], now.Equal); i >= 0 { // which one of the same time does not matter
			c.times[account] = slices.Delete(c.times[account], i, i+1)
		}
	}, true
}

// changeLanguage takes no code: it gives nobody anything, and changes nothing but the words of this account's pages. The audit log
// names the language, because whoever has not chosen it wants to know.
func (s *server) changeLanguage(w http.ResponseWriter, r *http.Request) error {
	tag, session := r.PostForm.Get("language"), visitOf(r).session
	if tag != "" && !s.offered(tag) || !r.PostForm.Has("language") {
		return s.renderAccount(w, r, http.StatusUnprocessableEntity, accountForm{LanguageError: texts.Of("account.no_such_language")})
	}
	if tag != session.Language {
		undo, ok := s.languageChanges.begin(session.UserID, tag, s.now())
		if !ok {
			return s.renderAccount(w, r, http.StatusTooManyRequests, accountForm{LanguageError: texts.Of("account.language_too_often")})
		}
		if err := s.Auth.SetLanguage(r.Context(), session, tag); err != nil {
			undo()
			return err
		}
		s.audit(r, session.Login, "account.language", session.Login+": "+cmp.Or(tag, "as the browser"), resultOK)
	}
	s.sayOnce(w, r, session.ID(), "/account", texts.Of("account.language_changed"))
	return nil
}

// renderAccount shows the page with all accounts of the panel.
func (s *server) renderAccount(w http.ResponseWriter, r *http.Request, status int, form accountForm) error {
	var err error
	if form.Accounts, form.Links, err = s.Auth.Accounts(r.Context()); err != nil {
		return err
	}
	session := visitOf(r).session
	for _, account := range form.Accounts {
		if account.Login == session.Login {
			form.OtherSessions = max(account.Sessions-1, 0) // this one can have ended meanwhile
		}
	}
	if form.Codes, err = s.Auth.RecoveryCodes(r.Context(), session); err != nil {
		return err
	}
	form.Languages = s.languageOptions(session.Language)
	form.Passkeys.Domain = placeOf(r).Domain()
	if form.Passkeys.Rows, err = s.Auth.Passkeys(r.Context(), session); err != nil {
		return err
	}
	return s.render(w, r, status, "account", texts.Of("account.title"), form)
}

func (s *server) accountPage(w http.ResponseWriter, r *http.Request) error {
	note, giveBack := s.wasDone(r)
	defer giveBack()
	form := accountForm{Note: note}
	if err := s.renderAccount(w, r, http.StatusOK, form); err != nil {
		return err
	}
	if form.Note != nil {
		s.wasSaid(w, r)
	}
	return nil
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request) error {
	again := func(status int, form accountForm) error {
		return s.renderAccount(w, r, status, form)
	}
	next := r.PostForm.Get("password")
	if next != r.PostForm.Get("password2") {
		return again(http.StatusUnprocessableEntity, accountForm{Errors: map[string]texts.Text{"password2": texts.Of("common.passwords_differ")}})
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
	case signed == askQuestion || code == "" && signed == "":
		// Nobody has tried to guess anything.
		return again(http.StatusUnprocessableEntity, accountForm{Error: texts.Of("common.code_missing")})
	case code == "":
		var name string
		cookie, name, err = s.Auth.ChangePasswordWithPasskey(ctx, session, current, next, passkeyAnswer(r, what, "", signed))
		result = byPasskey(name)
	default:
		cookie, err = s.Auth.ChangePassword(ctx, session, current, next, code)
	}
	if errors.Is(err, auth.ErrPasswordLength) {
		return again(http.StatusUnprocessableEntity, accountForm{Errors: map[string]texts.Text{"password": aboutAuth(err)}})
	}
	if err != nil {
		wrong := texts.Of("account.wrong")
		if code == "" {
			wrong = texts.Of("account.wrong_with_passkey")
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
	http.SetCookie(w, cookie)          // the session goes on with another token
	s.knowBrowser(w, r, session.Login) // what it had is worth nothing with the new password
	s.sayOnce(w, r, auth.SessionID(cookie), "/account", texts.Of("account.changed"))
	return nil
}
