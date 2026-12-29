package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// lastJob returns the newest job and its request.
func (p *serverPanel) lastJob() (store.Job, string) {
	p.t.Helper()
	jobs, err := p.Store.RecentJobs(p.t.Context(), 1)
	if err != nil || len(jobs) == 0 {
		p.t.Fatal("no job: ", err)
	}
	return jobs[0], string(jobs[0].Payload)
}

func TestServerPage(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns})
	p.updates.Pending = []api.Update{
		{Name: "libc6", From: "2.41-1", To: "2.41-2", Source: api.SourceSecurity},
		{Name: "linux-image-new", To: "6.13", Source: api.SourceSecurity},
		{Name: "nginx", From: "1.31", To: "1.32", Source: api.SourceNginx},
		{Name: "own-tool", From: "1", To: "2", Source: api.SourceOther},
	}
	p.updates.Kept, p.updates.Held = []string{"mine", "sudo"}, []string{"mine"}
	p.updates.Left = []string{"linux-"}
	page := p.get("/server")
	wantText(t, "server", page, "0.42 on 2 processors", "Running for 4 days", "2.9 of 3.9 GB", "40.0 of 100.0 GB",
		"nginx Running since", "MariaDB", "fail2ban", "cron", "PHP of 1 site, running a.example Running",
		"Debian, security 2 packages libc6: 2.41-1 → 2.41-2 linux-image-new: 6.13, new Install", "nginx 1.31 → 1.32 Sites and this panel are away for a moment. Install",
		"Other repositories own-tool: 1 → 2 Install", "Held back: mine and sudo", "with apt-mark hold : mine.", "linux-", "Automatic updates: on, but not for other repositories Some packages are left out. Not for packages that are held back.",
		"Debian, security Automatic Always on")
	if strings.Contains(page.text(), "Restart needed") || strings.Contains(page.body, "SSH</") {
		t.Errorf("%s", page.text())
	}
	// Nobody can stop what lets people in.
	p.services.Services[1].State = api.ServiceMissing
	wantText(t, "a missing service", p.get("/server"), "MariaDB is not installed. As long as that is so, sites have no database. The setup installs it again", "MariaDB Not installed", "sudo simple-panel setup")
	p.services.Services[1].State = api.ServiceRuns
	p.services.Services[1].Disabled = true
	wantText(t, "a service that is off after a restart", p.get("/server"), "It does not start again with the server", "sudo systemctl enable mariadb.service")
	p.services.Services[0].OldSince, p.services.Services[0].OldReason = time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC), "port 8081 is taken"
	wantText(t, "a service with an old program", p.get("/server"), "Running in the old version", "after the update of 4 Mar 2026, 05:06 UTC", "port 8081 is taken.")
	forms := 0
	for n := range page.nodes() {
		if n.Data == "form" && attr(n, "action") == "/server/services/restart" {
			forms++
		}
		if value := attr(n, "value"); attr(n, "name") == "service" && (strings.Contains(value, "ssh") || strings.Contains(value, "ufw")) {
			t.Errorf("a button for %s", value)
		}
	}
	if forms != 5 {
		t.Errorf("%d services can be restarted", forms)
	}

	p.silent[api.OpServerStatus], p.silent[api.OpServiceList], p.silent[api.OpUpdatesList] = true, true, true
	silent := p.get("/server")
	wantText(t, "without answers", silent, "could not be checked")
	if silent.StatusCode != 200 || strings.Contains(silent.body, "/server/updates/install") || strings.Contains(silent.body, "/server/reboot") {
		t.Errorf("without answers: %d %s", silent.StatusCode, silent.text())
	}
}

