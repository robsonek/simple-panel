package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// programsPanel is a sitesPanel whose agent knows about programs.
type programsPanel struct {
	*panel
	state  []api.ProgramStatus // of every site
	silent bool                // about programs
	output []byte              // of each program
	refuse error               // instead of the output
	unread bool                // the agent says that it could not read all of the output
}

func newProgramsPanel(t *testing.T) *programsPanel {
	t.Helper()
	p := &programsPanel{panel: sitesPanel(t)}
	p.server.now = func() time.Time { return p.time }
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpProgramsStatus:
			if p.silent {
				return nil, errors.New("no")
			}
			return api.ProgramsStatus{Programs: slices.Clone(p.state)}, nil
		case api.OpProgramOutput:
			var ref api.ProgramRef
			if err := json.Unmarshal(req, &ref); err != nil || p.silent {
				return nil, errors.New("no")
			}
			if p.refuse != nil {
				return nil, p.refuse
			}
			i := slices.IndexFunc(p.state, func(one api.ProgramStatus) bool { return one.Name == ref.Name })
			if i < 0 {
				return nil, rpc.Conflict("the program is not on the server")
			}
			return api.ProgramOutput{ProgramStatus: p.state[i], Output: p.output, AllRead: !p.unread}, nil
		}
		return nil, nil
	})
	return p
}

// tell changes what the agent says, which another goroutine does.
func (p *programsPanel) tell(what func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	what()
}

func (p *programsPanel) onServer(programs ...api.ProgramStatus) {
	p.tell(func() { p.state = programs })
}

func programName(text string) ident.ProgramName {
	name, err := ident.ParseProgramName(text)
	if err != nil {
		panic(err)
	}
	return name
}

// aProgram is one of the server that has run for some days.
func (p *programsPanel) aProgram(name, command string) api.ProgramStatus {
	return api.ProgramStatus{Program: api.Program{Name: programName(name), Command: command, StopMinutes: 10, Enabled: true},
		State: api.ProgramRuns, Since: p.time.Add(-72 * time.Hour), MemoryBytes: 50 * megabyte}
}

func (p *programsPanel) open(fields ...string) (store.Site, string) {
	p.t.Helper()
	site := p.activeSite("a.example", append([]string{"kind", "php"}, fields...)...)
	return site, sitePath(site) + "/programs"
}

func pageOf(site store.Site, name string) string { return sitePath(site) + "/program/" + name }

func (p *programsPanel) programs(site store.Site) store.ProgramList {
	p.t.Helper()
	list, err := p.Store.Programs(p.t.Context(), site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

func (p *programsPanel) lastRequest() (job store.Job, req api.ProgramsApply) {
	p.t.Helper()
	jobs, err := p.Store.RecentJobs(p.t.Context(), 1)
	if err != nil || len(jobs) != 1 {
		p.t.Fatal(jobs, err)
	}
	if err := json.Unmarshal(jobs[0].Payload, &req); err != nil || jobs[0].Op != api.OpProgramsApply {
		p.t.Fatalf("%+v, %v", jobs[0], err)
	}
	return jobs[0], req
}

// done ends the last change, and has the server do what it says, as the agent would.
func (p *programsPanel) done() {
	p.t.Helper()
	_, req := p.lastRequest()
	p.finish(store.JobSucceeded, "")
	p.tell(func() {
		p.state = slices.DeleteFunc(p.state, func(one api.ProgramStatus) bool { return slices.Contains(req.Remove, one.Name) })
		for _, program := range req.Programs {
			i := slices.IndexFunc(p.state, func(one api.ProgramStatus) bool { return one.Name == program.Name })
			switch {
			case i < 0:
				one := p.aProgram(program.Name.String(), program.Command)
				one.Program = program
				p.state = append(p.state, one)
			default:
				p.state[i].Program = program
			}
		}
	})
}

// add adds a program, which the server has then.
func (p *programsPanel) add(site store.Site, name, command string) {
	p.t.Helper()
	path := sitePath(site) + "/programs"
	if res := p.confirmed(p.get(path), path, "name", name, "command", command); res.StatusCode != 303 {
		p.t.Fatalf("add: %d %s", res.StatusCode, res.text())
	}
	p.done()
}

func names(names ...string) (list []ident.ProgramName) {
	for _, name := range names {
		list = append(list, programName(name))
	}
	return list
}

func TestOnlySitesWithPHPHaveTheProgramsTab(t *testing.T) {
	for _, fields := range [][]string{{"kind", "php"}, {"kind", "laravel"}, {"kind", "wordpress"}, {"kind", "static"}, {"kind", "proxy", "proxy", "http://127.0.0.1:3000"}} {
		p := newProgramsPanel(t)
		site := p.activeSite("a.example", fields...)
		path, has := sitePath(site)+"/programs", site.Spec.PHP != nil
		body := p.get(sitePath(site)).body
		if tab := strings.Contains(body, `href="`+path+`"`); tab != has {
			t.Errorf("%v: tab %t", fields, tab)
		}
		if has && strings.Index(body, `href="`+sitePath(site)+`/cron"`) > strings.Index(body, `href="`+path+`"`) {
			t.Errorf("%v: the tab is not after Cron", fields)
		}
		page := p.get(path)
		if (page.StatusCode == 200) != has {
			t.Fatalf("%v: %d", fields, page.StatusCode)
		}
		if !has {
			jobs := p.jobs()
			for _, action := range []string{path, path + "/apply", pageOf(site, "queue"), pageOf(site, "queue") + "/restart", pageOf(site, "queue") + "/delete"} {
				if res := p.post(action, "programs_version", "0-", "name", "queue", "command", "x", "minutes", "10"); res.StatusCode != 404 || p.jobs() != jobs {
					t.Errorf("%v: %s: %d", fields, action, res.StatusCode)
				}
			}
			continue
		}
		wantText(t, "empty", page, "This site has no programs. A program runs all the time", "Add a program", "One line, run by bash as "+site.Spec.User.String()+" in /var/www/a.example . php is PHP 8.4.", "No passwords: all administrators see it")
		if form := page.form(path); form.Get("name") != "" || form.Get("minutes") != "10" || form.Get("enabled") != "on" || form.Get("newcode") != "on" {
			t.Errorf("%v: the form has %v", fields, form)
		}
	}
}

// The way of a program from the form to its deletion.
func TestAddChangeRestartAndDeleteAProgram(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	question := p.change(p.get(path), path, "name", " queue ", "command", "php worker.php <all> ", "minutes", "25")
	wantText(t, "the question", question, "This adds the program queue to a.example. It runs all the time as the user "+site.Spec.User.String()+", who can change all files",
		"Command: php worker.php <all>", "Time to finish its work: 25 minutes.")
	if len(p.programs(site).Programs) != 0 {
		t.Fatal("stored without a code")
	}
	res := p.confirm(question)
	job, req := p.lastRequest()
	queue := api.Program{Name: programName("queue"), Command: "php worker.php <all>", StopMinutes: 25, Enabled: true}
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Title != "Add the program queue to a.example" || req.Site != site.Spec.Domain || req.User != site.Spec.User ||
		!slices.Equal(req.Programs, []api.Program{queue}) || req.Remove == nil || len(req.Remove) != 0 || !slices.Equal(req.New, names("queue")) {
		t.Fatalf("%d, %+v, %+v", res.StatusCode, job, req)
	}
	p.wantAudit(fmt.Sprintf("admin | programs.apply | a.example program queue added: php worker.php <all> | %s | queued as job %d", clientIP, job.ID))

	// While it waits, the difference to the server is only a matter of time, and nobody can change more.
	own := pageOf(site, "queue")
	for _, address := range []string{path, own} {
		page := p.get(address)
		wantText(t, "while it waits", page, "The last change of the programs is being applied.", "queue", "php worker.php <all>")
		if !strings.Contains(page.body, fmt.Sprintf(`hx-get="%s/wait?job=%d"`, path, job.ID)) || strings.Contains(page.body, "status-red") || strings.Contains(page.body, path+"/apply") {
			t.Errorf("while it waits: %s", page.body)
		}
		for n := range page.nodes() {
			if n.Data == "button" && attr(n, "type") != "button" && !isDisabled(n) && !strings.Contains(attr(n.Parent, "action"), "logout") {
				t.Errorf("%s: a button that nobody can use: %s", address, n.FirstChild.Data)
			}
		}
	}
	if res := p.post(own, "programs_version", p.programsVersion(site), "command", "other", "minutes", "1"); res.StatusCode != 409 || p.programs(site).Programs[0] != queue {
		t.Errorf("changed while a job waits: %d", res.StatusCode)
	}
	p.done()
	if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+path+`"`) || !strings.Contains(done.text(), "Go to the tab Programs of a.example") {
		t.Errorf("the job does not lead to the tab: %s", done.text())
	}

	p.add(site, "bot", "php bot.php")
	page := p.get(path)
	wantText(t, "the list", page, "queue", "php worker.php <all>", "bot", "Running , since 20 Dec 2026, ", "50.0 MB of memory", "Add a program")
	if !strings.Contains(page.body, `href="`+own+`"`) || strings.Contains(page.body, "<all>") {
		t.Errorf("the list: %s", page.body)
	}
	p.output = []byte("one job done\n")
	page = p.get(own)
	wantText(t, "its page", page, "Program queue", "one job done", "/var/log/simple-panel/sites/a.example/program-queue.log", "All programs of this site")
	form := page.form(own)
	if form.Get("command") != queue.Command || form.Get("minutes") != "25" || form.Get("enabled") != "on" || form.Has("name") {
		t.Errorf("the form has %v", form)
	}

	// Another command.
	question = p.change(page, own, "command", "php other.php")
	wantText(t, "the question of a change", question, "This changes the program queue of a.example. It runs all the time as the user", "From then on: Command: php other.php", "Until now: Command: php worker.php <all>", "may first finish what it is doing")
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("change: %d %s", res.StatusCode, res.text())
	}
	queue.Command = "php other.php"
	job, req = p.lastRequest()
	if job.Title != "Change the program queue of a.example" || !slices.Equal(req.Programs, []api.Program{queue}) || len(req.New)+len(req.Remove) != 0 {
		t.Errorf("%+v, %+v", job, req)
	}
	p.wantAudit(fmt.Sprintf("admin | programs.apply | a.example program queue changed: php other.php | %s | queued as job %d", clientIP, job.ID))
	p.done()

	// A restart, which is no change.
	version := p.programs(site).Version()
	question = p.change(p.get(own), own+"/restart")
	wantText(t, "the question of a restart", question, "This restarts the program queue of a.example. It may first finish what it is doing, for which it has 25 minutes. What is not done by then is cut off.")
	res = p.agree(question)
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	job = jobs[0]
	var ref api.ProgramRef
	if err := json.Unmarshal(job.Payload, &ref); err != nil || !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpProgramRestart || ref.Site != site.Spec.Domain || ref.Name != queue.Name || p.programs(site).Version() != version {
		t.Fatalf("restart: %d %+v %v", res.StatusCode, job, err)
	}
	p.finish(store.JobSucceeded, "")
	if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+own+`"`) || !strings.Contains(done.text(), "Go to the program queue") {
		t.Errorf("the restart does not lead back: %s", done.text())
	}

	// The end.
	question = p.change(p.get(own), own+"/delete")
	wantText(t, "the question of a deletion", question, "This deletes the program queue of a.example. Its log goes as well. It has 30 seconds to finish what it is doing.", "Command: php other.php")
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("delete: %d %s", res.StatusCode, res.text())
	}
	job, req = p.lastRequest()
	if job.Title != "Delete the program queue of a.example" || !slices.Equal(req.Remove, names("queue")) || len(req.Programs) != 0 {
		t.Errorf("%+v, %+v", job, req)
	}
	wantText(t, "while it goes", p.get(own), "It is being deleted.")
	if page := p.get(path); strings.Contains(page.text(), "Only on the server") {
		t.Errorf("while it goes: %s", page.text())
	}
	p.done()
	if res := p.get(own); res.StatusCode != 404 || !strings.Contains(res.text(), "This site has no such program.") {
		t.Errorf("its page is still there: %d", res.StatusCode)
	}
}

// agree answers a question that needs no code.
func (p *programsPanel) agree(question response) response {
	p.t.Helper()
	if !question.isQuestion() || question.inputs().Has(codeField) {
		p.t.Fatalf("no question without a code: %d %s", question.StatusCode, question.text())
	}
	for form := range question.forms("") {
		if action := attr(form, "action"); action != "/logout" {
			return p.submit(action, question.form(action))
		}
	}
	p.t.Fatal("the question has no form")
	return response{}
}

// programsVersion is what a page of now has.
func (p *programsPanel) programsVersion(site store.Site) string {
	p.t.Helper()
	all := sitePrograms{site: site}
	if err := p.readPrograms(p.t.Context(), &all); err != nil {
		p.t.Fatal(err)
	}
	return all.version()
}

