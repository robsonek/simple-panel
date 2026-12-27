package notify

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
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
	Address    string // of the panel, for a look at which nobody knows it

	Things []thing
	Sent   []Sent        // the mails of the last day
	Idle   time.Duration // since the mail server has taken a mail or a login

	LastMail time.Time // only shown
	Failing  *Failing
	Sending  *sending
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

	With  []string // all names in that warning when it was last there, this one included
	Title string   // what it was then
	Level string

	There  time.Duration // without a break
	Danger time.Duration // the same as a danger
	Away   time.Duration // since it was last there
	Here   bool          // at the last look that could tell

	Told string // the level that was told, or ""
}

// Sent is a mail that went out so long ago.
type Sent struct {
	Ago   time.Duration
	For   []string `json:",omitempty"` // its reasons, see thing.reason
	Sites bool     `json:",omitempty"` // all of them are sites
}

// keyUnknown is for what nobody could find out. It is not one of status.Keys.
const keyUnknown = "unknown"

// Nobody has as much trouble as this. The limits are for a panel that somebody has taken over: it makes the report.
const (
	mostNames    = 30 // of one problem that are told apart
	mostProblems = 500
	mostThings   = 1000
	mostWord     = 200 // characters of a name, a title and the like
)

// site returns the site that can bring this about itself, or "".
func (t *thing) site() string {
	if t.Site == "" && t.Key == keyBackup && !t.isPlace() {
		return t.Name
	}
	return t.Site
}

// isPlace reports whether it is about a whole place for backups.
func (t *thing) isPlace() bool {
	return strings.HasPrefix(t.Key, "backup-") && (t.Name == api.BackupLocal || t.Name == api.BackupRemote)
}

// reason is what a mail about this goes out for: the site, or the thing itself.
func (t *thing) reason() string {
	if site := t.site(); site != "" {
		return site
	}
	return t.Key + " " + t.Name // which no site is called
}

// keyBackup is for places, and for sites by their names.
const keyBackup = "backup-failed"

func (t *thing) is(p status.Problem, name string) bool {
	return t.Key == p.Key && t.Site == p.Site && t.Name == name
}

func namesOf(p status.Problem) []string {
	if len(p.Names) == 0 {
		return []string{""}
	}
	names := slices.Clone(p.Names[:min(len(p.Names), mostNames)])
	for i := range names {
		names[i] = cut(names[i], mostWord)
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
	"backup-failed":    {"backup-old"},
	"certificate-ends": {"certificate-expired"},
	"program-stopped":  {"program-broken"},
	"redis-almost":     {"redis-full", "redis-down"},
	"redis-full":       {"redis-down"},
	"service-off":      {"service-down", "service-missing"},
	"service-down":     {"service-missing", "service-off"},
	"site-damaged":     {"site-missing"},
	"site-failed":      {"site-missing", "site-damaged", "site-unfinished"},
	"site-unfinished":  {"site-missing", "site-damaged", "site-failed"},
	"updates-unknown":  {"updates-not-seen"},
}

// coversBackup are the problems of a site that say more than that its backup has failed, which is not told then.
var coversBackup = []string{"site-missing", "site-damaged", "site-unfinished", "site-unknown"}

// problemsOf are the problems of a report that the mails are about, with what nobody could find out among them.
func problemsOf(r status.Report) []status.Problem {
	var all []status.Problem
	silent := false // if the agent does not run, that is the reason for all that is not known
	for _, p := range r.Problems {
		if p.Key == KeyFailed || p.Key == KeyStopped {
			continue
		}
		silent = silent || p.Key == "agent-stopped"
		all = append(all, p)
	}
	if silent {
		return short(all)
	}
	for _, m := range r.Unknown {
		p := status.Problem{Key: keyUnknown, Level: status.Warning, Site: m.Site, Names: []string{m.What}, Title: "Not known: " + m.What, Text: m.Reason}
		if m.What == status.Everything {
			p.Title = "Nothing is known about the server"
		}
		all = append(all, p)
	}
	return short(all)
}

func short(problems []status.Problem) []status.Problem {
	problems = problems[:min(len(problems), mostProblems)]
	for i := range problems {
		for _, text := range []*string{&problems[i].Key, &problems[i].Site, &problems[i].Title} {
			*text = cut(*text, mostWord)
		}
	}
	return problems
}

// cannotTell reports whether a problem can be there although the report does not have it.
func cannotTell(r status.Report, t *thing) bool {
	if t.Key == keyUnknown {
		return slices.ContainsFunc(r.Problems, func(p status.Problem) bool { return p.Key == "agent-stopped" }) ||
			t.Name != status.Everything && slices.ContainsFunc(r.Unknown, func(m status.Missing) bool { return m.What == status.Everything })
	}
	return slices.ContainsFunc(r.Unknown, func(m status.Missing) bool {
		return (m.Site == "" || m.Site == t.Site) && slices.Contains(m.Keys, t.Key)
	})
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
		m.Things = slices.DeleteFunc(m.Things, func(t thing) bool { return !t.Here })
		for i := range m.Things {
			m.Things[i].Told = ""
		}
	}
}

