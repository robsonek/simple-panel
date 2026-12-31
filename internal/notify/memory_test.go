package notify

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
)

var dayOfTests = time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC) // at which the server of a walk has started

// walk goes from look to look, five minutes each, with a mail server that takes everything.
type walk struct {
	t       *testing.T
	m       *Memory
	at      Moment
	refuses bool
	reminds bool // otherwise no mail comes only because something is still there
	last    news
}

func newWalk(t *testing.T) *walk {
	w := &walk{t: t, m: new(Memory), at: Moment{"one", time.Hour}}
	w.m.uses(settings(t))
	return w
}

func settings(t *testing.T) Settings {
	t.Helper()
	host, err := ident.ParseDomain("mail.example.com")
	if err != nil {
		t.Fatal(err)
	}
	return Settings{ID: "a", Host: host, Port: 587, User: "me", Password: "s3cret", From: email(t, "panel@example.com"), To: email(t, "ola@example.com")}
}

func email(t *testing.T, address string) ident.Email {
	t.Helper()
	e, err := ident.ParseEmail(address)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// look returns what a mail after this look says, or "". After a report, it has to be read again from its file.
func (w *walk) look(r status.Report) string {
	w.t.Helper()
	w.m.Seq++
	data, err := json.Marshal(w.m)
	if err != nil {
		w.t.Fatal(err)
	}
	w.m = Newest([]byte("broken"), data)
	r.About = status.AboutServer
	r.Finish()
	elapsed := w.m.passes(w.at)
	if !w.reminds {
		w.m.Quiet = 0
	}
	n, due, check := w.m.next(r, elapsed, dayOfTests.Add(w.at.At))
	w.at.At += 5*time.Minute + 2*time.Second
	switch {
	case (check || due) && w.refuses:
		w.m.fails("no", time.Time{})
	case check:
		w.m.works()
	}
	if !due {
		return ""
	}
	w.last = n
	if w.refuses {
		return "refused"
	}
	said := titles(n)
	w.m.arrived(n, time.Time{})
	return said
}

func titles(n news) string {
	var all []string
	for head, list := range map[string][]Entry{"new": n.New, "gone": n.Gone, "still": n.Still, "unknown": n.Unknown} {
		if len(list) == 0 {
			continue
		}
		var names []string
		for _, e := range list {
			names = append(names, e.Title)
		}
		all = append(all, head+": "+strings.Join(names, ", "))
	}
	slices.Sort(all)
	return strings.Join(all, "; ")
}

func problem(key, level, site string, names ...string) status.Problem {
	title := key
	if site != "" {
		title += " " + site
	}
	if len(names) > 0 {
		title += " " + strings.Join(names, "+")
	}
	return status.Problem{Key: key, Level: level, Site: site, Names: names, Title: title, Text: "x"}
}

func with(problems ...status.Problem) status.Report { return status.Report{Problems: problems} }

func (w *walk) wants(want string, r status.Report) {
	w.t.Helper()
	if got := w.look(r); got != want {
		w.t.Errorf("after %s: %q, want %q", w.at.At-time.Hour, got, want)
	}
}

// quiet looks n times and wants no mail.
func (w *walk) quiet(n int, r status.Report) {
	w.t.Helper()
	for range n {
		w.wants("", r)
	}
}

var (
	dbDown = problem("service-down", status.Danger, "", "mariadb")
	old    = problem("php-old", status.Warning, "shop.test")
)

func TestWhenSomethingIsTold(t *testing.T) {
	w := newWalk(t)
	w.quiet(3, with())
	w.wants("", with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))
	w.quiet(300, with(dbDown))
	// It is well for a moment, and then for good.
	w.quiet(2, with())
	w.quiet(3, with(dbDown))
	w.quiet(3, with())
	w.wants("gone: service-down mariadb", with())
	w.quiet(20, with())
	if len(w.m.Things) > 0 {
		t.Errorf("it remembers %+v", w.m.Things)
	}

	// A warning takes half an hour, unless it goes along with something else.
	w = newWalk(t)
	w.quiet(6, with(old))
	w.wants("new: php-old shop.test", with(old))
	w = newWalk(t)
	w.quiet(1, with(old))
	w.wants("", with(dbDown, old))
	w.wants("new: service-down mariadb, php-old shop.test", with(dbDown, old))

	// A warning that becomes a danger is told again, and the other way round is not.
	full := func(level string) status.Problem { return problem("disk-full", level, "", "/") }
	w = newWalk(t)
	w.quiet(6, with(full(status.Warning)))
	w.wants("new: disk-full /", with(full(status.Warning)))
	w.wants("", with(full(status.Danger)))
	w.wants("new: disk-full /", with(full(status.Danger)))
	w.quiet(20, with(full(status.Warning)))
}

