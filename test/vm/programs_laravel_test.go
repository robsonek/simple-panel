//go:build vm

package vm

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tree "golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// programsPage are the pages about the programs of a site in a browser.
type programsPage struct {
	b    *browser
	site string // its path
}

func programsPageOf(t *testing.T, b *browser, spec api.SiteSpec) programsPage {
	t.Helper()
	m := regexp.MustCompile(`<a href="(/sites/\d+)">` + regexp.QuoteMeta(spec.Domain.String()) + `</a>`).FindStringSubmatch(b.get(t, "/sites").body)
	if m == nil {
		t.Fatalf("the panel does not list %s", spec.Domain)
	}
	return programsPage{b, m[1]}
}

func (p programsPage) path() string           { return p.site + "/programs" }
func (p programsPage) own(name string) string { return p.site + "/program/" + name }

// send fills in a form of a page and sends it. A field that is "-" is not checked.
func (p programsPage) send(t *testing.T, page, action string, fields ...string) answer {
	t.Helper()
	form := formOn(t, p.b.get(t, page), action)
	for pair := range slices.Chunk(fields, 2) {
		if form.Set(pair[0], pair[1]); pair[1] == "-" {
			form.Del(pair[0])
		}
	}
	return p.b.post(t, action, form)
}

// fill adds a program with one of the buttons that fill the form, whose text the documentation names.
func (p programsPage) fill(t *testing.T, button, command string) {
	t.Helper()
	m := regexp.MustCompile(`href="([^"]+)">` + regexp.QuoteMeta(button) + `</a>`).FindStringSubmatch(p.b.get(t, p.path()).body)
	if m == nil {
		t.Fatalf("the tab has no button %q", button)
	}
	address, _, _ := strings.Cut(tree.UnescapeString(m[1]), "#")
	job(t, p.b, p.b.confirm(t, p.path(), p.send(t, address, p.path()), "Command: "+command), "Succeeded")
}

func (p programsPage) remove(t *testing.T, name string) {
	t.Helper()
	action := p.own(name) + "/delete"
	job(t, p.b, p.b.confirm(t, action, p.send(t, p.own(name), action), "This deletes the program "+name), "Succeeded")
}

// says waits until a page has these words.
func (p programsPage) says(t *testing.T, what, address string, words ...string) {
	t.Helper()
	if !becomes(2*time.Minute, func() bool {
		page := p.b.get(t, address)
		return page.status == http.StatusOK && !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(tree.UnescapeString(page.body), w) })
	}) {
		t.Fatalf("%s: %s does not say %q: %s", what, address, words, p.b.get(t, address).body)
	}
}

// aMinute is a job that takes as long as it is told, and writes down with which release it begins and that it
// has come to its end.
const aMinute = `<?php

namespace App\Jobs;

use App\Release;
use Illuminate\Contracts\Queue\ShouldQueue;
use Illuminate\Foundation\Queue\Queueable;

class AMinute implements ShouldQueue
{
    use Queueable;

    public $timeout = 80;

    public function __construct(public string $name, public int $seconds) {}

    public function handle(): void
    {
        file_put_contents(storage_path('done'), "{$this->name} begins by ".Release::NUMBER."\n", FILE_APPEND);
        for ($end = microtime(true) + $this->seconds; microtime(true) < $end;) usleep(50000);
        file_put_contents(storage_path('done'), "{$this->name} is done\n", FILE_APPEND);
    }
}
`

const minuteRoute = `
Route::get('/job', function () { App\Jobs\AMinute::dispatch(request('name'), (int) request('s', 0)); return 'queued'; });
`

