package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// polled returns the hx-get of a page or fragment, or "".
func polled(res response) string {
	for n := range res.nodes() {
		if url := attr(n, "hx-get"); url != "" && attr(n, "hx-trigger") == "every 1s" {
			return url
		}
	}
	return ""
}

func TestJobProgress(t *testing.T) {
	p := signedIn(t)
	ctx := t.Context()
	id := p.createJob("Install PHP 8.4")
	page := p.get(fmt.Sprintf("/jobs/%d", id))
	if page.StatusCode != 200 || !strings.Contains(page.text(), "Install PHP 8.4") || !strings.Contains(page.text(), "Queued") {
		t.Errorf("%d %s", page.StatusCode, page.text())
	}
	url := polled(page)

	step := func(name string, change func() error, want ...string) response {
		t.Helper()
		// htmx keeps polling and changes nothing when there is no content.
		if res := p.get(url, "HX-Request", "true"); res.StatusCode != 204 {
			t.Errorf("before %s: %d, want 204", name, res.StatusCode)
		}
		if err := change(); err != nil {
			t.Fatal(err)
		}
		res := p.get(url, "HX-Request", "true")
		if res.StatusCode != 200 || strings.Contains(res.body, "<html") {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.body)
		}
		for _, w := range want {
			if !strings.Contains(res.text(), w) {
				t.Errorf("%s: %q does not contain %q", name, res.text(), w)
			}
		}
		url = polled(res)
		return res
	}
	step("the start", func() error { _, err := p.startOldest(); return err }, "Running")
	step("a line", func() error { return p.Store.AppendJobLog(ctx, id, p.time, "Reading package lists") }, "Reading package lists")
	step("another line", func() error { return p.Store.AppendJobLog(ctx, id, p.time, "Unpacking") }, "Reading package lists", "Unpacking")
	last := step("the end", func() error {
		return p.Store.FinishJob(ctx, id, store.JobFailed, "The package source does not answer.", p.time)
	}, "Failed", "The package source does not answer.", "Unpacking")
	if url != "" {
		t.Errorf("polling goes on after the end: %s", last.body)
	}
	if page := p.get(fmt.Sprintf("/jobs/%d", id)); polled(page) != "" || !strings.Contains(page.text(), "Failed") {
		t.Errorf("page of the finished job: %s", page.text())
	}
}

func TestJobsAreEscapedAndListed(t *testing.T) {
	p := signedIn(t)
	const name = `<script>alert(1)</script>`
	if res := p.get("/jobs"); !strings.Contains(res.text(), "No jobs yet") {
		t.Errorf("empty list: %s", res.text())
	}
	id := p.createJob("Create " + name)
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	if err := p.Store.AppendJobLog(t.Context(), id, p.time, "Log of "+name); err != nil {
		t.Fatal(err)
	}
	if err := p.Store.FinishJob(t.Context(), id, store.JobInterrupted, "Message of "+name, p.time); err != nil {
		t.Fatal(err)
	}
	job := fmt.Sprintf("/jobs/%d", id)
	for path, want := range map[string][]string{
		"/jobs":           {"Create "},
		job:               {"Create ", "Log of ", "Message of "},
		job + "/progress": {"Log of ", "Message of "},
	} {
		res := p.get(path)
		if res.StatusCode != 200 || strings.Contains(res.body, name) || !strings.Contains(res.text(), "Interrupted") {
			t.Errorf("%s: %d %s", path, res.StatusCode, res.body)
		}
		for _, w := range want {
			if !strings.Contains(res.text(), w+name) {
				t.Errorf("%s: %q lacks %q", path, res.text(), w+name)
			}
		}
	}
	if !strings.Contains(p.get("/jobs").body, `href="`+job+`"`) {
		t.Error("the list does not link to the job")
	}
}

