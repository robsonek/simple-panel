package web

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/robsonek/simple-panel/internal/store"
)

const recentJobs = 50

func (s *server) home(w http.ResponseWriter, r *http.Request) error {
	jobs, err := s.Store.RecentJobs(r.Context(), recentJobs)
	if err != nil {
		return err
	}
	return s.render(w, r, http.StatusOK, "home", "Jobs", jobs)
}

// jobView is a job as the "job-progress" block shows it.
type jobView struct {
	store.Job
	Log      []store.LogLine
	NoAgent  bool   // the job is waiting for the agent
	Seen     string // changes whenever there is something new to show
	Fragment bool   // the block replaces an earlier one
}

// Active reports whether the job can still change.
func (v jobView) Active() bool {
	return v.Status == store.JobQueued || v.Status == store.JobRunning
}

func (s *server) jobView(r *http.Request) (jobView, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return jobView{}, store.ErrNotFound
	}
	job, log, err := s.Store.JobWithLog(r.Context(), id)
	if err != nil {
		return jobView{}, err
	}
	view := jobView{Job: job, Log: log, Seen: fmt.Sprintf("%s-%d", job.Status, len(log))}
	if job.Status == store.JobQueued && s.Queue.WaitingForAgent() {
		view.NoAgent = true
		view.Seen += "-no-agent"
	}
	return view, nil
}

func (s *server) jobPage(w http.ResponseWriter, r *http.Request) error {
	view, err := s.jobView(r)
	if err != nil {
		return err
	}
	return s.render(w, r, http.StatusOK, "job", view.Title, view)
}

// jobProgress returns the part of the job page that changes, or no content if
// the browser has seen everything, which leaves the page alone.
func (s *server) jobProgress(w http.ResponseWriter, r *http.Request) error {
	view, err := s.jobView(r)
	if err != nil {
		return err
	}
	if r.Form.Get("seen") == view.Seen {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	view.Fragment = true
	return s.renderBlock(w, "job", "job-progress", view)
}