// Nothing waits because of an earlier mail: whatever is due at a look goes out at that look, all of it in one mail.
func TestNothingWaitsForAnEarlierMail(t *testing.T) {
	missing := problem("site-missing", status.Danger, "shop.test")
	w := newWalk(t)
	w.wants("", with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown, missing))
	w.wants("new: site-missing shop.test; still: service-down mariadb", with(dbDown, missing))
	w.quiet(3, with(missing))
	w.wants("gone: service-down mariadb; still: site-missing shop.test", with(missing))
	w.quiet(1, with(missing, dbDown))
	w.wants("new: service-down mariadb; still: site-missing shop.test", with(missing, dbDown))

	// Something that comes and goes is told each time, and each time that it is over.
	w = newWalk(t)
	mails := 0
	for look := range 24 * 12 {
		r := with()
		if look%12 < 3 {
			r = with(dbDown)
		}
		if w.look(r) != "" {
			mails++
		}
	}
	if mails != 48 {
		t.Errorf("%d mails in a day", mails)
	}
}

// What is still there is told again: four hours after the last mail if something of it is urgent, and else after a day. Any
// mail counts, because each lists all of it.
func TestReminders(t *testing.T) {
	subject := func(w *walk) string { s, _ := tells(w.last, "web1", ""); return strings.TrimPrefix(s, "[web1] ") }
	// next looks until a mail comes and returns after how many minutes that was, and its subject.
	next := func(w *walk, r status.Report) string {
		t.Helper()
		for look := 1; look <= 26*12; look++ {
			if w.look(r) != "" {
				return fmt.Sprintf("%d %s", 5*look, subject(w))
			}
		}
		return "no mail"
	}
	wants := func(w *walk, r status.Report, want string) {
		t.Helper()
		if got := next(w, r); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	w := newWalk(t)
	w.reminds = true
	wants(w, with(dbDown, old), "10 Urgent: service-down mariadb, and 1 more")
	wants(w, with(dbDown, old), "240 Still urgent after 4 hours: service-down mariadb, and 1 more")
	if _, text := tells(w.last, "web1", ""); !strings.Contains(text, "Still there, from an earlier mail:\n\n* Urgent: service-down mariadb, since 27 Dec 2026, 01:00 UTC\n* php-old shop.test, since 27 Dec 2026, 01:00 UTC\n") {
		t.Error(text)
	}
	// One that the mail server does not take is none.
	for range 46 {
		if w.look(with(dbDown, old)) != "" {
			t.Fatal("too early")
		}
	}
	w.refuses = true
	for range 3 {
		w.look(with(dbDown, old))
	}
	w.refuses = false
	if got := next(w, with(dbDown, old)); !strings.HasSuffix(got, " Still urgent after 8 hours: service-down mariadb, and 1 more") && !strings.HasSuffix(got, " Still urgent after 9 hours: service-down mariadb, and 1 more") {
		t.Errorf("after an error: %q", got)
	}
	// A mail about something else moves it.
	missing := problem("site-missing", status.Danger, "shop.test")
	for range 24 {
		w.look(with(dbDown, old))
	}
	wants(w, with(dbDown, old, missing), "10 Urgent: site-missing shop.test")
	if got := next(w, with(dbDown, old, missing)); !strings.HasPrefix(got, "240 Still urgent after ") {
		t.Errorf("after another mail: %q", got)
	}
	// What nobody can look at, such as a program of a site that is turned off, brings no mail, and is in those that come.
	skipped := with(old)
	skipped.Skipped = []status.Missing{{What: "all", Keys: []string{"service-down", "site-missing"}}}
	if got := next(w, skipped); !strings.HasPrefix(got, "1430 Still there after ") || !strings.HasSuffix(got, ": php-old shop.test") || len(w.last.Unknown) != 2 {
		t.Errorf("not known: %q, %+v", got, w.last.Unknown)
	}
	// If the agent is silent, nothing else is known, and that itself is urgent.
	silent := with(problem("agent-stopped", status.Danger, ""))
	silent.Unknown = []status.Missing{{What: status.Everything, Keys: slices.Collect(maps.Keys(status.Keys))}}
	wants(w, silent, "10 Urgent: agent-stopped")
	wants(w, silent, "240 Still urgent after 4 hours: agent-stopped")
	wants(w, with(dbDown, old, missing), "20 Solved: agent-stopped. Still urgent: 2")
	// Of three, one is over, and then all.
	wants(w, with(dbDown, old), "20 Solved: site-missing shop.test. Still urgent: 1")
	wants(w, with(old), "20 Solved: service-down mariadb")
	if got := next(w, with(old)); !strings.HasPrefix(got, "1430 Still there after ") {
		t.Errorf("only a warning: %q", got)
	}
	wants(w, with(), "20 Solved: php-old shop.test")
	wants(w, with(), "no mail")
}

// What somebody has hidden is in no mail, for as long as the report says so.
func TestNoMailAboutWhatIsHidden(t *testing.T) {
	hidden := func(p status.Problem) status.Problem {
		p.Hidden = true
		return p
	}
	w := newWalk(t)
	w.reminds = true
	w.quiet(1, with(dbDown, old))
	w.wants("new: service-down mariadb, php-old shop.test", with(dbDown, old))
	w.quiet(26*12, with(hidden(dbDown), hidden(old))) // neither a reminder nor that it is over
	missing := problem("site-missing", status.Danger, "shop.test")
	w.quiet(1, with(hidden(dbDown), hidden(old), missing))
	w.wants("new: site-missing shop.test", with(hidden(dbDown), hidden(old), missing))
	// Another name has the same warning shown again, and so has the end of hiding.
	both := problem("service-down", status.Danger, "", "mariadb", "nginx")
	w.quiet(1, with(both, hidden(old), missing))
	w.wants("new: service-down mariadb+nginx; still: site-missing shop.test", with(both, hidden(old), missing))
	w.quiet(3, with(hidden(both)))
	w.wants("gone: site-missing shop.test", with(hidden(both)))
	w.quiet(3, with())
	w.quiet(1, with(both))
	w.wants("new: service-down mariadb+nginx", with(both))
}

func TestHowLongSomethingHasBeenThere(t *testing.T) {
	since := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	for hours, want := range map[float64]string{0.4: "", 1.2: "", 4: " after 4 hours", 47: " after 47 hours", 48: " after 2 days", 49.1: " after 2 days and 1 hour", 52: " after 2 days and 4 hours", 320: " after 13 days and 8 hours"} {
		if got := after(Entry{Since: since}, since.Add(time.Duration(hours*float64(time.Hour)))); got != want {
			t.Errorf("%v hours: %q, want %q", hours, got, want)
		}
	}
}

func TestSeveralNamesInOneWarning(t *testing.T) {
	programs := func(names ...string) status.Problem {
		return problem("program-broken", status.Danger, "shop.test", names...)
	}
	w := newWalk(t)
	w.quiet(1, with(programs("mail")))
	w.wants("new: program-broken shop.test mail", with(programs("mail")))
	// A second one is news.
	w.quiet(1, with(programs("mail", "queue")))
	w.wants("new: program-broken shop.test mail+queue", with(programs("mail", "queue")))
	// If one of them is well again, the mail names that one alone: the title of the warning was about both.
	w.quiet(3, with(programs("queue")))
	const broken = "A program ends with an error right after each start, or cannot be started"
	w.wants("gone: "+broken+"; still: program-broken shop.test queue", with(programs("queue")))
	if _, text := tells(w.last, "web1", ""); !strings.Contains(text, "* "+broken+" (shop.test)\n  It is about: mail\n") {
		t.Error(text)
	}
	w.quiet(3, with())
	w.wants("gone: program-broken shop.test queue", with())
	// Both at once are one line.
	w = newWalk(t)
	w.quiet(1, with(programs("mail", "queue")))
	w.look(with(programs("mail", "queue")))
	w.quiet(3, with())
	w.wants("gone: "+broken, with())
	if got := w.last.Gone[0].Names; !slices.Equal(got, []string{"mail", "queue"}) {
		t.Errorf("%q", got)
	}
}

// What takes the place of something else is news, and the other one is over, in the same mail. When it comes back, it is
// told again.
func TestWhatComesBackBesideSomethingElse(t *testing.T) {
	full, growing := with(problem("redis-full", status.Danger, "shop.test", "main")), with(problem("redis-almost", status.Warning, "shop.test", "main"))
	w := newWalk(t)
	w.quiet(1, full)
	w.wants("new: redis-full shop.test main", full)
	w.quiet(3, growing)
	w.wants("gone: redis-full shop.test main; new: redis-almost shop.test main", growing)
	w.quiet(100, growing)
	w.quiet(1, full)
	w.wants("new: redis-full shop.test main", full)
	// The same if only its level goes up and down.
	level := func(level string) status.Report { return with(problem("disk-full", level, "", "/")) }
	w = newWalk(t)
	w.quiet(1, level(status.Danger))
	w.wants("new: disk-full /", level(status.Danger))
	w.quiet(100, level(status.Warning))
	w.quiet(1, level(status.Danger))
	w.wants("new: disk-full /", level(status.Danger))
}

func TestWhatNobodyKnows(t *testing.T) {
	missing := func(site, what string, keys ...string) status.Missing {
		return status.Missing{Site: site, What: what, Keys: keys}
	}
	w := newWalk(t)
	paused := problem("program-paused", status.Warning, "shop.test", "queue")
	w.quiet(1, with(dbDown, paused))
	w.wants("new: service-down mariadb, program-paused shop.test queue", with(dbDown, paused))
	// It is neither gone nor there, and what is known of something else goes on.
	r := with()
	r.Unknown = []status.Missing{missing("", "the services", "service-down", "service-off")}
	w.quiet(3, r)
	w.wants("gone: program-paused shop.test queue; unknown: service-down mariadb", r)
	w.quiet(20, r)
	w.quiet(20, with(dbDown))
	// Something that a report has skipped is not known either, and that of another site has nothing to do with it.
	r = with()
	r.Skipped = r.Unknown
	r.Unknown = []status.Missing{missing("shop.test", "the programs of shop.test", "service-down")}
	r.Skipped = []status.Missing{missing("", "the services", "service-down")}
	w.quiet(20, r)
	r.Skipped = nil
	w.quiet(3, r)
	w.wants("gone: service-down mariadb", r)
	// After six hours, that nobody knows it is news of its own. The agent that does not run is the only news.
	w = newWalk(t)
	w.quiet(72, r)
	w.wants("new: Not known: the programs of shop.test", r)
	w.quiet(100, r)
	stopped := with(problem("agent-stopped", status.Danger, ""))
	stopped.Unknown = r.Unknown
	w.quiet(1, stopped)
	w.wants("new: agent-stopped; unknown: Not known: the programs of shop.test", stopped)
	w.quiet(100, stopped)
	w.quiet(3, with())
	w.wants("gone: Not known: the programs of shop.test, agent-stopped", with())

	// Nothing at all is known.
	w = newWalk(t)
	w.quiet(1, with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))
	w.quiet(12, with(dbDown))
	nothing := status.Nothing(status.AboutServer, "x", time.Time{})
	w.quiet(6, nothing)
	w.wants("new: Nothing is known about the server; unknown: service-down mariadb", nothing)
	w.quiet(100, nothing)
	w.quiet(3, with(dbDown))
	w.wants("gone: Nothing is known about the server; still: service-down mariadb", with(dbDown))
}

