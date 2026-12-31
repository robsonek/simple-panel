package notify

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
)

// Memory is what the sender has to know at its next look. Durations are by the clock since the start of the system,
// because the other one can be set at any time. What happened between two starts of the system counts for nothing.
type Memory struct {
	Seq int // counts how often this was written
	Moment

	SettingsID string
	To         string

	Things []thing
	Quiet  time.Duration // since the last mail
	Idle   time.Duration // since the mail server has taken a mail or a login

	LastMail time.Time // only shown
	Failing  *Failing
	Trying   bool // an attempt has begun, and nobody has noted how it ended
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

// thing is a problem with one of its names. So a second program that breaks is news, although the panel has one warning
// for both. Site, Name and Title have the first name of a site, see status.FirstNames: a problem goes on when its site gets another name.
type thing struct {
	Key, Site string
	Name      string // as it is in a mail
	Hash      string `json:",omitempty"` // of the whole name, if that is longer, see idOf

	Title string // of the warning when it was last there
	Among bool   // which was about others as well
	Level string
	Since time.Time // when it was there for the first time, only shown

	There  time.Duration // it has been there, with breaks shorter than goneAfter
	Danger time.Duration // the same as a danger
	Away   time.Duration // since it was last there
	Here   bool          // at the last look that could tell

	Told string // the level that was told, or ""
}

// Warnings about backups are about places, or about sites by their names.
const aboutBackups = "backup-"

// site returns the site that it is about, or "".
func (t *thing) site() string {
	if t.Site == "" && strings.HasPrefix(t.Key, aboutBackups) && !isPlace(t.Name) && isSite(t.Name) {
		return t.Name
	}
	return t.Site
}

// isPlace reports whether a name in a warning about backups is that of a whole place.
func isPlace(name string) bool {
	return name == "" || name == api.BackupLocal || name == api.BackupRemote
}

// isSite reports whether a problem can be about this site, or about the server. Its name is in a mail as it is.
func isSite(name string) bool {
	domain, err := ident.ParseDomain(name)
	return name == "" || err == nil && domain.String() == name && len(name) <= api.MaxSiteDomain
}

// keyUnknown is for what nobody could find out. It is not one of status.Keys.
const keyUnknown = "unknown"

const (
	mostThings = 2000 // nobody has as much trouble as this
	mostName   = 255  // bytes that are kept and told of one. Each site and each file can have as many

	// MostMemory is how many bytes the file of a memory has at most. With the limits above it stays below that.
	MostMemory = 8 << 20
)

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

// NamesOf returns the names of a problem that are told apart. If a place for backups is among them, it is about that
// alone: that a site could not be saved there says nothing about the site.
func NamesOf(p status.Problem) []string {
	names := slices.Clone(p.Names)
	if strings.HasPrefix(p.Key, aboutBackups) && slices.ContainsFunc(names, isPlace) {
		names = slices.DeleteFunc(names, func(name string) bool { return !isPlace(name) })
	}
	if len(names) == 0 {
		return []string{""}
	}
	return names
}

// id tells a thing from all others.
type id [3]string

// idOf compares names as a whole, and has a hash in place of one that would take too much room in the memory: two long
// paths can begin alike.
func idOf(key, site, name string) id {
	if len(name) > mostName {
		name = hashOf(name)
	}
	return id{key, site, name}
}

// idIn is that of a problem in a report.
func idIn(r status.Report, p status.Problem, name string) id {
	return idOf(p.Key, r.FirstNames.First(p.Site), r.FirstNames.First(name))
}

func hashOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16])
}

// newThing returns that with this name.
func newThing(r status.Report, p status.Problem, name string) thing {
	name = r.FirstNames.First(name)
	t := thing{Key: p.Key, Site: r.FirstNames.First(p.Site), Name: within(name, mostName)}
	if len(name) > mostName {
		t.Hash = hashOf(name)
	}
	return t
}

func (t *thing) id() id { return id{t.Key, t.Site, cmp.Or(t.Hash, t.Name)} }

// idsIn returns the IDs of all that a report has, with every name.
func idsIn(r status.Report, problems []status.Problem) map[id]bool {
	all := map[id]bool{}
	for _, p := range problems {
		for _, name := range append(NamesOf(p), p.Names...) {
			all[idIn(r, p, name)] = true
		}
	}
	return all
}

func (t *thing) due() bool {
	urgent := t.Level == status.Danger && t.Danger >= dangerAfter
	after := warningAfter
	if t.Key == keyUnknown && t.Name != status.Everything {
		after = unknownAfter
	}
	return t.Told == "" && (urgent || t.There >= after) || t.Told == status.Warning && urgent
}

// along reports whether it is in a mail that goes out for something else.
func (t *thing) along() bool {
	return t.due() || t.Told == "" && t.There >= alongAfter && t.Key != keyUnknown
}

func (t *thing) told() bool { return t.Told != "" }

// isGone reports whether it has been away for long enough.
func (t *thing) isGone() bool { return !t.Here && t.Away >= goneAfter }