func TestRestartingAService(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	const tested = "Before that, the panel tests whether the service can start again"
	php := api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns}
	p.services.Services = append(p.services.Services, php)
	for _, tt := range []struct {
		fields                   []string
		title, payload, question string
	}{
		{[]string{"service", "nginx"}, "Restart nginx", `{"Name":"nginx","Site":null}`, "This restarts nginx. All sites and this panel cannot be reached for a moment, and downloads that are running are cut off. " + tested},
		{[]string{"service", "cron"}, "Restart cron", `{"Name":"cron","Site":null}`, "This restarts cron. Sites are not affected. Jobs that are running go on, and one that is due in this moment may be left out. Restart the service"},
		{[]string{"service", "php", "site", fmt.Sprint(site.ID)}, "Restart the PHP of a.example", `{"Name":"php","Site":"a.example"}`, "This restarts the PHP of a.example. Requests that this site is answering have up to 10 seconds to end, and new ones wait for that long. " + tested},
	} {
		jobs := p.jobs()
		question := p.post("/server/services/restart", tt.fields...)
		if wantText(t, tt.title, question, tt.question); question.inputs().Has(codeField) || p.jobs() != jobs {
			t.Errorf("%q: it asks for a code, or does not wait for the answer: %s", tt.fields, question.text())
		}
		res := p.submit("/server/services/restart", question.form("/server/services/restart"))
		job, payload := p.lastJob()
		if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpServiceRestart || job.Title != tt.title || payload != tt.payload {
			t.Errorf("%q: %d, %+v %s", tt.fields, res.StatusCode, job, payload)
		}
		p.wantAudit(fmt.Sprintf("admin | service.restart | %s | %s | queued as job %d", tt.title, clientIP, job.ID))
		if res := p.post("/server/services/restart", tt.fields...); res.StatusCode != 409 {
			t.Errorf("%q, twice: %d", tt.fields, res.StatusCode)
		}
		p.finish(store.JobSucceeded, "")
		if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="/server"`) {
			t.Errorf("%q: no way back", tt.fields)
		}
	}
	jobs := p.jobs()
	for _, fields := range [][]string{{"service", "ssh"}, {"service", ""}, {"service", "nginx.service"}, {"service", "php"}, {"service", "php", "site", "99"}, {"service", "nginx", "site", fmt.Sprint(site.ID)}} {
		if res := p.post("/server/services/restart", fields...); res.StatusCode != 400 && res.StatusCode != 404 {
			t.Errorf("%q: %d", fields, res.StatusCode)
		}
	}
	if p.jobs() != jobs {
		t.Error("something was queued")
	}
}

// To start what does not run interrupts nothing. But the button can be from before somebody else has started it.
func TestOnlyWhatRunsIsRestartedAfterAQuestion(t *testing.T) {
	p := newServerPanel(t)
	for state, asks := range map[string]bool{
		api.ServiceRuns: true, api.ServiceStarting: true, api.ServiceMissing: true,
		api.ServiceStopped: false, api.ServiceFailed: false, api.ServiceOff: false,
	} {
		p.services.Services[1].State = state
		jobs := p.jobs()
		res := p.post("/server/services/restart", "service", "mariadb")
		if res.isQuestion() != asks || (p.jobs() == jobs) != asks {
			t.Errorf("%s: %d %s", state, res.StatusCode, res.text())
		}
		if !asks {
			p.finish(store.JobSucceeded, "")
		}
	}
	// Another one that has stopped is no reason, and neither is one that nobody knows about.
	p.services.Services[1].State, p.services.Services[0].State = api.ServiceRuns, api.ServiceFailed
	if res := p.post("/server/services/restart", "service", "mariadb"); !res.isQuestion() {
		t.Errorf("another one has failed: %d", res.StatusCode)
	}
	p.silent[api.OpServiceList] = true
	if res := p.post("/server/services/restart", "service", "nginx"); !res.isQuestion() {
		t.Errorf("without an answer: %d", res.StatusCode)
	}
}

// The buttons on top do just what the bar says, and nothing on the page is there twice.
func TestTheButtonsOnTop(t *testing.T) {
	p := newServerPanel(t)
	first := len(p.services.Services)
	var sites []store.Site
	for _, name := range []string{"a.example", "b.example"} {
		site := p.activeSite(name)
		sites = append(sites, site)
		p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns})
	}
	mariaDB, b := &p.services.Services[1], &p.services.Services[first+1]
	// top returns what is in the only bar: its text, its links, and the page with only its forms.
	top := func() (text, link string, forms response) {
		t.Helper()
		bars := 0
		for n := range p.get("/server").nodes() {
			if !slices.Contains(strings.Fields(attr(n, "class")), "alert-danger") {
				continue
			}
			bars++
			var out strings.Builder
			if err := html.Render(&out, n); err != nil {
				t.Fatal(err)
			}
			forms = response{body: out.String()}
			text = forms.text()
			for c := range n.Descendants() {
				if c.Data == "a" {
					link = attr(c, "href")
				}
			}
		}
		if bars != 1 {
			t.Fatalf("%d bars: %s", bars, text)
		}
		return text, link, forms
	}
	const restart = "/server/services/restart"
	for name, tt := range map[string]struct {
		service *api.ServiceState
		state   string
		button  string
		fields  url.Values
	}{
		"MariaDB":              {mariaDB, api.ServiceStopped, "Start MariaDB", url.Values{"service": {"mariadb"}}},
		"MariaDB, that hangs":  {mariaDB, api.ServiceStarting, "Restart MariaDB", url.Values{"service": {"mariadb"}}},
		"one of several sites": {b, api.ServiceFailed, "Start PHP of b.example", url.Values{"service": {"php"}, "site": {fmt.Sprint(sites[1].ID)}}},
	} {
		tt.service.State, tt.service.Since = tt.state, p.time.Add(-time.Hour)
		text, _, bar := top()
		if form := bar.form(restart); !strings.HasSuffix(text, tt.button) || !reflect.DeepEqual(form, tt.fields) {
			t.Errorf("%s: %q sends %v", name, text, form)
		}
		tt.service.State = api.ServiceRuns
	}
	// The other site has a row of its own as well, and that is not the one.
	p.services.Services[first].State, b.Disabled = api.ServiceStopped, true
	if text, _, bar := top(); !strings.HasSuffix(text, "Start PHP of a.example") || bar.form(restart).Get("site") != fmt.Sprint(sites[0].ID) {
		t.Errorf("the first of two sites: %q sends %v", text, bar.form(restart))
	}
	p.services.Services[first].State, b.Disabled = api.ServiceRuns, false
	// Several sites lead to their rows, and each of these has its own button.
	b.State, p.services.Services[first].State = api.ServiceFailed, api.ServiceFailed
	if text, link, bar := top(); link != "#services-title" || !strings.Contains(text, "PHP of 2 sites does not run. These sites show only errors. Show them") || strings.Contains(bar.body, "<form") {
		t.Errorf("two sites: %q to %q", text, link)
	}
	if ids := p.get("/server").form(restart)["site"]; !slices.Equal(ids, []string{fmt.Sprint(sites[0].ID), fmt.Sprint(sites[1].ID)}) {
		t.Errorf("the rows are about the sites %q", ids)
	}
	b.State, p.services.Services[first].State = api.ServiceRuns, api.ServiceRuns
	// Only the server has this site.
	unlisted := domain("x.example")
	p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &unlisted}, State: api.ServiceFailed})
	if text, link, bar := top(); link != "/sites" || !strings.Contains(text, "This site is not in the list of the panel, so its PHP cannot be started here.") || strings.Contains(bar.body, "<form") {
		t.Errorf("a site that the panel does not have: %q to %q", text, link)
	}
	wantText(t, "its row", p.get("/server"), "PHP of x.example Failed The site shows only errors until it runs again. This site is not in the list of the panel.")
	p.services.Services = p.services.Services[:first+2]

	// What was cut off is finished, or installed again, and said once.
	p.updates.Last = &api.UpdatesRun{Began: p.time}
	p.updates.Pending = []api.Update{{Name: "a", From: "1", To: "2", Source: api.SourceDebian}}
	if text, link, _ := top(); link != "#updates-title" || !strings.Contains(text, "Install the updates again: that finishes it.") {
		t.Errorf("cut off: %q to %q", text, link)
	}
	p.updates.Pending = nil
	if text, link, _ := top(); link != "" || !strings.Contains(text, "Nothing of it is left to finish") {
		t.Errorf("cut off and nothing left: %q to %q", text, link)
	}
	for name, change := range map[string]func(u *api.UpdatesList){
		"packages are at work": func(u *api.UpdatesList) { u.Busy = true },
		"the lists are old":    func(u *api.UpdatesList) { u.Tried = p.time.Add(-staleLists - time.Hour) },
		"one cannot be read":   func(u *api.UpdatesList) { u.Problems = []api.SourceProblem{{Message: "x"}} },
	} {
		was := p.updates
		change(&p.updates)
		if text, _, _ := top(); strings.Contains(text, "Nothing of it is left to finish") || !strings.Contains(text, "Install the updates again") {
			t.Errorf("cut off, and %s: %q", name, text)
		}
		p.updates = was
	}
	p.updates.Unfinished = []string{"x"}
	if text, _, bar := top(); !strings.HasSuffix(text, "Finish the installation") || bar.form("/server/updates/install").Get("finish") != "yes" {
		t.Errorf("half installed: %q", text)
	}
}

// The sites only go on with a mistake in a file for nginx as long as it runs. Of a state that the panel does not know nobody says
// that it does not.
func TestAMistakeForNginxThatDoesNotRun(t *testing.T) {
	p := newServerPanel(t)
	p.nginx.Problem = "unexpected end of file"
	const goesOn, staysDown = "The nginx that runs goes on with what it has read before.", "nginx does not run, and cannot start before that is corrected, so nobody reaches any site or this panel."
	for state, runs := range map[string]bool{api.ServiceRuns: true, "something new": true, api.ServiceFailed: false, api.ServiceStopped: false, api.ServiceOff: false} {
		p.services.Services[0].State = state
		if text := p.serverReport().Problems; strings.Contains(text[0].Text+text[len(text)-1].Text, goesOn) != runs || strings.Contains(text[0].Text+text[len(text)-1].Text, staysDown) == runs {
			t.Errorf("%s: %+v", state, text)
		}
		for _, path := range []string{"/", "/server"} {
			page := p.get(path).text()
			if strings.Contains(page, goesOn) != runs || strings.Contains(page, staysDown) == runs || strings.Contains(page, "The sites go on until nginx next starts.") != runs {
				t.Errorf("%s, %s: %s", state, path, page)
			}
		}
	}
	// What is wrong with the file comes first, with its command in sight, and then the button that helps only afterwards.
	p.services.Services[0].State = api.ServiceFailed
	const wrong = "nginx cannot start again with its present files. nginx says: unexpected end of file. nginx does not run, and"
	const start = "nginx does not run. Nobody can reach any site until it runs again. Correct the mistake in its files first: before that, it cannot start. Start nginx"
	for _, path := range []string{"/", "/server"} {
		page := p.get(path)
		if text := page.outsideFolds(); !strings.Contains(text, wrong) || !strings.Contains(text, "sudo simple-panel nginx reload") || strings.Index(text, start) < strings.Index(text, wrong) {
			t.Errorf("%s: %s", path, text)
		}
	}
}

// What a file of the owner limits is so in each row, also if the line above says it.
func TestTheRowsOfAutomaticUpdates(t *testing.T) {
	p := newServerPanel(t)
	p.updates.Kept, p.updates.KeptSince = []string{"x"}, p.time.Add(-100*time.Hour)
	if page := p.get("/server"); !leadsTo(page, "updates-title", "Warning:") {
		t.Errorf("nothing marks what is held back for days: %s", page.text())
	}
	p.updates.Security = false
	wantText(t, "a file leaves out Debian", p.get("/server"), "Debian, security Blocked")
	p.updates.Security, p.updates.Off = true, []string{"x"}
	page := p.get("/server")
	wantText(t, "all is off", page, "Debian, security Blocked", "nginx Blocked nginx.org")
	if strings.Contains(page.text(), "Automatic nginx.org") {
		t.Errorf("%s", page.text())
	}
	p.updates.Off, p.updates.Unmet = nil, true
	page = p.get("/server")
	wantText(t, "versions do not go together", page, "Debian, security Waits until the installation is finished", "nginx Waits until the installation is finished nginx.org")
	if strings.Contains(page.text(), "Automatic nginx.org") || strings.Contains(page.text(), "Always on") {
		t.Errorf("%s", page.text())
	}
	p.updates.Off, p.updates.Unmet = []string{"x"}, false
	*p.source("nginx") = api.UpdateSource{Name: "nginx", Host: "nginx.org"}
	wantText(t, "all is off, and one was turned off before", p.get("/server"), "nginx Turned off nginx.org")
}

// The PHP of sites is folded where it is as usual, and only there: the folded line has nothing to hide.
func TestTheListOfServicesFoldsOnlyWhatIsAsUsual(t *testing.T) {
	p := newServerPanel(t)
	first := len(p.services.Services)
	for _, name := range []string{"a.example", "b.example", "c.example"} {
		site := p.activeSite(name)
		p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns})
	}
	unlisted := domain("x.example") // which the panel does not have
	p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &unlisted}, State: api.ServiceRuns})
	page := p.get("/server")
	wantText(t, "all run", page, "PHP of 4 sites, all running a.example Running Restart : a.example b.example", "x.example Running This site is not in the list of the panel. Updates")
	if len(warningsOn(page)) > 0 {
		t.Errorf("all run: %q", warningsOn(page))
	}
	a, b := &p.services.Services[first], &p.services.Services[first+1]
	for name, tt := range map[string]struct {
		change func(s *api.ServiceState)
		label  string
		danger bool
	}{
		"failed":      {func(s *api.ServiceState) { s.State = api.ServiceFailed }, "Failed The site shows only errors until it runs again. Start", true},
		"stopped":     {func(s *api.ServiceState) { s.State = api.ServiceStopped }, "Stopped The site shows only errors until it runs again. Start", true},
		"off":         {func(s *api.ServiceState) { s.State = api.ServiceOff }, "Turned off The site shows only errors until it runs again. Start", false},
		"starting":    {func(s *api.ServiceState) { s.State = api.ServiceStarting }, "Starting Restart", false},
		"missing":     {func(s *api.ServiceState) { s.State = api.ServiceMissing }, "Not installed", true},
		"disabled":    {func(s *api.ServiceState) { s.Disabled = true }, "Running, but turned off It does not start again with the server: after the next restart, the site shows only errors. Restart", false},
		"old program": {func(s *api.ServiceState) { s.OldSince, s.OldReason = p.time, "it is <b>" }, "Running in the old version It was not restarted after an update", false},
	} {
		was := *a
		tt.change(a)
		page := p.get("/server")
		wantText(t, name, page, "PHP of a.example "+tt.label, "PHP of 3 sites, all running b.example")
		if bars := warningsOn(page); len(bars) == 1 != tt.danger {
			t.Errorf("%s: on top %q", name, bars)
		}
		*a = was
	}
	// One bar for each of a hundred sites would be the whole page.
	a.State, b.State = api.ServiceFailed, api.ServiceStopped
	page = p.get("/server")
	wantText(t, "two have stopped", page, "PHP of 2 sites does not run. These sites show only errors.", "PHP of a.example Failed", "PHP of b.example Stopped", "PHP of 2 sites, all running")
	if bars := warningsOn(page); len(bars) != 1 {
		t.Errorf("two have stopped: %q", bars)
	}
}

func TestLookingForUpdates(t *testing.T) {
	p := newServerPanel(t)
	page := p.get("/server")
	wantText(t, "server", page, "Look again")
	res := p.panel.change(page, "/server/updates/look")
	job, payload := p.lastJob()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpUpdatesLook || payload != "{}" || job.Title != "Look for updates" {
		t.Errorf("%d %+v %s", res.StatusCode, job, payload)
	}
	if res := p.post("/server/updates/look"); res.StatusCode != 409 {
		t.Errorf("a second one: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.post("/server/updates/look"); res.StatusCode != 303 {
		t.Errorf("after the end: %d", res.StatusCode)
	}
}

func TestInstallingUpdates(t *testing.T) {
	p := newServerPanel(t)
	p.updates.Pending = []api.Update{{Name: "libc6", From: "1", To: "2", Source: api.SourceSecurity}, {Name: "nginx", From: "1", To: "2", Source: api.SourceNginx}}
	page := p.get("/server")
	list := page.form("/server/updates/install").Get("list")
	res := p.post("/server/updates/install", "source", api.SourceNginx, "list", list)
	job, payload := p.lastJob()
	var first api.UpdatesInstall
	if err := json.Unmarshal([]byte(payload), &first); err != nil || first.Check() != nil || len(first.Sources) != 1 || first.Sources[0] != api.SourceNginx || !slices.Equal(first.Listed, p.updates.Pending) {
		t.Fatalf("payload %s, %v", payload, err)
	}
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpUpdatesInstall || job.Title != "Install the updates of nginx" {
		t.Errorf("%d %+v", res.StatusCode, job)
	}
	wantText(t, "while it runs", p.get("/server"), "has not ended yet", "Install the updates of nginx")
	if !strings.Contains(p.get("/server").body, `hx-get="/server/wait?job=`) {
		t.Error("the page does not wait for the end")
	}
	if res := p.post("/server/updates/install", "source", api.SourceSecurity, "list", list); res.StatusCode != 409 {
		t.Errorf("a second one: %d", res.StatusCode)
	}
	if res := p.get(fmt.Sprintf("/server/wait?job=%d", job.ID)); res.StatusCode != 204 {
		t.Errorf("wait: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.get(fmt.Sprintf("/server/wait?job=%d", job.ID)); res.Header.Get("HX-Refresh") != "true" {
		t.Errorf("after the end: %d", res.StatusCode)
	}

	p.do("POST", "/server/updates/install", map[string][]string{"source": {api.SourceSecurity, api.SourceNginx}, "list": {list}}, "Sec-Fetch-Site", "same-origin")
	job, payload = p.lastJob()
	var second api.UpdatesInstall
	if err := json.Unmarshal([]byte(payload), &second); err != nil || second.ID == first.ID || len(second.Sources) != 2 || job.Title != "Install the updates of Debian (security) and nginx" {
		t.Errorf("%+v %s, %v", job, payload, err)
	}
	p.finish(store.JobFailed, "x")
	jobs := p.jobs()
	for _, source := range []string{"", "x", "--force"} {
		if res := p.post("/server/updates/install", "source", source, "list", list); res.StatusCode != 400 {
			t.Errorf("%q: %d", source, res.StatusCode)
		}
	}
	// Nobody installs what the page has not shown.
	p.updates.Pending[1].To = "3"
	res = p.post("/server/updates/install", "source", api.SourceNginx, "list", list)
	if wantText(t, "another list", res, "has changed since you have opened this page"); res.StatusCode != 409 {
		t.Errorf("another list: %d", res.StatusCode)
	}
	p.updates.Unknown = "Unmet dependencies"
	if res := p.post("/server/updates/install", "source", api.SourceNginx, "list", list); res.StatusCode != 503 {
		t.Errorf("no list: %d", res.StatusCode)
	}
	p.silent[api.OpUpdatesList] = true
	if res := p.post("/server/updates/install", "source", api.SourceNginx, "list", list); res.StatusCode != 503 {
		t.Errorf("no answer: %d", res.StatusCode)
	}
	if p.jobs() != jobs {
		t.Error("something was queued")
	}
}