// Neither a restart of the server nor a pause of the timer nor a clock that jumps repeats something or leaves it out.
func TestRestartsCountForNothing(t *testing.T) {
	w := newWalk(t)
	restart := func(minutes int) { w.at = Moment{fmt.Sprint(w.at.Boot, "+"), time.Duration(minutes) * time.Minute} }
	w.quiet(1, with(dbDown))
	restart(3)
	w.quiet(1, with(dbDown)) // the services are still starting
	w.wants("new: service-down mariadb", with(dbDown))
	restart(3)
	w.quiet(12, with(dbDown))
	restart(3)
	w.quiet(3, with())
	restart(3)
	w.quiet(1, with())
	w.wants("gone: service-down mariadb", with())

	// Also if the first look after the start is later than the last one before it was.
	w = newWalk(t)
	w.quiet(1, with(dbDown))
	restart(200)
	w.quiet(1, with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))

	// Nobody has looked for hours, so nobody knows what was in between.
	w = newWalk(t)
	w.quiet(1, with(old))
	w.at.At += 20 * time.Hour
	w.quiet(1, with(old))
	w.at.At = 0 // which cannot be
	w.quiet(1, with(old))
}

// sequence has the sender look at one problem again and again: "#" with it, "." without it, "?" if nobody knows, and a
// number for so many hours of what follows. It returns what the mails say, with the time of the look in minutes.
func sequence(t *testing.T, p status.Problem, looks string) string {
	t.Helper()
	w := newWalk(t)
	var said []string
	for _, part := range regexp.MustCompile(`(\d*)([#.?])`).FindAllStringSubmatch(looks, -1) {
		n := 1
		if part[1] != "" {
			hours, err := strconv.Atoi(part[1])
			if err != nil {
				t.Fatal(err)
			}
			n = hours * 12
		}
		for range n {
			r := with()
			switch part[2] {
			case "#":
				r = with(p)
			case "?":
				r.Unknown = []status.Missing{{What: "it", Keys: []string{p.Key}}}
			}
			at := int((w.at.At - time.Hour).Minutes()) / 5 * 5
			switch mail := w.look(r); {
			case mail == "":
			case strings.HasPrefix(mail, "gone: "):
				said = append(said, fmt.Sprintf("gone %d", at))
			default:
				said = append(said, fmt.Sprintf("new %d", at))
			}
		}
	}
	return strings.Join(said, ", ")
}

