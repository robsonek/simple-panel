package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// slow makes the agent answer these questions of the overview too late.
func (p *calmSite) slow(ops ...string) {
	for _, op := range ops {
		p.overviewLimits[op] = 20 * time.Millisecond
	}
}

// turnedOff is what the panel and the server have once the site was turned off.
func (p *calmSite) turnedOff() {
	p.t.Helper()
	p.request(func(spec *api.SiteSpec) { spec.Enabled = false }, store.JobSucceeded)
	p.state.Applied, p.cron.SiteEnabled, p.programs[0].State = p.latest(p.site.ID).Spec.Fingerprint(), new(false), api.ProgramOff
	p.services.Services[4].State = api.ServiceOff
}

// request changes the settings of the site in the panel, with a job that ends like this.
func (p *calmSite) request(change func(spec *api.SiteSpec), status store.JobStatus) {
	p.t.Helper()
	site := p.latest(p.site.ID)
	if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, site.Version(), change, "x", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
	p.finish(status, "no")
}

// withoutKeys takes the only key away, in the panel and on the server.
func (p *calmSite) withoutKeys() {
	p.t.Helper()
	list := p.sshKeys()
	if _, err := p.Store.DeleteSSHKey(p.t.Context(), p.site.ID, list.Version(), list.Keys[0].ID, "x", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	p.keys = api.SSHKeysStatus{Closed: true}
}

// rows are what the overview says about each tab.
func (p *calmSite) rows() (rows []string) {
	for n := range p.get(sitePath(p.site) + "/server").nodes() {
		if n.Data == "li" && strings.Contains(attr(n.Parent, "class"), "overview-rows") {
			rows = append(rows, strings.TrimSpace(textBelow(n)))
		}
	}
	return rows
}

// The word on top is the worst that is true of the site and of its rows, and the sentences name each row that has something
// to look at.
func TestTheWordOnTopOfTheOverview(t *testing.T) {
	ends := func(p *calmSite) { p.tls.Certificate.NotAfter = p.time.Add(day) }
	broken := func(p *calmSite) { p.programs[0].State = api.ProgramBroken }
	silent := func(p *calmSite) { p.silence[api.OpDBList] = rpc.Failed("no", nil) }
	starting := func(p *calmSite) { p.redis[0].State = api.ServiceStarting }
	slow := func(p *calmSite) { p.slow(api.OpSiteNetwork) }
	missing := func(p *calmSite) { p.state.Drift = []string{"php.log is missing"} }
	byHand := func(p *calmSite) { p.state.Drift, p.state.ByHand = []string{"/etc/x was changed"}, []string{"/etc/x"} }
	password := func(p *calmSite) {
		p.request(func(spec *api.SiteSpec) { spec.Access = withPassword("bob") }, store.JobSucceeded)
		p.state.Applied = p.latest(p.site.ID).Spec.Fingerprint()
	}
	late := func(ops ...string) func(p *calmSite) { return func(p *calmSite) { p.slow(ops...) } }
	fails := func(op string) func(p *calmSite) {
		return func(p *calmSite) { p.silence[op] = rpc.Failed("no", nil) }
	}
	for name, tt := range map[string]struct {
		changes []func(p *calmSite)
		want    string
	}{
		// Whether a password goes over http, only the answer about the certificate tells.
		"a password":                 {[]func(p *calmSite){password}, "In order The server matches the settings. PHP"},
		"a password, late":           {[]func(p *calmSite){password, late(api.OpTLSStatus)}, "Not all was told in time The server matches the settings. Not told in time: Certificate and Access. Load"},
		"a password, not known":      {[]func(p *calmSite){password, fails(api.OpTLSStatus)}, "Not certain The server matches the settings. Not known: Certificate and Access. PHP"},
		"a password, also over http": {[]func(p *calmSite){password, func(p *calmSite) { p.tls.Redirect = false }}, "Needs a look The server matches the settings. Look at: Access. PHP"},
		// The header is not green either then.
		"all sites, late":          {[]func(p *calmSite){late(api.OpSiteCheck)}, "Not all was told in time The server matches the settings. It could not be found out in time whether the whole site is on the server."},
		"all sites, not known":     {[]func(p *calmSite){fails(api.OpSiteCheck)}, "Not certain The server matches the settings. It is not known whether the whole site is on the server. PHP"},
		"all sites, late, and odd": {[]func(p *calmSite){late(api.OpSiteCheck), ends}, "Needs a look The server matches the settings. It could not be found out in time whether the whole site is on the server. Load this page again in a moment. Look at: Certificate."},
		"the disk, late":           {[]func(p *calmSite){late(api.OpDiskUsage)}, "In order The server matches the settings. PHP"},
		// What the row PHP repeats does not hide what is not known there.
		"a file is missing, PHP late":      {[]func(p *calmSite){missing, late(api.OpServiceList)}, "Changed This is no longer as the panel left it: php.log is missing Not told in time: PHP. Load"},
		"a file is missing, PHP not known": {[]func(p *calmSite){missing, fails(api.OpServiceList)}, "Changed This is no longer as the panel left it: php.log is missing Not known: PHP."},
		"a job has failed":                 {[]func(p *calmSite){func(p *calmSite) { p.request(func(*api.SiteSpec) {}, store.JobFailed); p.state.Applied = "" }}, "As before the job The site still is as it was before the job that failed. PHP Not certain"},
		"odd":                              {[]func(p *calmSite){ends}, "Needs a look The server matches the settings. Look at: Certificate. PHP"},
		"broken":                           {[]func(p *calmSite){broken}, "Something is wrong The server matches the settings. Something is wrong with: Programs. PHP"},
		"broken and odd":                   {[]func(p *calmSite){ends, broken}, "Something is wrong The server matches the settings. Something is wrong with: Programs. Look at: Certificate. PHP"},
		"not known":                        {[]func(p *calmSite){silent}, "Not certain The server matches the settings. Not known: Databases. PHP"},
		"under way":                        {[]func(p *calmSite){starting}, "Not all is ready yet The server matches the settings. Under way or still to come: Redis. PHP"},
		"odd, not known":                   {[]func(p *calmSite){ends, silent}, "Needs a look The server matches the settings. Look at: Certificate. Not known: Databases. PHP"},
		"changed as well":                  {[]func(p *calmSite){broken, func(p *calmSite) { p.state.Applied = "x" }}, "Something is wrong The server has other settings"},
		"late":                             {[]func(p *calmSite){slow}, "Not all was told in time The server matches the settings. Not told in time: Network. Load this page again in a moment. PHP"},
		"late and odd":                     {[]func(p *calmSite){slow, ends}, "Needs a look The server matches the settings. Look at: Certificate. Not told in time: Network."},
		// The keys go on although the site is off, and only that is no word about calm.
		"disabled": {[]func(p *calmSite){(*calmSite).turnedOff},
			"Needs a look The server matches the settings. Look at: SSH. PHP Turned off Certificate Valid Access Disabled The site is disabled, so visitors only see an error."},
		"disabled without a key": {[]func(p *calmSite){(*calmSite).turnedOff, (*calmSite).withoutKeys}, "Disabled The server matches the settings. PHP Turned off"},
		// What stands above is no reason to look at a tab, which would only lead back here.
		"a file is missing": {[]func(p *calmSite){missing}, "Changed This is no longer as the panel left it: php.log is missing Apply the settings again PHP Not certain"},
		"changed by hand":   {[]func(p *calmSite){byHand, ends}, "Changed This is no longer as the panel left it: /etc/x was changed Look at: Certificate. Applying"},
		"no answer about the site": {[]func(p *calmSite){func(p *calmSite) { p.silence[api.OpSiteStatus] = rpc.Failed("no", nil) }, broken},
			"Something is wrong The server agent could not check this."},
	} {
		p := newCalmSite(t)
		for _, change := range tt.changes {
			change(p)
		}
		page := p.get(sitePath(p.site) + "/server")
		if !strings.HasPrefix(page.text(), tt.want) {
			t.Errorf("%s: %s, want %s", name, page.text(), tt.want)
		}
		if strings.HasPrefix(tt.want, "Not all was told") && strings.Contains(page.body, "status-orange") {
			t.Errorf("%s: late, and orange nevertheless: %s", name, page.body)
		}
	}
}

// Each state of the site together with each of a row: the color on top is the worse one, and "In order" is there only if every
// row is calm.
func TestTheWorstOfSiteAndRowsIsOnTop(t *testing.T) {
	const red, orange, gray, blue, green = "status-red", "status-orange", "status-secondary", "status-blue", "status-green"
	type state struct {
		how    howBad
		class  string
		change func(p *calmSite)
	}
	same := func(*api.SiteSpec) {}
	sites := map[string]state{
		"calm":                {isCalm, green, func(*calmSite) {}},
		"a warning":           {isOdd, orange, func(p *calmSite) { p.state.Warnings = []string{"The target is loose."} }},
		"a difference":        {isOdd, orange, func(p *calmSite) { p.state.Drift = []string{"php.log is missing"} }},
		"other settings":      {isOdd, orange, func(p *calmSite) { p.state.Applied = "x" }},
		"needs somebody":      {isOdd, orange, func(p *calmSite) { p.state.Attention = "x" }},
		"a job that failed":   {isLate, gray, func(p *calmSite) { p.request(same, store.JobFailed); p.state.Applied = "" }}, // PHP only repeats that
		"a job that was cut":  {isLate, gray, func(p *calmSite) { p.request(same, store.JobInterrupted) }},
		"no answer, an error": {isUnknown, gray, func(p *calmSite) { p.silence[api.OpSiteStatus] = rpc.Failed("no", nil) }},
		"no answer in time":   {isLate, gray, func(p *calmSite) { p.slow(api.OpSiteStatus) }},
		"a worse answer":      {isBad, red, func(p *calmSite) { p.broken["shop.example"] = api.SiteCutOff }},
	}
	rows := map[string]state{
		"calm":      {isCalm, green, func(*calmSite) {}},
		"coming":    {isComing, blue, func(p *calmSite) { p.redis[0].State = api.ServiceStarting }},
		"late":      {isLate, gray, func(p *calmSite) { p.slow(api.OpSiteNetwork) }},
		"not known": {isUnknown, orange, func(p *calmSite) { p.silence[api.OpDBList] = rpc.Failed("no", nil) }},
		"odd":       {isOdd, orange, func(p *calmSite) { p.tls.Certificate.NotAfter = p.time.Add(day) }},
		"broken":    {isBad, red, func(p *calmSite) { p.cron.Jobs[0].Last.ExitCode = 3 }},
	}
	for siteName, site := range sites {
		for rowName, row := range rows {
			p := newCalmSite(t)
			site.change(p)
			row.change(p)
			page := p.get(sitePath(p.site) + "/server")
			class, top := row.class, ""
			if site.how >= row.how {
				class = site.class
			}
			for n := range page.nodes() {
				if words := strings.Fields(attr(n, "class")); top == "" && slices.Contains(words, "status") {
					top = words[1]
				}
			}
			calm := strings.HasPrefix(page.text(), "In order")
			if top != class || calm != (row.how == isCalm && (siteName == "calm" || siteName == "a warning")) {
				t.Errorf("%s, a row that is %s: the word is %s and not %s: %s", siteName, rowName, top, class, page.text())
			}
			if len(p.rows()) != 11 {
				t.Errorf("%s, a row that is %s: rows are missing: %s", siteName, rowName, page.text())
			}
		}
	}
}

// Without the agent, what the panel knows by itself is still there: a job of a list that has failed, and a version of PHP that
// is too old.
func TestTheOverviewWithoutTheAgent(t *testing.T) {
	over := make(chan struct{})
	defer close(over)
	for name, gone := range map[string]func(p *calmSite){
		"gone": func(p *calmSite) {
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, errors.New("hang up") })
		},
		"silent": func(p *calmSite) {
			p.agentTimeout = 20 * time.Millisecond
			p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { <-over; return nil, nil })
		},
	} {
		p := newCalmSite(t)
		p.addCron("true")
		p.finish(store.JobFailed, "no")
		p.time = time.Date(2029, 1, 2, 0, 0, 0, 0, time.UTC)
		p.signIn()
		gone(p)
		wantText(t, name, p.get(sitePath(p.site)+"/server"), "Something is wrong ", "Something is wrong with: PHP and Cron.",
			"What stands below, the panel knows by itself. Nothing else about this site is known right now.",
			"PHP End of life PHP itself has not supported it since 31 Dec 2028.", "Cron Error: Add it: this job failed.")
		if rows := p.rows(); len(rows) != 2 {
			t.Errorf("%s: %q", name, rows)
		}
		p = newCalmSite(t)
		gone(p)
		if text := p.get(sitePath(p.site) + "/server").text(); !strings.HasPrefix(text, "Not known ") || !strings.HasSuffix(text, "So nothing about this site is known right now.") {
			t.Errorf("%s, and the panel knows nothing: %s", name, text)
		}
	}
}

