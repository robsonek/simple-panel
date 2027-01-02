package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

var mainRedis, secondRedis = ident.RedisNames()[0], ident.RedisNames()[1]

// Where the site a.example reaches them. Only the package api knows the path.
var (
	mainSocket   = api.RedisSocket(ident.DeriveSiteUser(domain("a.example")), mainRedis)
	secondSocket = api.RedisSocket(ident.DeriveSiteUser(domain("a.example")), secondRedis)
)

// redisPanel is a sitesPanel whose agent knows about Redis.
type redisPanel struct {
	*panel
	state  api.RedisStatus // of every site
	silent bool            // about Redis
	memory int             // of the server in MB
}

func newRedisPanel(t *testing.T) *redisPanel {
	t.Helper()
	p := &redisPanel{panel: sitesPanel(t), memory: 4000, state: api.RedisStatus{Version: "8.12.2"}}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpServerStatus:
			return api.ServerStatus{MemoryMB: p.memory, SSH: api.SSHStatus{Port: 22}}, nil
		case api.OpRedisStatus:
			if p.silent {
				return nil, errors.New("no")
			}
			return p.state, nil
		}
		return nil, nil
	})
	return p
}

// change changes what the agent says, which another goroutine does.
func (p *redisPanel) change(what func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	what()
}

// onServer makes these all that the server has.
func (p *redisPanel) onServer(instances ...api.RedisInstanceStatus) {
	p.change(func() { p.state.Instances = instances })
}

// answers has the agent say something about Redis, or not.
func (p *redisPanel) answers(yes bool) { p.change(func() { p.silent = !yes }) }

const megabyte = 1 << 20

// running is an instance in which so many MB are used.
func running(name ident.RedisName, memory int, refuse bool, used int64) api.RedisInstanceStatus {
	return api.RedisInstanceStatus{RedisInstance: api.RedisInstance{Name: name, MemoryMB: memory, Refuse: refuse}, State: api.ServiceRuns,
		UsedBytes: used * megabyte, LimitBytes: int64(memory) * megabyte}
}

