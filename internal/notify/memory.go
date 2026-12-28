package notify

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
)

// formatVersion is that of the memory. Something new gets a field of its own, which an earlier version ignores.
const formatVersion = 1

// Memory is what the sender has to know at its next look. Durations are by the clock since the start of the system,
// because the other one can be set at any time. What happened between two starts of the system counts for nothing.
type Memory struct {
	Version int
	Seq     int // counts how often this was written
	Moment

	SettingsID string
	To         string

	Things []thing
	Sent   []Sent        // the mails of the last day
	Idle   time.Duration // since the mail server has taken a mail or a login

	LastMail time.Time // only shown
	Failing  *Failing
	Sending  *sending
	Trying   bool // an attempt has begun, and nobody has noted how it ended
}

// Sent is a mail that went out so long ago.
type Sent struct {
	Ago   time.Duration
	For   []string `json:",omitempty"` // the sites that are a reason for it, by mark
	Sites bool     `json:",omitempty"` // there is no other reason

	// Free: it counts for no limit of all together, because it went out for a danger, or was the first one of the day
	// about a site. It would have gone out without all the rest.
	Free bool `json:",omitempty"`
}

// Moment is a time that no change of the clock reaches: the start of the system by its ID, and how long ago it was.
type Moment struct {
	Boot string
	At   time.Duration
}

// Since returns how long after another moment this one is, or false if the system has started in between.
func (m Moment) Since(other Moment) (time.Duration, bool) {
	if m.Boot == "" || m.Boot != other.Boot || m.At < other.At {
		return 0, false
	}
	return m.At - other.At, true
}

// Failing is there while nothing can be sent.
type Failing struct {
	Reason string
	Since  time.Time     // only shown
	For    time.Duration // the same for whoever decides something
	Wait   time.Duration // until the next attempt
	Last   time.Duration // the wait before that
}

// sending is a mail that is on its way. If nobody knows whether it has arrived, it goes out again with the same ID, and
// most mailboxes then show it once.
type sending struct{ ID, Content string }

// thing is a problem with one of its names, as far as the mails go. So a second program that breaks is news, although
// the panel has one warning for both.
type thing struct {
	Key, Site, Name string

	With  []string // all names in that warning when it was last there, this one included, by mark
	Title string   // what it was then
	Level string

	There  time.Duration // it was there at the end of each look that counts here, with breaks shorter than goneAfter
	Danger time.Duration // the same as a danger
	Calm   time.Duration // since it was last a danger
	Away   time.Duration // since it was last there
	Here   bool          // at the last look that could tell

	Told   string // the level that was told, or ""
	Open   bool   // somebody was told of it, and not yet that it is over. Told is "" then if it is there again and news once more
	Over   bool   // it was told as over, and is only kept for the next time
	Rounds int    // how often it was told as new, each time less than a day after it was gone
	Owed   bool   // it is a danger that waits for the next mail, and is told whether it is over by then or not

	// Also are other names of the same warning that somebody was told of, with the level: there was no room for things of
	// their own. This one is only over with them.
	Also map[string]string `json:",omitempty"`

	backupOf *bool // see isBackupOfSite, which is asked for very often
}

// flaps reports whether it was told that this comes and goes.
func (t *thing) flaps() bool { return t.Rounds >= mostRounds }

// missed reports whether it is a danger that somebody was to be told of, and that is not there right now.
func (t *thing) missed() bool { return t.Owed && !t.Here && t.Told == "" }

// isGone reports whether it has been away for long enough.
func (t *thing) isGone() bool {
	if t.flaps() {
		return t.Away >= restedAfter
	}
	return t.Away >= goneAfter
}

// ended reports whether nobody has to wait for it any more.
func (t *thing) ended() bool { return t.Over || !t.Here && t.isGone() }

// isOver reports whether it is to be told as over, as soon as nothing else is in the way.
func (t *thing) isOver() bool { return t.Open && t.ended() && !t.missed() }

// Warnings about backups are about places, or about sites by their names.
const aboutBackups = "backup-"

// site returns the site that can bring this about itself, or "".
func (t *thing) site() string {
	if t.isBackupOfSite() {
		return t.Name
	}
	return t.Site
}

// isBackupOfSite reports whether it is about the backups of a single site. Others of the same warning have nothing to do
// with it but that they are listed together.
func (t *thing) isBackupOfSite() bool {
	if t.backupOf == nil {
		t.backupOf = new(t.Site == "" && strings.HasPrefix(t.Key, aboutBackups) && !isPlace(t.Name) && isSite(t.Name))
	}
	return *t.backupOf
}

func (t *thing) isPlace() bool { return strings.HasPrefix(t.Key, aboutBackups) && isPlace(t.Name) }

// isPlace reports whether a name in a warning about backups is that of a whole place.
func isPlace(name string) bool {
	return name == "" || name == api.BackupLocal || name == api.BackupRemote
}

// keyUnknown is for what nobody could find out. It is not one of status.Keys.
const keyUnknown = "unknown"

// Nobody has as much trouble as this. The limits are for a panel that somebody has taken over: it makes the report.
const (
	mostNames    = 30   // of one problem that are told apart
	mostAlso     = 10   // of these that have no place of their own
	mostSites    = 1000 // of a problem that is about their backups: each of them counts for itself
	mostProblems = 1500
	mostName     = 255 // bytes of one that is kept as it is, which is each that a site or a file can have

	// What there is of the server and of the sites takes no room from each other. The last of it is only for dangers.
	mostOfServer = 300
	mostOfSites  = 1000
	forDangers   = 100

	// MostMemory is how many bytes the file of a memory has at most. With all the limits above it stays well below that.
	MostMemory = 8 << 20
)