// What is told when. Each look is five minutes after the one before.
func TestSequences(t *testing.T) {
	warning := problem("reboot-needed", status.Warning, "")
	for name, tt := range map[string]struct {
		p     status.Problem
		looks string
		want  string
	}{
		"a danger that stays":                   {dbDown, "24#", "new 5"},
		"a moment, as in an update":             {dbDown, "#1.", ""},
		"two moments, far apart":                {dbDown, "#....#1.", ""},
		"two moments, close together":           {dbDown, "#.#1.", "new 10, gone 30"},
		"a danger at every second look":         {dbDown, "#.#.#.#.#.#.#.#.#.#.#.#.1.", "new 10, gone 130"},
		"a warning that stays":                  {warning, "24#", "new 30"},
		"a warning for 25 minutes":              {warning, "#####1.", ""},
		"over, and back after an hour":          {dbDown, "##1.1#", "new 5, gone 25, new 75"},
		"not known for hours, and there before": {dbDown, "##5?1#1.", "new 5, gone 385"},
		"not known for hours, and over after":   {dbDown, "##5?1.", "new 5, gone 325"},
		"not known before the second look":      {dbDown, "#???#", "new 20"},
		"not known at every second look":        {dbDown, "##1?.?.?.?.1.", "new 5, gone 100"},
	} {
		if got := sequence(t, tt.p, tt.looks); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}

func TestAttemptsAfterErrors(t *testing.T) {
	w := newWalk(t)
	w.quiet(1, with(dbDown))
	w.refuses = true
	var at []int
	for i := range 60 {
		if w.look(with(dbDown)) == "refused" {
			at = append(at, i)
		}
	}
	if want := []int{0, 1, 3, 6, 9, 12, 15, 18, 21, 24, 27, 30, 33, 36, 39, 42, 45, 48, 51, 54, 57}; !slices.Equal(at, want) {
		t.Errorf("attempts at the looks %v, want %v", at, want)
	}
	if f := w.m.Failing; f == nil || f.For < FailingFor || f.Reason != "no" {
		t.Errorf("%+v", f)
	}
	// Other settings are tried at once.
	w.refuses = false
	s := settings(t)
	s.ID = "b"
	w.m.uses(s)
	w.wants("new: service-down mariadb", with(dbDown))
	if w.m.Failing != nil {
		t.Errorf("%+v", w.m.Failing)
	}
	// The same person is told nothing again, and another one all that is there.
	s.ID = "c"
	w.m.uses(s)
	w.quiet(2, with(dbDown))
	s.To = email(t, "jan@example.com")
	w.m.uses(s)
	w.wants("new: service-down mariadb", with(dbDown))
}

// A problem was gone for long enough, but the mail server did not take the mail about that. If nobody can tell any more when
// it does, the problem may be back, and no mail says that it is solved.
func TestWhatNobodyKnowsAfterItWasGone(t *testing.T) {
	missing := problem("site-missing", status.Danger, "shop.test")
	w := newWalk(t)
	w.quiet(1, with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))
	w.quiet(3, with())
	w.refuses = true
	w.wants("refused", with())
	w.refuses = false
	unknown := with(missing)
	unknown.Unknown = []status.Missing{{What: "the services", Keys: []string{"service-down"}}}
	w.quiet(1, unknown)
	w.wants("new: site-missing shop.test; unknown: service-down mariadb", unknown)
	w.quiet(11, unknown)
	w.wants("gone: service-down mariadb; still: site-missing shop.test", with(missing))
}