func (p *redisPanel) redis(site store.Site) store.RedisList {
	p.t.Helper()
	list, err := p.Store.Redis(p.t.Context(), site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

func (p *redisPanel) open(fields ...string) (store.Site, string) {
	p.t.Helper()
	site := p.activeSite("a.example", append([]string{"kind", "php"}, fields...)...)
	return site, sitePath(site) + "/redis"
}

// send fills in one of the forms of the tab, which can be several with the same address.
func (p *redisPanel) send(page response, path string, fields ...string) response {
	p.t.Helper()
	form := page.form(path)
	for pair := range slices.Chunk(fields, 2) {
		form.Set(pair[0], pair[1])
	}
	return p.submit(path, form)
}

// agree answers the question that a form leads to, if it does, which needs no code.
func (p *redisPanel) agree(res response, action string) response {
	p.t.Helper()
	if !res.isQuestion() {
		return res
	}
	if res.inputs().Has(codeField) {
		p.t.Fatalf("it wants a code: %s", res.text())
	}
	return p.submit(action, res.form(action))
}

// add adds an instance, which the server has then.
func (p *redisPanel) add(path string, status api.RedisInstanceStatus) {
	p.t.Helper()
	full := redisRemoves
	if status.Refuse {
		full = redisRefuses
	}
	if res := p.send(p.get(path), path, "name", status.Name.String(), "memory", fmt.Sprint(status.MemoryMB), "full", full); res.StatusCode != 303 {
		p.t.Fatalf("add: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	p.onServer(append(slices.Clone(p.state.Instances), status)...)
}

func (p *redisPanel) lastRequest() (job store.Job, req api.RedisApply) {
	p.t.Helper()
	jobs, err := p.Store.RecentJobs(p.t.Context(), 1)
	if err != nil || len(jobs) != 1 {
		p.t.Fatal(jobs, err)
	}
	if err := json.Unmarshal(jobs[0].Payload, &req); err != nil || jobs[0].Op != api.OpRedisApply {
		p.t.Fatalf("%+v, %v", jobs[0], err)
	}
	return jobs[0], req
}

func TestOnlySitesWithPHPHaveTheRedisTab(t *testing.T) {
	for _, fields := range [][]string{{"kind", "php"}, {"kind", "laravel"}, {"kind", "wordpress"}, {"kind", "static"}, {"kind", "proxy", "proxy", "http://127.0.0.1:3000"}} {
		p := newRedisPanel(t)
		site := p.activeSite("a.example", fields...)
		path, has := sitePath(site)+"/redis", site.Spec.PHP != nil
		if tab := strings.Contains(p.get(sitePath(site)).body, `href="`+path+`"`); tab != has {
			t.Errorf("%v: tab %t", fields, tab)
		}
		page := p.get(path)
		if (page.StatusCode == 200) != has {
			t.Fatalf("%v: %d", fields, page.StatusCode)
		}
		if !has {
			if res := p.post(path, "redis_version", "0", "name", "main", "memory", "64", "full", "remove"); res.StatusCode != 404 || len(p.redis(site).Instances) != 0 {
				t.Errorf("%v: added anyway: %d", fields, res.StatusCode)
			}
			continue
		}
		wantText(t, "empty", page, "Redis keeps data in the memory of the server: a cache, a queue or sessions. Only this site reaches it.", "Add Redis", "From 16 to 2000 MB")
		form := page.form(path)
		if form.Get("name") != "main" || form.Get("memory") != "256" || form.Get("full") != "remove" {
			t.Errorf("%v: the form has %v", fields, form)
		}
		for _, text := range []string{"This server has no Redis yet", "Use it in the site", "Settings: ", "Only on the server", "in no backup"} {
			if strings.Contains(page.text(), text) {
				t.Errorf("%v: an empty tab says %q", fields, text)
			}
		}
		p.change(func() { p.state.Version = "" })
		wantText(t, "the first one of the server", p.get(path), "This server has no Redis yet, so the first one also installs it, from packages.redis.io. That takes a minute or two.")
	}
}

func TestAddAndChangeRedis(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	res := p.send(p.get(path), path) // as it is proposed, and without a code
	job, req := p.lastRequest()
	cache := api.RedisInstance{Name: mainRedis, MemoryMB: 256}
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Title != "Add Redis to a.example" || req.Site != site.Spec.Domain || req.User != site.Spec.User ||
		!slices.Equal(req.Instances, []api.RedisInstance{cache}) || req.Remove == nil || len(req.Remove) != 0 {
		t.Fatalf("%d, %+v, %+v", res.StatusCode, job, req)
	}
	p.wantAudit(fmt.Sprintf("admin | redis.apply | a.example Redis main added: 256 MB, removes data when it is full | %s | queued as job %d", clientIP, job.ID))

	// While it waits, the difference to the server is only a matter of time.
	page := p.get(path)
	wantText(t, "while it waits", page, "Redis main is being added. The Redis of this site can be changed once that has ended. Show progress", "main Not on the server")
	if !strings.Contains(page.body, fmt.Sprintf(`hx-get="%s/wait?job=%d"`, path, job.ID)) || strings.Contains(page.body, `status-red`) || strings.Contains(page.body, path+"/apply") {
		t.Errorf("while it waits: %s", page.body)
	}
	p.finish(store.JobSucceeded, "")
	if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+path+`"`) || !strings.Contains(done.text(), "Go to the tab Redis of a.example") {
		t.Errorf("the job does not lead to the tab: %s", done.text())
	}

	p.onServer(running(mainRedis, 256, false, 12))
	page = p.get(path)
	wantText(t, "one", page, "main Running , 12.0 MB of 256.0 MB (4%) , in no backup", "Socket of Redis main "+mainSocket, "Settings: 256 MB, removes what was used least recently when it is full", "Add a second Redis", "One Redis cannot do both")
	// The second one is for what the first one does not do.
	if form := page.form(path); form.Get("name") != "second" || form.Get("full") != "refuse" {
		t.Errorf("the second one: %v", form)
	}
	p.add(path, running(secondRedis, 64, true, 1))
	page = p.get(path)
	if strings.Contains(page.text(), "Add a second Redis") || strings.Contains(page.text(), "Add Redis") {
		t.Error("a third one is offered")
	}

	// A change.
	second := path + "/second"
	if form := page.form(second); form.Get("memory") != "64" || form.Get("full") != "refuse" {
		t.Errorf("the form of the second one: %v", form)
	}
	if res := p.send(page, second, "memory", " 128 "); res.StatusCode != 303 {
		t.Fatalf("change: %d %s", res.StatusCode, res.text())
	}
	job, req = p.lastRequest()
	if want := []api.RedisInstance{{Name: secondRedis, MemoryMB: 128, Refuse: true}}; job.Title != "Change the Redis of a.example" || !slices.Equal(req.Instances, want) || len(req.Remove) != 0 {
		t.Errorf("%+v, %+v", job, req)
	}
	p.wantAudit(fmt.Sprintf("admin | redis.apply | a.example Redis second changed: 128 MB, refuses new data when it is full | %s | queued as job %d", clientIP, job.ID))
}

func TestRedisFormErrors(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.add(path, running(mainRedis, 256, false, 200))
	jobs := p.jobs()
	first := path + "/main"
	for _, tt := range []struct {
		name, action, memory, full string
		field, want                string
	}{
		{"no number", path, "many", "remove", "memory-second", "Enter a whole number of MB."},
		{"nothing", path, "", "remove", "memory-second", "Enter a whole number of MB."},
		{"with a unit", path, "2G", "remove", "memory-second", "Enter a whole number of MB."},
		{"too little", path, "15", "remove", "memory-second", "Redis needs at least 16 MB."},
		{"negative", first, "-1", "remove", "memory-main", "Redis needs at least 16 MB."},
		{"too much", first, "2001", "remove", "memory-main", "At most 2000 MB are possible, which is half of the memory of this server."},
		{"far too much", first, "9999999", "remove", "memory-main", "At most 2000 MB are possible, which is half of the memory of this server."},
		{"no choice", path, "64", "", "full-second", "Choose what happens when it is full."},
		{"another choice", path, "64", "both", "full-second", "Choose what happens when it is full."},
		{"it could not keep its data", first, "128", "refuse", "memory-main", "It has 200.0 MB in use, and with this choice it must not remove any of that. Give it more memory."},
	} {
		res := p.send(p.get(path), tt.action, "memory", tt.memory, "full", tt.full)
		if res.StatusCode != 422 || res.errorAt(tt.field) != tt.want {
			t.Errorf("%s: %d %q", tt.name, res.StatusCode, res.errorAt(tt.field))
			continue
		}
		if form := res.form(tt.action); form.Get("memory") != tt.memory {
			t.Errorf("%s: the form has %v", tt.name, form)
		}
	}
	for _, name := range []string{"third", "", "MAIN"} {
		if res := p.send(p.get(path), path, "name", name); res.StatusCode != 404 {
			t.Errorf("the name %q: %d", name, res.StatusCode)
		}
	}
	if p.jobs() != jobs || len(p.redis(site).Instances) != 1 {
		t.Error("a refused form has changed something")
	}

	// Less memory for a cache only makes it remove something. And whoever has more than is possible now
	// can keep that.
	if res := p.send(p.get(path), first, "memory", "128"); res.StatusCode != 303 {
		t.Errorf("less memory for a cache: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	p.onServer(running(mainRedis, 3000, false, 1))
	if res := p.send(p.get(path), first, "memory", "2500"); res.StatusCode != 303 {
		t.Errorf("less than now, but more than is possible: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")

	// What the panel cannot find out, the agent does.
	p.answers(false)
	p.change(func() { p.memory = 0 })
	page := p.get(path)
	if strings.Contains(page.text(), "is not as it is listed here") || strings.Contains(page.body, path+"/apply") {
		t.Errorf("a difference that nobody knows: %s", page.text())
	}
	if !strings.Contains(page.body, `status-orange"><span class="status-dot" aria-hidden="true"></span>Not known`) {
		t.Errorf("the colour of what is not known: %s", page.body)
	}
	wantText(t, "without answers", page, "So it is not known how the Redis of this site is.", "main Not known , in no backup", "At least 16 MB.")
	if res := p.send(page, first, "memory", "9000", "full", "refuse"); res.StatusCode != 303 {
		t.Errorf("without answers: %d %s", res.StatusCode, res.text())
	}
}

// On a small server, the proposal is one that the form accepts.
func TestTheProposedMemoryIsPossible(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.change(func() { p.memory = 400 })
	if form := p.get(path).form(path); form.Get("memory") != "200" {
		t.Errorf("the form has %v", form)
	}
}

func TestAnOldRedisFormChangesNothing(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	old := p.get(path)
	p.add(path, running(mainRedis, 256, false, 1))
	jobs := p.jobs()
	res := p.send(old, path, "memory", "99")
	if res.StatusCode != 409 || p.jobs() != jobs {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	wantText(t, "an old form", res, "The Redis of this site was changed meanwhile, so nothing was done. What you typed is still in the form.")
	if form := res.form(path + "/main"); form.Get("memory") != "99" {
		t.Errorf("the form has %v", form)
	}
	old = p.get(path)
	if res := p.send(old, path+"/main", "memory", "64"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	for _, action := range []string{"/apply", "/main/remove"} {
		res := p.post(path+action, "redis_version", old.form(path+"/main").Get("redis_version"))
		if res.StatusCode != 409 || strings.Contains(res.text(), "What you typed") {
			t.Errorf("%s: %d %s", action, res.StatusCode, res.text())
		}
	}
	if got := p.redis(site).Instances; len(got) != 1 || got[0].MemoryMB != 64 {
		t.Errorf("%+v", got)
	}
}

func TestRemoveRedis(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	p.add(path, running(secondRedis, 64, true, 1))
	for name, says := range map[string]string{"main": "For a cache that means that the site fills it again.", "second": "Jobs that still wait in it never run, and whoever has a session in it has to log in again."} {
		question := p.send(p.get(path), path+"/"+name+"/remove")
		if !question.isQuestion() {
			t.Fatalf("no question: %d %s", question.StatusCode, question.text())
		}
		wantText(t, name, question, "This removes Redis "+name+" of a.example with all of its data. That is in no backup, so it cannot be had back. "+says, "shows errors from then on")
	}
	if len(p.redis(site).Instances) != 2 {
		t.Fatal("removed without a code")
	}
	res := p.confirm(p.send(p.get(path), path+"/main/remove"))
	job, req := p.lastRequest()
	if res.StatusCode != 303 || job.Title != "Remove Redis main of a.example" || !slices.Equal(req.Remove, []ident.RedisName{mainRedis}) || len(req.Instances) != 0 {
		t.Fatalf("%d, %+v, %+v", res.StatusCode, job, req)
	}
	if page := p.get(path); !strings.Contains(page.text(), "main Being removed") || strings.Contains(page.text(), "that has not worked") {
		t.Errorf("while it goes: %s", page.text())
	}
	p.wantAudit(fmt.Sprintf("admin | redis.apply | a.example Redis main removed | %s | queued as job %d", clientIP, job.ID))

	// It goes, but has not succeeded: nobody can add one with this name, which would get its data.
	if page := p.get(path); strings.Contains(page.text(), "Add a second") || strings.Contains(page.text(), "Only on the server") {
		t.Errorf("while it goes: %s", page.text())
	}
	p.finish(store.JobFailed, "The disk is full.")
	page := p.get(path)
	wantText(t, "a removal that has failed", page, "Remove Redis main of a.example: this job failed.", "The disk is full.", "Only on the server main Not removed", "It was to be removed, but that has not worked, so it is still there with its data. The next change here tries that again.")
	if strings.Contains(page.text(), "Add a second") || strings.Contains(page.text(), "Take over") || strings.Contains(page.text(), "The panel does not know this one") {
		t.Errorf("a name that is still taken: %s", page.text())
	}
	// The server may say nothing about it, and the store refuses its name nevertheless.
	p.answers(false)
	if text := p.get(path).text(); strings.Contains(text, "Add a second") {
		t.Errorf("a name that is still taken, without an answer: %s", text)
	}
	p.answers(true)
	if res := p.agree(p.send(page, path+"/apply"), path+"/apply"); res.StatusCode != 303 {
		t.Fatalf("apply again: %d", res.StatusCode)
	}
	if _, req := p.lastRequest(); !slices.Equal(req.Remove, []ident.RedisName{mainRedis}) {
		t.Errorf("%+v", req)
	}
	p.finish(store.JobSucceeded, "")
	p.onServer(running(secondRedis, 64, true, 1))
	// The name is free now, and the new one is for what the other one does not do.
	if form := p.get(path).form(path); form.Get("name") != "main" || form.Get("full") != "remove" {
		t.Errorf("the form has %v", form)
	}
	if res := p.post(path+"/main/remove", "redis_version", "1"); res.StatusCode != 404 {
		t.Errorf("one that is gone: %d", res.StatusCode)
	}
	p.answers(false)
	if res := p.post(path+"/main/remove", "redis_version", "1"); res.StatusCode != 503 {
		t.Errorf("one that nobody knows about: %d", res.StatusCode)
	}
}

func TestRedisThatOnlyTheServerHas(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.onServer(running(mainRedis, 512, true, 3))
	page := p.get(path)
	wantText(t, "unknown to the panel", page, "Only on the server main Running , 3.0 MB of 512.0 MB (0%)", "The panel does not know this one", "Socket of Redis main "+mainSocket, "Take over")
	// The first form of the page is that of the instance, and the other one has the other name.
	form := page.form(path)
	if !slices.Equal(form["name"], []string{"main", "second"}) || !slices.Equal(form["memory"], []string{"512", "256"}) || !slices.Equal(form["full"], []string{"refuse", "remove"}) {
		t.Errorf("the forms have %v", form)
	}
	if res := p.post(path, "redis_version", "0", "name", "main", "memory", "512", "full", "refuse", "take_over", "yes"); res.StatusCode != 303 {
		t.Fatalf("take over: %d %s", res.StatusCode, res.text())
	}
	if _, req := p.lastRequest(); len(req.Remove) != 0 || len(req.Instances) != 1 {
		t.Errorf("%+v", req)
	}
	p.finish(store.JobSucceeded, "")
	if text := p.get(path).text(); strings.Contains(text, "Only on the server") || len(p.redis(site).Instances) != 1 {
		t.Errorf("afterwards: %s", text)
	}

	// Another one goes without being taken over.
	p.onServer(running(mainRedis, 512, true, 3), running(secondRedis, 32, false, 3))
	if res := p.confirm(p.send(p.get(path), path+"/second/remove")); res.StatusCode != 303 {
		t.Fatalf("remove: %d %s", res.StatusCode, res.text())
	}
	if _, req := p.lastRequest(); !slices.Equal(req.Remove, []ident.RedisName{secondRedis}) || len(req.Instances) != 0 {
		t.Errorf("%+v", req)
	}
}

func TestRedisThatTheServerDoesNotHave(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	p.onServer()
	page := p.get(path)
	wantText(t, "missing", page, "The Redis on the server is not as the panel lists it.", "main Not on the server", "Apply it again")
	if !strings.Contains(page.body, "status-red") {
		t.Error("nothing red")
	}
	if strings.Contains(page.text(), "Use it in the site") {
		t.Error("lines for one that is not there")
	}
	question := p.send(page, path+"/apply")
	wantText(t, "the question", question, "This gives the server the Redis of a.example as the panel lists it. Redis main is set up, without any data.")
	if res := p.agree(question, path+"/apply"); res.StatusCode != 303 {
		t.Fatalf("apply: %d", res.StatusCode)
	}
	p.finish(store.JobFailed, "The server has a Redis of its own.")
	wantText(t, "failed", p.get(path), "Apply the Redis of a.example: this job failed.", "The server has a Redis of its own.", "Apply it again")
}

// Every state of an instance, on the tab and among the warnings.
func TestStatesOfRedis(t *testing.T) {
	full := func(used int64) api.RedisInstanceStatus { return running(mainRedis, 100, true, used) }
	with := func(status api.RedisInstanceStatus, change func(*api.RedisInstanceStatus)) api.RedisInstanceStatus {
		change(&status)
		return status
	}
	const journal = "It does not run. To see why, run on the server: sudo journalctl -u sp-redis-sp_a_example_b8e745-main.service"
	for name, tt := range map[string]struct {
		status api.RedisInstanceStatus
		label  string
		class  string
		warns  string // the title of the warning, "" if there is none
		says   string // on the tab
		clear  bool   // nothing is unclear for the dashboard
	}{
		"empty":                {full(1), "Running", "green", "", "1.0 MB of 100.0 MB (1%)", true},
		"just below the limit": {with(full(0), func(s *api.RedisInstanceStatus) { s.UsedBytes = 85*megabyte - 1 }), "Running", "green", "", "(84%)", true},
		"almost full":          {full(85), "Almost full", "orange", "Redis main is 85% full", "85.0 MB of 100.0 MB (85%) , in no backup Once it is full, it takes no new data", true},
		"a cache that is full": {with(running(mainRedis, 100, false, 100), func(s *api.RedisInstanceStatus) { s.Evicted = 7 }), "Running", "green", "", "Since its last start, it has removed 7 entries because it was full.", true},
		"one entry went":       {with(running(mainRedis, 100, false, 100), func(s *api.RedisInstanceStatus) { s.Evicted = 1 }), "Running", "green", "", "Since its last start, it has removed 1 entry because", true},
		"full":                 {with(full(100), func(s *api.RedisInstanceStatus) { s.Refusing = true }), "Takes no new data", "red", "Redis main is full and takes no new data", "Give it more memory", true},
		"a full disk": {with(full(10), func(s *api.RedisInstanceStatus) {
			s.Refusing, s.Problem = true, "It cannot write to the disk, and takes no new data until it can."
		}), "Takes no new data", "red", "Redis main takes no new data", "It cannot write to the disk", true},
		"stopped": {api.RedisInstanceStatus{RedisInstance: full(0).RedisInstance, State: api.ServiceStopped, Problem: journal}, "Does not run", "red", "Redis main does not run", "sudo journalctl -u sp-redis-sp_a_example_b8e745-main.service", true},
		"failed":  {api.RedisInstanceStatus{RedisInstance: full(0).RedisInstance, State: api.ServiceFailed, Problem: journal}, "Does not run", "red", "Redis main does not run", "sudo journalctl", true},
		"off":     {api.RedisInstanceStatus{RedisInstance: full(0).RedisInstance, State: api.ServiceOff, Problem: journal}, "Does not run", "red", "Redis main does not run", "sudo journalctl", true},
		"missing": {api.RedisInstanceStatus{RedisInstance: full(0).RedisInstance, State: api.ServiceMissing, Problem: "It is not set up on the server. Save it again."}, "Not set up", "red", "Redis main does not run", "Save it again.", true},
		"starting": {api.RedisInstanceStatus{RedisInstance: full(0).RedisInstance, State: api.ServiceStarting, Problem: "It is reading its data and takes nothing yet."},
			"Starting", "blue", "", "It is reading its data", true},
		"no answer": {api.RedisInstanceStatus{RedisInstance: full(0).RedisInstance, State: api.ServiceRuns, Problem: "It runs, but gives no answer that makes sense: x."},
			"Runs, but gives no answer", "orange", "", "gives no answer that makes sense", false},
		"a cache without an answer": {api.RedisInstanceStatus{RedisInstance: running(mainRedis, 100, false, 0).RedisInstance, State: api.ServiceRuns, Problem: "It runs, but gives no answer that makes sense: x."},
			"Runs, but gives no answer", "orange", "", "gives no answer that makes sense", true},
		"other settings": {with(full(50), func(s *api.RedisInstanceStatus) {
			s.LimitBytes, s.Altered = 0, true
		}), "Other settings", "orange", "", "The site itself has taken its limit away", true},
		"another limit": {with(full(50), func(s *api.RedisInstanceStatus) {
			s.LimitBytes, s.Altered = 200*megabyte, true
		}), "Other settings", "orange", "", "The site itself has set its limit to 200.0 MB", true},
		"another choice": {with(full(50), func(s *api.RedisInstanceStatus) {
			s.Altered = true
		}), "Other settings", "orange", "", "The site has given it other settings", true},
		"a copy that has failed": {with(running(mainRedis, 100, false, 50), func(s *api.RedisInstanceStatus) {
			s.Problem = "Its last copy to the disk has failed."
		}), "Not in order", "orange", "", "Its last copy to the disk has failed.", true},
		"senseless numbers": {with(full(0), func(s *api.RedisInstanceStatus) { s.UsedBytes, s.LimitBytes = 1<<62, 1 }), "Almost full", "orange", "Redis main is 999% full", "(999%)", true},
	} {
		p := newRedisPanel(t)
		site, path := p.open()
		if res := p.send(p.get(path), path, "memory", "100", "full", map[bool]string{true: "refuse", false: "remove"}[tt.status.Refuse]); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		p.finish(store.JobSucceeded, "")
		p.onServer(tt.status)
		page := p.get(path)
		wantText(t, name, page, "main "+tt.label+" ", tt.says)
		if !strings.Contains(page.body, `status-`+tt.class+`"><span class="status-dot" aria-hidden="true"></span>`+tt.label) {
			t.Errorf("%s: the label is not %s", name, tt.class)
		}
		if n := strings.Count(page.text(), tt.says); n != 1 {
			t.Errorf("%s: the page says %q %d times", name, tt.says, n)
		}
		// What is dangerous is on top as well.
		if onTop, ofTheTab, _ := strings.Cut(page.body, `id="redis-title"`); strings.Contains(onTop, `role="alert"`) != (tt.class == "red") || strings.Contains(ofTheTab, `role="alert"`) {
			t.Errorf("%s: an alert on top: %s", name, page.text())
		}
		home := p.get("/")
		if warned := strings.Contains(home.text(), "a.example: Redis"); warned != (tt.warns != "") || !strings.Contains(home.text(), tt.warns) {
			t.Errorf("%s: the dashboard says %s", name, home.text())
		}
		if tt.warns != "" && !strings.Contains(home.body, `href="`+path+`"`) {
			t.Errorf("%s: the dashboard does not lead to the tab", name)
		}
		if unclear := strings.Contains(home.text(), "how full Redis main of a.example is"); unclear == tt.clear {
			t.Errorf("%s: unclear on the dashboard: %t", name, unclear)
		}
		p.wantRow(site, "Redis", tt.label+" : main")
	}
}

// "Running" in green is only there if all that the agent tells is as usual. A new field says here what takes the word away.
func TestCalmWordOfRedis(t *testing.T) {
	const calm = `status-green"><span class="status-dot" aria-hidden="true"></span>Running`
	usual := func(string) []func(*api.RedisInstanceStatus) { return nil }
	fields := map[string][]func(s *api.RedisInstanceStatus){
		"RedisInstance": {func(s *api.RedisInstanceStatus) { s.MemoryMB, s.LimitBytes = 128, 128*megabyte }, func(s *api.RedisInstanceStatus) { s.Refuse = false }},
		"State": {func(s *api.RedisInstanceStatus) { s.State = api.ServiceStarting }, func(s *api.RedisInstanceStatus) { s.State = api.ServiceStopped },
			func(s *api.RedisInstanceStatus) { s.State = "" }, func(s *api.RedisInstanceStatus) { s.State = "another one" }},
		"Socket":     usual("the panel knows it itself"),
		"UsedBytes":  {func(s *api.RedisInstanceStatus) { s.UsedBytes = 0 }, func(s *api.RedisInstanceStatus) { s.UsedBytes = 220 * megabyte }},
		"LimitBytes": {func(s *api.RedisInstanceStatus) { s.LimitBytes = 0 }, func(s *api.RedisInstanceStatus) { s.LimitBytes *= 2 }},
		"Evicted":    usual("a full cache is as it should be, and the page says the number"),
		"Refusing":   {func(s *api.RedisInstanceStatus) { s.Refusing = true }},
		"Altered":    {func(s *api.RedisInstanceStatus) { s.Altered = true }},
		"Problem":    {func(s *api.RedisInstanceStatus) { s.Problem = "Something." }},
	}
	look := func(change func(p *redisPanel)) string {
		p := newRedisPanel(t)
		_, path := p.open()
		p.add(path, running(mainRedis, 256, true, 1))
		change(p)
		return p.get(path).body
	}
	if page := look(func(*redisPanel) {}); !strings.Contains(page, calm) {
		t.Fatalf("all is well: %s", page)
	}
	for field := range reflect.TypeFor[api.RedisInstanceStatus]().Fields() {
		cases, known := fields[field.Name]
		if !known {
			t.Errorf("a new field %s: what does the page say if it is bad?", field.Name)
		}
		for i, change := range cases {
			if page := look(func(p *redisPanel) { change(&p.state.Instances[0]) }); strings.Contains(page, calm) {
				t.Errorf("%s, %d: still calm", field.Name, i)
			}
		}
	}
	if page := look(func(p *redisPanel) { p.answers(false) }); strings.Contains(page, calm) {
		t.Error("calm without an answer")
	}
	if page := look(func(p *redisPanel) { p.onServer() }); strings.Contains(page, calm) {
		t.Error("calm without the instance")
	}
}

// Several things can be wrong at once. Each is said, whatever else there is, and the worst one has the word.
func TestCombinedStatesOfRedis(t *testing.T) {
	const full, disk, almost, limit, differs, going, evicted, all = 1, 2, 4, 8, 16, 32, 64, 128
	for flags := range all {
		is := func(flag int) bool { return flags&flag != 0 }
		if is(full) && is(almost) || is(going) && is(differs) { // which cannot be
			continue
		}
		p := newRedisPanel(t)
		_, path := p.open()
		one := running(mainRedis, 100, true, 10)
		p.add(path, one)
		var says, notes []string // in the row
		label, class := "Running", "status-green"
		word := func(text, colour string) {
			if class == "status-green" {
				label, class = text, colour
			}
		}
		if is(limit) {
			one.LimitBytes, one.Altered = 150*megabyte, true
			notes = append(notes, "The site itself has set its limit to 150.0 MB")
		}
		if is(full) {
			one.UsedBytes, one.Refusing = one.LimitBytes, true
			says = append(says, "Redis main is full and takes no new data.", "Give it more memory, or look at what")
		}
		if is(almost) {
			one.UsedBytes = one.LimitBytes * 9 / 10
		}
		if is(disk) {
			one.Refusing, one.Problem = true, "It cannot write to the disk."
			says = append(says, one.Problem, "takes no new data.")
		} else if is(almost) {
			notes = append(notes, "Once it is full, it takes no new data")
		}
		if is(evicted) {
			one.Evicted = 5
			notes = append(notes, "it has removed 5 entries because it was full")
		}
		if is(going) {
			p.confirm(p.send(p.get(path), path+"/main/remove"))
			p.finish(store.JobFailed, "x")
			notes, says = append(notes, "It was to be removed, but that has not worked"), nil
			if is(disk) {
				notes = append(notes, one.Problem)
			}
		}
		if is(differs) {
			one.MemoryMB = 120
			if !is(limit) {
				one.LimitBytes = 120 * megabyte
				if is(full) {
					one.UsedBytes = one.LimitBytes
				}
				if is(almost) {
					one.UsedBytes = one.LimitBytes * 9 / 10
				}
			}
			notes = append(notes, "On the server it has 120 MB")
		}
		if is(full) || is(disk) {
			word("Takes no new data", "status-red")
		}
		if is(going) {
			word("Not removed", "status-orange")
		}
		if is(almost) {
			word("Almost full", "status-orange")
		}
		if is(limit) || is(differs) {
			word("Other settings", "status-orange")
		}
		p.onServer(one)
		page := p.get(path)
		wantText(t, fmt.Sprintf("%b", flags), page, slices.Concat(says, notes, []string{"main " + label + " ,"})...)
		if !strings.Contains(page.body, class+`"><span class="status-dot" aria-hidden="true"></span>`+label) {
			t.Errorf("%b: not %s: %s", flags, class, page.text())
		}
		// The dashboard has the same reason.
		if home := p.get("/").text(); len(says) > 0 && is(disk) && !strings.Contains(home, one.Problem) {
			t.Errorf("%b: the dashboard hides the reason: %s", flags, home)
		}
	}
}

// A job that waits is a reason for the difference of the instance that it is about, and hides nothing about the other one.
func TestAJobHidesNothingAboutAnotherRedis(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	p.onServer(running(mainRedis, 128, false, 1), running(secondRedis, 64, true, 1)) // one is otherwise, and one is not in the list
	if res := p.post(path, "redis_version", p.get(path).inputs().Get("redis_version"), "name", "second", "memory", "32", "full", "refuse", "take_over", "yes"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	page := p.get(path)
	wantText(t, "while the other one is taken over", page, "main Other settings", "On the server it has 128 MB", "second Being changed", "Its new settings do not count yet.")
	if strings.Contains(page.body, "status-green") || strings.Contains(page.body, path+"/apply") {
		t.Errorf("calm, or to be applied while a job waits: %s", page.text())
	}
	p.finish(store.JobSucceeded, "")
	p.confirm(p.send(p.get(path), path+"/second/remove"))
	page = p.get(path)
	if wantText(t, "while the other one goes", page, "main Other settings", "second Being removed , 1.0 MB"); strings.Contains(page.text(), "Only on the server") || strings.Contains(page.body, "/redis/second") {
		t.Errorf("while the other one goes: %s", page.text())
	}
}

// After a restore that has failed, the panel lacks the settings from the backup, so nobody knows whether those of the server
// are right.
func TestRedisWithoutTheSettingsOfTheBackup(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	if _, err := p.Store.RestoreSite(t.Context(), site.ID, site.Version(), api.SiteRestore{Site: site.Spec.Domain, Place: api.BackupLocal, Snapshot: snapID}, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobFailed, "x")
	p.onServer(running(mainRedis, 128, true, 1))
	page := p.get(path)
	if wantText(t, "other settings", page, "main Not known"); !strings.Contains(page.body, `status-orange"><span class="status-dot" aria-hidden="true"></span>Not known`) {
		t.Errorf("the colour: %s", page.body)
	}
	p.onServer(running(mainRedis, 256, false, 1))
	wantText(t, "the same", p.get(path), "main Running")
}

// Whoever confirms that all is kept has not confirmed that something goes. The server is asked before the question is compared
// with the one that was read, and once more before the job.
func TestOnlyWhatWasConfirmedIsDoneToRedis(t *testing.T) {
	queue, cache := running(mainRedis, 64, true, 60), running(mainRedis, 128, false, 1)
	raised, unlimited := queue, queue // by the site, with CONFIG SET, which changes no settings
	raised.LimitBytes, raised.Altered = 500*megabyte, true
	unlimited.LimitBytes, unlimited.Altered = 0, true
	for name, tt := range map[string]struct {
		action string
		first  api.RedisInstanceStatus
		then   func(p *redisPanel) // at the last moment
		does   bool
	}{
		"save, nothing changes":            {"/main", queue, func(*redisPanel) {}, true},
		"save, and the limit is higher":    {"/main", queue, func(p *redisPanel) { p.onServer(raised) }, false},
		"save, and there is no limit":      {"/main", queue, func(p *redisPanel) { p.onServer(unlimited) }, false},
		"save, and the limit is back":      {"/main", raised, func(p *redisPanel) { p.onServer(queue) }, false},
		"apply, nothing changes":           {"/apply", queue, func(*redisPanel) {}, true},
		"apply, and the limit is higher":   {"/apply", queue, func(p *redisPanel) { p.onServer(raised) }, false},
		"apply, and the server has it":     {"/apply", queue, func(p *redisPanel) { p.onServer(cache) }, false},
		"remove, nothing changes":          {"/main/remove", cache, func(*redisPanel) {}, true},
		"remove, and nobody knows of what": {"/main/remove", cache, func(p *redisPanel) { p.answers(false) }, false},
	} {
		p := newRedisPanel(t)
		_, path := p.open()
		p.add(path, cache)
		p.onServer(tt.first)
		question, jobs := p.send(p.get(path), path+tt.action), p.jobs()
		inner, asked := p.agent, new(atomic.Int32)
		p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
			if op == api.OpRedisStatus && asked.Add(1) == 3 { // the first two are for the question
				tt.then(p)
			}
			return inner(op, req, progress)
		})
		res := p.confirm(question)
		if (res.StatusCode == 303) != tt.does || (p.jobs() != jobs) != tt.does || !tt.does && res.StatusCode != 409 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
}

// While the only one goes, its row is there, and what is offered is a first one again.
func TestTheOnlyRedisThatGoes(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	p.confirm(p.send(p.get(path), path+"/main/remove"))
	page := p.get(path)
	wantText(t, "while it goes", page, "Redis main Being removed , 1.0 MB of 256.0 MB (0%)", "Add Redis Redis keeps data in the memory of the server")
	if form := page.form(path); form.Get("name") != "second" || form.Get("full") != "remove" || strings.Contains(page.body, "/redis/main") || strings.Contains(page.text(), "Add a second") {
		t.Errorf("while it goes: %v %s", form, page.text())
	}
}

// Somebody confirms what the page has shown. Another Redis can have come there past the panel, or a cache can have become a
// queue, also at the last moment.
func TestAnotherRedisThanTheOneThatWasShown(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	page, jobs := p.get(path), p.jobs()
	removal := p.send(page, path+"/main/remove")
	other := running(mainRedis, 256, true, 1)
	p.onServer(other)
	for name, res := range map[string]response{"a removal that was read": p.confirm(removal), "a removal": p.send(page, path+"/main/remove"), "a change": p.send(page, path+"/main", "memory", "128"), "a second one": p.send(page, path)} {
		if res.StatusCode != 409 || !strings.Contains(res.text(), "The Redis of this site was changed meanwhile, so nothing was done.") {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	// How it does is no change, and if the server does not answer, that is no reason to refuse.
	page = p.get(path)
	other.UsedBytes, other.State = 0, api.ServiceStarting
	p.onServer(other)
	if res := p.send(page, path+"/main/remove"); !res.isQuestion() {
		t.Errorf("another state: %d %s", res.StatusCode, res.text())
	}
	p.answers(false)
	if res := p.send(page, path+"/main/remove"); !res.isQuestion() {
		t.Errorf("without an answer: %d %s", res.StatusCode, res.text())
	}
	silent := p.get(path)
	p.answers(true)
	if res := p.send(silent, path+"/main/remove"); !res.isQuestion() {
		t.Errorf("a page without an answer: %d %s", res.StatusCode, res.text())
	}
	if p.jobs() != jobs {
		t.Error("something was asked for")
	}
	// Between the question, which there was no reason for, and the job.
	p.onServer(running(mainRedis, 256, false, 1))
	page = p.get(path)
	inner, asked := p.agent, new(atomic.Int32) // two requests can be answered at the same time
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		answer, err := inner(op, req, progress)
		if op == api.OpRedisStatus {
			if asked.Add(1) == 3 { // the first two are before the question
				p.onServer(running(mainRedis, 256, true, 1))
				p.answers(false)
				return inner(op, req, progress)
			}
		}
		return answer, err
	})
	if res := p.send(page, path+"/main", "memory", "128"); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("at the last moment: %d %s", res.StatusCode, res.text())
	}
	p.answers(true)
}

// What has become of the last job, and whether there is anything left to do.
func TestTheLastJobAboutRedis(t *testing.T) {
	for status, says := range map[store.JobStatus]string{store.JobFailed: "this job failed.", store.JobInterrupted: "this job was cut off."} {
		p := newRedisPanel(t)
		_, path := p.open()
		p.add(path, running(mainRedis, 256, false, 1))
		if res := p.send(p.get(path), path+"/main", "memory", "128"); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		p.finish(status, "x")
		wantText(t, string(status), p.get(path), "Change the Redis of a.example: "+says+" The server may still have other settings than the ones below.")
		p.onServer(running(mainRedis, 128, false, 1))
		wantText(t, string(status)+", done all the same", p.get(path), "Change the Redis of a.example: "+says+" The server has all that is listed here. To apply it again only finishes what was cut off.")
		p.answers(false)
		wantText(t, string(status)+", nobody knows", p.get(path), "The server may still have other settings than the ones below.")
		p.answers(true)
		p.confirm(p.send(p.get(path), path+"/main/remove"))
		p.finish(status, "x")
		p.answers(false)
		wantText(t, string(status)+", nobody knows whether it has gone", p.get(path), "The server may still have other settings than the ones below.")
	}
}

// Whatever has come from Redis or the agent is a value on one line, and never HTML.
func TestWhatRedisSaysIsAValue(t *testing.T) {
	const evil = "x\n<img src=x onerror=alert(1)>\n**y**"
	for _, state := range []string{api.ServiceRuns, api.ServiceFailed, api.ServiceStarting} {
		p := newRedisPanel(t)
		_, path := p.open()
		status := running(mainRedis, 256, true, 1)
		p.add(path, status)
		status.State, status.Problem = state, evil
		p.onServer(status)
		page := p.get(path)
		wantText(t, state, page, "x <img src=x onerror=alert(1)> **y**")
		if !strings.Contains(page.body, "x &lt;img src=x onerror=alert(1)&gt; **y**") || strings.Contains(page.body, "<img src=x") || strings.Contains(page.body, "<strong>y") {
			t.Errorf("%s: %s", state, page.body)
		}
	}
}

// While it is not known what the server has of a new one, no form can be used, whatever it is about.
func TestNoFormOfRedisWorksWhileItIsLocked(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open("kind", "laravel")
	p.add(path, running(mainRedis, 256, false, 1))
	p.send(p.get(path), path)
	jobs, err := p.Store.RecentJobs(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if page := p.get(path); !strings.Contains(page.body, fmt.Sprintf(`<a class="btn" href="/jobs/%d">Show progress</a>`, jobs[0].ID)) {
		t.Errorf("no way to the job: %s", page.body)
	}
	look := func(when string, forms int) {
		t.Helper()
		seen := 0
		for n := range p.get(path).nodes() {
			if n.Data != "form" || !strings.HasPrefix(attr(n, "action"), path) {
				continue
			}
			seen++
			for field := range n.Descendants() {
				if field.Data == "button" && !isDisabled(field) {
					t.Errorf("%s: a button that nobody can use: %s", when, attr(n, "action"))
				}
			}
		}
		if seen != forms {
			t.Errorf("%s: %d forms, want %d", when, seen, forms)
		}
	}
	look("while it is added", 4) // the settings of both and their removal
	p.finish(store.JobFailed, "x")
	p.answers(false)
	look("after that has failed", 5) // and to apply all again
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, site.Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.answers(true)
	p.onServer(running(mainRedis, 256, false, 1))
	look("while the site goes", 5)
}

// What has to be read before the lines are used, and what comes after them.
func TestTheLinesHaveWhatBelongsToThem(t *testing.T) {
	for kind, says := range map[string][]string{
		"laravel":   {"Laravel: only the cache, not the queue or sessions If .env has SESSION_DRIVER=redis or QUEUE_CONNECTION=redis , sessions and jobs would land in this Redis", "add a second Redis first. Put these lines into .env ,", "Up to Laravel 10, CACHE_STORE is called CACHE_DRIVER ."},
		"wordpress": {"WordPress Put these lines into wp-config.php , above the comment", "Then install the plugin Redis Object Cache"},
		"php":       {"Any program: the socket Socket of Redis main " + mainSocket, "enter the socket as the host and 0 as the port"},
	} {
		p := newRedisPanel(t)
		_, path := p.open("kind", kind)
		p.add(path, running(mainRedis, 256, false, 1))
		wantText(t, kind, p.get(path), says...)
	}
}

// A form that was refused comes back unfolded, and only that one. What is folded has no trouble that only shows inside.
func TestWhatIsFoldedOnTheTabRedis(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open("kind", "laravel")
	open := func(page response) (ids []string) {
		for n := range page.nodes() {
			if n.Data == "details" && has(n, "open") {
				ids = append(ids, attr(n, "id"))
			}
		}
		return ids
	}
	p.add(path, running(mainRedis, 256, true, 1))
	if got := open(p.send(p.get(path), path, "memory", "x")); !slices.Equal(got, []string{"add"}) {
		t.Errorf("the form for a second one: %q", got)
	}
	p.add(path, running(secondRedis, 64, false, 1))
	if got := open(p.get(path)); len(got) > 0 {
		t.Errorf("unfolded: %q", got)
	}
	if got := open(p.send(p.get(path), path+"/second", "memory", "x")); !slices.Equal(got, []string{"settings-second"}) {
		t.Errorf("the form of the second one: %q", got)
	}
	full := running(mainRedis, 256, true, 256)
	full.Refusing = true
	p.onServer(full, running(secondRedis, 64, false, 1))
	page := p.get(path)
	if !strings.Contains(page.body, `href="#settings-main"`) || !strings.Contains(page.body, `<details class="fold mt-2" id="settings-main"`) {
		t.Errorf("no way to the settings: %s", page.body)
	}
	full.Problem, full.UsedBytes = "The disk is full.", megabyte
	p.onServer(full)
	if page := p.get(path); strings.Contains(page.body, `href="#settings-`) {
		t.Error("more memory makes no room on the disk")
	}
	for state, helps := range map[string]bool{api.ServiceFailed: false, api.ServiceMissing: true} {
		down := full
		down.State = state
		p.onServer(down)
		if page := p.get(path); strings.Contains(page.body, `href="#settings-main"`) != helps {
			t.Errorf("%s: the way to the settings: %t", state, !helps)
		}
	}
	p.onServer(running(mainRedis, 256, true, 1), full)
	p.confirm(p.send(p.get(path), path+"/main/remove"))
	p.finish(store.JobFailed, "x")
	p.onServer(full)
	if page := p.get(path); strings.Contains(page.text(), "Redis main takes no new data") {
		t.Errorf("nobody has to repair one that is to go: %s", page.text())
	}
}

func TestTheTabRedisInAnotherLanguage(t *testing.T) {
	cache, queue := running(mainRedis, 256, false, 100), running(secondRedis, 64, true, 1)
	other := func(status api.RedisInstanceStatus, change func(s *api.RedisInstanceStatus)) api.RedisInstanceStatus {
		change(&status)
		return status
	}
	refused := 0
	for name, change := range map[string]func(p *redisPanel, path string){
		"nothing":            func(*redisPanel, string) {},
		"the first one":      func(p *redisPanel, _ string) { p.state.Version = "" },
		"no memory":          func(p *redisPanel, _ string) { p.memory = 0 },
		"nothing, no answer": func(p *redisPanel, _ string) { p.answers(false) },
		"a cache":            func(p *redisPanel, path string) { p.add(path, cache) },
		"a queue": func(p *redisPanel, path string) {
			p.add(path, other(queue, func(s *api.RedisInstanceStatus) { s.Name = mainRedis }))
		},
		"both": func(p *redisPanel, path string) { p.add(path, cache); p.add(path, queue) },
		"two caches": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.add(path, other(cache, func(s *api.RedisInstanceStatus) { s.Name = secondRedis }))
		},
		"two queues": func(p *redisPanel, path string) {
			p.add(path, other(queue, func(s *api.RedisInstanceStatus) { s.Name = mainRedis }))
			p.add(path, queue)
		},
		"no answer": func(p *redisPanel, path string) { p.add(path, cache); p.answers(false) },
		"full": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.add(path, queue)
			p.onServer(other(cache, func(s *api.RedisInstanceStatus) { s.Evicted, s.LimitBytes = 5, 0 }), other(queue, func(s *api.RedisInstanceStatus) { s.UsedBytes, s.Refusing = s.LimitBytes, true }))
		},
		"a full disk": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.add(path, queue)
			p.onServer(other(cache, func(s *api.RedisInstanceStatus) { s.Problem = "!" }), other(queue, func(s *api.RedisInstanceStatus) { s.Refusing, s.Problem = true, "!" }))
		},
		"refusing": func(p *redisPanel, path string) {
			p.add(path, queue)
			p.onServer(other(queue, func(s *api.RedisInstanceStatus) { s.Refusing = true }))
		},
		"almost full": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.add(path, queue)
			p.onServer(other(cache, func(s *api.RedisInstanceStatus) { s.LimitBytes *= 2 }), other(queue, func(s *api.RedisInstanceStatus) { s.UsedBytes = 60 * megabyte; s.Altered = true }))
		},
		"down": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.add(path, queue)
			p.onServer(other(cache, func(s *api.RedisInstanceStatus) { s.State = api.ServiceFailed }), other(queue, func(s *api.RedisInstanceStatus) { s.State, s.Problem = api.ServiceMissing, "!" }))
		},
		"starts, no answer": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.add(path, queue)
			p.onServer(other(cache, func(s *api.RedisInstanceStatus) { s.State, s.Problem = api.ServiceStarting, "!" }), other(queue, func(s *api.RedisInstanceStatus) { s.UsedBytes = 0 }))
		},
		"differs": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.add(path, queue)
			p.onServer(other(cache, func(s *api.RedisInstanceStatus) { s.Refuse = true }), other(queue, func(s *api.RedisInstanceStatus) { s.Refuse = false }))
		},
		"missing":  func(p *redisPanel, path string) { p.add(path, cache); p.onServer() },
		"unlisted": func(p *redisPanel, _ string) { p.onServer(cache, queue) },
		"a job waits": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.send(p.get(path), path+"/main", "memory", "512")
		},
		"being added": func(p *redisPanel, path string) { p.send(p.get(path), path) },
		"not added": func(p *redisPanel, path string) {
			p.send(p.get(path), path)
			p.finish(store.JobFailed, "!")
			p.answers(false)
		},
		"not removed": func(p *redisPanel, path string) {
			p.add(path, cache)
			p.confirm(p.send(p.get(path), path+"/main/remove"))
			p.finish(store.JobInterrupted, "!")
		},
	} {
		for _, kind := range []string{"php", "laravel", "wordpress"} {
			p := newRedisPanel(t)
			_, path := p.open("kind", kind)
			change(p, path)
			p.speaks(anotherLanguage(t))
			page := p.get(path)
			pages := []response{page}
			// Whatever a form says if it is refused. Otherwise it leads to a question, whose page has tests of its own, or to a job.
			now := page.inputs().Get("redis_version")
			for _, version := range []string{"99", now} {
				for _, form := range [][]string{{"", "name", "main", "memory", "x"}, {"", "name", "second", "memory", "9999999", "full", "remove"}, {"", "name", "second", "memory", "1", "take_over", "yes"},
					{"/main", "memory", "x"}, {"/second", "memory", "9999999"}, {"/apply"}, {"/main/remove"}, {"/main", "memory", "20", "full", "refuse"}} {
					if form[0] == "/apply" && version == now && strings.Contains(page.body, "/redis/apply") {
						continue // that would begin a job
					}
					if res := p.post(path+form[0], append(slices.Clone(form[1:]), "redis_version", version)...); res.StatusCode == 409 || res.StatusCode == 422 {
						refused++
						pages = append(pages, res)
					}
				}
			}
			for _, page := range pages {
				// The header of a site has tests of its own, but for what it says about a form.
				_, content, ok := strings.Cut(page.body, "</nav>")
				_, content, ok2 := strings.Cut(content, "</nav>")
				if found := englishOn(response{body: content}, "a.example", "main", "second", "Remove Redis main of a.example", "Add Redis to a.example", ".env", "wp-config.php", "config/database.php"); !ok || !ok2 || len(found) > 0 {
					t.Errorf("%s, %s, in English: %q", name, kind, found)
				}
			}
		}
	}
	if refused < 600 {
		t.Errorf("only %d forms were refused", refused)
	}
}

