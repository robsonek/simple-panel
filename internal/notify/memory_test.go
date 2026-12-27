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

// walk goes from look to look, five minutes each, with a mail server that takes everything.
type walk struct {
	t       *testing.T
	m       *Memory
	at      Moment
	refuses bool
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
	w.m.looks(r, w.m.passes(w.at))
	w.at.At += 5*time.Minute + 2*time.Second
	n, due := w.m.newsOf(r)
	if !due || w.m.waits() {
		return ""
	}
	w.last = n
	w.m.begins(n, "id")
	if w.refuses {
		w.m.fails("no", time.Time{})
		return "refused"
	}
	w.m.arrived(n, time.Time{})
	return titles(n)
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
	// A moment, as while an update restarts a service.
	w.wants("", with(dbDown))
	w.quiet(4, with())
	// For five minutes.
	w.wants("", with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))
	w.quiet(300, with(dbDown))
	// It is well for a moment, and then for good.
	w.quiet(2, with())
	w.quiet(3, with(dbDown))
	w.quiet(3, with())
	w.wants("gone: service-down mariadb", with())
	w.quiet(3, with())
	// It comes back, which is news.
	w.wants("", with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))

	// A warning takes half an hour, unless it goes along with something else.
	w = newWalk(t)
	w.quiet(6, with(old))
	w.wants("new: php-old shop.test", with(old))
	w = newWalk(t)
	w.quiet(2, with(old))
	w.wants("", with(dbDown, old))
	w.wants("new: service-down mariadb, php-old shop.test", with(dbDown, old))
	w = newWalk(t)
	w.wants("", with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown, old)) // it was only seen once
	w.quiet(5, with(dbDown, old))
	w.wants("new: php-old shop.test; still: service-down mariadb", with(dbDown, old))

	// A warning that becomes a danger is told again, and the other way round is not.
	full := func(level string) status.Problem { return problem("disk-full", level, "", "/") }
	w = newWalk(t)
	w.quiet(6, with(full(status.Warning)))
	w.wants("new: disk-full /", with(full(status.Warning)))
	w.wants("", with(full(status.Danger)))
	w.wants("new: disk-full /", with(full(status.Danger)))
	w.quiet(20, with(full(status.Warning)))
	w.quiet(20, with(full(status.Danger)))
}

func TestSeveralNamesInOneWarning(t *testing.T) {
	programs := func(names ...string) status.Problem {
		return problem("program-broken", status.Danger, "shop.test", names...)
	}
	w := newWalk(t)
	w.quiet(1, with(programs("mail")))
	w.wants("new: program-broken shop.test mail", with(programs("mail")))
	// A second one is news, and a third one of another site.
	other := problem("program-broken", status.Danger, "blog.test", "mail")
	w.quiet(1, with(programs("mail", "queue"), other))
	w.wants("new: program-broken shop.test mail+queue, program-broken blog.test mail", with(programs("mail", "queue"), other))
	// If one of them is well again, nobody has to know, because the other one is not.
	w.quiet(10, with(programs("queue"), other))
	w.quiet(3, with(other))
	w.wants("gone: program-broken shop.test queue; still: program-broken blog.test mail", with(other))
	// Both of a warning end one after the other: they are told together, once.
	w = newWalk(t)
	w.quiet(1, with(programs("mail", "queue")))
	w.wants("new: program-broken shop.test mail+queue", with(programs("mail", "queue")))
	w.quiet(2, with(programs("queue")))
	w.quiet(3, with())
	w.wants("gone: program-broken shop.test queue", with())
	w.quiet(10, with())
	if slices.ContainsFunc(w.m.Things, func(t thing) bool { return t.Told != "" || !t.Over }) {
		t.Errorf("it remembers %+v", w.m.Things)
	}

	// What becomes something else is not over.
	w = newWalk(t)
	failed, stale := problem("backup-failed", status.Danger, "", "local"), problem("backup-old", status.Danger, "", "local")
	w.quiet(1, with(failed))
	w.wants("new: backup-failed local", with(failed))
	w.quiet(1, with(stale))
	w.wants("new: backup-old local", with(stale))
	w.quiet(10, with(stale))
	w.quiet(3, with())
	w.wants("gone: backup-old local", with())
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
	// Another site has nothing to do with it.
	r.Unknown = []status.Missing{missing("shop.test", "the programs of shop.test", "service-down")}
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

	// While the agent does not run, hardly anything is known, and that is one thing and not twenty.
	w = newWalk(t)
	stopped.Unknown = []status.Missing{missing("", "the disks", "disk-full"), missing("", "the services", "service-down")}
	w.quiet(1, stopped)
	w.wants("new: agent-stopped", stopped)
	w.quiet(100, stopped)
	// That no mail goes out is for the dashboard. It is no news for a mail once one does.
	w = newWalk(t)
	w.quiet(50, with(problem(KeyFailed, status.Danger, ""), problem(KeyStopped, status.Danger, "")))

	// No report at all: that is news after half an hour, and says nothing about what was there.
	w = newWalk(t)
	w.quiet(1, with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))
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
	w.quiet(5, with(dbDown))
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
			case w.last.New[0].Often:
				said = append(said, fmt.Sprintf("often %d", at))
			default:
				said = append(said, fmt.Sprintf("new %d", at))
			}
		}
	}
	return strings.Join(said, ", ")
}

