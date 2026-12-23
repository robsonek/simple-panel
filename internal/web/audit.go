package web

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
)

// unknownActor stands for somebody who did not prove to have an account. No
// login looks like this.
const unknownActor = "(unknown)"

// Results in the audit log.
const (
	resultOK        = "ok"
	resultInvalid   = "invalid credentials"
	resultTooMany   = "too many attempts"
	resultBusy      = "not checked, server busy"
	resultWrongCode = "wrong code"
)

// audit records what somebody did. Refusals that repeat share an entry. Nothing that
// a user typed may go in without a check, because people type passwords into the wrong
// field.
func (s *server) audit(r *http.Request, actor, action, target, result string) {
	entry := store.AuditEntry{
		At: time.Now(), Actor: actor, Action: action, Target: target,
		Addr: visitOf(r).addr.String(), Result: result,
	}
	switch result {
	case resultInvalid, resultTooMany, resultBusy, resultWrongCode:
		s.refusals.add(entry)
		return
	}
	// Whoever reads that somebody got in has to see what came before. Only those with
	// an account can bring this about.
	s.refusals.flush(entry.At)
	s.writeAudit(entry)
}

func (s *server) writeAudit(e store.AuditEntry) {
	// The entry must not get lost because the client has left.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Store.AppendAudit(ctx, e); err != nil {
		s.Log.Error("audit entry lost", "actor", e.Actor, "action", e.Action, "target", e.Target, "result", e.Result, "error", err)
	}
}

// actor returns the account that auth named, or unknownActor if it named none.
// What the user typed is no substitute.
func actor(account string) string {
	if account == "" {
		return unknownActor
	}
	return account
}

// startJob puts an operation into the queue for the user, records that, and
// leads to the page with its progress. As with jobs.Queue.Enqueue, nothing in
// it may be secret.
func (s *server) startJob(w http.ResponseWriter, r *http.Request, op string, payload any, title string) error {
	session := visitOf(r).session
	id, err := s.Queue.Enqueue(r.Context(), op, payload, title, session.UserID)
	if err != nil {
		s.audit(r, session.Login, op, title, "not queued")
		return err
	}
	s.showJob(w, r, op, title, id)
	return nil
}

// showJob records that the user added a job and leads to the page with its
// progress.
func (s *server) showJob(w http.ResponseWriter, r *http.Request, op, title string, id int64) {
	s.audit(r, visitOf(r).session.Login, op, title, fmt.Sprintf("queued as job %d", id))
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", id), http.StatusSeeOther)
}

// refusal explains why auth did not accept somebody. It is ok only for errors
// that are an answer to the user.
func refusal(ctx context.Context, err error, wrong string) (status int, message, result string, ok bool) {
	switch {
	case err == auth.ErrInvalidCredentials:
		return http.StatusUnprocessableEntity, wrong, resultInvalid, true
	case err == auth.ErrTooManyAttempts:
		return http.StatusTooManyRequests, "Too many failed attempts. Try again in 15 minutes.", resultTooMany, true
	case ctx.Err() == context.DeadlineExceeded:
		return http.StatusServiceUnavailable, "The server is busy. Try again in a moment.", resultBusy, true
	}
	return 0, "", "", false
}