// A row can say that the reason stands above. If it does not stand there, the row counts, or the word would be calm.
func TestARowWhoseReasonIsNowhereCounts(t *testing.T) {
	row := overviewRow{Name: texts.Verbatim("PHP"), Lines: []overviewLine{{Bad: isOdd, Above: true}}}
	view := siteOverview{Rows: []overviewRow{row}}
	view.judge(store.Site{Spec: api.SiteSpec{Enabled: true}}, isCalm)
	if view.Class != "status-orange" || len(view.Beside) != 1 {
		t.Errorf("%+v", view.serverState)
	}
}

// What the server says about all sites at once can be worse than what it says about this one, or all that it says.
func TestTwoAnswersAboutASite(t *testing.T) {
	const once = "Not complete The server has said that a moment ago, and now that all is in order. Load this page again."
	const asked = "Asked about all sites, the server says about this one: Not complete."
	for name, tt := range map[string]struct {
		change func(p *calmSite)
		want   string
	}{
		"in order":     {func(*calmSite) {}, once + " PHP"},
		"under way":    {func(p *calmSite) { p.redis[0].State = api.ServiceStarting }, "Not complete The server matches the settings. " + asked + " Under way or still to come: Redis. PHP"},
		"a broken row": {func(p *calmSite) { p.cron.Jobs[0].Last.ExitCode = 3 }, "Not complete The server matches the settings. " + asked + " Something is wrong with: Cron. PHP"},
		"a warning":    {func(p *calmSite) { p.state.Warnings = []string{"The target is loose."} }, "Not complete The server matches the settings. " + asked},
		"no answer":    {func(p *calmSite) { p.silence[api.OpSiteStatus] = rpc.Failed("no", nil) }, "Not complete The server agent could not check this. The reason is in the log of the panel. " + asked},
		"a difference": {func(p *calmSite) { p.state.Drift = []string{"x is missing"} }, "Not complete This is no longer as the panel left it: " + asked + " x is missing"},
	} {
		p := newCalmSite(t)
		p.broken["shop.example"] = api.SiteCutOff
		tt.change(p)
		if text := p.get(sitePath(p.site) + "/server").text(); !strings.HasPrefix(text, tt.want) {
			t.Errorf("%s: %s, want %s", name, text, tt.want)
		}
	}
}

