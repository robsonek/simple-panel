//go:build vm

package vm

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tree "golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// artisanLike is an artisan with only one command, the worker of a queue. A job is a file with the seconds
// that it takes. Two workers at the same time never take the same one.
const artisanLike = `<?php
if (($argv[1] ?? '') !== 'queue:work') { fwrite(STDERR, "There is no such command.\n"); exit(1); }
chdir(__DIR__ . '/..');
pcntl_async_signals(true);
$ends = false;
pcntl_signal(SIGTERM, function () use (&$ends) { $ends = true; });
$release = trim(file_get_contents('release'));
echo "worker of $release with ", implode(' ', array_slice($argv, 2)), " begins\n";
while (!$ends) {
    foreach (glob('jobs/*.job') as $job) {
        if (!@rename($job, "$job.taken")) continue;
        $seconds = (float) file_get_contents("$job.taken");
        for ($end = microtime(true) + $seconds; microtime(true) < $end;) usleep(20000);
        file_put_contents('done.txt', basename($job, '.job') . " by $release\n", FILE_APPEND);
        if ($ends) break;
    }
    if (in_array('--stop-when-empty', $argv)) break;
    usleep(50000);
}
echo "worker of $release ends\n";
`

// formOn returns what a browser would send for the form with this action.
func formOn(t *testing.T, page answer, action string) url.Values {
	t.Helper()
	doc, err := tree.Parse(strings.NewReader(page.body))
	if err != nil {
		t.Fatal(err)
	}
	attribute := func(n *tree.Node, name string) (value string, has bool) {
		i := slices.IndexFunc(n.Attr, func(a tree.Attribute) bool { return a.Key == name })
		if i < 0 {
			return "", false
		}
		return n.Attr[i].Val, true
	}
	for form := range doc.Descendants() {
		if to, _ := attribute(form, "action"); form.Data != "form" || to != action {
			continue
		}
		fields := url.Values{}
		for n := range form.Descendants() {
			if _, off := attribute(n, "disabled"); off && n.Data == "fieldset" {
				t.Fatalf("the form for %s is disabled: %s", action, page.body)
			}
			name, _ := attribute(n, "name")
			kind, _ := attribute(n, "type")
			_, checked := attribute(n, "checked")
			if n.Data == "input" && (kind != "checkbox" && kind != "radio" || checked) {
				value, _ := attribute(n, "value")
				fields.Add(name, value)
			}
		}
		return fields
	}
	t.Fatalf("no form for %s: %d %s", action, page.status, page.body)
	return nil
}

