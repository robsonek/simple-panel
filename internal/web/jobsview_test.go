package web

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// withoutAgent has a queue whose agent cannot be reached, and waits until it knows that.
func (p *panel) withoutAgent() {
	p.t.Helper()
	p.Queue = jobs.New(p.Store, rpc.NewClient("/nonexistent"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Queue.Run(ctx); close(done) }()
	p.t.Cleanup(func() { cancel(); <-done })
	for deadline := time.Now().Add(10 * time.Second); !p.Queue.WaitingForAgent(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatal("the queue does not wait")
		}
	}
}

func TestEachReasonToWaitHasWords(t *testing.T) {
	said := map[string]jobs.Reason{}
	for _, reason := range jobs.Reasons {
		words := whyItWaits(jobs.Wait{Why: reason, About: "a.example"})
		if words == nil {
			t.Errorf("%s has no words", reason)
			continue
		}
		text := texts.InEnglish(words)
		if about := reason == jobs.SameSite || reason == jobs.SameVersion; !strings.HasSuffix(text, ".") || said[text] != "" || strings.Contains(text, "a.example") != about {
			t.Errorf("%s: %q", reason, text)
		}
		said[text] = reason
	}
	if text := texts.InEnglish(whyItWaits(jobs.Wait{Why: jobs.EnoughLongOnes})); !strings.HasPrefix(text, fmt.Sprintf("At most %d jobs", jobs.MaxLong)) {
		t.Errorf("%q", text)
	}
}

func TestTheListOfJobs(t *testing.T) {
	p := signedIn(t)
	page := p.get("/jobs")
	if wantText(t, "none", page, "No jobs yet. Every change of this server runs as a job, and is listed here."); strings.Contains(page.body, "alert") {
		t.Errorf("%s", page.text())
	}
	statuses := map[store.JobStatus]string{store.JobSucceeded: "Succeeded", store.JobFailed: "Failed", store.JobInterrupted: "Interrupted"}
	for status, word := range statuses {
		id := p.createJob("A job that is " + string(status))
		p.finish(status, "")
		wantText(t, word, p.get("/jobs"), "A job that is "+string(status)+" "+word+" panel ")
		if !strings.Contains(p.get("/jobs").body, fmt.Sprintf(`<a href="/jobs/%d">A job that is %s</a>`, id, status)) {
			t.Errorf("no way to %d", id)
		}
	}
	for range recentJobs - len(statuses) - 1 {
		p.createJob("Another one")
		p.finish(store.JobSucceeded, "")
	}
	if text := p.get("/jobs").text(); strings.Contains(text, "Only the last") {
		t.Errorf("all are listed: %s", text)
	}
	if _, err := p.Queue.Enqueue(t.Context(), "x", nil, "By itself", 0); err != nil {
		t.Fatal(err)
	}
	page = p.get("/jobs")
	wantText(t, "as many as there can be", page, "By itself Queued panel", "Only the last 50 jobs are listed.")
	const missing = "so no job begins. If this takes more than a minute, look at the service on the server: sudo systemctl status simple-panel-agent"
	if strings.Contains(page.text(), missing) {
		t.Error("nobody knows that")
	}
	p.withoutAgent()
	wantText(t, "without the agent", p.get("/jobs"), missing)
	// It only matters while something waits.
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	if err := p.Store.FinishJob(t.Context(), p.lastID(), store.JobFailed, "", p.time); err != nil {
		t.Fatal(err)
	}
	if !p.Queue.WaitingForAgent() || strings.Contains(p.get("/jobs").text(), missing) {
		t.Errorf("nothing waits: %s", p.get("/jobs").text())
	}
}