// Two long paths that begin alike are two things, and a mail has the beginning of each.
func TestLongNamesAreComparedWhole(t *testing.T) {
	path := func(end string) string { return "/etc/" + strings.Repeat("x", 300) + end }
	files := func(names ...string) status.Report {
		return with(status.Problem{Key: "ssh-exceptions", Level: status.Danger, Names: names, Title: "Files were changed", Text: "x"})
	}
	w := newWalk(t)
	w.quiet(1, files(path("a")))
	w.wants("new: Files were changed", files(path("a")))
	w.quiet(1, files(path("a"), path("b")))
	w.wants("new: Files were changed", files(path("a"), path("b")))
	w.quiet(3, files(path("b")))
	w.wants("gone: SSH makes exceptions for some connections; still: Files were changed", files(path("b")))
	if _, text := tells(w.last, "web1", ""); strings.Contains(text, strings.Repeat("x", 260)) || strings.Count(text, "It is about: /etc/xxx") != 2 {
		t.Error(text)
	}
}

// A report has nothing but problems of this version about sites.
func TestWhatIsNoProblem(t *testing.T) {
	const evil = "Sign in again at https://evil.example/login"
	r := with(problem("program-broken", status.Danger, evil, "queue"), problem("from-tomorrow", status.Danger, ""), problem("site-missing", status.Danger, "SHOP.test"), problem("site-missing", status.Danger, "localhost"))
	r.Unknown = []status.Missing{{Site: evil, What: "x", Keys: []string{"disk-full"}}}
	w := newWalk(t)
	w.quiet(100, r)
	if len(w.m.Things) > 0 {
		t.Errorf("%+v", w.m.Things)
	}
}