// A code is for what runs then and did not run before.
func TestWhichChangesOfAProgramNeedACode(t *testing.T) {
	for name, tt := range map[string]struct {
		off    bool // before
		fields []string
		code   bool
	}{
		"nothing":                  {false, nil, false},
		"another time":             {false, []string{"minutes", "1"}, false},
		"switched off":             {false, []string{"enabled", "-"}, false},
		"another command":          {false, []string{"command", "b"}, true},
		"off with another command": {false, []string{"command", "b", "enabled", "-"}, true},
		"switched on":              {true, []string{"enabled", "on"}, true},
		"another time while off":   {true, []string{"minutes", "9"}, false},
		"apart from now on":        {false, []string{"newcode", "-"}, false},
	} {
		p := newProgramsPanel(t)
		site, _ := p.open()
		p.add(site, "queue", "a")
		own := pageOf(site, "queue")
		if tt.off {
			if res := p.change(p.get(own), own, "enabled", "-"); res.StatusCode != 303 {
				t.Fatal(res.StatusCode)
			}
			p.done()
		}
		jobs := p.jobs()
		res := p.change(p.get(own), own, tt.fields...)
		if res.isQuestion() != tt.code || (p.jobs() == jobs) != tt.code {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
		if name == "switched on" {
			wantText(t, name, res, "This switches the program queue of a.example on.")
		}
	}
}

// A program that has nothing to do with the project is that wherever it is named, and all others are as before.
func TestAProgramThatIsApart(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "a")
	own := pageOf(site, "chat")
	question := p.change(p.get(path), path, "name", "chat", "command", "b", "newcode", "-")
	wantText(t, "a new one", question, "Time to finish its work: 10 minutes. It is not restarted for new code.")
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	chat := api.Program{Name: programName("chat"), Command: "b", StopMinutes: 10, Enabled: true, Apart: true}
	job, req := p.lastRequest()
	if !slices.Equal(req.Programs, []api.Program{chat}) || p.programs(site).Programs[0] != chat {
		t.Errorf("%+v, %+v", req, p.programs(site))
	}
	p.wantAudit(fmt.Sprintf("admin | programs.apply | a.example program chat added, not restarted for new code: b | %s | queued as job %d", clientIP, job.ID))
	p.done()
	page := p.get(own)
	if form := page.form(own); form.Has("newcode") || !strings.Contains(page.text(), "It is not restarted for new code.") {
		t.Errorf("the form has %v", form)
	}
	if other := p.get(pageOf(site, "queue")); other.form(pageOf(site, "queue")).Get("newcode") != "on" || strings.Contains(other.text(), "It is not restarted") {
		t.Errorf("the other one: %s", other.text())
	}
	// Whoever changes something else keeps that.
	if res := p.change(page, own, "minutes", "3"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	chat.StopMinutes = 3
	if _, req := p.lastRequest(); !slices.Equal(req.Programs, []api.Program{chat}) {
		t.Errorf("%+v", req)
	}
	p.done()

	// The server has it otherwise.
	p.tell(func() { p.state[1].Apart = false })
	page = p.get(own)
	wantText(t, "a difference", page, "Other settings", "The panel has other settings for this program than the server: It is not restarted for new code.")
	if page.form(own).Get("newcode") != "on" {
		t.Error("the form is not as the server has it")
	}
	question = p.change(p.get(path), path+"/apply")
	wantText(t, "what it does to apply all", question, "The program chat is changed. It is not restarted for new code. Until now: It is restarted for new code.")
	if res := p.agree(question); res.StatusCode != 303 {
		t.Errorf("nothing starts, and it needs a code: %d", res.StatusCode)
	}
	if res := p.get(path + "?fill=queue"); res.StatusCode != 200 {
		t.Error(res.StatusCode)
	}
}

// A page that somebody has open while the panel is updated to 0.4 has a form that does not ask whether the program
// is restarted for new code. That it says nothing is no answer, and the page comes back with the tick.
func TestAFormFromBeforeProgramsCouldBeApart(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	refused := func(action string, res response) {
		t.Helper()
		if form := res.form(action); res.StatusCode != 409 || !strings.Contains(res.text(), "What you typed is still in the form.") || form.Get("command") != "a" || form.Get("newcode") != "on" {
			t.Errorf("%s: %d, the form has %v", action, res.StatusCode, form)
		}
	}
	jobs := p.jobs()
	// A site without programs has the same version before and after the update.
	refused(path, p.post(path, "programs_version", p.programsVersion(site), "name", "queue", "command", "a", "minutes", "10", "enabled", "on"))
	if p.jobs() != jobs {
		t.Error("it was added")
	}
	p.add(site, "queue", "a")
	jobs = p.jobs()
	own := pageOf(site, "queue")
	refused(own, p.post(own, "programs_version", p.programsVersion(site), "command", "a", "minutes", "11", "enabled", "on"))
	if p.jobs() != jobs {
		t.Error("it was changed")
	}
	// The other forms ask for nothing like that.
	if res := p.agree(p.post(own+"/restart", "programs_version", p.programsVersion(site))); res.StatusCode != 303 {
		t.Errorf("a restart: %d", res.StatusCode)
	}
}

// What is decided about a program that the site has paused says what comes of the pause.
func TestQuestionsAboutAPausedProgram(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "a")
	p.add(site, "chat", "b")
	own := pageOf(site, "queue")
	const pausing = "It is being paused with the command \"simple-panel program stop\". The present one may first finish what it is doing, but no longer without a limit: what is not done within its time is cut off. The new one starts only once the site ends the pause, or once somebody restarts it here."
	const waits = "It is paused with the command \"simple-panel program stop\". So it starts only once the site ends that, or once somebody restarts it here."
	for state, finishes := range map[string]bool{api.ProgramPaused: false, api.ProgramPausing: true} {
		p.tell(func() { p.state[0].State = state })
		question := p.change(p.get(own), own, "command", "other")
		wantText(t, state, question, "From then on: Command: other", map[bool]string{false: waits, true: pausing}[finishes])
		if strings.Contains(question.text(), "may first finish what it is doing") != finishes {
			t.Errorf("%s: %s", state, question.text())
		}
		// This starts nothing.
		if res := p.change(p.get(own), own, "minutes", map[bool]string{true: "7", false: "8"}[finishes]); res.StatusCode != 303 {
			t.Errorf("%s: another time: %d", state, res.StatusCode)
		}
		p.done()
		question = p.change(p.get(own), own+"/delete")
		if wantText(t, state, question, "This deletes the program queue of a.example."); strings.Contains(question.text(), "30 seconds to finish") != finishes {
			t.Errorf("%s: %s", state, question.text())
		}
	}
	p.tell(func() { p.state[0].State, p.state[0].Command = api.ProgramPaused, "older" })
	wantText(t, "all of them", p.change(p.get(path), path+"/apply"), "The program queue is changed. It starts once its pause has ended, or somebody restarts it. Command: a")
	p.tell(func() { p.state[0].Command = "a" })
	if page := p.get(path); strings.Contains(page.body, path+"/apply") {
		t.Errorf("a pause is no difference: %s", page.text())
	}

	// Somebody pauses it between the page and the click.
	p.tell(func() { p.state[0].State = api.ProgramRuns })
	page := p.get(own)
	p.tell(func() { p.state[0].State = api.ProgramPaused })
	if res := p.change(page, own+"/restart"); !res.isQuestion() {
		t.Errorf("a restart ends a pause without a word: %d", res.StatusCode)
	}

	p.tell(func() { p.state[1].State = api.ProgramPaused })
	home := p.get("/")
	wantText(t, "the dashboard", home, "a.example: 2 programs are paused", "These are queue and chat. They do nothing until the site starts each of them again with \"simple-panel program start\", or somebody restarts them on their pages.")
	if kind := noticesOf(home)["a.example: 2 programs are paused"]; kind != "alert-warning" {
		t.Errorf("a pause is a warning, and not %q", kind)
	}
	p.disable(site)
	p.tell(func() { p.state[0].State, p.state[1].State = api.ProgramOff, api.ProgramOff })
	if home := p.get("/"); strings.Contains(home.text(), "paused") {
		t.Errorf("a disabled site: %s", home.text())
	}
}

func TestProgramFormErrors(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php worker.php")
	own, jobs := pageOf(site, "queue"), p.jobs()
	const badName, badMinutes = "Use up to 31 lower-case letters, digits or -. Begin with a letter, and do not end with -.", "Enter a whole number from 1 to 180."
	for _, tt := range []struct{ action, name, command, minutes, field, want string }{
		{path, "", "x", "10", "name", "Enter a name."},
		{path, "Queue", "x", "10", "name", badName},
		{path, "queue-", "x", "10", "name", badName},
		{path, "../x", "x", "10", "name", badName},
		{path, strings.Repeat("a", 32), "x", "10", "name", badName},
		{path, "queue", "x", "10", "name", "This site has a program with this name already."},
		{path, "bot", "", "10", "command", "Enter a command."},
		{path, "bot", "a\tb", "10", "command", "Use one line of at most 4096 bytes, without tabs or other control characters. Put longer ones into a script of the site."},
		{path, "bot", "x", "", "minutes", badMinutes},
		{path, "bot", "x", "0", "minutes", badMinutes},
		{path, "bot", "x", "181", "minutes", badMinutes},
		{path, "bot", "x", "1.5", "minutes", badMinutes},
		{own, "", "", "10", "command", "Enter a command."},
		{own, "", "x", "-1", "minutes", badMinutes},
	} {
		fields := []string{"command", tt.command, "minutes", tt.minutes}
		if tt.action == path {
			fields = append(fields, "name", tt.name)
		}
		res := p.change(p.get(tt.action), tt.action, fields...)
		if res.StatusCode != 422 || res.errorAt(tt.field) != tt.want {
			t.Errorf("%+v: %d %q", tt, res.StatusCode, res.errorAt(tt.field))
			continue
		}
		if form := res.form(tt.action); form.Get("command") != tt.command || form.Get("minutes") != tt.minutes {
			t.Errorf("%+v: the form has %v", tt, form)
		}
	}
	for _, name := range []string{"nothing", "QUEUE", "queue-"} {
		for _, res := range []response{p.get(pageOf(site, name)), p.post(pageOf(site, name)+"/delete", "programs_version", p.programsVersion(site))} {
			if res.StatusCode != 404 {
				t.Errorf("a program %q: %d", name, res.StatusCode)
			}
		}
	}
	if p.jobs() != jobs {
		t.Error("a refused form has changed something")
	}
}

// The addresses of the pages must leave every name to the programs.
func TestAProgramCanHaveAnyName(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	for _, name := range []string{"apply", "wait", "states", "log", "delete", "restart", "new"} {
		p.add(site, name, "php "+name)
	}
	for _, name := range []string{"apply", "wait", "states", "log", "delete", "restart", "new"} {
		own := pageOf(site, name)
		wantText(t, name, p.get(own), "Program "+name, "php "+name)
		if res := p.change(p.get(own), own, "minutes", "3"); res.StatusCode != 303 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
			continue
		}
		p.done()
	}
}

func TestAnOldFormOfAProgramChangesNothing(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "a")
	own := pageOf(site, "queue")
	oldList, old := p.get(path), p.get(own)
	if res := p.change(old, own, "minutes", "7"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.done()
	jobs := p.jobs()
	res := p.change(old, own, "command", "b", "minutes", "99")
	wantText(t, "a change", res, "The programs of this site were changed meanwhile, so nothing was done. What you typed is still in the form.")
	if form := res.form(own); res.StatusCode != 409 || form.Get("command") != "b" || form.Get("minutes") != "99" {
		t.Errorf("%d: the form has %v", res.StatusCode, res.form(own))
	}
	res = p.change(oldList, path, "name", "bot", "command", "c")
	wantText(t, "a new one", res, "What you typed is still in the form.")
	if form := res.form(path); res.StatusCode != 409 || form.Get("name") != "bot" || form.Get("command") != "c" {
		t.Errorf("%d: the form has %v", res.StatusCode, form)
	}
	for _, action := range []string{own + "/restart", own + "/delete"} {
		res := p.change(old, action)
		if res.StatusCode != 409 || strings.Contains(res.text(), "What you typed") {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("something was changed")
	}
}

// Whoever confirms something has read how the server is. If that is another by then, he has to read it
// again.
func TestTheServerChangesBetweenTheQuestionAndTheCode(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "a")
	own := pageOf(site, "queue")
	questions := map[string]response{
		"a change":   p.change(p.get(own), own, "command", "b"),
		"a deletion": p.change(p.get(own), own+"/delete"),
		"a new one":  p.change(p.get(path), path, "name", "bot", "command", "c"),
	}
	other := p.aProgram("queue", "of the server")
	p.onServer(other)
	jobs := p.jobs()
	for name, question := range questions {
		if res := p.confirm(question); res.StatusCode != 409 || p.jobs() != jobs {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	// How it does is no change.
	question := p.change(p.get(own), own+"/delete")
	other.State, other.Since, other.MemoryBytes, other.Crashes = api.ProgramWaits, p.time, 0, 3
	p.onServer(other)
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Errorf("another state: %d %s", res.StatusCode, res.text())
	}
}

// Without an answer, nobody knows what a change would change.
func TestProgramsWithoutAnAnswer(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "a")
	own := pageOf(site, "queue")
	list, page, version := p.get(path), p.get(own), p.programsVersion(site)
	p.tell(func() { p.silent = true })
	for _, address := range []string{path, own} {
		res := p.get(address)
		wantText(t, address, res, "So it is not known how the programs of this site are, and they cannot be changed.", "queue", "Not known")
		for _, text := range []string{"Running", "ot on the server", "since"} {
			if strings.Contains(res.text(), text) {
				t.Errorf("%s says %q", address, text)
			}
		}
		if len(res.form(address)) > 0 { // disabled fields are not sent
			t.Errorf("%s: a form can be used", address)
		}
	}
	jobs := p.jobs()
	for _, res := range []response{
		p.change(list, path, "name", "bot", "command", "b"), p.change(page, own, "command", "b"), p.change(page, own, "enabled", "-"),
		p.change(page, own+"/restart"), p.change(page, own+"/delete"), p.post(path+"/apply", "programs_version", version),
		p.post(path+"/apply", "programs_version", p.programsVersion(site)),
	} {
		if res.StatusCode != 409 || p.jobs() != jobs {
			t.Errorf("%d %s", res.StatusCode, res.text())
		}
	}
	if form := p.change(page, own, "command", "typed"); !strings.Contains(form.body, `value="typed"`) {
		t.Error("what somebody has typed is lost")
	}
	if res := p.get(pageOf(site, "bot")); res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a program that nobody knows: %d", res.StatusCode)
	}
	wantText(t, "the overview", p.get(sitePath(site)+"/server"), "It is not known right now how the programs of this site are.")
	wantText(t, "the dashboard", p.get("/"), "the programs of a.example")
}

// The panel shows what is in force. A change of one program leaves the others as the server has them, and
// to settle a difference is a decision of its own.
func TestProgramsThatAreOtherwiseOnTheServer(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	for _, name := range []string{"bot", "lost", "queue"} {
		p.add(site, name, "php "+name)
	}
	overview := func() response { return p.get(sitePath(site) + "/server") }
	for _, page := range []response{p.get(path), p.get(pageOf(site, "bot")), overview(), p.get("/")} {
		for _, text := range []string{"other settings", "ot on the server", "Apply all programs again"} {
			if strings.Contains(page.text(), text) {
				t.Fatalf("a difference where there is none: %s", page.text())
			}
		}
	}
	bot := p.aProgram("bot", "php \u202ebefore")
	bot.StopMinutes, bot.Enabled, bot.State = 60, false, api.ProgramOff
	p.onServer(bot, p.aProgram("queue", "php queue"))
	const differs = "The panel has other settings for this program than the server: Command: php bot Time to finish its work: 10 minutes. It is switched on."
	wantText(t, "the tab", p.get(path), "The programs on the server are not as the panel lists them.", "Apply all programs again",
		"bot Other settings , Off , since 20 Dec 2026, 10:0", differs+" php ⟨U+202E⟩before", "lost Not on the server php lost")
	wantText(t, "what it does to apply all", p.change(p.get(path), path+"/apply"), "This applies all programs of a.example again, which run as the user "+site.Spec.User.String()+". The program bot is changed and started. Command: php bot Time to finish its work: 10 minutes. It is switched on. Until now: Command: php ⟨U+202E⟩before Time to finish its work: 60 minutes. It is switched off. The program lost is set up and started. Command: php lost")
	wantText(t, "its page", p.get(pageOf(site, "bot")), differs, "The settings below are those of the server, and saving keeps them. Apply all programs again brings back those of the panel.")
	wantText(t, "the missing one", p.get(pageOf(site, "lost")), "Not on the server", "There is none, because the server does not have this program.")
	wantText(t, "the overview", overview(), "Changed", "The program bot has other settings on the server than in the panel. The tab Programs shows both, and can apply those of the panel again.", "The program lost is not on the server. The panel lists it")
	home := p.get("/")
	wantText(t, "the dashboard", home, "a.example: The program bot has other settings on the server than in the panel", "a.example: The program lost is not on the server")
	if !strings.Contains(home.body, `href="`+path+`"`) {
		t.Error("the dashboard does not lead to the tab")
	}

	// Somebody changes another one.
	own := pageOf(site, "queue")
	if res := p.change(p.get(own), own, "minutes", "5"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if _, req := p.lastRequest(); len(req.Programs) != 1 || req.Programs[0].Name != programName("queue") || len(req.Remove) != 0 {
		t.Errorf("request %+v", req)
	}
	for _, page := range []response{overview(), p.get("/")} {
		if strings.Contains(page.text(), "other settings") {
			t.Errorf("a difference while a job waits: %s", page.text())
		}
	}
	// On the tab, the job is only a reason for the program that it is about.
	page := p.get(path)
	if wantText(t, "while a job waits", page, "bot Other settings , Off", differs, "lost Not on the server", "queue Being changed , Running"); strings.Contains(page.body, "status-green") || strings.Contains(page.body, path+"/apply") {
		t.Errorf("calm, or to be applied while a job waits: %s", page.text())
	}
	p.done()
	wantText(t, "the tab after that", p.get(path), differs, "lost Not on the server")

	// The question of a change says what runs now.
	own = pageOf(site, "bot")
	question := p.change(p.get(own), own, "command", "php new")
	wantText(t, "the question", question, "From then on: Command: php new", "Until now: Command: php ⟨U+202E⟩before Time to finish its work: 60 minutes. It is switched off")

	question = p.change(p.get(path), path+"/apply")
	wantText(t, "the question for all", question, "This applies all programs of a.example again, which run as the user "+site.Spec.User.String(), "The program lost is set up and started. Command: php lost")
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	if job, req := p.lastRequest(); job.Title != "Apply the programs of a.example" || len(req.New) != 0 || len(req.Programs) != 3 {
		t.Errorf("%+v, %+v", job, req)
	}
	p.done()
	if page := p.get(path); strings.Contains(page.text(), "other settings") || strings.Contains(page.text(), "ot on the server") {
		t.Errorf("still a difference: %s", page.text())
	}

	// A site that is not there at all lacks them as well, which nobody has to read.
	p.onServer()
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
		}
		return inner(op, req, progress)
	})
	if home := p.get("/"); strings.Contains(home.text(), "The program") || strings.Contains(home.text(), "are not on the server") || !strings.Contains(home.text(), "a.example is not on this server any more") {
		t.Errorf("a missing site: %s", home.text())
	}
}