// The table of the design: what is told when. Each look is five minutes after the one before.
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
		"a danger at every third look":          {dbDown, "#..#..#..#..#..1.", "new 15, gone 80"},
		"a warning that stays":                  {warning, "24#", "new 30"},
		"a warning for 25 minutes":              {warning, "#####1.", ""},
		"a warning at every second look":        {warning, "#.#.#.#.#.#.#.#.#.#.#.#.1.", "new 60, gone 130"},
		"a warning at two of three looks":       {warning, "##.##.##.##.##.##.1.", "new 45, gone 100"},
		"over, and back after an hour":          {dbDown, "##1.1#", "new 5, gone 25, new 75"},
		"back a third time":                     {dbDown, "##1.##1.##1.##1.12.", "new 5, gone 25, new 75, gone 95, often 145, gone 580"},
		"it comes and goes every hour":          {dbDown, "##1.##1.##1.##1.##1.##1.##1.##1.##1.", "new 5, gone 25, new 75, gone 95, often 145"},
		"back a day after it was over":          {dbDown, "##1.##1.##25.1#", "new 5, gone 25, new 75, gone 95, often 145, gone 510, new 1665"},
		"not known for hours, and there before": {dbDown, "##5?1#1.", "new 5, gone 385"},
		"not known for hours, and over after":   {dbDown, "##5?1.", "new 5, gone 325"},
		"not known before the second look":      {dbDown, "#???#", "new 20"},
		"not known at every second look":        {dbDown, "##.?.?.?.1.", "new 5, gone 40"},
	} {
		if got := sequence(t, tt.p, tt.looks); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}

// A level that goes up and down is a danger if it is one again and again.
func TestADangerNowAndThen(t *testing.T) {
	full := func(level string) status.Report { return with(problem("disk-full", level, "", "/")) }
	w := newWalk(t)
	w.quiet(1, full(status.Warning))
	w.quiet(1, full(status.Danger))
	w.quiet(1, full(status.Warning))
	w.wants("new: disk-full /", full(status.Danger))
	w.quiet(50, full(status.Warning))
	w.quiet(50, full(status.Danger))
}

// backup is the warning about places and sites whose backup has failed.
func backup(level string, names ...string) status.Problem {
	return problem(keyBackup, level, "", names...)
}

// attack is what sites bring about at a look.
type attack func(look int) []status.Problem

