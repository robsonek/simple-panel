package web

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const recentJobs = 50

func (s *server) jobs(w http.ResponseWriter, r *http.Request) error {
	list, err := s.Store.RecentJobs(r.Context(), recentJobs)
	if err != nil {
		return err
	}
	waits := slices.ContainsFunc(list, func(job store.Job) bool { return job.Status == store.JobQueued })
	return s.render(w, r, http.StatusOK, "jobs", texts.Of("jobs.title"), struct {
		Jobs    []store.Job
		NoAgent bool // some wait, and nobody can begin them
		Most    int  // how many are listed, if there can be more, or 0
	}{list, waits && s.Queue.WaitingForAgent(), len(list) / recentJobs * recentJobs})
}

// jobView is a job as the "job-progress" block shows it.
type jobView struct {
	store.Job
	Log      []store.LogLine
	NoAgent  bool       // the job is waiting for the agent
	Wait     *jobs.Wait // what else it is waiting for, if anything
	Why      texts.Text // it does that
	Result   resultPage // once it has ended
	Step     *nameStep  // that is left once a site has another name
	Seen     string     // changes whenever there is something new to show
	Way      string     // see wayBack
	Fragment bool       // the block replaces an earlier one
}

// Active reports whether the job can still change.
func (v jobView) Active() bool {
	return v.Status == store.JobQueued || v.Status == store.JobRunning
}

// AddsExtension reports whether the job was to add an extension of PHP, after which it restarts the
// sites. After a removal the hook of apt does that as well, because a file that they use is gone.
func (v jobView) AddsExtension() bool { return v.Op == api.OpPHPExtensionAdd }

// RestoresSite reports whether the job was to bring back a site that the server did not have.
func (v jobView) RestoresSite() bool { return v.Op == api.OpSiteRestore }

// resultPage is the page that shows what became of a job. It is empty if there is none.
type resultPage struct {
	Path  string
	Label texts.Text
}

// menuPage returns a page of the main menu.
func menuPage(path string) resultPage {
	i := slices.IndexFunc(menu, func(entry menuEntry) bool { return entry.Path == path })
	return resultPage{path, texts.Of("job.go_to_page", "page", menu[i].Label)}
}

// siteJobTabs are the tabs that show the result of a job about a site.
var siteJobTabs = map[string]string{
	api.OpSiteApply: "", api.OpSiteDelete: "", api.OpTLSIssue: "/tls", api.OpDBDrop: "/databases", api.OpDBRemote: "/databases",
	api.OpCronApply: "/cron", api.OpCronRun: "/cron", api.OpCronStop: "/cron", api.OpSSHKeysApply: "/ssh", api.OpRedisApply: "/redis", api.OpProgramsApply: "/programs", api.OpProgramRestart: "/programs",
	api.OpBackupRun: "/backups", api.OpBackupRestore: "/backups", api.OpSiteRestore: "/backups",
}

// resultOf returns where the result of a job can be seen that has ended. query is what the address of its page has, see installationPage.
func (s *server) resultOf(ctx context.Context, job store.Job, query url.Values) (resultPage, error) {
	none := resultPage{}
	switch {
	case slices.Contains(phpOps, job.Op):
		return menuPage("/php"), nil
	case job.Op == api.OpFirewallApply:
		return menuPage("/firewall"), nil
	case job.Op == api.OpBackupSchedule:
		return menuPage("/backups"), nil
	case slices.Contains(serverOps, job.Op):
		return menuPage("/server"), nil
	case job.Op == api.OpDBInstall:
		return s.installedFor(ctx, job, query)
	case job.Op == api.OpSiteDelete && job.Status == store.JobSucceeded:
		return menuPage("/sites"), nil
	}
	tab, ok := siteJobTabs[job.Op]
	if !ok {
		return none, nil
	}
	var about struct{ Domain, Site *ident.Domain } // each request has one of them
	if err := json.Unmarshal(job.Payload, &about); err != nil {
		return none, fmt.Errorf("job %d: %w", job.ID, err)
	}
	var site *store.Site
	if domain := cmp.Or(about.Site, about.Domain); domain != nil {
		var err error
		if site, err = s.siteNamed(ctx, *domain); err != nil {
			return none, err
		}
	}
	if job.Op == api.OpSiteRestore {
		switch {
		case job.Status == store.JobSucceeded && site == nil:
			return menuPage("/sites"), nil // which takes it over
		case job.Status == store.JobSucceeded:
			tab = ""
		case site == nil && about.Site != nil:
			return resultPage{restorePath(*about.Site), texts.Of("job.go_to_backups", "domain", *about.Site)}, nil
		}
	}
	switch {
	case site == nil && tab == "/backups": // of everything, or of a site that was deleted since
		return menuPage("/backups"), nil
	case site == nil:
		return none, nil
	}
	if page, err := s.ownResult(ctx, *site, job); err != nil || page != none {
		return page, err
	}
	page := resultPage{fmt.Sprintf("/sites/%d%s", site.ID, tab), texts.Of("job.go_to_site", "domain", site.Spec.Name())}
	for _, t := range siteTabs {
		if t.Path == tab && tab != "" {
			page.Label = texts.Of("job.go_to_tab", "tab", t.Label, "domain", site.Spec.Name())
		}
	}
	return page, nil
}

