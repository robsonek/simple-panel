package web

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The instances of Redis of a site are in the store of the panel, and every change goes to the agent
// with all of them, as a job of the queue. What an instance says about itself comes from the agent,
// but the site can change that, so nothing here relies on it.

const (
	redisVersionField = "redis_version" // see redisVersion

	// fullRedis is how many percent of its memory an instance that refuses new data can use before the
	// panel warns.
	fullRedis = 85
)

var redisChanged = texts.Of("sites_redis.changed")

// What somebody can choose for an instance that is full.
const (
	redisRemoves = "remove"
	redisRefuses = "refuse"
)

// redisForm is the form for an instance.
type redisForm struct {
	Name         ident.RedisName
	Memory, Full string
	Errors       map[string]texts.Text
	Hint         texts.Text // about the memory
}

// MemoryID is the ID of its first field. The page can have several forms.
func (f redisForm) MemoryID() string { return "memory-" + f.Name.String() }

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
	f.Errors = map[string]texts.Text{}
	memory, err := strconv.Atoi(f.Memory)
	refuse := f.Full == redisRefuses
	switch {
	case err != nil:
		f.Errors["memory"] = texts.Of("sites_redis.memory_number")
	case memory < api.MinRedisMemory:
		f.Errors["memory"] = texts.Of("sites_redis.memory_least", "least", api.MinRedisMemory)
	case most > 0 && memory > most && (present == nil || present.MemoryMB < memory):
		f.Errors["memory"] = texts.Of("sites_redis.memory_most", "most", most)
	case memory > api.RedisMemoryLimit:
		f.Errors["memory"] = texts.Of("sites_redis.memory_limit", "most", api.RedisMemoryLimit)
	case present != nil && refuse && (memory != present.MemoryMB || !present.Refuse) && present.UsedBytes > int64(memory)<<20:
		f.Errors["memory"] = texts.Of("sites_redis.memory_in_use", "used", humanSize(present.UsedBytes))
	}
	if !refuse && f.Full != redisRemoves {
		f.Errors["full"] = texts.Of("sites_redis.choose_full")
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
	api.RedisInstance // as the panel wants it, or as the server has it if only that does
	Form              redisForm
	Unfolded          bool   // somebody has sent the form, which comes back
	Going             bool   // its removal has not succeeded so far
	Leaving           bool   // it is being removed
	Socket            string // of one that only the server has, which is not among the lines for the applications

	// What the agent has told.
	State   statusLabel
	Used    texts.Text
	Evicted int64
	Notes   []texts.Text // what is not as usual
}

func redisRowOf(instance api.RedisInstance) redisRow {
	return redisRow{RedisInstance: instance, Form: redisFormOf(instance)}
}

// redisView is what the page knows when it describes an instance.
type redisView struct {
	silent  bool       // the agent has not answered
	settled bool       // the site has all of its settings, and no job changes it, see siteAtRest
	pending *store.Job // that applies the list, or nil
}

// changes reports whether the job that is on its way is about an instance. A difference is only a matter of time then, and
// for all others it is one as before.
func (v redisView) changes(name ident.RedisName) bool {
	if v.pending == nil {
		return false
	}
	var job api.RedisApply
	if err := json.Unmarshal(v.pending.Payload, &job); err != nil {
		return true
	}
	return slices.Contains(job.Remove, name) || slices.ContainsFunc(job.Instances, func(one api.RedisInstance) bool { return one.Name == name })
}

