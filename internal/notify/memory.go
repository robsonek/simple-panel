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
	For   []string `json:",omitempty"` // its reasons, see thing.reason
	Sites bool     `json:",omitempty"` // all of them are sites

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

	With  []string // all names in that warning when it was last there, this one included
	Title string   // what it was then
	Level string

	There  time.Duration // it was there at the end of each look that counts here, with breaks shorter than goneAfter
	Danger time.Duration // the same as a danger
	Calm   time.Duration // since it was last a danger
	Away   time.Duration // since it was last there
	Here   bool          // at the last look that could tell

	Told   string // the level that was told, or ""
	Over   bool   // it was told and is gone, and only kept for the next time
	Rounds int    // how often it was told as new, each time less than a day after it was gone
	Owed   bool   // it is a danger that waits for the next mail, and is told whether it is over by then or not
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

// reason is what a mail about this goes out for: the site, or the thing itself.
func (t *thing) reason() string {
	if site := t.site(); site != "" {
		return site
	}
	return t.Key + " " + t.Name // which no site is called
}

// keyBackup is for places, and for sites by their names.
const keyBackup = "backup-failed"

// site returns the site that can bring this about itself, or "".
func (t *thing) site() string {
	if t.Site == "" && t.Key == keyBackup && !t.isPlace() {
		return t.Name
	}
	return t.Site
}