// What the page of a job says in each state, with and without JavaScript.
func TestThePageOfAJob(t *testing.T) {
	const cutOff, restore, extension = "The change may be complete, partial or missing. Check the result before you start it again.", "One that was still waiting does not begin any more.", "some sites may not have been restarted, so they do not use it yet: the page PHP names them. Restart their PHP on the page Server ."
	const goesOn, reload = "You can leave this page: the job does not need it.", "Reload this page to see how it goes on."
	for op, payload := range map[string]string{api.OpSiteApply: `{"Domain":"a.example"}`, api.OpSiteRestore: `{"Site":"a.example"}`, api.OpPHPExtensionAdd: `{"Version":"8.4","Extension":"soap"}`, api.OpPHPExtensionRemove: `{"Version":"8.4","Extension":"soap"}`} {
		for _, status := range []store.JobStatus{store.JobQueued, store.JobRunning, store.JobSucceeded, store.JobFailed, store.JobInterrupted} {
			p := signedIn(t)
			id, err := p.Queue.Enqueue(t.Context(), op, json.RawMessage(payload), "The title", 1)
			if err != nil {
				t.Fatal(err)
			}
			if status != store.JobQueued {
				if _, err := p.startOldest(); err != nil {
					t.Fatal(err)
				}
			}
			active := status == store.JobQueued || status == store.JobRunning
			if !active {
				if err := p.Store.FinishJob(t.Context(), id, status, "The message.\nIn two lines.", p.time); err != nil {
					t.Fatal(err)
				}
			}
			page := p.get(fmt.Sprintf("/jobs/%d", id))
			text := page.text()
			for want, there := range map[string]bool{
				goesOn: active, reload: active, "Nothing yet.": active, "Nothing was logged.": !active, "The message. In two lines.": !active,
				cutOff: status == store.JobInterrupted, restore: status == store.JobInterrupted && op == api.OpSiteRestore,
				extension:    op == api.OpPHPExtensionAdd && (status == store.JobInterrupted || status == store.JobFailed),
				"Started 23": status != store.JobQueued, "Ended 23": !active, "Started by admin Added ": true, "The title State " + strings.ToUpper(string(status[:1])) + string(status[1:]): true,
			} {
				if strings.Contains(text, want) != there {
					t.Errorf("%s %s: %q is there: %v, in %s", op, status, want, !there, text)
				}
			}
			if (polled(page) != "") != active || strings.Contains(page.body, "<noscript>") != active {
				t.Errorf("%s %s: %s", op, status, page.body)
			}
		}
	}
}

