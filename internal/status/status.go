// Package status is what "simple-panel status" tells, as JSON for programs and as text for people. Package web
// fills it in, from the same warnings that the panel shows, so the command and the panel never say different things.
//
// Whoever reads the JSON relies on its names and on the keys of the problems. So nothing here is renamed or gets
// another meaning without another Version. Something new can be added at any time.
package status

import (
	"cmp"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Version is that of the JSON.
const Version = 1

// Values of Report.Status, and the exit codes that belong to them.
const (
	OK        = "ok"        // 0: all is well
	Attention = "attention" // 1: there is a problem, whether all could be looked at or not
	Unknown   = "unknown"   // 2: no problem is known, but something could not be found out
)

// Values of Problem.Level, as the panel shows it: red or yellow.
const (
	Danger  = "danger"
	Warning = "warning"
)

// Report is the whole answer. A pointer that is nil is something that is not known, or that there is not; then the
// field is null and not missing. If it is not known, Unknown says why.
type Report struct {
	Version  int       `json:"version"`
	About    string    `json:"about"` // "server", or the domain of a site
	Time     time.Time `json:"time"`  // when it was looked at
	Status   string    `json:"status"`
	Problems []Problem `json:"problems"`
	Unknown  []Missing `json:"unknown"`
	// Skipped is what was not looked at because the answer would say nothing right now, such as whether a program runs
	// while its site is being changed. It is no trouble, so it does not count for Status. But its keys are as those of
	// Unknown: what is not in Problems because of it is not gone.
	Skipped []Missing `json:"skipped"`
	Server  *Server   `json:"server"` // nil if it is about a site
	Sites   []Site    `json:"sites"`  // all, or the one that it is about
	// FirstNames has those of the sites that got another name, by what they are called. Everything else says what a site is called.
	FirstNames FirstNames `json:"first_names,omitempty"`
}

// FirstNames are the names with which sites were created, by the present ones. Another site can have such a name by now, so whoever
// remembers a problem does that with First, which stays the same for a site, and shows it with Called. Both look at whatever is like a
// domain, also within a path, which goes by the first name: so they are not for a text with one.
type FirstNames map[string]string

var siteNames = regexp.MustCompile(`[a-z0-9-]+(?:\.[a-z0-9-]+)+`)

// First puts the first name of a site in the place of the present one, wherever a text has it.
func (f FirstNames) First(text string) string {
	if len(f) == 0 {
		return text
	}
	return siteNames.ReplaceAllStringFunc(text, func(name string) string { return cmp.Or(f[name], name) })
}

// Called is the opposite.
func (f FirstNames) Called(text string) string {
	if len(f) == 0 {
		return text
	}
	called := make(map[string]string, len(f))
	for name, first := range f {
		called[first] = name
	}
	return siteNames.ReplaceAllStringFunc(text, func(name string) string { return cmp.Or(called[name], name) })
}

// Problem is something that needs somebody.
type Problem struct {
	Key     string   `json:"key"` // one of Keys
	Level   string   `json:"level"`
	Site    string   `json:"site"`  // its domain, or "" if it is about the server
	Names   []string `json:"names"` // what it is about, such as a program, a disk or a service
	Title   string   `json:"title"`
	Text    string   `json:"text"`
	Command string   `json:"command"` // of root that helps, or ""
	Hidden  bool     `json:"hidden"`  // on the dashboard, by somebody. It does not count for Status, and no mail is about it
}

// Missing is what could not be found out, or was not looked at.
type Missing struct {
	Site   string `json:"site"` // or "" if it is about the server
	What   string `json:"what"`
	Reason string `json:"reason"`
	// Keys are the problems that there could be without anybody knowing. If one of them was there before, that it is
	// not in Problems does not mean that it is gone.
	Keys []string `json:"keys"`
}

// Server is how the server is.
type Server struct {
	Panel           string            `json:"panel"`   // the version of the panel
	Address         string            `json:"address"` // of the panel, or "" if it has no domain or that is not known
	Web             string            `json:"web"`     // whether the web interface runs: "running", "stopped" or "unknown"
	Agent           string            `json:"agent"`   // the same for the agent, which manages the server
	Started         *time.Time        `json:"started"`
	CPUs            *int              `json:"cpus"`
	Load            []float64         `json:"load"` // within the last 1, 5 and 15 minutes
	MemoryBytes     *int64            `json:"memory_bytes"`
	MemoryFree      *int64            `json:"memory_free_bytes"` // what programs can still have
	Disks           []Disk            `json:"disks"`
	Services        []Service         `json:"services"`
	Updates         *Updates          `json:"updates"`
	RebootNeeded    *bool             `json:"reboot_needed"`
	Backups         *Backups          `json:"backups"`
	Versions        map[string]string `json:"versions"` // of Debian, the kernel and what the sites run on
	Recommendations []Problem         `json:"recommendations"`
}

// Values of Server.Web and Server.Agent.
const (
	Running = "running"
	Stopped = "stopped"
	NotSure = "unknown"
)

type Disk struct {
	Path       string `json:"path"`
	UsedBytes  uint64 `json:"used_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
	Percent    int    `json:"percent"` // of space or of files, whichever is more
	// Files are those that there are, with the directories, and TotalFiles how many there can be. Both are nil if the
	// disk has no fixed number.
	Files      *uint64 `json:"files"`
	TotalFiles *uint64 `json:"total_files"`
}

// Service is one of those that all sites need. The PHP of a site is in Site.PHP.
type Service struct {
	Name  string `json:"name"`
	State string `json:"state"` // see api.ServiceState
}

type Updates struct {
	Pending  *int       `json:"pending"`
	Security *int       `json:"security"` // those of them that are security updates of Debian
	Looked   *time.Time `json:"looked"`   // when the server last looked for some
}

type Backups struct {
	Next   *time.Time `json:"next"`
	Places []Place    `json:"places"`
}

// Place is where backups go.
type Place struct {
	Name        string     `json:"name"` // "local" or "remote"
	LastSuccess *time.Time `json:"last_success"`
	Failed      bool       `json:"failed"` // the last attempt
}

// Site is how a site is.
type Site struct {
	Domain           string       `json:"domain"`
	Kind             string       `json:"kind"`  // "php", "static" or "proxy"
	State            string       `json:"state"` // "active", "disabled", "working", "attention", one of those below, or NotSure
	PHP              *PHP         `json:"php"`   // nil without PHP
	MemoryBytes      *int64       `json:"memory_bytes"`
	MemoryLimitBytes *int64       `json:"memory_limit_bytes"`
	Tasks            *int64       `json:"tasks"` // processes and their threads
	TasksLimit       *int64       `json:"tasks_limit"`
	Programs         []Program    `json:"programs"` // nil if not known, as the lists below
	Redis            []Redis      `json:"redis"`
	CronJobs         []CronJob    `json:"cron_jobs"`
	Network          *Network     `json:"network"`
	Certificate      *Certificate `json:"certificate"`
	Backups          []Place      `json:"backups"`
	Disk             *SiteDisk    `json:"disk"` // nil if it was not counted yet, or not known
	// BackupBytes is how large the site is in its last backup, with its databases.
	BackupBytes *int64 `json:"backup_bytes"`
	// Differences are how the server is not as the panel has left it. They are only looked at for one site.
	Differences []string `json:"differences"`
}

// SiteDisk is what a site takes of the disk. The server measures that every night, and whenever somebody looks at it in
// the panel.
type SiteDisk struct {
	Counted time.Time `json:"counted"`
	Bytes   int64     `json:"bytes"` // the sum of those below
	// AtLeast: not everything could be measured, or the last attempt has failed.
	AtLeast       bool  `json:"at_least"`
	FileBytes     int64 `json:"file_bytes"` // in the directory of the site
	DatabaseBytes int64 `json:"database_bytes"`
	LogBytes      int64 `json:"log_bytes"`
	RedisBytes    int64 `json:"redis_bytes"`
}

// Values of Site.State for what the panel lists, and what is not on the server as it should be. Of a site that is
// missing, only what the panel has and its backups are known. The rest is nil, because there is nothing.
const (
	SiteMissing = "missing"
	SiteDamaged = "damaged" // its files or its system user are gone
)

type PHP struct {
	Version      string  `json:"version"`
	State        *string `json:"state"` // see api.ServiceState; nil also if the site is disabled
	MemoryMB     int     `json:"memory_mb"`
	UploadMB     int     `json:"upload_mb"`
	MaxSeconds   int     `json:"max_seconds"`
	MaxInputVars int     `json:"max_input_vars"`
	MaxRequests  int     `json:"max_requests"` // at the same time
}

// Network is what a site may reach besides what every site does.
type Network struct {
	Exceptions []string `json:"exceptions"` // "port 25 of this server", "10.0.0.5 port 5432"
	// Certain: the rules that keep the site from the rest are in place. If it is false, they are not, or that is not known. For the user of the site it is always false, because he does not learn how the server is.
	Certain bool `json:"certain"`
}

// Program runs all the time. Its command is not here: it can have a password in it, and this goes to other programs.
type Program struct {
	Name        string     `json:"name"`
	State       string     `json:"state"` // see api.ProgramStatus, or "unknown"
	Since       *time.Time `json:"since"`
	MemoryBytes *int64     `json:"memory_bytes"`
	Crashes     int        `json:"crashes"`
}

type Redis struct {
	Name       string `json:"name"`
	State      string `json:"state"` // see api.ServiceState
	UsedBytes  *int64 `json:"used_bytes"`
	LimitBytes *int64 `json:"limit_bytes"`
	Refusing   bool   `json:"refusing"` // it takes no new data right now
}

// CronJob has no command, as Program.
type CronJob struct {
	ID       int64      `json:"id"`
	Schedule string     `json:"schedule"`
	Enabled  bool       `json:"enabled"`
	Result   string     `json:"result"` // one of those below
	Started  *time.Time `json:"started"`
	Ended    *time.Time `json:"ended"`
	ExitCode *int       `json:"exit_code"`
	Next     *time.Time `json:"next"`
	Certain  bool       `json:"certain"` // it has missed no start since then, as far as the records say
}

// Values of CronJob.Result.
const (
	CronNever     = "never"
	CronRunning   = "running"
	CronSucceeded = "succeeded"
	CronFailed    = "failed"
	CronNoResult  = "no result" // it was cut off, a later one could not be run, or the site has deleted what it had written
)

type Certificate struct {
	Ends    *time.Time `json:"ends"`
	Trusted bool       `json:"trusted"` // not signed by the server itself, and for the domain of the site
}

// Finish fills in Status, and puts every text on one line without anything that a terminal would act on. A site has
// chosen parts of some, and could otherwise write lines that look like those of the report. Whoever prints or sends a
// report calls it first.
func (r *Report) Finish() {
	r.Version = Version
	r.Problems, r.Unknown, r.Skipped, r.Sites = append([]Problem{}, r.Problems...), append([]Missing{}, r.Unknown...), append([]Missing{}, r.Skipped...), append([]Site{}, r.Sites...)
	for i, site := range r.Sites {
		if site.Network != nil {
			network := *site.Network
			network.Exceptions = append([]string{}, network.Exceptions...)
			r.Sites[i].Network = &network
		}
	}
	if r.Server != nil {
		r.Server.Recommendations = append([]Problem{}, r.Server.Recommendations...)
	}
	for _, missing := range [][]Missing{r.Unknown, r.Skipped} {
		for i := range missing {
			missing[i].Keys = append([]string{}, missing[i].Keys...)
		}
	}
	for _, problems := range [][]Problem{r.Problems, r.recommendations()} {
		for i := range problems {
			problems[i].Names = append([]string{}, problems[i].Names...)
		}
	}
	eachText(reflect.ValueOf(r).Elem(), Line)
	switch {
	case slices.ContainsFunc(r.Problems, func(p Problem) bool { return !p.Hidden }):
		r.Status = Attention
	case len(r.Unknown) > 0, r.Server == nil && len(r.Sites) == 0:
		r.Status = Unknown
	default:
		r.Status = OK
	}
}

func (r *Report) recommendations() []Problem {
	if r.Server == nil {
		return nil
	}
	return r.Server.Recommendations
}

// eachText changes every string in a value, however deep it is, so that no field can be forgotten.
func eachText(v reflect.Value, change func(string) string) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(change(v.String()))
	case reflect.Pointer:
		if !v.IsNil() {
			eachText(v.Elem(), change)
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			return
		}
		for i := range v.NumField() {
			eachText(v.Field(i), change)
		}
	case reflect.Slice:
		for i := range v.Len() {
			eachText(v.Index(i), change)
		}
	case reflect.Map:
		changed := map[string]string{}
		for key, value := range v.Seq2() {
			changed[change(key.String())] = change(value.String())
		}
		if !v.IsNil() {
			v.Set(reflect.ValueOf(changed))
		}
	}
}

// CanHave reports whether there can be a problem with this key about a site, or about the server if site is "", although
// it is not among the problems.
func (r Report) CanHave(key, site string) bool {
	covers := func(m Missing) bool { return (m.Site == "" || m.Site == site) && slices.Contains(m.Keys, key) }
	return slices.ContainsFunc(r.Unknown, covers) || slices.ContainsFunc(r.Skipped, covers)
}

// ExitCode is what the command ends with.
func (r Report) ExitCode() int {
	switch r.Status {
	case OK:
		return 0
	case Attention:
		return 1
	}
	return 2
}

// Nothing is the report if nothing could be found out.
func Nothing(about, reason string, now time.Time) Report {
	r := Report{About: about, Time: now.UTC().Truncate(time.Second), Unknown: []Missing{{What: Everything, Reason: reason, Keys: slices.Sorted(maps.Keys(Keys))}}}
	if about != AboutServer {
		r.Unknown[0].Site = about
	}
	r.Finish()
	return r
}

// Everything is Missing.What if there is no report at all.
const Everything = "everything"

// AboutServer is Report.About if it is about the whole server.
const AboutServer = "server"

// Line is Plain on one line.
func Line(text string) string { return strings.Join(strings.Fields(Plain(text)), " ") }

// Plain takes out what could change how a terminal shows a text, or its order.
func Plain(text string) string {
	return strings.ToValidUTF8(strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			return -1
		}
		return r
	}, text), "?")
}
