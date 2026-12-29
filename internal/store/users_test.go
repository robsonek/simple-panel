package store

import (
	"errors"
	"testing"
)

// An account from before the update leaves its language to the browser, in the sessions that it has as well.
func TestTheLanguageOfAnAccount(t *testing.T) {
	s := withUser(t)
	want := func(what, admin, other string) {
		t.Helper()
		for login, want := range map[string]string{"admin": admin, "other": other} {
			if u, err := s.UserByLogin(t.Context(), login); u.Language != want || err != nil {
				t.Errorf("%s: %s has %q, %v, want %q", what, login, u.Language, err, want)
			}
		}
		if session, err := s.SessionByHash(t.Context(), testSession); session.User.Language != admin || err != nil {
			t.Errorf("%s: the session has %q, %v, want %q", what, session.User.Language, err, admin)
		}
	}
	want("after the update", "", "")
	if err := s.SetLanguage(t.Context(), 1, "pl"); err != nil {
		t.Fatal(err)
	}
	want("one has chosen", "pl", "")
	if err := s.SetLanguage(t.Context(), 1, ""); err != nil {
		t.Fatal(err)
	}
	want("and taken it back", "", "")
	if err := s.SetLanguage(t.Context(), 3, "pl"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an account that is gone: %v", err)
	}
}