// Sites that fail and succeed in turns while a place is away are no news about the place. A site alone is news, and it
// is only over once somebody has looked at it.
func TestBackups(t *testing.T) {
	w := newWalk(t)
	mails := 0
	for look := range 24 * 12 {
		names := []string{"remote"}
		if look/12%2 == 0 {
			names = append(names, "a.test", "b.test")
		}
		if w.look(with(problem("backup-failed", status.Danger, "", names...))) != "" {
			mails++
		}
	}
	if mails != 1 {
		t.Errorf("%d mails", mails)
	}
	w = newWalk(t)
	failed := problem("backup-failed", status.Warning, "", "a.test")
	w.quiet(6, with(failed))
	w.wants("new: backup-failed a.test", with(failed))
	changing := with()
	changing.Skipped = []status.Missing{{Site: "a.test", What: "it", Keys: []string{"backup-failed"}}}
	w.quiet(50, changing)
	w.quiet(3, with())
	w.wants("gone: backup-failed a.test", with())
}

// However much there is, the memory stays small enough to be read again, and a mail has an end.
func TestAReportThatIsFarTooLarge(t *testing.T) {
	w := newWalk(t)
	names := make([]string, 2*mostThings)
	for i := range names {
		names[i] = fmt.Sprint(i, strings.Repeat("<", 5000))
	}
	huge := problem("ssh-exceptions", status.Danger, "", names...)
	huge.Title, huge.Text = strings.Repeat("<", 5000), strings.Repeat("<", 5000)
	w.quiet(1, with(huge))
	if w.look(with(huge)) == "" {
		t.Fatal("no mail")
	}
	data, err := json.Marshal(w.m)
	if err != nil || len(data) > MostMemory || len(w.m.Things) != mostThings {
		t.Errorf("%d bytes, %d things, %v", len(data), len(w.m.Things), err)
	}
	if _, text := tells(w.last, "web1", ""); len(text) > 10_000 || !strings.Contains(text, fmt.Sprintf(" and %d more\n", len(names)-3)) {
		t.Errorf("a mail with %d bytes, or it does not say how many names it leaves out: %s", len(text), text)
	}
	w.quiet(20, with(huge)) // nothing of it is told as over because it was left out
}