// TestProgramsWithARealLaravel goes the way of the documentation: a project of Laravel with its queue in
// Redis, deployed with the deploy.php of docs/deployment.md, first with a queue worker and then with
// Horizon. A job of a minute survives each deployment, and runs once.
func TestProgramsWithARealLaravel(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	needSandbox(t)
	needCron(t)
	b := signedInPanel(t)
	outsideNetwork(t)
	phpAsInstalled(t, "8.4")
	spec := phpSpec(t, "example.com", "8.4")
	spec.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	spec.PHP.Preset, spec.PHP.MemoryMB, spec.PHP.MaxExecSec = api.PresetLaravel, 256, 60
	mustApply(t, spec)
	appendTo(t, "/etc/hosts", serverIP+" example.com\n")
	ola := reloadVisitor(t, spec, "ola")
	site := func(command string) string {
		t.Helper()
		out, code := ola.run("set -e\n" + command)
		t.Logf("site$ %s\n%s", strings.TrimSpace(command), out)
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", command, code, out)
		}
		return out
	}
	page := func(path string) string {
		a, err := request("http://example.com"+path, nil)
		return fmt.Sprintf("%d %s%v", a.status, a.body, err)
	}
	pages, redis := programsPageOf(t, b, spec), redisPageOf(t, b, spec)

	// Laravel with its settings, a database, and two Redis as the tab says.
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: parse(t, ident.ParseDBName, "shop"), User: parse(t, ident.ParseDBName, "shop")})
	if err != nil {
		t.Fatal(err)
	}
	site(docBlock(t, "laravel.md", "sh", "getcomposer.org"))
	ola.composer(docBlock(t, "laravel.md", "sh", "create-project"), "rm -rf current")
	redis.add(t, "main", "32", "remove")
	redis.add(t, "second", "32", "refuse")
	const project = "/var/www/example.com/current/"
	settings := strings.NewReplacer("the name of the database", "shop", "its user", "shop", "its password", secret.Password)
	env := string(readOptional(project + ".env"))
	for _, lines := range []string{docBlock(t, "laravel.md", "ini", "APP_ENV"), settings.Replace(docBlock(t, "laravel.md", "ini", "DB_CONNECTION")), redis.copied(t, "lines-env")} {
		env = pastedInto(env, lines)
	}
	put(t, spec, "current/.env", env)
	if !strings.Contains(env, "QUEUE_CONNECTION=redis\n") || !strings.Contains(env, "APP_ENV=production\n") {
		t.Fatalf("the settings: %s", env)
	}
	site(docBlock(t, "laravel.md", "sh", "artisan migrate"))

	// Horizon, with the commands of the page. The provider says who may open it.
	ola.composer(docBlock(t, "laravel.md", "sh", "laravel/horizon"), "")
	if got := page("/horizon"); !strings.HasPrefix(got, "403 ") {
		t.Errorf("before anybody was allowed: %.200s", got)
	}
	provider := string(readOptional(project + "app/Providers/HorizonServiceProvider.php"))
	allowed := regexp.MustCompile(`(?s)return in_array\(.*?\]\);`).ReplaceAllString(provider, "return true;")
	if allowed == provider {
		t.Fatalf("the provider of Horizon is another one than the page says: %s", provider)
	}
	put(t, spec, "current/app/Providers/HorizonServiceProvider.php", allowed)

	// The computer of the developer, and the first deployment.
	dev, server, here := atAComputer(t, spec, ola, site)
	site(docBlock(t, "deployment.md", "sh", "mv --exchange"))
	dev.composer(docBlock(t, "deployment.md", "sh", "composer require"))
	dev.run("mkdir -p app/Jobs; cat >app/Jobs/AMinute.php <<'P'\n" + aMinute + "P\ncat >>routes/web.php <<'P'" + minuteRoute + "P")
	dev.run("cat >deploy.php <<'P'\n" + here.Replace(docBlock(t, "deployment.md", "php", "recipe/laravel.php")) + "P")
	dev.run("git init -q; git remote add origin git@" + server + ":you/shop.git")
	deploy, rollback := docBlock(t, "deployment.md", "sh", "dep deploy\n"), docBlock(t, "deployment.md", "sh", "dep rollback\n")
	release := func(n int) {
		t.Helper()
		dev.run(fmt.Sprintf("echo '<?php namespace App; class Release { const NUMBER = \"release %d\"; }' >app/Release.php; git add -A; git commit -qm 'release %d'; git push -q origin main", n, n))
		began := time.Now()
		dev.run(deploy)
		t.Logf("the deployment of release %d took %s", n, time.Since(began).Round(time.Second))
	}
	release(1)

	done := func() string { return string(readOptional("/var/www/example.com/shared/storage/done")) }
	ask := func(name string, seconds int) {
		t.Helper()
		if got := page("/job?" + url.Values{"name": {name}, "s": {fmt.Sprint(seconds)}}.Encode()); got != "200 queued<nil>" {
			t.Fatalf("the job %s: %.500s", name, got)
		}
	}
	begins := func(name, by string) {
		t.Helper()
		if !becomes(time.Minute, func() bool { return strings.Contains(done(), name+" begins by "+by+"\n") }) {
			t.Fatalf("%s does not begin by %s: %s", name, by, done())
		}
	}
	once := func(name, by string) {
		t.Helper()
		begins(name, by)
		if !becomes(2*time.Minute, func() bool { return strings.Contains(done(), name+" is done\n") }) {
			t.Fatalf("%s is not done: %s", name, done())
		}
		if all := done(); strings.Count(all, name+" begins") != 1 || strings.Count(all, name+" is done") != 1 {
			t.Errorf("%s has not run once: %s", name, all)
		}
	}
	// survives has a job of a minute at work during something that changes the release.
	survives := func(what, program, from, to string, change func()) {
		t.Helper()
		long, next := what+"-long", what+"-next"
		ask(long, 60)
		begins(long, from)
		began := time.Now()
		change()
		if strings.Contains(done(), long+" is done") {
			t.Fatalf("%s took %s, longer than the job", what, time.Since(began))
		}
		pages.says(t, what, pages.own(program), ">Finishing its work</span>", "After that, it starts again.")
		once(long, from)
		pages.says(t, what, pages.own(program), ">Running</span>")
		ask(next, 0)
		once(next, to)
	}

	// 1. A queue worker.
	pages.fill(t, "Fill the form for a queue worker", strings.TrimSpace(docBlock(t, "laravel.md", "sh", "queue:work")))
	pages.says(t, "the worker", pages.path(), ">Running</span>")
	survives("worker-deployment", "queue", "release 1", "release 2", func() { release(2) })
	survives("worker-rollback", "queue", "release 2", "release 1", func() { dev.run(rollback) })
	if out := site("simple-panel site reload"); out != "PHP of this site has been reloaded.\nPrograms that start again with the new files, each once it has finished what it is doing: queue.\n" || !strings.Contains(string(readOptional("/tmp/deployment.md")), "`"+strings.Split(out, "\n")[1]+"`") {
		t.Errorf("simple-panel site reload says %q, and the page something else", out)
	}

	// 2. Horizon in its place.
	pages.fill(t, "Fill the form for Horizon", strings.TrimSpace(docBlock(t, "laravel.md", "sh", "current/artisan horizon")))
	pages.remove(t, "queue")
	running := func(when string) {
		t.Helper()
		if !becomes(time.Minute, func() bool { return strings.Contains(page("/horizon/api/stats"), `"status":"running"`) }) {
			t.Fatalf("%s: Horizon says %.500s", when, page("/horizon/api/stats"))
		}
	}
	running("at first")
	if got := page("/horizon"); !strings.HasPrefix(got, "200 ") || !strings.Contains(got, "Horizon") {
		t.Errorf("the page of Horizon: %.300s", got)
	}
	pages.says(t, "Horizon", pages.own("horizon"), ">Running</span>", "Horizon started successfully")
	survives("horizon-deployment", "horizon", "release 1", "release 3", func() { release(3) })
	running("after a deployment")
	// The second release was left by going back, so it is not taken again.
	survives("horizon-rollback", "horizon", "release 3", "release 1", func() { dev.run(rollback) })
	running("after a rollback")
	survives("horizon-restart", "horizon", "release 1", "release 1", func() {
		action := pages.own("horizon") + "/restart"
		job(t, b, b.agree(t, action, pages.send(t, pages.own("horizon"), action), "This restarts the program horizon"), "Succeeded")
	})
	running("after a restart")

	// 3. A deployment whose migration the code at work cannot live with, as the page says it.
	pausing := strings.Replace(docBlock(t, "deployment.md", "php", "site:pause"), "'queue_program', 'queue'", "'queue_program', 'horizon'", 1)
	dev.run("cat >>deploy.php <<'P'\n" + pausing + "P")
	dev.run(`mkdir -p database/migrations; cat >database/migrations/2026_12_26_000000_breaks.php <<'P'
<?php
return new class extends Illuminate\Database\Migrations\Migration {
    public function up(): void
    {
        $log = storage_path('done');
        file_put_contents($log, "the migration begins\n", FILE_APPEND);
        if (file_exists(storage_path('fails'))) throw new Exception('it fails');
        sleep(8);
        file_put_contents($log, "the migration is done\n", FILE_APPEND);
    }
};
P`)
	paused := docBlock(t, "deployment.md", "sh", "dep deploy -o pause=yes")
	push := func(n int) {
		t.Helper()
		dev.run(fmt.Sprintf("echo '<?php namespace App; class Release { const NUMBER = \"release %d\"; }' >app/Release.php; git add -A; git commit -qm 'release %d'; git push -q origin main", n, n))
	}
	// It fails at first: nobody works then, and visitors see that.
	site("touch shared/storage/fails")
	push(4)
	ask("breaks-first", 20)
	begins("breaks-first", "release 1")
	if out := dev.fails(paused); !strings.Contains(out, "it fails") {
		t.Fatalf("the deployment fails with another reason: %s", out)
	}
	once("breaks-first", "release 1") // before the migration
	if all := done(); strings.Index(all, "breaks-first is done\n") > strings.Index(all, "the migration begins\n") {
		t.Errorf("the migration did not wait for the job: %s", all)
	}
	pages.says(t, "a deployment that has failed", pages.own("horizon"), ">Paused</span>", "simple-panel program start horizon")
	wantPage(t, "a deployment that has failed", b.get(t, "/"), "The program horizon is paused")
	if got := page("/"); !strings.HasPrefix(got, "503 ") {
		t.Errorf("visitors see %.200s", got)
	}
	// Back to how it was.
	dev.run(docBlock(t, "deployment.md", "sh", "dep site:resume"))
	pages.says(t, "resumed", pages.own("horizon"), ">Running</span>")
	if got := page("/"); !strings.HasPrefix(got, "200 ") {
		t.Errorf("visitors see %.200s", got)
	}
	ask("breaks-resumed", 0)
	once("breaks-resumed", "release 1")
	// And repaired.
	site("rm shared/storage/fails")
	push(5)
	ask("breaks-long", 40)
	begins("breaks-long", "release 1")
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		becomes(2*time.Minute, func() bool { return strings.Count(done(), "the migration begins\n") == 2 })
		if got := page("/"); !strings.HasPrefix(got, "503 ") {
			t.Errorf("during the migration visitors see %.200s", got)
		}
	}()
	dev.run(paused)
	<-ended
	once("breaks-long", "release 1")
	all := done()
	if job, migration := strings.Index(all, "breaks-long is done\n"), strings.LastIndex(all, "the migration begins\n"); job > migration {
		t.Errorf("the migration did not wait for the job: %s", all)
	}
	ask("breaks-next", 0)
	once("breaks-next", "release 5")
	pages.says(t, "after the deployment", pages.own("horizon"), ">Running</span>")
	if got := page("/"); !strings.HasPrefix(got, "200 ") {
		t.Errorf("after the deployment visitors see %.200s", got)
	}
	running("after a deployment with a pause")
	// An ordinary one pauses nothing.
	push(6)
	survives("horizon-ordinary", "horizon", "release 5", "release 6", func() { dev.run(deploy) })
	// Nor does it mind that the program is switched off.
	job(t, b, pages.send(t, pages.own("horizon"), pages.own("horizon"), "enabled", "-"), "Succeeded")
	push(7)
	dev.run(deploy)
	pages.says(t, "switched off", pages.own("horizon"), ">Off</span>")
	// Nor that there is none of this name.
	dev.run("cp deploy.php kept.php && sed -i \"s/'queue_program', 'horizon'/'queue_program', 'missing'/\" deploy.php && grep -q \"'missing'\" deploy.php")
	push(8)
	if out := dev.run(strings.TrimSpace(deploy) + " -v"); !strings.Contains(out, "there is no program \"missing\"") {
		t.Errorf("a deployment without the program: %s", out)
	}
	dev.run("mv kept.php deploy.php")
	action := pages.own("horizon")
	job(t, b, b.confirm(t, action, pages.send(t, action, action, "enabled", "on"), "This switches the program horizon"), "Succeeded")
	pages.says(t, "switched on", action, ">Running</span>")
	running("after it was switched on")

	if out := site("php current/artisan queue:failed"); !strings.Contains(out, "No failed jobs found") {
		t.Errorf("failed jobs: %s", out)
	}
	for _, address := range []string{pages.site + "/server", "/"} {
		if body := b.get(t, address).body; strings.Contains(body, "The program") {
			t.Errorf("%s has something to say about a program: %s", address, body)
		}
	}
	checkHealthy(t, spec)
}