// tell fills in how the instance is. found is what the server has of it, or nil.
//
// During a change, the instance has its new limit before the agent has noted that, so only a settled one
// says something about the site.
func (r *redisRow) tell(found *api.RedisInstanceStatus, view redisView) {
	changes := view.changes(r.Name)
	r.State = r.label(found, view)
	if found == nil {
		return
	}
	note := func(text texts.Text) { r.Notes = append(r.Notes, text) }
	if r.Evicted = found.Evicted; answers(*found) {
		r.Used = texts.Of("sites_redis.used", "used", humanSize(found.UsedBytes))
		if percent, ok := fullness(*found); ok {
			r.Used = texts.Of("sites_redis.used_of", "used", humanSize(found.UsedBytes), "limit", humanSize(found.LimitBytes), "percent", percent)
		}
	}
	differs := found.RedisInstance != r.RedisInstance
	switch {
	case r.Leaving:
	case r.Going:
		note(texts.Of("sites_redis.still_there"))
	case differs && changes:
		note(texts.Of("sites_redis.not_yet"))
	case differs && view.settled && found.Refuse:
		note(texts.Of("sites_redis.server_refuses", "memory", found.MemoryMB))
	case differs && view.settled:
		note(texts.Of("sites_redis.server_removes", "memory", found.MemoryMB))
	}
	switch {
	case !view.settled || changes || !found.Altered && found.LimitBytes == int64(found.MemoryMB)<<20 || !answers(*found):
	case found.LimitBytes <= 0:
		note(texts.Of("sites_redis.no_limit_by_site"))
	case found.LimitBytes != int64(found.MemoryMB)<<20:
		note(texts.Of("sites_redis.limit_by_site", "limit", humanSize(found.LimitBytes)))
	default:
		note(texts.Of("sites_redis.settings_by_site"))
	}
	if percent, _ := fullness(*found); found.Refuse && !found.Refusing && percent >= fullRedis {
		note(texts.Of("sites_redis.will_be_full"))
	}
	switch problem := texts.Verbatim(oneLine(found.Problem)); {
	case found.Problem == "" || r.bar(*found) != nil: // which says it
	case redisStarts(*found):
		note(texts.Of("sites_redis.shows_once_ready", "problem", problem))
	default:
		note(problem)
	}
}

// label says in a word how the instance is, the worst that is true of it. "Running" in green is only what the server has
// answered about, is as the panel wants it, has room and no problem: everything else is a reason for another word, and
// TestCalmWordOfRedis goes through all that the agent tells.
func (r *redisRow) label(found *api.RedisInstanceStatus, view redisView) statusLabel {
	const red, orange, blue, grey = "status-red", "status-orange", "status-blue", "status-secondary"
	changes := view.changes(r.Name)
	switch {
	case view.silent:
		return statusLabel{texts.Of("sites_redis.not_known"), orange}
	case found == nil && view.settled && !changes:
		return statusLabel{texts.Of("sites_redis.not_on_server"), red}
	case found == nil:
		return statusLabel{texts.Of("sites_redis.not_on_server"), grey}
	case found.State == api.ServiceMissing:
		return statusLabel{texts.Of("sites_redis.not_set_up"), red}
	case found.State != api.ServiceRuns && found.State != api.ServiceStarting:
		return statusLabel{texts.Of("sites_redis.does_not_run"), red}
	case found.Refusing:
		return statusLabel{texts.Of("sites_redis.takes_nothing"), red}
	case r.Leaving:
		return statusLabel{texts.Of("sites_redis.being_removed"), blue}
	case r.Going:
		return statusLabel{texts.Of("sites_redis.not_removed"), orange}
	case found.State == api.ServiceStarting:
		return statusLabel{texts.Of("sites_redis.starting"), blue}
	case !answers(*found):
		return statusLabel{texts.Of("sites_redis.silent"), orange}
	}
	percent, _ := fullness(*found)
	differs := found.RedisInstance != r.RedisInstance || found.Altered || found.LimitBytes != int64(found.MemoryMB)<<20
	switch {
	case found.Refuse && percent >= fullRedis:
		return statusLabel{texts.Of("sites_redis.almost_full"), orange}
	case found.Problem != "":
		return statusLabel{texts.Of("sites_redis.not_in_order"), orange}
	case differs && changes:
		return statusLabel{texts.Of("sites_redis.being_changed"), blue}
	case differs && view.settled:
		return statusLabel{texts.Of("sites_redis.other_settings"), orange}
	case differs: // nobody knows what it is to have: a job changes the site, or its settings are still in a backup
		return statusLabel{texts.Of("sites_redis.not_known"), orange}
	}
	return statusLabel{texts.Of("sites_redis.running"), "status-green"}
}