func TestTheDashboardAsksAboutTheRedisOfAllSites(t *testing.T) {
	p := newRedisPanel(t)
	asked := map[string]int{}
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpRedisStatus {
			p.mu.Lock()
			asked[string(req)]++
			p.mu.Unlock()
		}
		return inner(op, req, progress)
	})
	const sites = maxSiteQuestions + 4
	for i := range sites {
		name := fmt.Sprintf("s%d.example", i)
		site := p.activeSite(name, "kind", "php")
		if i == 0 { // has none, so nobody asks
			continue
		}
		if _, err := p.Store.AddRedis(t.Context(), site.ID, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 100, Refuse: true}, false, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	p.onServer(running(mainRedis, 100, true, 90))
	clear(asked)
	if got := strings.Count(strings.Join(shownOn(p.get("/")), "|"), ": Redis main is 90% full"); got != sites-1 || len(asked) != sites-1 || asked[`{"Domain":"s0.example"}`] != 0 {
		t.Errorf("%d warnings, asked %v", got, asked)
	}
	p.answers(false)
	wantText(t, "without an answer", p.get("/"), "the Redis of s1.example")
}

func TestReadyLines(t *testing.T) {
	cache, queue := api.RedisInstance{Name: mainRedis}, api.RedisInstance{Name: secondRedis, Refuse: true}
	other := func(instance api.RedisInstance, name ident.RedisName) api.RedisInstance {
		instance.Name = name
		return instance
	}
	const line = "'host' => env('REDIS_CACHE_HOST', env('REDIS_HOST', '127.0.0.1')),"
	for name, tt := range map[string]struct {
		preset    string
		instances []api.RedisInstance
		want      []string // the texts
		notes     string   // is among the notes
		careful   string   // what comes before the lines, or ""
	}{
		"nothing": {api.PresetLaravel, nil, nil, "", ""},
		"Laravel, a cache": {api.PresetLaravel, []api.RedisInstance{cache},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nREDIS_PASSWORD=null\nCACHE_STORE=redis"}, "REDIS_URL or REDIS_CACHE_HOST, take it out", "SESSION_DRIVER=redis or QUEUE_CONNECTION=redis, sessions and jobs would land in this Redis, which can remove them. Set those to another driver that the project can use, for example database, or add a second Redis first."},
		"Laravel, a queue": {api.PresetLaravel, []api.RedisInstance{other(queue, mainRedis)},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nREDIS_PASSWORD=null\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis"}, "REDIS_URL or REDIS_CACHE_HOST, take it out", "CACHE_STORE=redis, the cache would fill this Redis, which then takes no new jobs and sessions. Set that to another driver that the project can use, for example database, or add a second Redis first."},
		"Laravel, both": {api.PresetLaravel, []api.RedisInstance{cache, queue},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + secondSocket + "\nREDIS_PORT=0\nREDIS_PASSWORD=null\nREDIS_CACHE_HOST=" + mainSocket + "\nCACHE_STORE=redis\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis", line}, "Visitors have to log in once more", ""},
		"Laravel, both the other way round": {api.PresetLaravel, []api.RedisInstance{other(queue, mainRedis), other(cache, secondRedis)},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nREDIS_PASSWORD=null\nREDIS_CACHE_HOST=" + secondSocket + "\nCACHE_STORE=redis\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis", line}, "a line REDIS_URL, take it out", ""},
		"Laravel, two caches": {api.PresetLaravel, []api.RedisInstance{cache, other(cache, secondRedis)},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nREDIS_PASSWORD=null\nCACHE_STORE=redis"}, "These lines do not use Redis second, because both do the same", "or have Redis second above refuse new data first."},
		"Laravel, two queues": {api.PresetLaravel, []api.RedisInstance{other(queue, mainRedis), queue},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nREDIS_PASSWORD=null\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis"}, "These lines do not use Redis second", "or have Redis second above remove what was used least recently first."},
		"WordPress, a cache": {api.PresetWordPress, []api.RedisInstance{cache},
			[]string{"define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + mainSocket + "');"}, "Redis Object Cache", ""},
		"WordPress, a queue": {api.PresetWordPress, []api.RedisInstance{queue},
			[]string{"define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + secondSocket + "');"}, "Redis Object Cache", "WordPress uses Redis as a cache only. So change this one above"},
		"WordPress, both": {api.PresetWordPress, []api.RedisInstance{other(queue, mainRedis), other(cache, secondRedis)},
			[]string{"define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + secondSocket + "');"}, "only one of the two, because WordPress needs no more", ""},
		"another one": {api.PresetGeneral, []api.RedisInstance{queue},
			[]string{"$redis = new Redis();\n$redis->connect('" + secondSocket + "');"}, "enter the socket as the host and 0 as the port", ""},
		"another one, with two": {api.PresetGeneral, []api.RedisInstance{cache, other(cache, secondRedis)},
			[]string{"$redis = new Redis();\n$redis->connect('" + mainSocket + "');"}, "Each Redis has a socket of its own. These lines are for Redis main.", ""},
	} {
		site := store.Site{Spec: api.SiteSpec{Domain: domain("a.example"), User: ident.DeriveSiteUser(domain("a.example")), PHP: &api.PHPSpec{Preset: tt.preset}}}
		var lines []string
		notes, careful := "", ""
		ready := readyLinesOf(site, tt.instances)
		if len(ready) > 0 {
			for _, note := range ready[0].Notes {
				notes += texts.InEnglish(note) + "\n"
			}
			if ready[0].Careful != nil {
				careful = texts.InEnglish(ready[0].Careful)
			}
			for _, line := range ready[0].Lines {
				lines = append(lines, line.Text)
			}
		}
		if !slices.Equal(lines, tt.want) || !strings.Contains(notes, tt.notes) || !strings.Contains(careful, tt.careful) || (careful != "") != (tt.careful != "") {
			t.Errorf("%s: %q, notes %q, careful %q", name, lines, notes, careful)
		}
		// The lines for any program come last, for each kind of site.
		if len(ready) != map[string]int{api.PresetGeneral: 1}[tt.preset]+2*map[bool]int{true: 1}[tt.preset != api.PresetGeneral && tt.want != nil] ||
			len(ready) > 0 && !strings.HasPrefix(ready[len(ready)-1].Lines[0].Text, "$redis = new Redis();\n$redis->connect('/") {
			t.Errorf("%s: %d kinds", name, len(ready))
		}
	}
}

// What the page shows is what somebody copies: the text of an element that a button names.
func TestTheReadyLinesCanBeCopied(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open("kind", "laravel")
	p.add(path, running(mainRedis, 256, false, 1))
	p.add(path, running(secondRedis, 64, true, 1))
	page := p.get(path)
	copied := map[string]string{}
	for n := range page.nodes() {
		if id := attr(n, "data-copy"); id != "" {
			for m := range page.nodes() {
				if attr(m, "id") == id {
					copied[id] = m.FirstChild.Data
				}
			}
		}
	}
	for id, want := range map[string]string{
		"socket-main": mainSocket, "socket-second": secondSocket,
		"lines-env":    "REDIS_CLIENT=phpredis\nREDIS_HOST=" + secondSocket + "\nREDIS_PORT=0\nREDIS_PASSWORD=null\nREDIS_CACHE_HOST=" + mainSocket + "\nCACHE_STORE=redis\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis",
		"lines-config": "'host' => env('REDIS_CACHE_HOST', env('REDIS_HOST', '127.0.0.1')),",
	} {
		if copied[id] != want {
			t.Errorf("%s: %q", id, copied[id])
		}
	}
}

func TestRedisOfASiteThatIsBeingDeleted(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, site.Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	version := fmt.Sprint(p.redis(site).Version())
	for n := range p.get(path).nodes() {
		if n.Data == "button" && !has(n, "data-copy") && strings.HasPrefix(attr(n.Parent.Parent, "action")+attr(n.Parent.Parent.Parent, "action"), path) && !isDisabled(n) {
			t.Errorf("a button that nobody can use: %s", n.FirstChild.Data)
		}
	}
	jobs := p.jobs()
	for _, tt := range [][]string{{path, "name", "second", "memory", "64", "full", "remove"}, {path + "/main", "memory", "64", "full", "remove"}, {path + "/apply"}, {path + "/main/remove"}} {
		res := p.post(tt[0], append(tt[1:], "redis_version", version)...)
		if res.StatusCode != 409 || !strings.Contains(res.text(), "The site is being deleted, so nothing about it can be changed any more.") {
			t.Errorf("%s: %d %s", tt[0], res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("something was changed")
	}
}

// Only a site with PHP can have Redis, so a site with some stays one.
func TestASiteWithRedisKeepsItsKind(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	settings := sitePath(site) + "/settings"
	res := p.send(p.get(settings), settings, "kind", "static")
	if res.StatusCode != 422 || res.errorAt("kind") != "This site has Redis, which only sites with PHP can have. Remove it on the tab Redis first." {
		t.Errorf("%d %q", res.StatusCode, res.errorAt("kind"))
	}
	if res := p.send(p.get(settings), settings, "kind", "laravel"); !res.isQuestion() {
		t.Errorf("another kind with PHP: %d %s", res.StatusCode, res.text())
	}
	p.confirm(p.send(p.get(path), path+"/main/remove"))
	p.finish(store.JobSucceeded, "")
	p.onServer()
	if res := p.send(p.get(settings), settings, "kind", "static"); !res.isQuestion() {
		t.Errorf("after the removal: %d %s", res.StatusCode, res.text())
	}
}

// What a question says about Redis depends on whether the site has any, also on the server alone.
func TestQuestionsNameTheRedisOfASite(t *testing.T) {
	p := newRedisPanel(t)
	site, _ := p.open()
	backup := siteBackup{BackupSnapshot: api.BackupSnapshot{Place: api.BackupLocal, ID: snapID, Time: p.time}}
	ask := func(files, databases bool) string {
		t.Helper()
		redis, err := p.redisNamesOf(t.Context(), site)
		if err != nil {
			t.Fatal(err)
		}
		return inQuestion(restoreQuestion(site, api.BackupRestore{Files: files, Databases: databases}, backup, redis, hasPrograms{}, false))
	}
	deletion := func() string { return inQuestion(p.deletionOf(t.Context(), site)) }
	for _, text := range []string{ask(true, true), ask(false, true), ask(true, false), deletion()} {
		if strings.Contains(text, "Redis") {
			t.Errorf("without Redis: %s", text)
		}
	}
	p.onServer(running(mainRedis, 256, false, 1))
	for _, databases := range []bool{true, false} {
		if text := ask(true, databases); strings.Contains(text, "- Emptied: its Redis, with the jobs and sessions in it. No backup has them.") != databases || strings.Contains(text, "Its Redis stays with all of its data.") == databases {
			t.Errorf("databases %t: %s", databases, text)
		}
	}
	if text := deletion(); !strings.Contains(text, "Its Redis goes with all of its data, which is in no backup.") {
		t.Errorf("deletion: %s", text)
	}
	p.answers(false)
	if text := ask(false, true); !strings.Contains(text, "- Emptied: its Redis, if it has any, with") {
		t.Errorf("without an answer: %s", text)
	}
	if text := deletion(); !strings.Contains(text, "Any Redis that it has goes with all of its data") {
		t.Errorf("deletion without an answer: %s", text)
	}
}

// The panel shows what is in force. If the server has other settings than the panel, because a change has
// failed or root has restored an older backup, all pages say so, and whatever depends on the settings
// follows the server.
func TestOtherSettingsOnTheServer(t *testing.T) {
	const sessions = "SESSION_DRIVER=redis\nQUEUE_CONNECTION=redis"
	for name, tt := range map[string]struct {
		panel, server api.RedisInstanceStatus
		there         string // how it is on the server
		jobs          bool   // it can have jobs, so the lines are for a queue and the question says so
	}{
		"it still removes data": {running(mainRedis, 256, true, 1), running(mainRedis, 256, false, 1), "256 MB and removes data when it is full", false},
		"it still refuses":      {running(mainRedis, 256, false, 1), running(mainRedis, 256, true, 1), "256 MB and refuses new data when it is full", true},
		"less memory":           {running(mainRedis, 256, true, 1), running(mainRedis, 64, true, 1), "64 MB and refuses new data when it is full", true},
	} {
		p := newRedisPanel(t)
		site, path := p.open("kind", "laravel")
		p.add(path, tt.panel)
		difference := "Redis main has other settings on the server than in the panel. There it has " + tt.there + "."
		for _, page := range []response{p.get(path), p.get(sitePath(site) + "/server"), p.get("/")} {
			if strings.Contains(page.text(), "other settings") {
				t.Fatalf("%s: a difference where there is none: %s", name, page.text())
			}
		}
		p.onServer(tt.server)
		page := p.get(path)
		wantText(t, name, page, "main Other settings", "On the server it has "+tt.there+".", "The Redis on the server is not as the panel lists it.", "Apply it again")
		if strings.Contains(page.body, sessions) != tt.jobs {
			t.Errorf("%s: the lines: %s", name, page.text())
		}
		overview := p.get(sitePath(site) + "/server")
		wantText(t, name+", overview", overview, "Something is wrong", "The Redis on the server is not as the panel lists it.", "Other settings : main")
		if strings.Contains(overview.body, "/apply") {
			t.Errorf("%s: the overview: %s", name, overview.text())
		}
		wantText(t, name+", dashboard", p.get("/"), "a.example: Redis main has other settings than in the panel", difference)
		question := p.send(page, path+"/main/remove")
		if !question.isQuestion() || strings.Contains(question.text(), "Jobs that still wait in it never run") != tt.jobs {
			t.Errorf("%s: the question: %s", name, question.text())
		}

		// While a job of it is going on, that is only a matter of time.
		question = p.send(page, path+"/apply")
		if code := strings.Contains(question.body, `name="`+codeField+`"`); code != (tt.jobs && !tt.panel.Refuse) {
			t.Errorf("%s: a code is needed: %t", name, code)
		}
		if res := p.confirm(question); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		for _, page := range []response{p.get(path), p.get(sitePath(site) + "/server"), p.get("/")} {
			if strings.Contains(page.text(), "other settings") {
				t.Errorf("%s: a difference while the job waits: %s", name, page.text())
			}
		}
	}
}

func TestAnInstanceThatIsMissingIsSaidEverywhere(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	p.onServer()
	overview := p.get(sitePath(site) + "/server")
	wantText(t, "overview", overview, "Something is wrong", "The Redis on the server is not as the panel lists it.", "Not on the server : main")
	home := p.get("/")
	wantText(t, "dashboard", home, "a.example: Redis main is not on the server", "Apply it again on the tab Redis.")
	if !strings.Contains(home.body, `href="`+path+`"`) {
		t.Error("the dashboard does not lead to the tab")
	}
	// A site that is not there at all lacks this as well, which nobody has to read.
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
		}
		return inner(op, req, progress)
	})
	home = p.get("/")
	wantText(t, "a missing site", home, "a.example is not on this server any more")
	if strings.Contains(home.text(), "Redis main") {
		t.Errorf("a missing site: %s", home.text())
	}
}

// With CONFIG SET a site changes only what its instance does until it starts again.
func TestALimitThatTheSiteHasSetIsNoDifference(t *testing.T) {
	for limit, shows := range map[int64]string{100 * megabyte: "The site itself has set its limit to 100.0 MB, which", 0: "The site itself has taken its limit away, which", 256 * megabyte: ""} {
		p := newRedisPanel(t)
		site, path := p.open()
		status := running(mainRedis, 256, true, 1)
		p.add(path, status)
		status.LimitBytes = limit
		p.onServer(status)
		page := p.get(path)
		if !strings.Contains(page.text(), shows) || strings.Contains(page.text(), "The site itself") != (shows != "") {
			t.Errorf("%d: %s", limit, page.text())
		}
		for _, page := range []response{page, p.get(sitePath(site) + "/server"), p.get("/")} {
			if strings.Contains(page.text(), "other settings on the server") || strings.Contains(page.body, "redis/apply") {
				t.Errorf("%d is a difference: %s", limit, page.text())
			}
		}
	}
}

// Without an answer, nobody knows whether an instance has jobs.
func TestTheQuestionOfARemovalWithoutAnAnswer(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	p.answers(false)
	question := p.send(p.get(path), path+"/main/remove")
	wantText(t, "without an answer", question, "The server does not say right now what it is for. If jobs still wait in it, they never run")
}

// The page could not show it, so nobody knows that it is there, with a queue in it for example.
func TestAddingTakesOverNothingThatThePageHasNotShown(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.onServer(running(mainRedis, 512, true, 3))
	p.answers(false)
	page := p.get(path)
	p.answers(true)
	jobs := p.jobs()
	res := p.send(page, path)
	if res.StatusCode != 409 || p.jobs() != jobs || len(p.redis(site).Instances) != 0 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	wantText(t, "the answer", res, "The server has Redis main already, which the page did not show. So nothing was done.", "Only on the server main", "Take over")
	if form := res.form(path); form.Get("memory") != "512" || form.Get("full") != "refuse" || form.Get("take_over") != "yes" {
		t.Errorf("the form is not that of the instance: %v", form)
	}

	// If the agent is silent then as well, the request tells it what the page has not known.
	p.answers(false)
	if res := p.send(page, path); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if _, req := p.lastRequest(); !slices.Equal(req.New, []ident.RedisName{mainRedis}) {
		t.Errorf("%+v", req)
	}
	// Nothing about it can be asked for before that has ended, or the next request would do it.
	refused := func(when, says string) {
		t.Helper()
		page, jobs := p.get(path), p.jobs()
		wantText(t, when, page, says)
		version := fmt.Sprint(p.redis(site).Version())
		for _, tt := range [][]string{{path, "name", "second", "memory", "64", "full", "remove"}, {path + "/main", "memory", "64", "full", "remove"}, {path + "/apply"}, {path + "/main/remove"}} {
			if res := p.post(tt[0], append(tt[1:], "redis_version", version)...); res.StatusCode != 409 || !strings.Contains(res.text(), says) {
				t.Errorf("%s: %s: %d", when, tt[0], res.StatusCode)
			}
		}
		if p.jobs() != jobs {
			t.Errorf("%s: something was asked for", when)
		}
	}
	p.answers(true)
	refused("while it is being added", "Redis main is being added. The Redis of this site can be changed once that has ended.")
	p.finish(store.JobFailed, "the server has Redis main of a.example already")
	p.answers(false)
	refused("after that has failed, without an answer", "Redis main was to be added, but that failed or was interrupted, and it is not known what the server has of it.")
	p.answers(true)
	page = p.get(path)
	wantText(t, "after that has failed", page, "On the server it has 512 MB and refuses new data when it is full.")
	if res := p.confirm(p.send(page, path+"/apply")); res.StatusCode != 303 {
		t.Fatalf("apply: %d %s", res.StatusCode, res.text())
	}
	if _, req := p.lastRequest(); req.New != nil {
		t.Errorf("somebody has seen it now: %+v", req)
	}
}

// Between the look at a site and the change, another tab can have changed it.
func TestTheKindChangesInBetween(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	during := func(op string, time int32, change func()) { // of the times that the agent is asked for op
		inner, times := p.agent, new(atomic.Int32)
		p.setAgent(func(asked string, req json.RawMessage, progress rpc.Progress) (any, error) {
			if asked == op && times.Add(1) == time {
				change()
			}
			return inner(asked, req, progress)
		})
	}
	page := p.get(path)
	during(api.OpRedisStatus, 1, func() {
		if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Kind, spec.PHP = api.KindStatic, nil }, "x", 0, p.time); err != nil {
			t.Error(err)
		}
	})
	if res := p.send(page, path); res.StatusCode != 404 || len(p.redis(site).Instances) != 0 {
		t.Errorf("Redis for a static site: %d", res.StatusCode)
	}

	p = newRedisPanel(t)
	site, _ = p.open()
	settings := sitePath(site) + "/settings"
	question := p.send(p.get(settings), settings, "kind", "static")
	added := false
	during(api.OpRedisStatus, 2, func() { // the first look is before the code is used up, the second one after
		added = true
		if _, err := p.Store.AddRedis(t.Context(), site.ID, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 64}, false, "x", 0, p.time); err != nil {
			t.Error(err)
		}
	})
	res := p.confirm(question)
	if res.StatusCode != 422 || res.errorAt("kind") != texts.InEnglish(kindWithRedis()) || !added {
		t.Errorf("a static site with Redis: %d %q", res.StatusCode, res.errorAt("kind"))
	}
	if p.site().Spec.PHP == nil {
		t.Error("the site has Redis and no PHP")
	}
}

func TestTheFixedLimitWithoutTheMemoryOfTheServer(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.change(func() { p.memory = 0 })
	jobs := p.jobs()
	for _, memory := range []string{"9000000000000", fmt.Sprint(api.RedisMemoryLimit + 1)} {
		if res := p.send(p.get(path), path, "memory", memory); res.StatusCode != 422 || !strings.Contains(res.errorAt("memory-main"), "At most 1048576 MB are possible") || p.jobs() != jobs {
			t.Errorf("%s: %d %q", memory, res.StatusCode, res.errorAt("memory-main"))
		}
	}
}

// Nobody is told that the server has no Redis if that is not known.
func TestWhetherTheServerHasRedisIsNotKnown(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.change(func() { p.state.Version, p.state.Unclear = "", true })
	if text := p.get(path).text(); strings.Contains(text, "This server has no Redis yet") {
		t.Error(text)
	}
}

func TestWordPressNeedsOnlyOneRedis(t *testing.T) {
	const says = "WordPress needs only one. The second one is for programs of your own."
	for _, kind := range []string{"wordpress", "laravel"} {
		p := newRedisPanel(t)
		_, path := p.open("kind", kind)
		if strings.Contains(p.get(path).text(), says) {
			t.Errorf("%s: about the first one", kind)
		}
		p.add(path, running(mainRedis, 256, false, 1))
		if strings.Contains(p.get(path).text(), says) != (kind == "wordpress") {
			t.Errorf("%s: about the second one", kind)
		}
	}
}

// Sites whose agent hangs must not add up, and the agent gets only so many questions at once.
func TestTheDashboardDoesNotWaitForEverySite(t *testing.T) {
	p := newRedisPanel(t)
	p.agentTimeout = time.Second // so that a busy machine makes no difference
	const sites = 2*maxSiteQuestions + 3
	for i := range sites {
		site := p.activeSite(fmt.Sprintf("s%d.example", i), "kind", "php")
		if _, err := p.Store.AddRedis(t.Context(), site.ID, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 100}, false, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	var now, most atomic.Int32
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op != api.OpRedisStatus {
			return inner(op, req, progress)
		}
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(2 * p.agentTimeout)
		now.Add(-1)
		return api.RedisStatus{}, nil
	})
	began := time.Now()
	home := p.get("/")
	if took := time.Since(began); took > 5*p.agentTimeout/2 { // each further turn would take as long again
		t.Errorf("the dashboard has taken %s", took)
	}
	if n := most.Load(); n != maxSiteQuestions {
		t.Errorf("%d sites were asked about at once, want %d", n, maxSiteQuestions)
	}
	wantText(t, "sites without a turn", home, "The server did not answer in time.")
	for i := range sites {
		if !strings.Contains(home.text(), fmt.Sprintf("the Redis of s%d.example", i)) {
			t.Errorf("nothing is said about site %d", i)
		}
	}
}

// While a job changes the site, its Redis can be anything.
func TestRedisOfASiteWhoseJobRuns(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.add(path, running(mainRedis, 256, true, 1))
	p.onServer(running(secondRedis, 100, true, 95))
	if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), nil, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	if row := p.overviewRow(site, "Redis"); row != "Not on the server : main" {
		t.Errorf("the overview says %q", row)
	}
	home := p.get("/")
	if about := strings.Join(shownOn(home), "|"); strings.Contains(about, "Redis") {
		t.Errorf("the dashboard warns: %s", about)
	}
	for what, page := range map[string]response{"the tab": p.get(path), "the dashboard": home} {
		for _, text := range []string{"is not on the server", "Only on the server", "95% full"} {
			if strings.Contains(page.text(), text) || what == "the tab" && strings.Contains(page.body, "status-red") {
				t.Errorf("%s says %q", what, text)
			}
		}
	}
}

func TestTheRedisOfASiteThatOnlyTheServerHas(t *testing.T) {
	p := newRedisPanel(t)
	p.onServer(running(mainRedis, 256, true, 1))
	inner := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteStatus {
			return api.SiteState{Exists: true}, nil
		}
		return inner(op, req, progress)
	})
	// Without PHP, no tab could remove it.
	res := p.createSite("domain", "a.example", "kind", "static")
	if res.StatusCode != 422 || !strings.Contains(res.errorAt("kind"), "The server has this site already, with Redis") {
		t.Errorf("static: %d %q", res.StatusCode, res.errorAt("kind"))
	}
	res = p.createSite("domain", "a.example", "kind", "php")
	wantText(t, "the question", res, "Any Redis that it has stays as well, and the tab Redis offers to take it over.")
	p.onServer()
	if res := p.createSite("domain", "a.example", "kind", "static"); !res.isQuestion() || strings.Contains(res.text(), "Any Redis") {
		t.Errorf("without Redis: %d %s", res.StatusCode, res.text())
	}
}

func TestANewBeginningNamesTheRedis(t *testing.T) {
	for _, some := range []bool{true, false} {
		p := newRedisPanel(t)
		site, path := p.open()
		if some {
			p.add(path, running(mainRedis, 256, true, 1))
		}
		inner := p.agent
		p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
			if op == api.OpSiteCheck {
				return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
			}
			return inner(op, req, progress)
		})
		question := p.post(sitePath(site)+"/recreate", "version", fmt.Sprint(site.Version()))
		wantText(t, "the question", question, map[bool]string{true: "The cron jobs, SSH keys and Redis that the panel still lists", false: "The cron jobs and SSH keys that the panel still lists"}[some])
	}
}

