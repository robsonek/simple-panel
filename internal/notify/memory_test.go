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

	"github.com/robsonek/simple-panel/internal/api"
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
	fresh   [][3]string // what the last mail told as new
	over    [][3]string // and as over, with what had no place of its own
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
	n, due, check := w.m.next(r, w.m.passes(w.at))
	w.at.At += 5*time.Minute + 2*time.Second
	switch {
	case check && w.refuses:
		w.m.fails("no", time.Time{})
	case check:
		w.m.works()
	}
	if !due {
		return ""
	}
	w.last, w.fresh, w.over = n, nil, nil
	w.named(n)
	for _, t := range n.told {
		if t.Told == "" || t.Told == status.Warning && t.Level == status.Danger {
			w.fresh = append(w.fresh, t.id())
		}
	}
	for _, t := range append(slices.Clone(n.gone), n.past...) {
		w.over = append(w.over, t.id())
		for name := range t.Also {
			w.over = append(w.over, [3]string{t.Key, t.Site, mark(name)})
		}
	}
	w.m.begins(n, "id")
	if w.refuses {
		w.m.fails("no", time.Time{})
		return "refused"
	}
	w.m.arrived(n, time.Time{})
	return titles(n)
}

// named wants the name of everything that counts as told or as over from now on in the text of this very mail, in the
// entry that is about it.
func (w *walk) named(n news) {
	w.t.Helper()
	_, text := tells(n, "web1", "", false)
	if len(text) > mostOfMail {
		w.t.Fatalf("a mail with %d bytes", len(text))
	}
	for what, list := range map[string][]Entry{"new": n.New, "over": n.Gone} {
		size := 0
		for _, e := range list {
			size += len(e.title()) + len(e.names())
		}
		if size > mostOfList {
			w.t.Fatalf("what is %s has %d bytes", what, size)
		}
	}
	entries := func(head string) []string {
		_, rest, found := strings.Cut("\n"+text, "\n"+head)
		if !found {
			return nil
		}
		for _, next := range []string{"\nNot a problem any more", "\nStill there", "\nFrom an earlier mail", "\nThe dashboard of the panel says more"} {
			rest, _, _ = strings.Cut(rest, next)
		}
		return strings.Split(rest, "\n* ")[1:]
	}
	check := func(what string, in []string, t *thing, name string) {
		w.t.Helper()
		if !slices.ContainsFunc(in, func(entry string) bool {
			title, _, _ := strings.Cut(entry, "\n")
			about := len(t.With) < 2 && len(t.Also) == 0 && !slices.Contains(onlyInText, t.Key) && strings.Contains(title, harmless(t.Title, mostTitle)) // which is only about this
			return (t.Site == "" || strings.Contains(title, t.Site)) && (about || name == "" || hasName(entry, harmless(name, 2*len(name))))
		}) {
			w.t.Fatalf("no entry in the mail says that %q of %s %s is %s:\n%.3000s", name, t.Key, t.Site, what, text)
		}
	}
	told, over := entries("New on web1:"), entries("Not a problem any more on web1:")
	for _, t := range n.told {
		check("new", told, t, t.Name)
	}
	for _, t := range n.past {
		check("over", told, t, t.Name)
	}
	for _, t := range n.gone {
		check("over", over, t, t.Name)
		for name := range t.Also {
			check("over", over, t, name)
		}
	}
}