// mark stands for a name where it is only compared, so that a long one takes no room there.
func mark(name string) string {
	sum := sha256.Sum256([]byte(name))
	return base64.RawURLEncoding.EncodeToString(sum[:9])
}

// within shortens a text to so many bytes.
func within(text string, most int) string {
	if len(text) <= most {
		return text
	}
	end := 0
	for i := range text {
		if i > most-len("…") {
			break
		}
		end = i
	}
	return text[:end] + "…"
}

// nameOf returns a name as it is kept, compared and told. That of a site stays whole, because only then it is known as
// one. A longer one is shortened, and has its mark so that it is not taken for another one that begins like it.
func nameOf(name string) string {
	if len(name) <= mostName {
		return name
	}
	tail := " (" + mark(name) + ")"
	return within(name, mostName-len(tail)) + tail
}

// namesOf returns the names of a problem that are told apart. If a place for backups is among them, it is about that
// alone: that a site could not be saved there says nothing about the site, and is no news about it. But as long as it is
// so, nobody knows whether its own backups are well again, see allIn.
func namesOf(p status.Problem) []string {
	if len(p.Names) == 0 {
		return []string{""}
	}
	most, names := mostNames, p.Names
	if strings.HasPrefix(p.Key, aboutBackups) {
		most = mostSites
		if places := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !isPlace(name) }); len(places) > 0 {
			names = places
		}
	}
	names = slices.Clone(names[:min(len(names), most)])
	for i := range names {
		names[i] = nameOf(names[i])
	}
	return names
}

// after is how long it has to be there until it is told, whatever its level.
func (t *thing) after() time.Duration {
	switch {
	case t.Key != keyUnknown:
		return warningAfter
	case t.Name == status.Everything:
		return nothingAfter
	}
	return unknownAfter
}

func (t *thing) due() bool {
	urgent := t.Level == status.Danger && t.Danger >= dangerAfter
	return t.Told == "" && (urgent || t.There >= t.after()) || t.Told == status.Warning && urgent
}

// along reports whether it goes along with something that is due.
func (t *thing) along() bool {
	return t.due() || t.Told == "" && t.There >= alongAfter && t.Key != keyUnknown
}

// turnsInto are problems that take the place of another one. That is news, but not that the first one is gone.
var turnsInto = map[string][]string{
	"backup-failed":        {"backup-old"},
	"backup-lacks":         {"backup-failed", "backup-old"},
	"certificate-ends":     {"certificate-missing", "certificate-expired", "certificate-not-real"},
	"certificate-expired":  {"certificate-missing", "certificate-not-real"},
	"certificate-missing":  {"certificate-expired", "certificate-not-real"},
	"certificate-not-real": {"certificate-missing", "certificate-expired"},
	"disk-growing":         {"disk-full"},
	"program-broken":       {"program-stopped", "program-paused"},
	"program-paused":       {"program-broken", "program-stopped"},
	"program-stopped":      {"program-broken", "program-paused"},
	"redis-almost":         {"redis-full", "redis-down"},
	"redis-full":           {"redis-down"},
	"service-down":         {"service-missing", "service-off", "service-replaced"},
	"service-missing":      {"service-down", "service-off", "service-replaced"},
	"service-off":          {"service-down", "service-missing", "service-replaced"},
	"service-replaced":     {"service-down", "service-missing", "service-off"},
	"site-damaged":         {"site-missing"},
	"site-failed":          {"site-missing", "site-damaged", "site-unfinished"},
	"site-unfinished":      {"site-missing", "site-damaged", "site-failed"},
	"updates-unknown":      {"updates-not-seen"},
}

// Becomes reports whether a problem with the key other can take the place of one with this key about the same, so that
// the first one is not solved although no report has it any more.
func Becomes(key, other string) bool { return slices.Contains(turnsInto[key], other) }

// problemsOf are the problems of a report that the mails are about, with what nobody could find out among them. If there
// are too many, those that count least are left out, see inTurn.
func problemsOf(r status.Report) []status.Problem {
	all := inTurn(allOf(r))
	all = all[:min(len(all), mostProblems)]
	for i := range all {
		all[i].Title = within(all[i].Title, mostTitle)
	}
	return all
}

// allOf leaves out what no report of the panel has: a key that there is not, and a site whose name is none.
func allOf(r status.Report) []status.Problem {
	var all []status.Problem
	silent := false // if the agent does not run, that is the reason for all that is not known
	for _, p := range r.Problems {
		if p.Key == KeyFailed || p.Key == KeyStopped || status.Keys[p.Key] == "" || !isSite(p.Site) {
			continue
		}
		silent = silent || p.Key == "agent-stopped"
		all = append(all, p)
	}
	if silent {
		return all
	}
	for _, m := range r.Unknown {
		if !isSite(m.Site) {
			continue
		}
		p := status.Problem{Key: keyUnknown, Level: status.Warning, Site: m.Site, Names: []string{m.What}, Title: "Not known: " + m.What, Text: m.Reason}
		if m.What == status.Everything {
			p.Title = "Nothing is known about the server"
		}
		all = append(all, p)
	}
	return all
}