// bar returns what is on top of the page about an instance that the site cannot use, or nil. Nobody has to repair one that
// is to go.
func (r *redisRow) bar(found api.RedisInstanceStatus) *bar {
	w := redisWarning(found)
	if w == nil || w.Kind != "danger" || r.Going {
		return nil
	}
	one := &bar{Path: "#settings-" + r.Name.String(), Link: texts.Of("sites_redis.to_settings")}
	reason := texts.Verbatim(oneLine(strings.TrimPrefix(found.Problem, "It does not run. ")))
	switch {
	case found.State != api.ServiceRuns:
		one.Title, one.Text = texts.Of("sites_redis.down", "name", r.Name), texts.Of("sites_redis.down_why", "reason", reason)
		if found.Problem == "" {
			one.Text = texts.Of("sites_redis.down_text")
		}
		if found.State != api.ServiceMissing { // otherwise to save it again sets it up
			one.Path = ""
		}
	case found.LimitBytes > 0 && found.UsedBytes >= found.LimitBytes:
		one.Title, one.Text = texts.Of("sites_redis.full", "name", r.Name), texts.Of("sites_redis.full_why", "reason", reason)
		if found.Problem == "" {
			one.Text = texts.Of("sites_redis.full_text")
		}
	default:
		one.Title, one.Text, one.Path = texts.Of("sites_redis.refusing", "name", r.Name), texts.Of("sites_redis.refusing_why", "reason", reason), ""
		if found.Problem == "" {
			one.Text = texts.Of("sites_redis.refusing_text")
		}
	}
	return one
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

// redisChanges says what it does to apply the whole list, a line for each instance, and nothing if the server has all.
func redisChanges(site store.Site, list store.RedisList, state api.RedisStatus) (changes []string) {
	for _, wanted := range list.Instances {
		switch found := findRedis(state.Instances, wanted.Name); {
		case found == nil:
			changes = append(changes, inQuestion(texts.Of("sites_redis.asks_new", "name", wanted.Name)))
		case found.RedisInstance != wanted:
			change := []texts.Text{texts.Of("sites_redis.asks_changed", "name", wanted.Name, "wanted", redisGets(wanted), "present", redisGets(found.RedisInstance))}
			if lost := redisLoses(site, wanted, found, false); lost != nil {
				change = append(change, lost)
			}
			changes = append(changes, inQuestion(change...))
		}
	}
	for _, name := range list.Going {
		if findRedis(state.Instances, name) != nil {
			changes = append(changes, inQuestion(texts.Of("sites_redis.asks_gone", "name", name)))
		}
	}
	return changes
}

func redisGets(instance api.RedisInstance) texts.Text {
	if instance.Refuse {
		return texts.Of("sites_redis.has_refuses", "memory", instance.MemoryMB)
	}
	return texts.Of("sites_redis.has_removes", "memory", instance.MemoryMB)
}

// redisHas is redisWords within a sentence.
func redisHas(instance api.RedisInstance) string {
	return strings.Replace(redisWords(instance), ",", " and", 1)
}

// redisLoses says what is lost if an instance gets these settings, or returns nil. One that refuses new data can have a queue
// and sessions, so whoever makes it one that removes data is asked. found is what the server has of it, or nil, and silent
// says that nobody knows that. It has nothing in it that changes while the Redis is at work, such as how much is in use: a
// question that is another one at the time of the answer can never be confirmed.
func redisLoses(site store.Site, wanted api.RedisInstance, found *api.RedisInstanceStatus, silent bool) texts.Text {
	name, domain, memory := wanted.Name, site.Spec.Domain, wanted.MemoryMB
	switch {
	case wanted.Refuse:
		return nil
	case silent:
		return texts.Of("sites_redis.asks_loses_unknown", "name", name, "site", domain, "memory", memory)
	case found == nil || !found.Refuse:
		return nil
	}
	room := int64(found.MemoryMB) << 20
	if answers(*found) { // the site can have given it another limit, or none
		if room = max(room, found.LimitBytes); found.LimitBytes <= 0 {
			room = math.MaxInt64
		}
	}
	if int64(memory)<<20 < room {
		return texts.Of("sites_redis.asks_loses_now", "name", name, "site", domain, "memory", memory)
	}
	return texts.Of("sites_redis.asks_loses", "name", name, "site", domain)
}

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
	return pending == nil && siteAtRest(site)
}

// siteAtRest is redisSettled without the jobs that are only about the list.
func siteAtRest(site store.Site) bool { return site.Status() != store.SiteWorking && !site.Restored() }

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
		return &warning{Key: "redis-full", Names: names, Kind: "danger", Title: name + " is full and takes no new data", Text: strings.TrimSpace("Pages of the site that add a job or use a session show an error. Give it more memory, or look at what in it is not needed any more. " + status.Problem)}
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
	ID    string     // for the button
	Where texts.Text // it goes
	File  string     // which that is, or ""
	Text  string
}