// Whatever a site does, or several together: a danger about the server, and one about a site that has nothing to do with
// it, is in a mail within ten minutes, at whatever time it comes, and what sites bring about makes few mails.
func TestSitesCannotKeepADangerFromTheOwner(t *testing.T) {
	redis := func(site string, n int) status.Problem {
		return problem("redis-full", status.Danger, site, fmt.Sprint(n))
	}
	each := func(sites, period int) attack { // all of them at the same time
		return func(look int) (all []status.Problem) {
			for n := range sites {
				if look%period < 2 {
					all = append(all, redis(fmt.Sprintf("evil%d.test", n), 0))
				}
			}
			return all
		}
	}
	for name, tt := range map[string]struct {
		brings attack
		most   int // mails within a day
	}{
		// The one of the review: three instances that take turns.
		"instances that take turns": {func(look int) []status.Problem { return []status.Problem{redis("evil.test", look/2%3)} }, 7},
		"as fast as it goes": {func(look int) (all []status.Problem) {
			for n := range 30 {
				if (look+n)%6 < 2 {
					all = append(all, redis("evil.test", n))
				}
			}
			return all
		}, 7},
		"warnings and dangers": {func(look int) (all []status.Problem) {
			if look%14 < 8 {
				all = append(all, problem("program-paused", status.Warning, "evil.test", fmt.Sprint(look/14%5)))
			}
			if look%7 < 2 {
				all = append(all, redis("evil.test", look/7%4))
			}
			return all
		}, 7},
		"ten sites together": {each(10, 7), 20},
		"ten sites one after the other": {func(look int) []status.Problem {
			return []status.Problem{redis(fmt.Sprintf("evil%d.test", look/3%10), look/30)}
		}, 70},
		// A site drops its database and makes it again, or fills what it may use: all of them are in one warning, without
		// a site of its own.
		"a backup that fails and does not": {func(look int) []status.Problem {
			if look%10 < 6 {
				return []status.Problem{backup(status.Danger, "evil.test")}
			}
			return nil
		}, 7},
		"backups of ten sites that take turns": {func(look int) []status.Problem {
			return []status.Problem{backup(status.Danger, fmt.Sprintf("evil%d.test", look/3%10)), backup(status.Warning, fmt.Sprintf("evil%d.test", (look/3+5)%10))}
		}, 70},
		"backups and all the rest": {func(look int) (all []status.Problem) {
			if look%12 < 8 {
				all = append(all, backup(status.Warning, "evil.test"))
			}
			if look%7 < 2 {
				all = append(all, redis("evil.test", look/7%4))
			}
			return all
		}, 7},
		"nobody": {func(int) []status.Problem { return nil }, 0},
	} {
		for _, target := range []status.Problem{dbDown, problem("program-broken", status.Danger, "shop.test", "queue"), problem("site-missing", status.Danger, "shop.test"), backup(status.Danger, "remote"), backup(status.Danger, "shop.test")} {
			ofServer := (&thing{Key: target.Key, Site: target.Site, Name: namesOf(target)[0]}).site() == ""
			for _, at := range []int{3, 40, 41, 100, 287} {
				w := newWalk(t)
				mails := 0
				for look := range at {
					if w.look(with(tt.brings(look)...)) != "" {
						mails++
					}
				}
				if at == 287 && mails > tt.most {
					t.Errorf("%s: %d mails within a day", name, mails)
				}
				told := ""
				for look := range 2 {
					told += w.look(with(append(tt.brings(at+look), target)...)) + "; "
				}
				if !strings.Contains(told, target.Title) {
					t.Errorf("%s: %s after %d looks is in no mail: %q", name, target.Title, at, told)
				}
				if first := w.last.New; len(first) > 0 && ofServer && first[0].Title != target.Title {
					t.Errorf("%s: the mail begins with %q", name, first[0].Title)
				}
			}
		}
	}
}

