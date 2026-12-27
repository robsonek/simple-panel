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
	if _, err := s.MakePasskeyHandle(t.Context(), 1, testHandle); err != nil {
		t.Fatal(err)
	}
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
	s.mustExec(t, `INSERT INTO users (id, login, password_hash, totp_secret, totp_last_step, created_at, passkey_handle) VALUES (3, 'third', 'h', x'00', 0, 0, CAST('handle 3' AS BLOB))`)
	s.mustExec(t, "INSERT INTO sessions (token_hash, user_id, created_at, last_seen_at) VALUES (CAST('third' AS BLOB), 3, 0, 0)")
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
		"that of another account": {3, "third", "handle 3", same, ErrPasskeyKnown},
		"another handle":          {1, "session", "handle 2", testPasskey("Phone"), ErrStale},
		"no handle yet":           {2, "other", "handle", testPasskey("Phone"), ErrStale},
		"no session":              {1, "ended", "handle", testPasskey("Phone"), ErrStale},
		"the session of another":  {1, "other", "handle", testPasskey("Phone"), ErrStale},
	} {
		if err := s.AddPasskey(t.Context(), c.user, []byte(c.session), []byte(c.handle), c.p, AuditEntry{At: testTime}); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	nowhere := testPasskey("Phone")
	nowhere.Domain = ""
	if err := s.AddPasskey(t.Context(), 1, testSession, testHandle, nowhere, AuditEntry{At: testTime}); err == nil {
		t.Error("a passkey for no domain is stored, as an IP address would have it")
	}
	if handle, err := s.PasskeyHandle(t.Context(), 2); err != nil || handle != nil {
		t.Errorf("a refused passkey leaves the handle %q, %v", handle, err)
	}
	// At another domain, the owner makes the same ones again.
	elsewhere := testPasskey("Laptop")
	elsewhere.Domain, elsewhere.CredentialID = "cp.example.org", []byte("elsewhere")
	if err := s.CheckNewPasskey(t.Context(), 1, elsewhere.Domain, elsewhere.Name); err != nil {
		t.Errorf("the same name for another domain: %v", err)
	}
	if err := s.AddPasskey(t.Context(), 1, testSession, testHandle, elsewhere, AuditEntry{At: testTime}); err != nil {
		t.Errorf("the same name for another domain: %v", err)
	}
	for i := 3; i <= maxPasskeys; i++ {
		s.addPasskey(t, fmt.Sprint("Number ", i))
	}
	if err := s.CheckNewPasskey(t.Context(), 1, "panel.example.com", "Phone"); !errors.Is(err, ErrTooManyPasskeys) {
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

func TestASignOfACopyStays(t *testing.T) {
	s := withUser(t)
	u := s.openSessions(t)
	at := testTime.Add(time.Hour)
	for _, id := range []int64{1, 99} {
		if err := s.MarkPasskeyCopied(t.Context(), id, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UseCode(t.Context(), u, Code{Passkey: &PasskeyUse{ID: 1, SignCount: 50, At: at}}); err != nil {
		t.Fatal(err)
	}
	list, err := s.Passkeys(t.Context(), 1)
	if err != nil || len(list) != 2 || !list[0].CopiedAt.Equal(at) || !list[1].CopiedAt.IsZero() {
		t.Errorf("Passkeys: %+v, %v", list, err)
	}
}

func TestRemovePasskey(t *testing.T) {
	s := withUser(t)
	s.addPasskey(t, "Laptop")
	for _, c := range []struct {
		user, id int64
		want     error
	}{{2, 1, ErrNotFound}, {1, 2, ErrNotFound}, {1, 1, nil}, {1, 1, ErrNotFound}} {
		if err := s.RemovePasskey(t.Context(), c.user, c.id, testSession, AuditEntry{At: testTime, Action: "passkey.remove"}); !errors.Is(err, c.want) {
			t.Errorf("RemovePasskey(%d, %d): %v, want %v", c.user, c.id, err, c.want)
		}
	}
	if list, err := s.ListAudit(t.Context(), 0, 10); err != nil || len(list) != 2 {
		t.Errorf("audit log: %v, %v", list, err)
	}
}

// Two attempts at the same time, or one after another that did not get to its end, have the same handle.
func TestTheHandleOfAnAccountStays(t *testing.T) {
	s := withUser(t)
	for _, next := range []string{"first", "second"} {
		if handle, err := s.MakePasskeyHandle(t.Context(), 1, []byte(next)); err != nil || string(handle) != "first" {
			t.Errorf("MakePasskeyHandle: %q, %v", handle, err)
		}
	}
	if handle, err := s.PasskeyHandle(t.Context(), 1); err != nil || string(handle) != "first" {
		t.Errorf("PasskeyHandle: %q, %v", handle, err)
	}
	if _, err := s.MakePasskeyHandle(t.Context(), 99, []byte("x")); !errors.Is(err, ErrNotFound) {
		t.Errorf("for no account: %v", err)
	}
}

// openSessions opens one session with each of two passkeys and one with a code, and returns the user.
func (s *Store) openSessions(t *testing.T) User {
	t.Helper()
	s.addPasskey(t, "Laptop")
	s.addPasskey(t, "Phone")
	u, err := s.UserByLogin(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []struct {
		hash string
		code Code
	}{
		{"laptop", Code{Passkey: &PasskeyUse{ID: 1, SignCount: 6}}}, {"laptop too", Code{Passkey: &PasskeyUse{ID: 1, SignCount: 7}}},
		{"phone", Code{Passkey: &PasskeyUse{ID: 2, SignCount: 6}}}, {"code", Code{TOTPStep: 1}},
	} {
		if err := s.StartSession(t.Context(), u, session.code, []byte(session.hash), testTime, time.UnixMilli(-1), time.UnixMilli(-1)); err != nil {
			t.Fatal(err)
		}
	}
	return u
}

func (s *Store) wantSessions(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, hash := range []string{"laptop", "laptop too", "phone", "code", "session", "other"} {
		if _, err := s.SessionByHash(t.Context(), []byte(hash)); err == nil {
			got = append(got, hash)
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("sessions %q, want %q", got, want)
	}
}

// Whoever has the lost device must not stay signed in.
func TestARemovedPasskeyEndsItsSessions(t *testing.T) {
	s := withUser(t)
	s.openSessions(t)
	if err := s.RemovePasskey(t.Context(), 1, 1, []byte("laptop too"), AuditEntry{At: testTime}); err != nil {
		t.Fatal(err)
	}
	s.wantSessions(t, "laptop too", "phone", "code", "session", "other")
	if err := s.RemovePasskey(t.Context(), 1, 2, []byte("code"), AuditEntry{At: testTime}); err != nil {
		t.Fatal(err)
	}
	s.wantSessions(t, "laptop too", "code", "session", "other")
	// One that nobody can remove ends nothing.
	if err := s.RemovePasskey(t.Context(), 2, 1, []byte("other"), AuditEntry{At: testTime}); !errors.Is(err, ErrNotFound) {
		t.Errorf("RemovePasskey: %v", err)
	}
	s.wantSessions(t, "laptop too", "code", "session", "other")
}

func TestASessionStaysThatOfItsPasskeyAfterANewPassword(t *testing.T) {
	s := withUser(t)
	u := s.openSessions(t)
	if err := s.ChangePassword(t.Context(), u, Code{TOTPStep: 2}, "new", []byte("laptop"), []byte("phone too")); err != nil {
		t.Fatal(err)
	}
	if err := s.RemovePasskey(t.Context(), 1, 1, []byte("none"), AuditEntry{At: testTime}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionByHash(t.Context(), []byte("phone too")); !errors.Is(err, ErrNotFound) {
		t.Errorf("the session of a removed passkey goes on: %v", err)
	}
}

func TestResetAndDeletionRemovePasskeys(t *testing.T) {
	for name, end := range map[string]func(*Store) error{
		"reset": func(s *Store) error {
			token := SetupToken{TokenHash: []byte("token"), UserID: 1, TOTPSecret: []byte{1}, ExpiresAt: testTime.Add(time.Hour)}
			if err := s.CreateSetupToken(t.Context(), token, testTime); err != nil {
				return err
			}
			if list, err := s.Passkeys(t.Context(), 1); err != nil || len(list) != 2 {
				t.Errorf("before the link is used: %d passkeys, %v", len(list), err)
			}
			return s.RedeemSetupToken(t.Context(), token, Credentials{Login: "admin", PasswordHash: "new"}, testTime)
		},
		"deletion": func(s *Store) error {
			_, _, err := s.DeleteUser(t.Context(), "admin", AuditEntry{At: testTime})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := withUser(t)
			s.openSessions(t)
			if err := end(s); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := s.PasskeyByCredential(t.Context(), testPasskey("Laptop").CredentialID); !errors.Is(err, ErrNotFound) {
				t.Errorf("a passkey is left: %v", err)
			}
			if domains, err := s.PasskeyDomains(t.Context()); err != nil || len(domains) != 0 {
				t.Errorf("passkeys for %q, %v", domains, err)
			}
			s.wantSessions(t, "other")
			handle, err := s.PasskeyHandle(t.Context(), 1)
			if name == "reset" && (err != nil || string(handle) != string(testHandle)) || name == "deletion" && !errors.Is(err, ErrNotFound) {
				t.Errorf("the handle: %q, %v", handle, err)
			}
		})
	}
}