// isSite reports whether a problem can be about this site, or about the server. Its name is in a mail as it is.
func isSite(name string) bool {
	domain, err := ident.ParseDomain(name)
	return name == "" || err == nil && domain.String() == name && len(name) <= api.MaxSiteDomain
}

// inTurn sorts problems so that no site is behind another one because that has more of them: first what is about the
// server, then the first one of each site, then the second ones, and so on, and of each what is urgent before the rest.
func inTurn(problems []status.Problem) []status.Problem {
	slices.SortStableFunc(problems, func(x, y status.Problem) int { return urgency(x) - urgency(y) })
	turn, order, count := make([]int, len(problems)), make([]int, len(problems)), map[string]int{}
	for i, p := range problems {
		if order[i] = i; p.Site != "" {
			count[p.Site]++
			turn[i] = count[p.Site]
		}
	}
	slices.SortStableFunc(order, func(x, y int) int { return turn[x] - turn[y] })
	sorted := make([]status.Problem, len(problems))
	for i, from := range order {
		sorted[i] = problems[from]
	}
	return sorted
}

func urgency(p status.Problem) int {
	if p.Level == status.Danger {
		return 0
	}
	return 1
}

// id tells a thing from all others.
func (t *thing) id() [3]string { return [3]string{t.Key, t.Site, mark(t.Name)} }

// allIn returns the ID of all that a report has, however much of it is taken in.
func allIn(r status.Report) map[[3]string]bool {
	all := map[[3]string]bool{}
	for _, p := range allOf(r) {
		if len(p.Names) == 0 {
			all[[3]string{p.Key, p.Site, mark("")}] = true
		}
		for _, name := range p.Names {
			all[[3]string{p.Key, p.Site, mark(nameOf(name))}] = true
		}
	}
	return all
}

// cannotTell reports whether a problem can be there although the report does not have it.
func cannotTell(r status.Report, t *thing) bool {
	if t.Key == keyUnknown {
		return slices.ContainsFunc(r.Problems, func(p status.Problem) bool { return p.Key == "agent-stopped" }) ||
			t.Name != status.Everything && slices.ContainsFunc(r.Unknown, func(m status.Missing) bool { return m.What == status.Everything }) ||
			t.Site != "" && r.CanHave("site-missing", t.Site) // nobody has asked about a site that is being changed
	}
	// Only a newer version knows the key, and the one from before is back.
	return r.CanHave(t.Key, t.site()) || status.Keys[t.Key] == ""
}

// passes lets the time go on to now and returns how much counts for what is there.
func (m *Memory) passes(now Moment) time.Duration {
	elapsed, _ := now.Since(m.Moment)
	m.Moment = now
	m.Idle += elapsed
	for i := range m.Sent {
		m.Sent[i].Ago += elapsed
	}
	m.Sent = slices.DeleteFunc(m.Sent, func(mail Sent) bool { return mail.Ago >= day })
	if f := m.Failing; f != nil {
		f.For += elapsed
		f.Wait -= elapsed
	}
	return min(elapsed, longestLook)
}

// uses adapts the memory to the settings. After a change, the sender tries at once, and another recipient knows nothing.
func (m *Memory) uses(s Settings) {
	if m.SettingsID != s.ID {
		m.SettingsID, m.Failing = s.ID, nil
	}
	if m.To != s.To.String() {
		m.To, m.Sending = s.To.String(), nil
		m.Things = slices.DeleteFunc(m.Things, func(t thing) bool { return !t.Here && !t.Owed })
		for i := range m.Things {
			m.Things[i].Told, m.Things[i].Open, m.Things[i].Rounds, m.Things[i].Also = "", false, 0, nil
		}
	}
}

// next takes in a report, and says whether a mail is to go out now, or only a login to see whether one could.
func (m *Memory) next(r status.Report, elapsed time.Duration) (n news, due, check bool) {
	m.looks(r, elapsed)
	if n, due = m.newsOf(r); m.waits() {
		return news{}, false, false
	}
	// After an error it goes on trying although nothing is due any more, or the panel would say for up to a day that no
	// mails go out. That the server lets it in does not show that it takes a mail: if not, the next one finds that out.
	return n, due, !due && (m.Idle >= checkAfter || m.Failing != nil)
}