// Warnings of sites leave some mails for those of the server, and a hundred mails keep no danger of the server back.
func TestWhatIsLeftForTheServer(t *testing.T) {
	w := newWalk(t)
	mails := 0
	for look := range 280 {
		// Every 35 minutes, another one of ten sites has something new.
		if w.look(with(problem("program-paused", status.Warning, fmt.Sprintf("evil%d.test", look/8%10), fmt.Sprint(look/80)))) != "" {
			mails++
		}
	}
	if mails > mostForSites+10 { // the first one about each is free
		t.Errorf("%d mails because of sites", mails)
	}
	warning := problem("reboot-needed", status.Warning, "")
	w.quiet(6, with(warning))
	if got := w.look(with(warning)); !strings.Contains(got, "new: reboot-needed") {
		t.Errorf("a warning about the server: %q", got)
	}

	// Dangers of sites that are taken over together, as in the review: each has its own mails, and they cost nobody
	// else any. A warning about the server or about another site comes in its usual time.
	redis := func(look, sites int) status.Problem {
		return problem("redis-full", status.Danger, fmt.Sprintf("evil%d.test", look/3%sites), fmt.Sprint(look/3/sites%3))
	}
	noBackup := func(look, sites int) status.Problem {
		return backup(status.Danger, fmt.Sprintf("evil%d.test", look/5%sites))
	}
	for what, evil := range map[string]func(look, sites int) status.Problem{"Redis": redis, "backups": noBackup} {
		for _, sites := range []int{2, 3, 4, 10} {
			for _, warning := range []status.Problem{problem("disk-full", status.Warning, "", "/"), old, backup(status.Warning, "shop.test")} {
				w = newWalk(t)
				mails := 0
				for look := range 150 {
					if w.look(with(evil(look, sites))) != "" {
						mails++
					}
				}
				if mails < 2*sites {
					t.Fatalf("%s: %d sites make %d mails, so this proves nothing", what, sites, mails)
				}
				told := ""
				for look := range 7 {
					told += w.look(with(evil(150+look, sites), warning))
				}
				if !strings.Contains(told, warning.Title) {
					t.Errorf("%s: %d sites: %s waits: %q; %+v", what, sites, warning.Title, told, w.m.Sent)
				}
			}
		}
	}

	w = newWalk(t)
	w.m.Sent = make([]Sent, mostEver)
	shop := problem("program-broken", status.Danger, "shop.test", "queue")
	w.quiet(1, with(shop))
	w.quiet(1, with(shop)) // this many mails would end those of any provider
	w.quiet(1, with(shop, dbDown))
	w.wants("new: service-down mariadb, program-broken shop.test queue", with(shop, dbDown))
}

// However much there is, warnings and what is over wait, and nothing is lost.
func TestTheLimitOfADay(t *testing.T) {
	w := newWalk(t)
	looks := 0
	for ; !w.m.Limited(); looks++ {
		if looks > 2000 {
			t.Fatal("there is no limit")
		}
		// One warning after the other, each about something else of the server.
		w.look(with(problem("updates-held", status.Warning, "", fmt.Sprint(looks/8))))
	}
	started := w.at.At
	if started > 24*time.Hour {
		t.Fatalf("after %s", started)
	}
	clock := problem("clock", status.Warning, "")
	w.quiet(8, with(clock))
	w.quiet(1, with(clock, dbDown))
	if got := w.look(with(clock, dbDown)); !strings.Contains(got, "new: service-down mariadb, clock") {
		t.Errorf("a danger, and what goes along: %q", got)
	}
	later := problem("reboot-needed", status.Warning, "")
	for w.look(with(clock, dbDown, later)) == "" {
		if w.at.At-started > 30*time.Hour {
			t.Fatal("what waits is lost")
		}
	}
	if len(w.last.New) != 1 || w.last.New[0].Title != later.Title {
		t.Errorf("%+v", w.last)
	}
}

