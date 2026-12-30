package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// A walk through everything that people do with sites, databases and backups, in any order and with
// power cuts in between. A model knows what every site has to have, and look compares it with the
// server after each step. In the end the server is lost, and a new one gets the backups.
//
// Whoever extends the model should know that these differences are right:
//
//   - After a power cut during a backup, its directory in stagingDir stays until the next one of all.
//   - A restore of the databases alone keeps the present password, because the files with it stay.
//   - A new backup has to be compared with all of the model, also with the settings, the cron jobs and
//     the passwords, or a change in the middle of it is put down to the wrong moment.
//   - A slice that was changed by hand stays when the site needs none any more, and counts again when
//     it does. So nobody here changes one.
//   - An upgrade that another process disturbs is finished when the agent looks again.
//   - A database whose creation was cut off at its end needs a new password.
//   - A restore that is cut off while it writes the files of the site leaves it as before, but without
//     what somebody has changed by hand in them.
//   - A run of a cron job that was stopped stays listed as failed if systemd refuses to forget it. The
//     agent logs that, and nothing else depends on it.
//   - After an error with "apply it again", the new settings are in force although the step has failed.
//     The page of the site says so.
//   - A cache in Redis has older data after a power cut, or none, but never what was there before it was
//     emptied or created. An instance that refuses new data when it is full has all of it.
//   - A program may still run with what it was started with, as long as it was asked to end and starts again
//     after that. Only a removal, a restore and a deletion cut off what it is doing.

type dbModel struct {
	orders string // of the table, "" if there is none
	hash   string
	proc   bool
}

type siteModel struct {
	spec  api.SiteSpec
	index string // "" if there is no file
	dbs   map[string]dbModel
	cron  []api.CronJob
	redis map[string]redisModel // by the name of the instance
	progs map[string]api.Program
	hand  map[string]string // what somebody has changed by hand, by path
}

type redisModel struct {
	api.RedisInstance
	data  string // "SITE NAME NUMBER", or "" if there is none
	since int    // the smallest number that data can have
}

// number returns that of the data of an instance, and -1 if it is not that of this instance.
func (r redisModel) number(site, data string) int {
	n := 0
	if data == "" {
		return r.since
	}
	if _, err := fmt.Sscanf(data, site+" "+r.Name.String()+" %d", &n); err != nil {
		return -1
	}
	return n
}

func showRedis(redis map[string]redisModel) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(redis)) {
		fmt.Fprintf(&b, "%s %d %v; ", name, redis[name].MemoryMB, redis[name].Refuse)
	}
	return b.String()
}

func redisOf(instances []api.RedisInstance) map[string]redisModel {
	all := map[string]redisModel{}
	for _, instance := range instances {
		all[instance.Name.String()] = redisModel{RedisInstance: instance}
	}
	return all
}

func showPrograms(programs map[string]api.Program) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(programs)) {
		fmt.Fprintf(&b, "%s %d %q %v %v; ", name, programs[name].StopMinutes, programs[name].Command, programs[name].Enabled, programs[name].Apart)
	}
	return b.String()
}

func programsByName(programs []api.Program) map[string]api.Program {
	all := map[string]api.Program{}
	for _, program := range programs {
		all[program.Name.String()] = program
	}
	return all
}

// theReports is the place in a model for what root has decided about the reports of PHP. That belongs to
// no site, but is part of what a step changes. Its index is "allowed" or "blocked".
const theReports = "the reports of PHP"

// cloudHosts is what a cloud writes into hostsPath, which knows nothing of the panel.
const cloudHosts = "127.0.0.1 localhost\n10.0.0.5 db.internal"

func showCron(jobs []api.CronJob) string {
	var b strings.Builder
	for _, job := range slices.SortedFunc(slices.Values(jobs), func(a, b api.CronJob) int { return int(a.ID - b.ID) }) {
		fmt.Fprintf(&b, "%d %s %s %v %v; ", job.ID, job.Schedule, job.Command, job.Enabled, job.Overlap)
	}
	return b.String()
}

func (m *siteModel) clone() *siteModel {
	if m == nil {
		return nil
	}
	c := *m
	c.dbs, c.cron, c.hand, c.redis, c.progs = maps.Clone(m.dbs), slices.Clone(m.cron), maps.Clone(m.hand), maps.Clone(m.redis), maps.Clone(m.progs)
	return &c
}

type walk struct {
	t       *testing.T
	s       *server
	r       *fakeRestic
	m       *mariaServer
	now     time.Time
	sites   map[string]*siteModel
	snaps   map[string]*siteModel // what a site had when the snapshot was made, by ID
	rnd     *rand.Rand
	log     []string
	refused map[string]int
	failed  map[string]int
	odd     int
	n       int
	cronID  int64

	// Without these, there are only power cuts.
	byHand bool // somebody changes files of the panel by hand, and the package is upgraded
	fails  bool // in some steps one program fails
	mixes  bool // in some steps a second process does something else in the middle

	apart    map[string]int  // how often a program was started when it was apart the last time, by unit
	listed   bool            // systemd has refused to forget the runs of a cron job
	together bool            // two processes are at work
	ctx      context.Context // of what somebody does in the middle of something else
	mixed    map[string]int
	lost     map[string]int
	cron     *debianCron
	keeps    []retentions // what could be said about the backups at some moment of this step
}

// setClock gives the server and restic the time of the walk. It goes on by a nanosecond whenever somebody looks at it,
// so no two backups are from the same moment, as on a real server.
func (w *walk) setClock() {
	var looks atomic.Int64
	began := w.now
	w.s.now = func() time.Time { return began.Add(time.Duration(looks.Add(1))) }
	w.r.now = w.s.now
}

func (w *walk) say(format string, args ...any) { w.log = append(w.log, fmt.Sprintf(format, args...)) }

func (w *walk) wrong(format string, args ...any) {
	w.odd++
	w.t.Errorf("%s\nafter:\n  %s", fmt.Sprintf(format, args...), strings.Join(w.log[max(0, len(w.log)-14):], "\n  "))
}

var walkSites = []string{"a.test", "b.test", "shop.example"}
var walkDBs = []string{"shop", "blog", "wiki"}

func cloneAll(sites map[string]*siteModel) map[string]*siteModel {
	c := map[string]*siteModel{}
	for name, site := range sites {
		c[name] = site.clone()
	}
	return c
}

// look compares the server with the model.
func (w *walk) look() {
	for _, problem := range w.problems(w.sites) {
		w.wrong("%s", problem)
	}
	w.cronLooks()
}

// cronLooks has cron read what it sees as changed, which has to be all of it. Most steps fall into the same second as the one before:
// what this walk takes for the time does not count here.
func (w *walk) cronLooks() {
	if w.cron == nil || w.cron.s != w.s { // it starts with the server
		w.cron = &debianCron{s: w.s}
	}
	byHand := map[string]bool{} // somebody has written these without our times
	for _, site := range w.sites {
		for path := range site.hand {
			byHand[filepath.Base(path)] = true
		}
	}
	for _, problem := range w.cron.wrong(byHand) {
		w.wrong("cron: %s", problem)
	}
}