// A restore that has failed is over once the site was saved again, or a job of it has succeeded.
func TestAFailedRestoreIsOverOnceSomethingHasSucceeded(t *testing.T) {
	for name, tt := range map[string]struct {
		ended, saved time.Duration // from the end of the last job on, which has succeeded; no backup if saved is 0
		reason       string        // of the backup
		counts       bool
	}{
		"at the same time":               {counts: true},
		"before a job that succeeded":    {ended: -time.Hour},
		"after the last backup":          {ended: time.Hour, saved: time.Minute, counts: true},
		"before a backup":                {ended: time.Minute, saved: time.Hour},
		"its own backup is not a repair": {ended: time.Minute, saved: time.Hour, reason: api.BackupBeforeRestore, counts: true},
	} {
		p := newCalmSite(t)
		ended := p.time.Add(tt.ended)
		p.backups.LastRestore = &api.BackupRestored{Began: ended.Add(-time.Second), Ended: ended, Error: "no"}
		if p.snapshots = []api.BackupSnapshot{}; tt.saved != 0 {
			p.snapshots = append(p.snapshots, api.BackupSnapshot{Place: api.BackupLocal, ID: snapID, Time: p.time.Add(tt.saved), Reason: tt.reason})
		}
		row, page := p.overviewRow(p.site, "Backups"), p.get(sitePath(p.site)+"/server")
		if strings.Contains(row, "The last restore began on") != tt.counts || strings.HasPrefix(page.text(), "Something is wrong ") != tt.counts {
			t.Errorf("%s: %s", name, page.text())
		}
	}
}

