package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
)

// The instances of Redis of a site are in the store of the panel, and every change goes to the agent
// with all of them, as a job of the queue. What an instance says about itself comes from the agent,
// but the site can change that, so nothing here relies on it.

const (
	redisVersionField = "redis_version" // see store.Applied.Version

	redisChanged = "The Redis of this site was changed meanwhile, so nothing was done."

	// fullRedis is how many percent of its memory an instance that refuses new data can use before the
	// panel warns.
	fullRedis = 85
)

// What somebody can choose for an instance that is full.
const (
	redisRemoves = "remove"
	redisRefuses = "refuse"
)

// redisForm is the form for an instance.
type redisForm struct {
	Name         ident.RedisName
	Memory, Full string
	Errors       map[string]string

	Hint   string // about the memory
	Accept string // the warning to read before it is sent once more, see losesJobs
}

func redisFormOf(instance api.RedisInstance) redisForm {
	form := redisForm{Name: instance.Name, Memory: strconv.Itoa(instance.MemoryMB), Full: redisRemoves}
	if instance.Refuse {
		form.Full = redisRefuses
	}
	return form
}

func readRedisForm(name ident.RedisName, values url.Values) redisForm {
	return redisForm{Name: name, Memory: strings.TrimSpace(values.Get("memory")), Full: values.Get("full")}
}

// fill puts the form into an instance. It returns false and says why at the fields if it cannot.
// present is what the server has of it, or nil, and most the largest memory, or 0 if that is not known.
// The agent looks again at all of this.
func (f *redisForm) fill(instance *api.RedisInstance, present *api.RedisInstanceStatus, most int) bool {
	f.Errors = map[string]string{}
	memory, err := strconv.Atoi(f.Memory)
	refuse := f.Full == redisRefuses
	switch {
	case err != nil:
		f.Errors["memory"] = "Enter a whole number of MB."
	case memory < api.MinRedisMemory:
		f.Errors["memory"] = fmt.Sprintf("Redis needs at least %d MB.", api.MinRedisMemory)
	case most > 0 && memory > most && (present == nil || present.MemoryMB < memory):
		f.Errors["memory"] = fmt.Sprintf("At most %d MB are possible, which is half of the memory of this server.", most)
	case memory > api.RedisMemoryLimit:
		f.Errors["memory"] = fmt.Sprintf("At most %d MB are possible, and no more than half of the memory of this server.", api.RedisMemoryLimit)
	case present != nil && refuse && (memory != present.MemoryMB || !present.Refuse) && present.UsedBytes > int64(memory)<<20:
		f.Errors["memory"] = fmt.Sprintf("It has %s in use, and with this choice it must not remove any of that. Give it more memory.", humanSize(present.UsedBytes))
	}
	if !refuse && f.Full != redisRemoves {
		f.Errors["full"] = "Choose what happens when it is full."
	}
	if len(f.Errors) > 0 {
		return false
	}
	*instance = api.RedisInstance{Name: f.Name, MemoryMB: memory, Refuse: refuse}
	return true
}

// redisWords describes an instance for the audit log.
func redisWords(instance api.RedisInstance) string {
	full := "removes data when it is full"
	if instance.Refuse {
		full = "refuses new data when it is full"
	}
	return fmt.Sprintf("%d MB, %s", instance.MemoryMB, full)
}

// redisRow is an instance on the page.
type redisRow struct {
	api.RedisInstance
	Socket string
	Form   redisForm
	Going  bool // its removal has not succeeded so far

	// What the agent has told. Without an answer, State is nil.
	State    *statusLabel
	Differs  string // how it is on the server, if that is not what the panel wants
	Used     string
	Limit    string // that the site has given it itself, if it is another one than was applied
	Evicted  int64
	Warnings []warning
	Problem  string
}

// Starts reports whether it is not ready yet.
func (r redisRow) Starts() bool { return r.State != nil && *r.State == redisStarting }

func redisRowOf(site store.Site, instance api.RedisInstance) redisRow {
	return redisRow{RedisInstance: instance, Socket: api.RedisSocket(site.Spec.User, instance.Name), Form: redisFormOf(instance)}
}

// tell fills in what the agent knows about the instance.
//
// During a change, the instance has its new limit before the agent has noted that, so only a settled one
// says something about the site.
func (r *redisRow) tell(status api.RedisInstanceStatus, settled bool) {
	r.State, r.Problem, r.Evicted = new(redisState(status)), status.Problem, status.Evicted
	if settled && status.Altered {
		r.Problem = strings.TrimSpace(r.Problem + " The site has given it other settings, which hold until it starts again. To have yours back at once, save it again.")
	}
	if answers(status) {
		r.Used = humanSize(status.UsedBytes)
		if percent, ok := fullness(status); ok {
			r.Used += fmt.Sprintf(" of %s (%d%%)", humanSize(status.LimitBytes), percent)
		}
		switch {
		case !settled:
		case status.LimitBytes <= 0:
			r.Limit = "None"
		case status.LimitBytes != int64(status.MemoryMB)<<20:
			r.Limit = humanSize(status.LimitBytes)
		}
	}
	if w := redisWarning(status); w != nil && status.State == api.ServiceRuns {
		r.Warnings = []warning{*w}
	}
}