// problems says how the server differs from a model.
func (w *walk) problems(sites map[string]*siteModel) (found []string) {
	wrong := func(format string, args ...any) { found = append(found, fmt.Sprintf(format, args...)) }
	want := map[string]string{}
	for _, name := range walkSites {
		site, ok := sites[name]
		d := domain(w.t, name)
		user := ident.DeriveSiteUser(d).String()
		if !ok {
			if state := w.s.status(staticSite(w.t, name)); state.Exists || state.Deleting {
				wrong("%s is there: %+v", name, state)
			}
			filepath.WalkDir(w.s.root, func(path string, e fs.DirEntry, err error) error {
				p := strings.TrimPrefix(path, w.s.root)
				if err == nil && (strings.Contains(p, name) || strings.Contains(p, user)) && !strings.HasPrefix(p, "/var/log/") && !strings.Contains(p, ".lock") && !strings.HasPrefix(p, stagingDir) {
					wrong("%s is left of %s", p, name)
				}
				return nil
			})
			for unit, runs := range w.s.running {
				if runs && (strings.HasPrefix(unit, "sp-cron-"+user+"-") || strings.HasPrefix(unit, "sp-redis-"+user+"-") || strings.HasPrefix(unit, "sp-program-"+user+"-")) {
					wrong("%s is left of %s", unit, name)
				}
			}
			for _, file := range []string{"/etc/passwd", "/etc/group", "/etc/shadow"} {
				if strings.Contains(w.s.read(file), user) {
					wrong("%s still has %s", file, user)
				}
			}
			continue
		}
		data, err := os.ReadFile(w.s.at("/var/www/" + name + "/public/index.html"))
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err != nil || string(data) != site.index {
			wrong("%s has the file %q and not %q (%v)", name, data, site.index, err)
		}
		state := w.s.status(site.spec)
		if !state.Exists || len(state.Drift) > 0 && len(site.hand) == 0 || state.Attention != "" || state.Deleting || state.Busy {
			wrong("%s: %+v", name, state)
		}
		if got, want := slices.Sorted(slices.Values(state.ByHand)), slices.Sorted(maps.Keys(site.hand)); fmt.Sprint(got) != fmt.Sprint(want) {
			wrong("%s says that these were changed by hand: %q, and not %q", name, got, want)
		}
		for path, content := range site.hand {
			if data, err := os.ReadFile(w.s.at(path)); err != nil || string(data) != content {
				wrong("%s has lost what somebody has changed in %s (%v)", name, path, err)
			}
		}
		if state.Applied != site.spec.Fingerprint() {
			wrong("%s has other settings than those that were applied last", name)
		}
		jobs, err := w.s.loadCronJobs(user)
		if err != nil || showCron(jobs) != showCron(site.cron) {
			wrong("%s has the cron jobs %q and not %q (%v)", name, showCron(jobs), showCron(site.cron), err)
		}
		table, _ := os.ReadFile(w.s.at(cronTablePath(user)))
		for _, job := range site.cron {
			if runs := strings.Contains(string(table), fmt.Sprint(job.ID)); site.hand[cronTablePath(user)] == "" && runs != (job.Enabled && site.spec.Enabled) {
				wrong("%s: the cron job %d is in the table: %v, enabled: %v, of an enabled site: %v\n%s", name, job.ID, runs, job.Enabled, site.spec.Enabled, table)
			}
		}
		may := map[string]bool{} // which jobs can run
		for _, job := range site.cron {
			for unit := range w.runsOf(user, job) {
				may[unit] = site.spec.Enabled
			}
		}
		for unit, runs := range w.s.running {
			if runs && strings.HasPrefix(unit, "sp-cron-"+user+"-") && strings.HasSuffix(unit, ".service") && !may[unit] {
				wrong("%s: %s still runs, and nobody would find it", name, unit)
			}
		}
		for unit, state := range w.s.states {
			if !w.listed && strings.HasPrefix(unit, "sp-cron-"+user+"-") && strings.HasPrefix(state, "failed") {
				wrong("%s: systemd still calls %s failed, which was only stopped", name, unit)
			}
		}
		found = append(found, w.phpProblems(name, site)...)
		found = append(found, w.redisProblems(name, site)...)
		found = append(found, w.programProblems(name, site)...)
		dbs, err := w.s.loadDatabases()
		if err != nil {
			wrong("%v", err)
		}
		if got, want := slices.Sorted(slices.Values(dbs.of(d))), slices.Sorted(maps.Keys(site.dbs)); fmt.Sprint(got) != fmt.Sprint(want) {
			wrong("%s has the databases %v and not %v", name, got, want)
		}
		for db, of := range site.dbs {
			want[db] = name
			if w.m.tables[db] == nil {
				wrong("%s: there is no database %s", name, db)
				continue
			}
			if got := w.m.tables[db]["orders"]; got != of.orders || len(w.m.tables[db]) > 1 {
				wrong("%s: the database %s has %v and not %q", name, db, w.m.tables[db], of.orders)
			}
			if _, proc := w.m.definitions[db]["PROCEDURE p"]; proc != of.proc {
				wrong("%s: the database %s has the definitions %v, want %v", name, db, w.m.definitions[db], of.proc)
			}
			if got := w.m.users[db]; got != of.hash {
				wrong("%s: the user of %s has the password %s and not %s", name, db, got, of.hash)
			}
		}
	}
	for db := range w.m.tables {
		if want[db] == "" {
			wrong("the database %s belongs to nobody", db)
		}
	}
	for user := range w.m.users {
		if want[user] == "" {
			wrong("the user %s of MariaDB belongs to nobody", user)
		}
	}
	if decided := sites[theReports]; decided != nil {
		hosts, allowed := string(readOrNothing(w.s, hostsPath)), decided.index == "allowed"
		if want := map[bool]string{true: cloudHosts, false: telemetryLine + "\n" + cloudHosts}[allowed]; hosts != want {
			wrong("the reports of PHP are %s, and %s is %q", decided.index, hostsPath, hosts)
		}
		if recorded, err := w.s.exists(telemetryAllowed); err != nil || recorded != allowed {
			wrong("the reports of PHP are %s, and the record of that is there: %v, %v", decided.index, recorded, err)
		}
	}
	dirs := []string{filesParent, restoreDir}
	if strings.HasSuffix(w.log[len(w.log)-1], "back-up") { // it removes what an earlier one has left
		dirs = append(dirs, stagingDir)
	}
	for _, dir := range dirs {
		left, _ := os.ReadDir(w.s.at(dir))
		for _, e := range left {
			wrong("%s/%s is left", dir, e.Name())
		}
	}
	return found
}

func readOrNothing(s *server, path string) []byte {
	data, _ := os.ReadFile(s.at(path)) // the caller compares it
	return data
}

// phpProblems says what is wrong with the PHP of a site and with the socket at which the site has it
// reloaded.
func (w *walk) phpProblems(name string, site *siteModel) (found []string) {
	user := site.spec.User.String()
	service, socket := fpmUnit(user)+".service", reloadUnit(user)+".socket"
	programs, err := w.s.mayReload(user)
	if !runsPHP(site.spec) {
		if err == nil || w.s.running[service] || w.s.running[socket] || w.s.enabled[socket] {
			found = append(found, fmt.Sprintf("%s has no PHP that runs, but can reload it (%v), %s runs: %v, %s runs: %v", name, err, service, w.s.running[service], socket, w.s.running[socket]))
		}
		return found
	}
	if err != nil {
		found = append(found, fmt.Sprintf("%s cannot reload its PHP: %v", name, err))
	}
	var wanted []string
	for _, one := range slices.Sorted(maps.Keys(site.progs)) {
		if site.progs[one].Enabled && !site.progs[one].Apart {
			wanted = append(wanted, programUnit(user, one))
		}
	}
	if err == nil && site.hand[reloadServicePath(user)] == "" && !slices.Equal(programs, wanted) {
		found = append(found, fmt.Sprintf("simple-panel site reload of %s restarts %q and not %q", name, programs, wanted))
	}
	// Somebody who changes the pool by hand does not have PHP read it.
	if pool := string(readOrNothing(w.s, poolPath(user))); site.hand[poolPath(user)] == "" && w.s.loaded[service] != pool {
		found = append(found, fmt.Sprintf("the PHP of %s has not read its present pool:\n%s\nbut\n%s", name, pool, w.s.loaded[service]))
	}
	return found
}

// redisProblems says what is wrong with the instances of Redis of a site.
func (w *walk) redisProblems(name string, site *siteModel) (found []string) {
	wrong := func(format string, args ...any) { found = append(found, name+": "+fmt.Sprintf(format, args...)) }
	user := site.spec.User.String()
	instances, gone, err := w.s.loadRedis(user)
	if has := showRedis(redisOf(instances)); err != nil || len(gone) > 0 || has != showRedis(site.redis) {
		wrong("it has the Redis %q and not %q, and %v is half gone (%v)", has, showRedis(site.redis), gone, err)
	}
	for _, one := range ident.RedisNames() {
		unit := redisUnit(user, one) + ".service"
		wanted, there := site.redis[one.String()]
		runs := w.s.redis.running[unit]
		if !there {
			if runs != nil || w.s.running[unit] || w.s.enabled[unit] {
				wrong("%s is left", unit)
			}
			continue
		}
		if runs == nil || !w.s.enabled[unit] {
			wrong("%s runs: %v, starts with the server: %v", unit, runs != nil, w.s.enabled[unit])
			continue
		}
		if runs.data != wanted.data {
			wrong("Redis %s has %q and not %q", one, runs.data, wanted.data)
		}
		if site.hand[redisConfPath(user, one)] == "" && (runs.keepsLog() != wanted.Refuse || (runs.settings["save"] == "") != wanted.Refuse ||
			(runs.settings["maxmemory-policy"] == "noeviction") != wanted.Refuse || runs.settings["maxmemory"] != fmt.Sprint(wanted.MemoryMB<<20)) {
			wrong("Redis %s is to be %+v, and has the settings %v", one, wanted.RedisInstance, runs.settings)
		}
	}
	return found
}