// looks takes in what a report says. elapsed has passed since the one before.
func (m *Memory) looks(r status.Report, elapsed time.Duration) {
	seen, at, room := make([]bool, len(m.Things)), map[[3]string]int{}, newRoom(m.Things)
	for i := range m.Things {
		at[m.Things[i].id()] = i
	}
	all := allIn(r)
	for _, p := range problemsOf(r) {
		names := namesOf(p)
		var marks []string
		for _, name := range names {
			marks = append(marks, mark(name))
		}
		for _, name := range names {
			t := thing{Key: p.Key, Site: p.Site, Name: name}
			i, known := at[t.id()]
			if !known {
				told, among := "", -1
				if name, stands := room.stands[t.id()]; stands {
					among = at[(&thing{Key: p.Key, Site: p.Site, Name: name}).id()]
					told = m.Things[among].Also[t.Name]
				}
				free := room.isFree(t.site(), p.Level)
				if among >= 0 && !free && (told != status.Warning || p.Level != status.Danger) {
					continue // it goes on without one of its own
				}
				if free {
					i = len(m.Things)
					m.Things, seen = append(m.Things, thing{}), append(seen, false)
				} else if room.full[[2]string{t.site(), p.Level}] {
					continue
				} else if i = m.makesRoom(t.site(), p.Level, room); i >= 0 {
					delete(at, m.Things[i].id())
					m.forgets(i, room)
					clear(room.full)
				} else {
					room.full[[2]string{t.site(), p.Level}] = true // it would take long to find that out for each name
					continue
				}
				if among >= 0 {
					t.Told, t.Level, t.Open, t.Here, t.Calm, t.Rounds = told, told, true, true, goneAfter, 1 // it is no news
					m.isBack(&t, room)
				}
				m.Things[i], seen[i], at[t.id()] = t, false, i
				room.count(t, 1)
			}
			if seen[i] { // two warnings about the same, such as one for each half of it
				continue
			}
			room.count(m.Things[i], -1)
			m.Things[i].isThere(p.Level, elapsed)
			m.Things[i].Title, m.Things[i].With, seen[i] = p.Title, marks, true
			if m.Things[i].isPlace() || m.Things[i].isBackupOfSite() { // it can be well again while the others are not
				m.Things[i].With = []string{mark(name)}
			}
			room.count(m.Things[i], 1)
		}
	}
	for i := range m.Things {
		t := &m.Things[i]
		// As long as a place is too old, the sites that failed there are only among its names.
		withPlace := t.isBackupOfSite() && slices.ContainsFunc(turnsInto[t.Key], func(key string) bool { return all[[3]string{key, "", mark(t.Name)}] })
		switch {
		case seen[i]:
		case all[t.id()] || withPlace: // the report has it, although it was not taken in
			if !t.Over {
				t.Here, t.Away = true, 0
			}
		case !cannotTell(r, t):
			if !t.Here {
				t.Away += elapsed
			}
			t.Here = false
		}
	}
	m.Things = slices.DeleteFunc(m.Things, func(t thing) bool {
		return !t.Here && !t.Open && !t.Owed && (t.Over && t.Away >= forgetsAfter || !t.Over && t.Away >= goneAfter)
	})
}

// isThere notes that a report has it, with this level. A break that is short does not count, or something that is not
// there at every look would never be told.
func (t *thing) isThere(level string, elapsed time.Duration) {
	if t.Away >= forgetsAfter {
		t.Rounds = 0
	}
	switch {
	case t.Level == "" || t.Over || t.isOver(): // it is new, or here again, whether somebody was told that it was over or not
		t.Told = ""
		t.There, t.Danger, t.Calm, t.Over = 0, 0, goneAfter, false
	default:
		t.There += elapsed
	}
	switch {
	case level != status.Danger:
		if t.Calm += elapsed; t.Calm >= goneAfter {
			t.Danger = 0
		}
	case t.Calm >= goneAfter:
		t.Danger, t.Calm = 0, 0
	default:
		t.Danger, t.Calm = t.Danger+elapsed, 0
	}
	t.Here, t.Away, t.Level = true, 0, level
}

// room says what there is in the memory while a report is taken in.
type room struct {
	sites   map[string]int       // how many things of each site; "" is the server
	ofSites int                  // of all of them together
	open    map[[3]string]int    // by ID, how many of those that somebody was told of were in one warning with it, itself included
	also    map[[2]string]int    // by key and site, how many have no place of their own
	stands  map[[3]string]string // by the ID of those, the name of the one that stands for it
	full    map[[2]string]bool   // sites and levels for which this look has found no room since something gave way last
}

func newRoom(things []thing) *room {
	r := &room{sites: map[string]int{}, open: map[[3]string]int{}, also: map[[2]string]int{}, stands: map[[3]string]string{}, full: map[[2]string]bool{}}
	for _, t := range things {
		r.count(t, 1)
	}
	return r
}

// count adds a thing, or takes it out if n is -1.
func (r *room) count(t thing, n int) {
	if r.sites[t.site()] += n; t.site() != "" {
		r.ofSites += n
	}
	warning := [2]string{t.Key, t.Site}
	if t.Open {
		for _, name := range t.With {
			r.open[[3]string{t.Key, t.Site, name}] += n
		}
	}
	r.also[warning] += n * len(t.Also)
	for name := range t.Also {
		r.stands[[3]string{t.Key, t.Site, mark(name)}] = t.Name
	}
}

// isFree reports whether there is room for a new problem without forgetting anything.
func (r *room) isFree(site, level string) bool {
	n, most := r.ofSites, mostOfSites
	if site == "" {
		n, most = r.sites[""], mostOfServer
	}
	if level != status.Danger {
		most -= forDangers
	}
	return n < most
}

// What would be lost with a thing. keeps is never forgotten for anything: somebody waits for the end of it, or for the
// news. One of several names of a warning is different, because the others can stand for it.
const (
	isOld = iota
	wasShort
	hasOthers
	isWarning
	wasDanger
	isDanger
	keeps
)

func (r *room) worth(t *thing) int {
	news := t.Here && (t.Told == "" || t.Told == status.Warning && t.Level == status.Danger)
	switch {
	case t.Open && !news && !t.Owed && r.open[t.id()] > 1 && r.also[[2]string{t.Key, t.Site}] < mostAlso:
		return hasOthers
	case t.Owed && !t.Open && t.ended(): // nobody was told of it, and what is there now is more urgent
		return wasDanger
	case t.Open || t.Owed:
		return keeps
	case t.Over:
		return isOld
	case !t.Here:
		return wasShort
	case t.Level == status.Danger:
		return isDanger
	}
	return isWarning
}