// problemsOf are the problems of a report that the mails are about, with what nobody could find out among them: what is
// urgent first, and what is about the server before the sites. It leaves out what no report of the panel has: a key that
// there is not, and a site whose name is none.
func problemsOf(r status.Report) []status.Problem {
	var all []status.Problem
	silent := false // if the agent does not run, that is the reason for all that is not known
	for _, p := range r.Problems {
		if p.Hidden || p.Key == KeyFailed || p.Key == KeyStopped || status.Keys[p.Key] == "" || !isSite(p.Site) {
			continue
		}
		silent = silent || p.Key == "agent-stopped"
		all = append(all, p)
	}
	for _, m := range r.Unknown {
		if silent || !isSite(m.Site) {
			continue
		}
		p := status.Problem{Key: keyUnknown, Level: status.Warning, Site: m.Site, Names: []string{m.What}, Title: "Not known: " + m.What, Text: m.Reason}
		if m.What == status.Everything {
			p.Title = "Nothing is known about the server"
		}
		all = append(all, p)
	}
	order := func(p status.Problem) (n int) {
		if p.Level != status.Danger {
			n += 2
		}
		if p.Site != "" {
			n++
		}
		return n
	}
	slices.SortStableFunc(all, func(x, y status.Problem) int { return order(x) - order(y) })
	return all
}

// cannotTell reports whether a problem can be there although the report does not have it.
func cannotTell(r status.Report, t *thing) bool {
	if t.Key == keyUnknown {
		return slices.ContainsFunc(r.Problems, func(p status.Problem) bool { return p.Key == "agent-stopped" }) ||
			t.Name != status.Everything && slices.ContainsFunc(r.Unknown, func(m status.Missing) bool { return m.What == status.Everything }) ||
			t.Site != "" && r.CanHave("site-missing", r.FirstNames.Called(t.Site)) // nobody has asked about a site that is being changed
	}
	return r.CanHave(t.Key, r.FirstNames.Called(t.site()))
}

// passes lets the time go on to now and returns how much counts for what is there.
func (m *Memory) passes(now Moment) time.Duration {
	elapsed, _ := now.Since(m.Moment)
	m.Moment = now
	m.Idle += elapsed
	m.Quiet += elapsed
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
		m.To = s.To.String()
		for i := range m.Things {
			m.Things[i].Told = ""
		}
	}
}

// next takes in a report, and says whether a mail is to go out now, or only a login to see whether one could.
func (m *Memory) next(r status.Report, elapsed time.Duration, now time.Time) (n news, due, check bool) {
	m.looks(r, elapsed, now)
	if m.Failing != nil && m.Failing.Wait > 0 {
		return news{}, false, false
	}
	n, due = m.newsOf(r)
	n.at, due = now, due || m.reminds(n)
	// After an error it goes on trying although nothing is due any more, or the panel would say for up to a day that no
	// mails go out. That the server lets it in does not show that it takes a mail: if not, the next one finds that out.
	return n, due, !due && (m.Idle >= checkAfter || m.Failing != nil)
}

// reminds reports whether it is time to say once more what is still there. What nobody can tell brings no mail by itself:
// nobody would ever find out about a site that is turned off. An agent that is silent is a problem of its own.
func (m *Memory) reminds(n news) bool {
	return len(n.Still) > 0 && m.Quiet >= remindAll || slices.ContainsFunc(n.Still, isUrgent) && m.Quiet >= remindUrgent
}

func isUrgent(e Entry) bool { return e.Urgent }

// looks takes in what a report says. elapsed has passed since the one before.
func (m *Memory) looks(r status.Report, elapsed time.Duration, now time.Time) {
	hidden := idsIn(r, slices.DeleteFunc(slices.Clone(r.Problems), func(p status.Problem) bool { return !p.Hidden }))
	m.Things = slices.DeleteFunc(m.Things, func(t thing) bool { return hidden[t.id()] }) // or they would be told as over
	at, seen := map[id]int{}, map[id]bool{}
	for i := range m.Things {
		at[m.Things[i].id()] = i
	}
	problems := problemsOf(r)
	for _, p := range problems {
		names := NamesOf(p)
		for _, name := range names {
			one := newThing(r, p, name)
			one.Since = now
			if seen[one.id()] { // two warnings about the same, the more urgent one first
				continue
			}
			i, known := at[one.id()]
			if !known {
				if len(m.Things) >= mostThings {
					continue
				}
				i = len(m.Things)
				m.Things, at[one.id()] = append(m.Things, one), i
			}
			t := &m.Things[i]
			if known {
				t.There += elapsed
			}
			if t.Danger += elapsed; t.Level != status.Danger || p.Level != status.Danger {
				t.Danger = 0
			}
			if t.Told == status.Danger { // or it would not be told when it gets worse again
				t.Told = p.Level
			}
			t.Title, t.Among, t.Level = within(r.FirstNames.First(p.Title), mostTitle), len(names) > 1, p.Level
			t.Here, t.Away, seen[one.id()] = true, 0, true
		}
	}
	there := idsIn(r, problems)
	for i := range m.Things {
		switch t := &m.Things[i]; {
		case there[t.id()]:
			t.Here, t.Away = true, 0
		case cannotTell(r, t):
		default:
			if !t.Here {
				t.Away += elapsed
			}
			t.Here = false
		}
	}
	m.forgets()
}

