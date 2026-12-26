package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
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

// onServer makes these all that the server has.
func (p *redisPanel) onServer(instances ...api.RedisInstanceStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Instances = instances
}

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
		wantText(t, "empty", page, "Redis keeps data in the memory of the server", "Only this site reaches it", "Add Redis", "From 16 to 2000 MB")
		form := page.form(path)
		if form.Get("name") != "main" || form.Get("memory") != "256" || form.Get("full") != "remove" {
			t.Errorf("%v: the form has %v", fields, form)
		}
		for _, text := range []string{"This server has no Redis yet", "Use it in the site", "Remove Redis", "only on the server"} {
			if strings.Contains(page.text(), text) {
				t.Errorf("%v: an empty tab says %q", fields, text)
			}
		}
		p.state.Version = ""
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
	wantText(t, "while it waits", page, "The last change of the Redis of this site is being applied", "Redis main", mainSocket)
	if !strings.Contains(page.body, fmt.Sprintf(`hx-get="%s/wait?job=%d"`, path, job.ID)) || strings.Contains(page.text(), "not on the server") || strings.Contains(page.body, path+"/apply") {
		t.Errorf("while it waits: %s", page.body)
	}
	p.finish(store.JobSucceeded, "")
	if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+path+`"`) || !strings.Contains(done.text(), "Go to the tab Redis of a.example") {
		t.Errorf("the job does not lead to the tab: %s", done.text())
	}

	p.onServer(running(mainRedis, 256, false, 12))
	page = p.get(path)
	wantText(t, "one", page, "State Running", "Memory in use 12.0 MB of 256.0 MB (4%)", "Socket "+mainSocket, "Add a second Redis", "One Redis cannot do both")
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
	if want := []api.RedisInstance{cache, {Name: secondRedis, MemoryMB: 128, Refuse: true}}; job.Title != "Change the Redis of a.example" || !slices.Equal(req.Instances, want) || len(req.Remove) != 0 {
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
	p.silent, p.memory = true, 0
	page := p.get(path)
	wantText(t, "without answers", page, "It is therefore not known how the Redis of this site is.", "At least 16 MB.")
	if res := p.send(page, first, "memory", "9000", "full", "refuse"); res.StatusCode != 303 {
		t.Errorf("without answers: %d %s", res.StatusCode, res.text())
	}
}