// What has succeeded in between is not forgotten once another job fails. That has a sentence of its own.
func TestAFailedRestoreStaysOverAfterALaterFailure(t *testing.T) {
	p := newCalmSite(t)
	p.snapshots = []api.BackupSnapshot{}
	p.time = p.time.Add(time.Minute)
	ended := p.time
	p.backups.LastRestore = &api.BackupRestored{Began: ended.Add(-time.Second), Ended: ended, Error: "no"}
	const says = "The last restore began on"
	same := func(*api.SiteSpec) {}
	p.time = p.time.Add(time.Minute)
	p.request(same, store.JobFailed)
	p.wantRow(p.site, "Backups", says)
	p.time = p.time.Add(time.Minute)
	p.request(same, store.JobSucceeded)
	for _, later := range []store.JobStatus{store.JobFailed, store.JobInterrupted} {
		p.time = p.time.Add(time.Minute)
		p.request(same, later)
		if row := p.overviewRow(p.site, "Backups"); row == "" || strings.Contains(row, says) {
			t.Errorf("%s: %s", later, row)
		}
	}
}

// The parts of a row ask at the same time. One that has failed is not hidden by those that are only late.
func TestAFailureIsNotTakenForALateAnswer(t *testing.T) {
	for range 3000 {
		missing := new(unheard)
		var all sync.WaitGroup
		for i := range 4 {
			err := error(context.DeadlineExceeded)
			if i == 1 {
				err = errors.New("no")
			}
			all.Go(func() { missing.note(err) })
		}
		all.Wait()
		if missing.onlyLate() {
			t.Fatal("one has failed")
		}
	}
	missing := new(unheard)
	if missing.onlyLate() {
		t.Error("nothing is late")
	}
	if missing.note(context.DeadlineExceeded); !missing.onlyLate() {
		t.Error("it is late")
	}
}

