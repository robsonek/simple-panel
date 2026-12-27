package notify

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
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
	if !due || w.m.waits() || w.m.Limited() {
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
	for head, list := range map[string][]Entry{"new": n.New, "gone": n.Gone, "still": n.Still} {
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
	w.quiet(3, with())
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
	if len(w.m.Things) != 0 {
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
	w.wants("gone: program-paused shop.test queue; still: service-down mariadb", r)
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
	w.wants("new: agent-stopped; still: Not known: the programs of shop.test", stopped)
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
	w.wants("new: Nothing is known about the server; still: service-down mariadb", nothing)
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

func TestTheLimitOfADay(t *testing.T) {
	w := newWalk(t)
	mails, looks := 0, 0
	for ; !w.m.Limited(); looks++ {
		if looks > 1000 {
			t.Fatal("there is no limit")
		}
		// One comes and goes all the time.
		if w.look(with(problem("service-down", status.Danger, "", fmt.Sprint(looks/2)))) != "" {
			mails++
		}
	}
	if mails != mostMails {
		t.Fatalf("%d mails", mails)
	}
	started := w.at.At
	// What comes now waits, and is told later if it is still there.
	for w.look(with(dbDown)) == "" {
		if w.at.At-started > 25*time.Hour {
			t.Fatal("no mail comes any more")
		}
	}
	if waited := w.at.At - started; waited < 20*time.Hour || len(w.last.New) != 1 || w.last.New[0].Title != dbDown.Title {
		t.Errorf("after %s: %+v", waited, w.last)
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

// A site that breaks something of its own again and again gets a few mails a day, and leaves the others to the server
// and to other sites. What is new about it is not lost.
func TestASiteCannotUseUpTheMails(t *testing.T) {
	evil := func(site string) []status.Problem {
		return []status.Problem{problem("program-broken", status.Danger, site, "x"), problem(keyBackup, status.Warning, "", site)}
	}
	for i, what := range []string{"its programs", "its backups"} {
		w := newWalk(t)
		// flaps has it break and be well again, as fast as each of these makes a mail, for so many looks.
		flaps := func(looks int, sites []string, always ...status.Problem) (mails int) {
			for at := range looks {
				r := with(always...)
				if at%20 < 10 {
					for _, site := range sites {
						r.Problems = append(r.Problems, evil(site)[i])
					}
				}
				if w.look(r) != "" {
					mails++
				}
			}
			return mails
		}
		if mails := flaps(250, []string{"evil.test"}); mails != mostForSame {
			t.Errorf("%s: %d mails", what, mails)
		}
		// Another site and the server are told as ever.
		w.quiet(3, with())
		other := problem("program-broken", status.Danger, "shop.test", "queue")
		w.quiet(1, with(other))
		if got := w.look(with(other)); !strings.Contains(got, "program-broken shop.test queue") {
			t.Errorf("%s: another site: %q", what, got)
		}
		w.quiet(1, with(other, dbDown, evil("evil.test")[i]))
		got := w.look(with(other, dbDown, evil("evil.test")[i]))
		if !strings.Contains(got, "service-down mariadb") || !strings.Contains(got, "evil.test") {
			t.Errorf("%s: the server, and what goes along: %q", what, got)
		}

		// However many sites do it, the server has its mails.
		w = newWalk(t)
		var sites []string
		for n := range 10 {
			sites = append(sites, fmt.Sprintf("evil%d.test", n))
		}
		mails := 0
		for _, site := range sites {
			mails += flaps(25, []string{site})
		}
		if mails > mostForSites || mails < mostForSites-2 {
			t.Errorf("%s: %d mails by ten sites", what, mails)
		}
		w.quiet(1, with(dbDown))
		if w.look(with(dbDown)) == "" {
			t.Errorf("%s: nothing about the server", what)
		}
	}
}

// A site can fill the disk and empty it, and that is about the server. The same thing makes a few mails a day only.
func TestTheSameThingAgainAndAgain(t *testing.T) {
	w := newWalk(t)
	full, mails := problem("disk-full", status.Danger, "", "/"), 0
	for at := range 250 {
		r := with()
		if at%20 < 10 {
			r = with(full)
		}
		if w.look(r) != "" {
			mails++
		}
	}
	if mails != mostForSame {
		t.Errorf("%d mails", mails)
	}
	w.quiet(3, with())
	w.quiet(1, with(dbDown))
	if got := w.look(with(dbDown)); !strings.Contains(got, "new: service-down mariadb") {
		t.Errorf("something else: %q", got)
	}
}

// The backup of a site by its name.
func TestBackupsOfSites(t *testing.T) {
	backup := func(level string, names ...string) status.Problem { return problem(keyBackup, level, "", names...) }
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

	// Its files are gone, which says more. Then both are over.
	w = newWalk(t)
	w.quiet(6, with(backup(status.Warning, "a.test")))
	w.wants("new: backup-failed a.test", with(backup(status.Warning, "a.test")))
	damaged := problem("site-damaged", status.Danger, "a.test")
	w.quiet(1, with(damaged))
	w.wants("new: site-damaged a.test", with(damaged))
	w.quiet(10, with(damaged))
	w.quiet(3, with())
	w.wants("gone: site-damaged a.test", with())
	for _, key := range append(coversBackup, keyBackup) {
		if status.Keys[key] == "" {
			t.Errorf("there is no key %q", key)
		}
	}
}