// The page gets its content again as soon as something is new, and says the end to whoever hears it.
func TestWhatComesAgainOnThePageOfAJob(t *testing.T) {
	p := signedIn(t)
	first, err := p.Queue.Enqueue(t.Context(), api.OpBackupRestore, map[string]string{"Site": "a.example"}, "Restore a.example", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.startOldest(); err != nil {
		t.Fatal(err)
	}
	second, err := p.Queue.Enqueue(t.Context(), api.OpBackupRestore, map[string]string{"Site": "a.example"}, "Restore it again", 1)
	if err != nil {
		t.Fatal(err)
	}
	address := fmt.Sprintf("/jobs/%d", second)
	page := p.get(address)
	if !strings.Contains(page.body, fmt.Sprintf(`This job waits for <a href="/jobs/%d">Restore a.example</a>, which has to end first. Both are about a.example.`, first)) {
		t.Errorf("%s", page.body)
	}
	if err := p.Store.FinishJob(t.Context(), first, store.JobSucceeded, "", p.time); err != nil {
		t.Fatal(err)
	}
	again := p.get(polled(page), "HX-Request", "true")
	if again.StatusCode != 200 || strings.Contains(again.text(), "waits") || !strings.HasPrefix(strings.TrimSpace(again.body), `<div class="card form-card" id="job-progress"`) || strings.Contains(again.body, "hx-swap-oob") {
		t.Errorf("%d %s", again.StatusCode, again.body)
	}
	p.finish(store.JobFailed, "")
	last := p.get(polled(again), "HX-Request", "true")
	if !strings.Contains(last.body, `<div id="job-result" hx-swap-oob="innerHTML">Job ended: Failed.</div>`) || !strings.Contains(p.get(address).body, `<p class="visually-hidden" id="job-result" role="status"></p>`) {
		t.Errorf("%s", last.body)
	}
}

// Where the pages lead, what the script looks for, and the colors.
func TestTheWaysOfThePagesAboutJobs(t *testing.T) {
	p := signedIn(t)
	contains := func(name string, page response, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(page.body, want) {
				t.Errorf("%s: %s is missing in %s", name, want, page.body)
			}
		}
	}
	for status, class := range map[store.JobStatus]string{store.JobSucceeded: "status-green", store.JobFailed: "status-red", store.JobInterrupted: "status-orange"} {
		id, err := p.Queue.Enqueue(t.Context(), api.OpPHPExtensionAdd, json.RawMessage(`{"Version":"8.4","Extension":"soap"}`), "Add soap", 1)
		if err != nil {
			t.Fatal(err)
		}
		address := fmt.Sprintf("/jobs/%d", id)
		if _, err := p.startOldest(); err != nil {
			t.Fatal(err)
		}
		if err := p.Store.AppendJobLog(t.Context(), id, p.time, "a <b>line</b>"); err != nil {
			t.Fatal(err)
		}
		contains("running", p.get(address), fmt.Sprintf(`id="job-progress" hx-get="/jobs/%d/progress?seen=running-1" hx-trigger="every 1s" hx-swap="outerHTML">`, id), "status-blue")
		if err := p.Store.FinishJob(t.Context(), id, status, "", p.time); err != nil {
			t.Fatal(err)
		}
		contains(string(status), p.get(address), class, `<p class="back"><a href="/jobs">All jobs</a></p>`, `Time zone: <span data-zone>UTC</span>`, `<li><time datetime="2026-12-23T10:01:00Z" data-clock>10:01:00</time> <span>a &lt;b&gt;line&lt;/b&gt;</span></li>`)
		contains("the list", p.get("/jobs"), class)
		if status != store.JobSucceeded {
			contains(string(status), p.get(address), `the page <a href="/php">PHP</a> names them`, `on the page <a href="/server#services-title">Server</a>`)
		}
	}
	id := p.createJob("waits")
	p.withoutAgent()
	contains("without the agent", p.get(fmt.Sprintf("/jobs/%d", id)), "<code>sudo systemctl status simple-panel-agent</code>", "status-secondary")
	if err := p.Store.AppendAudit(t.Context(), store.AuditEntry{At: p.time, Actor: "root", Action: "x", Target: "y", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	contains("what root did", p.get("/server/audit"), "<td>on the server</td>")
	contains("the audit log", p.get("/server/audit?q=a+%3Cb"), `<p class="back"><a href="/server">Server</a></p>`, `value="a &lt;b"`)

	l := newLogPanel(t)
	site := l.activeSite("a.example")
	tab := sitePath(site) + "/logs"
	contains("the logs", l.get(tab), `over <a href="/sites/1/ssh">SFTP</a>`, `hx-trigger="refresh-log" hx-swap="innerHTML"`)
	wrong := l.get(tab + "?contains=" + strings.Repeat("x", 201))
	if strings.Contains(wrong.body, `id="log"`) || wrong.errorAt("contains") != "Enter at most 200 characters." {
		t.Errorf("a log that nobody has asked for: %s", wrong.text())
	}
}

// The pages in a language that has only files. The titles of jobs, what they say and the audit log are stored in English.
func TestThePagesAboutJobsInAnotherLanguage(t *testing.T) {
	p := newBackupPanel(t)
	p.pages = loadPages(p.static, anotherLanguage(t))
	p.activeSite("a.example")
	look := func(state, path string, wants ...string) {
		t.Helper()
		page := p.get(path)
		values := []string{"a.example", "admin", "UTC", "Create", "The title", "The message", "A line", "PHP", "MariaDB", "Backups", "Server", "Sites", "Firewall", "Let's Encrypt", "root", "job", "queued as", "succeeded", "failed", "interrupted", "setup", "ok", "login", "account"}
		if found := englishOn(page, values...); len(found) > 0 || page.StatusCode != 200 {
			t.Errorf("%s: %d, in English: %q", state, page.StatusCode, found)
		}
		wantText(t, state, page, wants...)
	}
	look("the list", "/jobs", "Ｓｕｃｃｅｅｄｅｄ")
	for op, payload := range map[string]string{
		api.OpSiteApply: `{"Domain":"a.example"}`, api.OpSiteRestore: `{"Site":"a.example"}`, api.OpPHPExtensionAdd: `{"Version":"8.4","Extension":"soap"}`, api.OpBackupRun: `{"Site":"a.example"}`, api.OpServerReboot: `{"Boot":"x"}`,
	} {
		for _, status := range []store.JobStatus{store.JobSucceeded, store.JobFailed, store.JobInterrupted} {
			id, err := p.Queue.Enqueue(t.Context(), op, json.RawMessage(payload), "The title", 1)
			if err != nil {
				t.Fatal(err)
			}
			address := fmt.Sprintf("/jobs/%d", id)
			look("queued", address, "Ｑｕｅｕｅｄ")
			if _, err := p.startOldest(); err != nil {
				t.Fatal(err)
			}
			waits, err := p.Queue.Enqueue(t.Context(), op, json.RawMessage(payload), "The title", 1)
			if err != nil {
				t.Fatal(err)
			}
			look("waits", fmt.Sprintf("/jobs/%d", waits), "Ｔｈｉｓ ｊｏｂ ｗａｉｔｓ ｆｏｒ")
			look("running", address, "Ｒｕｎｎｉｎｇ")
			if err := p.Store.AppendJobLog(t.Context(), id, p.time, "A line"); err != nil {
				t.Fatal(err)
			}
			if err := p.Store.FinishJob(t.Context(), id, status, "The message", p.time); err != nil {
				t.Fatal(err)
			}
			look(string(status), address)
			p.finish(store.JobSucceeded, "")
		}
	}
	for path, want := range map[string]string{"/server/audit": "Ｅｎｔｒｉｅｓ ｓｔａｙ", "/server/audit?q=nonesuch": "Ｎｏ ｅｎｔｒｙ ｈａｓ ｔｈｉｓ", "/server/audit?before=1": "Ｔｈｅｒｅ ａｒｅ ｎｏ ｏｌｄｅｒ ｅｎｔｒｉｅｓ", "/server/audit?before=1&q=x": "Ｎｏ ｏｌｄｅｒ ｅｎｔｒｙ"} {
		look(path, path, want)
	}
	p.createJob("The title")
	p.withoutAgent()
	look("without the agent", "/jobs", "ｃａｎｎｏｔ ｒｅａｃｈ ｉｔｓ ａｇｅｎｔ")
	look("without the agent", fmt.Sprintf("/jobs/%d", p.lastID()), "ｗａｉｔｉｎｇ ｆｏｒ ｉｔｓ ａｇｅｎｔ")
}

func TestTheTabLogsInAnotherLanguage(t *testing.T) {
	p := newLogPanel(t)
	p.pages = loadPages(p.static, anotherLanguage(t))
	tab := sitePath(p.activeSite("a.example")) + "/logs"
	look := func(state, query string, wants ...string) {
		t.Helper()
		for _, path := range []string{tab + query, tab + "/view" + query} {
			page := p.get(path)
			if strings.HasPrefix(path, tab+"/view") && page.StatusCode == 422 { // an error page, which has tests of its own
				continue
			}
			if !strings.HasPrefix(path, tab+"/view") {
				page = belowHeader(t, page)
			}
			if found := englishOn(page, "a.example", "nginx", "PHP", "SFTP", "a line", "From the agent"); len(found) > 0 {
				t.Errorf("%s: in English: %q", state, found)
			}
			if !strings.HasPrefix(path, tab+"/view") {
				wantText(t, state, page, wants...)
			}
		}
	}
	look("empty", "", "Ｔｈｅ ｌｏｇ ｉｓ ｅｍｐｔｙ.")
	look("no match", "?contains=x", "Ｎｏ ｌｉｎｅ ｃｏｎｔａｉｎｓ ｔｈｉｓ ｔｅｘｔ.")
	look("too long", "?contains="+strings.Repeat("x", 201), "Ｅｎｔｅｒ ａｔ ｍｏｓｔ 200")
	p.onServer(func() { p.tail = api.LogTail{Partial: true, Shortened: true} })
	look("nothing in a part", "")
	look("no match in a part", "?contains=␛")
	p.onServer(func() { p.tail = api.LogTail{} })
	look("unreadable", "")
	p.onServer(func() {
		p.tail = api.LogTail{Parts: []api.LogPart{{Job: 7, Lines: 2, Text: []byte("a line\na line\n")}}}
	})
	look("a job", "?kind=cron", "Ｊｏｂ 7", "2 ｌｉｎｅｓ (2–4)")
	for _, err := range []error{rpc.Conflict("from the agent"), rpc.Failed("x", nil), fmt.Errorf("gone")} {
		p.onServer(func() { p.err = err })
		look(err.Error(), "")
	}
}

// Never says that there is nothing if not everything was looked at.
func TestWhatALogSaysAboutItself(t *testing.T) {
	const partial, unread, shortened = "Not all of the log was searched, because that would take too long.", "It is not known whether all of the log could be read, so this may not be all of it.", "Older lines were left out, because only the end of a long log is shown."
	for mask := range 32 {
		v := logView{Partial: mask&1 > 0, Shortened: mask&2 > 0, Filtered: mask&4 > 0, AllRead: mask&16 == 0}
		if mask&8 > 0 {
			v.Lines = 1234
		}
		var want []string
		if v.Partial {
			want = append(want, partial)
		} else if !v.AllRead {
			want = append(want, unread)
		}
		if v.Shortened {
			want = append(want, shortened)
		}
		switch whole := v.AllRead && !v.Partial && !v.Shortened; {
		case v.Lines > 0:
			want = append(want, "1,234 lines")
		case whole && v.Filtered:
			want = append(want, "No line contains this text.")
		case whole:
			want = append(want, "The log is empty.")
		case v.Filtered:
			want = append(want, "No line of the part that was searched contains this text.")
		default:
			want = append(want, "There is nothing in that part.")
		}
		var got []string
		for _, note := range v.Notes() {
			got = append(got, texts.InEnglish(note))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%+v: %q, want %q", v, got, want)
		}
	}
}

func TestTheAuditLogBeyondItsEnd(t *testing.T) {
	p := newServerPanel(t)
	for query, want := range map[string]string{"?before=1": "There are no older entries.", "?before=1&q=x": "No older entry has this.", "?q=nonesuch": "No entry has this."} {
		page := p.get("/server/audit" + query)
		if wantText(t, query, page, want, "What root does on the server without a command of the panel is not here."); strings.Contains(page.body, "Newest entries") != strings.Contains(query, "before") || strings.Contains(page.text(), "Older entries") {
			t.Errorf("%s: %s", query, page.text())
		}
	}
	if !strings.Contains(p.get("/server/audit?before=1&q=a+b").body, `href="/server/audit?q=a%20b"`) {
		t.Error("the way back forgets what somebody looked for")
	}
}