// readyLines are what somebody needs who wants to use the instances in one kind of application.
type readyLines struct {
	ID      string     // of the fold
	For     texts.Text // which application
	Careful texts.Text // what has to be read before the lines are used, or nil
	Sockets []redisSocket
	Lines   []readyLine
	Notes   []texts.Text
}

type redisSocket struct {
	Name   ident.RedisName
	Socket string
}

// readyLinesOf returns the lines for the kind of the site first, and then those for any program. instances are those of
// the server, if that is known: whoever follows the lines must not get jobs into one that removes them. Only what the page
// shows depends on the kind: the instances are the same for all of them.
func readyLinesOf(site store.Site, instances []api.RedisInstance) []readyLines {
	first := func(refuse bool) (name ident.RedisName, socket string) {
		if i := slices.IndexFunc(instances, func(instance api.RedisInstance) bool { return instance.Refuse == refuse }); i >= 0 {
			return instances[i].Name, api.RedisSocket(site.Spec.User, instances[i].Name)
		}
		return name, ""
	}
	name, removes := first(false)
	other, refuses := first(true)
	alike := ident.RedisName{} // the second one, if it does the same as the first one
	if len(instances) == 2 && instances[0].Refuse == instances[1].Refuse {
		alike = instances[1].Name
	}
	if removes == "" && refuses == "" || site.Spec.PHP == nil {
		return nil
	}
	socket := removes
	if socket == "" {
		name, socket = other, refuses
	}
	program := readyLines{ID: "for-php", For: texts.Of("sites_redis.for_other_php"),
		Lines: []readyLine{{ID: "lines-php", Where: texts.Of("sites_redis.where_php"), Text: "$redis = new Redis();\n$redis->connect('" + socket + "');"}},
		Notes: []texts.Text{texts.Of("sites_redis.note_host")},
	}
	for _, instance := range instances {
		program.Sockets = append(program.Sockets, redisSocket{instance.Name, api.RedisSocket(site.Spec.User, instance.Name)})
	}
	if len(instances) > 1 {
		program.Notes = append(program.Notes, texts.Of("sites_redis.note_which", "name", name))
	}
	switch site.Spec.PHP.Preset {
	case api.PresetLaravel:
		return []readyLines{laravelLines(removes, refuses, alike), program}
	case api.PresetWordPress:
		lines := wordPressLines(removes, refuses)
		if len(instances) > 1 {
			lines.Notes = append(lines.Notes, texts.Of("sites_redis.note_wordpress_one"))
		}
		return []readyLines{lines, program}
	}
	program.For = texts.Of("sites_redis.for_php")
	return []readyLines{program}
}

// laravelLines knows that sessions, the queue and the locks of Laravel use the connection "default", and
// that only the cache has one of its own, but with the same host. So two instances need one more line
// than .env can have.
//
// Drivers that must not use the only instance are not among the lines, because nobody here knows what the
// project uses instead. If they use Redis so far, somebody has to change them: hence Careful.
func laravelLines(removes, refuses string, alike ident.RedisName) readyLines {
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
	lines := readyLines{ID: "for-laravel", For: texts.Of("sites_redis.for_laravel"),
		Lines: []readyLine{{ID: "lines-env", Where: texts.Of("sites_redis.where_env"), File: ".env", Text: strings.Join(env, "\n")}}}
	if removes != "" && refuses != "" {
		lines.Lines = append(lines.Lines, readyLine{ID: "lines-config", Where: texts.Of("sites_redis.where_config"),
			File: "config/database.php", Text: "'host' => env('REDIS_CACHE_HOST', env('REDIS_HOST', '127.0.0.1')),"})
	}
	two := alike != ident.RedisName{}
	switch {
	case refuses == "" && two:
		lines.For, lines.Careful = texts.Of("sites_redis.for_laravel_cache"), texts.Of("sites_redis.careful_cache_alike", "name", alike)
	case refuses == "":
		lines.For, lines.Careful = texts.Of("sites_redis.for_laravel_cache"), texts.Of("sites_redis.careful_cache")
	case removes == "" && two:
		lines.For, lines.Careful = texts.Of("sites_redis.for_laravel_queue"), texts.Of("sites_redis.careful_queue_alike", "name", alike)
	case removes == "":
		lines.For, lines.Careful = texts.Of("sites_redis.for_laravel_queue"), texts.Of("sites_redis.careful_queue")
	}
	if two {
		lines.Notes = append(lines.Notes, texts.Of("sites_redis.note_alike", "name", alike))
	}
	if removes != "" && refuses != "" {
		lines.Notes = append(lines.Notes, texts.Of("sites_redis.note_url"))
	} else {
		lines.Notes = append(lines.Notes, texts.Of("sites_redis.note_url_cache"))
	}
	if refuses != "" {
		lines.Notes = append(lines.Notes, texts.Of("sites_redis.note_log_in"))
	}
	lines.Notes = append(lines.Notes, texts.Of("sites_redis.note_config_cache"))
	return lines
}