// checkQueueBecomesAProgram is what somebody does after the upgrade whose queue is the work of a cron job, as
// docs/laravel.md has said before there were programs.
func checkQueueBecomesAProgram(t *testing.T, b *browser, spec api.SiteSpec, cronJob int64) {
	t.Helper()
	pages, home := programsPageOf(t, b, spec), "/var/www/"+spec.Domain.String()+"/"
	asked := 0
	works := func(when string, limit time.Duration) {
		t.Helper()
		asked++
		name := fmt.Sprintf("job%d", asked)
		put(t, spec, "jobs/"+name+".job", "0")
		if !becomes(limit, func() bool { return strings.Contains(string(readOptional(home+"done.txt")), name+" by one\n") }) {
			t.Errorf("%s: nobody does the work: %q", when, readOptional(home+"done.txt"))
		}
		if n := strings.Count(string(readOptional(home+"done.txt")), name+" by"); n > 1 {
			t.Errorf("%s: %s was done %d times", when, name, n)
		}
	}
	works("the cron job from before", 90*time.Second)
	put(t, spec, "jobs/long.job", "60") // the cron job is at it when it has to go
	within(t, 90*time.Second, "the cron job begins the long one", exists(home+"jobs/long.job.taken"))
	wantPage(t, "the tab after the upgrade", b.get(t, pages.path()), "This site has no programs.")
	const both = "This site also has a cron job that works on the queue."
	wantPage(t, "the filled form", b.get(t, pages.path()+"?fill=queue"), both)
	pages.fill(t, "Fill the form for a queue worker", strings.TrimSpace(docBlock(t, "laravel.md", "sh", "queue:work")))
	pages.says(t, "both", pages.path(), ">Running</span>", both)
	works("both", 20*time.Second)
	// It is only disabled at first, or a deletion would cut the long one off.
	cron, action := pages.site+"/cron", fmt.Sprintf("%s/cron/%d", pages.site, cronJob)
	stop := `action="` + action + `/stop"`
	job(t, b, pages.send(t, cron, action+"/enable"), "Succeeded")
	if done := string(readOptional(home + "done.txt")); strings.Contains(done, "long") {
		t.Errorf("the long one was over before the cron job was disabled: %q", done)
	}
	wantPage(t, "the disabled cron job", b.get(t, cron), ">Disabled</span>", stop)
	within(t, 90*time.Second, "its last run ends", func() bool { return !strings.Contains(b.get(t, cron).body, stop) })
	if done := string(readOptional(home + "done.txt")); strings.Count(done, "long by one\n") != 1 {
		t.Errorf("the long one was cut off: %q", done)
	}
	action += "/delete"
	job(t, b, b.confirm(t, action, pages.send(t, cron, action), "This deletes the cron job"), "Succeeded")
	if page := b.get(t, pages.path()); strings.Contains(page.body, both) {
		t.Errorf("after the deletion: %s", page.body)
	}
	works("only the program", 20*time.Second)
	checkHealthy(t, spec)
}