// A server that breaks apart, or a panel that somebody has taken over, has another danger at each look. The mails are
// collected then, and none of the dangers is left out, not even one that is over again by the next mail.
func TestDangersWithoutAnEnd(t *testing.T) {
	w := newWalk(t)
	told, first := map[string]bool{}, map[string]int{}
	var at []int
	const looks = 280
	for look := range looks {
		var problems []status.Problem
		for n := max(0, look-2); n <= look; n++ { // each of them for three looks
			problems = append(problems, problem("service-down", status.Danger, "", fmt.Sprint(n)))
		}
		if w.look(with(problems...)) == "" {
			continue
		}
		at = append(at, look)
		for _, e := range w.last.New {
			if !told[e.Title] {
				told[e.Title], first[e.Title] = true, look
			}
		}
	}
	if len(at) < mostAtOnce || len(at) > mostAtOnce+looks/6+1 {
		t.Errorf("%d mails, at the looks %v", len(at), at)
	}
	for n := range looks - 12 {
		title := fmt.Sprint("service-down ", n)
		if !told[title] || first[title]-n > 7 {
			t.Errorf("%s began at look %d and was told at look %d, %v", title, n, first[title], told[title])
		}
	}
	_, text := tells(news{New: []Entry{{Urgent: true, Title: "MariaDB does not run", Past: true}}}, "web1", "", false)
	if !strings.Contains(text, "* Urgent: MariaDB does not run, and is over again\n") {
		t.Errorf("%s", text)
	}
}

// A danger that could not be sent while it was there is told once somebody takes the mail.
func TestADangerWhileNobodyTakesMails(t *testing.T) {
	w := newWalk(t)
	w.quiet(1, with(dbDown))
	w.refuses = true
	w.wants("refused", with(dbDown))
	w.refuses = false
	for range 20 {
		if got := w.look(with()); got != "" {
			if got != "new: service-down mariadb" || !w.last.New[0].Past {
				t.Errorf("%q, %+v", got, w.last)
			}
			w.quiet(20, with())
			return
		}
	}
	t.Error("nobody is told of it")
}