// wordPressLines knows that WordPress uses Redis only as a cache.
func wordPressLines(removes, refuses string) readyLines {
	lines := readyLines{ID: "for-wordpress", For: texts.Of("sites_redis.for_wordpress"), Notes: []texts.Text{texts.Of("sites_redis.note_plugin")}}
	socket := removes
	if removes == "" {
		socket, lines.For, lines.Careful = refuses, texts.Of("sites_redis.for_wordpress_change"), texts.Of("sites_redis.note_wordpress_cache")
	}
	lines.Lines = []readyLine{{ID: "lines-wordpress", Where: texts.Of("sites_redis.where_wordpress"), File: "wp-config.php",
		Text: "define('WP_REDIS_SCHEME', 'unix');\ndefine('WP_REDIS_PATH', '" + socket + "');"}}
	return lines
}

// redisTab is the data of the Redis tab.
type redisTab struct {
	Instances []redisRow
	Unlisted  []redisRow // that the server has and the list has not
	Version   string     // see redisVersion

	Add       *redisForm // for a new one, nil if there can be none now
	Second    bool       // that would be the second one
	Unfolded  bool       // somebody has sent the form for a new one, which comes back
	WordPress bool       // the site is one, which needs no second one
	Fresh     bool       // the server has no Redis yet, so the first one installs it

	Ready []readyLines

	Bars     []bar      // about instances that the site cannot use
	Unknown  texts.Text // why nothing is known about the instances
	Locked   texts.Text // why the forms cannot be used, unless Waits says it
	Disabled bool       // they cannot be used
	Pending  *store.Job // that applies the list and has not ended
	Waits    texts.Text // what is said about that
	Failed   *store.Job // the one that applied it last, if it did not succeed
	Reapply  bool       // applying the list again would help
	HasAll   bool       // or it only finishes what was cut off, because the server has all of it
	Wait     string     // to poll while Pending
	Starts   string     // to poll until no instance starts any more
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

// redisVersion tells what a page has shown from what is there when its form arrives: the list of the panel, and the settings
// that the server has. Somebody can have put another Redis there past the panel.
func redisVersion(list store.RedisList, state api.RedisStatus, silent error) string {
	settings := make([]api.RedisInstance, 0, len(state.Instances))
	for _, one := range state.Instances {
		settings = append(settings, one.RedisInstance)
	}
	data, err := json.Marshal(settings)
	if silent != nil || err != nil {
		return fmt.Sprint(list.Version())
	}
	return fmt.Sprintf("%d-%x", list.Version(), sha256.Sum256(data))
}

// sameRedis compares two of them. If the server did not answer one time, only the list of the panel counts: the forms can be
// used then as well, and the agent looks at each request itself.
func sameRedis(shown, now string) bool {
	list, server, _ := strings.Cut(shown, "-")
	listNow, serverNow, _ := strings.Cut(now, "-")
	return list == listNow && (server == "" || serverNow == "" || server == serverNow)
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
func (s *server) renderRedis(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.RedisList, notice texts.Text, typed *redisForm) error {
	tab := newRedisTab(list)
	tab.Locked = s.listLock(r, site)
	state, err := s.redisStatusOf(r.Context(), site.Spec.Domain)
	tab.Version = redisVersion(list, state, err)
	leaving, there, taken := tab.learn(site, list, state, err)
	if tab.Pending != nil && r.Method == http.MethodGet {
		tab.Wait = fmt.Sprintf("/sites/%d/redis/wait?job=%d", site.ID, tab.Pending.ID)
	}
	tab.Disabled = tab.Locked != nil
	if reason := redisLock(list, err == nil); reason != nil && !tab.Disabled {
		tab.Disabled = true
		if tab.Pending != nil {
			tab.Waits = reason
		} else {
			tab.Locked = reason
		}
	}
	tab.Fresh = err == nil && state.Version == "" && !state.Unclear
	if tab.Pending == nil && r.Method == http.MethodGet && slices.ContainsFunc(state.Instances, redisStarts) {
		tab.Starts = fmt.Sprintf("/sites/%d/redis/wait", site.ID)
	}
	most := s.mostRedis(r.Context())
	tab.propose(taken, most)
	tab.Instances = append(tab.Instances, leaving...)
	if tab.keep(typed) && notice == redisChanged {
		notice = texts.Of("sites_redis.changed_typed")
	}
	tab.hint(most)
	tab.Ready = readyLinesOf(site, there)
	tab.WordPress = site.Spec.PHP.Preset == api.PresetWordPress
	return s.renderSite(w, r, status, "sites_redis", site, notice, tab)
}

// newRedisTab is what the tab and the overview have without the agent.
func newRedisTab(list store.RedisList) redisTab {
	tab := redisTab{}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	tab.Reapply = tab.Failed != nil
	if tab.Pending != nil {
		tab.Waits = texts.Of("sites_redis.waits")
	}
	return tab
}

// learn takes in what the agent says about the instances, or why it does not. It returns those that the job that waits
// removes, the settings of those of the list that the server has, and the names that are not free.
func (t *redisTab) learn(site store.Site, list store.RedisList, state api.RedisStatus, err error) (leaving []redisRow, there []api.RedisInstance, taken []ident.RedisName) {
	view := redisView{silent: err != nil, settled: siteAtRest(site), pending: t.Pending}
	switch {
	case err != nil && len(list.Instances) > 0:
		t.Unknown = texts.Of("sites_redis.unknown_lines", "reason", aboutAgent(err))
	case err != nil:
		t.Unknown = texts.Of("sites_redis.unknown", "reason", aboutAgent(err))
	}
	taken = slices.Clone(list.Going)
	// As the server has them, and only that: whoever follows the lines puts jobs and sessions into one of
	// them. The panel cannot tell by its jobs, because the last one can have been about another instance.
	for _, instance := range list.Instances {
		row := redisRowOf(instance)
		taken = append(taken, instance.Name)
		found := findRedis(state.Instances, instance.Name)
		t.Reapply = t.Reapply || redisSettled(site, list) && !view.silent && (found == nil || found.RedisInstance != instance)
		if found != nil {
			there = append(there, found.RedisInstance)
		}
		t.tell(&row, found, view)
		t.Instances = append(t.Instances, row)
	}
	for i, one := range state.Instances {
		if slices.ContainsFunc(list.Instances, func(instance api.RedisInstance) bool { return instance.Name == one.Name }) {
			continue
		}
		taken = append(taken, one.Name)
		row := redisRowOf(one.RedisInstance)
		row.Going = slices.Contains(list.Going, one.Name)
		if row.Leaving = row.Going && view.changes(one.Name); !row.Leaving && !view.settled {
			continue
		}
		if t.tell(&row, &state.Instances[i], view); row.Leaving {
			leaving = append(leaving, row)
			continue
		}
		row.Socket = api.RedisSocket(site.Spec.User, one.Name)
		t.Unlisted = append(t.Unlisted, row)
	}
	t.HasAll = !view.silent && len(redisChanges(site, list, state)) == 0
	return leaving, there, taken
}

// tell describes an instance in its row, and on top of the page if the site cannot use it.
func (t *redisTab) tell(row *redisRow, found *api.RedisInstanceStatus, view redisView) {
	row.tell(found, view)
	if found == nil {
		return
	}
	if one := row.bar(*found); one != nil {
		t.Bars = append(t.Bars, *one)
	}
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
				rows[i].Form, rows[i].Unfolded = *typed, true
				return true
			}
		}
	}
	if t.Add != nil {
		typed.Name = t.Add.Name
		t.Add, t.Unfolded = typed, true
	}
	return t.Add != nil
}