// A browser shows this header beside the request: it is how somebody finds out what a slow overview waits for.
func TestTheOverviewSaysHowLongEachQuestionTook(t *testing.T) {
	p := newCalmSite(t)
	p.slow(api.OpSiteNetwork)
	for _, path := range []string{"/server", "?now=1"} {
		header := p.get(sitePath(p.site) + path).Header.Get("Server-Timing")
		for _, op := range []string{api.OpSiteStatus, api.OpSiteNetwork, api.OpCronStatus, api.OpTLSStatus} {
			if !regexp.MustCompile(`(^|, )` + regexp.QuoteMeta(op) + `;dur=\d+\.\d(,|$)`).MatchString(header) {
				t.Errorf("%s: nothing about %s: %s", path, op, header)
			}
		}
	}
	if header := p.get(sitePath(p.site)).Header.Get("Server-Timing"); header != "" {
		t.Errorf("a page that has asked nothing: %s", header)
	}
}

// A row is made in a goroutine of its own, where a panic would end the panel for everybody.
func TestARowThatPanicsEndsOnlyItsRequest(t *testing.T) {
	broken := askRow(func(*http.Request, store.Site, *overviewRow) error { panic("no") })
	if err := broken.safely("sites_x", nil, store.Site{}, nil); err == nil || !strings.HasPrefix(err.Error(), "the row sites_x: no\n") {
		t.Errorf("%v", err)
	}
}