// forgets forgets what is gone and that nobody has to be told of.
func (m *Memory) forgets() {
	m.Things = slices.DeleteFunc(m.Things, func(t thing) bool { return !t.told() && t.isGone() })
}

// Entry is something that a mail tells.
type Entry struct {
	Urgent      bool
	Site        string
	Title, Text string
	Command     string    // one of commands, and not from the report
	HasCommand  bool      // the report has one, which the dashboard shows
	Names       []string  // what it is about, if the title does not say that
	Since       time.Time // of what is still there
}

// news is what is due for a mail.
type news struct {
	New, Gone, Still, Unknown []Entry

	told, gone []*thing
	at         time.Time
}

// onlyInText are the warnings whose title does not say what they are about even if that is a single thing.
var onlyInText = []string{"ssh-exceptions"}

// newsOf returns what is to be told after a look at a report, and whether there is a reason for a mail.
func (m *Memory) newsOf(r status.Report) (n news, due bool) {
	at := map[id]*thing{}
	for i := range m.Things {
		at[m.Things[i].id()] = &m.Things[i]
	}
	problems := problemsOf(r)
	for _, p := range problems {
		names := NamesOf(p)
		var things []*thing
		for _, name := range names {
			if t := at[idIn(r, p, name)]; t != nil {
				things = append(things, t)
			}
		}
		e := Entry{Urgent: p.Level == status.Danger, Site: p.Site, Title: p.Title, Text: p.Text, Command: CommandFor(p.Key, p.Command), HasCommand: p.Command != ""}
		inText := func(name string) bool { return strings.Contains(p.Title+p.Text, name) }
		if (len(names) > 1 || slices.Contains(onlyInText, p.Key)) && slices.ContainsFunc(names, func(name string) bool { return !inText(name) }) {
			for _, name := range names {
				e.Names = append(e.Names, within(name, mostName))
			}
		}
		switch {
		case slices.ContainsFunc(things, (*thing).along):
			due = due || slices.ContainsFunc(things, (*thing).due)
			n.New, n.told = append(n.New, e), append(n.told, things...)
		case slices.ContainsFunc(things, (*thing).told):
			for _, t := range things {
				if e.Since.IsZero() || t.told() && t.Since.Before(e.Since) {
					e.Since = t.Since
				}
			}
			n.Still = append(n.Still, e)
		}
	}
	there := idsIn(r, problems)
	for i := range m.Things {
		switch t := &m.Things[i]; {
		case !t.told(), there[t.id()]:
		case cannotTell(r, t): // also if it was gone already, and the mail server has not taken the mail about that
			n.Unknown = t.addTo(r, n.Unknown, Entry{Urgent: t.Level == status.Danger, Since: t.Since})
		case t.isGone():
			due, n.gone, n.Gone = true, append(n.gone, t), t.addTo(r, n.Gone, Entry{})
		}
	}
	slices.SortStableFunc(n.Unknown, func(x, y Entry) int { // the others have an order already, see problemsOf
		if x.Urgent == y.Urgent {
			return 0
		}
		return map[bool]int{true: -1, false: 1}[x.Urgent]
	})
	return n, due
}

// addTo adds a thing that the report does not have. The title of a warning about several things can be about the others,
// so what the key means takes its place, once for all of them.
func (t *thing) addTo(r status.Report, all []Entry, e Entry) []Entry {
	e.Site, e.Title = r.FirstNames.Called(t.Site), r.FirstNames.Called(t.Title)
	if meaning := status.Keys[t.Key]; t.Among && meaning != "" {
		e.Title = strings.ToUpper(meaning[:1]) + meaning[1:]
	}
	if t.Among || slices.Contains(onlyInText, t.Key) {
		e.Names = []string{r.FirstNames.Called(t.Name)}
	}
	if i := slices.IndexFunc(all, func(other Entry) bool { return other.Site == e.Site && other.Title == e.Title }); i >= 0 {
		all[i].Names, all[i].Urgent = append(all[i].Names, e.Names...), all[i].Urgent || e.Urgent
		return all
	}
	return append(all, e)
}

// contentID is the same for the same news as long as no mail has arrived. So one that goes out again, because nobody knows
// whether the server has taken it, has the same Message-ID, and most mailboxes then show it once.
func (m *Memory) contentID(n news) string {
	lines := []string{m.SettingsID, m.To, m.LastMail.String()}
	for _, t := range n.told {
		lines = append(lines, "new", t.Key, t.Site, t.id()[2], t.Level)
	}
	for _, t := range n.gone {
		lines = append(lines, "gone", t.Key, t.Site, t.id()[2])
	}
	return hashOf(strings.Join(lines, "\x00"))
}

// arrived notes that the server has taken the mail.
func (m *Memory) arrived(n news, at time.Time) {
	for _, t := range n.told {
		t.Told = t.Level
	}
	for _, t := range n.gone {
		t.Told = ""
	}
	m.forgets()
	m.LastMail, m.Quiet = at, 0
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