// redisDifference says how an instance on the server is not what the panel wants, or returns "". It
// compares what was applied: what the site has changed itself with CONFIG SET is no matter between the
// panel and the server. found is nil if the server does not have the instance.
func redisDifference(wanted api.RedisInstance, found *api.RedisInstanceStatus) string {
	name := "Redis " + wanted.Name.String()
	switch {
	case found == nil:
		return name + " is not on the server."
	case found.RedisInstance != wanted:
		return fmt.Sprintf("%s has other settings on the server than in the panel. There it has %s.", name, redisHas(found.RedisInstance))
	}
	return ""
}

// redisStillThere is redisDifference for an instance whose removal has not succeeded. It is in no list any
// more, so nothing else would say that it is still there.
func redisStillThere(name ident.RedisName, found *api.RedisInstanceStatus) string {
	if found == nil {
		return ""
	}
	return fmt.Sprintf("Redis %s was to be removed, but is still there with its data.", name)
}

// redisChanges says what it does to apply the whole list.
func redisChanges(list store.RedisList, state api.RedisStatus) (changes []string) {
	for _, wanted := range list.Instances {
		name := "Redis " + wanted.Name.String()
		switch found := findRedis(state.Instances, wanted.Name); {
		case found == nil:
			changes = append(changes, name+" is set up, without any data.")
		case found.RedisInstance != wanted:
			changes = append(changes, fmt.Sprintf("%s gets %s. Until now it has %s.", name, redisHas(wanted), redisHas(found.RedisInstance)))
		}
	}
	for _, name := range list.Going {
		if findRedis(state.Instances, name) != nil {
			changes = append(changes, fmt.Sprintf("Redis %s is removed with all of its data.", name))
		}
	}
	if len(changes) == 0 {
		changes = []string{"The server has all that is listed here. This only finishes what was cut off."}
	}
	return changes
}

// redisHas is redisWords within a sentence.
func redisHas(instance api.RedisInstance) string {
	return strings.Replace(redisWords(instance), ",", " and", 1)
}

// losesJobs is the warning before an instance that refuses new data becomes one that removes data, or "".
// It can have a queue and sessions.
func losesJobs(present, wanted api.RedisInstance) string {
	if !present.Refuse || wanted.Refuse {
		return ""
	}
	return fmt.Sprintf("Redis %s keeps all that it has now. From then on, it removes what was used least recently once it is full: jobs that wait in it and sessions can be lost.", wanted.Name)
}

// acceptField has the warning that somebody has read. Another one is shown first.
const acceptField = "accept"

const readTheWarning = "Nothing was done yet. Read the warning first."

// findRedis returns the instance with this name, or nil.
func findRedis(instances []api.RedisInstanceStatus, name ident.RedisName) *api.RedisInstanceStatus {
	if i := slices.IndexFunc(instances, func(one api.RedisInstanceStatus) bool { return one.Name == name }); i >= 0 {
		return &instances[i]
	}
	return nil
}

// redisSettled reports whether a difference between the panel and the server is more than a matter of
// time, or of a restore whose settings the panel has not got yet.
func redisSettled(site store.Site, list store.RedisList) bool {
	pending, _ := splitApply(list.Applied)
	return pending == nil && site.Status() != store.SiteWorking && !site.Restored()
}

// answers reports whether an instance has said how it is. None uses no memory at all.
func answers(status api.RedisInstanceStatus) bool {
	return status.State == api.ServiceRuns && status.UsedBytes > 0
}

// fullness is how many percent of its memory an instance uses. ok is false if it has no limit or gives
// no answer. The numbers can be any that the site has chosen.
func fullness(status api.RedisInstanceStatus) (percent int, ok bool) {
	if !answers(status) || status.LimitBytes <= 0 {
		return 0, false
	}
	return int(min(float64(status.UsedBytes)/float64(status.LimitBytes)*100, 999)), true
}

var redisStarting = statusLabel{"Starting", "status-blue"}

func redisState(status api.RedisInstanceStatus) statusLabel {
	percent, _ := fullness(status)
	switch {
	case status.State == api.ServiceStarting:
		return redisStarting
	case status.State == api.ServiceMissing:
		return statusLabel{"Not set up", "status-red"}
	case status.State != api.ServiceRuns:
		return statusLabel{"Does not run", "status-red"}
	case !answers(status):
		return statusLabel{"Runs, but gives no answer", "status-orange"}
	case status.Refusing:
		return statusLabel{"Takes no new data", "status-red"}
	case status.Refuse && percent >= fullRedis:
		return statusLabel{"Almost full", "status-orange"}
	}
	return statusLabel{"Running", "status-green"}
}

// redisWarning says what somebody has to do about an instance, or returns nil. The title begins with the
// name of the instance.
func redisWarning(status api.RedisInstanceStatus) *warning {
	const needed = "As long as that is so, what the site keeps in it is missing, and its pages may show errors."
	name := "Redis " + status.Name.String()
	names := []string{status.Name.String()}
	percent, known := fullness(status)
	switch {
	case status.State == api.ServiceStarting:
		return nil
	case status.State != api.ServiceRuns:
		return &warning{Key: "redis-down", Names: names, Kind: "danger", Title: name + " does not run", Text: needed + " " + strings.TrimPrefix(status.Problem, "It does not run. ")}
	case !answers(status):
		return nil // see redisUnclear
	case status.Refusing && known && status.UsedBytes >= status.LimitBytes:
		return &warning{Key: "redis-full", Names: names, Kind: "danger", Title: name + " is full and takes no new data", Text: "Pages of the site that add a job or use a session show an error. Give it more memory, or look at what in it is not needed any more."}
	case status.Refusing:
		return &warning{Key: "redis-full", Names: names, Kind: "danger", Title: name + " takes no new data", Text: "Pages of the site that add a job or use a session show an error. " + status.Problem}
	case status.Refuse && percent >= fullRedis:
		return &warning{Key: "redis-almost", Names: names, Kind: "warning", Title: fmt.Sprintf("%s is %d%% full", name, percent), Text: "Once it is full, it takes no new data, and pages of the site that add a job or use a session show an error. Give it more memory, or look at what in it is not needed any more."}
	}
	return nil
}