// programProblems says what is wrong with the programs of a site.
func (w *walk) programProblems(name string, site *siteModel) (found []string) {
	wrong := func(format string, args ...any) { found = append(found, name+": "+fmt.Sprintf(format, args...)) }
	user := site.spec.User.String()
	programs, gone, err := w.s.loadPrograms(user)
	if has := showPrograms(programsByName(programs)); err != nil || len(gone) > 0 || has != showPrograms(site.progs) {
		wrong("it has the programs %q and not %q, and %v is half gone (%v)", has, showPrograms(site.progs), gone, err)
	}
	if kind, err := w.s.unfinished(sitePrograms(user)); err != nil || kind != "" {
		wrong("somebody has stopped its programs and never started them (%v)", err)
	}
	units := map[string]bool{}
	for one, program := range site.progs {
		unit := programUnit(user, one)
		if soon, err := w.s.exists(hurryPath(unit)); err != nil || soon && site.spec.Enabled {
			wrong("%s has to end within half a minute, although the site is enabled (%v)", unit, err)
		}
		units[unit] = true
		wanted, next := site.spec.Enabled && program.Enabled, w.s.programs.next[unit]
		if w.s.enabled[unit] != wanted {
			wrong("%s is wanted: %v, and starts with the server: %v", unit, wanted, w.s.enabled[unit])
		}
		runs, present, ran := w.s.running[unit], w.s.programPresent(unit), w.s.programs.ran[unit]
		// One that is apart goes on with another PHP, also once it is so no more.
		if starts := w.s.programs.starts[unit]; program.Apart || w.apart[unit] == starts && starts > 0 {
			w.apart[unit] = starts
			present, _, _ = strings.Cut(present, " with ")
			ran, _, _ = strings.Cut(ran, " with ")
		}
		switch {
		case wanted && next == "start" || !wanted && (!runs || next == "stop"):
		case !wanted:
			wrong("%s runs and should not", unit)
		case !runs || next != "":
			wrong("%s does not run (then %q)", unit, next)
		case ran != present:
			wrong("%s runs %q and not %q", unit, w.s.programs.ran[unit], present)
		}
	}
	for unit, runs := range w.s.running {
		if runs && strings.HasPrefix(unit, "sp-program-"+user+"-") && !units[unit] {
			wrong("%s is left", unit)
		}
	}
	return found
}

// outage takes over what the caches of all sites have after the power has failed.
func (w *walk) outage(sites map[string]*siteModel) {
	for name, site := range sites {
		for one, wanted := range site.redis {
			runs := w.s.redis.running[redisUnit(site.spec.User.String(), wanted.Name)+".service"]
			if wanted.Refuse || runs == nil {
				continue
			}
			if n := wanted.number(name, runs.data); n < wanted.since || n > w.n {
				w.wrong("%s: after the power has failed, Redis %s has %q, which was never there since %d", name, one, runs.data, wanted.since)
			}
			if runs.data != wanted.data {
				w.lost["data of a cache after a power cut"]++
			}
			wanted.data = runs.data
			site.redis[one] = wanted
		}
	}
}

// mayReload does what systemd does when the user of a site connects to his socket, up to the reload. It
// goes by the unit that is on the server. It returns the units of the programs that start again.
func (s *server) mayReload(user string) (programs []string, err error) {
	if !s.running[reloadUnit(user)+".socket"] {
		return nil, errors.New("nobody listens at the socket")
	}
	unit, err := os.ReadFile(s.at(reloadServicePath(user)))
	if err != nil {
		return nil, err
	}
	checks := 0
	for line := range strings.Lines(string(unit)) {
		condition, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecCondition=")
		if !ok {
			continue
		}
		checks++
		words := strings.Fields(condition)
		last := words[len(words)-1]
		there, err := s.exists(last)
		switch {
		case strings.Contains(condition, "systemctl is-active "):
			if !s.running[last] {
				return nil, errors.New(last + " does not run")
			}
		case strings.Contains(condition, "/test ! -e "):
			if err != nil || there {
				return nil, fmt.Errorf("the site is being changed: %v", err)
			}
		case strings.Contains(condition, " --test --fpm-config "):
			if err != nil || !there {
				return nil, fmt.Errorf("there is no %s: %v", last, err)
			}
		default:
			return nil, errors.New("the test does not know the condition " + condition)
		}
	}
	if _, line, some := strings.Cut(string(unit), " try-restart "); some {
		line, _, _ = strings.Cut(line, "\n")
		for pattern := range strings.FieldsSeq(line) {
			programs = append(programs, strings.Replace(pattern, "[e]", "e", 1))
		}
	}
	if checks != 3 || !strings.Contains(string(unit), " reload "+fpmUnit(user)+".service\n") {
		return nil, fmt.Errorf("the service does something else:\n%s", unit)
	}
	return programs, nil
}

// runsOf returns the units of all runs that a job can have.
func (w *walk) runsOf(user string, job api.CronJob) iter.Seq[string] {
	return func(yield func(string) bool) {
		if !job.Overlap {
			yield(cronUnit(user, job.ID))
			return
		}
		for slot := 1; slot <= api.MaxCronOverlap && yield(cronSlot(user, job.ID, slot)); slot++ {
		}
	}
}

// work has cron start some jobs, and others end. The same goes for what programs do.
func (w *walk) work() {
	for _, unit := range slices.Sorted(maps.Keys(w.s.programs.ran)) {
		switch busy := w.rnd.IntN(3) == 0; {
		case busy && w.s.programs.next[unit] == "":
			w.s.programs.busy[unit] = !w.s.programs.busy[unit]
		case busy:
			w.s.finishes(unit)
		}
	}
	for _, name := range walkSites {
		site := w.sites[name]
		if site == nil || !site.spec.Enabled {
			continue
		}
		for _, job := range site.cron {
			for unit := range w.runsOf(site.spec.User.String(), job) {
				if w.rnd.IntN(4) == 0 {
					w.s.running[unit] = !w.s.running[unit]
				}
			}
		}
	}
}

// learn notes what is in each new snapshot, which has to be what the site had at one of these moments.
func (w *walk) learn(moments ...map[string]*siteModel) {
	for _, snap := range w.r.repos[localAddress].snapshots {
		if snap.host == panelHost || snap.host == incompleteHost || w.snaps[snap.ID] != nil {
			continue
		}
		var why []string
		for _, sites := range moments {
			site := sites[snap.host]
			if site == nil {
				why = append(why, "it was not there")
				continue
			}
			problem := ""
			if got := snap.files["/files/public/index.html"]; got != site.index {
				problem = fmt.Sprintf("it has the file %q and not %q", got, site.index)
			}
			for db, of := range site.dbs {
				dump, ok := snap.files["/databases/"+db+".sql"]
				if !ok || of.orders != "" && !strings.Contains(dump, "'"+of.orders+"'") {
					problem = fmt.Sprintf("it has no good dump of %s: %q", db, dump)
				}
			}
			record := new(siteRecord)
			if err := json.Unmarshal([]byte(snap.files["/site.json"]), record); err != nil {
				problem = err.Error()
			} else if record.Spec.Fingerprint() != site.spec.Fingerprint() || showCron(record.CronJobs) != showCron(site.cron) || showRedis(redisOf(record.Redis)) != showRedis(site.redis) || showPrograms(programsByName(record.Programs)) != showPrograms(site.progs) {
				problem = "it has other settings"
			}
			for _, db := range record.Databases {
				if of, ok := site.dbs[db.Name.String()]; ok && of.hash != db.Hash {
					problem = "it has another password of " + db.Name.String()
				}
			}
			dumps := 0
			for path := range snap.files {
				if strings.HasPrefix(path, "/databases/") {
					dumps++
				}
			}
			if dumps != len(site.dbs) {
				problem = fmt.Sprintf("it has %d dumps and not %d", dumps, len(site.dbs))
			}
			if problem == "" {
				w.snaps[snap.ID] = site.clone()
				w.snaps[snap.ID].hand = nil
				break
			}
			why = append(why, problem)
		}
		if w.snaps[snap.ID] == nil {
			w.wrong("the backup %s of %s: %s", strings.TrimLeft(snap.ID, "0"), snap.host, strings.Join(why, "; or "))
			w.snaps[snap.ID] = &siteModel{}
		}
	}
}

func (w *walk) randomSpec(name string) api.SiteSpec {
	spec := phpSite(w.t, name)
	switch w.rnd.IntN(4) {
	case 0:
		spec = staticSite(w.t, name)
	case 1:
		version, _ := ident.ParsePHPVersion("8.5")
		spec.PHP.Version = version
	case 2:
		spec.PHP.MaxChildren = 1 + w.rnd.IntN(9)
	}
	if w.rnd.IntN(3) == 0 {
		spec.Aliases = []ident.Domain{domain(w.t, "www."+name)}
	}
	spec.Enabled = w.rnd.IntN(5) > 0
	return spec
}

