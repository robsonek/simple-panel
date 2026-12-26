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
	"sync"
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

	// maxRedisAsks is how many sites the dashboard asks about at the same time. For each of them the
	// agent starts a process, and it answers at most 64 requests at once.
	maxRedisAsks = 16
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

	Hint string // about the memory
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
	Used     string
	Evicted  int64
	Warnings []warning
	Problem  string
}

// Known reports whether the server has the instance.
func (r redisRow) Known() bool { return r.State != nil }

func redisRowOf(site store.Site, instance api.RedisInstance) redisRow {
	return redisRow{RedisInstance: instance, Socket: api.RedisSocket(site.Spec.User, instance.Name), Form: redisFormOf(instance)}
}

// tell fills in what the agent knows about the instance.
func (r *redisRow) tell(status api.RedisInstanceStatus) {
	r.State, r.Problem, r.Evicted = new(redisState(status)), status.Problem, status.Evicted
	if answers(status) {
		r.Used = humanSize(status.UsedBytes)
		if percent, ok := fullness(status); ok {
			r.Used += fmt.Sprintf(" of %s (%d%%)", humanSize(status.LimitBytes), percent)
		}
	}
	if w := redisWarning(status); w != nil && status.State == api.ServiceRuns {
		r.Warnings = []warning{*w}
	}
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

func redisState(status api.RedisInstanceStatus) statusLabel {
	percent, _ := fullness(status)
	switch {
	case status.State == api.ServiceStarting:
		return statusLabel{"Starting", "status-blue"}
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
	percent, known := fullness(status)
	switch {
	case status.State == api.ServiceStarting:
		return nil
	case status.State != api.ServiceRuns:
		return &warning{Kind: "danger", Title: name + " does not run", Text: needed + " " + strings.TrimPrefix(status.Problem, "It does not run. ")}
	case !answers(status):
		return nil // see redisUnclear
	case status.Refusing && known && status.UsedBytes >= status.LimitBytes:
		return &warning{Kind: "danger", Title: name + " is full and takes no new data", Text: "What the site wants to add fails, such as new jobs of its queue and new sessions. Give it more memory, or look at what in it is not needed any more."}
	case status.Refusing:
		return &warning{Kind: "danger", Title: name + " takes no new data", Text: "What the site wants to add fails, such as new jobs of its queue and new sessions. " + status.Problem}
	case status.Refuse && percent >= fullRedis:
		return &warning{Kind: "warning", Title: fmt.Sprintf("%s is %d%% full", name, percent), Text: "Once it is full, it takes no new data: new jobs of the queue and new sessions fail then. Give it more memory, or look at what in it is not needed any more."}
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
	Lines []readyLine
	Notes []template.HTML
}

// readyLinesOf returns the lines for a kind of site. Only what the page shows depends on the kind: the
// instances are the same for all of them.
func readyLinesOf(site store.Site, instances []api.RedisInstance) *readyLines {
	socketOf := func(refuse bool) string {
		if i := slices.IndexFunc(instances, func(instance api.RedisInstance) bool { return instance.Refuse == refuse }); i >= 0 {
			return api.RedisSocket(site.Spec.User, instances[i].Name)
		}
		return ""
	}
	removes, refuses := socketOf(false), socketOf(true)
	if removes == "" && refuses == "" || site.Spec.PHP == nil {
		return nil
	}
	switch site.Spec.PHP.Preset {
	case api.PresetLaravel:
		return laravelLines(removes, refuses)
	case api.PresetWordPress:
		return wordPressLines(removes, refuses)
	}
	socket := removes
	if socket == "" {
		socket = refuses
	}
	return &readyLines{
		Lines: []readyLine{{ID: "lines-php", Where: "This is how a program connects in PHP:", Text: "$redis = new Redis();\n$redis->connect('" + socket + "');"}},
		Notes: []template.HTML{"If a program asks for a host and a port, enter the socket as the host and 0 as the port. There is no password."},
	}
}

// laravelLines knows that sessions, the queue and the locks of Laravel use the connection "default", and
// that only the cache has one of its own, but with the same host. So two instances need one more line
// than .env can have.
func laravelLines(removes, refuses string) *readyLines {
	first := removes
	if refuses != "" {
		first = refuses
	}
	env := []string{"REDIS_CLIENT=phpredis", "REDIS_HOST=" + first, "REDIS_PORT=0"}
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
	switch {
	case refuses == "":
		lines.Notes = append(lines.Notes, "Sessions and the queue stay where they are, because this Redis removes data when it is full. They need one that refuses new data.")
	case removes == "":
		lines.Notes = append(lines.Notes, "The cache stays where it is, because it could fill this Redis, which then takes no new jobs and sessions. It needs one that removes what was used least recently.")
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
	Fresh  bool       // the server has no Redis yet, so the first one installs it

	Ready *readyLines

	Unknown string     // why nothing is known about the instances
	Locked  string     // why the forms cannot be used
	Pending *store.Job // that applies the list and has not ended
	Failed  *store.Job // the one that applied it last, if it did not succeed
	Reapply bool       // applying the list again would help
	Wait    string     // to poll while Pending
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
	tab := redisTab{Version: list.Version(), Locked: s.listLock(r, site, "Redis")}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	tab.Reapply = tab.Failed != nil
	if tab.Pending != nil && r.Method == http.MethodGet {
		tab.Wait = fmt.Sprintf("/sites/%d/redis/wait?job=%d", site.ID, tab.Pending.ID)
	}
	settled := tab.Pending == nil && site.Status() != store.SiteWorking
	state, err := s.redisStatusOf(r.Context(), site.Spec.Domain)
	if err != nil {
		tab.Unknown = agentProblem(err) + " It is therefore not known how the Redis of this site is."
	}
	tab.Fresh = err == nil && state.Version == ""
	taken := slices.Clone(list.Going)
	var there []api.RedisInstance // as far as anybody knows
	for _, instance := range list.Instances {
		row := redisRowOf(site, instance)
		taken = append(taken, instance.Name)
		if i := slices.IndexFunc(state.Instances, func(one api.RedisInstanceStatus) bool { return one.Name == instance.Name }); i >= 0 {
			row.tell(state.Instances[i])
		} else if err == nil && settled {
			row.Problem, tab.Reapply = "It is not on the server.", true
		}
		if row.Problem == "" || row.Known() {
			there = append(there, instance)
		}
		tab.Instances = append(tab.Instances, row)
	}
	for _, one := range state.Instances {
		if slices.ContainsFunc(list.Instances, func(instance api.RedisInstance) bool { return instance.Name == one.Name }) {
			continue
		}
		taken = append(taken, one.Name)
		if settled { // otherwise a difference is only a matter of time
			row := redisRowOf(site, one.RedisInstance)
			row.Going = slices.Contains(list.Going, one.Name)
			row.tell(one)
			tab.Unlisted = append(tab.Unlisted, row)
		}
	}
	most := s.mostRedis(r.Context())
	tab.propose(taken, most)
	if tab.keep(typed) && notice != "" {
		notice += " What you typed is still in the form."
	}
	tab.hint(most)
	tab.Ready = readyLinesOf(site, there)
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
	return false, nil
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

// addRedis needs no code: what it makes is empty, and nobody but the site reaches it. It also takes over
// one that only the server has, with its data.
func (s *server) addRedis(w http.ResponseWriter, r *http.Request) error {
	return s.setRedis(w, r, r.PostForm.Get("name"), "Add Redis to ", " added: ", s.Store.AddRedis)
}

// changeRedis needs no code: nothing that must stay is lost, and the site can do the same by itself.
func (s *server) changeRedis(w http.ResponseWriter, r *http.Request) error {
	return s.setRedis(w, r, r.PathValue("name"), "Change the Redis of ", " changed: ", s.Store.ChangeRedis)
}

// setRedis stores an instance with one of the methods of the store.
func (s *server) setRedis(w http.ResponseWriter, r *http.Request, named, title, did string,
	change func(ctx context.Context, siteID, version int64, instance api.RedisInstance, title string, actorID int64, now time.Time) (int64, error)) error {
	site, list, err := s.redisSiteOf(r)
	if err != nil {
		return err
	}
	name, err := redisNameOf(named)
	if err != nil {
		return err
	}
	form := readRedisForm(name, r.PostForm)
	if refused, err := s.refuseRedisForm(w, r, site, list, &form); refused || err != nil {
		return err
	}
	var present *api.RedisInstanceStatus
	if state, err := s.redisStatusOf(r.Context(), site.Spec.Domain); err == nil { // otherwise only the agent can tell
		if i := slices.IndexFunc(state.Instances, func(one api.RedisInstanceStatus) bool { return one.Name == name }); i >= 0 {
			present = &state.Instances[i]
		}
	}
	var instance api.RedisInstance
	if !form.fill(&instance, present, s.mostRedis(r.Context())) {
		return s.renderRedis(w, r, http.StatusUnprocessableEntity, site, list, "", &form)
	}
	id, err := change(r.Context(), site.ID, list.Version(), instance, title+site.Spec.Domain.String(), visitOf(r).session.UserID, time.Now())
	return s.redisQueued(w, r, fmt.Sprintf("%s Redis %s%s%s", site.Spec.Domain, name, did, redisWords(instance)), id, err, &form)
}

func (s *server) applyRedis(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.redisSiteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseRedisForm(w, r, site, list, nil); refused || err != nil {
		return err
	}
	title := "Apply the Redis of " + site.Spec.Domain.String()
	id, err := s.Store.ApplyRedis(r.Context(), site.ID, list.Version(), title, visitOf(r).session.UserID, time.Now())
	return s.redisQueued(w, r, title, id, err, nil)
}

// redisToRemove returns the instance that a form is to remove, which can be one that only the server
// has. ok is false if it has answered.
func (s *server) redisToRemove(w http.ResponseWriter, r *http.Request) (site store.Site, list store.RedisList, instance api.RedisInstance, ok bool, err error) {
	if site, list, err = s.redisSiteOf(r); err != nil {
		return
	}
	name, err := redisNameOf(r.PathValue("name"))
	if err != nil {
		return site, list, instance, false, err
	}
	if i := slices.IndexFunc(list.Instances, func(one api.RedisInstance) bool { return one.Name == name }); i >= 0 {
		instance = list.Instances[i]
	} else {
		state, err := s.redisStatusOf(r.Context(), site.Spec.Domain)
		if err != nil {
			return site, list, instance, false, &statusError{http.StatusServiceUnavailable, "The panel does not know this Redis, and the server could not be asked about it. Nothing was removed. Try again in a moment."}
		}
		i := slices.IndexFunc(state.Instances, func(one api.RedisInstanceStatus) bool { return one.Name == name })
		if i < 0 {
			return site, list, instance, false, noSuchRedis()
		}
		instance = state.Instances[i].RedisInstance
	}
	refused, err := s.refuseRedisForm(w, r, site, list, nil)
	return site, list, instance, !refused && err == nil, err
}

// prepareRedisRemoval checks everything about a removal except the code.
func (s *server) prepareRedisRemoval(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, instance, ok, err := s.redisToRemove(w, r)
	if !ok {
		return "", false, err
	}
	what := "For a cache that means that the site fills it again"
	if instance.Refuse {
		what = "Jobs that still wait in it never run, and whoever has a session in it has to log in again"
	}
	return fmt.Sprintf("This removes Redis %s of %s with all of its data. That is in no backup, so it cannot be had back. %s.\n"+
		"Whatever of the site still uses it shows errors from then on. So take its lines out of the settings of the site first.", instance.Name, site.Spec.Domain, what), true, nil
}

// removeRedis runs after prepareRedisRemoval and with a valid code.
func (s *server) removeRedis(w http.ResponseWriter, r *http.Request) error {
	site, list, instance, ok, err := s.redisToRemove(w, r)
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

// askRedis asks about the instances of all sites that have any, in the background, for the dashboard. All
// of them share the time that a page has.
func (s *server) askRedis(ctx context.Context, all *sync.WaitGroup, h *health, sites map[int64][]api.RedisInstance) {
	h.Redis = make([]siteRedis, 0, len(sites))
	for _, site := range h.Sites {
		if len(sites[site.ID]) > 0 && site.Status() != store.SiteWorking {
			h.Redis = append(h.Redis, siteRedis{Site: site})
		}
	}
	all.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, s.agentTimeout)
		defer cancel()
		room := make(chan struct{}, maxRedisAsks)
		var asked sync.WaitGroup
		for i := range h.Redis {
			one := &h.Redis[i]
			asked.Go(func() {
				select {
				case room <- struct{}{}:
					defer func() { <-room }()
				case <-ctx.Done():
					one.Unknown = "The server did not answer in time."
					return
				}
				state, err := s.redisStatusOf(ctx, one.Site.Spec.Domain)
				if err != nil {
					one.Unknown = agentProblem(err)
				}
				one.Instances = state.Instances
			})
		}
		asked.Wait()
	})
}

// siteRedis is what the dashboard knows about the instances of a site.
type siteRedis struct {
	Site      store.Site
	Instances []api.RedisInstanceStatus
	Unknown   string // why it knows nothing, or ""
}

func (h *health) aboutRedis() {
	for _, one := range h.Redis {
		name := one.Site.Spec.Domain.String()
		if one.Unknown != "" {
			h.cannotCheck("the Redis of "+name, one.Unknown)
		}
		for _, instance := range one.Instances {
			if redisUnclear(instance) {
				h.cannotCheck(fmt.Sprintf("how full Redis %s of %s is", instance.Name, name), "It gives no answer. The tab Redis of the site says more.")
			}
			if w := redisWarning(instance); w != nil {
				w.Title = name + ": " + w.Title
				w.Path, w.Link = fmt.Sprintf("/sites/%d/redis", one.Site.ID), "Go to its Redis"
				h.warn(*w)
			}
		}
	}
}

// redisNotes are the warnings about running instances for the overview of a site. One that does not run
// is among what differs on the server anyway.
func (s *server) redisNotes(ctx context.Context, site store.Site) (notes []string) {
	const unknown = "It is not known right now how full the Redis of this site is."
	list, err := s.Store.Redis(ctx, site.ID)
	if err != nil {
		s.Log.Error("cannot read which Redis a site has", "site", site.Spec.Domain.String(), "error", err)
		return []string{unknown}
	}
	if len(list.Instances) == 0 || site.Status() == store.SiteWorking {
		return nil
	}
	state, err := s.redisStatusOf(ctx, site.Spec.Domain)
	if err != nil {
		return []string{unknown}
	}
	for _, one := range state.Instances {
		if w := redisWarning(one); w != nil && one.State == api.ServiceRuns {
			notes = append(notes, w.Title+". "+w.Text)
		}
	}
	return notes
}