// isPlace reports whether it is about a whole place for backups.
func (t *thing) isPlace() bool {
	return strings.HasPrefix(t.Key, "backup-") && (t.Name == "" || t.Name == api.BackupLocal || t.Name == api.BackupRemote)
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

func (t *thing) is(p status.Problem, name string) bool {
	return t.Key == p.Key && t.Site == p.Site && t.Name == name
}

func namesOf(p status.Problem) []string {
	if len(p.Names) == 0 {
		return []string{""}
	}
	names := slices.Clone(p.Names[:min(len(p.Names), mostNames)])
	for i := range names {
		names[i] = Cut(names[i], mostWord)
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
	"certificate-ends":     {"certificate-missing", "certificate-expired", "certificate-not-real"},
	"certificate-expired":  {"certificate-missing", "certificate-not-real"},
	"certificate-missing":  {"certificate-expired", "certificate-not-real"},
	"certificate-not-real": {"certificate-missing", "certificate-expired"},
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
		for _, text := range []*string{&all[i].Key, &all[i].Site, &all[i].Title} {
			*text = Cut(*text, mostWord)
		}
	}
	return all
}

func allOf(r status.Report) []status.Problem {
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
		return all
	}
	for _, m := range r.Unknown {
		p := status.Problem{Key: keyUnknown, Level: status.Warning, Site: m.Site, Names: []string{m.What}, Title: "Not known: " + m.What, Text: m.Reason}
		if m.What == status.Everything {
			p.Title = "Nothing is known about the server"
		}
		all = append(all, p)
	}
	return all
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
func (t *thing) id() [3]string { return [3]string{t.Key, t.Site, t.Name} }

// allIn returns the ID of all that a report has, however much of it is taken in.
func allIn(r status.Report) map[[3]string]bool {
	all := map[[3]string]bool{}
	for _, p := range allOf(r) {
		key, site := Cut(p.Key, mostWord), Cut(p.Site, mostWord)
		if len(p.Names) == 0 {
			all[[3]string{key, site, ""}] = true
		}
		for _, name := range p.Names {
			all[[3]string{key, site, Cut(name, mostWord)}] = true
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
	return r.CanHave(t.Key, t.site())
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
			m.Things[i].Told, m.Things[i].Rounds = "", 0
		}
	}
}

// looks takes in what a report says. elapsed has passed since the one before.
func (m *Memory) looks(r status.Report, elapsed time.Duration) {
	seen, at, count := make([]bool, len(m.Things)), map[[3]string]int{}, map[string]int{} // how many things each site has
	for i, t := range m.Things {
		at[t.id()] = i
		count[t.site()]++
	}
	for _, p := range problemsOf(r) {
		names := namesOf(p)
		for _, name := range names {
			t := thing{Key: p.Key, Site: p.Site, Name: name}
			i, known := at[t.id()]
			if !known {
				if len(m.Things) < mostThings {
					i = len(m.Things)
					m.Things, seen = append(m.Things, t), append(seen, false)
				} else if i = m.makesRoom(t.site(), p.Level, count); i >= 0 {
					delete(at, m.Things[i].id())
					count[m.Things[i].site()]--
					m.Things[i], seen[i] = t, false
				} else {
					continue
				}
				at[t.id()] = i
				count[t.site()]++
			}
			if seen[i] { // two warnings about the same, such as one for each half of it
				continue
			}
			m.Things[i].isThere(p.Level, elapsed)
			m.Things[i].Title, m.Things[i].With, seen[i] = p.Title, names, true
			if m.Things[i].isPlace() { // it can be well again while some of its sites are not
				m.Things[i].With = []string{name}
			}
		}
	}
	all := allIn(r)
	for i := range m.Things {
		if t := &m.Things[i]; !seen[i] && !all[t.id()] && !cannotTell(r, t) {
			if !t.Here {
				t.Away += elapsed
			}
			t.Here = false
		}
	}
	// What was not told need not be told as gone, and neither what has another word for it now.
	for i := range m.Things {
		if t := &m.Things[i]; !t.Here && t.Told != "" && t.isGone() && m.isPart(*t) {
			t.Told, t.Over = "", true
		}
	}
	m.Things = slices.DeleteFunc(m.Things, func(t thing) bool {
		return !t.Here && t.Told == "" && !t.Owed && (t.Over && t.Away >= forgetsAfter || !t.Over && t.Away >= goneAfter)
	})
}

// isThere notes that a report has it, with this level. A break that is short does not count, or something that is not
// there at every look would never be told.
func (t *thing) isThere(level string, elapsed time.Duration) {
	switch {
	case t.Level == "" || t.Over: // it is new, or here again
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

// worth is how much would be lost with a thing. Something new is worth as much as what is there and was not told, so
// that two of them never push each other out in turn: then neither would ever be there for long enough to be told.
func (t *thing) worth() int {
	switch {
	case t.Over:
		return 0
	case t.Owed || t.Level == status.Danger && (t.Here || t.Told != ""):
		return 4
	case t.Told != "":
		return 3
	case t.Here:
		return 2
	}
	return 1
}

// makesRoom returns the thing that is forgotten for a new problem because there are too many, or -1 if it is the new one
// that nobody takes in. It is the least worth of the site that has the most, so no site can keep the owner from learning
// of another one, and none at all of the server. count has how many things there are of each site.
func (m *Memory) makesRoom(site, level string, count map[string]int) int {
	largest := ""
	for other, n := range count {
		if other != "" && n > 0 && (largest == "" || n > count[largest] || n == count[largest] && other < largest) {
			largest = other
		}
	}
	least := -1
	for i := range m.Things {
		if m.Things[i].site() == largest && (least < 0 || m.Things[i].worth() <= m.Things[least].worth()) { // the last one of them
			least = i
		}
	}
	mine := (&thing{Level: level, Here: true}).worth()
	switch {
	case largest == "" && site != "": // which is only so if somebody has made the report up
		return -1
	case largest != "" && (site == "" || count[largest] > count[site]+1):
	case m.Things[least].worth() < mine:
	default:
		return -1
	}
	return least
}

// isPart reports whether something that is gone was only a part of what is still there, or has turned into something
// else.
func (m *Memory) isPart(t thing) bool {
	return slices.ContainsFunc(m.Things, func(other thing) bool {
		if other.Site != t.Site || !other.Here {
			return false
		}
		return other.Key == t.Key && slices.Contains(t.With, other.Name) || other.Name == t.Name && Becomes(t.Key, other.Key)
	})
}

// goneNow returns the things that are told as gone together. Those that were one warning wait for each other, and the
// title is that of the last one.
func (m *Memory) goneNow() (all []*thing, titles []Entry) {
	due := func(t *thing) bool { return !t.Here && t.Told != "" && t.isGone() }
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
	Urgent      bool
	Site        string
	Title, Text string
	Command     string // one of commands, and not from the report
	HasCommand  bool   // the report has one, which the dashboard shows
	Often       bool   // it comes and goes
	Past        bool   // it is over again
	Now         bool   // it was due, and does not only go along
	OfSites     bool   // only sites can have brought it about, whatever Site says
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

	told []*thing
	gone []*thing
	why  Sent     // the reasons for this mail
	last []string // the sites for which this is the last mail for now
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
	for i := range m.Things {
		if t := &m.Things[i]; t.missed() && t.Away >= goneAfter {
			due = append(due, t)
		}
	}
	if !m.enough(&n, due) {
		return news{}, false
	}
	for i := range m.Things {
		if t := &m.Things[i]; t.missed() {
			n.told = append(n.told, t)
			if e := (Entry{Urgent: true, Site: t.Site, Title: t.Title, Past: t.Away >= goneAfter, Now: true}); !slices.Contains(n.New, e) {
				n.New = append(n.New, e)
			}
		}
	}
	for _, p := range problems {
		e, things := Entry{Urgent: p.Level == status.Danger, Site: p.Site, Title: p.Title, Text: p.Text, Command: CommandFor(p.Key, p.Command), HasCommand: p.Command != ""}, of(p)
		e.OfSites = !slices.ContainsFunc(things, func(t *thing) bool { return t.site() == "" })
		switch {
		case slices.ContainsFunc(things, (*thing).along):
			e.Often = slices.ContainsFunc(things, func(t *thing) bool { return t.Told == "" && t.Rounds+1 >= mostRounds })
			e.Now = slices.ContainsFunc(things, (*thing).due)
			n.New, n.told = append(n.New, e), append(n.told, things...)
		case slices.ContainsFunc(things, func(t *thing) bool { return t.Told != "" }):
			n.Still = append(n.Still, e)
		}
	}
	// What a site brings about must not hide something of the server behind it.
	for _, list := range [][]Entry{n.New, n.Still} {
		slices.SortStableFunc(list, func(x, y Entry) int { return x.order() - y.order() })
	}
	for i := range m.Things { // what was told, and nobody can say now whether it is still there
		if t := &m.Things[i]; t.Told != "" && t.Here && !slices.ContainsFunc(problems, func(p status.Problem) bool { return p.Key == t.Key && p.Site == t.Site && p.Title == t.Title }) {
			if e := (Entry{Urgent: t.Level == status.Danger, Site: t.Site, Title: t.Title}); !slices.Contains(n.Unknown, e) {
				n.Unknown = append(n.Unknown, e)
			}
		}
	}
	return n, true
}

// enough reports whether what is due is enough for a mail, and notes why it goes out.
func (m *Memory) enough(n *news, due []*thing) bool {
	calm, bySites, ofServer, last := 0, 0, 0, time.Duration(day)
	for _, mail := range m.Sent {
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
	n.why.Sites = true
	for _, t := range due {
		mine := 0
		for _, mail := range m.Sent {
			if slices.Contains(mail.For, t.reason()) {
				mine++
			}
		}
		site := t.site()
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
		n.why.Free = n.why.Free || ok && free
		if !ok || slices.Contains(n.why.For, t.reason()) {
			continue
		}
		n.why.For = append(n.why.For, t.reason())
		n.why.Sites = n.why.Sites && site != ""
		if site != "" && mine == mostForSite-1 {
			n.last = append(n.last, site)
		}
	}
	return len(n.why.For) > 0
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
		if t.Told = t.Level; !t.Here && t.Away >= goneAfter { // and was told as over
			t.Told, t.Over = "", true
		}
		t.Owed = false
	}
	for _, t := range n.gone {
		t.Told, t.Over, t.Owed = "", true, false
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