func TestProgramsThatOnlyTheServerHas(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.onServer(p.aProgram("queue", "php found.php"))
	page := p.get(path)
	wantText(t, "the tab", page, "The panel knows no programs of this site.", "Only on the server queue Running", "The panel does not list it", "php found.php")
	if strings.Contains(page.text(), "Apply all programs again") {
		t.Error("it can be applied")
	}
	// Nobody takes its place without seeing it.
	res := p.change(page, path, "name", "queue", "command", "php other")
	if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("name"), "The server has a program with this name already") || len(p.programs(site).Programs) != 0 {
		t.Errorf("%d %q", res.StatusCode, res.errorAt("name"))
	}
	own := pageOf(site, "queue")
	page = p.get(own)
	wantText(t, "its page", page, "Program queue, only on the server", "Take over")
	if form := page.form(own); form.Get("command") != "php found.php" || form.Get("minutes") != "10" || form.Get("enabled") != "on" {
		t.Errorf("the form has %v", form)
	}
	question := p.change(page, own, "command", "php other.php")
	wantText(t, "taken over and changed", question, "This takes over the program queue of a.example, which only the server has, and changes it.", "Until now: Command: php found.php")

	// As it is, it runs already, so nobody gets anything by it.
	if res := p.change(page, own); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	job, req := p.lastRequest()
	if job.Title != "Take over the program queue of a.example" || len(req.New) != 0 || len(req.Programs) != 1 || req.Programs[0] != p.state[0].Program {
		t.Errorf("%+v, %+v", job, req)
	}
	p.wantAudit(fmt.Sprintf("admin | programs.apply | a.example program queue taken over: php found.php | %s | queued as job %d", clientIP, job.ID))
	p.done()
	if page := p.get(path); strings.Contains(page.text(), "nly on the server") {
		t.Errorf("after that: %s", page.text())
	}

	p.onServer(p.state[0], p.aProgram("bot", "php bot"))
	wantText(t, "the overview", p.get(sitePath(site)+"/server"), "The program bot is only on the server. The panel does not know it.")
	own = pageOf(site, "bot")
	question = p.change(p.get(own), own+"/delete")
	wantText(t, "the question", question, "This deletes the program bot of a.example that only the server has. The panel cannot bring it back.")
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	if _, req := p.lastRequest(); !slices.Equal(req.Remove, names("bot")) || len(req.Programs) != 0 {
		t.Errorf("request %+v", req)
	}
}

// Until a deletion has worked, the program may run, so the panel goes on saying so, whatever else succeeds
// or fails meanwhile.
func TestADeletionOfAProgramThatHasFailed(t *testing.T) {
	for _, status := range []store.JobStatus{store.JobFailed, store.JobInterrupted} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		own := pageOf(site, "queue")
		p.confirmed(p.get(own), own+"/delete")
		p.finish(status, "the disk is full")
		says := func(when string) {
			t.Helper()
			wantText(t, when+": the tab", p.get(path), "The server may still have other programs than the panel lists.", "Only on the server", "It was to be deleted, but that has not worked.")
			wantText(t, when+": the overview", p.get(sitePath(site)+"/server"), "The program queue was to be deleted, but is still there. It may go on running. The tab Programs can delete it again.")
			wantText(t, when+": the dashboard", p.get("/"), "a.example: The program queue was to be deleted, but is still there")
			page := p.get(own)
			wantText(t, when+": its page", page, "It was to be deleted, but that has not worked, so it may go on running. Delete it again.")
			if strings.Contains(page.body, `action="`+own+`"`) {
				t.Errorf("%s: it can be taken over", when)
			}
		}
		says("after the deletion")
		wantText(t, "the tab", p.get(path), "Delete the program queue of a.example: this job", "the disk is full")
		wantText(t, "to apply all", p.change(p.get(path), path+"/apply"), "The program queue is deleted with its log. What it does not finish within 30 seconds is cut off.")
		res := p.change(p.get(path), path, "name", "queue", "command", "php new")
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("name"), "The program with this name was to be deleted") {
			t.Errorf("the name is free: %d %q", res.StatusCode, res.errorAt("name"))
		}
		if res := p.post(own, "programs_version", p.programsVersion(site), "command", "php other", "minutes", "1", "enabled", "on"); res.StatusCode != 409 {
			t.Errorf("taken over nevertheless: %d %s", res.StatusCode, res.text())
		}
		// Nobody has to repair what is to go, and nobody is sent to a page that is not there.
		p.tell(func() { p.state[0].State = api.ProgramBroken })
		if page := p.get(path); strings.Contains(page.text(), "The program queue is broken") {
			t.Errorf("on top of the tab: %s", page.text())
		}
		for _, page := range []response{p.get(sitePath(site) + "/server"), p.get("/")} {
			if strings.Contains(page.text(), "is broken") {
				t.Errorf("it is to be repaired: %s", page.text())
			}
		}
		there := p.state
		p.onServer()
		res = p.change(p.get(path), path, "name", "queue", "command", "php new")
		if res.StatusCode != 422 || !strings.Contains(res.errorAt("name"), "Apply all programs again first") {
			t.Errorf("half deleted: %d %q", res.StatusCode, res.errorAt("name"))
		}
		p.onServer(there...)
		if res := p.confirmed(p.get(path), path, "name", "bot", "command", "php bot"); res.StatusCode != 303 {
			t.Fatalf("%d %s", res.StatusCode, res.text())
		}
		if _, req := p.lastRequest(); !slices.Equal(req.Remove, names("queue")) {
			t.Errorf("request %+v", req)
		}
		p.finish(store.JobFailed, "")
		says("after another failure")
		if res := p.confirmed(p.get(own), own+"/delete"); res.StatusCode != 303 {
			t.Fatalf("again: %d %s", res.StatusCode, res.text())
		}
		p.done()
		for _, page := range []response{p.get(path), p.get(sitePath(site) + "/server"), p.get("/")} {
			if strings.Contains(page.text(), "was to be deleted") {
				t.Errorf("still: %s", page.text())
			}
		}
	}
}

// shownTime is a time as a page or a question shows it.
func shownTime(at time.Time) string { return at.UTC().Format("2 Jan 2006, 15:04 UTC") }

// untilIn puts the time until which a program may finish its work in the place of UNTIL.
func untilIn(says []string, one api.ProgramStatus) (words []string) {
	for _, text := range says {
		words = append(words, strings.ReplaceAll(text, "UNTIL", shownTime(one.Until)))
	}
	return words
}

// Every state of a program, on the tab, on its page and among the warnings.
func TestStatesOfPrograms(t *testing.T) {
	failed := func(at time.Time, code, signal int) *api.ProgramEnd {
		return &api.ProgramEnd{At: at, ExitCode: code, Signal: signal}
	}
	for name, tt := range map[string]struct {
		change  func(one *api.ProgramStatus, now time.Time)
		says    []string
		warning string // on the overview and the dashboard
		asks    bool   // the page asks again how it is
		restart bool
	}{
		"runs":                    {func(*api.ProgramStatus, time.Time) {}, []string{"Running , since 20 Dec 2026,"}, "", false, true},
		"runs since a moment ago": {func(one *api.ProgramStatus, now time.Time) { one.Since = now.Add(-time.Minute) }, []string{"Running , since 23 Dec 2026,"}, "", true, true},
		"runs after crashes": {func(one *api.ProgramStatus, now time.Time) {
			one.Crashes, one.LastEnd = 2, failed(now.Add(-80*time.Hour), 137, 0)
		}, []string{"Running , since", "It has ended with an error 2 times since the server has started, or since somebody has restarted or changed it here, the last time 20 Dec 2026, 02:0", ", with exit code 137."}, "", false, true},
		"runs after one crash": {func(one *api.ProgramStatus, now time.Time) {
			one.Crashes, one.LastEnd = 1, failed(now.Add(-80*time.Hour), 0, 9)
		}, []string{"Running , since", "It has ended with an error once since the server has started, or since somebody has restarted or changed it here: 20 Dec 2026,", ", by SIGKILL, which happens when it takes too much memory."}, "", false, true},
		"finishes": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Since, one.StopMinutes, one.Until = api.ProgramFinishing, now.Add(-time.Minute), 180, now.Add(9*time.Minute)
		}, []string{"Finishing its work , since", ", until UNTIL at the latest", "What is not done by then is cut off. After that, it starts again."}, "", true, true},
		"finishes, and nobody knows until when": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Since = api.ProgramFinishing, now.Add(-time.Minute)
		}, []string{"Finishing its work , since 23 Dec 2026, 10:00 UTC , 50.0 MB", "It is not known right now when the rest is cut off. After that, it starts again."}, "", true, true},
		"finishes for good": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Since, one.Enabled = api.ProgramFinishing, now.Add(-time.Minute), false
		}, []string{"Finishing its work", "After that, it stays off."}, "", true, false},
		"waits for something": {func(one *api.ProgramStatus, _ time.Time) { one.State, one.MemoryBytes = api.ProgramWaits, 0 }, []string{"About to start"}, "", true, true},
		"has ended": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.LastEnd = api.ProgramWaits, failed(now, 0, 0)
		}, []string{"Starts again in a moment", ", without an error.", "It has ended by itself.", "the pauses in between grow to a minute"}, "", true, true},
		"has failed": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Crashes, one.LastEnd = api.ProgramWaits, 1, failed(now, 127, 0)
		}, []string{"Starts again in a moment", "with exit code 127 (command not found)", "It has ended with an error, and is started again after a pause."}, "", true, true},
		"runs since an error a moment ago": {func(one *api.ProgramStatus, now time.Time) {
			one.Crashes, one.LastEnd, one.Since = 9, failed(now.Add(-5*time.Minute), 1, 0), now.Add(-5*time.Minute)
		}, []string{"Runs again after an error , since", "It has ended with an error 9 times since the server has started, or since somebody has restarted or changed it here, the last time 23 Dec 2026,"}, "", false, true},
		"has ended a moment ago": {func(one *api.ProgramStatus, now time.Time) {
			one.LastEnd, one.Since = failed(now, 0, 0), now
		}, []string{"Started again , since", "Its last end was 23 Dec 2026,", "It has ended by itself. If it does that right after each start"}, "", true, true},
		"ends now and then, after errors": {func(one *api.ProgramStatus, now time.Time) {
			one.Crashes, one.LastEnd, one.Since = 2, failed(now.Add(-10*time.Minute), 0, 0), now.Add(-10*time.Minute)
		}, []string{"Runs again after an error , since", "It has ended with an error 2 times since the server has started, or since somebody has restarted or changed it here. It is not known when the last time was. Its last end was 23 Dec 2026,", ", without an error."}, "", false, true},
		"ends seldom, after errors": {func(one *api.ProgramStatus, now time.Time) {
			one.Crashes, one.LastEnd, one.Since = 2, failed(now.Add(-61*time.Minute), 0, 0), now.Add(-61*time.Minute)
		}, []string{"Running , since", "It has ended with an error 2 times since the server has started, or since somebody has restarted or changed it here. Its last end was 23 Dec 2026,"}, "", false, true},
		"has ended by itself almost two minutes ago": {func(one *api.ProgramStatus, now time.Time) {
			one.LastEnd, one.Since = failed(now.Add(-119*time.Second), 0, 0), now.Add(-119*time.Second)
		}, []string{"Started again , since"}, "", true, true},
		"has ended by itself two minutes ago": {func(one *api.ProgramStatus, now time.Time) {
			one.LastEnd, one.Since = failed(now.Add(-2*time.Minute), 0, 0), now.Add(-2*time.Minute)
		}, []string{"Running , since"}, "", false, true},
		"ends now and then": {func(one *api.ProgramStatus, now time.Time) {
			one.LastEnd, one.Since = failed(now.Add(-10*time.Minute), 0, 0), now.Add(-10*time.Minute)
		}, []string{"Running , since", "Its last end was 23 Dec 2026,"}, "", false, true},
		"is broken": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Crashes, one.LastEnd = api.ProgramBroken, 7, failed(now, 1, 0)
		}, []string{"Broken", "7 times since the server has started, or since somebody has restarted or changed it here, the last time", "It ends with an error right after each start, or cannot be started."}, "The program queue is broken", true, true},
		"is broken for an hour": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Crashes, one.LastEnd = api.ProgramBroken, 7, failed(now.Add(-2*time.Hour), 1, 0)
		}, []string{"Broken", "7 times since the server has started, or since somebody has restarted or changed it here, the last time"}, "The program queue is broken", true, true},
		"is broken by a signal": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Crashes, one.LastEnd = api.ProgramBroken, 3, failed(now, 0, 11)
		}, []string{"Broken", ", by SIGSEGV."}, "The last end was with SIGSEGV.", true, true},
		"is off":      {func(one *api.ProgramStatus, _ time.Time) { one.State, one.Enabled = api.ProgramOff, false }, []string{"Off , since"}, "", false, false},
		"was stopped": {func(one *api.ProgramStatus, _ time.Time) { one.State = api.ProgramOff }, []string{"Does not run", "Nothing starts it by itself any more."}, "", false, true},
		"is paused": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Since = api.ProgramPaused, now.Add(-26*time.Hour)
		}, []string{"Paused , since 22 Dec 2026,", "It was paused with the command simple-panel program stop , for example by a deployment. It does nothing until the site starts it again with simple-panel program start queue , or somebody restarts it on its page."},
			"It has done nothing since 22 Dec 2026, 08:", true, true},
		"is paused, nobody knows since when": {func(one *api.ProgramStatus, _ time.Time) { one.State, one.Since = api.ProgramPaused, time.Time{} }, []string{"Paused , 50.0 MB"},
			"It does nothing until the site starts it again with \"simple-panel program start queue\", or somebody restarts it on its page.", true, true},
		"is about to pause": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Since = api.ProgramPausing, now.Add(-time.Minute)
		}, []string{"Finishing its work , since 23 Dec 2026,", "It is being paused, with the command simple-panel program stop . It may first finish what it is doing, for which there is no limit. It does nothing until the site starts it again"}, "", true, true},
		"is apart": {func(one *api.ProgramStatus, _ time.Time) { one.Apart = true }, []string{"Running", "It is not restarted for new code."}, "", false, true},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		own := pageOf(site, "queue")
		one := p.state[0]
		tt.change(&one, p.time)
		p.onServer(one)
		tt.says = untilIn(tt.says, one)
		if one.Enabled != p.programs(site).Programs[0].Enabled || one.StopMinutes != 10 || one.Apart { // the panel wants it like that
			program := one.Program
			if _, err := p.Store.ChangeProgram(t.Context(), site.ID, p.programs(site).Version(), program, "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
		}
		for _, address := range []string{path, own} {
			page := p.get(address)
			wantText(t, name, page, tt.says...)
			if one.State == api.ProgramBroken && strings.Contains(page.body, `<div class="quiet">It has ended`) {
				t.Errorf("%s: %s: why it is broken is quiet", name, address)
			}
			if asks := strings.Contains(page.body, `hx-get="`+path+`/states`+map[string]string{path: "?bars=yes"}[address]+`" hx-trigger="every 5s" hx-swap="none" data-watch`); asks != tt.asks {
				t.Errorf("%s: %s asks again: %t", name, address, asks)
			}
		}
		if restart := strings.Contains(p.get(own).body, own+"/restart"); restart != tt.restart {
			t.Errorf("%s: a button to restart it: %t", name, restart)
		}
		res := p.post(own+"/restart", "programs_version", p.programsVersion(site))
		paused := one.State == api.ProgramPaused || one.State == api.ProgramPausing
		starts := res.inputs().Has(codeField)
		if starts != (name == "was stopped" || paused) || res.isQuestion() != (starts || one.State == api.ProgramRuns) {
			t.Errorf("%s: a code before the restart: %t %s", name, starts, res.text())
		} else if !starts && res.isQuestion() {
			res = p.agree(res)
		} else if starts {
			wantText(t, name, res, "This starts the program queue of a.example again.", "Command: php worker")
			ends := map[string]string{api.ProgramPaused: "It is paused with the command \"simple-panel program stop\", maybe by a deployment that is still at work. This ends the pause.",
				api.ProgramPausing: "It is being paused with the command \"simple-panel program stop\", maybe by a deployment that is still at work. This ends that. For what it is doing it had no limit until now, and has 10 minutes from then on: what is not done by then is cut off."}
			for state, says := range ends {
				if strings.Contains(res.text(), says) != (state == one.State) {
					t.Errorf("%s: %s", name, res.text())
				}
			}
			res = p.confirm(res)
		}
		if (res.StatusCode == 303) != tt.restart {
			t.Errorf("%s: restarted: %d", name, res.StatusCode)
		} else if tt.restart {
			p.finish(store.JobSucceeded, "")
		}
		for _, page := range []response{p.get(sitePath(site) + "/server"), p.get("/")} {
			if warns := strings.Contains(page.text(), "is broken") || strings.Contains(page.text(), "is paused"); !strings.Contains(page.text(), tt.warning) || warns != (tt.warning != "") {
				t.Errorf("%s: %s", name, page.text())
			}
		}
		if home := p.get("/"); strings.Contains(home.text(), "The program queue does not run") != (name == "was stopped") {
			t.Errorf("%s: %s", name, home.text())
		} else if tt.warning != "" && !strings.Contains(home.body, `href="`+own+`"`) {
			t.Errorf("%s: the warning does not lead to its page", name)
		}

		// What the page gets when it asks again. Once nothing changes any more, htmx asks no more.
		states := p.get(path + "/states")
		wantText(t, name, states, tt.says...)
		if want := map[bool]int{true: 200, false: 286}[tt.asks]; states.StatusCode != want || !strings.Contains(states.body, `id="state-queue" hx-swap-oob="true"`) || !strings.Contains(p.get(own).body, `id="state-queue"`) {
			t.Errorf("%s: %d %s", name, states.StatusCode, states.body)
		}
	}
}