// hint says at each field how much memory is possible.
func (t *redisTab) hint(most int) {
	text := texts.Of("sites_redis.memory_from", "least", api.MinRedisMemory)
	if most > 0 {
		text = texts.Of("sites_redis.memory_from_to", "least", api.MinRedisMemory, "most", most)
	}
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
	return s.renderRedis(w, r, http.StatusOK, site, list, nil, nil)
}

// refuseRedisForm answers a form that cannot be used now. It returns false if it can.
func (s *server) refuseRedisForm(w http.ResponseWriter, r *http.Request, site store.Site, list store.RedisList, typed *redisForm) (refused bool, err error) {
	state, silent := s.redisStatusOf(r.Context(), site.Spec.Domain)
	switch {
	case !sameRedis(r.PostForm.Get(redisVersionField), redisVersion(list, state, silent)):
		return true, s.renderRedis(w, r, http.StatusConflict, site, list, redisChanged, typed)
	case s.listLock(r, site) == nil && redisLock(list, silent == nil) == nil:
		return false, nil
	}
	return true, s.renderRedis(w, r, http.StatusConflict, site, list, nil, typed)
}

// redisLock says why the list cannot be changed because of an instance that is to be added, or returns nil.
// The server may have one with this name that nobody has seen. Only the request that adds it refuses that,
// so a change, the removal or an application of all has to wait until the page can show it. The panel knows
// only of its last job that it adds one, so all others wait as well. known says that the agent has answered.
func redisLock(list store.RedisList, known bool) texts.Text {
	if len(list.Adding) == 0 {
		return nil
	}
	if pending, _ := splitApply(list.Applied); pending != nil {
		return texts.Of("sites_redis.being_added", "name", list.Adding[0])
	}
	if !known {
		return texts.Of("sites_redis.not_added", "name", list.Adding[0])
	}
	return nil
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
	return s.setRedis(w, r, redisSetting{title: "Add Redis to ", did: " added: ",
		store: func(ctx context.Context, siteID, version int64, instance api.RedisInstance, title string, actorID int64, now time.Time) (int64, error) {
			return s.Store.AddRedis(ctx, siteID, version, instance, takeOver, title, actorID, now)
		}})
}