// On a small server, the proposal is one that the form accepts.
func TestTheProposedMemoryIsPossible(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.memory = 400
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
	if res.StatusCode != 303 || job.Title != "Remove Redis main of a.example" || !slices.Equal(req.Remove, []ident.RedisName{mainRedis}) || len(req.Instances) != 1 || req.Instances[0].Name != secondRedis {
		t.Fatalf("%d, %+v, %+v", res.StatusCode, job, req)
	}
	p.wantAudit(fmt.Sprintf("admin | redis.apply | a.example Redis main removed | %s | queued as job %d", clientIP, job.ID))

	// It goes, but has not succeeded: nobody can add one with this name, which would get its data.
	if page := p.get(path); strings.Contains(page.text(), "Add a second") || strings.Contains(page.text(), "only on the server") {
		t.Errorf("while it goes: %s", page.text())
	}
	p.finish(store.JobFailed, "The disk is full.")
	page := p.get(path)
	wantText(t, "a removal that has failed", page, "Remove Redis main of a.example: this job failed.", "The disk is full.", "Redis main, only on the server", "It was to be removed, but that has not worked, so it goes on running with its data.")
	if strings.Contains(page.text(), "Add a second") || strings.Contains(page.text(), "Take over") {
		t.Errorf("a name that is still taken: %s", page.text())
	}
	// The server may say nothing about it, and the store refuses its name nevertheless.
	p.silent = true
	if text := p.get(path).text(); strings.Contains(text, "Add a second") {
		t.Errorf("a name that is still taken, without an answer: %s", text)
	}
	p.silent = false
	if res := p.send(page, path+"/apply"); res.StatusCode != 303 {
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
	p.silent = true
	if res := p.post(path+"/main/remove", "redis_version", "1"); res.StatusCode != 503 {
		t.Errorf("one that nobody knows about: %d", res.StatusCode)
	}
}

func TestRedisThatOnlyTheServerHas(t *testing.T) {
	p := newRedisPanel(t)
	site, path := p.open()
	p.onServer(running(mainRedis, 512, true, 3))
	page := p.get(path)
	wantText(t, "unknown to the panel", page, "Redis main, only on the server", "The panel does not know this one", "Memory in use 3.0 MB of 512.0 MB", "Take over")
	// The first form of the page is that of the instance, and the other one has the other name.
	form := page.form(path)
	if !slices.Equal(form["name"], []string{"main", "second"}) || !slices.Equal(form["memory"], []string{"512", "256"}) || !slices.Equal(form["full"], []string{"refuse", "remove"}) {
		t.Errorf("the forms have %v", form)
	}
	if res := p.post(path, "redis_version", "0", "name", "main", "memory", "512", "full", "refuse"); res.StatusCode != 303 {
		t.Fatalf("take over: %d %s", res.StatusCode, res.text())
	}
	if _, req := p.lastRequest(); len(req.Remove) != 0 || len(req.Instances) != 1 {
		t.Errorf("%+v", req)
	}
	p.finish(store.JobSucceeded, "")
	if text := p.get(path).text(); strings.Contains(text, "only on the server") || len(p.redis(site).Instances) != 1 {
		t.Errorf("afterwards: %s", text)
	}

	// Another one goes without being taken over.
	p.onServer(running(mainRedis, 512, true, 3), running(secondRedis, 32, false, 3))
	if res := p.confirm(p.send(p.get(path), path+"/second/remove")); res.StatusCode != 303 {
		t.Fatalf("remove: %d %s", res.StatusCode, res.text())
	}
	if _, req := p.lastRequest(); !slices.Equal(req.Remove, []ident.RedisName{secondRedis}) || len(req.Instances) != 1 {
		t.Errorf("%+v", req)
	}
}

func TestRedisThatTheServerDoesNotHave(t *testing.T) {
	p := newRedisPanel(t)
	_, path := p.open()
	p.add(path, running(mainRedis, 256, false, 1))
	p.onServer()
	page := p.get(path)
	wantText(t, "missing", page, "The server does not have all that is listed here.", "It is not on the server.", "Apply it again")
	if strings.Contains(page.text(), "Use it in the site") {
		t.Error("lines for one that is not there")
	}
	if res := p.send(page, path+"/apply"); res.StatusCode != 303 {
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
		"almost full":          {full(85), "Almost full", "orange", "Redis main is 85% full", "Once it is full, it takes no new data", true},
		"a cache that is full": {with(running(mainRedis, 100, false, 100), func(s *api.RedisInstanceStatus) { s.Evicted = 7 }), "Running", "green", "", "Removed 7 entries since its last start, because it was full", true},
		"one entry went":       {with(running(mainRedis, 100, false, 100), func(s *api.RedisInstanceStatus) { s.Evicted = 1 }), "Running", "green", "", "Removed 1 entry since", true},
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
			s.LimitBytes, s.Problem = 0, "The site has given it other settings, which hold until it starts again."
		}), "Running", "green", "", "The site has given it other settings", true},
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
		wantText(t, name, page, "State "+tt.label, tt.says)
		if !strings.Contains(page.body, `status-`+tt.class+`"><span class="status-dot" aria-hidden="true"></span>`+tt.label) {
			t.Errorf("%s: the label is not %s", name, tt.class)
		}
		if n := strings.Count(page.text(), tt.says); n != 1 {
			t.Errorf("%s: the page says %q %d times", name, tt.says, n)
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
		// The overview has those that do not run among the differences.
		overview := p.get(sitePath(site) + "/server")
		if notes := strings.Contains(overview.text(), "Redis main"); notes != (tt.warns != "" && tt.status.State == api.ServiceRuns) {
			t.Errorf("%s: the overview says %s", name, overview.text())
		}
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
	const sites = maxRedisAsks + 4
	for i := range sites {
		name := fmt.Sprintf("s%d.example", i)
		site := p.activeSite(name, "kind", "php")
		if i == 0 { // has none, so nobody asks
			continue
		}
		if _, err := p.Store.AddRedis(t.Context(), site.ID, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 100, Refuse: true}, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	p.onServer(running(mainRedis, 100, true, 90))
	clear(asked)
	if got := strings.Count(p.get("/").body, ": Redis main is 90% full</strong>"); got != sites-1 || len(asked) != sites-1 || asked[`{"Domain":"s0.example"}`] != 0 {
		t.Errorf("%d warnings, asked %v", got, asked)
	}
	p.silent = true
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
	}{
		"nothing": {api.PresetLaravel, nil, nil, ""},
		"Laravel, a cache": {api.PresetLaravel, []api.RedisInstance{cache},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nCACHE_STORE=redis"}, "Sessions and the queue stay where they are"},
		"Laravel, a queue": {api.PresetLaravel, []api.RedisInstance{other(queue, mainRedis)},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis"}, "The cache stays where it is"},
		"Laravel, both": {api.PresetLaravel, []api.RedisInstance{cache, queue},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + secondSocket + "\nREDIS_PORT=0\nREDIS_CACHE_HOST=" + mainSocket + "\nCACHE_STORE=redis\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis", line}, "Visitors have to log in once more"},
		"Laravel, both the other way round": {api.PresetLaravel, []api.RedisInstance{other(queue, mainRedis), other(cache, secondRedis)},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nREDIS_CACHE_HOST=" + secondSocket + "\nCACHE_STORE=redis\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis", line}, ""},
		"Laravel, two caches": {api.PresetLaravel, []api.RedisInstance{cache, other(cache, secondRedis)},
			[]string{"REDIS_CLIENT=phpredis\nREDIS_HOST=" + mainSocket + "\nREDIS_PORT=0\nCACHE_STORE=redis"}, ""},
		"WordPress, a cache": {api.PresetWordPress, []api.RedisInstance{cache},
			[]string{"define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + mainSocket + "');"}, "Redis Object Cache"},
		"WordPress, a queue": {api.PresetWordPress, []api.RedisInstance{queue},
			[]string{"define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + secondSocket + "');"}, "WordPress uses Redis as a cache only"},
		"WordPress, both": {api.PresetWordPress, []api.RedisInstance{other(queue, mainRedis), other(cache, secondRedis)},
			[]string{"define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + secondSocket + "');"}, ""},
		"another one": {api.PresetGeneral, []api.RedisInstance{queue},
			[]string{"$redis = new Redis();\n$redis->connect('" + secondSocket + "');"}, "enter the socket as the host and 0 as the port"},
	} {
		site := store.Site{Spec: api.SiteSpec{Domain: domain("a.example"), User: ident.DeriveSiteUser(domain("a.example")), PHP: &api.PHPSpec{Preset: tt.preset}}}
		var texts []string
		notes := ""
		if ready := readyLinesOf(site, tt.instances); ready != nil {
			notes = fmt.Sprint(ready.Notes)
			for _, line := range ready.Lines {
				texts = append(texts, line.Text)
			}
		}
		if !slices.Equal(texts, tt.want) || !strings.Contains(notes, tt.notes) {
			t.Errorf("%s: %q, notes %q", name, texts, notes)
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
		"lines-env":    "REDIS_CLIENT=phpredis\nREDIS_HOST=" + secondSocket + "\nREDIS_PORT=0\nREDIS_CACHE_HOST=" + mainSocket + "\nCACHE_STORE=redis\nSESSION_DRIVER=redis\nQUEUE_CONNECTION=redis",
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
		if res.StatusCode != 409 || !strings.Contains(res.text(), "The site is being deleted, so its Redis cannot be changed any more.") {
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
		return restoreQuestion(site, api.BackupRestore{Files: files, Databases: databases}, backup, redis)
	}
	deletion := func() string { return p.deletionOf(t.Context(), site) }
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
	p.silent = true
	if text := ask(false, true); !strings.Contains(text, "- Emptied: its Redis, if it has any, with") {
		t.Errorf("without an answer: %s", text)
	}
	if text := deletion(); !strings.Contains(text, "Any Redis that it has goes with all of its data") {
		t.Errorf("deletion without an answer: %s", text)
	}
}