// isBack takes a thing from the one that stands for it, because it gets a place of its own.
func (m *Memory) isBack(t *thing, r *room) {
	for i := range m.Things {
		if other := &m.Things[i]; other.Key == t.Key && other.Site == t.Site {
			if _, has := other.Also[t.Name]; has {
				r.count(*other, -1)
				delete(other.Also, t.Name)
				r.count(*other, 1)
			}
		}
	}
	delete(r.stands, t.id())
}

// makesRoom returns the thing that is forgotten for a new problem because there are too many, or -1 if the new one has to
// wait until something has ended. It is the least worth of the site that has the most, of those that have something to
// give. What is worth just as much only gives way if its site has more than that of the new one: two of them must not push
// each other out in turn, or neither would ever be there for long enough to be told.
func (m *Memory) makesRoom(site, level string, r *room) int {
	mine, best, least := r.worth(&thing{Level: level, Here: true}), -1, 0
	for i := range m.Things {
		t := &m.Things[i]
		other := t.site()
		if (other == "") != (site == "") {
			continue
		}
		worth := r.worth(t)
		if worth > mine || worth == mine && r.sites[other] <= r.sites[site]+1 {
			continue
		}
		if best >= 0 {
			before := m.Things[best].site()
			if n, most := r.sites[other], r.sites[before]; n < most || n == most && (other > before || other == before && worth > least) {
				continue
			}
		}
		best, least = i, worth
	}
	return best
}

// forgets makes room at a place. Whoever was told of it is told of the end with another name that was in one warning with
// it.
func (m *Memory) forgets(i int, r *room) {
	t := m.Things[i]
	r.count(t, -1)
	if !t.Open {
		return
	}
	other := &m.Things[slices.IndexFunc(m.Things, func(other thing) bool {
		return other.Open && other.Key == t.Key && other.Site == t.Site && other.Name != t.Name && slices.Contains(other.With, mark(t.Name))
	})]
	r.count(*other, -1)
	if other.Also == nil {
		other.Also = map[string]string{}
	}
	maps.Copy(other.Also, t.Also)
	other.Also[t.Name] = t.Told
	r.count(*other, 1)
}

// waitsForOthers reports whether something that is over is not told yet, because it was only a part of what is still there, or
// something else has taken its place. That is so whether somebody was told of the other one or not. all is what the
// report has: not all of it is among the things.
func (m *Memory) waitsForOthers(t *thing, all map[[3]string]bool) bool {
	is := func(name string) bool { return all[[3]string{t.Key, t.Site, name}] }
	became := func(name string) bool {
		return slices.ContainsFunc(turnsInto[t.Key], func(key string) bool { return all[[3]string{key, t.Site, name}] })
	}
	if slices.ContainsFunc(t.With, is) || became(mark(t.Name)) {
		return true
	}
	for name := range t.Also {
		if name := mark(name); is(name) || became(name) {
			return true
		}
	}
	return slices.ContainsFunc(m.Things, func(other thing) bool {
		if other.Site != t.Site || other.ended() {
			return false
		}
		return other.Key == t.Key && slices.Contains(t.With, mark(other.Name)) || other.Name == t.Name && Becomes(t.Key, other.Key)
	})
}

// goneNow returns what is told as gone. Those that were one warning wait for each other, and are told together with the
// title that had all of them.
func (m *Memory) goneNow(r status.Report) (all []item) {
	present := allIn(r)
	var gone []*thing
	for i := range m.Things {
		if t := &m.Things[i]; t.isOver() && !cannotTell(r, t) && !m.waitsForOthers(t, present) {
			gone = append(gone, t)
		}
	}
	slices.SortStableFunc(gone, func(x, y *thing) int { return len(y.With) - len(x.With) })
	said := map[[3]string]int{} // by the ID of a thing, the one of them that names it
	sites := map[string]*item{} // whose backups are well again, by key
	for _, t := range gone {
		if t.isBackupOfSite() { // its title can be about others that are not well again
			if sites[t.Key] == nil {
				sites[t.Key] = new(item)
			}
			sites[t.Key].things = append(sites[t.Key].things, t)
			continue
		}
		i, known := said[t.id()]
		if !known {
			i = len(all)
			for _, name := range append(slices.Clone(t.With), mark(t.Name)) {
				id := [3]string{t.Key, t.Site, name}
				if _, already := said[id]; !already {
					said[id] = i
				}
			}
			all = append(all, item{Entry: Entry{Site: t.Site, Title: t.Title, Now: true, OfSites: t.site() != ""}})
		}
		all[i].things = append(all[i].things, t)
	}
	for _, key := range slices.Sorted(maps.Keys(sites)) {
		one, what := sites[key], "did not succeed"
		if key == "backup-lacks" {
			what = "lacked a database"
		}
		one.Entry = Entry{Title: "The last backup of " + one.things[0].Name + " " + what, Now: true, OfSites: true}
		if n := len(one.things); n > 1 {
			one.Title = fmt.Sprintf("The last backups of %d sites %s", n, what)
		}
		all = append(all, *one)
	}
	return all
}