func TestUnknownJobs(t *testing.T) {
	p := signedIn(t)
	for _, path := range []string{"/jobs/99", "/jobs/x", "/jobs/99/progress", "/jobs/99999999999999999999"} {
		if res := p.get(path); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
}

func TestJobPageSaysThatTheAgentIsMissing(t *testing.T) {
	p := signedIn(t)
	id := p.createJob("Install PHP 8.4")
	page := p.get(fmt.Sprintf("/jobs/%d", id))
	const notice = "waiting for its agent"
	if strings.Contains(page.text(), notice) {
		t.Errorf("before it is known: %s", page.text())
	}

	p.Queue = jobs.New(p.Store, rpc.NewClient("/nonexistent"))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { p.Queue.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); !p.Queue.WaitingForAgent(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the queue does not wait")
		}
	}

	// An open page learns about it too, once.
	res := p.get(polled(page), "HX-Request", "true")
	if res.StatusCode != 200 || !strings.Contains(res.text(), notice) || !strings.Contains(res.text(), "Queued") || polled(res) == "" {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	if res := p.get(polled(res), "HX-Request", "true"); res.StatusCode != 204 {
		t.Errorf("without a change: %d", res.StatusCode)
	}
}

// A page that somebody left open must not keep the session alive.
func TestJobProgressDoesNotKeepTheSessionAlive(t *testing.T) {
	p := signedIn(t)
	url := polled(p.get(fmt.Sprintf("/jobs/%d", p.createJob("Install PHP 8.4"))))
	p.wantSessionToEnd(url)
}

// wantSessionToEnd asks for a URL again and again, as an open page does, until the
// session has been idle for too long.
func (p *panel) wantSessionToEnd(url string) {
	p.t.Helper()
	p.get("/account")
	for range 59 {
		p.time = p.time.Add(time.Minute)
		if res := p.get(url, "HX-Request", "true"); res.StatusCode >= 300 || res.Header.Get("HX-Redirect") != "" {
			p.t.Fatalf("%s: %d %v", url, res.StatusCode, res.Header)
		}
	}
	p.time = p.time.Add(time.Minute)
	if res := p.get(url, "HX-Request", "true"); res.Header.Get("HX-Redirect") != "/login" {
		p.t.Errorf("%s keeps the session alive: %d %v", url, res.StatusCode, res.Header)
	}
}

func TestAWaitingJobSaysWhatItWaitsFor(t *testing.T) {
	p := signedIn(t)
	restore, err := p.Queue.Enqueue(t.Context(), api.OpBackupRestore, map[string]string{"Site": "a.example"}, "Restore a.example", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	apply, err := p.Queue.Enqueue(t.Context(), api.OpSiteApply, map[string]string{"Domain": "a.example"}, "Apply a.example", 1)
	if err != nil {
		t.Fatal(err)
	}
	page := p.get(fmt.Sprintf("/jobs/%d", apply))
	wantText(t, "job", page, "This job waits for Restore a.example", "which has to end first. Both are about a.example.")
	if !strings.Contains(page.body, fmt.Sprintf(`<a href="/jobs/%d">Restore a.example</a>`, restore)) {
		t.Error("no link to the other job")
	}
}

// Whoever has started something wants to see what became of it, also if the site was changed since.
func TestAJobLeadsToItsResult(t *testing.T) {
	p := newBackupPanel(t)
	site := p.activeSite("a.example")
	path := sitePath(site)
	const ofSite, gone = `{"Site":"a.example"}`, `{"Site":"gone.example"}`
	job, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, api.CronJob{Schedule: must(ident.ParseCronExpr("* * * * *")), Command: "date", Enabled: true}, "x", 0, p.time)
	if err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	if _, err := p.Store.AddProgram(t.Context(), site.ID, 0, api.Program{Name: must(ident.ParseProgramName("queue")), Command: "x", StopMinutes: 10, Enabled: true}, false, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	aboutJob, output := fmt.Sprintf(`{"Site":"a.example","ID":%d}`, job.ID), fmt.Sprintf("%s/cron/%d/output", path, job.ID)
	ended := func(op, payload string, status store.JobStatus) response {
		t.Helper()
		id, err := p.Queue.Enqueue(t.Context(), op, json.RawMessage(payload), "A job", 1)
		if err != nil {
			t.Fatal(err)
		}
		if page := p.get(fmt.Sprintf("/jobs/%d", id)); strings.Contains(page.body, "job-next") {
			t.Errorf("%s has not ended: %s", op, page.text())
		}
		p.finish(status, "")
		return p.get(fmt.Sprintf("/jobs/%d", id))
	}
	for _, tt := range []struct{ op, payload, path, text string }{
		{api.OpBackupRun, `{"Site":null}`, "/backups", "Go to the page Backups"},
		{api.OpBackupRun, ofSite, path + "/backups", "Go to the tab Backups of a.example"},
		{api.OpBackupRun, gone, "/backups", "Go to the page Backups"},
		{api.OpBackupSchedule, `{"Hours":6}`, "/backups", "Go to the page Backups"},
		{api.OpBackupRestore, ofSite, path + "/backups", "Go to the tab Backups of a.example"},
		{api.OpSiteRestore, ofSite, path, "Go to a.example"},
		{api.OpSiteRestore, gone, "/sites", "Go to the page Sites"}, // which takes it over
		{api.OpSiteApply, `{"Domain":"a.example"}`, path, "Go to a.example"},
		{api.OpSiteApply, `{"Domain":"gone.example"}`, "", ""},
		{api.OpTLSIssue, `{"Domain":"a.example"}`, path + "/tls", "Go to the tab Certificate of a.example"},
		{api.OpDBDrop, `{"Site":"a.example","ID":"x"}`, path + "/databases", "Go to the tab Databases of a.example"},
		{api.OpCronApply, ofSite, path + "/cron", "Go to the tab Cron of a.example"},
		{api.OpCronRun, aboutJob, output, "Show the output"},
		{api.OpCronStop, aboutJob, output, "Show the output"},
		{api.OpCronRun, `{"Site":"a.example","ID":7}`, path + "/cron", "Go to the tab Cron of a.example"}, // it was deleted since
		{api.OpProgramRestart, `{"Site":"a.example","Name":"queue"}`, path + "/program/queue", "Go to the program queue"},
		{api.OpProgramRestart, `{"Site":"a.example","Name":"gone"}`, path + "/programs", "Go to the tab Programs of a.example"},
		{api.OpSSHKeysApply, ofSite, path + "/ssh", "Go to the tab SSH of a.example"},
		{api.OpPHPInstall, `{"Version":"8.3"}`, "/php", "Go to the page PHP"},
		{api.OpPHPRemove, `{"Version":"8.3"}`, "/php", "Go to the page PHP"},
		{api.OpPHPExtensionAdd, `{"Version":"8.3","Extension":"soap"}`, "/php", "Go to the page PHP"},
		{api.OpPHPExtensionRemove, `{"Version":"8.3","Extension":"soap"}`, "/php", "Go to the page PHP"},
		{api.OpFirewallApply, `{}`, "/firewall", "Go to the page Firewall"},
		{api.OpServiceRestart, `{"Name":"php","Site":"a.example"}`, "/server", "Go to the page Server"},
		{api.OpUpdatesMode, `{"Source":"nginx"}`, "/server", "Go to the page Server"},
		{api.OpSiteDelete, `{"Domain":"a.example"}`, "/sites", "Go to the page Sites"},
	} {
		page := ended(tt.op, tt.payload, store.JobSucceeded)
		if tt.path == "" {
			if strings.Contains(page.body, "job-next") {
				t.Errorf("%s %s: %s", tt.op, tt.payload, page.text())
			}
		} else if want := fmt.Sprintf(`<p class="job-next"><a class="btn btn-primary" href="%s">%s</a></p>`, tt.path, tt.text); strings.Count(page.body, "job-next") != 1 || !strings.Contains(page.body, want) {
			t.Errorf("%s %s: no %s in %s", tt.op, tt.payload, want, page.body)
		}
	}
	// What has failed leads to where it can be tried again.
	for op, want := range map[string]string{api.OpSiteDelete: "Go to a.example", api.OpCronRun: "Go to the tab Cron of a.example", api.OpBackupRun: "Go to the tab Backups of a.example"} {
		wantText(t, op+" failed", ended(op, `{"Domain":"a.example","Site":"a.example","ID":7}`, store.JobFailed), want)
	}
}
