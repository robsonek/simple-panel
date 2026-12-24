package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// logKinds are the logs of a site, in the order of the form.
var logKinds = []struct{ Value, Label string }{
	{api.LogAccess, "Requests"},
	{api.LogError, "Errors of nginx"},
	{api.LogPHP, "PHP"},
	{api.LogCron, "Cron jobs, last run"},
}

// logLines are the numbers of lines to choose from.
var logLines = []int{100, defaultLogLines, 500, 1000, api.MaxLogLines}

const defaultLogLines = 200

// logForm is what the Logs tab shows.
type logForm struct {
	Kind     string
	Contains string
	Lines    int
	Kinds    []option
	Errors   map[string]string
}

// readLogForm reads the query of a page. What cannot come from the form counts as
// not chosen.
func readLogForm(values url.Values, site store.Site) logForm {
	form := logForm{Kind: values.Get("kind"), Contains: values.Get("contains"), Lines: defaultLogLines, Errors: map[string]string{}}
	known := false
	for _, kind := range logKinds {
		if kind.Value == api.LogPHP && site.Spec.PHP == nil {
			continue
		}
		form.Kinds = append(form.Kinds, option{Value: kind.Value, Label: kind.Label, Selected: kind.Value == form.Kind})
		known = known || kind.Value == form.Kind
	}
	if !known {
		form.Kind, form.Kinds[0].Selected = api.LogAccess, true
	}
	if n, err := strconv.Atoi(values.Get("lines")); err == nil && slices.Contains(logLines, n) {
		form.Lines = n
	}
	if utf8.RuneCountInString(form.Contains) > api.MaxLogFilter {
		form.Errors["contains"] = fmt.Sprintf("Enter at most %d characters.", api.MaxLogFilter)
	}
	return form
}

// LineOptions returns the choices for the number of lines.
func (f logForm) LineOptions() []option {
	var options []option
	for _, n := range logLines {
		options = append(options, option{Value: strconv.Itoa(n), Label: strconv.Itoa(n), Selected: n == f.Lines})
	}
	return options
}

// query returns the form as the query of an address.
func (f logForm) query() string {
	return url.Values{"kind": {f.Kind}, "contains": {f.Contains}, "lines": {strconv.Itoa(f.Lines)}}.Encode()
}

// logPart is the text of one file.
type logPart struct {
	Title string // the command of a cron job, "" for other logs
	Text  string // see visible
}

// logView is the text of a log, for the "log-text" block.
type logView struct {
	Parts              []logPart
	Lines              int
	Filtered           bool
	Partial, Shortened bool   // see api.LogTail
	Failed             string // why there is nothing, "" if all is well
}

// logOf asks the agent for the end of a log.
func (s *server) logOf(r *http.Request, site store.Site, form logForm) (logView, error) {
	view := logView{Filtered: form.Contains != ""}
	tail, err := callAgent[api.LogTail](r.Context(), s, api.OpLogsTail,
		api.LogQuery{Site: site.Spec.Domain, Kind: form.Kind, Contains: form.Contains, Lines: form.Lines})
	if reported, ok := errors.AsType[*rpc.Error](err); ok && reported.Code == rpc.CodeConflict {
		view.Failed = sentence(errors.New(reported.Message))
		return view, nil
	} else if err != nil {
		view.Failed = agentProblem(err) + " The log could not be read."
		return view, nil
	}
	view.Partial, view.Shortened = tail.Partial, tail.Shortened
	var jobs []api.CronJob
	if form.Kind == api.LogCron {
		list, err := s.Store.CronJobs(r.Context(), site.ID)
		if err != nil {
			return view, err
		}
		jobs = list.Jobs
	}
	for _, part := range tail.Parts {
		view.Lines += part.Lines
		if part.Lines == 0 {
			continue
		}
		title := ""
		if part.Job != 0 {
			title = fmt.Sprintf("Job %d", part.Job)
			if i := slices.IndexFunc(jobs, func(j api.CronJob) bool { return j.ID == part.Job }); i >= 0 {
				title = visible([]byte(jobs[i].Command))
			}
		}
		view.Parts = append(view.Parts, logPart{Title: title, Text: visible(part.Text)})
	}
	return view, nil
}

func (s *server) siteLogsPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	form := readLogForm(r.Form, site)
	status, view := http.StatusUnprocessableEntity, logView{}
	if len(form.Errors) == 0 {
		status = http.StatusOK
		if view, err = s.logOf(r, site, form); err != nil {
			return err
		}
	}
	return s.renderSite(w, r, status, "sites_logs", site, "", struct {
		Form    logForm
		View    logView
		Refresh string // where the text is loaded from again
		Dir     string
	}{form, view, fmt.Sprintf("/sites/%d/logs/view?%s", site.ID, form.query()), path.Join(api.SiteLogDir, site.Spec.Domain.String())})
}

func (s *server) siteLogText(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	form := readLogForm(r.Form, site)
	if len(form.Errors) > 0 {
		return &statusError{http.StatusUnprocessableEntity, form.Errors["contains"]}
	}
	view, err := s.logOf(r, site, form)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if view.Failed != "" {
		status = http.StatusBadGateway // the browser keeps the text it has, and stops asking
	}
	return s.execute(w, status, "sites_logs", "log-text", view)
}