// redisUnclear reports whether nobody knows if redisWarning would have something to say: an instance
// that must not get full gives no answer.
func redisUnclear(status api.RedisInstanceStatus) bool {
	return status.State == api.ServiceRuns && status.Refuse && !answers(status)
}

// readyLine is a text for a file of the site, with a button that copies it.
type readyLine struct {
	ID    string        // for the button
	Where template.HTML // it goes, the beginning of a sentence that ends with File
	File  string
	Text  string
}

// readyLines are what somebody needs who wants to use the instances.
type readyLines struct {
	Careful []template.HTML // what has to be read before the lines are used
	Lines   []readyLine
	Notes   []template.HTML
}

// readyLinesOf returns the lines for a kind of site. instances are those of the server, if that is known:
// whoever follows the lines must not get jobs into one that removes them. Only what the page shows depends on the kind: the
// instances are the same for all of them.
func readyLinesOf(site store.Site, instances []api.RedisInstance) *readyLines {
	socketOf := func(refuse bool) string {
		if i := slices.IndexFunc(instances, func(instance api.RedisInstance) bool { return instance.Refuse == refuse }); i >= 0 {
			return api.RedisSocket(site.Spec.User, instances[i].Name)
		}
		return ""
	}
	removes, refuses := socketOf(false), socketOf(true)
	alike := ident.RedisName{} // the second one, if it does the same as the first one
	if len(instances) == 2 && instances[0].Refuse == instances[1].Refuse {
		alike = instances[1].Name
	}
	if removes == "" && refuses == "" || site.Spec.PHP == nil {
		return nil
	}
	switch site.Spec.PHP.Preset {
	case api.PresetLaravel:
		return laravelLines(removes, refuses, alike)
	case api.PresetWordPress:
		lines := wordPressLines(removes, refuses)
		if len(instances) > 1 {
			lines.Notes = append(lines.Notes, "These lines use only one of the two, because WordPress needs no more. The other one is for programs of your own.")
		}
		return lines
	}
	socket := removes
	if socket == "" {
		socket = refuses
	}
	lines := &readyLines{
		Lines: []readyLine{{ID: "lines-php", Where: "This is how a program connects in PHP:", Text: "$redis = new Redis();\n$redis->connect('" + socket + "');"}},
		Notes: []template.HTML{"If a program asks for a host and a port, enter the socket as the host and 0 as the port. There is no password."},
	}
	if len(instances) > 1 {
		lines.Notes = append(lines.Notes, "Each Redis has a socket of its own, see above. These lines are for one of them.")
	}
	return lines
}

// laravelLines knows that sessions, the queue and the locks of Laravel use the connection "default", and
// that only the cache has one of its own, but with the same host. So two instances need one more line
// than .env can have.
//
// Drivers that must not use the only instance are not among the lines, because nobody here knows what the
// project uses instead. If they use Redis so far, somebody has to change them: hence Careful.
func laravelLines(removes, refuses string, alike ident.RedisName) *readyLines {
	first := removes
	if refuses != "" {
		first = refuses
	}
	env := []string{"REDIS_CLIENT=phpredis", "REDIS_HOST=" + first, "REDIS_PORT=0", "REDIS_PASSWORD=null"}
	if removes != "" && refuses != "" {
		env = append(env, "REDIS_CACHE_HOST="+removes)
	}
	if removes != "" {
		env = append(env, "CACHE_STORE=redis")
	}
	if refuses != "" {
		env = append(env, "SESSION_DRIVER=redis", "QUEUE_CONNECTION=redis")
	}
	lines := &readyLines{Lines: []readyLine{{ID: "lines-env", Where: "Put these lines into this file, in place of those that it has with the same names:", File: ".env", Text: strings.Join(env, "\n")}}}
	if removes != "" && refuses != "" {
		lines.Lines = append(lines.Lines, readyLine{ID: "lines-config", Where: "The cache has an instance of its own, and Laravel needs one more line for that. It takes the place of <code>'host'</code> in the section <code>'cache'</code> below <code>'redis'</code>, in this file:",
			File: "config/database.php", Text: "'host' => env('REDIS_CACHE_HOST', env('REDIS_HOST', '127.0.0.1')),"})
	}
	refusing, removing := template.HTML("or add a second Redis first."), template.HTML("or add a second Redis first.")
	if alike != (ident.RedisName{}) {
		second := template.HTML("Redis " + template.HTMLEscapeString(alike.String()))
		refusing, removing = "or have "+second+" above refuse new data first.", "or have "+second+" above remove what was used least recently first."
		lines.Notes = append(lines.Notes, "These lines do not use "+second+", because both do the same when they are full.")
	}
	switch {
	case refuses == "":
		lines.Careful = append(lines.Careful, "If <code>.env</code> has <code>SESSION_DRIVER=redis</code> or <code>QUEUE_CONNECTION=redis</code>, sessions and jobs would land in this Redis, which can remove them. Set those to another driver that the project can use, for example <code>database</code>, "+refusing)
	case removes == "":
		lines.Careful = append(lines.Careful, "If <code>.env</code> has <code>CACHE_STORE=redis</code>, the cache would fill this Redis, which then takes no new jobs and sessions. Set that to another driver that the project can use, for example <code>database</code>, "+removing)
	}
	if removes != "" && refuses != "" {
		lines.Notes = append(lines.Notes, "If <code>.env</code> has a line <code>REDIS_URL</code>, take it out: it leads elsewhere.")
	} else {
		lines.Notes = append(lines.Notes, "If <code>.env</code> has a line <code>REDIS_URL</code> or <code>REDIS_CACHE_HOST</code>, take it out: it leads elsewhere.")
	}
	if refuses != "" {
		lines.Notes = append(lines.Notes, "Visitors have to log in once more after this change. Jobs that wait in the present queue stay there, so let it become empty first.")
	}
	lines.Notes = append(lines.Notes, "If the project keeps its configuration in a cache, run <code>php artisan config:cache</code> afterwards. Up to Laravel 10, <code>CACHE_STORE</code> is called <code>CACHE_DRIVER</code>.")
	return lines
}