// step is something that somebody does. do does it on the present server, and then on success the model
// is as effect makes it.
type step struct {
	name   string
	site   string
	do     func() error
	effect func(sites map[string]*siteModel)
	either bool // after a power cut it may count or not; everything else is done again
}

func (w *walk) pick() step {
	name := walkSites[w.rnd.IntN(len(walkSites))]
	d := domain(w.t, name)
	there := w.sites[name] != nil
	ctx := w.ctx
	if ctx == nil {
		ctx = w.t.Context()
	}
	db := walkDBs[w.rnd.IntN(len(walkDBs))]
	nothing := func(map[string]*siteModel) {}
	kinds := 30
	if w.byHand {
		kinds = 36
	}
	switch k := w.rnd.IntN(kinds) - 6; {
	case k < -3:
		return w.programStep(ctx, name, d)
	case k < 0:
		return w.redisStep(ctx, name, d)
	case k == 22:
		// The site has its PHP reloaded, at any moment.
		s, user := w.s, ident.DeriveSiteUser(d).String()
		return step{"simple-panel site reload", name, func() error {
			programs, err := s.mayReload(user)
			if err != nil {
				return err
			}
			s.readPool(fpmUnit(user) + ".service")
			if len(programs) > 0 {
				s.systemctlCall(append([]string{"try-restart", "--no-block", "--job-mode=ignore-dependencies"}, programs...))
			}
			return nil
		}, nothing, false}
	case k == 23:
		decision, do := "allowed", w.s.AllowTelemetry
		if w.rnd.IntN(2) == 0 {
			decision, do = "blocked", w.s.BlockTelemetry
		}
		return step{"telemetry " + decision, "everything", func() error { return do(ctx, quiet) }, func(sites map[string]*siteModel) {
			sites[theReports] = &siteModel{index: decision}
		}, false}
	case k >= 27:
		// Somebody changes a file of the panel by hand.
		paths := w.filesOf(name)
		if len(paths) == 0 {
			return step{"nothing", name, func() error { return nil }, nothing, false}
		}
		path := paths[w.rnd.IntN(len(paths))]
		return step{"write", name + " by hand in " + path, func() error { return nil }, func(sites map[string]*siteModel) {
			w.n++
			content := w.s.read(path) + fmt.Sprintf("# mine %d\n", w.n)
			w.s.write(path, content)
			if sites[name].hand == nil {
				sites[name].hand = map[string]string{}
			}
			sites[name].hand[path] = content
		}, false}
	case k >= 24:
		// The package is upgraded: these files are of the version before.
		var old []string
		for _, one := range walkSites {
			for _, path := range w.filesOf(one) {
				if w.sites[one].hand[path] == "" && w.rnd.IntN(4) == 0 {
					old = append(old, path)
				}
			}
		}
		want := map[string]string{}
		cloud := w.rnd.IntN(2) == 0
		return step{fmt.Sprintf("upgrade %d files", len(old)), "everything", func() error {
			if cloud { // the server was started again
				w.s.write(hostsPath, cloudHosts)
			}
			w.s.FollowTelemetry(ctx)
			for _, path := range old {
				if data := w.s.read(path); !strings.HasSuffix(data, "# earlier\n") && (want[path] == "" || want[path] == data) {
					want[path] = data
					w.s.outdate(path)
				}
			}
			if !w.s.RenewFiles(ctx) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("the files were not renewed: %+v", w.s.renewal)
			}
			for path, data := range want {
				if w.together {
					break // looked at afterwards
				}
				if now, _ := os.ReadFile(w.s.at(path)); string(now) != data {
					w.wrong("%s was not renewed", path)
				}
			}
			return nil
		}, nothing, false}
	case k >= 20:
		var had []int64
		var jobs []api.CronJob
		if there {
			for _, job := range w.sites[name].cron {
				had = append(had, job.ID)
				if w.rnd.IntN(2) == 0 {
					job.Enabled = w.rnd.IntN(2) == 0
					job.Overlap = w.rnd.IntN(2) == 0
					jobs = append(jobs, job)
				}
			}
		}
		if len(jobs) < 3 {
			w.cronID++
			jobs = append(jobs, cronJob(w.t, 1700000000+w.cronID, "*/5 * * * *", fmt.Sprint("run ", w.cronID), w.rnd.IntN(3) > 0))
			jobs[len(jobs)-1].Overlap = w.rnd.IntN(2) == 0
		}
		req := api.CronApply{Site: d, User: ident.DeriveSiteUser(d), Jobs: jobs, Remove: []int64{}}
		for _, id := range had {
			if !slices.ContainsFunc(jobs, func(job api.CronJob) bool { return job.ID == id }) {
				req.Remove = append(req.Remove, id)
			}
		}
		return step{"cron", name, func() error {
			_, err := exclusively(w.s.Agent, w.s.Agent.applyCron)(ctx, req, quiet)
			return err
		}, func(sites map[string]*siteModel) {
			site := sites[name]
			_, before, _ := cronFiles(site.spec, 0, site.cron)
			units, _, _ := cronFiles(site.spec, 0, site.cron)
			site.cron = slices.Clone(jobs)
			now, _, _ := cronFiles(site.spec, 0, site.cron)
			for _, f := range slices.Concat(units, now, []file{before}) { // somebody has just chosen them
				if f.path != sliceFile(d, site.spec.User.String()).path {
					delete(site.hand, f.path)
				}
			}
		}, false}
	case k < 3 || !there && k < 6:
		spec := w.randomSpec(name)
		return step{"apply", name, func() error {
			_, err := exclusively(w.s.Agent, w.s.applySite)(overwriting(ctx, quiet), spec, quiet)
			return err
		}, func(sites map[string]*siteModel) {
			if sites[name] == nil {
				sites[name] = &siteModel{dbs: map[string]dbModel{}}
			}
			sites[name].spec, sites[name].hand = spec, nil
		}, false}
	case k < 6:
		// The site works.
		return step{"write", name, func() error { return nil }, func(sites map[string]*siteModel) {
			site := sites[name]
			w.n++
			site.index = fmt.Sprint("file ", w.n)
			w.s.write("/var/www/"+name+"/public/index.html", site.index)
			for _, db := range slices.Sorted(maps.Keys(site.dbs)) { // the seed decides, and not the order of a map
				of := site.dbs[db]
				of.orders, of.proc = fmt.Sprint("order ", w.n), w.rnd.IntN(2) == 0
				w.m.tables[db]["orders"] = of.orders
				delete(w.m.definitions[db], "PROCEDURE p")
				if of.proc {
					w.m.definitions[db]["PROCEDURE p"] = db
				}
				site.dbs[db] = of
			}
			for _, one := range slices.Sorted(maps.Keys(site.redis)) {
				of := site.redis[one]
				of.data = fmt.Sprintf("%s %s %d", name, one, w.n)
				w.s.redisHas(site.spec, one, of.data)
				site.redis[one] = of
			}
		}, false}
	case k < 8:
		return step{"create-database " + db, name, func() error {
			_, err := exclusively(w.s.Agent, w.s.createDatabase)(ctx, newDB(w.t, name, db, db), quiet)
			return err
		}, func(sites map[string]*siteModel) {
			sites[name].dbs[db] = dbModel{hash: w.m.users[db]}
		}, false}
	case k == 8:
		return step{"drop-database " + db, name, func() error {
			_, err := exclusively(w.s.Agent, w.s.dropDatabase)(ctx, w.s.dbDrop(w.t, name, db), quiet)
			return err
		}, func(sites map[string]*siteModel) {
			if sites[name] != nil {
				delete(sites[name].dbs, db)
			}
		}, false}
	case k == 9:
		return step{"new-password " + db, name, func() error {
			dbs, err := w.s.loadDatabases()
			if err != nil {
				return err
			}
			if of, ok := dbs.Databases[db]; !ok || of.Site != d {
				return errors.New("no such database")
			}
			_, err = exclusively(w.s.Agent, w.s.resetDatabasePassword)(ctx, w.s.dbReset(w.t, name, db), quiet)
			return err
		}, func(sites map[string]*siteModel) {
			of := sites[name].dbs[db]
			of.hash = w.m.users[db]
			sites[name].dbs[db] = of
		}, false}
	case k < 12:
		return step{"back-up", "everything", func() error { return w.s.RunBackups(ctx, quiet) }, nothing, false}
	case k == 12:
		return step{"back-up-one", name, func() error { return w.s.RunBackup(ctx, d, "", quiet) }, nothing, false}
	case k == 13:
		o := DeleteOptions{WithoutBackup: w.rnd.IntN(2) == 0}
		return step{fmt.Sprintf("delete %+v", o), name, func() error { return w.s.DeleteSite(ctx, d, o, quiet) }, func(sites map[string]*siteModel) { delete(sites, name) }, false}
	case k == 14:
		change := forDays(minRetention + w.rnd.IntN(12))
		if w.rnd.IntN(2) == 0 {
			change.Weeks = times(w.rnd.IntN(9))
		}
		if w.rnd.IntN(2) == 0 {
			change.Months = times(w.rnd.IntN(4))
		}
		if w.rnd.IntN(3) == 0 {
			change.Only = api.BackupLocal
		}
		for _, before := range w.keeps { // of two at the same time, each can be the first
			if after, err := change.after(before); err == nil {
				w.keeps = append(w.keeps, after)
			}
		}
		return step{fmt.Sprintf("keep %v", w.keeps[len(w.keeps)-1]), "everything", func() error { return w.s.SetRetention(ctx, change, quiet) }, nothing, false}
	default:
		var of []fakeSnapshot
		for _, snap := range w.r.repos[localAddress].snapshots {
			if snap.host == name && w.snaps[snap.ID] != nil {
				of = append(of, snap)
			}
		}
		if len(of) == 0 {
			return step{"nothing", name, func() error { return nil }, nothing, false}
		}
		snap := of[w.rnd.IntN(len(of))]
		o := RestoreOptions{Site: d, Snapshot: snap.ID, WithoutBackup: w.rnd.IntN(3) == 0}
		switch w.rnd.IntN(4) {
		case 0:
			o.Files = true
		case 1:
			o.Databases = true
		}
		had := w.snaps[snap.ID].clone()
		files, databases := o.Files || !o.Databases, o.Databases || !o.Files
		withoutRedis, again := false, false // which the restore says, if it cannot see to the packages or something of them fails
		says := func(line string) {
			withoutRedis = withoutRedis || strings.Contains(line, "the site is restored without its Redis")
			again = again || strings.Contains(line, "its Redis is not as it was") && strings.Contains(line, "Save it again on the tab Redis")
		}
		restore := func() error {
			if err := w.s.Restore(ctx, o, says); err != nil || !again {
				return err
			}
			w.lost["the Redis of a restored site, until somebody has saved it again"]++
			req := api.RedisApply{Site: d, User: ident.DeriveSiteUser(d), Remove: []ident.RedisName{}}
			for _, one := range slices.Sorted(maps.Keys(had.redis)) {
				req.Instances = append(req.Instances, had.redis[one].RedisInstance)
			}
			_, err := w.s.applyRedis(ctx, req, quiet)
			return err
		}
		return step{fmt.Sprintf("restore from %s (files %v, databases %v, no backup %v; it has %q %v)", strings.TrimLeft(snap.ID, "0"), files, databases, o.WithoutBackup, had.index, had.dbs), name,
			restore, func(sites map[string]*siteModel) {
				site := sites[name]
				if site == nil {
					sites[name] = had.clone()
					if withoutRedis {
						sites[name].redis = nil
						w.lost["the Redis of a site, because its packages could not be looked at"]++
					}
					w.emptied(sites[name])
					return
				}
				if databases {
					w.emptied(site)
				}
				if files {
					site.index = had.index
				}
				if files && databases { // as if it was applied
					site.hand = nil
				}
				for db, of := range had.dbs {
					now, ok := site.dbs[db]
					switch {
					case databases:
						if ok && !files { // the files that stay have the present password
							of.hash = now.hash
						}
						site.dbs[db] = of
					case ok:
						now.hash = of.hash
						site.dbs[db] = now
					}
				}
			}, true}
	}
}