// Apt needs a second or more after every change of packages.
func TestAnInstallationWaitsForApt(t *testing.T) {
	p := newServerPanel(t)
	p.updates.Pending = []api.Update{{Name: "nginx", From: "1", To: "2", Source: api.SourceNginx}}
	list := p.get("/server").form("/server/updates/install").Get("list")
	asked, ready := 0, 3
	p.mu.Lock()
	agent := p.agent
	p.mu.Unlock()
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpUpdatesList {
			if asked++; asked < ready {
				return api.UpdatesList{Unknown: "apt is still looking", Looking: true}, nil
			}
		}
		return agent(op, req, progress)
	})
	if res := p.post("/server/updates/install", "source", api.SourceNginx, "list", list); res.StatusCode != 303 || asked != 3 {
		t.Errorf("%d, asked %d times: %s", res.StatusCode, asked, res.text())
	}
	p.finish(store.JobSucceeded, "")
	asked, ready = 0, 1000
	if res := p.post("/server/updates/install", "source", api.SourceNginx, "list", list); res.StatusCode != 503 || asked > maxLooks+2 {
		t.Errorf("%d, asked %d times", res.StatusCode, asked)
	}
}

// What only others need has no button of its own.
func TestNewPackagesComeWithThoseThatNeedThem(t *testing.T) {
	p := newServerPanel(t)
	p.updates.Pending = []api.Update{{Name: "libnew", To: "2", Source: api.SourceDebian}, {Name: "nginx", From: "1", To: "2", Source: api.SourceNginx}}
	page := p.get("/server")
	wantText(t, "server", page, "Debian libnew: 2, new Installed together with the package that needs it.", "Install all")
	if n := strings.Count(page.body, ">Install<"); n != 1 {
		t.Errorf("%d buttons for one source", n)
	}
}