// Without an answer of the server, nobody can say which lines are right, whatever has become of the last job:
// that can have been about the other instance. Sessions and jobs would land in one that removes data.
func TestNoLinesWithoutAnAnswer(t *testing.T) {
	const what = "The lines for the settings of the site are here again once it is."
	for _, status := range []store.JobStatus{store.JobSucceeded, store.JobFailed, store.JobInterrupted, store.JobQueued} {
		p := newRedisPanel(t)
		_, path := p.open("kind", "laravel")
		p.add(path, running(mainRedis, 256, false, 1))
		p.add(path, running(secondRedis, 256, true, 1))
		p.send(p.get(path), path+"/main", "full", "refuse")
		p.finish(store.JobFailed, "x")
		if res := p.send(p.get(path), path+"/second", "memory", "128"); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		if status != store.JobQueued {
			p.finish(status, "x")
		}
		if page := p.get(path); !strings.Contains(page.body, "SESSION_DRIVER=redis") || strings.Contains(page.text(), what) {
			t.Errorf("%s: no lines although the server answers", status)
		}
		p.answers(false)
		if page := p.get(path); strings.Contains(page.body, "SESSION_DRIVER=redis") || !strings.Contains(page.text(), what) {
			t.Errorf("%s: lines without an answer, or not a word about them", status)
		}
	}
}