// emptied is the effect of whatever takes the data in Redis away.
func (w *walk) emptied(site *siteModel) {
	for one, of := range site.redis {
		of.data, of.since = "", w.n
		site.redis[one] = of
	}
}

// redisStep has a site add, change and remove instances of Redis.
func (w *walk) redisStep(ctx context.Context, name string, d ident.Domain) step {
	req := api.RedisApply{Site: d, User: ident.DeriveSiteUser(d), Remove: []ident.RedisName{}}
	for _, one := range ident.RedisNames() {
		if w.rnd.IntN(3) == 0 {
			req.Remove = append(req.Remove, one)
		} else {
			req.Instances = append(req.Instances, api.RedisInstance{Name: one, MemoryMB: 64 << w.rnd.IntN(3), Refuse: w.rnd.IntN(2) == 0})
		}
	}
	wanted := redisOf(req.Instances)
	return step{"redis " + showRedis(wanted), name, func() error {
		_, err := w.s.applyRedis(ctx, req, quiet)
		return err
	}, func(sites map[string]*siteModel) {
		site := sites[name]
		now := map[string]redisModel{}
		for one, instance := range wanted {
			had, there := site.redis[one]
			if !there {
				had.since = w.n
			}
			had.RedisInstance = instance.RedisInstance
			now[one] = had
			conf, unit := redisFiles(site.spec, 0, instance.RedisInstance)
			delete(site.hand, conf.path) // somebody has just chosen them
			delete(site.hand, unit.path)
		}
		for _, one := range req.Remove {
			delete(site.hand, redisConfPath(site.spec.User.String(), one))
			delete(site.hand, redisUnitPath(site.spec.User.String(), one))
		}
		site.redis = now
	}, false}
}

// programStep has a site add, change, remove and restart programs.
func (w *walk) programStep(ctx context.Context, name string, d ident.Domain) step {
	site := w.sites[name]
	nothing := func(map[string]*siteModel) {}
	if site != nil && len(site.progs) > 0 && w.rnd.IntN(4) == 0 {
		names := slices.Sorted(maps.Keys(site.progs))
		one := site.progs[names[w.rnd.IntN(len(names))]].Name
		return step{"restart-program " + one.String(), name, func() error {
			_, err := exclusively(w.s.Agent, w.s.restartProgram)(ctx, api.ProgramRef{Site: d, Name: one}, quiet)
			return err
		}, nothing, false}
	}
	req := api.ProgramsApply{Site: d, User: ident.DeriveSiteUser(d), Remove: []ident.ProgramName{}}
	wanted := map[string]api.Program{}
	var asked []string
	for _, one := range []string{"queue", "horizon", "bot"} {
		program := api.Program{Name: programNamed(w.t, one), Command: "run " + one, StopMinutes: 10, Enabled: w.rnd.IntN(4) > 0}
		if site != nil {
			if had, there := site.progs[one]; there && w.rnd.IntN(2) == 0 {
				program = had
			}
		}
		switch w.rnd.IntN(4) {
		case 0:
			w.n++
			program.Command = fmt.Sprintf("run %s %d", one, w.n)
		case 1:
			program.StopMinutes, program.Apart = 1+w.rnd.IntN(api.MaxStopMinutes), !program.Apart
		case 2:
			req.Remove = append(req.Remove, program.Name)
			asked = append(asked, one)
			continue
		}
		if w.rnd.IntN(4) == 0 { // the request is not about this one
			if site != nil {
				if had, there := site.progs[one]; there {
					wanted[one] = had
				}
			}
			continue
		}
		req.Programs = append(req.Programs, program)
		asked = append(asked, one)
		wanted[one] = program
	}
	return step{"programs " + showPrograms(wanted), name, func() error {
		_, err := w.s.applyPrograms(ctx, req, quiet)
		return err
	}, func(sites map[string]*siteModel) {
		user := sites[name].spec.User.String()
		sites[name].progs = maps.Clone(wanted)
		for _, one := range asked { // somebody has just chosen them
			delete(sites[name].hand, programUnitPath(user, one))
		}
	}, false}
}

// handReplaced takes over that a restore which did not come to its end has replaced what somebody had changed by hand, as its question
// says. All else is as before.
func (w *walk) handReplaced(name string) bool {
	site := w.sites[name]
	if site == nil || w.same(name, site) || !w.same(name, withoutHand(site)) {
		return false
	}
	w.say("  it is as before, without what somebody has changed by hand")
	w.lost["changes by hand after a restore that was undone"]++
	for path, content := range site.hand {
		if data, _ := os.ReadFile(w.s.at(path)); string(data) != content {
			delete(site.hand, path)
		}
	}
	return true
}

func withoutHand(m *siteModel) *siteModel {
	c := m.clone()
	c.hand = nil
	return c
}