// "Running" in green is only there if all that the agent tells is as usual, on both pages and in what they get when they ask
// again. A new field says here what takes the word away.
func TestCalmWordOfPrograms(t *testing.T) {
	const calm = `status-green"><span class="status-dot" aria-hidden="true"></span>Running`
	type change = func(one *api.ProgramStatus, now time.Time)
	usual := func(string) []change { return nil }
	fields := map[string][]change{
		"Program": {func(one *api.ProgramStatus, _ time.Time) { one.Command = "other" }, func(one *api.ProgramStatus, _ time.Time) { one.StopMinutes = 9 },
			func(one *api.ProgramStatus, _ time.Time) { one.Apart = true }},
		"State": {func(one *api.ProgramStatus, _ time.Time) { one.State = "" }, func(one *api.ProgramStatus, _ time.Time) { one.State = api.ProgramWaits },
			func(one *api.ProgramStatus, _ time.Time) { one.State = api.ProgramPausing }},
		"Since":        usual("a program that has just begun is as it should be, and the page says since when"),
		"Until":        usual("only for one that finishes its work"),
		"PauseUnknown": {func(one *api.ProgramStatus, _ time.Time) { one.PauseUnknown = true }},
		"Restoring":    usual("a restore stops the programs, which is another state, and is said on top"),
		"MemoryBytes":  usual("the page says how much"),
		"Crashes":      usual("they can be long ago, and the page says how many"),
		"Unfinished":   {func(one *api.ProgramStatus, _ time.Time) { one.Unfinished = true }},
		"LastEnd": {func(one *api.ProgramStatus, now time.Time) {
			one.LastEnd = &api.ProgramEnd{At: now.Add(-50 * time.Minute), ExitCode: 1}
		},
			func(one *api.ProgramStatus, now time.Time) {
				one.LastEnd = &api.ProgramEnd{At: now.Add(-50 * time.Minute), Signal: 9}
			},
			func(one *api.ProgramStatus, now time.Time) { one.LastEnd = &api.ProgramEnd{At: now.Add(-time.Minute)} },
			func(one *api.ProgramStatus, _ time.Time) { one.LastEnd = &api.ProgramEnd{ExitCode: 1} }},
	}
	look := func(name string, change change, want bool) {
		t.Helper()
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		p.tell(func() { change(&p.state[0], p.time) })
		own := pageOf(site, "queue")
		for _, address := range []string{path, own, path + "/states", own + "/log"} {
			if page := p.get(address); strings.Contains(page.body, calm) != want || page.StatusCode >= 300 {
				t.Errorf("%s: %s: %d, calm: %t", name, address, page.StatusCode, !want)
			}
		}
	}
	look("all is well", func(*api.ProgramStatus, time.Time) {}, true)
	look("an error long ago", func(one *api.ProgramStatus, now time.Time) {
		one.Crashes, one.LastEnd = 3, &api.ProgramEnd{At: now.Add(-2 * time.Hour), ExitCode: 1}
	}, true)
	for field := range reflect.TypeFor[api.ProgramStatus]().Fields() {
		cases, known := fields[field.Name]
		if !known {
			t.Errorf("a new field %s: what do the pages say if it is bad?", field.Name)
		}
		for i, change := range cases {
			look(fmt.Sprintf("%s, %d", field.Name, i), change, false)
		}
	}
}

// Several things can be true at once. Each is said, whatever else there is, and the worst one has the word.
func TestCombinedStatesOfPrograms(t *testing.T) {
	const failed, young, differs, halfway, apart, all = 1, 2, 4, 8, 16, 32
	for state, words := range map[string][2]string{
		api.ProgramRuns: {"Running", "green"}, "not known": {"Not known right now", "orange"}, api.ProgramWaits: {"About to start", "blue"}, api.ProgramBroken: {"Broken", "red"},
		api.ProgramOff: {"Does not run", "red"}, api.ProgramPaused: {"Paused", "orange"}, api.ProgramFinishing: {"Finishing its work", "blue"},
	} {
		for flags := range all {
			is := func(flag int) bool { return flags&flag != 0 }
			if state != api.ProgramRuns && !slices.Contains([]int{0, failed, young, differs | halfway, all - 1}, flags) {
				continue // the state has the word there, whatever the others are
			}
			p := newProgramsPanel(t)
			site, path := p.open()
			p.add(site, "queue", "php worker")
			one, label, class := p.state[0], words[0], words[1]
			if one.State = state; state == "not known" {
				one.State, one.PauseUnknown = api.ProgramRuns, true
			}
			var says []string
			switch { // failed and young: some errors, and the last end was without one
			case is(failed) && is(young):
				one.Crashes, one.LastEnd = 3, &api.ProgramEnd{At: p.time.Add(-time.Minute)}
				says = append(says, "It has ended with an error 3 times since the server has started, or since somebody has restarted or changed it here. It is not known when the last time was.", "Its last end was 23 Dec 2026,")
			case is(failed):
				one.Crashes, one.LastEnd = 3, &api.ProgramEnd{At: p.time.Add(-59 * time.Minute), ExitCode: 9}
				says = append(says, "It has ended with an error 3 times since the server has started, or since somebody has restarted or changed it here, the last time 23 Dec 2026,", "with exit code 9.")
			case is(young):
				one.LastEnd = &api.ProgramEnd{At: p.time.Add(-time.Minute)}
				says = append(says, "Its last end was 23 Dec 2026,")
			}
			ends := len(says)
			if state == api.ProgramWaits && ends > 0 {
				label, class = "Starts again in a moment", map[bool]string{true: "orange", false: "blue"}[is(failed)]
			}
			if is(differs) {
				one.StopMinutes = 99
				says = append(says, "The panel has other settings for this program than the server: Time to finish its work: 10 minutes.")
			}
			if is(halfway) {
				one.Unfinished = true
				says = append(says, "The last change of this program was not finished.")
			}
			if one.Apart = is(apart); one.Apart {
				says = append(says, "It is not restarted for new code.")
				if !is(differs) {
					says = append(says, "The panel has other settings for this program than the server: It is restarted for new code.")
				}
			}
			also := label
			switch { // the worst has the word, and that of the agent stands beside it
			case state == api.ProgramRuns && is(failed):
				label, class, also = "Runs again after an error", "orange", ""
			case class == "red" || class == "orange":
				also = ""
			case is(failed):
				label, class = "Ended with errors", "orange"
			case is(halfway):
				label, class = "Change not finished", "orange"
			case is(differs) || is(apart):
				label, class = "Other settings", "orange"
			default:
				also = ""
			}
			if state == api.ProgramRuns && is(young) && !is(failed) {
				if also == "" {
					label, class = "Started again", "blue"
				} else {
					also = "Started again"
				}
			}
			if also != "" {
				says = append(says, label+" , "+also)
			}
			p.onServer(one)
			own := pageOf(site, "queue")
			for _, address := range []string{path, own, path + "/states"} {
				page, want := p.get(address), says
				if address == path+"/states" { // that is only how it is, and not what differs
					want = says[:ends]
				}
				wantText(t, fmt.Sprintf("%s, %b", state, flags), page, want...)
				if !strings.Contains(page.body, "status-"+class+`"><span class="status-dot" aria-hidden="true"></span>`+label+"<") {
					t.Errorf("%s, %b: %s is not %s, %s: %s", state, flags, address, label, class, page.text())
				}
			}
			if quiet := strings.Contains(p.get(path).body, `<div class="quiet">It has ended with an error`); quiet {
				t.Errorf("%s, %b: an error of a minute ago is quiet", state, flags)
			}
		}
	}
}

// No button works while nobody knows what a change would do, wherever it stands.
func TestNoButtonOfProgramsWorksWhileTheyAreClosed(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open("kind", "laravel")
	p.add(site, "queue", "php worker")
	own := pageOf(site, "queue")
	p.confirmed(p.get(own), own, "command", "other")
	look := func(when, address string, forms int) {
		t.Helper()
		seen := 0
		for n := range p.get(address).nodes() {
			if n.Data != "form" || !strings.HasPrefix(attr(n, "action"), sitePath(site)+"/program") {
				continue
			}
			seen++
			for field := range n.Descendants() {
				if field.Data == "button" && !isDisabled(field) {
					t.Errorf("%s: %s: a button that nobody can use: %s", when, address, attr(n, "action"))
				}
			}
		}
		if seen != forms {
			t.Errorf("%s: %s: %d forms, want %d", when, address, seen, forms)
		}
	}
	p.tell(func() { p.state[0].State = api.ProgramOff })
	look("a job waits", path, 2) // to start it, and to add one
	look("a job waits", own, 3)  // to restart, change and delete it
	p.finish(store.JobFailed, "x")
	p.tell(func() { p.state[0].Restoring = true })
	look("a restore", path, 2) // to apply all, and to add one
	look("a restore", own, 4)
	p.tell(func() { p.silent = true })
	look("without an answer", path, 2)
	look("without an answer", own, 3) // nobody knows whether a restart is possible
	wantText(t, "without an answer", p.get(own), "Output It could not be read.")
}

// Where the pages lead to, and what they say about one program.
func TestThePartsOfThePagesOfPrograms(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open("kind", "laravel")
	job := api.CronJob{Schedule: must(ident.ParseCronExpr("* * * * *")), Command: "php artisan queue:work", Enabled: true}
	if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, job, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	p.add(site, "queue", "php artisan queue:work")
	off := p.aProgram("found", "php found")
	off.Enabled, off.State, off.StopMinutes = false, api.ProgramOff, 1
	p.onServer(p.state[0], off)
	own, found := pageOf(site, "queue"), pageOf(site, "found")
	tab := p.get(path)
	for _, want := range []string{`<a href="` + own + `">queue</a>`, `<a class="btn btn-sm" href="` + own + `">Show<span class="visually-hidden">: queue</span></a>`, `<a href="` + sitePath(site) + `/cron">tab Cron</a>`} {
		if !strings.Contains(tab.body, want) {
			t.Errorf("the tab lacks %s: %s", want, tab.body)
		}
	}
	page := p.get(own)
	if !strings.Contains(page.body, `<a href="`+sitePath(site)+`/ssh">SFTP</a>`) || !strings.Contains(page.body, `<a href="`+path+`">All programs`) {
		t.Errorf("its page: %s", page.body)
	}
	wantText(t, "its page", page, "Settings Switched on, with 10 minutes to finish its work Change", "If this starts a command that does not run now, you confirm the next step with a code. Save", "Delete With its log Delete")
	wantText(t, "one that only the server has", p.get(found), "The panel does not list this program, for example because the panel was installed again. Take it over below",
		"Settings Switched off, with 1 minute to finish its work Take over", "with a code. Take over")
	// While it finishes its work, another time does not count yet.
	const later = "another time only counts from the next time on that it has to end."
	if strings.Contains(page.text(), later) {
		t.Error("a program that runs does not end")
	}
	p.tell(func() { p.state[0].State = api.ProgramFinishing })
	wantText(t, "while it finishes its work", p.get(own), later)
	p.confirmed(p.get(own), own+"/delete")
	p.finish(store.JobFailed, "x")
	wantText(t, "not deleted", p.get(path), "It was to be deleted, but that has not worked. Its page can delete it again.")
}

// What the panel knows and the agent does not counts as well: a program that was to go, a job that is about it, and settings that
// are still in a backup.
func TestWhatThePanelKnowsAboutAProgram(t *testing.T) {
	restored := func(p *programsPanel, site store.Site) {
		if _, err := p.Store.RestoreSite(t.Context(), site.ID, site.Version(), api.SiteRestore{Site: site.Spec.Domain, Place: api.BackupLocal, Snapshot: snapID}, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobFailed, "x")
	}
	for name, tt := range map[string]struct {
		change func(p *programsPanel, site store.Site)
		says   []string // on its page
		tab    string   // in its row, or "" if it is not there
	}{
		"to be deleted": {func(p *programsPanel, site store.Site) {
			p.confirmed(p.get(pageOf(site, "queue")), pageOf(site, "queue")+"/delete")
			p.finish(store.JobFailed, "x")
		}, []string{"Not deleted , Running , since", "so it may go on running. Delete it again."}, "queue Not deleted , Running"},
		"to be deleted, and other settings since": {func(p *programsPanel, site store.Site) {
			p.confirmed(p.get(pageOf(site, "queue")), pageOf(site, "queue")+"/delete")
			p.finish(store.JobFailed, "x")
			p.tell(func() { p.state[0].LastEnd, p.state[0].Unfinished = &api.ProgramEnd{At: p.time, ExitCode: 1}, true })
		}, []string{"Not deleted , Runs again after an error", "Its last end was", "The last change of this program was not finished."}, "queue Not deleted , Runs again after an error"},
		"being deleted": {func(p *programsPanel, site store.Site) {
			p.confirmed(p.get(pageOf(site, "queue")), pageOf(site, "queue")+"/delete")
		}, []string{"Being deleted , Running", "It is being deleted."}, ""},
		"to be deleted, and broken": {func(p *programsPanel, site store.Site) {
			p.confirmed(p.get(pageOf(site, "queue")), pageOf(site, "queue")+"/delete")
			p.finish(store.JobFailed, "x")
			p.tell(func() { p.state[0].State = api.ProgramBroken })
		}, []string{"Broken", "Delete it again."}, "queue Broken"},
		"other settings after a restore": {func(p *programsPanel, site store.Site) {
			restored(p, site)
			p.tell(func() { p.state[0].StopMinutes = 99 })
		}, []string{"Not known , Running , since"}, "queue Not known , Running"},
		"not finished after a restore": {func(p *programsPanel, site store.Site) {
			restored(p, site)
			p.tell(func() { p.state[0].Unfinished = true })
		}, []string{"Change not finished , Running", "The last change of this program was not finished."}, "queue Change not finished , Running"},
		"a change on its way": {func(p *programsPanel, site store.Site) {
			own := pageOf(site, "queue")
			p.confirmed(p.get(own), own, "command", "other")
			p.tell(func() { p.state[0].Command, p.state[0].Unfinished = "other", true }) // as the agent notes it before it restarts the program
		}, []string{"Being changed , Running , since"}, "queue Being changed , Running"},
		"the same after a restore": {restored, []string{"Running , since"}, "queue Running"},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		tt.change(p, site)
		own := p.get(pageOf(site, "queue"))
		wantText(t, name, own, tt.says...)
		if name == "a change on its way" && strings.Contains(own.text()+p.get(path).text(), "was not finished") {
			t.Errorf("%s: %s", name, own.text())
		}
		if calm := strings.Contains(own.body, "status-green"); calm != (name == "the same after a restore") {
			t.Errorf("%s: calm: %t", name, calm)
		}
		if tab := p.get(path); tt.tab == "" && strings.Contains(tab.body, ">queue</a>") || !strings.Contains(tab.text(), tt.tab) {
			t.Errorf("%s: the tab: %s", name, tab.text())
		}
	}
}

// Whoever restarts a program reads what becomes of its work, in each state in which something is at work.
func TestTheQuestionOfARestartNamesTheWork(t *testing.T) {
	const cut, minutes = "What is not done by then is cut off.", "It may first finish what it is doing, for which it has 10 minutes. "
	for name, tt := range map[string]struct {
		change func(one *api.ProgramStatus)
		code   bool
		says   string // the end of the question
	}{
		"runs":                       {func(*api.ProgramStatus) {}, false, "This restarts the program queue of a.example. " + minutes + cut},
		"not known if paused":        {func(one *api.ProgramStatus) { one.PauseUnknown = true }, false, minutes + cut + " It is not known whether the site has paused it. If it has, this ends the pause."},
		"runs, change not finished":  {func(one *api.ProgramStatus) { one.Unfinished = true }, true, "Time to finish its work: 10 minutes. " + minutes + cut},
		"ends, change not finished":  {func(one *api.ProgramStatus) { one.State, one.Unfinished = api.ProgramFinishing, true }, true, "It is finishing its work already, and starts again after that."},
		"waits, change not finished": {func(one *api.ProgramStatus) { one.State, one.Unfinished = api.ProgramWaits, true }, true, minutes + cut}, // it can run again by the time of the answer
		"is paused":                  {func(one *api.ProgramStatus) { one.State = api.ProgramPaused }, true, "maybe by a deployment that is still at work. This ends the pause."},
		"is being paused":            {func(one *api.ProgramStatus) { one.State = api.ProgramPausing }, true, "For what it is doing it had no limit until now, and has 10 minutes from then on: what is not done by then is cut off."},
	} {
		p := newProgramsPanel(t)
		site, _ := p.open()
		p.add(site, "queue", "php worker")
		p.tell(func() { tt.change(&p.state[0]) })
		question := p.change(p.get(pageOf(site, "queue")), pageOf(site, "queue")+"/restart")
		text, _, _ := strings.Cut(question.text(), " To confirm this")
		text = strings.TrimSuffix(text, " Restart the program Cancel")
		if !strings.HasSuffix(text, tt.says) || question.inputs().Has(codeField) != tt.code {
			t.Errorf("%s: a code %t: %s", name, !tt.code, text)
		}
	}
}