// changeRedis needs no code: nothing that must stay is lost without a question, and the site can do the same by itself.
func (s *server) changeRedis(w http.ResponseWriter, r *http.Request) error {
	return s.setRedis(w, r, redisSetting{title: "Change the Redis of ", did: " changed: ", store: s.Store.ChangeRedis})
}

// redisSetting is what the two forms with settings do differently.
type redisSetting struct {
	title, did string // for the job, before the site, and for the audit log
	store      func(ctx context.Context, siteID, version int64, instance api.RedisInstance, title string, actorID int64, now time.Time) (int64, error)
}

// redisChange is what one of these forms asks for.
type redisChange struct {
	site   store.Site
	list   store.RedisList
	form   redisForm
	wanted api.RedisInstance
	asks   string // what redisLoses says, or ""
}

// wantedRedis reads a form with settings, which is for a new instance unless the path names one or somebody takes one
// over. ok is false if it has answered.
func (s *server) wantedRedis(w http.ResponseWriter, r *http.Request) (change redisChange, ok bool, err error) {
	if change.site, change.list, err = s.redisSiteOf(r); err != nil {
		return change, false, err
	}
	name, listed := r.PathValue("name"), true
	if name == "" {
		name, listed = r.PostForm.Get("name"), r.PostForm.Has(takeOverField)
	}
	parsed, err := redisNameOf(name)
	if err != nil {
		return change, false, err
	}
	change.form = readRedisForm(parsed, r.PostForm)
	if refused, err := s.refuseRedisForm(w, r, change.site, change.list, &change.form); refused || err != nil {
		return change, false, err
	}
	var present *api.RedisInstanceStatus
	state, silent := s.redisStatusOf(r.Context(), change.site.Spec.Domain)
	if silent == nil { // otherwise only the agent can tell
		present = findRedis(state.Instances, parsed)
	}
	if !listed && present != nil {
		// Without what was typed: the form that the page has now is about the one that is there.
		return change, false, s.renderRedis(w, r, http.StatusConflict, change.site, change.list, texts.Of("sites_redis.there_already", "name", parsed), nil)
	}
	if !change.form.fill(&change.wanted, present, s.mostRedis(r.Context())) {
		return change, false, s.renderRedis(w, r, http.StatusUnprocessableEntity, change.site, change.list, nil, &change.form)
	}
	// A new one is refused by the agent if there is one that nobody has seen.
	if loses := redisLoses(change.site, change.wanted, present, listed && silent != nil); loses != nil {
		change.asks = inQuestion(loses)
	}
	return change, true, nil
}