// A form is about one instance. Another one that is not as the panel shows it stays as it is, for example a
// queue that a restore has brought back, which the panel would make a cache.
func TestAFormChangesOnlyItsOwnInstance(t *testing.T) {
	cache := running(mainRedis, 256, false, 1)
	for name, tt := range map[string]struct {
		send func(p *redisPanel, page response, path string) response
		want string // of the request
	}{
		"add": {func(p *redisPanel, page response, path string) response { return p.send(page, path) },
			`"Instances":[{"Name":"second","MemoryMB":256,"Refuse":true}],"Remove":[],"New":["second"]}`},
		"save": {func(p *redisPanel, page response, path string) response {
			return p.send(page, path+"/second", "memory", "128")
		}, `"Instances":[{"Name":"second","MemoryMB":128,"Refuse":true}],"Remove":[]}`},
		"remove": {func(p *redisPanel, page response, path string) response {
			return p.confirm(p.send(page, path+"/second/remove"))
		}, `"Instances":null,"Remove":["second"]}`},
		"take over": {func(p *redisPanel, page response, path string) response {
			return p.post(path, "redis_version", page.form(path).Get("redis_version"), "name", "second", "memory", "64", "full", "refuse", "take_over", "yes")
		}, `"Instances":[{"Name":"second","MemoryMB":64,"Refuse":true}],"Remove":[]}`},
	} {
		p := newRedisPanel(t)
		_, path := p.open()
		p.add(path, cache)
		if name == "save" || name == "remove" {
			p.add(path, running(secondRedis, 64, true, 1))
		}
		server := []api.RedisInstanceStatus{running(mainRedis, 512, true, 3)} // with jobs in it
		if name != "add" {
			server = append(server, running(secondRedis, 64, true, 1))
		}
		p.onServer(server...)
		page := p.get(path)
		wantText(t, name, page, "main Other settings", "On the server it has 512 MB")
		if res := tt.send(p, page, path); res.StatusCode != 303 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
			continue
		}
		if job, _ := p.lastRequest(); !strings.HasSuffix(string(job.Payload), tt.want) {
			t.Errorf("%s: %s, want %s", name, job.Payload, tt.want)
		}
		// The difference is still there afterwards, and said.
		p.finish(store.JobSucceeded, "")
		wantText(t, name+", afterwards", p.get(path), "main Other settings", "Apply it again")
	}
}