// What was only half installed can be finished although nothing is pending.
func TestFinishingAnInstallation(t *testing.T) {
	p := newServerPanel(t)
	page := p.get("/server")
	wantText(t, "nothing", page, "Up to date")
	if strings.Contains(page.body, "/server/updates/install") {
		t.Error("there is something to install")
	}
	p.updates.Unfinished = []string{"libc6"}
	page = p.get("/server")
	wantText(t, "half installed", page, "libc6", "Finish the installation")
	form := page.form("/server/updates/install")
	if len(form["source"]) != 0 {
		t.Errorf("form %v", form)
	}
	// Something has come since, which nobody has seen.
	p.updates.Pending = []api.Update{{Name: "mariadb-server", From: "1", To: "2", Source: api.SourceMariaDB}}
	if res := p.submit("/server/updates/install", form); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	job, payload := p.lastJob()
	p.finish(store.JobSucceeded, "")
	var req api.UpdatesInstall
	if err := json.Unmarshal([]byte(payload), &req); err != nil || req.Check() != nil || len(req.Sources)+len(req.Listed) != 0 || job.Title != "Finish the installation of packages" {
		t.Errorf("%+v %s, %v", job, payload, err)
	}
}

// A cut between two packages that need each other: the button says what else it installs.
func TestFinishingNeedsOtherUpdates(t *testing.T) {
	p := newServerPanel(t)
	p.updates.Unmet, p.updates.Repair = true, []api.Update{{Name: "php8.4-common", From: "8.4.1", To: "8.4.2", Source: api.SourceSury}}
	page := p.get("/server")
	wantText(t, "server", page, "do not go together", "php8.4-common: 8.4.1 → 8.4.2", "only known once")
	if strings.Contains(page.text(), "Up to date") || strings.Contains(page.text(), "sudo kill") {
		t.Errorf("%s", page.text())
	}
	form := page.form("/server/updates/install")
	p.updates.Repair[0].To = "8.4.3"
	if res := p.submit("/server/updates/install", form); res.StatusCode != 409 {
		t.Errorf("another repair than the page has shown: %d", res.StatusCode)
	}
	if res := p.submit("/server/updates/install", p.get("/server").form("/server/updates/install")); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	_, payload := p.lastJob()
	var req api.UpdatesInstall
	if err := json.Unmarshal([]byte(payload), &req); err != nil || req.Check() != nil || len(req.Sources) > 0 || !slices.Equal(req.Listed, p.updates.Repair) {
		t.Errorf("%s, %v", payload, err)
	}
}