// prepareRedisChange asks before a queue becomes a cache, and otherwise nothing.
func (s *server) prepareRedisChange(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	change, ok, err := s.wantedRedis(w, r)
	return change.asks, ok, err
}

// setRedis runs after prepareRedisChange.
func (s *server) setRedis(w http.ResponseWriter, r *http.Request, what redisSetting) error {
	change, ok, err := s.wantedRedis(w, r)
	if !ok {
		return err
	}
	if !visitOf(r).confirms(change.asks) { // since a moment ago
		return s.renderRedis(w, r, http.StatusConflict, change.site, change.list, redisChanged, &change.form)
	}
	site, instance := change.site, change.wanted
	id, err := what.store(r.Context(), site.ID, change.list.Version(), instance, what.title+site.Spec.Domain.String(), visitOf(r).session.UserID, time.Now())
	if errors.Is(err, store.ErrNeedsPHP) { // since a moment ago
		return noPHP()
	}
	return s.redisQueued(w, r, fmt.Sprintf("%s Redis %s%s%s", site.Spec.Domain, instance.Name, what.did, redisWords(instance)), id, err, &change.form)
}

// redisToApply reads what is to be applied again, and the question about what that changes, or "" if the server has all and only
// what was cut off has to be finished. ok is false if it has answered. It is about all instances, so nobody has chosen what
// becomes of each of them.
func (s *server) redisToApply(w http.ResponseWriter, r *http.Request) (site store.Site, list store.RedisList, asks string, ok bool, err error) {
	if site, list, err = s.redisSiteOf(r); err != nil {
		return
	}
	if refused, err := s.refuseRedisForm(w, r, site, list, nil); refused || err != nil {
		return site, list, "", false, err
	}
	state, silent := s.redisStatusOf(r.Context(), site.Spec.Domain)
	if silent != nil {
		return site, list, "", false, s.renderRedis(w, r, http.StatusConflict, site, list, texts.Of("sites_redis.no_answer"), nil)
	}
	if changes := redisChanges(site, list, state); len(changes) > 0 {
		asks = inQuestion(texts.Of("sites_redis.asks_apply", "site", site.Spec.Domain)) + "\n" + strings.Join(changes, "\n")
	}
	return site, list, asks, true, nil
}

// prepareRedisApplication returns the question of redisToApply.
func (s *server) prepareRedisApplication(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	_, _, description, ok, err = s.redisToApply(w, r)
	return description, ok, err
}

// applyRedis runs after prepareRedisApplication.
func (s *server) applyRedis(w http.ResponseWriter, r *http.Request) error {
	site, list, asks, ok, err := s.redisToApply(w, r)
	if !ok {
		return err
	}
	if !visitOf(r).confirms(asks) { // since a moment ago
		return s.renderRedis(w, r, http.StatusConflict, site, list, redisChanged, nil)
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

// redisRemoval is the question about a removal.
func redisRemoval(site store.Site, instance api.RedisInstance, unknown bool) string {
	means := texts.Of("sites_redis.asks_remove_cache")
	switch {
	case instance.Refuse:
		means = texts.Of("sites_redis.asks_remove_jobs")
	case unknown:
		means = texts.Of("sites_redis.asks_remove_unknown")
	}
	return inQuestion(texts.Of("sites_redis.asks_remove", "name", instance.Name, "site", site.Spec.Domain), means) + "\n" + inQuestion(texts.Of("sites_redis.asks_remove_lines"))
}

// prepareRedisRemoval checks everything about a removal except the code.
func (s *server) prepareRedisRemoval(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, instance, unknown, ok, err := s.redisToRemove(w, r)
	if !ok {
		return "", false, err
	}
	return redisRemoval(site, instance, unknown), true, nil
}

// removeRedis runs after prepareRedisRemoval and with a valid code.
func (s *server) removeRedis(w http.ResponseWriter, r *http.Request) error {
	site, list, instance, unknown, ok, err := s.redisToRemove(w, r)
	if !ok {
		return err
	}
	if !visitOf(r).confirms(redisRemoval(site, instance, unknown)) { // since a moment ago
		return s.renderRedis(w, r, http.StatusConflict, site, list, redisChanged, nil)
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