// To apply all again changes what is different, so the question before it says what that is.
func TestApplyingAgainSaysWhatItChanges(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, true, 1))
	p.add(path, running(secondRedis, 64, false, 1))
	p.onServer(running(mainRedis, 128, false, 1))
	question := p.send(p.get(path), path+"/apply")
	wantText(t, "a difference and one that is missing", question,
		"Redis main gets 256 MB and refuses new data when it is full. At present it has 128 MB and removes data when it is full.",
		"Redis second is set up, without any data.")
	if strings.Contains(question.text(), "can be lost") {
		t.Errorf("nothing is lost: %s", question.text())
	}
	// Something has changed since somebody has read that.
	p.onServer(running(mainRedis, 64, false, 1))
	jobs := p.jobs()
	if res := p.agree(question, path+"/apply"); res.StatusCode != 409 || p.jobs() != jobs || !strings.Contains(res.text(), "On the server it has 64 MB") {
		t.Errorf("another question than was read: %d %s", res.StatusCode, res.text())
	}
	if res := p.agree(p.send(p.get(path), path+"/apply"), path+"/apply"); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobFailed, "x")
	p.onServer(running(mainRedis, 256, true, 1), running(secondRedis, 64, false, 1))
	if res := p.send(p.get(path), path+"/apply"); res.StatusCode != 303 {
		t.Errorf("a question about nothing: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	p.confirm(p.send(p.get(path), path+"/second/remove"))
	p.finish(store.JobFailed, "x")
	wantText(t, "a removal", p.send(p.get(path), path+"/apply"), "Redis second is removed with all of its data.")
	// Nobody can say what it would change.
	p.answers(false)
	jobs = p.jobs()
	if res := p.send(p.get(path), path+"/apply"); res.StatusCode != 409 || p.jobs() != jobs || !strings.Contains(res.text(), "The server does not say right now what it has, so nothing was done. Try again in a moment.") {
		t.Errorf("without an answer: %d %s", res.StatusCode, res.text())
	}
}

// An instance that refuses new data can have jobs and sessions. Whatever makes it one that removes data asks
// first, whether somebody has chosen that or only applies all again.
func TestMakingACacheOfAQueueTakesACode(t *testing.T) {
	const unknown = "The server does not say right now what Redis main of a.example has. What does not fit into 256 MB goes at once. From then on, it removes what was used least recently once it is full: jobs that wait in it and sessions can be lost."
	const loses = "Redis main of a.example keeps all that it has now. From then on, it removes what was used least recently once it is full: jobs that wait in it and sessions can be lost."
	for name, silent := range map[string]bool{"save": false, "save, without an answer": true, "apply": false, "take over": false, "take over, without an answer": true} {
		p := newRedisPanel(t)
		_, path := p.open()
		queue, action := running(mainRedis, 256, true, 1), path+"/main"
		fields := []string{"full", "remove"}
		switch name {
		case "apply":
			p.add(path, running(mainRedis, 256, false, 1))
			action, fields = path+"/apply", nil
		case "take over", "take over, without an answer":
			action, fields = path, []string{"name", "main", "memory", "256", "full", "remove", "take_over", "yes"}
		default:
			p.add(path, queue)
		}
		p.onServer(queue)
		page := p.get(path)
		p.answers(!silent) // since the page was opened
		jobs := p.jobs()
		question := p.send(page, action, fields...)
		if !question.isQuestion() || p.jobs() != jobs {
			t.Fatalf("%s: %d, not asked: %s", name, question.StatusCode, question.text())
		}
		wantText(t, name, question, map[bool]string{false: loses, true: unknown}[silent])
		if res := p.submit(action, question.form(action)); !res.isQuestion() || !strings.Contains(res.body, `name="`+codeField+`"`) || p.jobs() != jobs {
			t.Errorf("%s: without a code: %d %s", name, res.StatusCode, res.text())
		}
		if res := p.confirm(question); res.StatusCode != 303 || p.jobs() != jobs+1 {
			t.Errorf("%s: with a code: %d %s", name, res.StatusCode, res.text())
		}
		if _, req := p.lastRequest(); name != "apply" && (len(req.Instances) != 1 || req.Instances[0] != (api.RedisInstance{Name: mainRedis, MemoryMB: 256})) {
			t.Errorf("%s: %+v", name, req)
		}
	}
	// What does not fit any more goes at once, which is not "keeps all that it has now". That does not depend on what is in use
	// right now: a Redis at work changes that all the time, and nobody could confirm a question about it.
	const less = "Redis main of a.example has less room from then on: 128 MB. Whatever it has in use beyond that goes at once, first what was used least recently: jobs that wait in it and sessions can be lost. The tab Redis says how much it has in use."
	for name, tt := range map[string]struct {
		memory int // on the server
		change func(one *api.RedisInstanceStatus)
		says   string
	}{
		"less":                  {129, func(*api.RedisInstanceStatus) {}, less},
		"the same":              {128, func(*api.RedisInstanceStatus) {}, loses},
		"more":                  {127, func(*api.RedisInstanceStatus) {}, loses},
		"less, does not run":    {256, func(one *api.RedisInstanceStatus) { one.State, one.UsedBytes, one.LimitBytes = api.ServiceFailed, 0, 0 }, less},
		"the site has set more": {64, func(one *api.RedisInstanceStatus) { one.LimitBytes, one.Altered = 129*megabyte, true }, less},
		"the site has no limit": {64, func(one *api.RedisInstanceStatus) { one.LimitBytes, one.Altered = 0, true }, less},
	} {
		for _, action := range []string{"/main", "/apply"} {
			p := newRedisPanel(t)
			_, path := p.open()
			p.add(path, running(mainRedis, 128, false, 1))
			one := running(mainRedis, tt.memory, true, 60)
			tt.change(&one)
			p.onServer(one)
			question := p.send(p.get(path), path+action)
			if wantText(t, name+action, question, tt.says); !question.isQuestion() || tt.says == less && strings.Contains(question.text(), "keeps all") {
				t.Errorf("%s%s: %s", name, action, question.text())
			}
			if one.State == api.ServiceRuns {
				one.UsedBytes += 77777
				one.Evicted++
				p.onServer(one)
			}
			if res := p.confirm(question); res.StatusCode != 303 {
				t.Errorf("%s%s: it goes on working, and the answer is %d %s", name, action, res.StatusCode, res.text())
			}
		}
	}
	// The other direction loses nothing.
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	if res := p.send(p.get(path), path+"/main", "full", "refuse"); res.StatusCode != 303 {
		t.Errorf("a queue of a cache: %d", res.StatusCode)
	}
}

// The site has no instance in the list any more, but the server still has it, with its data.
func TestARemovalThatHasFailedIsSaidEverywhere(t *testing.T) {
	for _, status := range []store.JobStatus{store.JobFailed, store.JobInterrupted} {
		p := newRedisPanel(t)
		site, path := p.open()
		p.add(path, running(mainRedis, 256, true, 230))
		p.confirm(p.send(p.get(path), path+"/main/remove"))
		says := "Redis main was to be removed, but is still there with its data."
		if page := p.get("/"); strings.Contains(page.text(), "was to be removed") {
			t.Errorf("while the job waits: %s", page.text())
		}
		p.wantRow(site, "Redis", "The last change of the Redis of this site is being applied.", "Being removed : main")
		p.finish(status, "x")
		page := p.get("/")
		wantText(t, string(status), page, says)
		if strings.Contains(page.text(), "Redis main is 89% full") {
			t.Errorf("nobody has to give it more memory: %s", page.text())
		}
		p.wantRow(site, "Redis", "Remove Redis main of a.example: this job ", "Not removed : main")
		p.answers(false)
		wantText(t, "the dashboard without an answer", p.get("/"), "the Redis of a.example")
		p.answers(true)
		p.onServer() // it is gone nevertheless
		if page := p.get("/"); strings.Contains(page.text(), "was to be removed") || strings.Contains(page.text(), "was not removed") {
			t.Errorf("%s, gone: %s", status, page.text())
		}
		if row := p.overviewRow(site, "Redis"); row == "" || strings.Contains(row, "Not removed") {
			t.Errorf("%s, gone: %s", status, row)
		}
	}
}

// During a change, the instance has its new limit before the agent has noted it.
func TestNobodyIsBlamedForALimitDuringAChange(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, true, 1))
	if res := p.send(p.get(path), path+"/main", "memory", "512"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	status := running(mainRedis, 256, true, 1)
	status.LimitBytes, status.Altered = 512*megabyte, true
	p.onServer(status)
	const blames = "The site itself has set its limit to 512.0 MB"
	if text := p.get(path).text(); strings.Contains(text, "The site itself") || !strings.Contains(text, "main Being changed") || !strings.Contains(text, "Its new settings do not count yet.") {
		t.Error(text)
	}
	p.finish(store.JobSucceeded, "")
	if text := p.get(path).text(); !strings.Contains(text, blames) {
		t.Errorf("without a job: %s", text)
	}
}