// ownResult returns the page of the cron job or of the program that a job was about. It is empty if there is none,
// also because that was deleted since: then the tab has the others.
func (s *server) ownResult(ctx context.Context, site store.Site, job store.Job) (resultPage, error) {
	none := resultPage{}
	switch job.Op {
	case api.OpCronRun, api.OpCronStop:
		var ref struct{ ID int64 }
		if err := json.Unmarshal(job.Payload, &ref); err != nil {
			return none, fmt.Errorf("job %d: %w", job.ID, err)
		}
		list, err := s.Store.CronJobs(ctx, site.ID)
		if err != nil || job.Status != store.JobSucceeded || !slices.ContainsFunc(list.Jobs, func(one api.CronJob) bool { return one.ID == ref.ID }) {
			return none, err
		}
		return resultPage{fmt.Sprintf("/sites/%d/cron/%d/output", site.ID, ref.ID), texts.Of("job.show_output")}, nil
	case api.OpProgramRestart:
		var ref struct{ Name ident.ProgramName }
		if err := json.Unmarshal(job.Payload, &ref); err != nil {
			return none, fmt.Errorf("job %d: %w", job.ID, err)
		}
		list, err := s.Store.Programs(ctx, site.ID)
		if err != nil || !slices.ContainsFunc(list.Programs, func(one api.Program) bool { return one.Name == ref.Name }) {
			return none, err // the tab also has those that are only on the server
		}
		return resultPage{fmt.Sprintf("/sites/%d/program/%s", site.ID, ref.Name), texts.Of("job.go_to_program", "name", ref.Name)}, nil
	}
	return none, nil
}

// whyItWaits is the reason in words, or nil if it has none for that.
func whyItWaits(wait jobs.Wait) texts.Text {
	switch wait.Why {
	case jobs.SameSite:
		return texts.Of("job.same_site", "domain", wait.About)
	case jobs.SameVersion:
		return texts.Of("job.same_version", "version", wait.About)
	case jobs.RunsAlone:
		return texts.Of("job.runs_alone")
	case jobs.StopsDatabases:
		return texts.Of("job.stops_databases")
	case jobs.OnePackageJob:
		return texts.Of("job.one_package_job")
	case jobs.PHPIsUpdated:
		return texts.Of("job.php_is_updated")
	case jobs.OneChange:
		return texts.Of("job.one_change")
	case jobs.EnoughLongOnes:
		return texts.Of("job.enough_long_ones", "n", jobs.MaxLong)
	}
	return nil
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
	view := jobView{Job: job, Log: log, Seen: fmt.Sprintf("%s-%d", job.Status, len(log)), Way: wayBack(r.Form)}
	if !view.Active() {
		if view.Result, err = s.resultOf(r.Context(), job, r.Form); err != nil {
			return jobView{}, err
		}
		if view.Step, err = s.stepAfter(r.Context(), job, view.Result.Path); err != nil {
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
			if domain, err := ident.ParseDomain(wait.About); wait.Why == jobs.SameSite && err == nil {
				wait.About = s.calledSites(r.Context(), []ident.Domain{domain})[0].String()
			}
			view.Wait, view.Why = &wait, whyItWaits(wait)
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
	return s.render(w, r, http.StatusOK, "job", jobTitle(view.NewJob), view)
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
	return s.renderBlock(w, r, "job", "job-progress", view)
}