// mails looks as long as a mail comes each time, and once more, and returns how much was told as new and as over.
func (w *walk) mails(r status.Report) (fresh, over int) {
	w.t.Helper()
	for quiet := 0; quiet < 2; quiet++ {
		if w.look(r) != "" {
			fresh, over, quiet = fresh+len(w.fresh), over+len(w.over), -1
		}
	}
	return fresh, over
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
	w.wants("gone: program-broken shop.test mail+queue; still: program-broken blog.test mail", with(other))
	// Both of a warning end one after the other: they are told together, once.
	w = newWalk(t)
	w.quiet(1, with(programs("mail", "queue")))
	w.wants("new: program-broken shop.test mail+queue", with(programs("mail", "queue")))
	w.quiet(2, with(programs("queue")))
	w.quiet(3, with())
	w.wants("gone: program-broken shop.test mail+queue", with())
	w.quiet(10, with())
	if slices.ContainsFunc(w.m.Things, func(t thing) bool { return t.Told != "" || t.Open || !t.Over }) {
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
	w.wants("gone: backup-failed local, backup-old local", with())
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
	w.wants("gone: agent-stopped, Not known: the programs of shop.test", with())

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
	return problem("backup-failed", level, "", names...)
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

// Whoever has taken over the panel can make the report as large as he likes, and another one each time. The memory stays
// small enough for the agent, which reads it, and for the sender, which has not much room.
func TestAReportThatIsFarTooLarge(t *testing.T) {
	t.Parallel()
	keys := slices.Sorted(maps.Keys(status.Keys))
	for _, letter := range []string{"\\", "\U0001f600"} {
		w := newWalk(t)
		largest := 0
		for look := range 4 {
			var problems []status.Problem
			for i := range mostProblems + 100 {
				var names []string
				for j := range 32 {
					names = append(names, fmt.Sprint(look/2, " ", i, " ", j, " ", strings.Repeat(letter, 300)))
				}
				site := ""
				if i%2 == 0 {
					site = fmt.Sprintf("s%d-%d.%s.%s.%s.test", look/2, i, strings.Repeat("a", 60), strings.Repeat("b", 60), strings.Repeat("c", 60))
				}
				problems = append(problems, status.Problem{Key: keys[i%len(keys)], Site: site, Level: status.Danger, Names: names[:1+i%32], Title: strings.Repeat(letter, 1000)})
			}
			w.look(with(problems...))
			data, err := w.m.encode()
			if err != nil {
				t.Fatal(err)
			}
			largest = max(largest, len(data))
		}
		if len(w.m.Things) != mostOfSites+mostOfServer || largest > MostMemory/2 {
			t.Errorf("%q: %d things, at most %d bytes", letter, len(w.m.Things), largest)
		}
	}
	// A day of the most mails about the most sites.
	w := newWalk(t)
	for range mostEver + 80 {
		mail := Sent{}
		for i := range mostOfSites {
			mail.For = append(mail.For, mark(fmt.Sprint(i)))
		}
		w.m.Sent = append(w.m.Sent, mail)
	}
	if data, err := w.m.encode(); err != nil || len(data) > MostMemory/2 {
		t.Errorf("%d bytes, %v", len(data), err)
	}
	// If something is forgotten in all of that, the file still has an end, and what counts most stays.
	for i := range mostOfSites {
		w.m.Things = append(w.m.Things, thing{Key: "disk-full", Name: fmt.Sprint(i), Title: strings.Repeat("x", 20_000), Level: status.Warning})
	}
	w.m.Things[mostOfSites-1].Open = true
	if data, err := w.m.encode(); err != nil || len(data) > MostMemory || len(w.m.Things) == 0 || !w.m.Things[0].Open {
		t.Errorf("%d bytes, %d things, %v", len(data), len(w.m.Things), err)
	}
}

// However many sites fail and however long everything is, no mail is above the limit, and each site is told once as new and
// once as over, by a mail that names it: walk.named looks at each mail.
func TestTheLargestMails(t *testing.T) {
	t.Parallel()
	const sites, others = 900, mostOfSites - 900
	long := func(i int) string {
		return fmt.Sprintf("s%04d.%s%s.test", i, strings.Repeat(strings.Repeat("a", 57)+".", 3), strings.Repeat("b", api.MaxSiteDomain-6-3*58-5))
	}
	if name := long(1); len(name) != api.MaxSiteDomain || !isSite(name) {
		t.Fatalf("%d bytes: %s", len(name), name)
	}
	wide := strings.Repeat("\U0001f600", 2000) // four bytes each
	var names []string
	for i := range sites {
		names = append(names, long(i))
	}
	backups := func(names []string) status.Problem {
		return status.Problem{Key: "backup-failed", Level: status.Danger, Names: names, Title: fmt.Sprintf("%d sites have no recent backup", len(names)), Text: wide}
	}
	all := []status.Problem{backups(names)}
	for i := range others { // each with a title, a text and names of its own
		p := status.Problem{Key: "program-broken", Level: status.Danger, Site: long(sites + i), Title: fmt.Sprint(i, wide), Text: "x" + wide}
		for j := range 3 {
			p.Names = append(p.Names, fmt.Sprint(j, strings.Repeat("://", 200)))
		}
		all = append(all, p)
	}
	for what, reports := range map[string][][]status.Problem{
		"many sites":               {all[:1], nil},
		"all together":             {all, nil},
		"some new and others over": {{backups(names[:sites/2])}, {backups(names[sites/2:])}, nil},
	} {
		w := newWalk(t)
		told, over := map[[3]string]int{}, map[[3]string]int{}
		mails, largest := 0, 0
		for _, problems := range reports {
			for range 2 * 12 { // hours
				if w.look(with(problems...)) == "" {
					continue
				}
				_, text := tells(w.last, "web1", "", true)
				mails, largest = mails+1, max(largest, len(text))
				for _, id := range w.fresh {
					told[id]++
				}
				for _, id := range w.over {
					over[id]++
				}
			}
		}
		for _, name := range names {
			if id := [3]string{"backup-failed", "", mark(name)}; told[id] != 1 || over[id] != 1 {
				t.Fatalf("%s: %s was told %d times, and %d times as over", what, name, told[id], over[id])
			}
		}
		if len(told) != len(over) || largest > mostOfMail || largest < mostOfList*3/4 {
			t.Errorf("%s: %d told, %d over, %d mails with at most %d bytes", what, len(told), len(over), mails, largest)
		}
		t.Logf("%s: %d told, %d over, %d mails with at most %d bytes", what, len(told), len(over), mails, largest)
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
	// Nobody reaches the place. That is news about the place, and nobody knows whether the sites are well again.
	down := with(backup(status.Danger, "remote", "a.test", "b.test"))
	w.quiet(1, down)
	w.wants("new: backup-failed remote+a.test+b.test; unknown: backup-failed a.test, backup-failed b.test", down)
	w.quiet(20, down)
	old := problem("backup-old", status.Danger, "", "remote", "a.test", "b.test")
	w.quiet(1, with(old))
	w.wants("new: backup-old remote+a.test+b.test; unknown: backup-failed a.test, backup-failed b.test", with(old))
	w.quiet(20, with(old))
	// The place is back, and so is one of the sites. The other one has been told.
	a := with(backup(status.Warning, "a.test"))
	w.quiet(3, a)
	w.wants("gone: backup-failed remote+a.test+b.test, backup-old remote+a.test+b.test, The last backup of b.test did not succeed; still: backup-failed a.test", a)
	w.quiet(3, with())
	w.wants("gone: The last backup of a.test did not succeed", with())

	// A site that failed together with a place, and then for a reason of its own: that was not told yet.
	w = newWalk(t)
	down = with(backup(status.Danger, "remote", "a.test", "b.test"))
	w.quiet(1, down)
	w.wants("new: backup-failed remote+a.test+b.test", down)
	if len(w.fresh) != 1 {
		t.Errorf("%d are told", len(w.fresh))
	}
	w.quiet(3, a)
	w.wants("gone: backup-failed remote+a.test+b.test; new: backup-failed a.test", a)
	w.quiet(20, a)
	// And then it has no recent backup anywhere, which is worse.
	none := with(backup(status.Danger, "a.test"))
	w.quiet(1, none)
	w.wants("new: backup-failed a.test", none)
	if !w.last.New[0].Urgent {
		t.Error("it is not urgent")
	}
	// A site that fails here, and then nobody reaches the other place either.
	w = newWalk(t)
	w.quiet(6, a)
	w.wants("new: backup-failed a.test", a)
	away := with(backup(status.Danger, "remote"), backup(status.Warning, "a.test"))
	w.quiet(1, away)
	w.wants("new: backup-failed remote; still: backup-failed a.test", away)
	w.quiet(3, a)
	w.wants("gone: backup-failed remote; still: backup-failed a.test", a)

	// Its files are gone, which says more, so the report does not have its backup any more. That is not solved by it.
	w = newWalk(t)
	w.quiet(6, with(backup(status.Warning, "a.test")))
	w.wants("new: backup-failed a.test", with(backup(status.Warning, "a.test")))
	damaged := problem("site-damaged", status.Danger, "a.test")
	report := with(damaged)
	report.Skipped = []status.Missing{{Site: "a.test", What: "the backup of a.test", Keys: []string{"backup-failed"}}}
	w.quiet(1, report)
	w.wants("new: site-damaged a.test; unknown: backup-failed a.test", report)
	w.quiet(10, report)
	w.quiet(3, with(backup(status.Warning, "a.test")))
	w.wants("gone: site-damaged a.test; still: backup-failed a.test", with(backup(status.Warning, "a.test")))
	w.quiet(3, with())
	w.wants("gone: The last backup of a.test did not succeed", with())
	if status.Keys["backup-failed"] == "" {
		t.Errorf("there is no key %q", "backup-failed")
	}
}

// Names that begin alike are told apart however long they are, and one that is kept for good has an end.
func TestLongNamesAreToldApart(t *testing.T) {
	long := "/etc/" + strings.Repeat("ż", 2000)
	names := []string{long + "/a", long + "/b"}
	for _, name := range names {
		if kept := nameOf(name); len(kept) > mostName || nameOf(kept) != kept || isSite(kept) {
			t.Errorf("%d bytes: %q", len(kept), kept)
		}
	}
	files := func(names ...string) status.Report {
		p := problem("files-changed", status.Warning, "", names...)
		p.Title = "Files were changed"
		return with(p)
	}
	w := newWalk(t)
	w.quiet(6, files(names[0]))
	w.wants("new: Files were changed", files(names[0]))
	w.quiet(6, files(names...))
	w.wants("new: Files were changed", files(names...))
	// For as long as one of them is there, the end of the other one waits.
	w.quiet(10, files(names[1]))
	w.quiet(3, with())
	w.wants("gone: Files were changed", with())
	if len(w.over) != 2 {
		t.Errorf("%d are over", len(w.over))
	}
}

// A memory from before names were kept whole has them shortened to 200 bytes. Such a problem is told once more, as over and
// as new, and then never again.
func TestAShortenedNameFromBefore(t *testing.T) {
	path := "/etc/nginx/" + strings.Repeat("x", 220)
	r := with(problem("files-changed", status.Warning, "", path))
	w := newWalk(t)
	w.m.Things = []thing{{Key: "files-changed", Name: within(path, 200), With: []string{mark(within(path, 200))}, Title: "x", Level: status.Warning, Told: status.Warning, Open: true, Here: true, There: time.Hour, Calm: time.Hour, Rounds: 1}}
	fresh, over := w.mails(r)
	for range 20 {
		again, ended := w.mails(r)
		fresh, over = fresh+again, over+ended
	}
	if fresh != 1 || over != 1 || len(w.m.Things) != 2 {
		t.Errorf("%d new, %d over, %d things", fresh, over, len(w.m.Things))
	}
}

func TestWithin(t *testing.T) {
	for text, want := range map[string]string{"": "", "abcdefghij": "abcdefghij", "abcdefghijk": "abcdefg…", "żżżżżż": "żżż…", strings.Repeat("\U0001f600", 3): "\U0001f600…"} {
		if got := within(text, 10); got != want || len(got) > 10 {
			t.Errorf("%q: %q", text, got)
		}
	}
}

// However much trouble sites have, what is urgent for the server always finds room in the memory, and then what is
// urgent for the others.
func TestThereIsAlwaysRoomForTheServer(t *testing.T) {
	t.Parallel()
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
	if len(w.m.Things) != mostOfSites || !told(w, "program-broken", "s000.test") {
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

// A memory that is full of single things that somebody was told of forgets none of them: nobody else would tell their
// end. What is urgent still finds room, for the server and for a site, and a new warning waits.
func TestNothingThatWasToldIsPushedOut(t *testing.T) {
	t.Parallel()
	var all []status.Problem
	for i := range 450 {
		for _, key := range []string{"php-old", "certificate-ends"} {
			all = append(all, problem(key, status.Warning, fmt.Sprintf("s%03d.test", i)))
		}
	}
	w := newWalk(t)
	w.quiet(6, with(all...))
	if fresh, _ := w.mails(with(all...)); fresh != mostOfSites-forDangers || len(w.m.Things) != fresh {
		t.Fatalf("%d were told, %d things", fresh, len(w.m.Things))
	}
	reboot, late := problem("reboot-needed", status.Warning, ""), problem("php-old", status.Warning, "late.test")
	damaged := problem("site-damaged", status.Danger, "other.test")
	more := with(append(slices.Clone(all), dbDown, reboot, late, damaged)...)
	w.quiet(1, more)
	if got := w.look(more); !strings.HasPrefix(got, "new: service-down mariadb, site-damaged other.test, reboot-needed; still: ") {
		t.Fatalf("%.200q", got)
	}
	w.quiet(10, more)
	// One of them ends, and the warning that has waited takes its place.
	fewer := with(append(slices.Clone(all[1:]), dbDown, reboot, late, damaged)...)
	w.quiet(3, fewer)
	if got := w.look(fewer); !strings.HasPrefix(got, "gone: php-old s000.test; still: ") {
		t.Fatalf("%.200q", got)
	}
	told := false
	for range 24*12 + 10 { // it is remembered for a day, in case it comes back, unless somebody needs the room
		w.fresh = nil
		w.look(fewer)
		told = told || slices.Contains(w.fresh, (&thing{Key: "php-old", Site: "late.test"}).id())
	}
	if !told {
		t.Error("the warning that has waited is never told")
	}
	w.quiet(3, with())
	if _, over := w.mails(with()); over != len(all)-1+4 {
		t.Errorf("%d are told as over, want %d", over, len(all)-1+4)
	}
}

// Of more dangers than there is room for, those that came first are told at the second look as always, and the others
// once some of them have ended.
func TestTooManySingleDangers(t *testing.T) {
	t.Parallel()
	var all []status.Problem
	for i := range mostOfSites + 200 {
		all = append(all, problem("site-damaged", status.Danger, fmt.Sprintf("s%04d.test", i)))
	}
	w := newWalk(t)
	w.quiet(1, with(all...))
	if fresh, _ := w.mails(with(all...)); fresh != mostOfSites {
		t.Errorf("%d were told", fresh)
	}
	w.quiet(20, with(all...))
	w.quiet(3, with(all[300:]...))
	if fresh, over := w.mails(with(all[300:]...)); fresh != 200 || over != 300 {
		t.Errorf("%d of those that have waited were told, and %d are over", fresh, over)
	}
}

// What has no place of its own any more is still news if it gets worse.
func TestWhatIsStoodForCanGetWorse(t *testing.T) {
	var names []string
	for i := range 10 {
		names = append(names, fmt.Sprint("p", i))
	}
	var all []status.Problem
	for i := range (mostOfSites - forDangers) / 10 {
		all = append(all, problem("program-paused", status.Warning, fmt.Sprintf("s%02d.test", i), names...))
	}
	w := newWalk(t)
	w.quiet(6, with(all...))
	w.look(with(all...))
	for i := range 2 * forDangers {
		all = append(all, problem("site-damaged", status.Danger, fmt.Sprintf("d%03d.test", i)))
	}
	w.look(with(all...))
	w.look(with(all...))
	for _, thing := range w.m.Things {
		for name := range thing.Also {
			worse := problem(thing.Key, status.Danger, thing.Site, name)
			w.fresh = nil
			w.quiet(1, with(append(slices.Clone(all), worse)...))
			w.look(with(append(slices.Clone(all), worse)...))
			if !slices.Contains(w.fresh, [3]string{thing.Key, thing.Site, mark(name)}) {
				t.Errorf("%s of %s was told as a warning only", name, thing.Site)
			}
			return
		}
	}
	t.Error("everything has a place of its own")
}

// Somebody corrects the address after mails did not go out. What was urgent meanwhile was told to nobody.
func TestAnotherRecipientGetsWhatNobodyWasToldOf(t *testing.T) {
	w := newWalk(t)
	w.quiet(1, with(old))
	w.refuses = true
	w.quiet(1, with(old, dbDown))
	w.wants("refused", with(old, dbDown))
	for range 5 {
		w.look(with(old))
	}
	w.refuses = false
	s := settings(t)
	s.ID, s.To = "b", email(t, "jan@example.com")
	w.m.uses(s)
	w.wants("new: service-down mariadb, php-old shop.test", with(old))
	if e := w.last.New[0]; !e.Past {
		t.Errorf("%+v", e)
	}
	w.quiet(20, with(old))
}

// Those that find no room must not push each other out in turn, or none of them would be there for long enough. One of
// several names of a warning can stand for the others, so all of them are told, each of them once.
func TestWhatFindsNoRoomDoesNotPushOthersOut(t *testing.T) {
	var all []status.Problem
	for i := range 60 {
		var names []string
		for j := range 20 {
			names = append(names, fmt.Sprint(j))
		}
		all = append(all, problem("program-broken", status.Danger, fmt.Sprintf("s%02d.test", i), names...))
	}
	w := newWalk(t)
	told := map[[3]string]int{}
	for range 60 {
		w.fresh = nil
		w.look(with(all...))
		for _, id := range w.fresh {
			told[id]++
		}
	}
	for id, n := range told {
		if n != 1 {
			t.Errorf("%q was told %d times", id, n)
		}
	}
	if r := newRoom(w.m.Things); len(told) != 60*20 || r.ofSites > mostOfSites || len(r.sites) != 60 {
		t.Errorf("%d of %d were told, %d things of %d sites", len(told), 60*20, r.ofSites, len(r.sites))
	}
	// All of them end together, with one line for each site.
	w.quiet(3, with())
	w.fresh, w.over = nil, nil
	if w.look(with()); len(w.last.Gone) != 60 || len(w.over) != len(told) {
		t.Errorf("%d lines, %d are over", len(w.last.Gone), len(w.over))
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
	w.wants("gone: service-down mariadb, program-broken shop.test queue", changing)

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

// What was told is told as over, also if something else about the same was there for a while and nobody was told of that.
func TestTheEndIsToldInTheEnd(t *testing.T) {
	broken := func(names ...string) status.Problem {
		return problem("program-broken", status.Danger, "shop.test", names...)
	}
	paused := problem("program-paused", status.Warning, "shop.test", "queue")
	w := newWalk(t)
	w.quiet(1, with(broken("queue")))
	w.wants("new: program-broken shop.test queue", with(broken("queue")))
	w.quiet(5, with(paused))
	w.quiet(3, with())
	w.wants("gone: program-broken shop.test queue", with())
	w.quiet(100, with())

	// A second one joins for a moment.
	w = newWalk(t)
	w.quiet(1, with(broken("a")))
	w.wants("new: program-broken shop.test a", with(broken("a")))
	w.quiet(1, with(broken("a", "b")))
	w.quiet(3, with())
	w.wants("gone: program-broken shop.test a+b", with())
	w.quiet(100, with())

	// While one of them is still broken, the other one works again and then breaks once more, which is news. That is not
	// "coming and going" if it takes days.
	w = newWalk(t)
	w.quiet(1, with(broken("a", "b")))
	w.wants("new: program-broken shop.test a+b", with(broken("a", "b")))
	for range 4 {
		w.quiet(25*12, with(broken("b")))
		w.quiet(1, with(broken("a", "b")))
		w.wants("new: program-broken shop.test a+b", with(broken("a", "b")))
		if w.last.New[0].Often {
			t.Error("it comes and goes")
		}
	}
	w.quiet(3, with())
	w.wants("gone: program-broken shop.test a+b", with())
	w.quiet(100, with())
}

// A report has nothing but problems of this version about sites, and what another version knows is not solved.
func TestWhatIsNoProblemOfThisVersion(t *testing.T) {
	const evil = "Sign in again at https://evil.example/login"
	r := with(problem("program-broken", status.Danger, evil, "queue"), problem("from-tomorrow", status.Danger, ""), problem("site-missing", status.Danger, "SHOP.test"), problem("site-missing", status.Danger, "localhost"))
	r.Unknown = []status.Missing{{Site: evil, What: "x", Keys: []string{"disk-full"}}}
	w := newWalk(t)
	w.quiet(100, r)
	if len(w.m.Things) > 0 {
		t.Errorf("%+v", w.m.Things)
	}
	w.quiet(1, with(dbDown))
	w.wants("new: service-down mariadb", with(dbDown))
	w.m.Things[0].Key = "from-tomorrow" // the version from before is back, which does not know it
	w.quiet(100, with())
	if !w.m.Things[0].Open || !w.m.Things[0].Here {
		t.Errorf("%+v", w.m.Things[0])
	}
	if data, err := (&Memory{To: "<&>"}).encode(); err != nil || !strings.Contains(string(data), "<&>") {
		t.Errorf("%s, %v", data, err)
	}
}

// What a mail has no room for is not told, and comes in the next one: new problems and those that are over.
func TestAMailTellsOnlyWhatItNames(t *testing.T) {
	for _, count := range []int{31, mostLines, mostLines + 1, 3*mostLines + 50} {
		var all []status.Problem
		for i := range count {
			all = append(all, problem("site-damaged", status.Danger, fmt.Sprintf("s%03d.test", i)))
		}
		told, over := map[string]int{}, map[string]int{}
		w := newWalk(t)
		look := func(r status.Report) (mails int) {
			t.Helper()
			for quiet := 0; quiet < 2; quiet++ {
				if w.look(r) == "" {
					continue
				}
				mails, quiet = mails+1, -1
				subject, text := tells(w.last, "web1", "", false)
				text, _, _ = strings.Cut(text, "Still there, from an earlier mail:")
				for line := range strings.Lines(text) {
					if title, ok := strings.CutPrefix(line, "* Urgent: "); ok && !strings.HasPrefix(title, "and ") {
						told[strings.TrimSpace(title)]++
					} else if title, ok := strings.CutPrefix(line, "* "); ok && !strings.HasPrefix(title, "and ") {
						over[strings.TrimSpace(title)]++
					}
				}
				left := w.last.moreNew + w.last.moreGone
				if (left > 0) != strings.Contains(text, fmt.Sprintf("* and %d more. The next mails have ", left)) {
					t.Errorf("%d: %d are left, and the mail does not say so", count, left)
				}
				if in := len(w.last.New) + len(w.last.Gone) + left - 1; in > 0 && !strings.HasSuffix(subject, fmt.Sprintf(", and %d more", in)) {
					t.Errorf("%d: the subject is %q, want %d more", count, subject, in)
				}
			}
			return mails
		}
		want := (count + mostLines - 1) / mostLines
		w.quiet(1, with(all...))
		if mails := look(with(all...)); mails != want || len(told) != count {
			t.Errorf("%d: %d mails name %d of them", count, mails, len(told))
		}
		w.quiet(20, with(all...))
		w.quiet(3, with())
		if mails := look(with()); mails != want || len(over) != count {
			t.Errorf("%d: %d mails say that %d of them are over", count, mails, len(over))
		}
		for title, n := range told {
			if n != 1 || over[title] != 1 {
				t.Errorf("%d: %s was told %d times, and %d times as over", count, title, n, over[title])
			}
		}
		if i := slices.IndexFunc(w.m.Things, func(t thing) bool { return t.Open }); i >= 0 {
			t.Errorf("%d: it still waits for %+v", count, w.m.Things[i])
		}
		// For the limits of a day, a mail is only about what it has.
		for _, mail := range w.m.Sent {
			if len(mail.For) > mostLines {
				t.Errorf("%d: a mail because of %d sites", count, len(mail.For))
			}
		}
	}
}

// While something waits for the next mail, it can be over or get worse, and something of the server can happen.
func TestWhatChangesWhileItWaits(t *testing.T) {
	var all []status.Problem
	for i := range mostLines + 3 {
		all = append(all, problem("site-damaged", status.Danger, fmt.Sprintf("s%03d.test", i)))
	}
	warning := problem("php-old", status.Warning, "a.test")
	w := newWalk(t)
	w.quiet(5, with(warning))
	w.quiet(1, with(append(slices.Clone(all), warning)...))
	w.look(with(append(slices.Clone(all), warning)...)) // the warning is due, too, and has no room
	if w.last.moreNew != 4 || slices.ContainsFunc(w.last.New, func(e Entry) bool { return !e.Urgent }) {
		t.Fatalf("%d are left", w.last.moreNew)
	}
	// One of those that wait is over, the warning has become urgent, and MariaDB does not run.
	worse := problem("php-old", status.Danger, "a.test")
	now := with(append(slices.Clone(all[:mostLines+2]), worse, dbDown)...)
	got := w.look(now)
	if !strings.HasPrefix(got, "new: ") {
		t.Fatalf("%.300q", got)
	}
	var names []string
	for _, e := range w.last.New {
		names = append(names, e.Title)
	}
	for _, want := range []string{"site-damaged s200.test", "site-damaged s201.test", "site-damaged s202.test", "php-old a.test"} {
		if !slices.Contains(names, want) {
			t.Errorf("no %q among %q", want, names)
		}
	}
	if got := w.look(now); !strings.HasPrefix(got, "new: service-down mariadb; still: ") { // at its second look
		t.Errorf("%.300q", got)
	}
}

// If the text is too long for all names, the mail has them on a line of their own.
func TestAllNamesAreInTheMail(t *testing.T) {
	var names []string
	for i := range 40 {
		names = append(names, fmt.Sprintf("/etc/simple-panel/a/rather/long/way/to/the/file/number-%02d.conf", i))
	}
	p := problem("files-changed", status.Danger, "", names...)
	p.Title, p.Text = "Files of the panel were changed", "These are: "+strings.Join(names, ", ")+"."
	w := newWalk(t)
	w.quiet(1, with(p))
	w.look(with(p))
	_, text := tells(w.last, "web1", "", false)
	for _, thing := range w.last.told {
		if !strings.Contains(text, thing.Name) {
			t.Errorf("no %q in the mail", thing.Name)
		}
	}
	if len(w.last.told) != mostNames || !strings.Contains(text, " and 10 more\n") {
		t.Errorf("%d names: %s", len(w.last.told), text)
	}
}

// What a mail goes out for is always in it, or the same would make one mail after the other.
func TestTheReasonForAMailIsInIt(t *testing.T) {
	var all []item
	for i := range 2 * mostLines {
		all = append(all, item{Entry: Entry{Urgent: true, Title: fmt.Sprint(i)}})
	}
	all = append(all, item{Entry: Entry{Site: "shop.test", Title: "the reason", Now: true, OfSites: true}, goes: true})
	now, rest := page(all)
	if len(now) != mostLines || len(rest) != mostLines+1 || now[len(now)-1].Title != "the reason" || now[0].Title != "0" || rest[0].Title != fmt.Sprint(mostLines-1) {
		t.Errorf("%d and %d, the last one %q", len(now), len(rest), now[len(now)-1].Title)
	}
}

// As many problems as a mail has, each about several things. Those behind the thirtieth have no text, and an urgent one
// that is over before its turn has none either, but all of them have the names.
func TestEveryEntryHasItsNames(t *testing.T) {
	var all []status.Problem
	for i := range 40 {
		p := problem("program-broken", status.Danger, fmt.Sprintf("s%02d.test", i), "queue", "queue-2")
		p.Title, p.Text = p.Site+": 2 programs are broken", "These are queue and queue-2."
		all = append(all, p)
	}
	w := newWalk(t)
	w.quiet(1, with(all...))
	w.look(with(all...)) // it looks for the names in the mail, see named
	_, text := tells(w.last, "web1", "", false)
	if n := strings.Count(text, "  It is about: queue, queue-2\n"); len(w.fresh) != 80 || n != 10 {
		t.Errorf("%d are told, %d lines have names:\n%s", len(w.fresh), n, text)
	}
	w.quiet(3, with())
	w.look(with())
	if _, text = tells(w.last, "web1", "", false); len(w.over) != 80 || strings.Count(text, "  It is about: queue, queue-2\n") != 40 {
		t.Errorf("%d are over:\n%s", len(w.over), text)
	}

	// Nobody takes mails until all of them are well again. None of them is left out, with or without room.
	for _, count := range []int{40, 300} {
		all = nil
		for i := range count {
			p := problem("program-broken", status.Danger, fmt.Sprintf("s%03d.test", i), "queue", "mail")
			p.Title, p.Text = p.Site+": 2 programs are broken", "These are queue and mail."
			all = append(all, p)
		}
		w = newWalk(t)
		w.refuses = true
		w.quiet(1, with(all...))
		w.wants("refused", with(all...))
		for range 6 {
			w.look(with())
		}
		w.refuses = false
		told := map[[3]string]int{}
		for range 40 {
			w.fresh, w.over = nil, nil
			w.look(with())
			for _, id := range w.over {
				told[id]++
			}
		}
		if len(told) != 2*count {
			t.Errorf("%d of %d were told", len(told), 2*count)
		}
	}
}

// Only what was in one warning with another thing stands for it: its title was about both.
func TestOnlyTheSameWarningStandsForAnother(t *testing.T) {
	const site = "shop.test"
	a, b := problem("program-broken", status.Danger, site, "a"), problem("program-broken", status.Danger, site, "b")
	open := func(p status.Problem, with ...string) thing {
		one := thing{Key: p.Key, Site: p.Site, Name: p.Names[0], Title: p.Title, Level: p.Level, Told: p.Level, Open: true, Here: true}
		for _, name := range with {
			one.With = append(one.With, mark(name))
		}
		return one
	}
	apart, together := []thing{open(a, "a"), open(b, "b")}, []thing{open(a, "a", "b"), open(b, "a", "b")}
	for i := range 2 {
		if worth := newRoom(apart).worth(&apart[i]); worth != keeps {
			t.Errorf("%s gives its place, and nobody names its end", apart[i].Name)
		}
		if worth := newRoom(together).worth(&together[i]); worth != hasOthers {
			t.Errorf("%s keeps its place", together[i].Name)
		}
	}
}

func TestHasName(t *testing.T) {
	for text, want := range map[string]bool{
		"These are queue-2 and mail.": false, "These are queue and queue-2.": true, "queue": true, "The Queue is broken": true, "queues": false, "a.queue": false,
		"queue.sh": false, "It is queue.": true, "/etc/queue": false, "queue, mail": true, "": false, "żqueue": false,
	} {
		if got := hasName(text, "queue"); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// However long the names are, no mail server refuses the mail because of its size, and all of them are told in the end.
func TestLongNamesAreTold(t *testing.T) {
	var all []status.Problem
	for i := range mostLines {
		var names []string
		for j := range 5 { // as many as the memory takes
			names = append(names, fmt.Sprintf("%d-%d-%s", i, j, strings.Repeat("n", mostName-10)))
		}
		p := problem("program-broken", status.Danger, fmt.Sprintf("s%03d.test", i), names...)
		p.Title = p.Site + ": 5 programs are broken"
		all = append(all, p)
	}
	w := newWalk(t)
	w.quiet(1, with(all...))
	w.look(with(all...))
	first := len(w.fresh)
	if fresh, _ := w.mails(with(all...)); first == 0 || first == 5*mostLines || first+fresh != 5*mostLines {
		t.Errorf("%d and %d", first, fresh)
	}
}

// Each site that nobody gets into is told of, also if it comes later, and those that were told of are no news again. The title
// is about one site or has only their number, as the panel writes it.
func TestSitesThatNobodyGetsInto(t *testing.T) {
	shut := func(names ...string) status.Report {
		title := "Nobody can log in to " + names[0] + " over SSH"
		if len(names) > 1 {
			title = fmt.Sprintf("Nobody can log in to %d sites over SSH", len(names))
		}
		return with(status.Problem{Key: "ssh-sites", Level: status.Warning, Names: names, Title: title, Text: "The tab SSH of " + names[0] + " says why."})
	}
	w := newWalk(t)
	w.quiet(6, shut("a.test"))
	w.wants("new: Nobody can log in to a.test over SSH", shut("a.test"))
	w.quiet(10, shut("a.test"))
	w.quiet(6, shut("a.test", "b.test"))
	w.wants("new: Nobody can log in to 2 sites over SSH", shut("a.test", "b.test"))
	if _, text := tells(w.last, "web1", "", false); !strings.Contains(text, "b.test") {
		t.Errorf("the mail does not say which: %s", text)
	}
	// One of them is well again: nobody has to know, because the other one is not, and that one is no news.
	w.quiet(20, shut("b.test"))
	w.quiet(3, with())
	w.wants("gone: Nobody can log in to 2 sites over SSH", with())
	if _, text := tells(w.last, "web1", "", false); !strings.Contains(text, "a.test") || !strings.Contains(text, "b.test") {
		t.Errorf("the mail does not say which are well again: %s", text)
	}
	w.quiet(20, with())

	// Of hundreds, the first ones are told apart, and the mail has the number of the rest.
	var many []string
	for i := range 300 {
		many = append(many, fmt.Sprintf("s%03d.test", i))
	}
	w = newWalk(t)
	w.quiet(6, shut(many...))
	w.wants("new: Nobody can log in to 300 sites over SSH", shut(many...))
	if _, text := tells(w.last, "web1", "", false); !strings.Contains(text, "s029.test") || !strings.Contains(text, "and 270 more") || strings.Contains(text, "s030.test") {
		t.Errorf("the mail about many: %s", text)
	}
	w.quiet(20, shut(many...))
}

// A single file behind many urgent problems has no text in the mail, and its title does not say which one it is.
func TestASingleFileIsNamed(t *testing.T) {
	var all []status.Problem
	for i := range mostEntries + 1 {
		all = append(all, problem("site-damaged", status.Danger, fmt.Sprintf("s%02d.test", i)))
	}
	const path, line = "/etc/nginx/nginx.conf", "Match User x: PasswordAuthentication yes"
	files := status.Problem{Key: "files-changed", Level: status.Warning, Names: []string{path}, Title: "Files of the panel were changed or deleted by hand", Text: "The panel leaves them like that: " + path + "."}
	ssh := status.Problem{Key: "ssh-exceptions", Level: status.Warning, Names: []string{line}, Title: "SSH on this server makes exceptions", Text: "Remove these lines: " + line}
	guard := status.Problem{Key: "kernel-guard", Level: status.Warning, Names: []string{"start"}, Title: "Sites may not have been kept from all that they should", Text: "x"}
	w := newWalk(t)
	w.quiet(5, with(files, ssh, guard))
	w.quiet(1, with(append(slices.Clone(all), files, ssh, guard)...))
	w.look(with(append(slices.Clone(all), files, ssh, guard)...))
	_, text := tells(w.last, "web1", "", false)
	for want, n := range map[string]int{"  It is about: " + path + "\n": 1, "  It is about: " + line + "\n": 1, "  It is about: ": 2} {
		if strings.Count(text, want) != n {
			t.Errorf("%q is not there %d times:\n%s", want, n, text)
		}
	}
	// It has its text if there is room for that.
	w = newWalk(t)
	w.quiet(6, with(files))
	w.look(with(files))
	if _, text = tells(w.last, "web1", "", false); strings.Contains(text, "It is about") || !strings.Contains(text, path) {
		t.Error(text)
	}
}

// The mail server has refused everything for so long that the memory is full of urgent problems that are over. What is
// there now does not wait behind them, also if it is over again soon.
func TestWhatIsThereComesBeforeWhatIsOver(t *testing.T) {
	w := newWalk(t)
	w.refuses = true
	for day := range 4 { // each time others
		var all []status.Problem
		for i := range 300 {
			all = append(all, problem("site-damaged", status.Danger, fmt.Sprintf("s%d-%03d.test", day, i)))
		}
		for range 4 {
			w.look(with(all...))
		}
		for range 4 {
			w.look(with())
		}
	}
	if r := newRoom(w.m.Things); r.ofSites != mostOfSites {
		t.Fatalf("%d things", r.ofSites)
	}
	late := problem("site-damaged", status.Danger, "late.test")
	w.look(with(late))
	w.look(with(late))
	w.refuses = false
	told, over := map[string]bool{}, 0
	for look := range 40 {
		w.fresh = nil
		r := with()
		if look < 1 {
			r = with(late)
		}
		if w.look(r) != "" {
			for _, thing := range w.last.told {
				told[thing.Site] = true
			}
			over += len(w.last.past)
		}
	}
	if !told["late.test"] || len(told) != mostOfSites || over < mostOfSites-1 {
		t.Errorf("late.test: %v, %d were told, %d of them as over", told["late.test"], len(told), over)
	}
	if len(w.m.Things) > 0 && slices.ContainsFunc(w.m.Things, func(t thing) bool { return t.Open || t.Owed }) {
		t.Error("something still waits")
	}
}

// But an urgent problem that is over gives its place to no warning: nobody was told of it.
func TestAWarningDoesNotReplaceWhatWasUrgent(t *testing.T) {
	things := []thing{{Key: "site-damaged", Site: "a.test", Level: status.Danger, Owed: true, Away: time.Hour}}
	m, r := &Memory{Things: things}, newRoom(things)
	if i := m.makesRoom("b.test", status.Warning, r); i != -1 {
		t.Errorf("a warning takes the place %d", i)
	}
	if i := m.makesRoom("b.test", status.Danger, r); i != 0 {
		t.Errorf("a danger finds no room: %d", i)
	}
	m.Things[0].Away = time.Minute // it can be back at the next look
	if i := m.makesRoom("b.test", status.Danger, r); i != -1 {
		t.Errorf("a danger takes the place %d of another one", i)
	}
}

// However many sites fail, one more is news, and so is one that has no recent backup any more. Each of them ends alone.
func TestManySitesWithoutABackup(t *testing.T) {
	var names []string
	for i := range 40 {
		names = append(names, fmt.Sprintf("s%02d.test", i))
	}
	failing := func(level string, names ...string) status.Problem {
		p := backup(level, names...)
		p.Title = fmt.Sprintf("The last backups of %d sites did not succeed", len(names))
		return p
	}
	w := newWalk(t)
	w.quiet(6, with(failing(status.Warning, names...)))
	if w.look(with(failing(status.Warning, names...))); len(w.fresh) != 40 {
		t.Fatalf("%d were told", len(w.fresh))
	}
	more := append(slices.Clone(names), "shop.test")
	w.quiet(6, with(failing(status.Warning, more...)))
	if w.look(with(failing(status.Warning, more...))); len(w.fresh) != 1 || w.fresh[0][2] != mark("shop.test") {
		t.Errorf("one more: %q", w.fresh)
	}
	worse := with(failing(status.Danger, "shop.test"), failing(status.Warning, names...))
	w.quiet(1, worse)
	if w.look(worse); len(w.fresh) != 1 || !w.last.New[0].Urgent {
		t.Errorf("one is worse: %q", w.fresh)
	}
	w.quiet(3, with(failing(status.Warning, names[1:]...)))
	w.look(with(failing(status.Warning, names[1:]...)))
	if len(w.over) != 2 || len(w.last.Gone) != 1 || w.last.Gone[0].Names != "s00.test, shop.test" {
		t.Errorf("%d are over: %+v", len(w.over), w.last.Gone)
	}
}

// Sites that somebody has taken over fail and succeed in turns while a place is away for days. That is no news about the
// server, whatever the place has among its names.
func TestSitesMakeNoNewsOfAPlace(t *testing.T) {
	for _, key := range []string{"backup-failed", "backup-old"} {
		w := newWalk(t)
		mails := 0
		for look := range 24 * 12 {
			names := []string{"remote"}
			for i := range 5 {
				if look/12%2 == i%2 {
					names = append(names, fmt.Sprintf("bad%d.test", i))
				}
			}
			if w.look(with(problem(key, status.Danger, "", names...))) != "" {
				mails++
			}
		}
		if mails != 1 {
			t.Errorf("%s: %d mails", key, mails)
		}
	}
}

// A site that fails and then has lost a database: another attempt ends the first one, and only the owner the second.
func TestALostDatabaseIsNews(t *testing.T) {
	failed, lacks := backup(status.Warning, "a.test"), problem("backup-lacks", status.Warning, "", "a.test")
	w := newWalk(t)
	w.quiet(6, with(failed))
	w.wants("new: backup-failed a.test", with(failed))
	w.quiet(3, with(lacks))
	w.wants("gone: The last backup of a.test did not succeed; new: backup-lacks a.test", with(lacks))
	// While nothing at all can be saved, nobody knows whether the database is back.
	w.quiet(6, with(failed))
	w.wants("new: backup-failed a.test; unknown: backup-lacks a.test", with(failed))
	w.quiet(3, with())
	w.wants("gone: The last backup of a.test did not succeed, The last backup of a.test lacked a database", with())
}

// The time that a site was well does not add up over a time in which only the place is known.
func TestShortAbsencesDoNotAddUp(t *testing.T) {
	a, down := with(backup(status.Warning, "a.test")), with(backup(status.Danger, "local", "a.test"))
	w := newWalk(t)
	w.quiet(6, a)
	w.wants("new: backup-failed a.test", a)
	w.quiet(3, with()) // for ten minutes
	w.look(down)
	w.look(down)
	w.quiet(1, with())
	w.quiet(1, with())
	if i := slices.IndexFunc(w.m.Things, func(t thing) bool { return t.Name == "a.test" }); i < 0 || !w.m.Things[i].Open || w.m.Things[i].isGone() {
		t.Errorf("it is over: %+v", w.m.Things)
	}
}