// Entry is something that a mail tells.
type Entry struct {
	Urgent      bool
	Site        string
	Title, Text string
	Command     string // one of commands, and not from the report
	HasCommand  bool   // the report has one, which the dashboard shows
	Often       bool   // it comes and goes
	Past        bool   // it is over again
	Now         bool   // it was due, and does not only go along
	OfSites     bool   // only sites can have brought it about, whatever Site says
	Names       string // what it is about, if the rest of the entry does not have all of that
}

// item is an entry with the things that it is about. Somebody was only told of them once a mail has it.
type item struct {
	Entry
	things []*thing
	past   bool // it says that they are over as well
	goes   bool // it is a reason for this mail
	more   int  // so many names of the problem are not in this mail, and nobody is told of them by it
}

// add adds an item to others, or to the one that says the same.
func add(all []item, one item) []item {
	if i := slices.IndexFunc(all, func(other item) bool { return other.Entry == one.Entry && other.past == one.past }); i >= 0 {
		all[i].things = append(all[i].things, one.things...)
		return all
	}
	return append(all, one)
}

// page returns as many items as a mail has, in the order of the mail, and the rest. What is a reason for the mail comes
// first, then what counts most. So each mail has less left, and nothing waits for ever.
func page(all []item) (now, rest []item) {
	first := func(x, y item) int {
		if x.goes != y.goes {
			return map[bool]int{true: -1, false: 1}[x.goes]
		}
		return x.order() - y.order()
	}
	slices.SortStableFunc(all, first)
	n, size := 0, 0
	for n < min(len(all), mostLines) {
		if size += all[n].size(); size > mostOfList {
			break
		}
		n++
	}
	if now, rest = all[:n], all[n:]; n == 0 && len(all) > 0 {
		part, left := all[0].split()
		if now, rest = []item{part}, slices.Clone(all[1:]); slices.ContainsFunc(left.things, (*thing).waits) {
			rest = append(rest, left)
		}
	}
	slices.SortStableFunc(now, func(x, y item) int { return x.order() - y.order() })
	return now, rest
}

// size is how many bytes an item takes in a mail at most, but for its text.
func (one *item) size() int {
	n := len(one.title()) + 100
	for _, t := range one.things {
		n += t.size()
	}
	return n
}

// size is the same for the names of a thing.
func (t *thing) size() (n int) {
	for _, name := range t.names() {
		n += len(harmless(name, 2*len(name))) + len(", ")
	}
	return n
}

// split divides an item that is too large for a mail: into what this mail has, with the number of the others, and what
// waits for the next one because no mail has named it. What was told before comes last, and is not repeated then.
func (one *item) split() (part, left item) {
	part, left = *one, *one
	n, size := 0, len(one.title())+100
	for ; n < len(one.things) && one.things[n].waits(); n++ {
		if size += one.things[n].size(); n > 0 && size > mostOfList {
			break
		}
	}
	part.things, left.things = one.things[:n:n], one.things[n:]
	part.more += len(left.things)
	return part, left
}

// waits reports whether somebody is still to be told of a thing that is in an item: that it is there, that it is urgent now,
// or that it is over.
func (t *thing) waits() bool {
	return t.Told == "" || t.Told == status.Warning && t.Level == status.Danger || t.ended()
}

// names returns the names of all things that somebody is told of with an item. A place for backups is in the title with
// other words.
func (one *item) names() (all []string) {
	for _, t := range one.things {
		all = append(all, t.names()...)
	}
	slices.Sort(all)
	return slices.DeleteFunc(slices.Compact(all), func(name string) bool { return name == "" })
}

// names returns the name of a thing and those that it stands for.
func (t *thing) names() (all []string) {
	if !t.isPlace() {
		all = append(all, t.Name)
	}
	return append(all, slices.Sorted(maps.Keys(t.Also))...)
}

// onlyInText are the warnings whose title does not say what they are about even if that is a single thing. The names of all
// others are in the title then, or are words of the panel that say nothing to anybody.
var onlyInText = []string{"files-changed", "ssh-exceptions"}

// namesAll has an entry list its names, unless it has them already: the title of a warning about several things often
// has only their number, and its text can be too long, or is not in the mail. Most that are only about one thing
// say so.
func (one *item) namesAll(text string) {
	names := one.names()
	if len(names) < 2 && !slices.ContainsFunc(one.things, func(t *thing) bool {
		return len(t.With) > 1 || t.isBackupOfSite() || slices.Contains(onlyInText, t.Key)
	}) {
		return
	}
	says := harmless(one.Title, mostTitle) + "\n" + harmless(text, mostText)
	if !slices.ContainsFunc(names, func(name string) bool { return !hasName(says, harmless(name, 2*len(name))) }) {
		return
	}
	one.Names = strings.Join(names, ", ")
	if one.more > 0 {
		one.Names += fmt.Sprintf(" and %d more", one.more)
	}
}