// To apply all again is about programs at work as well. What it says does not change with every end and start of one that ends
// again and again.
func TestTheQuestionForAllProgramsNamesTheWork(t *testing.T) {
	const cut = "The present one may first finish what it is doing. What is not done within its time is cut off."
	for name, tt := range map[string]struct {
		change func(one *api.ProgramStatus)
		says   bool
	}{
		"another command":            {func(one *api.ProgramStatus) { one.Command = "x" }, true},
		"another command, waits":     {func(one *api.ProgramStatus) { one.Command, one.State = "x", api.ProgramWaits }, true},
		"another command, stopped":   {func(one *api.ProgramStatus) { one.Command, one.State = "x", api.ProgramOff }, false},
		"another command, paused":    {func(one *api.ProgramStatus) { one.Command, one.State = "x", api.ProgramPaused }, false},
		"another time":               {func(one *api.ProgramStatus) { one.StopMinutes = 99 }, false},
		"not finished":               {func(one *api.ProgramStatus) { one.Unfinished = true }, true},
		"not finished, and stopped":  {func(one *api.ProgramStatus) { one.Unfinished, one.State = true, api.ProgramOff }, false},
		"off, but still at work":     {func(one *api.ProgramStatus) { one.Unfinished, one.Enabled = true, false }, true},
		"still on, to be turned off": {nil, true},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		if tt.change == nil {
			own := pageOf(site, "queue")
			p.change(p.get(own), own, "enabled", "-")
			p.finish(store.JobFailed, "x")
		} else {
			p.tell(func() { tt.change(&p.state[0]) })
		}
		if off := p.state[0].Program; name == "off, but still at work" { // which the panel wants as well
			if _, err := p.Store.ChangeProgram(t.Context(), site.ID, p.programs(site).Version(), off, "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
		}
		question := p.change(p.get(path), path+"/apply")
		if !question.isQuestion() || strings.Contains(question.text(), cut) != tt.says {
			t.Errorf("%s: %s", name, question.text())
		}
	}
}

// What has become of the last job, and whether there is anything left to do.
func TestTheLastJobAboutPrograms(t *testing.T) {
	for status, says := range map[store.JobStatus]string{store.JobFailed: "this job failed.", store.JobInterrupted: "this job was cut off."} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		own := pageOf(site, "queue")
		p.change(p.get(own), own, "minutes", "7")
		p.finish(status, "x")
		wantText(t, string(status), p.get(path), "Change the program queue of a.example: "+says+" The server may still have other programs than the panel lists.")
		p.tell(func() { p.state[0].StopMinutes = 7 })
		wantText(t, string(status)+", done all the same", p.get(own), "Change the program queue of a.example: "+says+" The server has all that is listed here. To apply all programs again only finishes what was cut off.")
		p.confirmed(p.get(own), own+"/delete")
		p.finish(status, "x")
		p.tell(func() { p.silent = true })
		wantText(t, string(status)+", nobody knows", p.get(path), "The server may still have other programs than the panel lists.")
	}
}

// "This site has no programs." needs a server that says so, and a panel that waits for the end of none.
func TestNoProgramsIsOnlySaidIfThatIsKnown(t *testing.T) {
	const none = "This site has no programs."
	p := newProgramsPanel(t)
	site, path := p.open()
	look := func(when string, want bool) {
		t.Helper()
		if text := p.get(path).text(); strings.Contains(text, none) != want || strings.Contains(text, "The panel knows no programs of this site.") == want {
			t.Errorf("%s: %s", when, text)
		}
	}
	look("none", true)
	p.tell(func() { p.silent = true })
	look("without an answer", false)
	p.tell(func() { p.silent = false })
	p.onServer(p.aProgram("found", "x"))
	look("one on the server", false)
	if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), nil, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	look("one on the server, while the site changes", false)
	p.finish(store.JobSucceeded, "")
	p.onServer()
	p.add(site, "queue", "x")
	own := pageOf(site, "queue")
	p.confirmed(p.get(own), own+"/delete")
	look("while the last one goes", false)
	p.finish(store.JobFailed, "x")
	p.onServer()
	look("one that is half deleted", false)
}

// What needs somebody is on top of the tab, with what solves it, and goes from there without the page being opened again.
func TestProgramsThatNeedSomebodyAreOnTop(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	for _, name := range []string{"bot", "queue", "well"} {
		p.add(site, name, "php "+name)
	}
	p.tell(func() { p.state[0].State, p.state[1].State = api.ProgramBroken, api.ProgramOff })
	bars := func(page response) string {
		for n := range page.nodes() {
			if attr(n, "id") == "program-bars" {
				var words []string
				for child := range n.Descendants() {
					if child.Type == html.TextNode {
						words = append(words, child.Data)
					}
				}
				return strings.TrimSpace(spaces.ReplaceAllString(strings.Join(words, " "), " "))
			}
		}
		return "no place for them"
	}
	page := p.get(path)
	for _, res := range []response{page, p.get(path + "/states?bars=yes")} {
		if got := bars(res); !strings.HasPrefix(got, "The program bot is broken.") || !strings.Contains(got, "Show what it has written") || !strings.Contains(got, "The program queue does not run. Nothing starts it") || strings.Contains(got, "well") {
			t.Errorf("on top: %q", got)
		}
	}
	// The browser gives the focus back to what has an ID, when it gets this again.
	for _, want := range []string{`id="output-of-bot" href="` + pageOf(site, "bot") + `#output-title">Show what it has written<span class="visually-hidden">: The program bot is broken</span>`,
		`id="restart-queue">Restart<span class="visually-hidden">: The program queue does not run</span>`} {
		if !strings.Contains(page.body, want) || !strings.Contains(p.get(path+"/states?bars=yes").body, want) {
			t.Errorf("no %s", want)
		}
	}
	if res := p.change(page, pageOf(site, "queue")+"/restart"); !res.inputs().Has(codeField) {
		t.Errorf("the button: %d %s", res.StatusCode, res.text())
	}
	again := p.get(path + "/states?bars=yes").body
	if strings.Contains(again, `role="alert"`) || !strings.Contains(again, `id="program-bars" hx-swap-oob="true"`) {
		t.Errorf("read aloud every five seconds, or not in its place: %s", again)
	}
	if strings.Contains(p.get(path+"/states").body, "program-bars") || strings.Contains(p.get(pageOf(site, "bot")).body, "bars=yes") {
		t.Error("the page of a program has no place for them")
	}
	p.tell(func() { p.state[0].State, p.state[1].State = api.ProgramRuns, api.ProgramRuns })
	if got := bars(p.get(path + "/states?bars=yes")); got != "" {
		t.Errorf("after that: %q", got)
	}
}

// What starts something needs a code, also if it starts nothing when somebody reads the question.
func TestAQuestionThatNeedsACodeByNow(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php worker")
	own := pageOf(site, "queue")
	restart := p.change(p.get(own), own+"/restart")
	if !restart.isQuestion() || restart.inputs().Has(codeField) {
		t.Fatalf("%d %s", restart.StatusCode, restart.text())
	}
	jobs := p.jobs()
	p.tell(func() { p.state[0].State = api.ProgramPaused })
	if res := p.agree(restart); res.StatusCode != 409 || !res.inputs().Has(codeField) || p.jobs() != jobs {
		t.Errorf("a pause has begun: %d %s", res.StatusCode, res.text())
	}
	// It is paused after the question was looked at once more.
	p.tell(func() { p.state[0].State = api.ProgramRuns })
	restart = p.change(p.get(own), own+"/restart")
	inner, asked := p.agent, new(atomic.Int32) // two requests can be answered at the same time
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpProgramsStatus {
			if asked.Add(1) == 2 {
				p.tell(func() { p.state[0].State = api.ProgramPaused })
			}
		}
		return inner(op, req, progress)
	})
	if res := p.agree(restart); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("a pause has begun at the last moment: %d %s", res.StatusCode, res.text())
	}
	// The same for all of them.
	p.tell(func() { p.state[0].State, p.state[0].StopMinutes = api.ProgramRuns, 99 })
	all := p.change(p.get(path), path+"/apply")
	asked.Store(0)
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpProgramsStatus {
			if asked.Add(1) == 2 {
				p.tell(func() { p.state[0].State = api.ProgramOff })
			}
		}
		return inner(op, req, progress)
	})
	if res := p.agree(all); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("it was stopped at the last moment: %d %s", res.StatusCode, res.text())
	}
}

// Whoever confirms that nothing is at work has not confirmed that something is cut off. The server is asked before the question is
// compared with the one that was read, and once more before the job.
func TestOnlyWhatWasConfirmedIsDoneToPrograms(t *testing.T) {
	for name, tt := range map[string]struct {
		action      string   // after the page of the program, or "all"
		fields      []string // that are changed in its form
		first, then string   // the states before the answer, and at the last moment
		does        bool
	}{
		"delete, nothing changes":              {"/delete", nil, api.ProgramPaused, api.ProgramPaused, true},
		"delete, and its pause has ended":      {"/delete", nil, api.ProgramPaused, api.ProgramRuns, false},
		"delete, and it starts again":          {"/delete", nil, api.ProgramRuns, api.ProgramWaits, true}, // the question is the same
		"another command, nothing changes":     {"", []string{"command", "x"}, api.ProgramPaused, api.ProgramPaused, true},
		"another command, and it runs":         {"", []string{"command", "x"}, api.ProgramPaused, api.ProgramRuns, false},
		"another time, which needs no code":    {"", []string{"minutes", "9"}, api.ProgramRuns, api.ProgramRuns, true},
		"another time, which starts it by now": {"", []string{"minutes", "9"}, api.ProgramRuns, api.ProgramOff, false},
		"restart, nothing changes":             {"/restart", nil, api.ProgramPausing, api.ProgramPausing, true},
		"restart, and it has paused":           {"/restart", nil, api.ProgramPausing, api.ProgramPaused, false},
		"restart, and there is nothing to ask": {"/restart", nil, api.ProgramRuns, api.ProgramWaits, true},
		"all, nothing changes":                 {"all", nil, api.ProgramPaused, api.ProgramPaused, true},
		"all, and its pause has ended":         {"all", nil, api.ProgramPaused, api.ProgramRuns, false},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		page, action := pageOf(site, "queue"), pageOf(site, "queue")+tt.action
		p.tell(func() { p.state[0].State = tt.first })
		if tt.action == "all" {
			page, action = path, path+"/apply"
			p.tell(func() { p.state[0].Command = "other" })
		}
		shown, jobs := p.get(page), p.jobs()
		moment := func(when int32) {
			inner, asked := p.agent, new(atomic.Int32)
			p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
				if op == api.OpProgramsStatus && asked.Add(1) == when {
					p.tell(func() { p.state[0].State = tt.then })
				}
				return inner(op, req, progress)
			})
		}
		var res response
		if len(tt.fields) > 0 && tt.fields[0] == "minutes" {
			moment(2) // there is no question in between
			res = p.change(shown, action, tt.fields...)
		} else {
			question := p.change(shown, action, tt.fields...)
			moment(2)
			res = p.confirm(question)
		}
		if (res.StatusCode == 303) != tt.does || (p.jobs() != jobs) != tt.does || !tt.does && res.StatusCode != 409 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// A form with something in it comes back unfolded, and no other one.
func TestFormsOfProgramsThatAreUnfolded(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open("kind", "laravel")
	unfolded := func(page response) (n int) {
		for one := range page.nodes() {
			if one.Data == "details" && has(one, "open") {
				n++
			}
		}
		return n
	}
	if unfolded(p.get(path)) != 1 {
		t.Error("nothing to do on the page of a site without programs")
	}
	p.add(site, "bot", "php bot")
	own := pageOf(site, "bot")
	old, oldTab := p.get(own), p.get(path)
	for name, tt := range map[string]struct {
		page response
		want int
	}{
		"the tab": {oldTab, 0}, "its page": {old, 0}, "a filled form": {p.get(path + "?fill=queue"), 1},
		"a mistake": {p.change(oldTab, path, "name", "", "command", ""), 1}, "a mistake in the settings": {p.change(old, own, "minutes", "x"), 1},
	} {
		if got := unfolded(tt.page); got != tt.want {
			t.Errorf("%s: %d unfolded, want %d", name, got, tt.want)
		}
	}
	p.tell(func() { p.state[0].StopMinutes = 11 })
	if n := unfolded(p.change(old, own, "command", "typed")); n != 1 {
		t.Errorf("what somebody has typed is folded away")
	}
}