// looks takes in what a report says. elapsed has passed since the one before.
func (m *Memory) looks(r status.Report, elapsed time.Duration) {
	if r.Server != nil && r.Server.Address != "" {
		m.Address = r.Server.Address
	}
	seen := make([]bool, len(m.Things))
	for _, p := range problemsOf(r) {
		names := namesOf(p)
		for _, name := range names {
			i := slices.IndexFunc(m.Things, func(t thing) bool { return t.is(p, name) })
			if i < 0 {
				if len(m.Things) == mostThings {
					continue
				}
				m.Things, seen, i = append(m.Things, thing{Key: p.Key, Site: p.Site, Name: name}), append(seen, false), len(m.Things)
			}
			if seen[i] { // two warnings about the same, such as one for each half of it
				continue
			}
			t := &m.Things[i]
			if t.Here {
				t.There += elapsed
				t.Danger += elapsed
			} else {
				t.There, t.Danger = 0, 0
			}
			if t.Level != status.Danger || p.Level != status.Danger {
				t.Danger = 0 // it is one from now on, or not any more
			}
			t.Here, t.Away, t.Level, t.Title, t.With, seen[i] = true, 0, p.Level, p.Title, names, true
			if t.isPlace() { // it can be well again while some of its sites are not
				t.With = []string{name}
			}
		}
	}
	for i := range m.Things {
		if t := &m.Things[i]; !seen[i] && !cannotTell(r, t) {
			if !t.Here {
				t.Away += elapsed
			}
			t.Here = false
		}
	}
	// What was not told need not be told as gone, and neither what has another word for it now.
	gone := func(t thing) bool { return !t.Here && (t.Told == "" || t.Away >= goneAfter && m.isPart(t)) }
	m.Things = slices.DeleteFunc(slices.Clone(m.Things), gone)
}

// isPart reports whether something that is gone was only a part of what is still there, or has turned into something
// else.
func (m *Memory) isPart(t thing) bool {
	return slices.ContainsFunc(m.Things, func(other thing) bool {
		if other.Here && t.Key == keyBackup && t.Site == "" && other.Site == t.Name && slices.Contains(coversBackup, other.Key) {
			return true
		}
		if other.Site != t.Site || !other.Here {
			return false
		}
		return other.Key == t.Key && slices.Contains(t.With, other.Name) || other.Name == t.Name && slices.Contains(turnsInto[t.Key], other.Key)
	})
}

// goneNow returns the things that are told as gone together. Those that were one warning wait for each other, and the
// title is that of the last one.
func (m *Memory) goneNow() (all []*thing, titles []Entry) {
	due := func(t *thing) bool { return !t.Here && t.Told != "" && t.Away >= goneAfter }
	for i := range m.Things {
		t := &m.Things[i]
		if !due(t) {
			continue
		}
		waits, last := false, true
		for j := range m.Things {
			other := &m.Things[j]
			if i == j || other.Key != t.Key || other.Site != t.Site || !slices.Contains(t.With, other.Name) || other.Told == "" {
				continue
			}
			waits = waits || !due(other)
			last = last && slices.Contains(other.With, t.Name)
		}
		if waits {
			continue
		}
		all = append(all, t)
		if e := (Entry{Site: t.Site, Title: t.Title}); last && !slices.Contains(titles, e) {
			titles = append(titles, e)
		}
	}
	return all, titles
}