func TestManualModeNeedsACode(t *testing.T) {
	p := newServerPanel(t)
	jobs := p.jobs()
	page := p.get("/server")
	wantText(t, "server", page, "Automatic updates: on for everything", "nginx Automatic nginx.org Turn off : nginx")
	question := p.panel.change(page, "/server/updates/mode", "source", "nginx", "mode", "manual")
	wantText(t, "question", question, "This turns off the automatic updates of nginx, which come from nginx.org.", "Security updates from this source wait then as well, until somebody installs them on the page Server.", "Turn off automatic updates")
	if p.jobs() != jobs {
		t.Fatal("changed without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("with a code: %d %s", res.StatusCode, res.text())
	}
	job, payload := p.lastJob()
	if job.Op != api.OpUpdatesMode || payload != `{"Source":"nginx","Auto":false}` || job.Title != "Turn off automatic updates of nginx" {
		t.Errorf("%+v %s", job, payload)
	}
	p.finish(store.JobSucceeded, "")
	*p.source("nginx") = api.UpdateSource{Name: "nginx", Host: "nginx.org"}
	wantText(t, "a permanent warning", p.get("/server"), "Automatic updates: on, but not for nginx", "nginx Turned off nginx.org Turn on : nginx")
	if res := p.post("/server/updates/mode", "source", "nginx", "mode", "auto"); res.StatusCode != 303 {
		t.Errorf("back again: %d %s", res.StatusCode, res.text())
	}
	if job, payload := p.lastJob(); payload != `{"Source":"nginx","Auto":true}` || job.Title != "Turn on automatic updates of nginx" {
		t.Errorf("%s, payload %s", job.Title, payload)
	}
	p.finish(store.JobSucceeded, "")
	jobs = p.jobs()
	for _, fields := range [][]string{{"source", "security", "mode", "manual"}, {"source", "debian", "mode", "manual"}, {"source", "x", "mode", "manual"}, {"source", "nginx", "mode", ""}} {
		if res := p.post("/server/updates/mode", fields...); res.StatusCode != 400 {
			t.Errorf("%q: %d", fields, res.StatusCode)
		}
	}
	if p.jobs() != jobs {
		t.Error("something was queued")
	}
}

func TestRestartingTheServerNeedsACode(t *testing.T) {
	p := newServerPanel(t)
	p.status.Reboot = &api.RebootNeeded{Since: p.time, Packages: []string{"linux-image-6.13"}}
	jobs := p.jobs()
	page := p.get("/server")
	wantText(t, "page", page, "linux-image-6.13")
	question := p.submit("/server/reboot", page.form("/server/reboot"))
	wantText(t, "question", question, "all sites", "a minute or two", "linux-image-6.13")
	if p.jobs() != jobs {
		t.Fatal("restarted without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	job, payload := p.lastJob()
	if job.Op != api.OpServerReboot || payload != `{"Boot":"one"}` || job.Title != "Restart the server" {
		t.Errorf("%+v %s", job, payload)
	}
	p.finish(store.JobSucceeded, "")

	// So that there is time to log in over SSH, see api.RebootAfter.
	p.status.Started = p.time.Add(-api.RebootAfter + time.Minute)
	early := p.get("/server")
	wantText(t, "just started", early, "The server can be restarted here again at")
	if res := p.submit("/server/reboot", page.form("/server/reboot")); strings.Contains(early.body, `action="/server/reboot"`) || res.StatusCode != 409 || !strings.Contains(res.text(), "sudo systemctl reboot") {
		t.Errorf("just started: %d %s", res.StatusCode, res.text())
	}
	p.status.Started = p.time.Add(-api.RebootAfter)

	// The page is from before a restart.
	p.status.Boot, p.status.Reboot = "two", nil
	jobs = p.jobs()
	old := p.submit("/server/reboot", page.form("/server/reboot"))
	if old.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("%d %s", old.StatusCode, old.text())
	}
	p.silent[api.OpServerStatus] = true
	if res := p.post("/server/reboot", "boot", "two"); res.StatusCode != 503 || p.jobs() != jobs {
		t.Errorf("without an answer: %d", res.StatusCode)
	}
}

func TestAuditPage(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	add := func(actor, action, target, addr, result string) {
		t.Helper()
		if err := p.Store.AppendAudit(t.Context(), store.AuditEntry{At: p.time, Actor: actor, Action: action, Target: target, Addr: addr, Result: result}); err != nil {
			t.Fatal(err)
		}
	}
	add("root", "ssh.confirm", "ola", "", "ok")
	add(unknownActor, "login", unknownActor, "203.0.113.7", "invalid credentials, 25 more times")
	add("admin", "x", "100% of <b>it</b>", "192.0.2.1", "ok")
	page := p.get("/server/audit")
	wantText(t, "audit", page, "root", "ssh.confirm", "ola", "on the server", unknownActor, "203.0.113.7", "25 more times", "<b>it</b>", "Create a.example", "job 1 succeeded")
	if !strings.Contains(page.body, `href="/jobs/1"`) {
		t.Error("no way to the job")
	}
	for n := range page.nodes() {
		if n.Data == "form" && attr(n, "action") != "/logout" && !strings.EqualFold(attr(n, "method"), "get") {
			t.Errorf("a form that could change something: %s", attr(n, "action"))
		}
	}
	for q, want := range map[string]string{"ROOT": "ssh.confirm", "203.0.113.7": "25 more times", "login 25": "invalid credentials", "100%": "100% of"} {
		found := p.get("/server/audit?q=" + strings.ReplaceAll(strings.ReplaceAll(q, "%", "%25"), " ", "+"))
		wantText(t, q, found, want)
		if strings.Contains(found.text(), "Create a.example") {
			t.Errorf("%s: also finds %s", q, found.text())
		}
	}
	wantText(t, "nothing", p.get("/server/audit?q=nonesuch"), "No entry has this")
	for _, rt := range p.routes {
		if strings.Contains(rt.pattern, "audit") && !strings.HasPrefix(rt.pattern, "GET ") {
			t.Errorf("route %s", rt.pattern)
		}
	}
	if res := p.post("/server/audit"); res.StatusCode != 404 && res.StatusCode != 405 {
		t.Errorf("something takes changes: %d", res.StatusCode)
	}
}

func TestAuditPages(t *testing.T) {
	p := newServerPanel(t)
	for i := range 120 {
		if err := p.Store.AppendAudit(t.Context(), store.AuditEntry{At: p.time.Add(time.Duration(i) * time.Second), Actor: "admin", Action: "x", Target: fmt.Sprintf("entry-%03d", i), Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	seen, path := 0, "/server/audit?q=entry"
	for pages := 1; path != ""; pages++ {
		page := p.get(path)
		if page.StatusCode != 200 || pages > 3 {
			t.Fatalf("%s: %d, page %d", path, page.StatusCode, pages)
		}
		seen += strings.Count(page.text(), "entry-")
		path = ""
		for n := range page.nodes() {
			if n.Data == "a" && n.FirstChild != nil && n.FirstChild.Data == "Older entries" {
				path = attr(n, "href")
			}
		}
	}
	if seen != 120 {
		t.Errorf("%d entries on all pages", seen)
	}
	if res := p.get("/server/audit?before=x"); res.StatusCode != 404 {
		t.Errorf("another page: %d", res.StatusCode)
	}
}

// The clock can be set back, and somebody goes on working while somebody else reads.
func TestAuditPagesLoseNothing(t *testing.T) {
	p := newServerPanel(t)
	add := func(name string, at time.Time) {
		t.Helper()
		if err := p.Store.AppendAudit(t.Context(), store.AuditEntry{At: at, Actor: "admin", Action: "x", Target: name, Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	const n = 130
	for i := range n {
		add(fmt.Sprintf("entry-%03d", i), p.time.Add(-time.Duration(i)*time.Hour)) // each earlier than the one before
	}
	entry := regexp.MustCompile(`entry-\d+`)
	var seen []string
	path := "/server/audit?q=entry"
	for path != "" {
		page := p.get(path)
		seen = append(seen, entry.FindAllString(page.text(), -1)...)
		add("entry-999", p.time) // while the page is read
		path = ""
		for node := range page.nodes() {
			if node.Data == "a" && node.FirstChild != nil && node.FirstChild.Data == "Older entries" {
				path = attr(node, "href")
			}
		}
	}
	if len(seen) != n {
		t.Fatalf("%d entries, want %d: %q", len(seen), n, seen)
	}
	for i, name := range seen {
		if want := fmt.Sprintf("entry-%03d", n-1-i); name != want {
			t.Fatalf("%s is at place %d, want %s", name, i, want)
		}
	}
	if first := entry.FindString(p.get("/server/audit?q=entry").text()); first != "entry-999" {
		t.Errorf("the newest entry is not first, but %s", first)
	}
}

// What is dangerous is on top, what can wait is in the section that it is about, and what a list says by itself is not
// repeated.
func TestTheServerPageHasEachWarningInItsPlace(t *testing.T) {
	p := newServerPanel(t)
	p.services.Services[1].State = api.ServiceFailed
	p.status.Disks[0].Percent = 91
	*p.source("nginx") = api.UpdateSource{Name: "nginx", Host: "nginx.org"}
	p.updates.Problems = []api.SourceProblem{{Source: "sury", Message: "Missing key"}}
	page := p.get("/server")
	last := -1
	for _, text := range []string{"MariaDB does not run", "The disk with / is 91% full", "Missing key", "on, but not for nginx"} {
		if at := strings.Index(page.body, text); at < last || strings.Count(page.body, text) != 1 {
			t.Errorf("%q is at %d, there %d times", text, at, strings.Count(page.body, text))
		} else {
			last = at
		}
	}
	if bars := warningsOn(page); !slices.Equal(bars, []string{"danger MariaDB does not run."}) {
		t.Errorf("on top: %q", bars)
	}
	if strings.Contains(page.text(), "Automatic updates of nginx are turned off") {
		t.Error("the line about automatic updates says that already")
	}
	p.status.Disks[0].Percent = 96
	if bars := warningsOn(p.get("/server")); len(bars) != 2 {
		t.Errorf("a full disk is not on top: %q", bars)
	}
}

func TestAFileThatSomebodyHasChangedIsWrittenAgain(t *testing.T) {
	p := newServerPanel(t)
	if page := p.get("/server"); strings.Contains(page.body, "files-title") {
		t.Error("a section about files although there is nothing to say")
	}
	p.files.Changed = []api.ChangedFile{{Path: "/etc/x.conf", Hash: "1"}, {Path: "/etc/y.conf", Hash: "2"}}
	page := p.get("/server")
	wantText(t, "server", page, "/etc/x.conf", "/etc/y.conf", "Write again", "a new version of the panel does not improve them")
	jobs := p.jobs()
	question := p.panel.change(page, "/server/files/repair", "path", "/etc/y.conf", "hash", "2")
	wantText(t, "question", question, "/etc/y.conf", "is lost")
	if p.jobs() != jobs {
		t.Fatal("written without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("with a code: %d %s", res.StatusCode, res.text())
	}
	if job, payload := p.lastJob(); job.Op != api.OpFilesRepair || payload != `{"Files":[{"Path":"/etc/y.conf","Hash":"2"}]}` {
		t.Errorf("%+v %s", job, payload)
	}
	if res := p.post("/server/files/repair", "path", "/etc/x.conf", "hash", "1"); res.StatusCode != 409 {
		t.Errorf("a second one: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	for _, path := range []string{"", "/etc/shadow"} {
		if res := p.post("/server/files/repair", "path", path); res.StatusCode != 409 {
			t.Errorf("%q: %d", path, res.StatusCode)
		}
	}
	// Somebody works at the same file.
	jobs = p.jobs()
	question = p.panel.change(p.get("/server"), "/server/files/repair", "path", "/etc/x.conf", "hash", "1")
	p.files.Changed[0].Hash = "3"
	for what, res := range map[string]response{"before the question": p.post("/server/files/repair", "path", "/etc/x.conf", "hash", "1"), "before the code": p.confirm(question)} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "/etc/x.conf was changed since") || p.jobs() != jobs {
			t.Errorf("changed %s: %d %s", what, res.StatusCode, res.text())
		}
	}
	// MariaDB reads its files when it starts.
	p.files.Changed = append(p.files.Changed, api.ChangedFile{Path: "/etc/mysql/mariadb.conf.d/90-simple-panel.cnf", Hash: "4"})
	wantText(t, "MariaDB", p.panel.change(p.get("/server"), "/server/files/repair", "path", "/etc/mysql/mariadb.conf.d/90-simple-panel.cnf", "hash", "4"), "next start of MariaDB")
	p.silent[api.OpFileList] = true
	if res := p.post("/server/files/repair", "path", "/etc/x.conf", "hash", "1"); res.StatusCode != 503 {
		t.Errorf("without an answer: %d", res.StatusCode)
	}
}

func TestTheEmailForLetsEncryptIsChangedHere(t *testing.T) {
	p := newServerPanel(t)
	p.status.Email = "old@example.com"
	if form := p.get("/server").form("/server/email"); form.Get("email") != "old@example.com" {
		t.Errorf("form %v", form)
	}
	// An earlier version has accepted this one.
	p.status.Email = "-x@example.com"
	if page := p.get("/server"); page.StatusCode != 200 || page.form("/server/email").Get("email") != "-x@example.com" {
		t.Errorf("an address that is refused now: %d", page.StatusCode)
	}
	jobs := p.jobs()
	if res := p.post("/server/email", "email", "-x@example.com"); res.StatusCode != 422 {
		t.Errorf("an address that begins like an option: %d", res.StatusCode)
	}
	res := p.post("/server/email", "email", "nobody")
	if !strings.Contains(res.body, `<details class="fold-row" open>`) {
		t.Error("the form with the mistake is folded")
	}
	if form := res.form("/server/email"); res.StatusCode != 422 || form.Get("email") != "nobody" || !strings.Contains(res.text(), "Invalid e-mail address") || p.jobs() != jobs {
		t.Errorf("a mistake: %d %v", res.StatusCode, form)
	}
	if res := p.post("/server/email", "email", "new@example.com"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if job, payload := p.lastJob(); job.Op != api.OpTLSEmail || payload != `{"Email":"new@example.com"}` || job.Title != "Change the e-mail address for Let's Encrypt to new@example.com" {
		t.Errorf("%+v %s", job, payload)
	}
	if res := p.post("/server/email", "email", "newer@example.com"); res.StatusCode != 409 {
		t.Errorf("a second one: %d", res.StatusCode)
	}
}

// To end dpkg in the middle of its work leaves half installed packages.
func TestNobodyIsToldToEndDpkg(t *testing.T) {
	p := newServerPanel(t)
	for pid, want := range map[string]bool{"": false, "4711": true} {
		p.updates.Busy, p.updates.Script = true, &api.PackageScript{Command: "dpkg --unpack x.deb", PID: pid, Since: p.time.Add(-2 * time.Hour)}
		page := p.get("/server")
		if wantText(t, "server", page, "dpkg --unpack x.deb"); strings.Contains(page.text(), "sudo kill") != want {
			t.Errorf("PID %q: %s", pid, page.text())
		}
	}
}

func TestWhatTheOwnerHasLimited(t *testing.T) {
	p := newServerPanel(t)
	wantText(t, "no limits", p.get("/server"), "Automatic updates: on for everything", "Debian, security Automatic Always on")
	p.updates.Days, p.updates.Only = []string{"Mon", "Fri"}, []string{"nginx"}
	p.updates.Busy, p.updates.Script = true, &api.PackageScript{Command: "dpkg", PID: "1", Since: p.time.Add(-time.Minute)}
	page := p.get("/server")
	wantText(t, "limits", page, "Automatic updates: on Only on Mon, Fri. Only some packages.", "only installed on some days", "only packages with these names", "nginx")
	if strings.Contains(page.text(), "Always on") || strings.Contains(page.text(), "sudo kill") {
		t.Errorf("%s", page.text())
	}
}

// "Up to date" is only said if all lists were read, not long ago, and nothing is left over.
func TestUpToDateIsOnlySaidIfItIsKnown(t *testing.T) {
	was := newServerPanel(t).updates
	for name, tt := range map[string]struct {
		change func(p *serverPanel)
		want   string
	}{
		"all is well":          {func(*serverPanel) {}, "Up to date looked 23 Dec 2026, 08:01 UTC Look again"},
		"a repository is away": {func(p *serverPanel) { p.updates.Problems = []api.SourceProblem{{Source: "sury", Message: "x"}} }, "Nothing to install looked"},
		"nobody has looked":    {func(p *serverPanel) { p.updates.Tried = p.time.Add(-staleLists - time.Hour) }, "Nothing to install looked"},
		"a package is held":    {func(p *serverPanel) { p.updates.Kept = []string{"x"} }, "Nothing to install looked"},
		"a package is broken":  {func(p *serverPanel) { p.updates.Unfinished = []string{"x"} }, "Nothing to install looked"},
		"apt says nothing":     {func(p *serverPanel) { p.updates.Unknown = "x" }, "Not known looked"},
		"versions do not fit":  {func(p *serverPanel) { p.updates.Unmet = true }, "Not known What is pending is only known once the installation above is finished."},
		"a new server":         {func(p *serverPanel) { p.updates.Refreshed, p.updates.Soon = time.Time{}, true }, "Not known yet The server looks for updates in a few minutes."},
		"never":                {func(p *serverPanel) { p.updates.Refreshed = time.Time{} }, "Not known The server has not looked for updates yet."},
		"packages are at work": {func(p *serverPanel) { p.updates.Busy = true }, "Packages are being installed or removed This list is about to change."},
		"something is pending": {func(p *serverPanel) {
			p.updates.Pending = []api.Update{{Name: "a", From: "1", To: "2", Source: "debian"}}
		}, "Debian a: 1 → 2 Install : Debian Look again"},
		"pending, and at work": {func(p *serverPanel) {
			p.updates.Busy, p.updates.Pending = true, []api.Update{{Name: "a", To: "2", Source: "debian"}}
		}, "This list is about to change. Debian a: 2, new Installed together with the package that needs it. Look again"},
	} {
		p := newServerPanel(t)
		p.updates = was
		tt.change(p)
		page := p.get("/server")
		wantText(t, name, page, tt.want)
		if name != "all is well" && strings.Contains(page.text(), "Up to date") {
			t.Errorf("%s: up to date", name)
		}
	}
}

// The line on top names what this page would say, and nothing of other pages.
func TestTheServerPageNamesOnlyWhatIsUnknownAboutIt(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.networks = map[string]*api.NetworkSpec{"a.example": {Closed: true}}
	for _, op := range []string{api.OpBackupList, api.OpTLSList, api.OpFirewallStatus} {
		p.silent[op] = true
	}
	if page := p.get("/server").text(); strings.Contains(page, "could not be checked:") {
		t.Errorf("%s", page)
	}
	h := new(health)
	h.cannotCheckAt("a.example", texts.Verbatim("how its programs run"), texts.Verbatim("x"))
	h.cannotCheck(texts.Verbatim("something new"), texts.Verbatim("x"))
	if here := strings.Join(wordsOf(allUnchecked(h.unknownHere())), ", "); strings.Contains(here, "programs") || !strings.Contains(here, "something new") {
		t.Errorf("%s", here)
	}
	for op, want := range map[string]string{
		api.OpServiceList: "the services", api.OpUpdatesList: "the updates", api.OpFileList: "the files of the panel", api.OpSiteCheck: "the sites",
		api.OpNginxCheck: "the configuration of nginx", api.OpServerSettings: "the settings of the server", api.OpNotifyStatus: "the notifications by mail", api.OpDiskUsage: "what the sites take of the disks",
	} {
		p.silent[op] = true
		wantText(t, op, p.get("/server"), "This could not be checked: "+want+". The server agent could not check this.")
		p.silent[op] = false
	}
}

func TestTheServerPageSaysWhatItDoesNotKnow(t *testing.T) {
	p := newServerPanel(t)
	p.status.Email = "new@example.com"
	if page := p.get("/"); !strings.Contains(page.text(), "is in order") {
		t.Fatalf("%s", page.text())
	}
	p.status.EmailPending = true
	for _, path := range []string{"/", "/server"} {
		if page := p.get(path); strings.Contains(page.text(), "is in order") {
			t.Errorf("%s: %s", path, page.text())
		} else {
			wantText(t, path, page, "Let's Encrypt may still have the earlier e-mail address", "new@example.com", "The last attempt says")
		}
	}
	p.wantNothingTakenForGone(nil)
	p.status.Email, p.status.EmailPending, p.status.EmailUnknown = "", false, true
	for _, path := range []string{"/", "/server"} {
		wantText(t, path, p.get(path), "could not be checked", "the e-mail address for Let's Encrypt")
	}
	p.status.EmailUnknown = false
	p.files.Looking = true
	page := p.get("/")
	if wantText(t, "files", page, "could not be checked", "the files of the panel", "has not looked at all of them yet"); strings.Contains(page.text(), "is in order") {
		t.Errorf("%s", page.text())
	}
}

// The question names what the job does besides writing the file.
func TestTheQuestionAboutAFileSaysWhatRestarts(t *testing.T) {
	p := newServerPanel(t)
	for path, want := range map[string]string{
		"/etc/fail2ban/jail.d/simple-panel.conf":                "fail2ban restarts then",
		"/etc/systemd/system/nginx.service.d/simple-panel.conf": "nginx restarts then",
		"/etc/simple-panel/nginx/nginx.conf":                    "nginx reads it at once",
		"/etc/sysctl.d/00-simple-panel.conf":                    "The settings count at once",
		"/etc/modprobe.d/simple-panel.conf":                     "It counts when a program next asks",
	} {
		p.files.Changed = []api.ChangedFile{{Path: path, Hash: "1"}}
		wantText(t, path, p.panel.change(p.get("/server"), "/server/files/repair", "path", path, "hash", "1"), want)
	}
}

// The page in a language that has only files, in all the states that it has words for.
func TestTheServerPageInAnotherLanguage(t *testing.T) {
	p := newServerPanel(t)
	p.speaks(anotherLanguage(t))
	look := func(state string, wants ...string) {
		t.Helper()
		values := []string{"nginx", "MariaDB", "fail2ban", "cron", "PHP", "Redis", "Debian", "Let's Encrypt", "Europe/Warsaw", "UTC", "DB", "a.example", "b.example", "c.example", "d.example",
			"packages.sury.org", "nginx.org", "dlm.mariadb.com", "panel.example", "ola@example.com", "panel@example.com", "smtp.example.com:587", "cronie", "Look for updates"}
		page := p.get("/server")
		if found := englishOn(page, slices.DeleteFunc(values, func(s string) bool { return len(s) < 2 })...); len(found) > 0 || page.StatusCode != 200 {
			t.Errorf("%s: %d, in English: %q", state, page.StatusCode, found)
		}
		wantText(t, state, page, wants...)
	}
	look("all is well", "Ｕｐ ｔｏ ｄａｔｅ", "4 ｄａｙｓ (2–4)")
	for _, name := range []string{"a.example", "b.example", "c.example", "d.example"} {
		site := p.activeSite(name)
		p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns})
	}
	was := slices.Clone(p.services.Services)
	for _, state := range []string{api.ServiceStarting, api.ServiceStopped, api.ServiceFailed, api.ServiceOff, api.ServiceMissing} {
		for i := range 6 { // two sites as well
			p.services.Services[i].State = state
		}
		look(state)
	}
	copy(p.services.Services, was)
	p.services.Services[0].OldSince, p.services.Services[0].OldReason, p.services.Services[1].Disabled = p.time, "x", true
	p.services.Services[3].State, p.services.Services[3].Instead = api.ServiceMissing, "cronie"
	p.settings = api.ServerSettings{SwapMB: 0, FreeMB: 1000, MemoryMB: 8000, NumbersOfSites: true, People: []api.Person{{Name: "d.example", UID: 20001}}, Shared: []api.SharedNumber{{Name: "a.example", Site: domain("b.example")}}, Database: &api.DatabaseMemory{PoolMB: 128, DataMB: 3000}, Redis: true}
	p.networks = map[string]*api.NetworkSpec{"a.example": {}}
	p.nginx.Problem = "x"
	p.status.Disks[0].Percent, p.status.UnknownDisks = 96, []string{"/x"}
	p.notify.Failing, p.notify.Limited, p.notify.LastMail = "x", true, p.time
	p.files.Changed = []api.ChangedFile{{Path: "/x", Hash: "1"}}
	p.updates.Pending = []api.Update{{Name: "a", From: "1", To: "2", Source: api.SourceSecurity}, {Name: "b", From: "1", To: "2", Source: api.SourceNginx}, {Name: "c", From: "1", To: "2", Source: api.SourceMariaDB}, {Name: "d", From: "1", To: "2", Source: api.SourceSury},
		{Name: "e", From: "1", To: "2", Source: api.SourceRedis}, {Name: "f", From: "1", To: "2", Source: api.SourcePanel}, {Name: "g", To: "2", Source: api.SourceOther}, {Name: "h", From: "1", To: "2", Source: api.SourceDebian}, {Name: "i", To: "3", Source: api.SourceDebian}}
	p.updates.Kept, p.updates.Held, p.updates.KeptSince = []string{"1", "2", "3", "4", "5", "6", "7"}, []string{"1"}, p.time.Add(-100*time.Hour)
	p.updates.Days, p.updates.Only, p.updates.Left, p.updates.Overdue = []string{"5"}, []string{"x"}, []string{"y"}, []string{"a"}
	*p.source("panel"), p.source("nginx").Really = api.UpdateSource{Name: "panel"}, false
	p.updates.Unfinished, p.updates.Repair = []string{"a"}, []api.Update{{Name: "a", From: "1", To: "2"}}
	look("a lot is wrong", "Ｉｔ ｉｎｓｔａｌｌｓ 1 ｐａｃｋａｇｅ")
	if err := p.Store.HideAdvice(t.Context(), swapAdvice, "no-room"); err != nil {
		t.Fatal(err)
	}
	p.updates.Pending, p.updates.Repair, p.updates.RepairProblem, p.updates.Security = nil, nil, "x", false
	p.status.Load[0], p.status.CPUs, p.status.MemoryMB, p.status.Started = -1, 1, 0, p.time.Add(-time.Minute)
	look("another lot", "1 ｈｉｄｄｅｎ ｒｅｃｏｍｍｅｎｄａｔｉｏｎ")
	p.updates.Off, p.updates.Unmet, p.updates.Unfinished, p.updates.RepairProblem = []string{"x"}, true, nil, ""
	look("nothing is known", "Ａｕｔｏｍａｔｉｃ ｕｐｄａｔｅｓ: ｂｌｏｃｋｅｄ")
	p.post("/server/updates/look")
	p.updates = api.UpdatesList{Busy: true}
	look("while packages are installed", "Ｓｈｏｗ ｐｒｏｇｒｅｓｓ")
	p.updates = api.UpdatesList{Soon: true}
	look("a new server", "ｉｎ ａ ｆｅｗ ｍｉｎｕｔｅｓ")
	p.updates = api.UpdatesList{}
	look("never", "ｈａｓ ｎｏｔ ｌｏｏｋｅｄ")
}

// What the page says about an agent that does not answer is in its language as well.
func TestARefusalOfTheServerPageIsInItsLanguage(t *testing.T) {
	p := newServerPanel(t)
	p.speaks(anotherLanguage(t))
	for path, op := range map[string]string{"/server/updates/install": api.OpUpdatesList, "/server/files/repair": api.OpFileList, "/server/reboot": api.OpServerStatus} {
		p.silent[op] = true
		page := p.post(path, "finish", "yes")
		notices := 0
		for n := range page.nodes() {
			if has(n, "data-notice") {
				notices++
				var b strings.Builder
				if err := html.Render(&b, n); err != nil {
					t.Fatal(err)
				}
				if found := englishOn(response{body: b.String()}); len(found) > 0 {
					t.Errorf("%s: in English: %q", path, found)
				}
			}
		}
		if page.StatusCode != http.StatusServiceUnavailable || notices != 1 {
			t.Errorf("%s: %d with %d notices", path, page.StatusCode, notices)
		}
		p.silent[op] = false
	}
}