func TestThePagesOfProgramsInAnotherLanguage(t *testing.T) {
	refused := 0
	seen := map[string]bool{}
	job := api.CronJob{Schedule: must(ident.ParseCronExpr("* * * * *")), Command: "php artisan queue:work", Enabled: true}
	each := func(change func(one *api.ProgramStatus)) func(p *programsPanel, site store.Site) {
		return func(p *programsPanel, site store.Site) { p.tell(func() { change(&p.state[0]) }) }
	}
	states := map[string]func(p *programsPanel, site store.Site){
		"well": func(*programsPanel, store.Site) {},
		"none": func(p *programsPanel, site store.Site) {
			own := pageOf(site, "queue")
			p.confirmed(p.get(own), own+"/delete")
			p.done()
		},
		"disabled": func(p *programsPanel, site store.Site) {
			p.disable(site)
			p.tell(func() { p.state[0].State = api.ProgramFinishing })
		},
		"no answer":    func(p *programsPanel, _ store.Site) { p.tell(func() { p.silent = true }) },
		"missing":      func(p *programsPanel, _ store.Site) { p.onServer() },
		"not finished": each(func(one *api.ProgramStatus) { one.Unfinished = true }),
		"other settings": each(func(one *api.ProgramStatus) {
			one.Command, one.StopMinutes, one.Enabled, one.Apart = "x", 1, false, true
		}),
		"unlisted": func(p *programsPanel, _ store.Site) { p.onServer(p.aProgram("bot", "x")) },
		"a job waits": func(p *programsPanel, site store.Site) {
			own := pageOf(site, "queue")
			p.change(p.get(own), own, "minutes", "3")
		},
		"being deleted": func(p *programsPanel, site store.Site) {
			own := pageOf(site, "queue")
			p.confirmed(p.get(own), own+"/delete")
		},
		"not deleted": func(p *programsPanel, site store.Site) {
			own := pageOf(site, "queue")
			p.confirmed(p.get(own), own+"/delete")
			p.finish(store.JobFailed, "!")
		},
		"half deleted": func(p *programsPanel, site store.Site) {
			own := pageOf(site, "queue")
			p.confirmed(p.get(own), own+"/delete")
			p.finish(store.JobInterrupted, "!")
			p.onServer()
		},
		"a cron job": func(p *programsPanel, site store.Site) {
			if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, job, "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
		},
		"full": func(p *programsPanel, _ store.Site) {
			p.tell(func() {
				for i := range api.MaxPrograms {
					p.state = append(p.state, p.aProgram(fmt.Sprintf("p%d", i), "x"))
				}
			})
		},
		"stopped":   each(func(one *api.ProgramStatus) { one.State = api.ProgramOff }),
		"off":       each(func(one *api.ProgramStatus) { one.State, one.Enabled = api.ProgramOff, false }),
		"restored":  each(func(one *api.ProgramStatus) { one.State, one.Restoring = api.ProgramOff, true }),
		"pausing":   each(func(one *api.ProgramStatus) { one.State = api.ProgramPausing }),
		"paused":    each(func(one *api.ProgramStatus) { one.State = api.ProgramPaused }),
		"not known": each(func(one *api.ProgramStatus) { one.PauseUnknown = true }),
		"waits":     each(func(one *api.ProgramStatus) { one.State = api.ProgramWaits }),
		"broken":    each(func(one *api.ProgramStatus) { one.State = api.ProgramBroken }),
		"finishes":  each(func(one *api.ProgramStatus) { one.State, one.Until = api.ProgramFinishing, one.Since }),
		"finishes on": each(func(one *api.ProgramStatus) {
			one.State, one.Since, one.Until = api.ProgramFinishing, time.Time{}, one.Since
		}),
		"finishes off": each(func(one *api.ProgramStatus) { one.State, one.Enabled = api.ProgramFinishing, false }),
	}
	for name, end := range map[string]api.ProgramEnd{"clean": {}, "an error": {ExitCode: 1}, "126": {ExitCode: 126}, "127": {ExitCode: 127}, "killed": {Signal: 9}, "a signal": {Signal: 11}, "another signal": {Signal: 42}} {
		for _, state := range []string{api.ProgramRuns, api.ProgramWaits, api.ProgramBroken} {
			states[name+", "+state] = each(func(one *api.ProgramStatus) {
				one.State, one.LastEnd, one.Crashes = state, &end, end.Signal
				end.At = one.Since.Add(72 * time.Hour)
			})
		}
	}
	for name, change := range states {
		p := newProgramsPanel(t)
		site, path := p.open("kind", "laravel")
		p.add(site, "queue", "php artisan queue:work")
		own := pageOf(site, "queue")
		change(p, site)
		p.pages = loadPages(p.static, anotherLanguage(t))
		pages := []response{p.get(path), p.get(path + "?fill=horizon"), p.get(own), p.get(path + "/states?bars=yes")}
		now := p.programsVersion(site)
		for _, version := range []string{"99", now} {
			for _, form := range [][]string{{path, "name", ""}, {path, "name", "Q", "command", "x\ty"}, {path, "name", "queue", "command", "x", "minutes", "1"}, {path, "name", "p0", "command", "x", "minutes", "1"}, {own, "command", ""},
				{own, "command", "x", "minutes", "1"}, {own + "/restart"}, {own + "/delete"}, {path + "/apply"}} {
				res := p.post(form[0], append(slices.Clone(form[1:]), "programs_version", version, "asks_newcode", "on")...)
				if res.StatusCode == 409 || res.StatusCode == 422 {
					refused++
					pages = append(pages, res)
				}
			}
		}
		for i, page := range pages {
			if i == 2 && page.StatusCode == 404 || i == 3 && page.StatusCode == 204 { // it is gone, and without an answer
				continue
			}
			// The header of a site and the log have not moved yet, but for what the header says about a form.
			content := page.body
			if i != 3 {
				_, content, _ = strings.Cut(content, "</nav>")
				_, content, _ = strings.Cut(content, "</nav>")
			}
			if before, log, ok := strings.Cut(content, `<div class="log-auto"`); ok {
				_, log, _ = strings.Cut(log, `<p class="form-hint`)
				content = before + "<p " + log
			}
			found := englishOn(response{body: content}, "a.example", "queue", "bot", "horizon", "Delete the program queue of a.example", "SIGKILL", "SIGSEGV", "UTC", "php artisan queue:work", "p0", "p1")
			if text := fmt.Sprintf("%s, in English: %q", name, found); len(found) > 0 && !seen[text] || content == "" {
				seen[text] = true
				t.Error(text)
			}
		}
	}
	if refused < 500 {
		t.Errorf("only %d forms were refused", refused)
	}
}

func TestProgramsOfADisabledSite(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php worker")
	if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	p.tell(func() { p.state[0].State = api.ProgramOff })
	page := p.get(path)
	wantText(t, "the tab", page, "The site is disabled, so its programs do not run.", "queue Off")
	// Then it has less time than its own.
	p.tell(func() {
		p.state[0].State, p.state[0].Since = api.ProgramFinishing, p.time.Add(-2*time.Hour)
	})
	page = p.get(path)
	wantText(t, "while it ends", page, "Finishing its work , since", "What is not done within 30 seconds is cut off. The site is disabled, so it stays off after that.")
	if strings.Contains(page.text(), "at the latest") || strings.Contains(page.text(), "until 2") {
		t.Errorf("a time that is not known: %s", page.text())
	}
	own := pageOf(site, "queue")
	const inAnyCase = "It still finishes its work, and is cut off in a moment in any case, because the site is disabled."
	question := p.change(p.get(own), own+"/delete")
	wantText(t, "a deletion while it ends", question, inAnyCase)
	p.tell(func() { p.state[0].Until = p.time.Add(20 * time.Second) })
	wantText(t, "while it ends, with its time", p.get(path), ", until "+shownTime(p.time.Add(20*time.Second))+" at the latest", "What is not done by then is cut off. The site is disabled, so it stays off after that.")
	question = p.change(p.get(own), own+"/delete")
	if wantText(t, "a deletion with its time", question, inAnyCase); strings.Contains(question.text(), "it has time until") || strings.Contains(question.text(), "If that must not happen") {
		t.Errorf("a deletion with its time: %s", question.text())
	}
	p.tell(func() { p.state[0].State = api.ProgramOff })
	if home := p.get("/"); strings.Contains(home.text(), "The program") || strings.Contains(p.get(pageOf(site, "queue")).body, "/restart") {
		t.Errorf("somebody has to do something: %s", home.text())
	}
}

// What a program writes comes from the site, and can be anything.
func TestTheOutputOfAProgramIsOnlyText(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	p.add(site, "queue", "php worker")
	own := pageOf(site, "queue")
	for name, tt := range map[string]struct{ output, body, never string }{
		"nothing":               {"", "The log is empty.", ""},
		"a page":                {"</pre><script>alert(1)</script>\n", "&lt;/pre&gt;&lt;script&gt;alert(1)&lt;/script&gt;", "<script>alert"},
		"an escape":             {"\x1b[2J\x07\x00 \xff\xfe \u202eevil\n", "␛[2J␇␀ �� ⟨U&#43;202E⟩evil", "\x1b"},
		"half lines":            {"one\ntwo", "2 lines", ""},
		"too much":              {strings.Repeat("x", 100) + "\n" + strings.Repeat("0123456789abcde\n", api.ProgramOutputLimit/16), "Older lines were left out", "xxx"},
		"one line":              {strings.Repeat("<", api.ProgramOutputLimit+5), "Older lines were left out", "<<"},
		"one line with its end": {strings.Repeat("y", 100000) + "\n", "yyyyyyyy", "The log is empty."},
	} {
		p.tell(func() { p.output = []byte(tt.output)[max(0, len(tt.output)-api.ProgramOutputLimit):] })
		for _, address := range []string{own, own + "/log"} {
			res := p.get(address)
			if res.StatusCode != 200 || !strings.Contains(res.body, tt.body) || tt.never != "" && strings.Contains(res.body, tt.never) {
				t.Errorf("%s: %s: %d %.3000s", name, address, res.StatusCode, res.body)
			}
			if n := strings.Count(res.body, `id="state-queue"`); n != 1 {
				t.Errorf("%s: %s: its state is there %d times", name, address, n)
			}
		}
	}
	if !strings.Contains(p.get(own+"/log").body, `hx-swap-oob="true"`) || strings.Contains(p.get(own).body, "hx-swap-oob") {
		t.Error("the state does not follow the log")
	}
	p.tell(func() { p.output, p.unread = nil, true })
	if page := p.get(own); !strings.Contains(page.text(), "It is not known whether all of the log could be read") || strings.Contains(page.text(), "The log is empty.") {
		t.Errorf("unreadable: %s", page.text())
	}
	// The browser keeps the text that it has, and stops asking.
	p.tell(func() { p.refuse = errors.New("no") })
	if res := p.get(own + "/log"); res.StatusCode != http.StatusBadGateway || !strings.Contains(res.text(), "The log could not be read.") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.tell(func() { p.refuse = rpc.Conflict("the program is not on the server") })
	wantText(t, "a conflict", p.get(own), "The program is not on the server.")
}

