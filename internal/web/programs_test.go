package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
			return api.ProgramOutput{ProgramStatus: p.state[i], Output: p.output}, nil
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
		wantText(t, "empty", page, "This site has no programs.", "Programs run as "+site.Spec.User.String()+" in /var/www/a.example . php is PHP 8.4", "Add a program")
		if form := page.form(path); form.Get("name") != "" || form.Get("minutes") != "10" || form.Get("enabled") != "on" {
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
		if !strings.Contains(page.body, fmt.Sprintf(`hx-get="%s/wait?job=%d"`, path, job.ID)) || strings.Contains(page.text(), "ot on the server") || strings.Contains(page.body, path+"/apply") {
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
	wantText(t, "the list", page, "queue", "php worker.php <all>", "bot", "State Running since 20 Dec 2026, ", "Memory in use 50.0 MB")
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
	res = p.change(p.get(own), own+"/restart")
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
		{path, "bot", "a\tb", "10", "command", `Invalid command "a\tb": use one line without tabs or other control characters.`},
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
		wantText(t, address, res, "It is therefore not known how the programs of this site are, and they cannot be changed.", "queue")
		for _, text := range []string{"Running", "ot on the server", "State"} {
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
	const differs = "The server has other settings for this program than the panel: Command: php ⟨U+202E⟩before Time to finish its work: 60 minutes. It is switched off."
	wantText(t, "the tab", p.get(path), "The programs on the server are not as the panel lists them.", "Apply all programs again", differs,
		"To apply all programs again does this: The program bot is changed. Command: php bot Time to finish its work: 10 minutes. It is switched on. Until now: Command: php ⟨U+202E⟩before Time to finish its work: 60 minutes. It is switched off. The program lost is set up and started. Command: php lost",
		"lost php lost State Not on the server")
	wantText(t, "its page", p.get(pageOf(site, "bot")), differs, "Whatever is saved here gives it the settings below.", "Apply all programs again")
	wantText(t, "the missing one", p.get(pageOf(site, "lost")), "State Not on the server", "There is none, because the server does not have this program.")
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
	for _, page := range []response{p.get(path), overview(), p.get("/")} {
		if strings.Contains(page.text(), "other settings") {
			t.Errorf("a difference while a job waits: %s", page.text())
		}
	}
	p.done()
	wantText(t, "the tab after that", p.get(path), differs, "State Not on the server")

	// The question of a change says what runs now.
	own = pageOf(site, "bot")
	question := p.change(p.get(own), own, "command", "php new")
	wantText(t, "the question", question, "From then on: Command: php new", "Until now: Command: php ⟨U+202E⟩before Time to finish its work: 60 minutes. It is switched off")

	if res := p.change(p.get(path), path+"/apply"); res.StatusCode != 303 {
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
	if home := p.get("/"); strings.Contains(home.text(), "The program") {
		t.Errorf("a missing site: %s", home.text())
	}
}

func TestProgramsThatOnlyTheServerHas(t *testing.T) {
	p := newProgramsPanel(t)
	site, path := p.open()
	p.onServer(p.aProgram("queue", "php found.php"))
	page := p.get(path)
	wantText(t, "the tab", page, "The panel knows no programs of this site, but the server has some, see below.", "Only on the server", "php found.php")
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
		wantText(t, "the tab", p.get(path), "Delete the program queue of a.example: this job", "the disk is full", "The program queue is deleted with its log.")
		res := p.change(p.get(path), path, "name", "queue", "command", "php new")
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt("name"), "The program with this name was to be deleted") {
			t.Errorf("the name is free: %d %q", res.StatusCode, res.errorAt("name"))
		}
		if res := p.post(own, "programs_version", p.programsVersion(site), "command", "php other", "minutes", "1", "enabled", "on"); res.StatusCode != 409 {
			t.Errorf("taken over nevertheless: %d %s", res.StatusCode, res.text())
		}
		// Nobody has to repair what is to go, and nobody is sent to a page that is not there.
		p.tell(func() { p.state[0].State = api.ProgramBroken })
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
		"runs":                    {func(*api.ProgramStatus, time.Time) {}, []string{"State Running since 20 Dec 2026,"}, "", false, true},
		"runs since a moment ago": {func(one *api.ProgramStatus, now time.Time) { one.Since = now.Add(-time.Minute) }, []string{"State Running since 23 Dec 2026,"}, "", true, true},
		"runs after crashes": {func(one *api.ProgramStatus, now time.Time) {
			one.Crashes, one.LastEnd = 2, failed(now.Add(-80*time.Hour), 137, 0)
		}, []string{"Running", "Ended with an error 2 times", "Last end 20 Dec 2026,", ", exit code 137"}, "", false, true},
		"runs after one crash": {func(one *api.ProgramStatus, now time.Time) {
			one.Crashes, one.LastEnd = 1, failed(now.Add(-80*time.Hour), 0, 9)
		}, []string{"Ended with an error Once", "ended by SIGKILL, which happens when it takes too much memory"}, "", false, true},
		"finishes": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Since, one.StopMinutes = api.ProgramFinishing, now.Add(-time.Minute), 180
		}, []string{"State Finishing its work since", "until 23 Dec 2026, 13:0", "at the latest", "After that, it starts again."}, "", true, true},
		"finishes for good": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Since, one.Enabled = api.ProgramFinishing, now.Add(-time.Minute), false
		}, []string{"Finishing its work", "After that, it stays off."}, "", true, false},
		"waits for something": {func(one *api.ProgramStatus, _ time.Time) { one.State, one.MemoryBytes = api.ProgramWaits, 0 }, []string{"State About to start"}, "", true, true},
		"has ended": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.LastEnd = api.ProgramWaits, failed(now, 0, 0)
		}, []string{"State Starts again in a moment", ", without an error", "It has ended by itself.", "the pauses in between grow to a minute"}, "", true, true},
		"has failed": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Crashes, one.LastEnd = api.ProgramWaits, 1, failed(now, 127, 0)
		}, []string{"Starts again in a moment", "exit code 127 (command not found)", "It has ended with an error, and is started again after a pause."}, "", true, true},
		"is broken": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Crashes, one.LastEnd = api.ProgramBroken, 7, failed(now, 1, 0)
		}, []string{"State Broken", "7 times since", "It ends with an error right after each start, or the server cannot start it"}, "The program queue is broken", true, true},
		"is broken by a signal": {func(one *api.ProgramStatus, now time.Time) {
			one.State, one.Crashes, one.LastEnd = api.ProgramBroken, 3, failed(now, 0, 11)
		}, []string{"Broken", "ended by SIGSEGV"}, "The last end was with SIGSEGV.", true, true},
		"is off":      {func(one *api.ProgramStatus, _ time.Time) { one.State, one.Enabled = api.ProgramOff, false }, []string{"State Off since"}, "", false, false},
		"was stopped": {func(one *api.ProgramStatus, _ time.Time) { one.State = api.ProgramOff }, []string{"State Does not run", "Nothing starts it by itself any more."}, "", false, true},
	} {
		p := newProgramsPanel(t)
		site, path := p.open()
		p.add(site, "queue", "php worker")
		own := pageOf(site, "queue")
		one := p.state[0]
		tt.change(&one, p.time)
		p.onServer(one)
		if one.Enabled != p.programs(site).Programs[0].Enabled || one.StopMinutes != 10 { // the panel wants it like that
			program := one.Program
			if _, err := p.Store.ChangeProgram(t.Context(), site.ID, p.programs(site).Version(), program, "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
		}
		for _, address := range []string{path, own} {
			page := p.get(address)
			wantText(t, name, page, tt.says...)
			if asks := strings.Contains(page.body, `hx-get="`+path+`/states"`); asks != tt.asks {
				t.Errorf("%s: %s asks again: %t", name, address, asks)
			}
		}
		if restart := strings.Contains(p.get(own).body, own+"/restart"); restart != tt.restart {
			t.Errorf("%s: a button to restart it: %t", name, restart)
		}
		if res := p.post(own+"/restart", "programs_version", p.programsVersion(site)); (res.StatusCode == 303) != tt.restart {
			t.Errorf("%s: restarted: %d", name, res.StatusCode)
		} else if tt.restart {
			p.finish(store.JobSucceeded, "")
		}
		for _, page := range []response{p.get(sitePath(site) + "/server"), p.get("/")} {
			if !strings.Contains(page.text(), tt.warning) || strings.Contains(page.text(), "is broken") != (tt.warning != "") {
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
	wantText(t, "the tab", page, "The site is disabled, so its programs do not run.", "State Off")
	// Then it has less time than its own.
	p.tell(func() {
		p.state[0].State, p.state[0].Since = api.ProgramFinishing, p.time.Truncate(time.Minute).Add(-45*time.Second)
	})
	wantText(t, "while it ends", p.get(path), "until "+p.time.Truncate(time.Minute).Add(-time.Minute).Format("2 Jan 2006, 15:04 UTC")+" at the latest", "After that, it stays off.")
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
		"nothing":    {"", "The log is empty.", ""},
		"a page":     {"</pre><script>alert(1)</script>\n", "&lt;/pre&gt;&lt;script&gt;alert(1)&lt;/script&gt;", "<script>alert"},
		"an escape":  {"\x1b[2J\x07\x00 \xff\xfe \u202eevil\n", "␛[2J␇␀ �� ⟨U&#43;202E⟩evil", "\x1b"},
		"half lines": {"one\ntwo", "2 lines", ""},
		"too much":   {strings.Repeat("x", 100) + "\n" + strings.Repeat("0123456789abcde\n", api.ProgramOutputLimit/16), "Older lines were left out", "xxx"},
		"one line":   {strings.Repeat("<", api.ProgramOutputLimit+5), "Older lines were left out", "<<"},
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
	// Whoever fills the form reads it before he adds one. If the program is not there, the cron job is needed.
	p := newProgramsPanel(t)
	site, path := p.open("kind", "laravel")
	job := api.CronJob{Schedule: must(ident.ParseCronExpr("* * * * *")), Command: cronJob, Enabled: true}
	if _, _, err := p.Store.AddCronJob(t.Context(), site.ID, 0, job, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	wantText(t, "the filled form", p.get(path+"?fill=queue"), "take jobs from it at the same time")
	p.add(site, "queue", "php current/artisan queue:work")
	p.onServer()
	if page := p.get(path); strings.Contains(page.text(), "delete the cron job") {
		t.Errorf("without the program on the server: %s", page.text())
	}
}

// After a change that has failed, the page says what it does to apply all again, and nothing if nobody knows.
func TestWhatItDoesToApplyAllProgramsAgain(t *testing.T) {
	p := newProgramsPanel(t)
	site, _ := p.open()
	p.add(site, "queue", "a")
	own := pageOf(site, "queue")
	p.confirmed(p.get(own), own, "command", "b")
	p.finish(store.JobFailed, "x")
	wantText(t, "not changed", p.get(own), "The program queue is changed. Command: b Until now: Command: a")
	p.tell(func() { p.state[0].Command = "b" })
	wantText(t, "changed, but not finished", p.get(own), "The server has all that is listed here. This only finishes what was cut off.")
	p.tell(func() { p.silent = true })
	if page := p.get(own); strings.Contains(page.text(), "does this") {
		t.Errorf("without an answer: %s", page.text())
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
	site, path := p.open()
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
		if res.StatusCode != 409 || !strings.Contains(res.text(), "The site is being deleted, so its programs cannot be changed any more.") {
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
