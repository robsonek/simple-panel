package auth

import (
	"context"
	"errors"

	"github.com/robsonek/simple-panel/internal/store"
)

// ErrLastAccount means that the account cannot be deleted.
var ErrLastAccount = store.ErrLastAccount

// Accounts returns all accounts and the links for new ones that still work.
func (s *Service) Accounts(ctx context.Context) ([]store.Account, []store.Invitation, error) {
	now := s.now()
	return s.store.Accounts(ctx, now, now.Add(-sessionLife), now.Add(-sessionIdle))
}

// SetLanguage has all sessions of the account of a session, also later ones, in a language. The tag "" is for that of the browser.
func (s *Service) SetLanguage(ctx context.Context, session *Session, tag string) error {
	return s.store.SetLanguage(ctx, session.UserID, tag)
}

// DeleteAccount deletes an account, which ends its sessions at once, and the links for it. actor
// is for the audit log. existed is false if there was only a link for a new account. waiting is
// the number of jobs that the account has asked for and that are done nevertheless. The error
// can be ErrUnknownLogin or ErrLastAccount.
func (s *Service) DeleteAccount(ctx context.Context, login, actor string) (existed bool, waiting int, err error) {
	login = normalizeLogin(login)
	existed, waiting, err = s.store.DeleteUser(ctx, login, store.AuditEntry{At: s.now(), Actor: actor, Action: "account.delete", Target: login, Result: "ok"})
	switch {
	case errors.Is(err, store.ErrNotFound):
		err = ErrUnknownLogin
	case errors.Is(err, store.ErrLastAccount):
		err = ErrLastAccount
	}
	return existed, waiting, err
}