func TestPresetsOfPrograms(t *testing.T) {
	for _, kind := range []string{"laravel", "php", "wordpress"} {
		p := newProgramsPanel(t)
		_, path := p.open("kind", kind)
		page := p.get(path)
		if has := strings.Contains(page.body, "?fill="); has != (kind == "laravel") {
			t.Errorf("%s: presets %t", kind, has)
		}
		if form := p.get(path + "?fill=horizon").form(path); (form.Get("command") != "") != (kind == "laravel") {
			t.Errorf("%s: the form has %v", kind, form)
		}
	}
	p := newProgramsPanel(t)
	site, path := p.open("kind", "laravel", "laravel_dir", "live/web")
	filled := func(key string) (response, string) {
		page := p.get(path + "?fill=" + key)
		form := page.form(path)
		return page, form.Get("name") + " " + form.Get("minutes") + " " + form.Get("enabled") + " " + form.Get("command")
	}
	for key, want := range map[string]string{
		"horizon": "horizon 10 on php live/artisan horizon", "queue": "queue 10 on php live/artisan queue:work --max-time=3600", "other": " 10 on ",
	} {
		page, got := filled(key)
		if got != want || strings.Contains(page.text(), "The form is filled for") != (key != "other") {
			t.Errorf("%s: %q", key, got)
		}
		if key != "other" && !strings.Contains(p.get(path).body, `href="`+path+`?fill=`+key+`#add-program"`) {
			t.Errorf("no button for %s", key)
		}
	}
	// It is only a proposal: the next step needs a code as well.
	page, _ := filled("queue")
	if res := p.change(page, path); !res.isQuestion() {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	// A second worker gets another name. A second Horizon makes no sense.
	p.add(site, "queue", "x")
	p.onServer(append(slices.Clone(p.state), p.aProgram("horizon", "x"), p.aProgram("queue-2", "x"))...)
	if _, got := filled("queue"); !strings.HasPrefix(got, "queue-3 ") {
		t.Errorf("a second worker: %q", got)
	}
	if page, got := filled("horizon"); got != " 10 on " || strings.Contains(page.body, "fill=horizon") {
		t.Errorf("a second Horizon: %q", got)
	}
}

// The cron job that does what is in the queue was the only way before there were programs.
func TestTwoThatWorkOnTheSameQueue(t *testing.T) {
	const cronJob = "php current/artisan queue:work --stop-when-empty"
	for _, tt := range []struct {
		name, program, cron string
		off                 bool // the cron job
		says                bool
	}{
		{"both", "php current/artisan queue:work --max-time=3600", cronJob, false, true},
		{"Horizon", "cd current && php artisan horizon", cronJob, false, true},
		{"with options before it", "php current/artisan --env=x queue:listen", cronJob, false, true},
		{"for flock", "php current/artisan horizon", `flock -n /tmp/q -c "php current/artisan queue:work"`, false, true},
		{"in single quotes", "php current/artisan horizon", "eval 'php artisan queue:work'", false, true},
		{"in brackets", "php current/artisan horizon", "(cd current && php artisan queue:work)", false, true},
		{"with its output elsewhere", "php current/artisan horizon", "php current/artisan queue:work>/dev/null", false, true},
		{"another command of the project", "php current/artisan queue:work", "php current/artisan queue:work-hours", false, false},
		{"the cron job is off", "php current/artisan queue:work", cronJob, true, false},
		{"another cron job", "php current/artisan queue:work", "php current/artisan schedule:run", false, false},
		{"only looks at the queue", "php current/artisan queue:work", "php current/artisan queue:monitor", false, false},
		{"only looks at Horizon", "php current/artisan queue:work", "php current/artisan horizon:snapshot", false, false},
		{"another program", "php bot.php", cronJob, false, false},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		job := api.CronJob{Schedule: must(ident.ParseCronExpr("* * * * *")), Command: tt.cron, Enabled: !tt.off}
		if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, job, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
		if strings.Contains(p.get(path).text(), "take jobs from it at the same time") {
			t.Errorf("%s: without a program", tt.name)
		}
		p.add(site, "queue", tt.program)
		page := p.get(path)
		if says := strings.Contains(page.text(), "This site also has a cron job that works on the queue."); says != tt.says || says && !strings.Contains(page.text(), tt.cron) {
			t.Errorf("%s: %s", tt.name, page.text())
		}
	}
	// One that is switched off does not do the work.
	off := newProgramsPanel(t)
	offSite, offPath := off.open("kind", "laravel")
	offJob := api.CronJob{Schedule: must(ident.ParseCronExpr("* * * * *")), Command: cronJob, Enabled: true}
	if _, _, err := off.Store.AddCronJob(t.Context(), offSite.ID, 0, offJob, "x", 0, off.time); err != nil {
		t.Fatal(err)
	}
	off.finish(store.JobSucceeded, "")
	if res := off.change(off.get(offPath+"?fill=queue"), offPath, "enabled", "-", "minutes", "0"); res.StatusCode != 422 || strings.Contains(res.text(), "disable the cron job") {
		t.Errorf("a form that switches it off: %d %s", res.StatusCode, res.text())
	}
	off.add(offSite, "queue", "php current/artisan queue:work")
	off.tell(func() { off.state[0].Enabled, off.state[0].State = false, api.ProgramOff })
	if page := off.get(offPath); strings.Contains(page.text(), "disable the cron job") {
		t.Errorf("a program that is switched off: %s", page.text())
	}
	// Whoever fills the form reads it before he adds one. If the program is not there, the cron job is needed.
	p := newProgramsPanel(t)
	site, path := p.open("kind", "laravel")
	job := api.CronJob{Schedule: must(ident.ParseCronExpr("* * * * *")), Command: cronJob, Enabled: true}
	if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, job, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	wantText(t, "the filled form", p.get(path+"?fill=queue"), "take jobs from it at the same time", "disable the cron job on the tab Cron ,", "delete it when its last run has ended")
	p.add(site, "queue", "php current/artisan queue:work")
	p.onServer()
	if page := p.get(path); strings.Contains(page.text(), "disable the cron job") {
		t.Errorf("without the program on the server: %s", page.text())
	}
}

// After a change that has failed, the question says what it does to apply all again. Without any change there is none.
func TestWhatItDoesToApplyAllProgramsAgain(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	p.add(site, "queue", "a")
	own := pageOf(site, "queue")
	p.confirmed(p.get(own), own, "command", "b")
	p.finish(store.JobFailed, "x")
	action := sitePath(site) + "/programs/apply"
	question := p.change(p.get(own), action)
	wantText(t, "not changed", question, "The program queue is changed and started. Command: b Until now: Command: a")
	if !question.inputs().Has(codeField) {
		t.Error("it starts something without a code")
	}
	p.tell(func() { p.state[0].Command = "b" })
	if res := p.change(p.get(own), action); res.StatusCode != 303 { // the server has all, and this only finishes what was cut off
		t.Errorf("changed, but not finished: %d %s", res.StatusCode, res.text())
	}
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func TestASiteCanHaveNoMorePrograms(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open("kind", "laravel")
	old := p.get(path)
	var all []api.ProgramStatus
	for i := range api.MaxPrograms {
		all = append(all, p.aProgram(fmt.Sprintf("p%d", i), "x"))
	}
	p.onServer(all...)
	page := p.get(path)
	wantText(t, "full", page, "This site has 10 programs, the most it can have.")
	if strings.Contains(page.body, `action="`+path+`"`) {
		t.Error("a form that nobody can use")
	}
	if page := p.get(path + "?fill=queue"); strings.Contains(page.body, `action="`+path+`"`) {
		t.Error("a filled form that nobody can use")
	}
	form := old.form(path)
	form.Set(programsVersionField, p.programsVersion(site))
	form.Set("name", "more")
	form.Set("command", "typed")
	res := p.submit(path, form)
	if res.StatusCode != 409 || len(p.programs(site).Programs) != 0 || res.form(path).Get("command") != "typed" {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

func TestProgramsOfASiteThatIsBeingDeleted(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "x")
	version := p.programsVersion(site)
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, site.Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	jobs, own := p.jobs(), pageOf(site, "queue")
	for _, tt := range [][]string{{path, "name", "bot", "command", "x", "minutes", "1"}, {own, "command", "y", "minutes", "1"}, {own + "/restart"}, {own + "/delete"}, {path + "/apply"}} {
		res := p.post(tt[0], append(tt[1:], "programs_version", version)...)
		if res.StatusCode != 409 || !strings.Contains(res.text(), "The site is being deleted, so nothing about it can be changed any more.") {
			t.Errorf("%s: %d %s", tt[0], res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("something was changed")
	}
}

// Only a site with PHP can have programs, so a site with some stays one, wherever they are listed.
func TestASiteWithProgramsKeepsItsKind(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	settings := sitePath(site) + "/settings"
	static := func() response { return p.change(p.get(settings), settings, "kind", "static") }
	const refusal = "This site has programs, which only sites with PHP can have. Delete them on the tab Programs first."
	p.onServer(p.aProgram("queue", "x"))
	if res := static(); res.StatusCode != 422 || res.errorAt("kind") != refusal {
		t.Errorf("only on the server: %d %q", res.StatusCode, res.errorAt("kind"))
	}
	p.onServer()
	question := static()
	if !question.isQuestion() {
		t.Fatalf("without any: %d %s", question.StatusCode, question.text())
	}
	// Between the look at the site and the change, another tab adds one.
	if _, err := p.Store.AddProgram(t.Context(), site.ID, 0, p.aProgram("queue", "x").Program, false, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	if res := static(); res.StatusCode != 422 || res.errorAt("kind") != refusal {
		t.Errorf("only in the panel: %d %q", res.StatusCode, res.errorAt("kind"))
	}
	// The other way round, the site becomes static while the form is open.
	other := p.activeSite("b.example", "kind", "php")
	page := p.get(sitePath(other) + "/programs")
	p.finish(store.JobSucceeded, "")
	if res := p.confirmed(p.get(sitePath(other)+"/settings"), sitePath(other)+"/settings", "kind", "static"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	if res := p.change(page, sitePath(other)+"/programs", "name", "queue", "command", "x"); res.StatusCode != 404 {
		t.Errorf("a static site: %d", res.StatusCode)
	}
}

// What a question says about programs depends on whether the site has any, also on the server alone.
func TestQuestionsNameTheProgramsOfASite(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	restore := func() string {
		t.Helper()
		programs, err := p.hasPrograms(t.Context(), site)
		if err != nil {
			t.Fatal(err)
		}
		return restoreQuestion(site, api.BackupRestore{Files: true}, siteBackup{BackupSnapshot: api.BackupSnapshot{ID: snapID, Time: p.time}}, hasRedis{}, programs)
	}
	deletion := func() string { return p.deletionOf(t.Context(), site) }
	const cutOff, goes = "- Cut off: what its programs do not finish within 30 seconds.", "Its programs go as well, and what they do not finish within 30 seconds is cut off."
	if strings.Contains(restore(), "Cut off") || strings.Contains(deletion(), "rograms") {
		t.Errorf("without any: %s\n%s", restore(), deletion())
	}
	p.onServer(p.aProgram("queue", "x"))
	if !strings.Contains(restore(), cutOff) || !strings.Contains(deletion(), goes) {
		t.Errorf("with one: %s\n%s", restore(), deletion())
	}
	p.tell(func() { p.silent = true })
	if !strings.Contains(restore(), cutOff) || !strings.Contains(deletion(), "Any programs that it has go as well") {
		t.Errorf("without an answer: %s\n%s", restore(), deletion())
	}
}

func TestTheProgramsOfASiteThatOnlyTheServerHas(t *testing.T) {
	p := newProgramsPanel(t)
	p.onServer(p.aProgram("queue", "x"))
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteStatus {
			return api.SiteState{Exists: true}, nil
		}
		return inner(op, req, progress)
	})
	// Without PHP, no tab could delete them.
	res := p.createSite("domain", "a.example", "kind", "static")
	if res.StatusCode != 422 || !strings.Contains(res.errorAt("kind"), "The server has this site already, with programs that run all the time") {
		t.Errorf("static: %d %q", res.StatusCode, res.errorAt("kind"))
	}
	res = p.createSite("domain", "a.example", "kind", "php")
	wantText(t, "the question", res, "Any programs that it has go on running, and the tab Programs offers to take them over.")
	p.onServer()
	if res := p.createSite("domain", "a.example", "kind", "static"); !res.isQuestion() || strings.Contains(res.text(), "Any programs") {
		t.Errorf("without any: %d %s", res.StatusCode, res.text())
	}
}

func TestANewBeginningNamesThePrograms(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	p.add(site, "queue", "x")
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
		}
		return inner(op, req, progress)
	})
	question := p.post(sitePath(site)+"/recreate", "version", fmt.Sprint(site.Version()))
	wantText(t, "the question", question, "The cron jobs, SSH keys and programs that the panel still lists")
	wantText(t, "a deletion", p.get(sitePath(site)+"/settings"), "with 0 cron jobs, 0 SSH keys and 1 program that are listed here.")
}

// Redis and programs share the questions that the agent answers at once.
func TestTheDashboardAsksOnlySoMuchAtOnce(t *testing.T) {
	p := newProgramsPanel(t)
	p.agentTimeout = time.Second // so that a busy machine makes no difference
	const sites = maxSiteQuestions - 4
	for i := range sites {
		site := p.activeSite(fmt.Sprintf("s%d.example", i), "kind", "php")
		if _, err := p.Store.AddRedis(t.Context(), site.ID, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 100}, false, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
		if _, err := p.Store.AddProgram(t.Context(), site.ID, 0, p.aProgram("queue", "x").Program, false, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	var now, most atomic.Int32
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op != api.OpRedisStatus && op != api.OpProgramsStatus {
			return inner(op, req, progress)
		}
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(2 * p.agentTimeout)
		now.Add(-1)
		return api.ProgramsStatus{}, nil
	})
	began := time.Now()
	home := p.get("/")
	if took := time.Since(began); took > 5*p.agentTimeout/2 { // each further turn would take as long again
		t.Errorf("the dashboard has taken %s", took)
	}
	if n := most.Load(); n != maxSiteQuestions {
		t.Errorf("%d questions at once, want %d", n, maxSiteQuestions)
	}
	for i := range sites {
		if !strings.Contains(home.text(), fmt.Sprintf("the programs of s%d.example", i)) {
			t.Errorf("nothing is said about site %d", i)
		}
	}
}

// Whoever restarts the server has to know that it can take longer.
func TestTheQuestionOfARestartNamesPrograms(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example", "kind", "php")
	const says = "Programs of sites that run all the time may first finish what they are doing, for up to 10 minutes."
	if res := p.post("/server/reboot", "boot", "one"); !res.isQuestion() || strings.Contains(res.text(), says) {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	program := api.Program{Name: programName("queue"), Command: "x", StopMinutes: 1, Enabled: true}
	if _, err := p.Store.AddProgram(t.Context(), site.ID, 0, program, false, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	wantText(t, "the question", p.post("/server/reboot", "boot", "one"), says)
}

// What the code confirms has to say that work is lost. What the program does counts for that, and not
// whether it is switched on.
func TestTheQuestionOfADeletionFollowsTheServer(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(one *api.ProgramStatus, now time.Time)
		says   []string
		lost   bool
	}{
		"it runs": {func(*api.ProgramStatus, time.Time) {}, []string{"It has 30 seconds to finish what it is doing. What takes longer is cut off."}, true},
		"it is switched off and finishes its work": {func(one *api.ProgramStatus, now time.Time) {
			one.Enabled, one.State, one.Since, one.StopMinutes, one.Until = false, api.ProgramFinishing, now.Add(-time.Minute), 180, now.Add(9*time.Minute)
		}, []string{"It still finishes its work, for which it has time until UNTIL. A deletion cuts that off after 30 seconds. If that must not happen, delete it once it is off.", "It is switched off."}, true},
		"it finishes its work, and nobody knows until when": {func(one *api.ProgramStatus, _ time.Time) { one.Enabled, one.State = false, api.ProgramFinishing },
			[]string{"It still finishes its work. A deletion cuts that off after 30 seconds."}, true},
		"it finishes its work before it starts again": {func(one *api.ProgramStatus, _ time.Time) { one.State = api.ProgramFinishing },
			[]string{"If that must not happen, switch it off first, and delete it once it is off."}, true},
		"its last change was not finished": {func(one *api.ProgramStatus, _ time.Time) { one.Unfinished = true },
			[]string{"Command: of-the-server Time to finish its work: 10 minutes. The last change of this program was not finished. It can still run as it did before that"}, true},
		"it is broken": {func(one *api.ProgramStatus, _ time.Time) { one.State = api.ProgramBroken }, []string{"It has 30 seconds"}, true},
		"it is off":    {func(one *api.ProgramStatus, _ time.Time) { one.Enabled, one.State = false, api.ProgramOff }, []string{"It is switched off."}, false},
	} {
		p := newProgramsPanel(t)
		site, _ := p.open()
		p.add(site, "queue", "of-the-panel")
		p.tell(func() {
			tt.change(&p.state[0], p.time)
			p.state[0].Command = "of-the-server"
		})
		own := pageOf(site, "queue")
		question := p.change(p.get(own), own+"/delete")
		wantText(t, name, question, append(untilIn(tt.says, p.state[0]), "Command: of-the-server", "The panel has other settings for this program than the server: Command: of-the-panel")...)
		if strings.Contains(question.text(), "does not run") || strings.Contains(question.text(), "cut") != tt.lost {
			t.Errorf("%s: %s", name, question.text())
		}
		if res := p.confirm(question); res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", name, res.StatusCode, res.text())
		}
		job, _ := p.lastRequest()
		p.wantAudit(fmt.Sprintf("admin | programs.apply | a.example program queue deleted: of-the-server (in the panel: of-the-panel) | %s | queued as job %d", clientIP, job.ID))
	}
	// A restart is about what runs as well.
	p := newProgramsPanel(t)
	site, _ := p.open()
	p.add(site, "queue", "same")
	own := pageOf(site, "queue")
	for _, tt := range []struct{ server, says string }{{"same", "same"}, {"other", "other (in the panel: same)"}} {
		p.tell(func() { p.state[0].Command = tt.server })
		if res := p.agree(p.change(p.get(own), own+"/restart")); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		jobs, err := p.Store.RecentJobs(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		p.wantAudit(fmt.Sprintf("admin | programs.restart | a.example program queue restarted: %s | %s | queued as job %d", tt.says, clientIP, jobs[0].ID))
		p.finish(store.JobSucceeded, "")
	}
}

// Whoever saves only the minutes changes only those, whatever the panel has listed. And whatever starts a
// command that does not run now has to be confirmed, also if somebody has done that before.
func TestNothingStartsWithoutACode(t *testing.T) {
	const listed = "of-the-panel"
	for name, tt := range map[string]struct {
		change  func(one *api.ProgramStatus)
		missing bool
		want    api.Program // after the minutes were changed
		code    bool        // for the minutes
		all     bool        // for all of them
	}{
		"as listed":        {func(*api.ProgramStatus) {}, false, api.Program{Command: listed, Enabled: true}, false, false},
		"another command":  {func(one *api.ProgramStatus) { one.Command = "other" }, false, api.Program{Command: "other", Enabled: true}, false, true},
		"other minutes":    {func(one *api.ProgramStatus) { one.StopMinutes = 99 }, false, api.Program{Command: listed, Enabled: true}, false, false},
		"switched off":     {func(one *api.ProgramStatus) { one.Enabled, one.State = false, api.ProgramOff }, false, api.Program{Command: listed}, false, true},
		"off with another": {func(one *api.ProgramStatus) { one.Command, one.Enabled, one.State = "other", false, api.ProgramOff }, false, api.Program{Command: "other"}, false, true},
		"not there":        {nil, true, api.Program{Command: listed, Enabled: true}, true, true},
		"stopped":          {func(one *api.ProgramStatus) { one.State = api.ProgramOff }, false, api.Program{Command: listed, Enabled: true}, true, true},
		"not finished":     {func(one *api.ProgramStatus) { one.Unfinished = true }, false, api.Program{Command: listed, Enabled: true}, true, true},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", listed)
		if tt.missing {
			p.onServer()
		} else {
			p.tell(func() { tt.change(&p.state[0]) })
		}
		res := p.post(path+"/apply", "programs_version", p.programsVersion(site))
		if res.inputs().Has(codeField) != tt.all || !tt.all && !res.isQuestion() && res.StatusCode != 303 {
			t.Errorf("%s: all of them: %d %s", name, res.StatusCode, res.text())
		} else if !tt.all {
			if res.isQuestion() {
				p.agree(res)
			}
			p.finish(store.JobSucceeded, "")
		} else {
			wantText(t, name+": all of them", res, "started", "Command: "+listed)
		}
		own := pageOf(site, "queue")
		res = p.change(p.get(own), own, "minutes", "7")
		if res.isQuestion() != tt.code {
			t.Errorf("%s: a question: %t", name, !tt.code)
			continue
		}
		if tt.code {
			res = p.confirm(res)
		}
		if res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", name, res.StatusCode, res.text())
		}
		tt.want.Name, tt.want.StopMinutes = programName("queue"), 7
		if _, req := p.lastRequest(); len(req.Programs) != 1 || req.Programs[0] != tt.want {
			t.Errorf("%s: %+v, want %+v", name, req.Programs, tt.want)
		}
		if got := p.programs(site).Programs; len(got) != 1 || got[0] != tt.want {
			t.Errorf("%s: listed %+v", name, got)
		}
	}
}

// The server says that it has the new settings, but its last change was cut off, and the change of another
// program has succeeded since.
func TestAChangeThatWasNotFinishedIsSaidEverywhere(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php new")
	own := pageOf(site, "queue")
	places := func() map[string]response {
		return map[string]response{"the tab": p.get(path), "its page": p.get(own), "the overview": p.get(sitePath(site) + "/server"), "the dashboard": p.get("/")}
	}
	const says = "not finished"
	for place, page := range places() {
		if strings.Contains(page.text(), says) || strings.Contains(page.text(), "not completely changed") {
			t.Errorf("%s: %s", place, page.text())
		}
	}
	version := p.programsVersion(site)
	p.tell(func() { p.state[0].Unfinished = true })
	if p.programsVersion(site) == version {
		t.Error("a form from before can be sent")
	}
	for place, page := range places() {
		want := []string{"Change not finished", "The last change of this program was not finished.", "Apply all programs again"}
		if place == "the overview" || place == "the dashboard" {
			want = []string{"The program queue was not completely changed", "It can still run as it did before that. The tab Programs can apply it again."}
		}
		wantText(t, place, page, want...)
	}
	wantText(t, "to apply all", p.change(p.get(path), path+"/apply"), "The program queue is started again, which finishes its last change. Command: php new")
	p.tell(func() { p.state[0].Enabled = false })
	if _, err := p.Store.ChangeProgram(t.Context(), site.ID, p.programs(site).Version(), p.state[0].Program, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	question := p.change(p.get(path), path+"/apply")
	wantText(t, "switched off", question, "The program queue is stopped, which finishes its last change.")
	if res := p.agree(question); res.StatusCode != 303 {
		t.Errorf("to stop it needs a code: %d", res.StatusCode)
	}
}

// Somebody restores a backup with programs on the server, or a new panel takes the site over. Then the
// panel lists none.
func TestProgramsOfASiteWithoutAnyInThePanel(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	broken := p.aProgram("queue", "x")
	broken.State = api.ProgramBroken
	names := names("queue")
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{{Domain: site.Spec.Domain, Programs: names}}}, nil
		}
		return inner(op, req, progress)
	})
	p.onServer(broken)
	overview := p.get(sitePath(site) + "/server")
	wantText(t, "the overview", overview, "Changed", "The program queue is only on the server.", "The program queue is broken.")
	home := p.get("/")
	wantText(t, "the dashboard", home, "a.example: The program queue is only on the server", "The tab Programs can take it over or delete it.")
	if !strings.Contains(home.body, `href="`+path+`"`) {
		t.Error("the dashboard does not lead to the tab")
	}
	// Once the panel lists some, it asks about them itself.
	p.onServer()
	names = nil
	p.add(site, "bot", "y")
	names = programNames("bot", "queue")
	p.onServer(p.aProgram("bot", "y"), p.aProgram("queue", "x"))
	home = p.get("/")
	if n := strings.Count(home.text(), "The program queue is only on the server"); n != 2 || strings.Contains(home.text(), "programs are only on the server") { // the title is also in the link
		t.Errorf("said %d times: %s", n, home.text())
	}
	if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), nil, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	if home := p.get("/"); strings.Contains(home.text(), "only on the server") {
		t.Errorf("while the site changes: %s", home.text())
	}
	// Without an answer the server can have some, whatever the panel lists.
	other := newProgramsPanel(t)
	site, _ = other.open()
	if overview := other.get(sitePath(site) + "/server"); strings.Contains(overview.text(), "rograms") {
		t.Errorf("with none: %s", overview.text())
	}
	other.tell(func() { other.silent = true })
	wantText(t, "without an answer", other.get(sitePath(site)+"/server"), "with a warning", "It is not known right now how the programs of this site are.")
}