// hasName reports whether a text has a name, and not only a longer one that it is a part of.
func hasName(text, name string) bool {
	text, name = strings.ToLower(text), strings.ToLower(name)
	part := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_/", r) }
	for from := 0; ; {
		i := strings.Index(text[from:], name)
		if i < 0 {
			return false
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after := []rune(text[i+len(name):min(len(text), i+len(name)+2*utf8.UTFMax)] + "  ")
		if !part(before) && before != '.' && !part(after[0]) && (after[0] != '.' || !part(after[1])) {
			return true
		}
		from = i + len(name)
	}
}

func entriesOf(items []item) (all []Entry) {
	for _, one := range items {
		all = append(all, one.Entry)
	}
	return all
}

// order is where an entry comes in a mail: what is urgent first, then what is about the server, and what only goes along
// last: a list does not have all of them.
func (e Entry) order() (n int) {
	if !e.Urgent {
		n += 4
	}
	if e.OfSites {
		n += 2
	}
	if !e.Now {
		n++
	}
	return n
}

// news is what is due for a mail.
type news struct {
	New, Gone, Still, Unknown []Entry
	moreNew, moreGone         int // what has no room in this mail, and comes in the next ones

	told []*thing
	past []*thing // those of them that are told as over at the same time
	gone []*thing
	why  Sent     // the reasons for this mail
	last []string // the sites for which only something urgent makes another mail for now
	none []string // and those for which nothing does
}

// turn is where a thing comes in its item: the reason for a mail first, and what was told before last.
func turn(t *thing, goes func(*thing) bool) int {
	switch {
	case goes(t):
		return 0
	case t.waits():
		return 1
	}
	return 2
}

// newsOf returns what is to be told after a look at a report, or false if there is nothing.
func (m *Memory) newsOf(r status.Report) (news, bool) {
	var n news
	problems := problemsOf(r)
	type name struct{ key, site, name string }
	at := make(map[name]*thing, len(m.Things))
	for i := range m.Things {
		t := &m.Things[i]
		at[name{t.Key, t.Site, t.Name}] = t
	}
	of := func(p status.Problem) (things []*thing) {
		for _, one := range namesOf(p) {
			if t := at[name{p.Key, p.Site, one}]; t != nil {
				things = append(things, t)
			}
		}
		return things
	}
	gone := m.goneNow(r)
	var due []*thing
	for _, one := range gone {
		due = append(due, one.things...)
	}
	for _, p := range problems {
		for _, t := range of(p) {
			if t.due() {
				due = append(due, t)
			}
		}
	}
	for i := range m.Things {
		if t := &m.Things[i]; t.missed() && t.Away >= goneAfter {
			due = append(due, t)
		}
	}
	reasons := m.reasons(due)
	if len(reasons) == 0 {
		return news{}, false
	}
	goes := func(t *thing) bool { _, ok := reasons[t]; return ok }
	var all []item
	present := allIn(r)
	for i := range m.Things {
		if t := &m.Things[i]; t.missed() {
			past := t.isGone() && !cannotTell(r, t) && !m.waitsForOthers(t, present)
			all = add(all, item{Entry: Entry{Urgent: true, Site: t.Site, Title: t.Title, Past: past, Now: true, OfSites: t.site() != ""}, things: []*thing{t}, past: past})
		}
	}
	for _, p := range problems {
		e, things := Entry{Urgent: p.Level == status.Danger, Site: p.Site, Title: p.Title, Text: p.Text, Command: CommandFor(p.Key, p.Command), HasCommand: p.Command != ""}, of(p)
		e.OfSites = !slices.ContainsFunc(things, func(t *thing) bool { return t.site() == "" })
		switch {
		case slices.ContainsFunc(things, (*thing).along):
			e.Often = slices.ContainsFunc(things, func(t *thing) bool { return t.Told == "" && t.Rounds+1 >= mostRounds })
			e.Now = slices.ContainsFunc(things, (*thing).due)
			all = append(all, item{Entry: e, things: things, more: max(0, len(p.Names)-max(mostNames, len(namesOf(p))))})
		case slices.ContainsFunc(things, func(t *thing) bool { return t.Open }):
			n.Still = append(n.Still, e)
		}
	}
	for _, items := range [][]item{all, gone} {
		for i := range items {
			items[i].goes = slices.ContainsFunc(items[i].things, goes)
			// The first ones are in this mail in any case, see split.
			slices.SortStableFunc(items[i].things, func(x, y *thing) int { return turn(x, goes) - turn(y, goes) })
		}
	}
	all, waiting := page(all)
	gone, later := page(gone)
	for i := range all {
		text := all[i].Text
		if i >= mostEntries {
			text = ""
		}
		all[i].namesAll(text)
	}
	for i := range gone {
		gone[i].namesAll("")
	}
	n.New, n.Gone, n.moreNew, n.moreGone = entriesOf(all), entriesOf(gone), len(waiting), len(later)
	for _, one := range all {
		if n.told = append(n.told, one.things...); one.past {
			n.past = append(n.past, one.things...)
		}
	}
	for _, one := range gone {
		n.gone = append(n.gone, one.things...)
	}
	for _, one := range append(slices.Clone(all), waiting...) {
		for _, t := range one.things {
			t.Owed = t.Owed || goes(t) && t.Told == "" && t.Level == status.Danger // it can be over before a mail has it
		}
	}
	n.because(append(slices.Clone(n.told), n.gone...), reasons)
	// What a site brings about must not hide something of the server behind it.
	slices.SortStableFunc(n.Still, func(x, y Entry) int { return x.order() - y.order() })
	for i := range m.Things { // what was told, and nobody can say now whether it is still there
		if t := &m.Things[i]; t.Open && t.Here && !slices.ContainsFunc(problems, func(p status.Problem) bool { return p.Key == t.Key && p.Site == t.Site && p.Title == t.Title }) {
			if e := (Entry{Urgent: t.Level == status.Danger, Site: t.Site, Title: t.Title}); !slices.Contains(n.Unknown, e) {
				n.Unknown = append(n.Unknown, e)
			}
		}
	}
	return n, true
}

// reason is why something that is due makes a mail.
type reason struct {
	free bool // it would go out without all the rest, see Sent.Free
	mine int  // how many mails its site had within a day
}

// reasons returns what of all that is due is enough for a mail.
func (m *Memory) reasons(due []*thing) map[*thing]reason {
	calm, bySites, ofServer, last := 0, 0, 0, time.Duration(day)
	mails := map[string]int{} // of each site, by mark
	for _, mail := range m.Sent {
		for _, site := range mail.For {
			mails[site]++
		}
		switch {
		case !mail.Free:
			calm++
			if mail.Sites {
				bySites++
			}
		case !mail.Sites:
			ofServer++
			last = min(last, mail.Ago)
		}
	}
	collects := ofServer >= mostAtOnce && last < collectedFor
	all := map[*thing]reason{}
	for _, t := range due {
		site, mine := t.site(), 0
		if site != "" {
			mine = mails[mark(site)]
		}
		ok := calm < mostMails && (site == "" || mine < mostForSite && bySites < mostForSites)
		free := site != "" && mine == 0 && len(m.Sent) < mostEver
		danger := t.Told == "" && t.Owed || t.Here && t.Level == status.Danger // and it was not told as one
		if danger && site == "" {
			free, t.Owed = true, true
		} else if danger {
			free = mine < mostDangersForSite && len(m.Sent) < mostEver
		}
		if ok = ok || free; site == "" && collects {
			ok = false
		}
		if ok {
			all[t] = reason{free, mine}
		}
	}
	return all
}

// because notes why the mail goes out, from what it really has.
func (n *news) because(has []*thing, reasons map[*thing]reason) {
	n.why.Sites = true
	for _, t := range has {
		why, ok := reasons[t]
		if !ok {
			continue
		}
		n.why.Free = n.why.Free || why.free
		if t.site() == "" {
			n.why.Sites = false
			continue
		}
		site := mark(t.site())
		if slices.Contains(n.why.For, site) {
			continue
		}
		n.why.For = append(n.why.For, site)
		switch why.mine {
		case mostForSite - 1:
			n.last = append(n.last, t.site())
		case mostDangersForSite - 1:
			n.none = append(n.none, t.site())
		}
	}
}

// content tells one mail from another: what it says is new or gone, and to whom.
func (m *Memory) content(n news) string {
	lines := []string{m.To}
	for _, t := range n.told {
		lines = append(lines, strings.Join([]string{"new", t.Key, t.Site, t.Name, t.Level}, "\x00"))
	}
	for _, t := range n.gone {
		lines = append(lines, strings.Join([]string{"gone", t.Key, t.Site, t.Name}, "\x00"))
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// begins notes that a mail with this news goes out, and returns its ID. It is that of the last attempt if that was about
// the same.
func (m *Memory) begins(n news, id string) string {
	content := m.content(n)
	if m.Sending == nil || m.Sending.Content != content {
		m.Sending = &sending{ID: id, Content: content}
	}
	return m.Sending.ID
}

// arrived notes that the server has taken the mail.
func (m *Memory) arrived(n news, at time.Time) {
	for _, t := range n.told {
		if t.Told == "" {
			t.Rounds++
		}
		t.Told, t.Open, t.Owed = t.Level, true, false
		if !t.Here { // the mail says nothing of its end, so what counts for that begins now
			t.Away = 0
		}
	}
	n.gone = append(n.gone, n.past...)
	for _, t := range n.gone {
		t.Told, t.Open, t.Over, t.Owed, t.Also = "", false, true, false, nil
	}
	m.Sending, m.LastMail, m.Sent = nil, at, append(m.Sent, n.why)
	m.works()
}

// works notes that the server has let the sender in.
func (m *Memory) works() { m.Failing, m.Idle, m.Trying = nil, 0, false }

// fails notes that something could not be sent, and when to try it again.
func (m *Memory) fails(reason string, at time.Time) {
	if m.Failing == nil {
		m.Failing = &Failing{Since: at, Last: firstWait / 2}
	}
	f := m.Failing
	m.Trying = false
	f.Reason, f.Last = reason, min(2*f.Last, longestWait)
	f.Wait = f.Last
}

// Limited reports whether only dangers make another mail, because of the limit for a day.
func (m *Memory) Limited() bool { return m.calm() >= mostMails }

// calm counts the mails of a day that count for the limit.
func (m *Memory) calm() (n int) {
	for _, mail := range m.Sent {
		if !mail.Free {
			n++
		}
	}
	return n
}

// waits reports whether the last attempt was a short time ago.
func (m *Memory) waits() bool { return m.Failing != nil && m.Failing.Wait > 0 }

// encode returns the file of the memory. If it were larger than anybody reads it, what is worth the least is forgotten.
func (m *Memory) encode() ([]byte, error) {
	for {
		var out bytes.Buffer
		to := json.NewEncoder(&out)
		to.SetEscapeHTML(false) // or some characters would take six times as much
		if err := to.Encode(m); err != nil || out.Len() <= MostMemory {
			return out.Bytes(), err
		}
		if len(m.Things) == 0 {
			return nil, errors.New("the memory is too large, and has nothing that could be forgotten")
		}
		r := newRoom(m.Things)
		slices.SortStableFunc(m.Things, func(x, y thing) int { return r.worth(&y) - r.worth(&x) })
		m.Things = m.Things[:len(m.Things)/2]
	}
}