// filesOf returns the files of a site that come from templates.
func (w *walk) filesOf(name string) (paths []string) {
	site := w.sites[name]
	if site == nil {
		return nil
	}
	files, err := siteFiles(site.spec, 0, 0, w.s.chooseCertificate(site.spec), nil, ownMail{}) // only the names matter
	if err != nil {
		w.t.Fatal(err)
	}
	units, table, err := cronFiles(site.spec, 0, site.cron)
	if err != nil {
		w.t.Fatal(err)
	}
	var instances []api.RedisInstance
	for _, one := range slices.Sorted(maps.Keys(site.redis)) {
		instances = append(instances, site.redis[one].RedisInstance)
	}
	var programs []api.Program
	for _, one := range slices.Sorted(maps.Keys(site.progs)) {
		programs = append(programs, site.progs[one])
	}
	for _, f := range slices.Concat(files, redisFilesOf(site.spec, 0, instances), units, []file{table}, programFilesOf(site.spec, programs)) {
		if ok, _ := w.s.exists(f.path); ok && fromTemplate(f.path) && f.path != programScript && f.path != programEnd && f.path != cronScript && f.path != cronStarter && !strings.HasSuffix(f.path, ".slice") && !slices.Contains(paths, f.path) {
			paths = append(paths, f.path)
		}
	}
	return paths
}

// equip gives a server what the setup has made.
func (w *walk) equip() {
	w.s.installsRedis()
	w.s.ssh = func(c sysruntest.Call) (res sysrun.Result, err error) {
		if slices.Contains(c.Args, "-T") {
			res.Stdout = "port 22\nlistenaddress 0.0.0.0:22\n"
		}
		return res, nil
	}
}

// setUpReports does what the setup does about the reports of PHP.
func (w *walk) setUpReports() {
	w.s.write(hostsPath, cloudHosts)
	SetUpTelemetry(w.t.Context(), w.s.root, w.s.owner, true, quiet)
	w.sites[theReports] = &siteModel{index: "blocked"}
}

func (w *walk) install() {
	s := w.s
	s.running[nginxService], s.running[fail2banService], s.running[mariadbService] = true, true, true
	s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
	s.writeAsPanel(PanelVhost, string(PanelVhostConf(PanelHost{})))
	s.writeAsPanel(MariaDBConf, string(mariadbConfig(false)))
	s.writeAsPanel(mariadbDropIn, string(MariaDBDropIn()))
	s.write(fail2banClient, "")
	s.write("/etc/apt/apt.conf.d/README", "")
	w.equip()
	for path, data := range JailFiles([]int{22}) {
		s.writeAsPanel(path, string(data))
	}
	if !s.RenewFiles(w.t.Context()) {
		w.t.Fatalf("a new server: %+v", s.renewal)
	}
}

// same reports whether a site is on the server as the model has it.
func (w *walk) same(name string, site *siteModel) bool {
	there := w.s.status(staticSite(w.t, name)).Exists
	if site == nil || !there {
		return site == nil && !there
	}
	data, _ := os.ReadFile(w.s.at("/var/www/" + name + "/public/index.html"))
	if string(data) != site.index {
		return false
	}
	for path, content := range site.hand {
		if data, _ := os.ReadFile(w.s.at(path)); string(data) != content {
			return false
		}
	}
	dbs, _ := w.s.loadDatabases()
	if fmt.Sprint(slices.Sorted(slices.Values(dbs.of(domain(w.t, name))))) != fmt.Sprint(slices.Sorted(maps.Keys(site.dbs))) {
		return false
	}
	for _, of := range site.redis {
		if runs := w.s.redis.running[redisUnit(site.spec.User.String(), of.Name)+".service"]; runs == nil || runs.data != of.data {
			return false
		}
	}
	for db, of := range site.dbs {
		_, proc := w.m.definitions[db]["PROCEDURE p"]
		if w.m.tables[db]["orders"] != of.orders || w.m.users[db] != of.hash || proc != of.proc {
			return false
		}
	}
	return true
}

var numbers = regexp.MustCompile(`[0-9a-f]{8,}|\d+`)

// again repeats a step that was cut off or has failed.
func (w *walk) again(st step) error {
	err := st.do()
	if db, ok := strings.CutPrefix(st.name, "create-database "); ok && err != nil && strings.Contains(err.Error(), "already exists, give it a new password") {
		// It was ready, only the password got lost. The page says the same.
		_, err = w.s.resetDatabasePassword(w.t.Context(), w.s.dbReset(w.t, st.site, db), quiet)
	}
	return err
}

// besides reports whether a program with these arguments runs next to the one that reads what it
// writes. If that one waits for it with synctest.Wait, both always come in the same order.
func besides(args []string) bool { return slices.Contains(args, "dump") }

// failNth is a runner whose nth program fails.
type failNth struct {
	s    *server
	n    *int
	line *string
}

func (f failNth) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if !besides(c.Args) {
		synctest.Wait()
	}
	if *f.n--; *f.n == 0 {
		*f.line = strings.TrimSpace(c.Path + " " + strings.Join(c.Args, " ") + " " + firstOf(c.Stdin))
		return sysrun.Result{Stderr: "INJECTED"}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: "INJECTED"}
	}
	return f.s.Run(ctx, c)
}

func firstOf(r any) string {
	if r == nil {
		return ""
	}
	return "(with input)"
}

// step does something, and looks that no backup has gone that is to be kept.
func (w *walk) step() {
	keeps, err := w.s.retentions()
	if err != nil {
		w.wrong("%v", err)
	}
	w.keeps = []retentions{keeps}
	good := w.good()
	here := maps.Clone(w.sites)
	w.oneStep()
	w.cronLooks() // also after steps that end without look, or the next one could repair what cron has missed
	if keeps, err = w.s.retentions(); err != nil || !slices.ContainsFunc(w.keeps, func(k retentions) bool { return maps.Equal(k, keeps) }) {
		w.wrong("backups are kept for %v now, error %v, want one of %v", keeps, err, w.keeps)
	}
	left := map[string]bool{}
	for _, snap := range w.r.repos[localAddress].snapshots {
		left[snap.ID] = true
	}
	all := slices.Clone(good)
	for _, snap := range w.good() {
		if !slices.ContainsFunc(good, func(s snapshot) bool { return s.ID == snap.ID }) {
			all = append(all, snap)
		}
	}
	// Of two with the same time the rule keeps one, and stays would want both. The clock never makes such.
	type moment struct {
		host, server string
		nano         int64
	}
	twins := map[moment]bool{}
	for _, snap := range all {
		at := moment{snap.Host, snap.Server, snap.Time.UnixNano()}
		if twins[at] {
			w.wrong("two backups of %s are from the same moment, %s: the clock of this test stands still", snap.Host, backupTime(snap.Time))
		}
		twins[at] = true
	}
	now := w.s.now() // and not w.now, for which those of this step would be from the future
	for _, snap := range good {
		if left[snap.ID] {
			continue
		}
		w.lost["backups that have expired"]++
		like := slices.DeleteFunc(slices.Clone(all), func(s snapshot) bool { return s.Host != snap.Host || s.Server != snap.Server })
		present := snap.Host == panelHost || here[snap.Host] != nil && w.sites[snap.Host] != nil
		if !slices.ContainsFunc(w.keeps, func(k retentions) bool { return !stays(snap, like, present, now, k.of(api.BackupLocal)) }) {
			w.wrong("a backup of %s from %s has gone, which is to be kept by each of %v at %s", snap.Host, backupTime(snap.Time), w.keeps, backupTime(now))
		}
	}
}

// good returns the backups on this server that have come to their end.
func (w *walk) good() []snapshot {
	r, err := w.s.localRepository()
	if err != nil {
		w.wrong("%v", err)
		return nil
	}
	snaps, err := w.s.snapshotsIn(w.t.Context(), r, "")
	if err != nil {
		w.wrong("the backups cannot be read: %v", err)
	}
	return snaps
}

// past gives the server a backup for most days of the last months, all with what is there now. Without
// them a walk would be over before anything is old enough to go.
func (w *walk) past() {
	change := RetentionChange{Days: times(minRetention + w.rnd.IntN(12)), Weeks: times(w.rnd.IntN(9)), Months: times(w.rnd.IntN(4))}
	if err := errors.Join(w.s.SetRetention(w.t.Context(), change, quiet), w.s.RunBackups(w.t.Context(), quiet)); err != nil {
		w.wrong("the first backup: %v", err)
		return
	}
	w.learn(w.sites)
	repo := w.r.repos[localAddress]
	var before []fakeSnapshot
	for days := 100; days > 0; days-- {
		if w.rnd.IntN(4) == 0 {
			continue
		}
		for _, snap := range repo.snapshots {
			old := snap
			old.Time = snap.Time.AddDate(0, 0, -days)
			old.ID = madeAt(snap.host, "", old.Time).ID
			if of := w.snaps[snap.ID]; of != nil {
				w.snaps[old.ID] = of
			}
			before = append(before, old)
		}
	}
	repo.snapshots = append(before, repo.snapshots...)
}

