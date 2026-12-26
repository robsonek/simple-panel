package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
)

// What the cron jobs, the SSH keys, the instances of Redis and the programs of a site have in common: all are
// lists that are changed apart from the site, see store.Applied.

// listLock says why a list of a site, named by what, cannot be changed, or
// returns "".
func (s *server) listLock(r *http.Request, site store.Site, what string) string {
	if site.Job.Op == api.OpSiteDelete && site.Status() == store.SiteWorking {
		return "The site is being deleted, so its " + what + " cannot be changed any more."
	}
	if site.Restored() && site.Status() == store.SiteWorking {
		return "The site is being restored, so its " + what + " cannot be changed now."
	}
	return s.lockReason(r.Context(), site)
}

// splitApply returns the last job that applied a list as the one that is going on
// or as the one that did not succeed. Both are nil if all is well.
func splitApply(list store.Applied) (pending, failed *store.Job) {
	if list.Apply == nil {
		return nil, nil
	}
	switch list.Apply.Status {
	case store.JobQueued, store.JobRunning:
		return list.Apply, nil
	case store.JobSucceeded:
		return nil, nil
	}
	return nil, list.Apply
}

// waitForList loads a tab again once the job that applies its list has ended.
func (s *server) waitForList(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.Form.Get("job"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	job, _, err := s.Store.JobWithLog(r.Context(), id)
	if err != nil {
		return err
	}
	if job.Status == store.JobQueued || job.Status == store.JobRunning {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	w.Header().Set("HX-Refresh", "true")
	return nil
}

// listQueued finishes a request that was to add this job to the queue, with what
// the store or the queue returned: it records it and leads to its progress, or
// returns the error. what tells the audit log about the change.
func (s *server) listQueued(w http.ResponseWriter, r *http.Request, op, what string, id int64, err error) error {
	switch {
	case errors.Is(err, store.ErrSiteBusy):
		return siteBusy()
	case err != nil:
		s.audit(r, visitOf(r).session.Login, op, what, "not queued")
		return err
	}
	s.Queue.Wake()
	s.audit(r, visitOf(r).session.Login, op, what, fmt.Sprintf("queued as job %d", id))
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", id), http.StatusSeeOther)
	return nil
}
