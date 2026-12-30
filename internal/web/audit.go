package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// unknownActor stands for somebody who did not prove to have an account. No
// login looks like this.
const unknownActor = "(unknown)"

// Results in the audit log.
const (
	resultOK        = store.AuditOK
	resultInvalid   = "invalid credentials"
	resultTooMany   = "too many attempts"
	resultBusy      = "not checked, server busy"
	resultWrongCode = "wrong code"

	// Somebody has a passkey, or a copy of it.
	resultPasskeyCount = "the passkey has not counted up, there may be a copy"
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
	case resultInvalid, resultTooMany, resultBusy, resultWrongCode, resultPasskeyCount:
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
func (s *server) startJob(w http.ResponseWriter, r *http.Request, op string, payload any, title texts.Text) error {
	id, err := s.addJob(r, op, payload, title)
	if err != nil {
		return err
	}
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", id), http.StatusSeeOther)
	return nil
}

// addJob is startJob for a page that has something else to show.
func (s *server) addJob(r *http.Request, op string, payload any, title texts.Text) (id int64, err error) {
	session, result := visitOf(r).session, "not queued"
	if id, err = s.Queue.Enqueue(r.Context(), op, payload, titled(title), session.UserID); err == nil {
		result = fmt.Sprintf("queued as job %d", id)
	}
	s.audit(r, session.Login, op, texts.InEnglish(title), result)
	return id, err
}

// startJobOnce is startJob, unless the same job waits or runs already. Then it leads to that one.
func (s *server) startJobOnce(w http.ResponseWriter, r *http.Request, op string, payload any, title texts.Text) error {
	session := visitOf(r).session
	id, added, err := s.Queue.EnqueueOnce(r.Context(), op, payload, titled(title), session.UserID)
	switch {
	case err != nil:
		s.audit(r, session.Login, op, texts.InEnglish(title), "not queued")
		return err
	case added:
		s.showJob(w, r, op, title, id)
	default:
		http.Redirect(w, r, fmt.Sprintf("/jobs/%d", id), http.StatusSeeOther)
	}
	return nil
}

// showJob records that the user added a job and leads to the page with its
// progress.
func (s *server) showJob(w http.ResponseWriter, r *http.Request, op string, title texts.Text, id int64) {
	s.audit(r, visitOf(r).session.Login, op, texts.InEnglish(title), fmt.Sprintf("queued as job %d", id))
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", id), http.StatusSeeOther)
}

// refusal explains why auth did not accept somebody. It is ok only for errors
// that are an answer to the user.
func refusal(ctx context.Context, err error, wrong texts.Text) (status int, message texts.Text, result string, ok bool) {
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		return http.StatusUnprocessableEntity, wrong, resultInvalid, true
	case errors.Is(err, auth.ErrTooManyAttempts):
		return http.StatusTooManyRequests, texts.Of("common.too_many_failures"), resultTooMany, true
	case ctx.Err() == context.DeadlineExceeded:
		return http.StatusServiceUnavailable, texts.Of("common.server_busy"), resultBusy, true
	}
	return 0, nil, "", false
}

// auditPageSize is how many entries are on a page, and maxAuditSearch how long the text to
// look for can be.
const (
	auditPageSize  = 50
	maxAuditSearch = 200
)

// auditRow is an entry as the page shows it.
type auditRow struct {
	store.AuditEntry
	Job int64 // that the entry is about, 0 if there is none or if it is deleted
}

// auditView is the data of the page.
type auditView struct {
	Rows  []auditRow
	Text  string // that was looked for
	Older string // the path of the next page, "" if this is the last one
	Paged bool   // this is not the first page
}

var auditJob = regexp.MustCompile(`\bjob ([0-9]{1,18})\b`)

// auditPage shows the audit log. There is no way to change it: neither here nor in the store.
func (s *server) auditPage(w http.ResponseWriter, r *http.Request) error {
	view := auditView{Text: strings.TrimSpace(r.Form.Get("q"))}
	if len(view.Text) > maxAuditSearch {
		view.Text = strings.ToValidUTF8(view.Text[:maxAuditSearch], "")
	}
	var before int64
	if from := r.Form.Get("before"); from != "" {
		var err error
		if before, err = strconv.ParseInt(from, 10, 64); err != nil || before < 1 {
			return store.ErrNotFound
		}
		view.Paged = true
	}
	// What was counted since the last entry about a refusal belongs to what somebody sees here.
	s.refusals.flush(time.Now())
	entries, err := s.Store.SearchAudit(r.Context(), view.Text, before, auditPageSize+1)
	if err != nil {
		return err
	}
	if len(entries) > auditPageSize {
		entries = entries[:auditPageSize]
		older := url.Values{"before": {strconv.FormatInt(entries[auditPageSize-1].ID, 10)}}
		if view.Text != "" {
			older.Set("q", view.Text)
		}
		view.Older = "/server/audit?" + older.Encode()
	}
	var ids []int64
	for _, e := range entries {
		row := auditRow{AuditEntry: e}
		if m := auditJob.FindStringSubmatch(e.Result); m != nil {
			row.Job, _ = strconv.ParseInt(m[1], 10, 64)
			ids = append(ids, row.Job)
		}
		view.Rows = append(view.Rows, row)
	}
	known, err := s.Store.KnownJobs(r.Context(), ids)
	if err != nil {
		return err
	}
	for i := range view.Rows {
		if !known[view.Rows[i].Job] {
			view.Rows[i].Job = 0
		}
	}
	return s.render(w, r, http.StatusOK, "audit", texts.Of("audit.title"), view)
}