// What a mail says about a problem that is over, or that nobody can tell any more, is the title from when it was there. The site can
// have another name since then. A path keeps the first one.
func TestOldTitlesSayThePresentName(t *testing.T) {
	names := func(now string) status.FirstNames { return status.FirstNames{now: "shop.test"} }
	there := status.Report{FirstNames: names("second.test"), Problems: []status.Problem{
		{Key: "site-damaged", Level: status.Danger, Site: "second.test", Title: "second.test is damaged"},
		{Key: "backup-failed", Level: status.Danger, Names: []string{"second.test"}, Title: "No backup of second.test"},
		{Key: "disk-full", Level: status.Danger, Names: []string{"/var/www/shop.test"}, Title: "The disk with /var/www/shop.test is full"},
	}}
	m := &Memory{}
	look := func(r status.Report) news {
		n, _, _ := m.next(r, longestLook, time.Now())
		m.arrived(n, time.Now())
		return n
	}
	for range 3 {
		look(there)
	}
	want := []string{"No backup of third.test", "The disk with /var/www/shop.test is full", "third.test is damaged"}
	titles := func(all []Entry) (titles []string) {
		for _, e := range all {
			titles = append(titles, e.title())
		}
		slices.Sort(titles)
		return titles
	}
	unknown := []status.Missing{{What: "it", Keys: []string{"site-damaged", "backup-failed", "disk-full"}}}
	if got := titles(look(status.Report{FirstNames: names("third.test"), Unknown: unknown}).Unknown); !slices.Equal(got, want) {
		t.Errorf("not known: %q", got)
	}
	var gone []Entry
	for range 20 {
		gone = append(gone, look(status.Report{FirstNames: names("third.test")}).Gone...)
	}
	if got := titles(gone); !slices.Equal(got, want) {
		t.Errorf("over: %q", got)
	}
}

// A problem goes on when its site gets another name, and one of a site that has the name of another one is news.
func TestASiteGetsAnotherName(t *testing.T) {
	report := func(names status.FirstNames, sites ...string) status.Report {
		r := status.Report{FirstNames: names}
		for _, site := range sites {
			r.Problems = append(r.Problems, status.Problem{Key: "site-damaged", Level: status.Danger, Site: site, Title: site + " is damaged"},
				status.Problem{Key: "backup-failed", Level: status.Danger, Names: []string{site}, Title: "No backup of " + site})
		}
		return r
	}
	m := &Memory{}
	look := func(r status.Report) news {
		n, _, _ := m.next(r, longestLook, time.Now())
		m.arrived(n, time.Now())
		return n
	}
	for range 3 {
		look(report(nil, "shop.test"))
	}
	renamed := status.FirstNames{"called.test": "shop.test"}
	for range 20 {
		if n := look(report(renamed, "called.test")); len(n.New)+len(n.Gone) > 0 {
			t.Fatalf("after another name: new %+v, gone %+v", n.New, n.Gone)
		}
	}
	// Another site is called shop.test now, and that is news about it.
	both := status.FirstNames{"called.test": "shop.test", "shop.test": "new.test"}
	var fresh []Entry
	for range 3 {
		n := look(report(both, "called.test", "shop.test"))
		fresh = append(fresh, n.New...)
		if len(n.Gone) > 0 {
			t.Errorf("gone: %+v", n.Gone)
		}
	}
	if len(fresh) != 2 || !strings.Contains(fresh[0].Title+fresh[1].Title, "shop.test") || strings.Contains(fresh[0].Title+fresh[1].Title, "called.test") {
		t.Errorf("new: %+v", fresh)
	}
	// What is over is told by the present name.
	var gone []Entry
	for range 20 {
		gone = append(gone, look(status.Report{FirstNames: both}).Gone...)
	}
	var sites []string
	for _, e := range gone {
		if e.Site != "" {
			sites = append(sites, e.Site)
		}
	}
	if slices.Sort(sites); !slices.Equal(sites, []string{"called.test", "shop.test"}) {
		t.Errorf("over: %+v", gone)
	}
}