// wordPressLines knows that WordPress uses Redis only as a cache.
func wordPressLines(removes, refuses string) *readyLines {
	socket, notes := removes, []template.HTML{"Then install the plugin Redis Object Cache and turn the cache on in its settings."}
	if removes == "" {
		socket = refuses
		notes = append(notes, "WordPress uses Redis as a cache only. So change this one above to remove what was used least recently: otherwise it takes nothing new once it is full.")
	}
	return &readyLines{
		Lines: []readyLine{{ID: "lines-wordpress", Where: "Put these lines above the comment that says to stop editing, in this file:", File: "wp-config.php",
			Text: "define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + socket + "');"}},
		Notes: notes,
	}
}

// redisTab is the data of the Redis tab.
type redisTab struct {
	Instances []redisRow
	Unlisted  []redisRow // that the server has and the list has not
	Version   int64

	Add    *redisForm // for a new one, nil if there can be none now
	Second bool       // that would be the second one

	WordPress bool // the site is one, which needs no second one
	Fresh     bool // the server has no Redis yet, so the first one installs it

	Ready *readyLines

	Unknown string     // why nothing is known about the instances
	Locked  string     // why the forms cannot be used
	Pending *store.Job // that applies the list and has not ended
	Failed  *store.Job // the one that applied it last, if it did not succeed
	Reapply bool       // applying the list again would help
	Changes []string   // what that does, if it is known
	Accept  string     // as for a form, before the list is applied
	Wait    string     // to poll while Pending
	Starts  string     // to poll until no instance starts any more
}

// redisSiteOf returns the site that the path names and its instances.
func (s *server) redisSiteOf(r *http.Request) (store.Site, store.RedisList, error) {
	site, err := s.phpSite(r)
	if err != nil {
		return site, store.RedisList{}, err
	}
	list, err := s.Store.Redis(r.Context(), site.ID)
	return site, list, err
}

func (s *server) redisStatusOf(ctx context.Context, domain ident.Domain) (api.RedisStatus, error) {
	return callAgent[api.RedisStatus](ctx, s, api.OpRedisStatus, api.SiteRef{Domain: domain})
}

// mostRedis is the largest memory of an instance on this server in MB, or 0 if that is not known.
func (s *server) mostRedis(ctx context.Context) int {
	server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	if err != nil {
		return 0
	}
	return api.MaxRedisMemory(server.MemoryMB)
}

// renderRedis shows the tab. typed is a form that somebody has sent, which is shown again as it was, or
// nil.
func (s *server) renderRedis(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.RedisList, notice string, typed *redisForm) error {
	return s.renderRedisTab(w, r, status, site, list, notice, typed, "")
}

// renderRedisTab is renderRedis with a warning that has to be read before the whole list is applied.
func (s *server) renderRedisTab(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.RedisList, notice string, typed *redisForm, accept string) error {
	tab := redisTab{Version: list.Version(), Accept: accept, Locked: s.listLock(r, site, "Redis")}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	tab.Reapply = tab.Failed != nil
	if tab.Pending != nil && r.Method == http.MethodGet {
		tab.Wait = fmt.Sprintf("/sites/%d/redis/wait?job=%d", site.ID, tab.Pending.ID)
	}
	settled := redisSettled(site, list)
	state, err := s.redisStatusOf(r.Context(), site.Spec.Domain)
	if err != nil {
		tab.Unknown = agentProblem(err) + " It is therefore not known how the Redis of this site is."
		if len(list.Instances) > 0 {
			tab.Unknown += " The lines for the settings of the site are here again once it is."
		}
	}
	if tab.Locked == "" {
		tab.Locked = redisLock(list, err == nil)
	}
	tab.Fresh = err == nil && state.Version == "" && !state.Unclear
	taken := slices.Clone(list.Going)
	// As the server has them, and only that: whoever follows the lines puts jobs and sessions into one of
	// them. The panel cannot tell by its jobs, because the last one can have been about another instance.
	var there []api.RedisInstance
	for _, instance := range list.Instances {
		row := redisRowOf(site, instance)
		taken = append(taken, instance.Name)
		found := findRedis(state.Instances, instance.Name)
		if settled && err == nil {
			if row.Differs = redisDifference(instance, found); row.Differs != "" {
				tab.Reapply = true
			}
		}
		if found != nil {
			row.tell(*found, settled)
			there = append(there, found.RedisInstance)
		}
		tab.Instances = append(tab.Instances, row)
	}
	for _, one := range state.Instances {
		if slices.ContainsFunc(list.Instances, func(instance api.RedisInstance) bool { return instance.Name == one.Name }) {
			continue
		}
		taken = append(taken, one.Name)
		if settled {
			row := redisRowOf(site, one.RedisInstance)
			row.Going = slices.Contains(list.Going, one.Name)
			row.tell(one, settled)
			tab.Unlisted = append(tab.Unlisted, row)
		}
	}
	if tab.Pending == nil && r.Method == http.MethodGet && slices.ContainsFunc(state.Instances, redisStarts) {
		tab.Starts = fmt.Sprintf("/sites/%d/redis/wait", site.ID)
	}
	most := s.mostRedis(r.Context())
	if tab.Reapply && err == nil {
		tab.Changes = redisChanges(list, state)
	}
	tab.propose(taken, most)
	if tab.keep(typed) && notice != "" && notice != readTheWarning {
		notice += " What you typed is still in the form."
	}
	tab.hint(most)
	tab.Ready = readyLinesOf(site, there)
	tab.WordPress = site.Spec.PHP.Preset == api.PresetWordPress
	return s.renderSite(w, r, status, "sites_redis", site, notice, tab)
}

// propose offers a new instance if a name is left, which is not one of taken. The first one is for a
// cache. The second one is for what the first one does not do.
func (t *redisTab) propose(taken []ident.RedisName, most int) {
	t.Second = len(t.Instances) > 0
	memory := api.DefaultRedisMemory
	if most > 0 {
		memory = min(memory, most)
	}
	for _, name := range ident.RedisNames() {
		if !slices.Contains(taken, name) {
			t.Add = new(redisFormOf(api.RedisInstance{Name: name, MemoryMB: memory, Refuse: t.Second && !t.Instances[0].Refuse}))
			return
		}
	}
}

// keep puts what somebody has typed into the form that it belongs to, and reports whether that is still
// there.
func (t *redisTab) keep(typed *redisForm) bool {
	if typed == nil {
		return false
	}
	for _, rows := range [][]redisRow{t.Instances, t.Unlisted} {
		for i := range rows {
			if rows[i].Name == typed.Name {
				rows[i].Form = *typed
				return true
			}
		}
	}
	if t.Add != nil {
		typed.Name = t.Add.Name
		t.Add = typed
	}
	return t.Add != nil
}

// hint says at each field how much memory is possible.
func (t *redisTab) hint(most int) {
	text := fmt.Sprintf("At least %d MB.", api.MinRedisMemory)
	if most > 0 {
		text = fmt.Sprintf("From %d to %d MB. The most is half of the memory of this server.", api.MinRedisMemory, most)
	}
	text += " Redis only takes what its data needs."
	for i := range t.Instances {
		t.Instances[i].Form.Hint = text
	}
	for i := range t.Unlisted {
		t.Unlisted[i].Form.Hint = text
	}
	if t.Add != nil {
		t.Add.Hint = text
	}
}

func redisStarts(status api.RedisInstanceStatus) bool { return status.State == api.ServiceStarting }

// waitForRedis loads the tab again once the job has ended that it waits for, or without one, once no
// instance starts any more: that can take longer than the job, which does not wait for it.
func (s *server) waitForRedis(w http.ResponseWriter, r *http.Request) error {
	if r.Form.Has("job") {
		return s.waitForList(w, r)
	}
	site, err := s.phpSite(r)
	if err != nil {
		return err
	}
	if state, err := s.redisStatusOf(r.Context(), site.Spec.Domain); err != nil || slices.ContainsFunc(state.Instances, redisStarts) {
		w.WriteHeader(http.StatusNoContent)
		return nil //nolint:nilerr // the page asks again
	}
	w.Header().Set("HX-Refresh", "true")
	return nil
}

func (s *server) siteRedisPage(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.redisSiteOf(r)
	if err != nil {
		return err
	}
	return s.renderRedis(w, r, http.StatusOK, site, list, "", nil)
}

// refuseRedisForm answers a form that cannot be used now. It returns false if it can.
func (s *server) refuseRedisForm(w http.ResponseWriter, r *http.Request, site store.Site, list store.RedisList, typed *redisForm) (refused bool, err error) {
	version, err := strconv.ParseInt(r.PostForm.Get(redisVersionField), 10, 64)
	switch {
	case err != nil || version != list.Version():
		return true, s.renderRedis(w, r, http.StatusConflict, site, list, redisChanged, typed)
	case s.listLock(r, site, "Redis") != "":
		return true, s.renderRedis(w, r, http.StatusConflict, site, list, "", typed)
	}
	if len(list.Adding) == 0 {
		return false, nil
	}
	_, unknown := s.redisStatusOf(r.Context(), site.Spec.Domain)
	if redisLock(list, unknown == nil) == "" {
		return false, nil
	}
	return true, s.renderRedis(w, r, http.StatusConflict, site, list, "", typed)
}

// redisLock says why the list cannot be changed because of an instance that is to be added, or returns "".
// The server may have one with this name that nobody has seen. Only the request that adds it refuses that,
// so a change, the removal or an application of all has to wait until the page can show it. The panel knows
// only of its last job that it adds one, so all others wait as well. known says that the agent has answered.
func redisLock(list store.RedisList, known bool) string {
	if len(list.Adding) == 0 {
		return ""
	}
	name := "Redis " + list.Adding[0].String()
	if pending, _ := splitApply(list.Applied); pending != nil {
		return name + " is being added. The Redis of this site can be changed once that has ended."
	}
	if !known {
		return name + " was to be added, but that did not succeed, and it is not known what the server has of it. Until then, the Redis of this site cannot be changed."
	}
	return ""
}

// redisQueued finishes a request that was to change the instances, with what the store returned. what
// tells the audit log about it.
func (s *server) redisQueued(w http.ResponseWriter, r *http.Request, what string, id int64, err error, typed *redisForm) error {
	if !errors.Is(err, store.ErrSiteChanged) {
		return s.listQueued(w, r, api.OpRedisApply, what, id, err)
	}
	site, list, err := s.redisSiteOf(r)
	if err != nil {
		return err
	}
	return s.renderRedis(w, r, http.StatusConflict, site, list, redisChanged, typed)
}

func noSuchRedis() error {
	return &statusError{http.StatusNotFound, "This site has no such Redis. It may have been removed."}
}

// redisNameOf reads which instance a request is about.
func redisNameOf(text string) (ident.RedisName, error) {
	name, err := ident.ParseRedisName(text)
	if err != nil {
		return name, noSuchRedis()
	}
	return name, nil
}

// takeOverField is in the form for an instance that only the server has.
const takeOverField = "take_over"

// addRedis needs no code: what it makes is empty, and nobody but the site reaches it. It also takes over
// one that only the server has, with its data, if the page has shown that.
func (s *server) addRedis(w http.ResponseWriter, r *http.Request) error {
	takeOver := r.PostForm.Has(takeOverField)
	return s.setRedis(w, r, redisSetting{name: r.PostForm.Get("name"), title: "Add Redis to ", did: " added: ", add: !takeOver,
		store: func(ctx context.Context, siteID, version int64, instance api.RedisInstance, title string, actorID int64, now time.Time) (int64, error) {
			return s.Store.AddRedis(ctx, siteID, version, instance, takeOver, title, actorID, now)
		}})
}

// changeRedis needs no code: nothing that must stay is lost, and the site can do the same by itself.
func (s *server) changeRedis(w http.ResponseWriter, r *http.Request) error {
	return s.setRedis(w, r, redisSetting{name: r.PathValue("name"), title: "Change the Redis of ", did: " changed: ", store: s.Store.ChangeRedis})
}

// redisSetting is what the two forms with settings do differently.
type redisSetting struct {
	name       string
	title, did string // for the job, before the site, and for the audit log
	add        bool   // the server must not have the instance
	store      func(ctx context.Context, siteID, version int64, instance api.RedisInstance, title string, actorID int64, now time.Time) (int64, error)
}

func (s *server) setRedis(w http.ResponseWriter, r *http.Request, what redisSetting) error {
	site, list, err := s.redisSiteOf(r)
	if err != nil {
		return err
	}
	name, err := redisNameOf(what.name)
	if err != nil {
		return err
	}
	form := readRedisForm(name, r.PostForm)
	if refused, err := s.refuseRedisForm(w, r, site, list, &form); refused || err != nil {
		return err
	}
	var present *api.RedisInstanceStatus
	if state, err := s.redisStatusOf(r.Context(), site.Spec.Domain); err == nil { // otherwise only the agent can tell
		present = findRedis(state.Instances, name)
	}
	if what.add && present != nil {
		// Without what was typed: the form that the page has now is about the one that is there.
		return s.renderRedis(w, r, http.StatusConflict, site, list, fmt.Sprintf("The server has Redis %s already, which the page did not show. So nothing was done.", name), nil)
	}
	var instance api.RedisInstance
	if !form.fill(&instance, present, s.mostRedis(r.Context())) {
		return s.renderRedis(w, r, http.StatusUnprocessableEntity, site, list, "", &form)
	}
	before := instance // without an answer, that is as far as the panel knows
	if present != nil {
		before = present.RedisInstance
	} else if i := slices.IndexFunc(list.Instances, func(one api.RedisInstance) bool { return one.Name == name }); i >= 0 {
		before = list.Instances[i]
	}
	if form.Accept = losesJobs(before, instance); form.Accept != "" && r.PostForm.Get(acceptField) != form.Accept {
		return s.renderRedis(w, r, http.StatusOK, site, list, readTheWarning, &form)
	}
	id, err := what.store(r.Context(), site.ID, list.Version(), instance, what.title+site.Spec.Domain.String(), visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrNeedsPHP) { // since a moment ago
		return noPHP()
	}
	return s.redisQueued(w, r, fmt.Sprintf("%s Redis %s%s%s", site.Spec.Domain, name, what.did, redisWords(instance)), id, err, &form)
}

func (s *server) applyRedis(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.redisSiteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseRedisForm(w, r, site, list, nil); refused || err != nil {
		return err
	}
	// It is about all instances, so nobody has chosen what becomes of each of them.
	state, err := s.redisStatusOf(r.Context(), site.Spec.Domain)
	if err != nil {
		return s.renderRedis(w, r, http.StatusConflict, site, list, "The server does not say right now what it has, so nothing was done. Try again in a moment.", nil)
	}
	var warnings []string
	for _, wanted := range list.Instances {
		if found := findRedis(state.Instances, wanted.Name); found != nil {
			if text := losesJobs(found.RedisInstance, wanted); text != "" {
				warnings = append(warnings, text)
			}
		}
	}
	if warning := strings.Join(warnings, " "); warning != "" && r.PostForm.Get(acceptField) != warning {
		return s.renderRedisTab(w, r, http.StatusOK, site, list, readTheWarning, nil, warning)
	}
	title := "Apply the Redis of " + site.Spec.Domain.String()
	id, err := s.Store.ApplyRedis(r.Context(), site.ID, list.Version(), title, visitOf(r).session.UserID, time.Now())
	return s.redisQueued(w, r, title, id, err, nil)
}

// redisToRemove returns the instance that a form is to remove, as the server has it, which can be one that
// the panel does not list. Without an answer it is what the panel wants, and unknown. ok is false if it has
// answered.
func (s *server) redisToRemove(w http.ResponseWriter, r *http.Request) (site store.Site, list store.RedisList, instance api.RedisInstance, unknown, ok bool, err error) {
	if site, list, err = s.redisSiteOf(r); err != nil {
		return
	}
	name, err := redisNameOf(r.PathValue("name"))
	if err != nil {
		return site, list, instance, false, false, err
	}
	state, silent := s.redisStatusOf(r.Context(), site.Spec.Domain)
	unknown = silent != nil
	listed := slices.IndexFunc(list.Instances, func(one api.RedisInstance) bool { return one.Name == name })
	switch found := findRedis(state.Instances, name); {
	case found != nil:
		instance = found.RedisInstance
	case listed >= 0:
		instance = list.Instances[listed]
	case unknown:
		return site, list, instance, true, false, &statusError{http.StatusServiceUnavailable, "The panel does not know this Redis, and the server could not be asked about it. Nothing was removed. Try again in a moment."}
	default:
		return site, list, instance, false, false, noSuchRedis()
	}
	refused, err := s.refuseRedisForm(w, r, site, list, nil)
	return site, list, instance, unknown, !refused && err == nil, err
}

// prepareRedisRemoval checks everything about a removal except the code.
func (s *server) prepareRedisRemoval(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, instance, unknown, ok, err := s.redisToRemove(w, r)
	if !ok {
		return "", false, err
	}
	const jobs = "obs that still wait in it never run, and whoever has a session in it has to log in again"
	what := "For a cache that means that the site fills it again"
	switch {
	case instance.Refuse:
		what = "J" + jobs
	case unknown:
		what = "The server does not say right now what it is for: j" + jobs
	}
	return fmt.Sprintf("This removes Redis %s of %s with all of its data. That is in no backup, so it cannot be had back. %s.\n"+
		"Whatever of the site still uses it shows errors from then on. So take its lines out of the settings of the site first.", instance.Name, site.Spec.Domain, what), true, nil
}

// removeRedis runs after prepareRedisRemoval and with a valid code.
func (s *server) removeRedis(w http.ResponseWriter, r *http.Request) error {
	site, list, instance, _, ok, err := s.redisToRemove(w, r)
	if !ok {
		return err
	}
	title := fmt.Sprintf("Remove Redis %s of %s", instance.Name, site.Spec.Domain)
	id, err := s.Store.RemoveRedis(r.Context(), site.ID, list.Version(), instance.Name, title, visitOf(r).session.UserID, time.Now())
	return s.redisQueued(w, r, fmt.Sprintf("%s Redis %s removed", site.Spec.Domain, instance.Name), id, err, nil)
}

// hasRedis says what a site has of Redis, in the panel or on the server.
type hasRedis struct {
	Names   []ident.RedisName
	Unknown bool // the server can have more
}

func (h hasRedis) some() bool { return len(h.Names) > 0 }

// redisNamesOf returns the instances of a site, also those that only the server has.
func (s *server) redisNamesOf(ctx context.Context, site store.Site) (hasRedis, error) {
	var has hasRedis
	list, err := s.Store.Redis(ctx, site.ID)
	if err != nil || site.Spec.PHP == nil {
		return has, err
	}
	state, err := s.redisStatusOf(ctx, site.Spec.Domain)
	has.Unknown = err != nil
	for _, name := range ident.RedisNames() {
		if slices.ContainsFunc(list.Instances, func(one api.RedisInstance) bool { return one.Name == name }) ||
			slices.ContainsFunc(state.Instances, func(one api.RedisInstanceStatus) bool { return one.Name == name }) {
			has.Names = append(has.Names, name)
		}
	}
	return has, nil
}

// askRedis returns the questions about the instances of all sites that have any, for the dashboard.
func (s *server) askRedis(h *health, sites map[int64]store.RedisList) (questions []siteQuestion) {
	h.Redis = make([]siteRedis, 0, len(sites))
	for _, site := range h.Sites {
		if list, some := sites[site.ID]; some && site.Status() != store.SiteWorking {
			h.Redis = append(h.Redis, siteRedis{Site: site, List: list})
		}
	}
	for i := range h.Redis {
		one := &h.Redis[i]
		questions = append(questions, siteQuestion{
			ask: func(ctx context.Context) {
				state, err := s.redisStatusOf(ctx, one.Site.Spec.Domain)
				if err != nil {
					one.Unknown = noAnswer(err)
				}
				one.Instances = state.Instances
			},
			late: func(err error) { one.Unknown = noAnswer(err) },
		})
	}
	return questions
}

// siteRedis is what the dashboard knows about the instances of a site.
type siteRedis struct {
	Site      store.Site
	List      store.RedisList
	Instances []api.RedisInstanceStatus // on the server
	Unknown   string                    // why it knows nothing, or ""
}

func (h *health) aboutRedis() {
	for _, one := range h.Redis {
		name := one.Site.Spec.Domain.String()
		warn := func(w warning) {
			w.Site = name
			w.Title = name + ": " + w.Title
			w.Path, w.Link = fmt.Sprintf("/sites/%d/redis", one.Site.ID), "Go to its Redis"
			h.warn(w)
		}
		if one.Unknown != "" {
			h.cannotCheckAt(name, "the Redis of "+name, one.Unknown, aboutRedis...)
			continue
		}
		for _, instance := range one.Instances {
			if slices.Contains(one.List.Going, instance.Name) {
				h.skip(name, "Redis "+instance.Name.String()+" of "+name, "It is to be removed.", "redis-down", "redis-full", "redis-almost")
				continue // see below: nobody has to give it more memory
			}
			if instance.State == api.ServiceStarting {
				h.skip(name, "Redis "+instance.Name.String()+" of "+name, "It is starting.", "redis-down", "redis-full", "redis-almost")
			}
			if instance.State == api.ServiceRuns && !answers(instance) && !redisUnclear(instance) { // which is no trouble
				h.skip(name, "how full Redis "+instance.Name.String()+" of "+name+" is", "It gives no answer.", "redis-full", "redis-almost")
			}
			if redisUnclear(instance) {
				h.cannotCheckAt(name, fmt.Sprintf("how full Redis %s of %s is", instance.Name, name), "It gives no answer. The tab Redis of the site says more.", "redis-full", "redis-almost")
			}
			if instance.State != api.ServiceRuns && h.isWorkedOn(one.Site.Spec.Domain) {
				h.skip(name, "Redis "+instance.Name.String()+" of "+name, "The site is being changed right now.", "redis-down", "redis-full", "redis-almost")
			} else if w := redisWarning(instance); w != nil {
				warn(*w)
			}
		}
		// A site that the server does not have lacks all of it, which is said anyway.
		if !redisSettled(one.Site, one.List) || h.lacks(one.Site.Spec.Domain) {
			h.skip(name, "whether the Redis of "+name+" is as in the panel", notSettled, "redis-differs")
			continue
		}
		for _, name := range one.List.Going {
			if text := redisStillThere(name, findRedis(one.Instances, name)); text != "" {
				warn(warning{Key: "redis-differs", Names: []string{name.String()}, Kind: "warning", Title: "Redis " + name.String() + " was not removed", Text: text + " Try it again on the tab Redis."})
			}
		}
		for _, wanted := range one.List.Instances {
			found := findRedis(one.Instances, wanted.Name)
			switch text := redisDifference(wanted, found); {
			case text == "":
			case found == nil:
				h.skip(name, "Redis "+wanted.Name.String()+" of "+name, "The server does not have it.", "redis-down", "redis-full", "redis-almost")
				warn(warning{Key: "redis-differs", Names: []string{wanted.Name.String()}, Kind: "danger", Title: strings.TrimSuffix(text, "."), Text: "The panel lists it, so the site may need it. Apply it again on the tab Redis."})
			default:
				warn(warning{Key: "redis-differs", Names: []string{wanted.Name.String()}, Kind: "warning", Title: "Redis " + wanted.Name.String() + " has other settings than in the panel", Text: text + " Apply it again on the tab Redis, or save there what it is to have."})
			}
		}
	}
}

// lacks reports whether the server certainly has nothing of a site.
func (h *health) lacks(domain ident.Domain) bool {
	return h.Check != nil && h.Check.Sites != nil && !slices.ContainsFunc(h.Check.Sites, func(site api.CheckedSite) bool { return site.Domain == domain })
}

// redisNotes are for the overview of a site: warnings about running instances, and how those of the server
// are not what the panel wants. An instance that is listed there but does not run is among what the agent
// says about the site.
func (s *server) redisNotes(ctx context.Context, site store.Site) (warnings, differences []string) {
	const unknown = "It is not known right now how the Redis of this site is."
	list, err := s.Store.Redis(ctx, site.ID)
	if err != nil {
		s.Log.Error("cannot read which Redis a site has", "site", site.Spec.Domain.String(), "error", err)
		return []string{unknown}, nil
	}
	if len(list.Instances)+len(list.Going) == 0 || site.Status() == store.SiteWorking {
		return nil, nil
	}
	state, err := s.redisStatusOf(ctx, site.Spec.Domain)
	if err != nil {
		return []string{unknown}, nil
	}
	for _, one := range state.Instances {
		if w := redisWarning(one); w != nil && one.State == api.ServiceRuns && !slices.Contains(list.Going, one.Name) {
			warnings = append(warnings, w.Title+". "+w.Text)
		}
	}
	if redisSettled(site, list) {
		var texts []string
		for _, wanted := range list.Instances {
			texts = append(texts, redisDifference(wanted, findRedis(state.Instances, wanted.Name)))
		}
		for _, name := range list.Going {
			texts = append(texts, redisStillThere(name, findRedis(state.Instances, name)))
		}
		for _, text := range texts {
			if text != "" {
				differences = append(differences, text+" The tab Redis can apply it again.")
			}
		}
	}
	return warnings, differences
}
