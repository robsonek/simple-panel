package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// logKinds are the logs of a site, in the order of the form.
var logKinds = []struct {
	Value string
	Label texts.Text
}{
	{api.LogAccess, texts.Of("sites_logs.requests")},
	{api.LogError, texts.Of("sites_logs.nginx")},
	{api.LogPHP, texts.Of("sites_logs.php")},
	{api.LogCron, texts.Of("sites_logs.cron")},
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
	Errors   map[string]texts.Text
}

// readLogForm reads the query of a page. What cannot come from the form counts as
// not chosen.
func readLogForm(values url.Values, site store.Site) logForm {
	form := logForm{Kind: values.Get("kind"), Contains: values.Get("contains"), Lines: defaultLogLines, Errors: map[string]texts.Text{}}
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
		form.Errors["contains"] = texts.Of("sites_logs.too_long", "most", api.MaxLogFilter)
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
	Title texts.Text // the command of a cron job, nil for other logs
	Text  string     // see visible
}

// logView is the text of a log, for the "log-text" block.
type logView struct {
	Parts              []logPart
	Lines              int
	Filtered           bool
	Signs              bool       // what was looked for has a sign that stands for a character, see visible
	Partial, Shortened bool       // see api.LogTail
	AllRead            bool       // the same
	Failed             texts.Text // why there is nothing, nil if all is well
}

// Notes says how much of the log this is. That there is nothing is only said of what was looked at.
func (v logView) Notes() (notes []texts.Text) {
	add := func(is bool, note texts.Text) {
		if is {
			notes = append(notes, note)
		}
	}
	add(v.Partial, texts.Of("sites_logs.not_all"))
	add(!v.AllRead && !v.Partial, texts.Of("sites_logs.unreadable"))
	add(v.Shortened, texts.Of("sites_logs.older_left_out"))
	switch all := v.AllRead && !v.Partial && !v.Shortened; {
	case v.Lines > 0:
		add(true, texts.Of("sites_logs.lines", "n", v.Lines))
	case v.Filtered && all:
		add(true, texts.Of("sites_logs.no_match"))
	case v.Filtered:
		add(true, texts.Of("sites_logs.no_match_there"))
	case all:
		add(true, texts.Of("sites_logs.empty"))
	default:
		add(true, texts.Of("sites_logs.nothing_there"))
	}
	add(v.Lines == 0 && v.Signs, texts.Of("sites_logs.signs"))
	return notes
}

// standsForCharacter finds what visible writes in place of a character that nobody could see. The log does not have it.
var standsForCharacter = regexp.MustCompile("[\u2400-\u2421\ufffd]|⟨U\\+")

// logOf asks the agent for the end of a log.
func (s *server) logOf(r *http.Request, site store.Site, form logForm) (logView, error) {
	view := logView{Filtered: form.Contains != "", Signs: standsForCharacter.MatchString(form.Contains)}
	tail, err := callAgent[api.LogTail](r.Context(), s, api.OpLogsTail,
		api.LogQuery{Site: site.Spec.Domain, Kind: form.Kind, Contains: form.Contains, Lines: form.Lines})
	if reported, ok := errors.AsType[*rpc.Error](err); ok && reported.Code == rpc.CodeConflict {
		view.Failed = texts.Verbatim(sentence(errors.New(reported.Message)))
		return view, nil
	} else if err != nil {
		view.Failed = texts.Of("sites_logs.not_read", "reason", aboutAgent(err))
		return view, nil
	}
	view.Partial, view.Shortened, view.AllRead = tail.Partial, tail.Shortened, tail.AllRead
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
		var title texts.Text
		if part.Job != 0 {
			title = texts.Of("sites_logs.job", "number", part.Job)
			if i := slices.IndexFunc(jobs, func(j api.CronJob) bool { return j.ID == part.Job }); i >= 0 {
				title = texts.Verbatim(visible([]byte(jobs[i].Command)))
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
	return s.renderSite(w, r, status, "sites_logs", site, nil, struct {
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
		return &statusError{http.StatusUnprocessableEntity, texts.InEnglish(form.Errors["contains"])}
	}
	view, err := s.logOf(r, site, form)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if view.Failed != nil {
		status = http.StatusBadGateway // the browser keeps the text it has, and stops asking
	}
	return s.execute(w, status, "sites_logs", "log-text", view)
}