// A job can end well while an instance still reads its data. The page shows once it is ready.
func TestThePageWaitsForAnInstanceThatStarts(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, true, 1))
	const polls = `hx-trigger="every 5s"`
	if page := p.get(path); strings.Contains(page.body, polls) {
		t.Errorf("a page that waits for nothing: %s", page.body)
	}
	starting := api.RedisInstanceStatus{RedisInstance: running(mainRedis, 256, true, 0).RedisInstance, State: api.ServiceStarting, Problem: "It is reading its data and takes nothing yet."}
	p.onServer(starting)
	page := p.get(path)
	wantText(t, "while it starts", page, "main Starting", "It is reading its data and takes nothing yet. This page shows once it is ready.")
	if !strings.Contains(page.body, `hx-get="`+path+`/wait" `+polls) || strings.Contains(page.text(), "Apply it again") {
		t.Errorf("while it starts: %s", page.body)
	}
	if res := p.get(path + "/wait"); res.StatusCode != 204 || res.Header.Get("HX-Refresh") != "" {
		t.Errorf("while it starts: %d", res.StatusCode)
	}
	p.answers(false) // for a moment
	if res := p.get(path + "/wait"); res.StatusCode != 204 {
		t.Errorf("without an answer: %d", res.StatusCode)
	}
	p.answers(true)
	p.onServer(running(mainRedis, 256, true, 1))
	if res := p.get(path + "/wait"); res.Header.Get("HX-Refresh") != "true" {
		t.Errorf("once it is ready: %d", res.StatusCode)
	}
	// The end of a job comes first.
	p.onServer(starting)
	if res := p.send(p.get(path), path+"/main", "memory", "512"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	if page := p.get(path); strings.Contains(page.body, polls) || strings.Count(page.body, "hx-trigger") != 1 {
		t.Errorf("while a job waits: %s", page.body)
	}
	// An answer to a form is not loaded again.
	p.finish(store.JobSucceeded, "")
	if page := p.send(p.get(path), path+"/main", "memory", "x"); page.StatusCode != 422 || strings.Contains(page.body, polls) {
		t.Errorf("an answer to a form: %d", page.StatusCode)
	}
}