// The mail says why the next one may not come, and that something comes and goes.
func TestWhatIsSaidAboutTheLimits(t *testing.T) {
	w := newWalk(t)
	var texts []string
	for look := range 100 {
		var r status.Report
		if look%14 < 7 {
			r = with(problem("program-paused", status.Warning, "evil.test", fmt.Sprint(look/14)))
		}
		if w.look(r) != "" {
			_, text := tells(w.last, "web1", "", false)
			texts = append(texts, text)
		}
	}
	if len(texts) != mostForSite || !strings.Contains(texts[3], "Because of evil.test, 4 mails went out within a day.") || strings.Contains(texts[2], "Because of") {
		t.Errorf("%d mails: %q", len(texts), texts)
	}
	w = newWalk(t)
	for look := range 40 {
		var r status.Report
		if look%8 < 2 {
			r = with(dbDown)
		}
		w.look(r)
	}
	_, text := tells(w.last, "web1", "", false)
	if !strings.Contains(text, "* Urgent: service-down mariadb, and comes and goes") || !strings.Contains(text, "stayed away for 6 hours") {
		t.Errorf("%s", text)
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
	if want := []int{0, 1, 3, 7, 14, 26, 38, 50}; !slices.Equal(at, want) {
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

// A mail that may have arrived goes out again with its ID, unless there is other news by then.
func TestTheIDOfAMail(t *testing.T) {
	m := &Memory{To: "x"}
	one := news{told: []*thing{{Key: "a"}, {Key: "b"}}}
	if m.begins(one, "1") != "1" || m.begins(news{told: []*thing{{Key: "b"}, {Key: "a"}}}, "2") != "1" {
		t.Error("the same news has another ID")
	}
	if m.begins(news{gone: one.told}, "3") != "3" {
		t.Error("other news has the same ID")
	}
	m.arrived(one, time.Time{})
	if m.begins(one, "4") != "4" {
		t.Error("the next mail has the ID of the last one")
	}
}

// Each problem that turns into another one is one that there is.
func TestTurnsInto(t *testing.T) {
	if status.Keys[KeyFailed] == "" || status.Keys[KeyStopped] == "" {
		t.Error("the keys that no mail is about have another name")
	}
	for _, from := range slices.Sorted(maps.Keys(turnsInto)) {
		for _, key := range append(turnsInto[from], from) {
			if status.Keys[key] == "" {
				t.Errorf("there is no key %q", key)
			}
		}
	}
}

// However many names a problem has, the memory stays small.
func TestAProblemWithManyNames(t *testing.T) {
	var names []string
	for i := range 5000 {
		names = append(names, fmt.Sprint(i))
	}
	w := newWalk(t)
	w.quiet(1, with(problem("files-changed", status.Danger, "", names...)))
	if w.look(with(problem("files-changed", status.Danger, "", names...))) == "" || len(w.m.Things) != mostNames {
		t.Errorf("it remembers %d things", len(w.m.Things))
	}
	w.quiet(20, with(problem("files-changed", status.Danger, "", names...)))
}

// Whoever has taken over the panel can make the report as large as he likes. The memory stays small enough for the agent,
// which reads it, and a look ends soon.
func TestAReportThatIsFarTooLarge(t *testing.T) {
	var problems []status.Problem
	for i := range 600 {
		var names []string
		for j := range 50 {
			names = append(names, fmt.Sprint(i, " ", j, strings.Repeat("ż", 1000)))
		}
		problems = append(problems, status.Problem{Key: "disk-full", Site: strings.Repeat("s", 1000) + fmt.Sprint(i), Level: status.Danger, Names: names, Title: strings.Repeat("t", 1000)})
	}
	w := newWalk(t)
	w.look(with(problems...))
	w.look(with(problems...))
	data, err := json.Marshal(w.m)
	if err != nil || len(data) > 16<<20 || len(w.m.Things) != mostThings {
		t.Errorf("%d bytes, %d things, %v", len(data), len(w.m.Things), err)
	}
}

// The backup of a site by its name.
func TestBackupsOfSites(t *testing.T) {
	w := newWalk(t)
	w.quiet(6, with(backup(status.Warning, "a.test")))
	w.wants("new: backup-failed a.test", with(backup(status.Warning, "a.test")))
	// A second one is news. After two days without any, it is urgent, which is told once more.
	both := with(backup(status.Warning, "a.test", "b.test"))
	w.quiet(6, both)
	w.wants("new: backup-failed a.test+b.test", both)
	worse := with(backup(status.Danger, "a.test"), backup(status.Warning, "b.test"))
	w.quiet(1, worse)
	w.wants("new: backup-failed a.test; still: backup-failed b.test", worse)
	// Nobody reaches the place. That is news about the place, and neither site is well again.
	down := with(backup(status.Danger, "remote", "a.test", "b.test"))
	w.quiet(1, down)
	w.wants("new: backup-failed remote+a.test+b.test", down)
	w.quiet(20, down)
	old := problem("backup-old", status.Danger, "", "remote", "a.test", "b.test")
	w.quiet(1, with(old))
	w.wants("new: backup-old remote+a.test+b.test", with(old))
	w.quiet(20, with(old))
	w.quiet(3, with(backup(status.Warning, "a.test")))
	if got := w.look(with(backup(status.Warning, "a.test"))); !strings.Contains(got, "gone: backup-old remote+a.test+b.test") {
		t.Errorf("the place is back: %q", got)
	}

	// The place is back, and one of its sites has failed for a reason of its own. The other one is not told apart.
	w = newWalk(t)
	down = with(backup(status.Danger, "remote", "a.test", "b.test"))
	w.quiet(1, down)
	w.wants("new: backup-failed remote+a.test+b.test", down)
	left := with(backup(status.Warning, "a.test"))
	w.quiet(3, left)
	w.wants("gone: backup-failed remote+a.test+b.test; still: backup-failed a.test", left)
	w.quiet(20, left)
	// A site that fails here, and then nobody reaches the other place either.
	w = newWalk(t)
	w.quiet(6, left)
	w.wants("new: backup-failed a.test", left)
	away := with(backup(status.Danger, "remote"), backup(status.Warning, "a.test"))
	w.quiet(1, away)
	w.wants("new: backup-failed remote; still: backup-failed a.test", away)
	w.quiet(3, left)
	w.wants("gone: backup-failed remote; still: backup-failed a.test", left)

	// Its files are gone, which says more, so the report does not have its backup any more. That is not solved by it.
	w = newWalk(t)
	w.quiet(6, with(backup(status.Warning, "a.test")))
	w.wants("new: backup-failed a.test", with(backup(status.Warning, "a.test")))
	damaged := problem("site-damaged", status.Danger, "a.test")
	report := with(damaged)
	report.Skipped = []status.Missing{{Site: "a.test", What: "the backup of a.test", Keys: []string{keyBackup}}}
	w.quiet(1, report)
	w.wants("new: site-damaged a.test; unknown: backup-failed a.test", report)
	w.quiet(10, report)
	w.quiet(3, with(backup(status.Warning, "a.test")))
	w.wants("gone: site-damaged a.test; still: backup-failed a.test", with(backup(status.Warning, "a.test")))
	w.quiet(3, with())
	w.wants("gone: backup-failed a.test", with())
	if status.Keys[keyBackup] == "" {
		t.Errorf("there is no key %q", keyBackup)
	}
}

// However much trouble sites have, what is urgent for the server always finds room in the memory, and then what is
// urgent for the others.
func TestThereIsAlwaysRoomForTheServer(t *testing.T) {
	broken := func(sites, programs int) (all []status.Problem) {
		for i := range sites {
			var names []string
			for j := range programs {
				names = append(names, fmt.Sprint("p", j))
			}
			all = append(all, problem("program-broken", status.Danger, fmt.Sprintf("s%03d.test", i), names...))
		}
		return all
	}
	told := func(w *walk, key, site string) bool {
		return slices.ContainsFunc(w.m.Things, func(t thing) bool { return t.Key == key && t.Site == site && t.Told != "" })
	}
	w := newWalk(t)
	all := broken(100, 10)
	for range 20 {
		w.look(with(all...))
	}
	if len(w.m.Things) != mostThings || !told(w, "program-broken", "s000.test") {
		t.Fatalf("%d things", len(w.m.Things))
	}
	// Whether the report has it before them or behind them.
	w.quiet(1, with(append(slices.Clone(all), dbDown)...))
	if got := w.look(with(append(slices.Clone(all), dbDown)...)); !strings.HasPrefix(got, "new: service-down mariadb") {
		t.Fatalf("%q", got)
	}
	// It has taken the place of one program, which comes and goes in no mail because of that.
	w.quiet(50, with(append(slices.Clone(all), dbDown)...))
	w.quiet(3, with(all...))
	if got := w.look(with(all...)); !strings.HasPrefix(got, "gone: service-down mariadb") {
		t.Fatalf("%q", got)
	}

	// Another site finds room as well, at the expense of those that have more.
	other := problem("site-damaged", status.Danger, "zz.test")
	w.quiet(1, with(append(slices.Clone(all), other)...))
	if got := w.look(with(append(slices.Clone(all), other)...)); !strings.HasPrefix(got, "new: site-damaged zz.test") {
		t.Fatalf("%q", got)
	}

	// One site that has everything keeps nobody out, and its own warnings make room for what is urgent there.
	w = newWalk(t)
	var one []status.Problem
	for i := range mostProblems {
		one = append(one, problem("program-paused", status.Warning, "bad.test", fmt.Sprint("a", i), fmt.Sprint("b", i), fmt.Sprint("c", i)))
	}
	for range 10 {
		w.look(with(one...))
	}
	small := []status.Problem{old, other, dbDown, problem("site-damaged", status.Danger, "bad.test")}
	w.quiet(1, with(append(slices.Clone(one), small...)...))
	if got := w.look(with(append(slices.Clone(one), small...)...)); !strings.HasPrefix(got, "new: service-down mariadb") || !told(w, "site-damaged", "zz.test") || !told(w, "site-damaged", "bad.test") {
		t.Fatalf("%q", got)
	}
	for range 8 {
		w.look(with(append(slices.Clone(one), small...)...))
	}
	if !told(w, "php-old", "shop.test") {
		t.Error("a warning of another site is not told")
	}
}

// Those that find no room must not push each other out in turn, or none of them would be there for long enough.
func TestWhatFindsNoRoomDoesNotPushOthersOut(t *testing.T) {
	var all []status.Problem
	for i := range 60 {
		var names []string
		for j := range mostNames {
			names = append(names, fmt.Sprint(j))
		}
		all = append(all, problem("program-broken", status.Danger, fmt.Sprintf("s%02d.test", i), names...))
	}
	w := newWalk(t)
	w.look(with(all...))
	w.look(with(all...))
	ids := func() map[[3]string]bool {
		all := map[[3]string]bool{}
		for _, t := range w.m.Things {
			all[t.id()] = true
		}
		return all
	}
	before := ids()
	for range 60 {
		w.look(with(all...))
		if after := ids(); !maps.Equal(before, after) {
			t.Fatal("others are there after another look")
		}
	}
	sites := map[string]int{}
	for id := range before {
		sites[id[1]]++
	}
	for site, n := range sites {
		if n < mostThings/60-1 || n > mostThings/60+2 {
			t.Errorf("%d of %s", n, site)
		}
	}
	if len(sites) != 60 {
		t.Errorf("%d sites", len(sites))
	}
	for _, thing := range w.m.Things {
		if thing.Danger < time.Hour {
			t.Fatalf("%+v", thing)
		}
	}
}

// What a report leaves out is not solved, whether it says so or has more than is taken in.
func TestWhatIsLeftOutIsNotSolved(t *testing.T) {
	broken := problem("program-broken", status.Danger, "shop.test", "queue")
	changing := with()
	changing.Skipped = []status.Missing{{Site: "shop.test", What: "shop.test", Reason: "It is being changed right now.", Keys: []string{"program-broken"}}}
	w := newWalk(t)
	w.quiet(1, with(broken))
	w.wants("new: program-broken shop.test queue", with(broken))
	w.quiet(200, changing) // that it is left out is no news either
	w.quiet(3, with(broken))
	w.wants("new: service-down mariadb; still: program-broken shop.test queue", func() status.Report {
		w.quiet(1, with(dbDown, broken))
		return with(dbDown, broken)
	}())
	changing.Skipped[0].Site = "blog.test"
	w.quiet(3, with(changing.Problems...))
	w.wants("gone: program-broken shop.test queue, service-down mariadb", changing)

	// Nobody asks about a site that is being changed, so what was not known there is not known now either.
	unclear := with()
	unclear.Unknown = []status.Missing{{Site: "shop.test", What: "the Redis of shop.test", Keys: []string{"redis-down"}}}
	changing.Skipped[0] = status.Missing{Site: "shop.test", What: "shop.test", Keys: []string{"redis-down", "site-missing"}}
	w = newWalk(t)
	w.quiet(72, unclear)
	w.wants("new: Not known: the Redis of shop.test", unclear)
	w.quiet(20, changing)
	w.quiet(3, with())
	w.wants("gone: Not known: the Redis of shop.test", with())

	// The thirty names that are told apart can be others each time.
	var names []string
	for i := range mostNames {
		names = append(names, fmt.Sprintf("b%02d", i))
	}
	w = newWalk(t)
	w.quiet(1, with(problem("files-changed", status.Danger, "", names...)))
	if w.look(with(problem("files-changed", status.Danger, "", names...))) == "" {
		t.Fatal("no mail")
	}
	more := names
	for i := range mostNames {
		more = append([]string{fmt.Sprintf("a%02d", i)}, more...)
	}
	for range 10 {
		w.look(with(problem("files-changed", status.Danger, "", more...)))
	}
	for _, thing := range w.m.Things {
		if !thing.Here || thing.Told == "" {
			t.Errorf("%+v", thing)
		}
	}

	// And so can the problems.
	w = newWalk(t)
	w.quiet(1, with(old, dbDown))
	w.wants("new: service-down mariadb, php-old shop.test", with(old, dbDown))
	var many []status.Problem
	for i := range 2 * mostProblems {
		many = append(many, problem("disk-full", status.Danger, "", fmt.Sprint(i)))
	}
	for range 10 {
		got, _, _ := strings.Cut(w.look(with(append(slices.Clone(many), old)...)), ";")
		if strings.HasPrefix(got, "gone") && strings.Contains(got, "php-old") {
			t.Fatalf("%q", got)
		}
	}
}