func (w *walk) oneStep() {
	if w.rnd.IntN(3) == 0 {
		w.now = w.now.Add(time.Duration(1+w.rnd.IntN(60)) * time.Hour)
	} else {
		w.now = w.now.Add(time.Duration(2+w.rnd.IntN(30)) * time.Minute)
	}
	w.setClock()
	w.work()
	st := w.pick()
	before := cloneAll(w.sites)
	clear(w.s.programs.cut)
	if w.mixes && w.rnd.IntN(2) == 0 {
		w.mixing(st, before)
		return
	}
	if w.fails && w.rnd.IntN(3) == 0 {
		w.failing(st, before)
		return
	}
	cut := w.rnd.IntN(3) == 0
	var points crashes
	if cut {
		points.watch(w.t, w.s, w.r, w.m)
	}
	err := st.do()
	w.s.before = nil
	if err != nil {
		w.say("%s %s: refused: %v", st.site, st.name, err)
		w.refused[strings.SplitN(st.name, " ", 2)[0]+": "+numbers.ReplaceAllString(err.Error(), "#")]++
	} else {
		w.say("%s %s", st.site, st.name)
	}
	if !cut || len(points) == 0 {
		if err == nil {
			st.effect(w.sites)
		}
		if kind, _, _ := strings.Cut(st.name, " "); len(w.s.programs.cut) > 0 && !slices.Contains([]string{"programs", "restore", "delete"}, kind) {
			w.wrong("this has cut off the work of programs: %v", w.s.programs.cut)
		}
		w.learn(before)
		w.look()
		return
	}
	// The power has failed at one of these moments instead, or the agent was killed, and systemd goes on.
	point := points[w.rnd.IntN(len(points))]
	w.say("  but the power has failed before %.150q", point.line)
	w.s, w.r, w.m = point.start(w.t)
	w.equip()
	if w.rnd.IntN(2) == 0 {
		w.s.bootPrograms()
	}
	w.now = w.now.Add(time.Minute)
	w.setClock()
	if err := w.s.finishRestores(w.t.Context()); err != nil {
		w.wrong("the restores cannot be finished: %v", err)
	}
	w.outage(before)
	w.sites = cloneAll(before)
	w.learn(before)
	switch {
	case err != nil:
		w.look()
	case st.either && w.same(st.site, before[st.site]):
		w.say("  it is as before")
		w.look()
	case st.either && w.handReplaced(st.site):
		w.look()
	case st.either:
		w.say("  it is as after")
		st.effect(w.sites)
		w.look()
	default:
		if err := w.again(st); err != nil {
			w.wrong("%s %s, once more after the power cut: %v", st.site, st.name, err)
			return
		}
		w.say("  and once more")
		st.effect(w.sites)
		w.learn(before)
		w.look()
	}
}

// twin is another process of the panel on the same server.
func (w *walk) twin() *server {
	c := *w.s
	c.before = nil
	a := New(w.s.Fake)
	a.guard, a.nameLook, a.root, a.owner, a.locked, a.holdPackages, a.now, a.space = w.s.guard, w.s.nameLook, w.s.root, w.s.owner, w.s.locked, w.s.holdPackages, w.s.now, w.s.space
	a.packages, a.ensureRepo, a.install = w.s.packages, w.s.ensureRepo, w.s.install
	c.Agent = a
	a.run = &c
	return &c
}

// mixing has somebody do something else in the middle of a step.
func (w *walk) mixing(st step, before map[string]*siteModel) {
	at, line, main := 1+w.rnd.IntN(50), "", w.s
	w.together = true
	defer func() { w.together = false }()
	var other step
	var otherErr error
	main.before = func(l string) {
		if besides(strings.Fields(l)) {
			return
		}
		if at--; at != 0 {
			return
		}
		synctest.Wait()
		line = l
		w.s = w.twin()
		ctx, cancel := context.WithTimeout(w.t.Context(), 30*time.Millisecond)
		defer cancel()
		w.ctx = ctx
		for other.name == "" || other.name == "write" || other.name == "nothing" {
			other = w.pick()
		}
		otherErr = other.do()
		w.ctx, w.s = nil, main
	}
	err := st.do()
	main.before = nil
	saved := ""
	if err != nil && strings.HasPrefix(st.name, "redis ") && strings.Contains(err.Error(), "Save it again") {
		// The other one has started an instance again that had just written its data in the other way. That one stays as
		// it was, and what was to go is gone. Saving it again, as it says, does the rest.
		saved = fmt.Sprintf(" (saved again after %q)", err)
		err = w.again(st)
	}
	if strings.HasPrefix(st.name, "upgrade") || strings.HasPrefix(other.name, "upgrade") { // the agent looks again until all is done
		for range 3 {
			if w.s.RenewFiles(w.t.Context()) {
				break
			}
		}
		if err != nil && strings.HasPrefix(st.name, "upgrade") {
			err = nil
		}
	}
	if otherErr != nil && strings.Contains(otherErr.Error(), "are not deleted yet. Apply the programs again") {
		// It did not wait until those that go had ended. The rest is done, and the next change of the site
		// finishes that as well.
		spec, uid, found := w.s.createdSite(domain(w.t, other.site))
		if found == nil {
			found = w.s.followPrograms(w.t.Context(), spec, uid)
		}
		if found != nil && !isReported(found) {
			w.wrong("the programs of %s that go cannot be deleted: %v", other.site, found)
		}
		w.say("  %s %s: %v", other.site, other.name, otherErr)
		otherErr = nil
	}
	if line == "" {
		w.say("%s %s: %v", st.site, st.name, err)
		if err == nil {
			st.effect(w.sites)
		}
		w.learn(before)
		w.look()
		return
	}
	w.say("%s %s: %v%s\n    and in the middle of it, before %.150q\n    %s %s: %v", st.site, st.name, err, saved, line, other.site, other.name, otherErr)
	key := func(st step, err error) string {
		result := "done"
		if err != nil {
			result = numbers.ReplaceAllString(err.Error(), "#")
		}
		return strings.SplitN(st.name, " ", 2)[0] + " (" + result + ")"
	}
	w.mixed[key(st, err)+" / "+key(other, otherErr)]++
	first, second := cloneAll(before), cloneAll(before)
	middle, after := cloneAll(before), cloneAll(before)
	can := func(st step, sites map[string]*siteModel) bool {
		return sites[st.site] != nil || st.site == "everything" || st.name == "apply" || st.either
	}
	onlySecond := otherErr == nil && !can(other, before) // the site is there only since this step
	if otherErr == nil && !onlySecond {
		other.effect(first)
		other.effect(middle)
	}
	if err == nil {
		if can(st, first) {
			st.effect(first)
		}
		st.effect(second)
		st.effect(after)
	}
	if otherErr == nil && can(other, second) {
		other.effect(second)
	}
	w.learn(before, middle, after)
	orders := []map[string]*siteModel{first, second}
	if onlySecond {
		orders = orders[1:]
	}
	var problems []string
	for _, sites := range orders {
		found := w.problems(sites)
		if len(found) == 0 {
			w.sites = sites
			return
		}
		if problems == nil {
			problems = found
		}
	}
	for _, problem := range problems {
		w.wrong("%s", problem)
	}
}