// TestProgramsInThePanel does with the pages of the panel all that somebody does with programs: adds one with
// the button for a queue worker and one of his own, looks at them, changes and breaks them, deletes one, and
// restores the site.
func TestProgramsInThePanel(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	b := signedInPanel(t)
	needBackups(t)
	spec := phpSpec(t, "app.test", "8.4")
	spec.PHP.Preset, spec.PublicDir = api.PresetLaravel, parse(t, ident.ParsePublicDir, "current/public")
	mustApply(t, spec)
	put(t, spec, "current/public/index.php", "<?php echo 'app';")
	put(t, spec, "current/artisan", artisanLike)
	put(t, spec, "release", "one")
	put(t, spec, "jobs/none", "")
	put(t, spec, "bot.php", `<?php echo "bot begins: $argv[1]\n"; while (true) sleep(1);`)

	var site, path string
	find := func() {
		t.Helper()
		m := regexp.MustCompile(`<a href="(/sites/\d+)">app\.test</a>`).FindStringSubmatch(b.get(t, "/sites").body)
		if m == nil {
			t.Fatal("the panel does not list the site")
		}
		site, path = m[1], m[1]+"/programs"
	}
	find() // which takes it over
	own := func(name string) string { return site + "/program/" + name }
	// send fills in a form of a page and sends it. A field that is "-" is not checked.
	send := func(page, action string, fields ...string) answer {
		t.Helper()
		form := formOn(t, b.get(t, page), action)
		for pair := range slices.Chunk(fields, 2) {
			if form.Set(pair[0], pair[1]); pair[1] == "-" {
				form.Del(pair[0])
			}
		}
		return b.post(t, action, form)
	}
	confirmed := func(question answer, action, want string) {
		t.Helper()
		job(t, b, b.confirm(t, action, question, want), "Succeeded")
	}
	restart := func(name string) {
		t.Helper()
		action := own(name) + "/restart"
		job(t, b, b.agree(t, action, send(own(name), action), "This restarts the program "+name+" of app.test. It may first finish what it is doing, for which it has "), "Succeeded")
	}
	done := func() string {
		data, _ := os.ReadFile("/var/www/app.test/done.txt") // there is none before the first job
		return string(data)
	}
	started := func(name string) string { return property(t, programUnit(spec, name), "InvocationID") }
	says := func(what, address string, words ...string) {
		t.Helper()
		if !becomes(time.Minute, func() bool {
			page := b.get(t, address)
			return page.status == http.StatusOK && !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(tree.UnescapeString(page.body), w) })
		}) {
			t.Fatalf("%s: %s does not say %q: %s", what, address, words, b.get(t, address).body)
		}
	}
	// The dashboard has words of its own, and the overview those of the tab, which are none of these if label is empty.
	everywhere := func(what, words, label string) {
		t.Helper()
		if page := b.get(t, "/"); page.status != http.StatusOK || strings.Contains(tree.UnescapeString(page.body), words) != (label != "") {
			t.Errorf("%s: the dashboard says %q: %t, want %t: %s", what, words, label == "", label != "", page.body)
		}
		page := b.get(t, site+"/server")
		for _, one := range []string{"Paused", "Broken", "Does not run", "Other settings", "Change not finished", "Not on the server"} {
			if says := strings.Contains(page.body, ">"+one+"</span>"); page.status != http.StatusOK || says != (one == label) {
				t.Errorf("%s: the overview says %q: %t, want %q: %s", what, one, says, label, page.body)
			}
		}
	}

	// The button fills the form. Nothing runs before the code.
	wantPage(t, "a site without programs", b.get(t, path), "This site has no programs.", `href="`+path+`?fill=queue#add-program"`, `href="`+path+`?fill=horizon#add-program"`)
	question := send(path+"?fill=queue", path)
	if exists("/etc/systemd/system/" + programUnit(spec, "queue"))() {
		t.Error("it was added without a code")
	}
	confirmed(question, path, "Command: php current/artisan queue:work --max-time=3600")
	confirmed(send(path, path, "name", "bot", "command", "php bot.php '<b>one & two</b>'", "minutes", "1"), path, "This adds the program bot to app.test. It runs all the time as the user "+spec.User.String())
	says("the list", path, ">queue</a>", ">bot</a>", ">Running</span>", "MB of memory")
	says("the page of the worker", own("queue"), ">Running</span>", "worker of one with --max-time=3600 begins")
	says("the page of the bot", own("bot"), "bot begins: <b>one & two</b>")
	if page := b.get(t, own("bot")); strings.Contains(page.body, "<b>one") {
		t.Errorf("the output is part of the page: %s", page.body)
	}
	says("the log again", own("queue")+"/log", "worker of one", `id="state-queue" hx-swap-oob="true"`)
	says("the states again", path+"/states", `id="state-queue" hx-swap-oob="true"`, `id="state-bot" hx-swap-oob="true"`)
	everywhere("two that run", "The program", "")
	checkHealthy(t, spec)

	// A restart in the middle of a job.
	put(t, spec, "jobs/long.job", "12")
	within(t, 10*time.Second, "the job begins", exists("/var/www/app.test/jobs/long.job.taken"))
	put(t, spec, "release", "two")
	bot := started("bot")
	restart("queue")
	says("while it finishes", own("queue"), ">Finishing its work</span>", "at the latest", "After that, it starts again.")
	if done() != "" {
		t.Errorf("the job is done already: %q", done())
	}
	says("after that", own("queue"), "worker of two with --max-time=3600 begins", ">Running</span>")
	if done() != "long by one\n" {
		t.Errorf("the job: %q", done())
	}

	// Another command. The other program goes on.
	confirmed(send(own("queue"), own("queue"), "command", "php current/artisan queue:work --tries=3", "minutes", "2"), own("queue"), "Until now:")
	says("with another command", own("queue"), "worker of two with --tries=3 begins", ">Running</span>")
	if started("bot") != bot {
		t.Error("the bot was started again as well")
	}
	// A new release is a matter of simple-panel site reload, as the page says.
	put(t, spec, "release", "three")
	asSite(t, spec, reloadCommand)
	says("after a reload", own("queue"), "worker of three with --tries=3 begins")
	within(t, time.Minute, "the bot starts again as well", func() bool { now := started("bot"); return now != "" && now != bot })

	// The bot has nothing to do with the project any more, for which nobody has to confirm anything.
	bot = started("bot")
	job(t, b, send(own("bot"), own("bot"), "newcode", "-"), "Succeeded")
	says("the bot is apart", own("bot"), "It is not restarted for new code.", ">Running</span>")
	asSite(t, spec, reloadCommand)
	time.Sleep(3 * time.Second)
	if started("bot") != bot {
		t.Error("the bot was started again although it is apart")
	}
	if form := formOn(t, b.get(t, own("bot")), own("bot")); form.Has("newcode") {
		t.Errorf("the form of the bot: %v", form)
	}
	job(t, b, send(own("bot"), own("bot"), "newcode", "on"), "Succeeded")

	// A deployment has paused the worker, and somebody has forgotten that.
	if out := asSite(t, spec, programCommand+"stop queue"); !strings.Contains(out, "queue is paused.") {
		t.Errorf("%q", out)
	}
	says("a pause", own("queue"), ">Paused</span>", `until the site starts it again with <code>simple-panel program start queue</code>, or somebody restarts it on its page.`)
	says("a pause", path, ">Paused</span>")
	everywhere("a pause", "The program queue is paused", "Paused")
	put(t, spec, "jobs/waits.job", "0")
	confirmed(send(own("queue"), own("queue")+"/restart"), own("queue")+"/restart", "This ends the pause.")
	within(t, 20*time.Second, "it works after the pause", func() bool { return strings.Contains(done(), "waits by three\n") })
	says("after the pause", own("queue"), ">Running</span>")
	everywhere("after the pause", "The program queue", "")

	// One that cannot run.
	confirmed(send(own("bot"), own("bot"), "command", "php missing.php"), own("bot"), "Command: php missing.php")
	says("a broken one", own("bot"), ">Broken</span>", "Could not open input file: missing.php", "exit code 1", "It ends with an error right after each start")
	everywhere("a broken one", "The program bot is broken", "Broken")
	wantPage(t, "the way to it", b.get(t, "/"), `href="`+own("bot")+`"`, "The last end was with exit code 1.")
	confirmed(send(own("bot"), own("bot"), "command", "php bot.php again"), own("bot"), "Command: php missing.php")
	says("repaired", own("bot"), "bot begins: again", ">Running</span>")
	everywhere("repaired", "The program bot", "")

	// Off without a code, and on with one.
	job(t, b, send(own("bot"), own("bot"), "enabled", "-"), "Succeeded")
	says("switched off", own("bot"), ">Off</span>")
	if state := property(t, programUnit(spec, "bot"), "ActiveState"); state != "inactive" {
		t.Errorf("the bot is %s", state)
	}
	everywhere("switched off", "The program bot", "")
	checkHealthy(t, spec)
	confirmed(send(own("bot"), own("bot"), "enabled", "on"), own("bot"), "This switches the program bot of app.test on.")
	says("switched on", own("bot"), ">Running</span>")

	// One that does not want to end is cut off at the time that the page names, also if somebody gives it other
	// minutes meanwhile. They count from the next time on.
	put(t, spec, "late.php", `<?php pcntl_signal(SIGTERM, SIG_IGN); echo "late begins\n"; while (true) usleep(100000);`)
	confirmed(send(path, path, "name", "late", "command", "php late.php", "minutes", "1"), path, "This adds the program late to app.test.")
	says("the late one", own("late"), "late begins", ">Running</span>")
	until := func(what string) (at time.Time) {
		t.Helper()
		within(t, 10*time.Second, what+": the page names a time", func() bool {
			m := regexp.MustCompile(`, until <time datetime="([^"]+)">[^<]*</time> at the latest`).FindStringSubmatch(b.get(t, own("late")).body)
			if m == nil {
				return false
			}
			at = parse(t, func(text string) (time.Time, error) { return time.Parse(time.RFC3339, text) }, m[1])
			return true
		})
		return at
	}
	process := property(t, programUnit(spec, "late"), "MainPID")
	restart("late")
	first := until("asked to end")
	if left := time.Until(first); left < 40*time.Second || left > 62*time.Second {
		t.Errorf("a program with a minute has %s", left)
	}
	job(t, b, send(own("late"), own("late"), "minutes", "180"), "Succeeded")
	if at := until("with other minutes"); !at.Equal(first) {
		t.Errorf("other minutes have moved the end from %s to %s", first, at)
	}
	wantPage(t, "with other minutes", b.get(t, own("late")), "another time only counts from the next time on that it has to end")
	wantPage(t, "the question", send(own("late"), own("late")+"/delete"), "for which it has time until "+first.Format(`<time datetime="`+time.RFC3339+`">2 Jan 2006, 15:04 UTC</time>`), "switch it off first")
	within(t, 90*time.Second, "it was cut off", func() bool { return property(t, programUnit(spec, "late"), "MainPID") != process })
	endsAsSaid(t, "with other minutes", first, time.Now())
	says("after that", own("late"), ">Running</span>")
	restart("late")
	next := until("asked again")
	if left := time.Until(next); left < 179*time.Minute || left > 181*time.Minute {
		t.Errorf("the new minutes do not count the next time: %s", left)
	}
	job(t, b, send(own("late"), own("late"), "minutes", "1"), "Succeeded")
	if at := until("with fewer minutes"); !at.Equal(next) {
		t.Errorf("fewer minutes have moved the end from %s to %s", next, at)
	}
	confirmed(send(own("late"), own("late")+"/delete"), own("late")+"/delete", "This deletes the program late of app.test")

	// The server gets other programs past the panel, as with an older backup that root restores.
	mustSetPrograms(t, spec, []string{"bot 30 php bot.php past", "found 1 php bot.php found"})
	says("another one", path, "php bot.php past", ">Other settings</span>", "The panel has other settings for this program than the server:", ">Command: <code>php bot.php again</code></li>", ">Time to finish its work: 1 minute.</li>", "Only on the server", ">found</a>")
	everywhere("another one", "The program bot has other settings on the server than in the panel", "Other settings")
	bot = started("bot")
	job(t, b, send(own("queue"), own("queue"), "minutes", "3"), "Succeeded")
	if out := programOutput(t, spec, "bot"); out.Command != "php bot.php past" || started("bot") != bot {
		t.Errorf("a change of another program has changed this one: %+v", out.Program)
	}
	if out := programOutput(t, spec, "queue"); out.StopMinutes != 3 {
		t.Errorf("the change itself: %+v", out.Program)
	}
	// The form has what runs, so whoever saves another time changes only that.
	if form := formOn(t, b.get(t, own("bot")), own("bot")); form.Get("command") != "php bot.php past" || form.Get("minutes") != "30" {
		t.Errorf("the form of a program that is different: %v", form)
	}
	confirmed(send(path, path+"/apply"), path+"/apply", "Command: php bot.php again")
	says("applied again", own("bot"), "bot begins: again", ">Running</span>")
	everywhere("applied again", "The program bot", "")
	job(t, b, send(own("found"), own("found")), "Succeeded") // taken over as it is
	if page := b.get(t, path); strings.Contains(page.body, "Only on the server") {
		t.Errorf("taken over: %s", page.body)
	}
	// A web process that adds one without having seen the one that is there.
	name := parse(t, ident.ParseProgramName, "found")
	unseen := api.ProgramsApply{Site: spec.Domain, User: spec.User, Remove: []ident.ProgramName{}, New: []ident.ProgramName{name}, Programs: []api.Program{{Name: name, Command: "x", StopMinutes: 1}}}
	if _, err := call[struct{}](t, api.OpProgramsApply, unseen); err == nil || !strings.Contains(err.Error(), "the server has the program found of app.test already") {
		t.Errorf("a new one with the name of one that is there: %v", err)
	}

	// One that is switched off, but still at work, loses its job if it goes. The question says so.
	put(t, spec, "jobs/lost.job", "300")
	within(t, 10*time.Second, "the job begins", exists("/var/www/app.test/jobs/lost.job.taken"))
	job(t, b, send(own("queue"), own("queue"), "enabled", "-"), "Succeeded")
	says("at work although it is off", own("queue"), "at the latest", "After that, it stays off.")
	question = send(own("queue"), own("queue")+"/delete")
	wantPage(t, "at work although it is off", question, "It still finishes its work, for which it has time until ", "A deletion cuts that off after 30 seconds.", "It is switched off.")
	confirmed(send(own("queue"), own("queue"), "enabled", "on"), own("queue"), "This switches the program queue of app.test on.")
	job(t, b, send(own("queue"), own("queue"), "minutes", "3"), "Succeeded")

	// Two that go: with the code, and at once.
	for _, name := range []string{"found", "bot"} {
		confirmed(send(own(name), own(name)+"/delete"), own(name)+"/delete", "This deletes the program "+name+" of app.test")
		if page := b.get(t, own(name)); page.status != http.StatusNotFound {
			t.Errorf("its page: %d", page.status)
		}
		if left, _ := filepath.Glob("/etc/simple-panel/programs/" + spec.User.String() + "/" + name + ".*"); len(left) > 0 || exists("/etc/systemd/system/"+programUnit(spec, name))() || exists(programLog(spec, name))() {
			t.Errorf("left of %s: %q", name, left)
		}
	}
	checkHealthy(t, spec)

	// The site is deleted as root does it, and comes back with the button.
	mustRun(t, "backup", "run", "--site", "app.test")
	good := siteBackups(t, spec).Snapshots[0]
	backup := good.Place + " " + good.ID
	wantPage(t, "the question of a restore", send(site+"/backups", site+"/backups/restore", "backup", backup, "what", "both"), "Cut off:</strong> what its programs do not finish within 30 seconds.")
	back := func(when, from string) {
		t.Helper()
		const restore = "/backups/restore/app.test"
		form := url.Values{"version": {versionOn(t, b.get(t, from))}, "backup": {backup}}
		job(t, b, b.confirm(t, restore, b.post(t, restore, form), "Runs again:</strong> its programs"), "Succeeded")
		find()
		says(when, path, ">queue</a>", "php current/artisan queue:work --tries=3", ">Running</span>")
		page := b.get(t, path)
		if text := page.body; strings.Contains(text, "nly on the server") || strings.Contains(text, "ot on the server") || strings.Contains(text, "programs/apply") || strings.Contains(text, ">bot</a>") {
			t.Errorf("%s: the tab: %s", when, text)
		}
		// It is a program of the panel, which can be changed like any other.
		if form := formOn(t, b.get(t, own("queue")), own("queue")); form.Get("minutes") != "3" {
			t.Errorf("%s: the form has %v", when, form)
		}
		job(t, b, send(own("queue"), own("queue"), "minutes", "4"), "Succeeded")
		job(t, b, send(own("queue"), own("queue"), "minutes", "3"), "Succeeded")
		put(t, spec, "jobs/again.job", "0")
		within(t, 20*time.Second, when+": the worker works", func() bool { return strings.Contains(done(), "again by three\n") })
		checkHealthy(t, spec)
	}
	afterRestoreBackup(t)
	mustRun(t, "site", "delete", "app.test", "--yes")
	back("listed", site+"/backups")

	// The panel does not know the site any more either.
	afterRestoreBackup(t)
	mustRun(t, "site", "delete", "app.test", "--yes")
	b.confirmDeletion(t, site, b.get(t, site+"/settings"), "app.test")
	back("not listed", "/backups/restore/app.test")
	checkNoLeftovers(t)
}