// Entry is something that a mail tells.
type Entry struct {
	Urgent               bool
	Site                 string
	Title, Text, Command string
}

// news is what is due for a mail.
type news struct {
	New, Gone, Still []Entry

	told []*thing
	gone []*thing

	why Sent // the reasons for this mail
}

// newsOf returns what is to be told after a look at a report, or false if there is nothing.
func (m *Memory) newsOf(r status.Report) (news, bool) {
	var n news
	problems := problemsOf(r)
	of := func(p status.Problem) (things []*thing) {
		for _, name := range namesOf(p) {
			if i := slices.IndexFunc(m.Things, func(t thing) bool { return t.is(p, name) }); i >= 0 {
				things = append(things, &m.Things[i])
			}
		}
		return things
	}
	n.gone, n.Gone = m.goneNow()
	due := slices.Clone(n.gone)
	for _, p := range problems {
		for _, t := range of(p) {
			if t.due() {
				due = append(due, t)
			}
		}
	}
	var enough bool
	if n.why, enough = m.reasons(due); !enough {
		return news{}, false
	}
	for _, p := range problems {
		e, things := Entry{Urgent: p.Level == status.Danger, Site: p.Site, Title: p.Title, Text: p.Text, Command: p.Command}, of(p)
		switch {
		case slices.ContainsFunc(things, (*thing).along):
			n.New, n.told = append(n.New, e), append(n.told, things...)
		case slices.ContainsFunc(things, func(t *thing) bool { return t.Told != "" }):
			n.Still = append(n.Still, e)
		}
	}
	for i := range m.Things { // what was told, and nobody can say whether it is still there
		if t := &m.Things[i]; t.Told != "" && t.Here && !slices.ContainsFunc(problems, func(p status.Problem) bool { return p.Key == t.Key && p.Site == t.Site && p.Title == t.Title }) {
			if e := (Entry{Urgent: t.Level == status.Danger, Site: t.Site, Title: t.Title}); !slices.Contains(n.Still, e) {
				n.Still = append(n.Still, e)
			}
		}
	}
	return n, true
}

// reasons reports whether what is due is enough for a mail, and why. A reason that had its mails today is none.
func (m *Memory) reasons(due []*thing) (why Sent, enough bool) {
	count := func(is func(Sent) bool) (n int) {
		for _, mail := range m.Sent {
			if is(mail) {
				n++
			}
		}
		return n
	}
	bySites := count(func(mail Sent) bool { return mail.Sites })
	why.Sites = true
	for _, t := range due {
		reason, bySite := t.reason(), t.site() != ""
		if slices.Contains(why.For, reason) || bySite && bySites >= mostForSites || count(func(mail Sent) bool { return slices.Contains(mail.For, reason) }) >= mostForSame {
			continue
		}
		why.For = append(why.For, reason)
		why.Sites = why.Sites && bySite
	}
	return why, len(why.For) > 0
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
		t.Told = t.Level
	}
	gone := map[*thing]bool{}
	for _, t := range n.gone {
		gone[t] = true
	}
	var left []thing
	for i := range m.Things {
		if !gone[&m.Things[i]] {
			left = append(left, m.Things[i])
		}
	}
	m.Things, m.Sending, m.LastMail, m.Sent = left, nil, at, append(m.Sent, n.why)
	m.works()
}

// works notes that the server has let the sender in.
func (m *Memory) works() { m.Failing, m.Idle = nil, 0 }

// fails notes that something could not be sent, and when to try it again.
func (m *Memory) fails(reason string, at time.Time) {
	if m.Failing == nil {
		m.Failing = &Failing{Since: at, Last: firstWait / 2}
	}
	f := m.Failing
	f.Reason, f.Last = reason, min(2*f.Last, longestWait)
	f.Wait = f.Last
}

// Limited reports whether no mail goes out because of the limit for a day.
func (m *Memory) Limited() bool { return len(m.Sent) >= mostMails }

// waits reports whether the last attempt was a short time ago.
func (m *Memory) waits() bool { return m.Failing != nil && m.Failing.Wait > 0 }
