package store

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

var (
	testHandle  = []byte("handle")
	testSession = []byte("session")
)

// withUser has the accounts 1 and 2, each with a session, that were there before there were passkeys.
func withUser(t *testing.T) *Store {
	t.Helper()
	s := openOld(t, 11, `INSERT INTO users (id, login, password_hash, totp_secret, totp_last_step, created_at)
			VALUES (1, 'admin', 'h', x'00', 0, 0), (2, 'other', 'h', x'00', 0, 0);
		INSERT INTO sessions (token_hash, user_id, created_at, last_seen_at) VALUES (CAST('session' AS BLOB), 1, 0, 0), (CAST('other' AS BLOB), 2, 0, 0);`)
	return s
}

func testPasskey(name string) Passkey {
	return Passkey{Name: name, Domain: "panel.example.com", CredentialID: []byte("id of " + name), PublicKey: []byte("key"),
		SignCount: 5, BackupEligible: true, Transports: []string{"internal", "hybrid"}, CreatedAt: testTime}
}

func (s *Store) addPasskey(t *testing.T, name string) {
	t.Helper()
	if err := s.AddPasskey(t.Context(), 1, testSession, testHandle, testPasskey(name), AuditEntry{At: testTime, Action: "passkey.add", Target: name}); err != nil {
		t.Fatal(err)
	}
}

func TestPasskeysAreStored(t *testing.T) {
	s := withUser(t)
	if handle, err := s.PasskeyHandle(t.Context(), 1); err != nil || handle != nil {
		t.Errorf("the handle of an account from before: %q, %v", handle, err)
	}
	s.addPasskey(t, "Laptop")
	want := testPasskey("Laptop")
	want.ID = 1
	list, err := s.Passkeys(t.Context(), 1)
	if err != nil || len(list) != 1 || fmt.Sprint(list[0]) != fmt.Sprint(want) {
		t.Errorf("Passkeys: %v, %v, want %v", list, err, want)
	}
	u, handle, p, err := s.PasskeyByCredential(t.Context(), want.CredentialID)
	if err != nil || u.Login != "admin" || string(handle) != "handle" || fmt.Sprint(p) != fmt.Sprint(want) {
		t.Errorf("PasskeyByCredential: %v, %q, %v, %v", u, handle, p, err)
	}
	if _, _, _, err := s.PasskeyByCredential(t.Context(), []byte("other")); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown one: %v", err)
	}
	if domains, err := s.PasskeyDomains(t.Context()); err != nil || !slices.Equal(domains, []string{"panel.example.com"}) {
		t.Errorf("PasskeyDomains: %q, %v", domains, err)
	}
}

func TestPasskeysThatDoNotFit(t *testing.T) {
	s := withUser(t)
	s.addPasskey(t, "Laptop")
	entries := func() int {
		list, err := s.ListAudit(t.Context(), 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	before := entries()
	same := testPasskey("Phone")
	same.CredentialID = testPasskey("Laptop").CredentialID
	for name, c := range map[string]struct {
		user            int64
		session, handle string
		p               Passkey
		want            error
	}{
		"the same name":           {1, "session", "handle", testPasskey("Laptop"), ErrPasskeyName},
		"the same passkey":        {1, "session", "handle", same, ErrPasskeyKnown},
		"that of another account": {2, "other", "handle 2", same, ErrPasskeyKnown},
		"another handle":          {1, "session", "handle 2", testPasskey("Phone"), ErrStale},
		"no session":              {1, "ended", "handle", testPasskey("Phone"), ErrStale},
		"the session of another":  {1, "other", "handle", testPasskey("Phone"), ErrStale},
	} {
		if err := s.AddPasskey(t.Context(), c.user, []byte(c.session), []byte(c.handle), c.p, AuditEntry{At: testTime}); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if handle, err := s.PasskeyHandle(t.Context(), 2); err != nil || handle != nil {
		t.Errorf("a refused passkey leaves the handle %q, %v", handle, err)
	}
	for i := 2; i <= maxPasskeys; i++ {
		s.addPasskey(t, fmt.Sprint("Number ", i))
	}
	if err := s.CheckNewPasskey(t.Context(), 1, "Phone"); !errors.Is(err, ErrTooManyPasskeys) {
		t.Errorf("CheckNewPasskey with %d: %v", maxPasskeys, err)
	}
	if err := s.AddPasskey(t.Context(), 1, testSession, testHandle, testPasskey("Phone"), AuditEntry{At: testTime}); !errors.Is(err, ErrTooManyPasskeys) {
		t.Errorf("AddPasskey with %d: %v", maxPasskeys, err)
	}
	if got := entries() - before; got != maxPasskeys-1 {
		t.Errorf("%d entries in the audit log for %d passkeys", got, maxPasskeys-1)
	}
}

// Of two signatures that were checked at the same time, the one with the lower number may come last.
func TestSignaturesCountUp(t *testing.T) {
	s := withUser(t)
	s.addPasskey(t, "Laptop")
	s.addPasskey(t, "Phone")
	s.mustExec(t, "UPDATE passkeys SET sign_count = 0 WHERE name = 'Phone'")
	u, err := s.UserByLogin(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		id    int64
		count uint32
		want  error
	}{
		{1, 5, ErrStale}, {1, 0, ErrStale}, {1, 4, ErrStale}, {1, 7, nil}, {1, 6, ErrStale}, {1, 7, ErrStale}, {1, 4294967295, nil},
		{2, 0, nil}, {2, 0, nil}, {2, 1, nil}, {2, 0, ErrStale}, // it has begun to count
		{3, 0, ErrStale},
	} {
		use := &PasskeyUse{ID: step.id, SignCount: step.count, BackedUp: true, At: testTime.Add(time.Hour)}
		if err := s.UseCode(t.Context(), u, Code{Passkey: use}); !errors.Is(err, step.want) {
			t.Errorf("passkey %d with %d: %v, want %v", step.id, step.count, err, step.want)
		}
	}
	list, err := s.Passkeys(t.Context(), 1)
	if err != nil || len(list) != 2 || list[0].SignCount != 4294967295 || !list[0].BackedUp || !list[0].LastUsedAt.Equal(testTime.Add(time.Hour)) {
		t.Errorf("afterwards: %+v, %v", list, err)
	}
	u.ID = 2
	if err := s.UseCode(t.Context(), u, Code{Passkey: &PasskeyUse{ID: 2, SignCount: 9}}); !errors.Is(err, ErrStale) {
		t.Errorf("for another account: %v", err)
	}
	u.ID, u.PasswordHash = 1, "of before"
	if err := s.UseCode(t.Context(), u, Code{Passkey: &PasskeyUse{ID: 2, SignCount: 9}}); !errors.Is(err, ErrStale) {
		t.Errorf("after the password has changed: %v", err)
	}
}

func TestRemovePasskey(t *testing.T) {
	s := withUser(t)
	s.addPasskey(t, "Laptop")
	for _, c := range []struct {
		user, id int64
		want     error
	}{{2, 1, ErrNotFound}, {1, 2, ErrNotFound}, {1, 1, nil}, {1, 1, ErrNotFound}} {
		if err := s.RemovePasskey(t.Context(), c.user, c.id, AuditEntry{At: testTime, Action: "passkey.remove"}); !errors.Is(err, c.want) {
			t.Errorf("RemovePasskey(%d, %d): %v, want %v", c.user, c.id, err, c.want)
		}
	}
	if list, err := s.ListAudit(t.Context(), 0, 10); err != nil || len(list) != 2 {
		t.Errorf("audit log: %v, %v", list, err)
	}
}