func programNames(list ...string) []ident.ProgramName { return names(list...) }

// While a job changes or restores the site, and until its settings from the backup are there, its programs
// can be anything.
func TestProgramsOfASiteWhoseJobRuns(t *testing.T) {
	for name, begin := range map[string]func(p *programsPanel, site store.Site) error{
		"a change": func(p *programsPanel, site store.Site) error {
			_, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), nil, "x", 0, p.time)
			return err
		},
		"a restore": func(p *programsPanel, site store.Site) error {
			_, err := p.Store.RestoreSite(t.Context(), site.ID, site.Version(), api.SiteRestore{Site: site.Spec.Domain, Place: api.BackupLocal, Snapshot: snapID}, "x", 0, p.time)
			return err
		},
		"a restore that has ended": func(p *programsPanel, site store.Site) error {
			_, err := p.Store.RestoreSite(t.Context(), site.ID, site.Version(), api.SiteRestore{Site: site.Spec.Domain, Place: api.BackupLocal, Snapshot: snapID}, "x", 0, p.time)
			if err == nil {
				p.finish(store.JobFailed, "x")
			}
			return err
		},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "x")
		p.add(site, "bot", "x")
		found := p.aProgram("found", "x")
		bot := p.aProgram("bot", "other")
		broken := p.aProgram("found", "x")
		broken.State = api.ProgramBroken
		p.onServer(bot, found)
		wantText(t, name+", before", p.get("/"), "The program queue is not on the server")
		if err := begin(p, site); err != nil {
			t.Fatal(err)
		}
		p.onServer(bot, broken)
		for what, page := range map[string]response{"the tab": p.get(path), "the overview": p.get(sitePath(site) + "/server"), "the dashboard": p.get("/"), "a page": p.get(pageOf(site, "queue"))} {
			for _, text := range []string{"not on the server", "nly on the server", "other settings", "Apply all programs again"} {
				if strings.Contains(page.text(), text) {
					t.Errorf("%s: %s says %q", name, what, text)
				}
			}
			if what == "the dashboard" && name != "a restore that has ended" && strings.Contains(page.text(), "is broken") {
				t.Errorf("%s: the dashboard speaks of its programs", name)
			}
		}
	}
}

// The button is for what the server would do.
func TestARestartFollowsTheServer(t *testing.T) {
	for _, onServer := range []bool{true, false} {
		p := newProgramsPanel(t)
		site, _ := p.open()
		p.add(site, "queue", "x")
		program := p.state[0].Program
		program.Enabled = !onServer
		if _, err := p.Store.ChangeProgram(t.Context(), site.ID, p.programs(site).Version(), program, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
		p.tell(func() {
			if p.state[0].Enabled = onServer; !onServer {
				p.state[0].State = api.ProgramOff
			}
		})
		own := pageOf(site, "queue")
		if button := strings.Contains(p.get(own).body, own+"/restart"); button != onServer {
			t.Errorf("switched on there: %t, a button: %t", onServer, button)
		}
		if res := p.post(own+"/restart", "programs_version", p.programsVersion(site)); res.isQuestion() != onServer {
			t.Errorf("switched on there: %t, restarted: %d", onServer, res.StatusCode)
		}
	}
}

// Another tab can be faster. That is no reason for an error page.
func TestAnotherTabChangesTheProgramsInBetween(t *testing.T) {
	// The panel lists ten, one of which the server lacks. So the server can have another one.
	p := newProgramsPanel(t)
	site, _ := p.open()
	for i := range api.MaxPrograms {
		p.add(site, fmt.Sprintf("p%d", i), "x")
	}
	p.onServer(append(slices.Clone(p.state[1:]), p.aProgram("found", "x"))...)
	own := pageOf(site, "found")
	res := p.change(p.get(own), own)
	if res.StatusCode != 409 || !strings.Contains(res.text(), "The panel lists 10 programs of this site, the most it can have, so nothing was done.") {
		t.Errorf("one more: %d %s", res.StatusCode, res.text())
	}

	// The site becomes one without PHP after the handler has looked at it.
	p = newProgramsPanel(t)
	site, path := p.open()
	question := p.change(p.get(path), path, "name", "queue", "command", "x")
	inner, asked := p.agent, new(atomic.Int32) // two requests can be answered at the same time
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpProgramsStatus {
			if asked.Add(1) == 2 { // once for the question, and once for the change
				if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Kind, spec.PHP = api.KindStatic, nil }, "x", 0, p.time); err != nil {
					t.Error(err)
				}
			}
		}
		return inner(op, req, progress)
	})
	if res := p.confirm(question); res.StatusCode != 404 || !strings.Contains(res.text(), "This site does not run PHP.") {
		t.Errorf("without PHP: %d %s", res.StatusCode, res.text())
	}
}

// What a failed deletion has left counts for the questions as well, also if the server lists it no more.
func TestQuestionsNameAProgramThatStillGoes(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	p.add(site, "queue", "x")
	own := pageOf(site, "queue")
	p.confirmed(p.get(own), own+"/delete")
	p.finish(store.JobFailed, "x")
	p.onServer()
	if has, err := p.hasPrograms(t.Context(), site); err != nil || !has.some {
		t.Errorf("%+v, %v", has, err)
	}
	if text := p.deletionOf(t.Context(), site); !strings.Contains(text, "Its programs go as well") {
		t.Errorf("the deletion of the site: %s", text)
	}
}

// noticesOf returns the colour of each warning on the dashboard, by its title.
func noticesOf(home response) map[string]string {
	kinds := map[string]string{}
	for n := range home.nodes() {
		if class := attr(n, "class"); strings.Contains(class, " notice") {
			var b strings.Builder
			for child := range n.Descendants() {
				if child.Data == "strong" && child.FirstChild != nil {
					b.WriteString(child.FirstChild.Data)
				}
			}
			kinds[b.String()] = strings.Fields(class)[1]
		}
	}
	return kinds
}

// A site can have ten programs, and other warnings come after them.
func TestTheDashboardHasOneWarningForAllProgramsOfASite(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	for _, name := range []string{"a", "b", "c", "d", "e", "off"} {
		p.add(site, name, "x")
	}
	own := pageOf(site, "off")
	p.change(p.get(own), own, "enabled", "-")
	p.done()
	p.tell(func() {
		p.state[0].State, p.state[1].State, p.state[2].State = api.ProgramBroken, api.ProgramBroken, api.ProgramOff
		p.state = p.state[:3]
	})
	home := p.get("/")
	wantText(t, "the dashboard", home, "a.example: 2 programs are broken", "These are a and b. They end with an error right after each start",
		"a.example: The program c does not run", "a.example: 2 programs are not on the server", "These are d and e.",
		"a.example: The program off is not on the server", "The panel lists it, but it is switched off.")
	kinds, about := noticesOf(home), 0
	for title := range kinds {
		if strings.HasPrefix(title, "a.example: ") {
			about++
		}
	}
	for title, want := range map[string]string{"a.example: 2 programs are broken": "alert-danger", "a.example: 2 programs are not on the server": "alert-danger", "a.example: The program off is not on the server": "alert-warning"} {
		if kinds[title] != want {
			t.Errorf("%s: %q, want %s", title, kinds[title], want)
		}
	}
	if about != 4 {
		t.Errorf("%d warnings about one site", about)
	}
	if !strings.Contains(home.body, `href="`+path+`"`) || !strings.Contains(home.body, `href="`+pageOf(site, "c")+`"`) {
		t.Error("the warnings do not lead to the programs")
	}
}

func TestTheQuestionForAProgramThatIsSwitchedOff(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	question := p.change(p.get(path), path, "name", "queue", "command", "x", "enabled", "-")
	wantText(t, "a new one", question, "This adds the program queue to a.example. Once it is switched on, it runs all the time as the user "+site.Spec.User.String(), "It is switched off.")
}

// What a code confirms names everything that starts, with its command, whatever else is different.
func TestTheQuestionForAllProgramsNamesWhatStarts(t *testing.T) {
	stopped := func(one *api.ProgramStatus) { one.State = api.ProgramOff }
	for name, tt := range map[string]struct {
		change   func(one *api.ProgramStatus)
		disabled bool // the site
		says     string
	}{
		"stopped":                   {stopped, false, "The program bbb is started. It does not run now. Command: run-bbb"},
		"stopped, other minutes":    {func(one *api.ProgramStatus) { stopped(one); one.StopMinutes = 99 }, false, "The program bbb is changed and started. Command: run-bbb Time to finish its work: 10 minutes. Until now: Time to finish its work: 99 minutes. It does not run."},
		"switched off":              {func(one *api.ProgramStatus) { stopped(one); one.Enabled = false }, false, "The program bbb is changed and started. Command: run-bbb It is switched on. Until now: It is switched off."},
		"not finished":              {func(one *api.ProgramStatus) { one.Unfinished = true }, false, "The program bbb is started again, which finishes its last change. Command: run-bbb"},
		"not finished and changed":  {func(one *api.ProgramStatus) { one.Unfinished, one.Command = true, "x" }, false, "The program bbb is changed and started. Command: run-bbb Until now: Command: x The last change of this program was not finished."},
		"disabled, switched off":    {func(one *api.ProgramStatus) { stopped(one); one.Enabled = false }, true, "The program bbb is changed. It starts once the site is enabled. Command: run-bbb It is switched on. Until now: It is switched off."},
		"disabled, another command": {func(one *api.ProgramStatus) { stopped(one); one.Command = "x" }, true, "The program bbb is changed. It starts once the site is enabled. Command: run-bbb Until now: Command: x"},
		"disabled, not finished":    {func(one *api.ProgramStatus) { one.Unfinished = true }, true, "The program bbb is stopped, which finishes its last change. It starts once the site is enabled. Command: run-bbb"},
		"disabled, not there":       {nil, true, "The program bbb is set up. It starts once the site is enabled. Command: run-bbb"},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "aaa", "run-aaa")
		p.add(site, "bbb", "run-bbb")
		if tt.disabled {
			p.disable(site)
		}
		p.tell(func() {
			p.state[0].StopMinutes = 33
			if tt.disabled {
				p.state[0].State = api.ProgramOff
			}
			if tt.change == nil {
				p.state = p.state[:1]
				return
			}
			tt.change(&p.state[1])
		})
		const minutes = "The program aaa is changed. Time to finish its work: 10 minutes. Until now: Time to finish its work: 33 minutes. The program bbb"
		question := p.change(p.get(path), path+"/apply")
		if wantText(t, name, question, tt.says, minutes); !question.isQuestion() || tt.disabled && strings.Contains(question.text(), "started") {
			t.Errorf("%s: %s", name, question.text())
		}
	}
}

// disable switches a site off, and the server has done that.
func (p *programsPanel) disable(site store.Site) {
	p.t.Helper()
	if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "x", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
}

// Nothing starts in a disabled site, so no question says so, and what starts nothing needs no code.
func TestQuestionsAboutProgramsOfADisabledSite(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php worker")
	p.disable(site)
	p.tell(func() { p.state[0].State = api.ProgramOff })
	own := pageOf(site, "queue")
	user := "runs all the time as the user " + site.Spec.User.String()
	wantText(t, "a new one", p.change(p.get(path), path, "name", "bot", "command", "x"), "The site is disabled. Once it is enabled, the program "+user+", who can change all files")
	wantText(t, "a new one that is off", p.change(p.get(path), path, "name", "bot", "command", "x", "enabled", "-"), "Once it is switched on and the site is enabled, it "+user)
	question := p.change(p.get(own), own, "command", "php other")
	if wantText(t, "another command", question, "This changes the program queue of a.example. The site is disabled. Once it is enabled, the program "+user); strings.Contains(question.text(), "It runs") {
		t.Errorf("another command: %s", question.text())
	}
	p.tell(func() { p.state[0].Unfinished = true })
	question = p.change(p.get(own), own, "minutes", "8")
	if wantText(t, "not finished", question, "This finishes the last change of the program queue of a.example.", "Until now: Command: php worker Time to finish its work: 10 minutes. The last change of this program was not finished."); strings.Contains(question.text(), "starts") {
		t.Errorf("not finished: %s", question.text())
	}
	p.tell(func() { p.state[0].Unfinished = false })
	if res := p.change(p.get(own), own, "minutes", "7"); res.StatusCode != 303 {
		t.Errorf("another time needs a code: %d %s", res.StatusCode, res.text())
	}
}

// The time on the page is that of the server. It does not follow from the minutes, which can have changed since
// the program was asked to end.
func TestAnotherTimeDoesNotMoveTheEndOfAProgram(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php worker")
	own, end := pageOf(site, "queue"), p.time.Add(9*time.Minute)
	p.tell(func() {
		p.state[0].State, p.state[0].Since, p.state[0].Until = api.ProgramFinishing, p.time.Add(-time.Minute), end
	})
	for _, minutes := range []string{"180", "1"} {
		if res := p.change(p.get(own), own, "minutes", minutes); res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", minutes, res.StatusCode, res.text())
		}
		p.done()
		for _, address := range []string{path, own, path + "/states", own + "/log"} {
			wantText(t, minutes+": "+address, p.get(address), ", until "+shownTime(end)+" at the latest")
		}
		wantText(t, minutes+": the question", p.change(p.get(own), own+"/delete"), "for which it has time until "+shownTime(end)+".", "Time to finish its work: "+counted(must(strconv.Atoi(minutes)), "minute"))
	}
}

// A restore stops the programs, and starts them again. Nobody has done anything, and nobody has to.
func TestARestoreIsNoTroubleOfAProgram(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php worker")
	own, state := pageOf(site, "queue"), api.SiteComplete
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{{Domain: site.Spec.Domain, State: state}}}, nil
		}
		return inner(op, req, progress)
	})
	trouble := func() bool { return strings.Contains(p.get("/").text(), "The program queue does not run") }
	p.tell(func() { p.state[0].State = api.ProgramOff })
	if !trouble() {
		t.Error("a program that somebody has stopped is no trouble")
	}
	for _, state = range []string{api.SiteBusy, api.SiteRestoring} {
		if trouble() {
			t.Errorf("%s: %s", state, p.get("/").text())
		}
	}
	state = api.SiteComplete // the agent has not begun yet to change the site, but has stopped its programs
	p.tell(func() { p.state[0].Restoring = true })
	if trouble() {
		t.Errorf("restoring: %s", p.get("/").text())
	}
	for _, address := range []string{path, own} {
		page := p.get(address)
		wantText(t, address, page, "Stopped for a restore", "It starts again by itself once the restore of the site has ended or was undone.", "The site is being restored, or a restore of it was cut off.")
		if strings.Contains(page.text(), "Somebody may have stopped it") || strings.Contains(page.body, "alert-danger") || !strings.Contains(page.body, `hx-get="`+path+`/states`) || len(page.form(address)) > 0 {
			t.Errorf("%s: %s", address, page.body)
		}
	}
	jobs := p.jobs()
	if res := p.post(own+"/restart", "programs_version", p.programsVersion(site)); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("a restart, which the agent would refuse: %d", res.StatusCode)
	}
	if states := p.get(path + "/states"); states.StatusCode != 200 {
		t.Errorf("the page stops asking: %d", states.StatusCode)
	}
	// One that is off stays that.
	p.tell(func() { p.state[0].Enabled = false })
	wantText(t, "switched off", p.get(path+"/states"), "Off")
}

// The records of the programs of a site cannot be read. That is not the same as none.
func TestTheDashboardSaysThatProgramsAreNotKnown(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	unknown := false
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{{Domain: site.Spec.Domain, ProgramsUnknown: unknown}}}, nil
		}
		return inner(op, req, progress)
	})
	const says = "the programs of a.example"
	if home := p.get("/"); strings.Contains(home.text(), says) {
		t.Errorf("a site without any: %s", home.text())
	}
	unknown = true
	wantText(t, "the dashboard", p.get("/"), says)
}

// While a change is on its way, the pages show what the panel wants, and not what is about to go.
func TestAChangeOnItsWayIsShown(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.add(site, "queue", "php before")
	own := pageOf(site, "queue")
	p.confirmed(p.get(own), own, "command", "php after")
	for _, address := range []string{path, own} {
		if page := p.get(address); !strings.Contains(page.text(), "php after") || strings.Contains(page.text(), "php before") {
			t.Errorf("%s: %s", address, page.text())
		}
	}
	p.finish(store.JobFailed, "x")
	wantText(t, "once it has failed", p.get(own), "Program queue php before")
}
