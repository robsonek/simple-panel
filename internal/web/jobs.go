package web

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/store"
)

const recentJobs = 50

func (s *server) jobs(w http.ResponseWriter, r *http.Request) error {
	jobs, err := s.Store.RecentJobs(r.Context(), recentJobs)
	if err != nil {
		return err
	}
	return s.render(w, r, http.StatusOK, "jobs", "Jobs", jobs)
}

// jobView is a job as the "job-progress" block shows it.
type jobView struct {
	store.Job
	Log      []store.LogLine
	NoAgent  bool        // the job is waiting for the agent
	Wait     *jobs.Wait  // what else it is waiting for, if anything
	Site     *store.Site // whose last job this is, once it has ended
	TLSSite  *store.Site // whose certificate it was about, once it has ended
	DBSite   *store.Site // whose database it was about, once it has ended
	CronSite *store.Site // whose cron jobs it was about, once it has ended
	CronRun  int64       // the job that it has started
	SSHSite  *store.Site // whose SSH keys it was about, once it has ended
	Backup   bool        // it was about backups and has ended
	BackupOf *store.Site // whose, nil for all
	Seen     string      // changes whenever there is something new to show
	Fragment bool        // the block replaces an earlier one
}

// Active reports whether the job can still change.
func (v jobView) Active() bool {
	return v.Status == store.JobQueued || v.Status == store.JobRunning
}

// DeletedSite reports whether the job was to delete a site that is gone now.
func (v jobView) DeletedSite() bool {
	return v.Op == api.OpSiteDelete && v.Status == store.JobSucceeded
}

// PHP reports whether the job installed or removed a PHP version.
func (v jobView) PHP() bool { return v.Op == api.OpPHPInstall || v.Op == api.OpPHPRemove }

// Firewall reports whether the job applied the rules of the firewall.
func (v jobView) Firewall() bool { return v.Op == api.OpFirewallApply }

// Server reports whether the job was one of the page about the server.
func (v jobView) Server() bool { return slices.Contains(serverOps, v.Op) }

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
	if !view.Active() {
		site, err := s.Store.SiteByJob(r.Context(), id)
		if err == nil {
			view.Site = &site
		} else if !errors.Is(err, store.ErrNotFound) {
			return jobView{}, err
		}
		if view.TLSSite, err = s.certificateOf(r.Context(), job); err != nil {
			return jobView{}, err
		}
		if view.DBSite, err = s.databaseOf(r.Context(), job); err != nil {
			return jobView{}, err
		}
		if err := s.cronSiteOfJob(r, &view); err != nil {
			return jobView{}, err
		}
		if view.Backup, view.BackupOf, err = s.backupOf(r.Context(), job); err != nil {
			return jobView{}, err
		}
		if view.SSHSite, err = s.sshSiteOfJob(r, job); err != nil {
			return jobView{}, err
		}
	}
	if job.Status == store.JobQueued && s.Queue.WaitingForAgent() {
		view.NoAgent = true
		view.Seen += "-no-agent"
	} else if job.Status == store.JobQueued {
		wait, ok, err := s.Queue.WaitOf(r.Context(), id)
		if err != nil {
			return jobView{}, err
		}
		if ok {
			view.Wait = &wait
			view.Seen += fmt.Sprintf("-%d", wait.For.ID)
		}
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