// failing does a step in which one program fails.
func (w *walk) failing(st step, before map[string]*siteModel) {
	n, line := 1+w.rnd.IntN(40), ""
	w.s.Agent.run = failNth{w.s, &n, &line}
	w.s.programs.patient = true
	err := st.do()
	w.s.programs.patient = false
	w.s.Agent.run = w.s
	w.listed = w.listed || strings.Contains(line, " reset-failed sp-cron-")
	switch {
	case line == "" || err == nil:
		if line != "" {
			w.say("%s %s, although this has failed: %.150q", st.site, st.name, line)
		} else {
			w.say("%s %s: %v", st.site, st.name, err)
		}
		if err == nil {
			st.effect(w.sites)
		}
		if err := w.s.finishRestores(w.t.Context()); err != nil { // the agent does that all the time
			w.wrong("the restores cannot be finished: %v", err)
		}
		if st.name == "apply" && err == nil && strings.Contains(line, " sp-redis-") {
			// The site is applied, with a warning about its Redis, and the page shows it until the agent looks again.
			if !w.s.RenewFiles(w.t.Context()) {
				w.wrong("the Redis of %s is not repaired: %+v", st.site, w.s.renewal)
			}
		}
		w.learn(before)
		w.look()
		return
	}
	w.say("%s %s: %.150q has failed: %v", st.site, st.name, line, err)
	if err := w.s.finishRestores(w.t.Context()); err != nil {
		w.wrong("the restores cannot be finished: %v", err)
	}
	w.failed[strings.SplitN(st.name, " ", 2)[0]+": "+numbers.ReplaceAllString(err.Error(), "#")]++
	w.learn(before)
	if st.either || st.name == "apply" && before[st.site] != nil && !strings.Contains(err.Error(), "apply the settings of the site again") && !strings.Contains(err.Error(), "apply it again") || strings.HasPrefix(st.name, "back-up") {
		if st.either {
			w.handReplaced(st.site)
		}
		w.look() // as it was
		if w.odd > 0 {
			return
		}
	}
	if err := w.again(st); err != nil {
		if !strings.Contains(err.Error(), "conflict") {
			w.wrong("%s %s, once more after the failure: %v", st.site, st.name, err)
		}
		w.say("  once more: %v", err)
	} else {
		w.say("  and once more")
		st.effect(w.sites)
	}
	w.learn(before)
	w.look()
}

// withWalk is what backupServer returns, but always made with the clock of synctest. By that one, a
// certificate that another test has made is not valid yet.
var withWalk made

// walkCounts is what the walks of a test have done, by "refused", "failed", "at the same time" and "lost".
type walkCounts map[string]map[string]int

func newWalkCounts() walkCounts {
	return walkCounts{"refused": {}, "failed": {}, "at the same time": {}, "lost": {}}
}

// randomWalk goes through the life of a server, another one for each seed. See walk.
func randomWalk(t *testing.T, seed uint64, counts walkCounts, steps *int) {
	synctest.Test(t, func(t *testing.T) {
		s, r, m := withWalk.start(t, makeBackupServer)
		s.write(crontabDir+"/.placeholder", "")
		s.running["cron.service"] = true
		if err := os.Symlink("/usr/share/zoneinfo/UTC", s.at("/etc/localtime")); err != nil {
			t.Fatal(err)
		}
		w := &walk{t: t, s: s, r: r, m: m, now: s.now(), sites: map[string]*siteModel{}, snaps: map[string]*siteModel{}, apart: map[string]int{}, rnd: rand.New(rand.NewPCG(seed, 7)),
			refused: counts["refused"], failed: counts["failed"], mixed: counts["at the same time"], lost: counts["lost"]}
		all := seed%4 == 1
		w.byHand, w.fails, w.mixes = all || seed%4 == 2, all || seed%4 == 3, all || seed%4 == 0
		w.sites["a.test"] = &siteModel{spec: phpSite(t, "a.test"), index: "one", dbs: map[string]dbModel{"shop": {orders: "one", hash: m.users["shop"], proc: true}}}
		w.setUpReports()
		w.s.installsRedis()
		w.say("the beginning")
		if w.byHand {
			w.install()
		}
		w.look()
		w.past()
		for range 40 {
			w.step()
			if *steps++; w.odd > 0 {
				return
			}
		}
		w.lose()
	})
}

// TestRandomSites also does different things for different seeds, see walk.
func TestRandomSites(t *testing.T) {
	counts := newWalkCounts()
	steps := 0
	randomtest.Each(t, 8, 2, func(t *testing.T, seed uint64) { randomWalk(t, seed, counts, &steps) })
	// A walk in which nearly everything is refused proves nothing, so this is worth a look.
	t.Logf("%d steps", steps)
	for what, of := range counts {
		var lines []string
		for what, n := range of {
			lines = append(lines, fmt.Sprintf("%5d %s", n, what))
		}
		slices.Sort(lines)
		t.Logf("%s:\n%s", what, strings.Join(lines, "\n"))
	}
}

// In these walks a step makes two backups of a site, because it was cut off and done again or something else has
// made one at the same time. As long as the clock stood still during a step, both were from the same moment, one of
// them expired, and that looked like the loss of a backup that is to be kept.
func TestWalksWithTwoBackupsInAStep(t *testing.T) {
	for _, seed := range []uint64{5028, 5031, 5037, 5131} {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			steps := 0
			randomWalk(t, seed, newWalkCounts(), &steps)
		})
	}
}

var withNothing made

// emptyServer is a new server with backups of its own and no site.
func emptyServer(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	return withNothing.start(t, func(t *testing.T) (*server, *fakeRestic, *mariaServer) {
		s := newServer(t)
		m := newMariaServer()
		s.mariadb, s.mariadbDump = m.run, m.dump
		clock := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return clock }
		r := &fakeRestic{s: s, repos: map[string]*fakeRepo{}, now: s.now, fail: map[string]string{}, unreadable: map[string]bool{}}
		s.restic = r.run
		s.space = func(string) (uint64, uint64, error) { return 50 * gigabyte, 100 * gigabyte, nil }
		if err := s.remove(localKeyPath); err != nil {
			t.Fatal(err)
		}
		s.write("/etc/machine-id", "ffffffffffffffffffffffffffffffff\n")
		s.write("/etc/hostname", "web2\n")
		if _, err := s.SetUpBackups(t.Context(), quiet); err != nil {
			t.Fatal(err)
		}
		s.write(crontabDir+"/.placeholder", "")
		s.running["cron.service"] = true
		if err := os.Symlink("/usr/share/zoneinfo/UTC", s.at("/etc/localtime")); err != nil {
			t.Fatal(err)
		}
		return s, r, m
	})
}

// lose has the server burn down. Its backups are all that is left, and go on on a new one.
func (w *walk) lose() {
	old := w.r.repos[localAddress]
	want := map[string]*siteModel{}
	for _, name := range walkSites {
		var best *fakeSnapshot
		for i, snap := range old.snapshots {
			if snap.host != name {
				continue
			}
			if best == nil {
				best = &old.snapshots[i]
				continue
			}
			mine, its := snap.Reason == api.BackupBeforeRestore, best.Reason == api.BackupBeforeRestore
			if mine != its && its || mine == its && !snap.Time.Before(best.Time) {
				best = &old.snapshots[i]
			}
		}
		if best != nil && best.Reason != api.BackupBeforeDeletion {
			want[name] = w.snaps[best.ID].clone()
		}
	}
	number := w.r.n
	w.s, w.r, w.m = emptyServer(w.t)
	w.equip()
	w.r.n = number + 1000
	w.now = w.now.Add(30 * time.Hour)
	w.setClock()
	w.setUpReports()
	repos := cloneRepos(map[string]*fakeRepo{remoteAddress: old})
	w.r.repos[remoteAddress] = repos[remoteAddress]
	if _, err := w.s.SetUpRemote(w.t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: old.password}, quiet); err != nil {
		w.wrong("the remote place cannot be used: %v", err)
		return
	}
	var said []string
	restored, err := w.s.RestoreAll(w.t.Context(), "", func(line string) { said = append(said, line) })
	w.say("the server is lost, and %v are restored elsewhere: %v", restored, err)
	taken := map[string]bool{}
	for _, name := range walkSites {
		if want[name] == nil {
			continue
		}
		clash := false
		for db := range want[name].dbs {
			clash = clash || taken[db]
		}
		if clash {
			if err == nil || !strings.Contains(err.Error(), name) {
				w.wrong("%s needs a database of another site, but nobody says so: %v\n%s", name, err, strings.Join(said, "\n"))
			}
			delete(want, name)
			continue
		}
		for db := range want[name].dbs {
			taken[db] = true
		}
	}
	for _, site := range want {
		w.emptied(site)
	}
	w.sites = want
	w.sites[theReports] = &siteModel{index: "blocked"} // whatever it was before
	w.look()
	w.lost[fmt.Sprintf("%d sites, error %v", len(want)-1, err != nil)]++
	if len(want) == 1 {
		return
	}
	// And the first night there, which must not take the backups of before.
	before := len(w.r.repos[remoteAddress].snapshots)
	w.now = w.now.Add(20 * time.Hour)
	w.setClock()
	if err := w.s.SetRetention(w.t.Context(), forDays(200), quiet); err != nil {
		w.wrong("%v", err)
	}
	if err := w.s.RunBackups(w.t.Context(), quiet); err != nil {
		w.wrong("the first night: %v", err)
	}
	if after := len(w.r.repos[remoteAddress].snapshots); after < before {
		w.wrong("the first night has removed %d backups", before-after)
	}
	w.look()
}
