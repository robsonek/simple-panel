//go:build vm

package vm

import (
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// These tests do with a real Laravel and a real WordPress what the tab Redis says: they take the lines from
// the page and put them where the page wants them.

// redisPage is the tab Redis of a site in a browser.
type redisPage struct {
	b    *browser
	path string
}

func redisPageOf(t *testing.T, b *browser, spec api.SiteSpec) redisPage {
	t.Helper()
	m := regexp.MustCompile(`<a href="(/sites/\d+)">` + regexp.QuoteMeta(spec.Domain.String()) + `</a>`).FindStringSubmatch(b.get(t, "/sites").body)
	if m == nil {
		t.Fatalf("the panel does not list %s", spec.Domain)
	}
	return redisPage{b, m[1] + "/redis"}
}

// set sends one of the two forms with settings.
func (p redisPage) set(t *testing.T, action, name, memory, full string) (log []string) {
	t.Helper()
	form := url.Values{"redis_version": {p.b.fieldOf(t, p.path, "redis_version")}, "name": {name}, "memory": {memory}, "full": {full}}
	return p.b.does(t, name+" "+memory+" "+full, action, form)
}

func (p redisPage) add(t *testing.T, name, memory, full string) []string {
	t.Helper()
	return p.set(t, p.path, name, memory, full)
}

func (p redisPage) change(t *testing.T, name, memory, full string) {
	t.Helper()
	p.set(t, p.path+"/"+name, name, memory, full)
}

func (p redisPage) remove(t *testing.T, name string) {
	t.Helper()
	action := p.path + "/" + name + "/remove"
	question := p.b.post(t, action, url.Values{"redis_version": {p.b.fieldOf(t, p.path, "redis_version")}})
	job(t, p.b, p.b.confirm(t, action, question, "This removes Redis "+name), "Succeeded")
}

// copied is what the button copies that is about an element.
func (p redisPage) copied(t *testing.T, id string) string {
	t.Helper()
	page := p.b.get(t, p.path)
	m := regexp.MustCompile(`(?s)<(?:pre|code)[^>]* id="` + id + `">(.*?)</(?:pre|code)>`).FindStringSubmatch(page.body)
	if m == nil || !strings.Contains(page.body, `data-copy="`+id+`"`) {
		t.Fatalf("the tab has no %s: %s", id, page.body)
	}
	return html.UnescapeString(m[1])
}

// pastedInto puts lines such as NAME=value into a file in place of those with the same names, as the page says.
func pastedInto(env, lines string) string {
	for line := range strings.Lines(strings.TrimSpace(lines) + "\n") {
		name, _, _ := strings.Cut(line, "=")
		present := regexp.MustCompile(`(?m)^(# )?` + name + `=.*\n`)
		if !present.MatchString(env) {
			env = strings.TrimRight(env, "\n") + "\n" + line
			continue
		}
		env = present.ReplaceAllLiteralString(env, line)
	}
	return env
}

// guest is a visitor with cookies.
type guest struct {
	t      *testing.T
	client *http.Client
	site   string
}

func newGuest(t *testing.T, site string) guest {
	client := *httpClient
	client.Jar = &allCookies{map[string]*http.Cookie{}}
	return guest{t, &client, site}
}

func (g guest) get(path string) string {
	g.t.Helper()
	resp, err := g.client.Get("http://" + g.site + path)
	if err != nil {
		g.t.Fatalf("%s%s: %v", g.site, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		g.t.Fatal(err)
	}
	return fmt.Sprintf("%d %.300s", resp.StatusCode, body)
}

func (g guest) wants(when, path, want string) {
	g.t.Helper()
	if got := g.get(path); got != want {
		g.t.Errorf("%s: %s says %q, want %q", when, path, got, want)
	}
}

// laravelRoutes are pages of a project that use the cache, the session and the queue in the way of Laravel.
const laravelRoutes = `
Route::get('/login', function () { session(['user' => request('user')]); return 'hello'; });
Route::get('/who', fn () => session('user', 'nobody'));
Route::get('/remember', function () { Illuminate\Support\Facades\Cache::put('thing', request('value'), 3600); return 'ok'; });
Route::get('/remembered', fn () => Illuminate\Support\Facades\Cache::get('thing', 'nothing'));
Route::get('/fill', function () {
    for ($i = 0; $i < 1000; $i++) Illuminate\Support\Facades\Cache::put(request('of').$i, random_bytes(10000), 3600);
    return 'ok';
});
Route::get('/work', function () {
    $name = request('name');
    dispatch(function () use ($name) { file_put_contents('/var/www/shop.test/worked', $name."\n", FILE_APPEND); });
    return 'queued';
});
`

// fillToTheBrim writes smaller and smaller values until not even an empty one is taken.
func fillToTheBrim(t *testing.T, spec api.SiteSpec, name string) {
	t.Helper()
	asSite(t, spec, `python3 - <<'END'
import socket
s = socket.socket(socket.AF_UNIX); s.connect("`+redisSocket(t, spec, name)+`"); f = s.makefile("rb")
n, size = 0, 10000
while size > 0:
    n += 1
    key, value = b"brim%d" % n, b"x" * size
    s.sendall(b"*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n" % (len(key), key, len(value), value))
    if not f.readline().startswith(b"+OK"): size //= 2
END`)
	if status := redisStatus(t, spec, name); !status.Refusing {
		t.Errorf("it is not full: %+v", status)
	}
}

// phpAsInstalled brings the packages that the panel installs for a version of PHP, among them phpredis.
func phpAsInstalled(t *testing.T, version string) {
	t.Helper()
	packages := apt.PHPPackages(parse(t, ident.ParsePHPVersion, version))
	if !slices.Contains(packages, "php"+version+"-redis") {
		t.Fatalf("the panel does not install phpredis: %q", packages)
	}
	aptGet(t, "update")
	if err := apt.InstallMinimal(t.Context(), sysruntest.Changer{Runner: sysrun.Exec{}}, func(string) {}, packages...); err != nil {
		t.Fatal(err)
	}
}

// sessionKey is a session of Laravel in Redis.
var sessionKey = regexp.MustCompile(`(?m)-cache-[A-Za-z0-9]{40}$`)

func TestRedisWithARealLaravel(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	needSandbox(t)
	needCron(t)
	b := panelWithRules(t)
	outsideNetwork(t)
	phpAsInstalled(t, "8.4")
	spec := phpSpec(t, "shop.test", "8.4")
	spec.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	spec.PHP.Preset, spec.PHP.MemoryMB, spec.PHP.MaxExecSec = api.PresetLaravel, 256, 60
	mustApply(t, spec)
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
	site(docBlock(t, "laravel.md", "sh", "getcomposer.org"))
	ola.composer(docBlock(t, "laravel.md", "sh", "create-project"), "rm -rf current")
	const project = "/var/www/shop.test/current/"
	put(t, spec, "current/routes/web.php", string(readOptional(project+"routes/web.php"))+laravelRoutes)
	clean := string(readOptional(project + ".env"))
	configCache := docBlock(t, "laravel.md", "sh", "config:cache")
	// uses gives the project these settings in the way of the page.
	uses := func(env string) {
		t.Helper()
		put(t, spec, "current/.env", env)
		site(configCache)
		site("simple-panel site reload")
		eventually(t, "the project has its new settings", func() bool {
			return strings.HasPrefix(newGuest(t, "shop.test").get("/who"), "200 ")
		})
	}
	keys := func(name string) string {
		t.Helper()
		// Laravel keeps the cache in the database with the number 1, and all else in the first one.
		return inRedis(t, spec, name, "KEYS", "*") + "\n" + strings.TrimSpace(asSite(t, spec, redisCommand(t, spec, name, "-n", "1", "KEYS", "*")))
	}
	fill := func(g guest, of string, times int) {
		t.Helper()
		for i := range times {
			if got := g.get(fmt.Sprintf("/fill?of=%s%d-", of, i)); got != "200 ok" {
				t.Fatalf("filling the cache: %s", got)
			}
		}
	}
	work := func() string {
		t.Helper()
		return site("php current/artisan queue:work --stop-when-empty\ncat worked 2>/dev/null || true")
	}
	const jobs = "queues:default"
	tab := redisPageOf(t, b, spec)

	// 1. Only a cache, in a project that has used Redis for all before, which the page warns of.
	tab.add(t, "main", "16", "remove")
	wantPage(t, "a cache only", b.get(t, tab.path), "<code>SESSION_DRIVER=redis</code> or <code>QUEUE_CONNECTION=redis</code>, sessions and jobs would land in this Redis, which can remove them")
	lines := tab.copied(t, "lines-env")
	if strings.Contains(lines, "SESSION_DRIVER") || strings.Contains(lines, "QUEUE_CONNECTION") {
		t.Fatalf("the lines for a cache: %s", lines)
	}
	before := pastedInto(clean, "SESSION_DRIVER=redis\nQUEUE_CONNECTION=redis\nREDIS_PASSWORD=secret\nREDIS_HOST=10.0.0.5\n")
	uses(pastedInto(before, lines))
	g := newGuest(t, "shop.test")
	g.wants("without the warning", "/login?user=ola", "200 hello")
	g.wants("without the warning", "/work?name=lost", "200 queued")
	if !strings.Contains(keys("main"), jobs) {
		t.Errorf("the job is not in the only Redis: %s", keys("main"))
	}
	fill(g, "a", 4)
	if who, waiting := g.get("/who"), strings.Contains(keys("main"), jobs); who == "200 ola" && waiting {
		t.Errorf("the warning is wrong: with a full cache there are the session, %q, and the job, %t", who, waiting)
	} else {
		t.Logf("with a full cache: %q, and the job waits: %t", who, waiting)
	}
	// With what the warning says.
	uses(pastedInto(pastedInto(before, lines), "SESSION_DRIVER=database\nQUEUE_CONNECTION=database\n"))
	g = newGuest(t, "shop.test")
	g.wants("a cache only", "/login?user=ola", "200 hello")
	g.wants("a cache only", "/remember?value=one", "200 ok")
	g.wants("a cache only", "/remembered", "200 one")
	g.wants("a cache only", "/work?name=first", "200 queued")
	fill(g, "b", 4)
	g.wants("a full cache", "/who", "200 ola")
	if worked := work(); !strings.HasSuffix(worked, "first\n") {
		t.Errorf("the queue: %q", worked)
	}
	if status := redisStatus(t, spec, "main"); status.Evicted == 0 || status.Refusing {
		t.Errorf("the cache is not full: %+v", status)
	}

	// 2. Only one that refuses new data. A cache in it would keep new jobs out.
	inRedis(t, spec, "main", "FLUSHALL")
	tab.change(t, "main", "16", "refuse")
	wantPage(t, "a queue only", b.get(t, tab.path), "<code>CACHE_STORE=redis</code>, the cache would fill this Redis, which then takes no new jobs and sessions")
	lines = tab.copied(t, "lines-env")
	uses(pastedInto(pastedInto(clean, "CACHE_STORE=redis\n"), lines))
	g = newGuest(t, "shop.test")
	for i := 0; i < 4 && g.get(fmt.Sprintf("/fill?of=c%d-", i)) == "200 ok"; i++ {
	}
	fillToTheBrim(t, spec, "main")
	for _, path := range []string{"/work?name=refused", "/login?user=late"} {
		if got := newGuest(t, "shop.test").get(path); !strings.HasPrefix(got, "500 ") {
			t.Errorf("the warning is wrong: with a full Redis, %s says %q", path, got)
		}
	}
	inRedis(t, spec, "main", "FLUSHALL")
	uses(pastedInto(pastedInto(clean, "CACHE_STORE=database\n"), lines))
	g = newGuest(t, "shop.test")
	g.wants("a queue only", "/login?user=ola", "200 hello")
	g.wants("a queue only", "/remember?value=two", "200 ok")
	g.wants("a queue only", "/work?name=second", "200 queued")
	if now := keys("main"); !strings.Contains(now, jobs) || strings.Contains(now, "thing") {
		t.Errorf("a queue only: %s", now)
	}
	g.wants("a queue only", "/who", "200 ola")
	g.wants("a queue only", "/remembered", "200 two")
	if worked := work(); !strings.HasSuffix(worked, "second\n") {
		t.Errorf("the queue: %q", worked)
	}

	// 3. Both, as the page proposes it.
	tab.remove(t, "main")
	tab.add(t, "main", "16", "remove")
	tab.add(t, "second", "16", "refuse")
	uses(pastedInto(clean, tab.copied(t, "lines-env")))
	config := string(readOptional(project + "config/database.php"))
	redisPart := strings.Index(config, "'redis' => [")
	if redisPart < 0 {
		t.Fatal("config/database.php has no section 'redis'")
	}
	cachePart := strings.Index(config[redisPart:], "'cache' => [")
	host := regexp.MustCompile(`(?m)^( *)'host' => .*$`).FindStringSubmatchIndex(config[redisPart+cachePart:])
	if cachePart < 0 || host == nil {
		t.Fatal("config/database.php has no host in the section 'cache' below 'redis'")
	}
	at := redisPart + cachePart
	put(t, spec, "current/config/database.php", config[:at+host[3]]+tab.copied(t, "lines-config")+config[at+host[1]:])
	site(configCache)
	site("simple-panel site reload")
	eventually(t, "the cache is in its own Redis", func() bool {
		return newGuest(t, "shop.test").get("/remember?value=three") == "200 ok" && strings.Contains(keys("main"), "thing")
	})
	inRedis(t, spec, "second", "FLUSHALL")
	g = newGuest(t, "shop.test")
	g.wants("both", "/login?user=ola", "200 hello")
	g.wants("both", "/remember?value=three", "200 ok")
	g.wants("both", "/work?name=third", "200 queued")
	inOrder := func(when string) {
		t.Helper()
		cache, queue := keys("main"), keys("second")
		if strings.Contains(cache, jobs) || !strings.Contains(queue, jobs) || strings.Contains(queue, "thing") {
			t.Errorf("%s: the cache has %s\nand the other one %s", when, cache, queue)
		}
		// A session has 40 letters and digits as its name. In the database, it would work as well.
		if !sessionKey.MatchString(queue) || sessionKey.MatchString(cache) {
			t.Errorf("%s: the session is not where it belongs: the cache has %s\nand the other one %s", when, cache, queue)
		}
		g.wants(when, "/who", "200 ola")
	}
	inOrder("both")
	g.wants("both", "/remembered", "200 three")
	site("php current/artisan cache:clear")
	g.wants("after cache:clear", "/remembered", "200 nothing")
	inOrder("after cache:clear")
	fill(g, "d", 4)
	if status := redisStatus(t, spec, "main"); status.Evicted == 0 || status.Refusing {
		t.Errorf("the cache is not full: %+v", status)
	}
	inOrder("with a full cache")

	checkDeploymentWithRedis(t, spec, site, g)
	inOrder("after a deployment")
	if worked := work(); !strings.HasSuffix(worked, "third\n") || strings.Contains(worked, "refused") {
		t.Errorf("the queue: %q", worked)
	}
	g.wants("at the end", "/who", "200 ola")

	// Out again, as the page about Laravel says it.
	env := regexp.MustCompile(`(?m)^REDIS_.*\n`).ReplaceAllString(string(readOptional(project+".env")), "")
	uses(pastedInto(env, "CACHE_STORE=database\nSESSION_DRIVER=database\nQUEUE_CONNECTION=database\n"))
	tab.remove(t, "main")
	tab.remove(t, "second")
	g = newGuest(t, "shop.test")
	g.wants("without Redis", "/login?user=ola", "200 hello")
	g.wants("without Redis", "/remember?value=four", "200 ok")
	g.wants("without Redis", "/work?name=fourth", "200 queued")
	g.wants("without Redis", "/who", "200 ola")
	g.wants("without Redis", "/remembered", "200 four")
	if worked := work(); !strings.HasSuffix(worked, "fourth\n") {
		t.Errorf("the queue: %q", worked)
	}
	checkLaravelOnAClosedSite(t, b, spec, site, uses)
	checkHealthy(t, spec)
}

// checkDeploymentWithRedis brings a new release with the last commands of the page, while somebody who is
// logged in goes on.
func checkDeploymentWithRedis(t *testing.T, spec api.SiteSpec, site func(string) string, g guest) {
	t.Helper()
	site("mkdir releases && cp -a current releases/1 && cp -a current releases/2 && ln -s releases/1 link && mv --exchange -T link current && rm -r link")
	for _, release := range []string{"1", "2"} {
		put(t, spec, "releases/"+release+"/routes/web.php", string(readOptional("/var/www/shop.test/releases/"+release+"/routes/web.php"))+"\nRoute::get('/release', fn () => '"+release+" '.session('user', 'nobody'));\n")
		site("cd releases/" + release + " && php artisan config:cache")
	}
	site("simple-panel site reload")
	eventually(t, "the first release", func() bool { return g.get("/release") == "200 1 ola" })
	stop, done := make(chan struct{}), make(chan []string)
	go func() {
		var wrong []string
		for {
			select {
			case <-stop:
				done <- wrong
				return
			case <-time.After(100 * time.Millisecond):
			}
			resp, err := g.client.Get("http://" + g.site + "/release")
			if err != nil {
				wrong = append(wrong, err.Error())
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if got := string(body); resp.StatusCode != 200 || got != "1 ola" && got != "2 ola" {
				wrong = append(wrong, fmt.Sprintf("%d %.200s", resp.StatusCode, got))
			}
		}
	}()
	time.Sleep(time.Second)
	site(docBlock(t, "deployment.md", "sh", "ln -s releases/2 next"))
	eventually(t, "the second release", func() bool { return exists("/var/www/shop.test/current/artisan")() })
	time.Sleep(3 * time.Second)
	close(stop)
	if wrong := <-done; len(wrong) > 0 {
		t.Errorf("visitors noticed the deployment: %q", wrong)
	}
	g.wants("after the deployment", "/release", "200 2 ola")
}

// wpCLI is the program of WordPress for the command line. It does here what somebody does in the browser.
const wpCLI = "https://raw.githubusercontent.com/wp-cli/builds/gh-pages/phar/wp-cli.phar"

func TestRedisWithARealWordPress(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	needSandbox(t)
	b := panelWithRules(t)
	outsideNetwork(t)
	phpAsInstalled(t, "8.4")
	type blogSite struct {
		spec api.SiteSpec
		tab  redisPage
		run  func(string) string
	}
	var blogs []blogSite
	for i, name := range []string{"one.test", "two.test"} {
		spec := phpSpec(t, name, "8.4")
		spec.PHP.Preset, spec.PHP.MemoryMB = api.PresetWordPress, 256
		mustApply(t, spec)
		visitor := reloadVisitor(t, spec, fmt.Sprintf("owner%d", i))
		run := func(command string) string {
			t.Helper()
			out, code := visitor.run("set -e\n" + command)
			t.Logf("%s$ %s\n%s", name, strings.TrimSpace(command), out)
			if code != 0 {
				t.Fatalf("%s: exit %d\n%s", command, code, out)
			}
			return out
		}
		database := fmt.Sprintf("blog%d", i)
		secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: parse(t, ident.ParseDBName, database), User: parse(t, ident.ParseDBName, database)})
		if err != nil {
			t.Fatal(err)
		}
		run(docBlock(t, "wordpress.md", "sh", "wordpress.org/latest"))
		run("curl -sSfL -o wp-cli.phar " + wpCLI)
		run(fmt.Sprintf("php wp-cli.phar --path=public config create --dbname=%[1]s --dbuser=%[1]s --dbpass='%[2]s'", database, secret.Password))
		run("php wp-cli.phar --path=public core install --url=http://" + name + " --title=Blog --admin_user=ola --admin_password=secret-for-a-test --admin_email=ola@example.com --skip-email")
		blogs = append(blogs, blogSite{spec, redisPageOf(t, b, spec), run})
	}
	checkWordPressOnAClosedSite(t, b, blogs[0].spec, blogs[0].run)
	for _, blog := range blogs {
		blog.tab.add(t, "main", "64", "remove")
		wantPage(t, "the card for a second one", b.get(t, blog.tab.path), "WordPress needs only one.")
		// Above the comment that says to stop editing.
		path := "/var/www/" + blog.spec.Domain.String() + "/public/wp-config.php"
		config := string(readOptional(path))
		stop := strings.Index(config, "/* That's all, stop editing!")
		if stop < 0 {
			t.Fatalf("wp-config.php has no such comment: %s", config)
		}
		put(t, blog.spec, "public/wp-config.php", config[:stop]+blog.tab.copied(t, "lines-wordpress")+"\n\n"+config[stop:])
		blog.run("php wp-cli.phar --path=public plugin install redis-cache --activate")
		blog.run("php wp-cli.phar --path=public redis enable")
		status := blog.run("php wp-cli.phar --path=public redis status")
		if !strings.Contains(status, "Status: Connected") || !strings.Contains(status, "PhpRedis") {
			t.Errorf("the plugin says %s", status)
		}
	}
	size := func(blog blogSite) string { t.Helper(); return inRedis(t, blog.spec, "main", "DBSIZE") }
	open := func(blog blogSite) {
		t.Helper()
		if a := get(t, "http://"+blog.spec.Domain.String()+"/"); a.status != 200 || !strings.Contains(a.body, "Hello world!") {
			t.Errorf("%s: %d %.300s", blog.spec.Domain, a.status, a.body)
		}
	}
	for _, blog := range blogs {
		inRedis(t, blog.spec, "main", "FLUSHALL")
		open(blog)
		if size(blog) == "0" {
			t.Errorf("a page of %s leaves nothing in its cache", blog.spec.Domain)
		}
	}
	// To empty the cache of one site touches no other one.
	other := size(blogs[1])
	blogs[0].run("php wp-cli.phar --path=public cache flush")
	if first := size(blogs[0]); first != "0" && len(first) > 1 {
		t.Errorf("after the flush the cache has %s entries", first)
	}
	if now := size(blogs[1]); now != other {
		t.Errorf("the flush of the first site changed the second one: %s entries, and then %s", other, now)
	}
	// What the page says about the removal.
	blog := blogs[0]
	blog.run("php wp-cli.phar --path=public redis disable")
	config := string(readOptional("/var/www/one.test/public/wp-config.php"))
	put(t, blog.spec, "public/wp-config.php", strings.Replace(config, blog.tab.copied(t, "lines-wordpress"), "", 1))
	blog.tab.remove(t, "main")
	for _, blog := range blogs {
		open(blog)
		checkHealthy(t, blog.spec)
	}
}

// A server that 0.2.0 has set up gets nothing of Redis with the upgrade, and can then have it.
func TestUpgradeFrom020(t *testing.T) {
	b := setUpBy(t, "0.2.0")
	shop, blog := openSpec(t, "shop.test", setupPHP), openSpec(t, "blog.test", setupPHP)
	for _, form := range []url.Values{
		{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}},
		{"domain": {"blog.test"}, "kind": {"wordpress"}, "php": {setupPHP}, "public_dir": {"public"}},
	} {
		b.jobSucceeds(t, "site", b.post(t, "/sites", form))
	}
	put(t, shop, "public/index.php", slowly)
	put(t, shop, "public/redis.php", redisApp)
	put(t, blog, "public/index.php", blogApp)
	// Its queue is the work of a cron job, because there were no programs.
	queue := openSpec(t, "queue.test", setupPHP)
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"queue.test"}, "kind": {"laravel"}, "php": {setupPHP}, "laravel_dir": {"current/public"}}))
	put(t, queue, "current/artisan", artisanLike)
	put(t, queue, "release", "one")
	put(t, queue, "jobs/none", "")
	queueJob := b.addCronJob(t, "/sites/3", "* * * * *", "php current/artisan queue:work --stop-when-empty")
	mustRun(t, "backup", "run")
	backups := siteBackups(t, shop).Snapshots
	if len(backups) != 1 {
		t.Fatalf("the backup of the release: %+v", backups)
	}

	visitors := map[string]*traffic{
		"shop": startTraffic("shop.test", func(n int) string {
			if n%10 == 0 {
				return "/?s=3"
			}
			return "/"
		}, says("done ")),
		"blog": startTraffic("blog.test", func(n int) string { return fmt.Sprintf("/2026/12/post-%d/", n) }, says("post")),
	}
	time.Sleep(2 * time.Second)
	before := activations(t)
	units := []string{"nginx.service", "mariadb.service", fpmUnit(shop) + ".service", fpmUnit(blog) + ".service"}
	pids := mainPIDs(t, units...)
	t.Logf("%s", installDeb(t, newDeb))
	// The agent restarts the PHP of the sites meanwhile, which is looked at below.
	// Their sockets for a reload start again as well, because their units name the command, which is another one now.
	maps.DeleteFunc(before, func(unit, _ string) bool {
		return strings.HasPrefix(unit, "sp-fpm-") || strings.HasPrefix(unit, "sp-reload-")
	})
	checkRestarted(t, before, newVersion)
	time.Sleep(20 * time.Second) // the agent renews its files after its start
	// Only PHP is restarted, once and because its sandbox has changed since that release. Its visitors do not
	// notice, see below.
	for unit, pid := range mainPIDs(t, units...) {
		if php := strings.HasPrefix(unit, "sp-fpm-"); (pid != pids[unit]) != php {
			t.Errorf("%s: process %s before, and %s after", unit, pids[unit], pid)
		}
		if n := property(t, unit, "NRestarts"); n != "0" {
			t.Errorf("%s has ended by itself %s times", unit, n)
		}
	}
	// A reload keeps the main process, but ends requests that take long.
	for _, spec := range []api.SiteSpec{shop, blog} {
		if n := reloadsOf(spec); n != 0 {
			t.Errorf("the upgrade has reloaded the PHP of %s %d times", spec.Domain, n)
		}
	}
	for name, w := range visitors {
		if wrong := w.ends(t, name); len(wrong) > 0 {
			t.Errorf("visitors of %s noticed the upgrade: %q", name, wrong)
		}
	}
	for _, spec := range []api.SiteSpec{shop, blog} {
		checkHealthy(t, spec)
		checkFormerCommandIsGone(t, spec)
	}
	checkQueueBecomesAProgram(t, b, queue, queueJob)
	nothing := func(when string) {
		t.Helper()
		for _, path := range []string{apt.RedisSource, redisData, "/etc/simple-panel/redis", "/var/lib/simple-panel/redis-installed", apt.RedisPreferences, overcommitFile, "/etc/systemd/system/" + apt.RedisService} {
			if exists(path)() {
				t.Errorf("%s: %s is there", when, path)
			}
		}
		if units, err := filepath.Glob("/etc/systemd/system/*redis*"); err != nil || len(units) > 0 {
			t.Errorf("%s: units %q, %v", when, units, err)
		}
		for _, name := range apt.RedisPackages() {
			if v := version(t, name); v != "" {
				t.Errorf("%s: %s %s is installed", when, name, v)
			}
		}
		// grep fails if it finds nothing.
		if found, err := exec.Command("/usr/bin/grep", "-rl", "packages.redis.io", "/etc/apt").Output(); err == nil {
			t.Errorf("%s: the repository of Redis is in %s", when, found)
		}
	}
	nothing("after the upgrade")
	if keys, _ := b.advised(t); slices.Contains(keys, "overcommit") {
		t.Error("advice about Redis on a server without it")
	}
	tab := redisPageOf(t, b, shop)
	wantPage(t, "the tab", b.get(t, tab.path), "This server has no Redis yet, so the first one also installs it")
	mustRun(t, "setup")
	nothing("after another setup")

	// Now one of the sites wants it. The others do not notice.
	pids = mainPIDs(t, units...)
	reloads := reloadsOf(shop) + reloadsOf(blog)
	log := strings.Join(tab.add(t, "main", "64", "remove"), "\n")
	if !strings.Contains(log, "Installing Redis") {
		t.Errorf("the job says %s", log)
	}
	refreshed(t)
	for unit, pid := range mainPIDs(t, units...) {
		if pid != pids[unit] {
			t.Errorf("%s was restarted for Redis", unit)
		}
	}
	if reloadsOf(shop)+reloadsOf(blog) != reloads {
		t.Error("PHP was reloaded for Redis")
	}
	wantPage(t, "the tab", b.get(t, tab.path), ">Running</span>")
	if got := get(t, "http://shop.test/redis.php?"+url.Values{"socket": {tab.copied(t, "socket-main")}, "value": {"new"}}.Encode()).body; got != "+OK $3 new" {
		t.Errorf("PHP gets %q", got)
	}
	// A backup of the release knows nothing of Redis, and its restore leaves the instance, but for the data.
	backup := backups[0]
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backup.ID, "--from", backup.Place)
	afterRestoreBackup(t)
	wantInRedis(t, "after a restore of an old backup", shop, "main", "0", "DBSIZE")
	mustRun(t, "site", "delete", "shop.test", "--yes", "--without-backup")
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", backup.ID, "--from", backup.Place)
	if left, _ := os.ReadDir(redisData); len(left) > 0 {
		t.Errorf("a site from an old backup has %v", left)
	}
	for _, spec := range []api.SiteSpec{shop, blog} {
		checkHealthy(t, spec)
	}
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend"); failed != "" {
		t.Errorf("failed units:\n%s", failed)
	}
}
