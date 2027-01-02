//go:build vm

package vm

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// docBlock returns the code block of a page of the documentation that has a part. run.sh puts the
// page there. kind is the language of the block, such as "sh".
func docBlock(t *testing.T, page, kind, part string) string {
	t.Helper()
	docs, err := os.ReadFile("/tmp/" + page)
	if err != nil {
		t.Fatal(err)
	}
	// In a list, the block is indented.
	for _, m := range regexp.MustCompile("(?ms)^( *)```"+kind+"\n(.*?)^ *```$").FindAllStringSubmatch(string(docs), -1) {
		if strings.Contains(m[2], part) {
			return regexp.MustCompile("(?m)^"+m[1]).ReplaceAllString(m[2], "")
		}
	}
	t.Fatalf("%s has no block of %s with %q", page, kind, part)
	return ""
}

// failure is a request that was not answered as it has to be.
type failure struct {
	begin, end time.Time
	other      bool // the answer has status 200, and is not that of the site
	what       string
}

func (f failure) String() string { return f.what }

// traffic asks for a page of a site ten times a second. path says which one, for each number.
type traffic struct {
	mu      sync.Mutex
	n       int
	bodies  map[string]int
	wrong   []failure
	longest time.Duration
	stop    chan struct{}
	clients sync.WaitGroup
}

// startTraffic begins with it. right tells whether a page is one of this site: that of another one, or an error with status 200, must
// not pass for an answer.
func startTraffic(host string, path func(n int) string, right func(body string) bool) *traffic {
	w := &traffic{bodies: map[string]int{}, stop: make(chan struct{})}
	w.clients.Go(func() {
		every := time.NewTicker(100 * time.Millisecond)
		defer every.Stop()
		for n := 0; ; n++ {
			select {
			case <-w.stop:
				return
			case <-every.C:
			}
			w.clients.Go(func() {
				began := time.Now()
				a, err := request("http://"+host+path(n), nil)
				w.mu.Lock()
				defer w.mu.Unlock()
				w.n++
				w.longest = max(w.longest, time.Since(began))
				answered := err == nil && a.status == 200
				if !answered || !right(a.body) {
					w.wrong = append(w.wrong, failure{began, time.Now(), answered, fmt.Sprintf("%s request %d, %s, from %s to %s: %d %v %.200q", host, n, path(n),
						began.Format("15:04:05.000"), time.Now().Format("15:04:05.000"), a.status, err, a.body)})
				} else if len(a.body) < 100 {
					w.bodies[a.body]++
				}
			})
		}
	})
	return w
}

// says is for a site that always answers with the same, or with one of these.
func says(bodies ...string) func(string) bool {
	return func(body string) bool { return slices.Contains(bodies, body) }
}

// ends returns what was not answered as it has to be.
func (w *traffic) ends(t *testing.T, what string) []failure {
	t.Helper()
	close(w.stop)
	w.clients.Wait()
	t.Logf("%s: %d requests, %d without the right answer, the longest took %s; answers: %v", what, w.n, len(w.wrong), w.longest.Round(time.Millisecond), w.bodies)
	return w.wrong
}

// releaseRoutes are pages of a project that say what the server does with its releases.
const releaseRoutes = `
Route::get('/release', function () {
    $end = microtime(true) + (float) request('s', 0);
    while (microtime(true) < $end) usleep(20000);
    return App\Release::NUMBER;
});
Route::get('/cached', function () {
    $of = [];
    foreach (array_keys(opcache_get_status()['scripts']) as $file) {
        if (preg_match('~/releases/(\d+)/~', $file, $m)) $of[$m[1]] = true;
    }
    ksort($of);
    return implode(',', array_keys($of));
});
Route::get('/setting', fn () => config('app.name'));
Route::get('/work', function () {
    dispatch(function () {
        touch(storage_path('begun'));
        for ($i = 0; $i < 3000 && !file_exists(storage_path('go')); $i++) usleep(100000);
        file_put_contents(storage_path('worked'), 'first by '.App\Release::NUMBER."\n", FILE_APPEND);
    });
    dispatch(function () { file_put_contents(storage_path('worked'), 'second by '.App\Release::NUMBER."\n", FILE_APPEND); });
    return 'queued';
});
`

// fakeNPM stands in for npm, whose hundreds of packages have nothing to do with the server. It makes
// what "npm run build" of a new Laravel project makes.
const fakeNPM = `#!/bin/sh
set -e
case "$*" in
ci) ;;
"run build")
	mkdir -p public/build/assets
	date +%s%N >public/build/assets/app.css
	echo >public/build/assets/app.js
	echo '{"resources/css/app.css":{"file":"assets/app.css","src":"resources/css/app.css","isEntry":true},"resources/js/app.js":{"file":"assets/app.js","src":"resources/js/app.js","isEntry":true}}' >public/build/manifest.json
	;;
*) exit 1 ;;
esac
`

// developer is somebody who works on a project at a computer of his own.
type developer struct {
	t   *testing.T
	dir string
}

func (d developer) try(command string) (string, error) {
	ctx, cancel := context.WithTimeout(d.t.Context(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/runuser", "-u", "dev", "--", "/usr/bin/env", "-C", d.dir, "HOME=/home/dev", "/bin/bash", "-s")
	cmd.Stdin = strings.NewReader("set -e\n{\n" + command + "\n} </dev/null\n")
	out, err := cmd.CombinedOutput()
	d.t.Logf("$ %s\n%s", strings.TrimSpace(command), out)
	return string(out), err
}

func (d developer) run(command string) string {
	d.t.Helper()
	out, err := d.try(command)
	if err != nil {
		d.t.Fatalf("%s: %v\n%s", command, err, out)
	}
	return out
}

// composer is run for one that downloads packages.
func (d developer) composer(command string) {
	d.t.Helper()
	downloads(d.t, command, "", d.try)
}

// composer runs a command of Composer that downloads packages as the site, and undo before each further try.
func (v visitorOf) composer(command, undo string) {
	v.t.Helper()
	downloads(v.t, command, undo, func(command string) (string, error) {
		out, code := v.run("set -e\n" + command)
		v.t.Logf("site$ %s\n%s", strings.TrimSpace(command), out)
		if code != 0 {
			return out, fmt.Errorf("exit %d", code)
		}
		return out, nil
	})
}

// downloads tries a command of Composer up to three times, as long as Composer says that it could not get something:
// it takes a hundred packages from servers of others. What fails for another reason fails at once.
func downloads(t *testing.T, command, undo string, run func(string) (string, error)) {
	t.Helper()
	for try := 1; ; try++ {
		out, err := run(command)
		if err == nil {
			return
		}
		if try == 3 || !strings.Contains(out, "curl error") && !strings.Contains(out, "could not be downloaded") {
			// Whose server has answered: a page of this server would be a mistake of ours.
			addresses, _ := exec.Command("/usr/bin/getent", "ahosts", "api.github.com").CombinedOutput()
			t.Fatalf("%s: %v at try %d, with api.github.com at\n%s\n%s", command, err, try, addresses, out)
		}
		time.Sleep(20 * time.Second)
		if undo != "" {
			if out, err := run(undo); err != nil {
				t.Fatalf("%s: %v\n%s", undo, err, out)
			}
		}
	}
}

// fails is run for a command that has to fail.
func (d developer) fails(command string) string {
	d.t.Helper()
	out, err := d.try(command)
	if err == nil {
		d.t.Fatalf("%s does not fail:\n%s", command, out)
	}
	return out
}

// gitServer is a server with repositories at the address outside, which lets keys in.
func gitServer(t *testing.T, name string) (allow func(line string)) {
	t.Helper()
	output(t, "/usr/sbin/useradd", "--uid", "1501", "--create-home", "--home-dir", "/srv/git", "--shell", "/bin/bash", "--password", "*", "git")
	const config, keys = "/etc/ssh/sp-test-git.conf", "/etc/ssh/sp-test-git.keys"
	if err := os.WriteFile(config, []byte("ListenAddress "+clientIP(2)+"\nHostKey /etc/ssh/ssh_host_ed25519_key\nAuthorizedKeysFile "+keys+"\nPidFile none\nPasswordAuthentication no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	background(t, nil, "/usr/sbin/ip", "netns", "exec", outside, "/usr/sbin/sshd", "-D", "-f", config)
	appendTo(t, "/etc/hosts", clientIP(2)+" "+name+"\n")
	eventually(t, "the git server answers", func() bool {
		return exec.Command("/usr/bin/ssh-keyscan", "-T", "1", "-t", "ed25519", name).Run() == nil
	})
	return func(line string) { appendTo(t, keys, line+"\n") }
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, append(readOptional(path), text...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// atAComputer gives somebody a computer of his own with a copy of the project of the site, a git server that
// has a place for it, and a site that can read from there: all that docs/deployment.md does before
// deploy.php. here puts the names of this test in place of those of the page.
func atAComputer(t *testing.T, spec api.SiteSpec, ola visitorOf, site func(string) string) (dev developer, server string, here *strings.Replacer) {
	t.Helper()
	output(t, "/usr/bin/update-alternatives", "--set", "php", "/usr/bin/php8.4")
	// Without a number, he would get the one after the last site, and the rules for the network would take him for one.
	output(t, "/usr/sbin/useradd", "--uid", "1500", "--create-home", "--shell", "/bin/bash", "dev")
	output(t, "/usr/bin/cp", "/var/www/example.com/composer.phar", "/usr/local/bin/composer")
	output(t, "/usr/bin/chmod", "755", "/usr/local/bin/composer")
	if err := sysruntest.WriteProgram("/usr/local/bin/npm", []byte(fakeNPM), 0o755); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/cp", "-a", "/var/www/example.com/current", "/home/dev/shop")
	output(t, "/usr/bin/rm", "/home/dev/shop/.env")
	output(t, "/usr/bin/chown", "-R", "dev:dev", "/home/dev/shop")
	dev = developer{t, "/home/dev/shop"}
	dev.run("mkdir -m 700 ~/.ssh; ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519; printf 'Host *\\nStrictHostKeyChecking accept-new\\n' >~/.ssh/config; git config --global user.name dev; git config --global user.email dev@example.com; git config --global init.defaultBranch main")
	public := string(readOptional("/home/dev/.ssh/id_ed25519.pub"))
	applyKeys(t, spec, strings.TrimSpace(string(readOptional(ola.key+".pub"))), strings.TrimSpace(public))
	server = "git.example.com"
	allow := gitServer(t, server)
	allow("restrict " + strings.TrimSpace(public))
	for _, name := range []string{"shop", "plain"} {
		output(t, "/usr/sbin/runuser", "-u", "git", "--", "/usr/bin/git", "init", "--quiet", "--bare", "--initial-branch=main", "/srv/git/you/"+name+".git")
	}
	here = strings.NewReplacer("github.com", server, "sp_example_com_0123ab", spec.User.String())

	// Preparing the site. The first command waits for Enter three times.
	keygen := docBlock(t, "deployment.md", "sh", "ssh-keygen")
	shown := site("printf '\\n\\n\\n' | {\n" + keygen + "}")
	lsRemote := here.Replace(docBlock(t, "deployment.md", "sh", "git ls-remote"))
	if out, code := ola.run("export GIT_SSH_COMMAND='ssh -o StrictHostKeyChecking=accept-new'\n" + lsRemote); code == 0 || !strings.Contains(out, "Permission denied (publickey") {
		t.Errorf("a repository that does not know the key: exit %d %s", code, out)
	}
	key := strings.TrimSpace(string(readOptional("/var/www/example.com/.ssh/id_ed25519.pub")))
	if !strings.HasPrefix(key, "ssh-ed25519 ") || !strings.Contains(shown, key) {
		t.Fatalf("the page does not show the key %q: %s", key, shown)
	}
	allow(`restrict,command="git-upload-pack /srv/git/you/$(basename \"$SSH_ORIGINAL_COMMAND\" \"'\")" ` + key)
	return dev, server, here
}

// A site is set up as docs/laravel.md says, and then goes over to Deployer as docs/deployment.md says,
// with the commands and the deploy.php of these pages, a real Laravel and visitors all the time.
func TestDeploymentAsDocumented(t *testing.T) {
	webServer(t)
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	aptGet(t, "update")
	if err := apt.InstallMinimal(t.Context(), sysruntest.Changer{Runner: sysrun.Exec{}}, func(string) {}, apt.PHPPackages(parse(t, ident.ParsePHPVersion, "8.4"))...); err != nil {
		t.Fatal(err)
	}
	spec := phpSpec(t, "example.com", "8.4")
	spec.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	spec.PHP.Preset, spec.PHP.MemoryMB, spec.PHP.MaxExecSec, spec.PHP.MaxChildren = api.PresetLaravel, 256, 60, 5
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
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: parse(t, ident.ParseDBName, "shop"), User: parse(t, ident.ParseDBName, "shop")})
	if err != nil {
		t.Fatal(err)
	}
	settings := strings.NewReplacer("the name of the database", "shop", "its user", "shop", "its password", secret.Password)
	page := func(path string) string {
		a, err := request("http://example.com"+path, nil)
		return fmt.Sprintf("%d %s%v", a.status, a.body, err)
	}

	// The way without Deployer.
	site(docBlock(t, "laravel.md", "sh", "getcomposer.org"))
	ola.composer(docBlock(t, "laravel.md", "sh", "create-project"), "rm -rf current")
	env := string(readOptional("/var/www/example.com/current/.env"))
	for line := range strings.Lines(docBlock(t, "laravel.md", "ini", "APP_ENV") + settings.Replace(docBlock(t, "laravel.md", "ini", "DB_CONNECTION"))) {
		name, _, _ := strings.Cut(line, "=")
		present := regexp.MustCompile(`(?m)^(# )?` + name + `=.*\n`)
		if !present.MatchString(env) {
			t.Fatalf("a new project has no line %s", name)
		}
		env = present.ReplaceAllLiteralString(env, line)
	}
	put(t, spec, "current/.env", env)
	site(docBlock(t, "laravel.md", "sh", "artisan migrate"))
	if got := page("/"); !strings.HasPrefix(got, "200 ") || !strings.Contains(got, "Laravel") {
		t.Fatalf("a new project: %.500s", got)
	}

	// The same with PostgreSQL. A new project has its sessions in the database, so a page needs it.
	if _, err := call[struct{}](t, api.OpPHPExtensionAdd, api.PHPExtensionRef{Version: spec.PHP.Version, Extension: parse(t, ident.ParsePHPExtension, "pgsql")}); err != nil {
		t.Fatal(err)
	}
	installPostgres(t)
	inOther := strings.NewReplacer("the name of the database", "shop_pg", "its user", "shop_pg", "its password", createPG(t, spec, "shop_pg", "shop_pg"))
	put(t, spec, "current/.env", pastedInto(env, inOther.Replace(docBlock(t, "laravel.md", "ini", "DB_CONNECTION=pgsql"))))
	site(docBlock(t, "laravel.md", "sh", "artisan migrate"))
	if got := page("/"); !strings.HasPrefix(got, "200 ") || !strings.Contains(got, "Laravel") {
		t.Fatalf("a new project with PostgreSQL: %.500s", got)
	}
	if got := asUser(credential(t, spec.User.String()), strings.ReplaceAll(overSocket(t, spec, "SELECT count(*) > 0 FROM sessions"), "-d postgres", "-d shop_pg")); strings.TrimSpace(got) != "t" {
		t.Errorf("the sessions in PostgreSQL: %q", got)
	}
	put(t, spec, "current/.env", env)

	dev, server, here := atAComputer(t, spec, ola, site)

	visitors := startTraffic("example.com", func(int) string { return "/" }, func(body string) bool { return strings.Contains(body, "Laravel") })
	site(docBlock(t, "deployment.md", "sh", "mv --exchange"))
	if out := site("diff -r previous/storage shared/storage && diff previous/.env shared/.env && readlink current"); out != "previous\n" {
		t.Errorf("%s", out)
	}

	// Preparing the project.
	dev.composer(docBlock(t, "deployment.md", "sh", "composer require"))
	dev.run("cat >>routes/web.php <<'P'" + releaseRoutes + "P")
	recipe := docBlock(t, "deployment.md", "php", "recipe/laravel.php")
	if err := os.WriteFile("/home/dev/shop/deploy.php", []byte(here.Replace(recipe)), 0o644); err != nil {
		t.Fatal(err)
	}
	release := func(n int) {
		t.Helper()
		dev.run(fmt.Sprintf("echo '<?php namespace App; class Release { const NUMBER = \"release %d\"; }' >app/Release.php; git add -A; git commit -qm 'release %d'; git push -q origin main", n, n))
	}
	dev.run("git init -q; git remote add origin git@" + server + ":you/shop.git")
	release(1)
	deploy, rollback := docBlock(t, "deployment.md", "sh", "dep deploy\n"), docBlock(t, "deployment.md", "sh", "dep rollback\n")
	deployed := func(n int, out string) {
		t.Helper()
		if !strings.Contains(out, "site:reload") {
			t.Errorf("PHP was not reloaded:\n%s", out)
		}
		if got, want := page("/release"), fmt.Sprintf("200 release %d<nil>", n); got != want {
			t.Errorf("%s, want %s", got, want)
		}
		// A request from before the switch can run after the reload, and brings files of the release before.
		has := regexp.MustCompile(fmt.Sprintf(`^200 (\d+,)*%d(,\d+)*<nil>$`, n))
		eventually(t, fmt.Sprintf("PHP has release %d in its memory", n), func() bool { return has.MatchString(page("/cached")) })
		if exists("/var/www/example.com/.dep/deploy.lock")() {
			t.Error("the lock is left")
		}
	}
	deployed(1, dev.run(deploy))
	if wrong := visitors.ends(t, "from the directory current to the first release"); len(wrong) > 0 {
		t.Errorf("visitors noticed it: %q", wrong)
	}
	if built := page("/build/assets/app.css"); built != "200 "+string(readOptional("/home/dev/shop/public/build/assets/app.css"))+"<nil>" {
		t.Errorf("the files for the browser: %s", built)
	}

	// The cron job and the program of the page, with a job in the queue that is at work during a deployment.
	applyCron(t, spec, overlapSpec(t, 1, never, strings.TrimSpace(docBlock(t, "laravel.md", "sh", "schedule:run"))))
	mustSetPrograms(t, spec, []string{"queue 10 " + strings.TrimSpace(docBlock(t, "laravel.md", "sh", "queue:work"))})
	if out := runNow(t, spec, 1); out.Last.ExitCode != 0 || !strings.Contains(string(out.Output), "No scheduled commands are ready to run") {
		t.Errorf("the scheduler: %+v %s", out.Last, out.Output)
	}
	if got := page("/work"); got != "200 queued<nil>" {
		t.Errorf("queue: %s", got)
	}
	if !becomes(time.Minute, exists("/var/www/example.com/shared/storage/begun")) {
		t.Fatal("the job in the queue does not begin")
	}

	visitors = startTraffic("example.com", func(n int) string {
		if n%10 == 0 {
			return "/release?s=3"
		}
		return "/release"
	}, says("release 1", "release 2", "release 3"))
	release(2)
	deployed(2, dev.run(deploy))
	if state := programState(t, spec, "queue"); state != api.ProgramFinishing {
		t.Errorf("during its job, the worker is %s", state)
	}
	put(t, spec, "shared/storage/go", "")
	const first, second = "first by release 1\n", "second by release 2\n"
	if !becomes(time.Minute, func() bool { return string(readOptional("/var/www/example.com/shared/storage/worked")) == first+second }) {
		t.Errorf("the worker of the earlier release, and the next one: %q", readOptional("/var/www/example.com/shared/storage/worked"))
	}
	release(3)
	deployed(3, dev.run(deploy))
	deployed(2, dev.run(rollback))
	time.Sleep(5 * time.Second)
	if wrong := visitors.ends(t, "two deployments and going back"); len(wrong) > 0 {
		t.Errorf("visitors noticed it: %q", wrong)
	}

	deployed(1, dev.run("vendor/bin/dep releases\n"+strings.ReplaceAll(docBlock(t, "deployment.md", "sh", "rollback_candidate=3"), "=3", "=1")))
	eventually(t, "without visitors, PHP has only release 1 in its memory", func() bool { return page("/cached") == "200 1<nil>" })

	checkDeploymentHelp(t, spec, dev, site, page, deploy)
	checkReloadLimits(t, page, func() { site("simple-panel site reload") })
	checkProjectFromGit(t)
	checkNewDeployment(t, dev, server)
	checkPlainDeployment(t, dev, server)
	checkHealthy(t, spec)
}

// checkDeploymentHelp tries what the page says for when something does not work.
func checkDeploymentHelp(t *testing.T, spec api.SiteSpec, dev developer, site func(string) string, page func(string) string, deploy string) {
	t.Helper()
	fails := func(what, want string) {
		t.Helper()
		if out, err := dev.try(deploy); err == nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	put(t, spec, ".dep/deploy.lock", "dev")
	fails("a lock", "Deploy locked by")
	dev.run("vendor/bin/dep deploy:unlock")

	good := string(readOptional(dev.dir + "/deploy.php"))
	change := func(from, to string) {
		t.Helper()
		if !strings.Contains(good, from) {
			t.Fatalf("deploy.php has no %q", from)
		}
		if err := os.WriteFile(dev.dir+"/deploy.php", []byte(strings.Replace(good, from, to, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	change("set('writable_mode', 'chmod');", "")
	fails("without writable_mode", "Can't detect http user name")
	change("'npm ci'", "'npm nonsense'")
	fails("the files for the browser cannot be built", "npm nonsense")
	if exists("/var/www/example.com/.dep/deploy.lock")() {
		t.Error("a deployment that has failed leaves its lock")
	}
	site("ln -nsf /nowhere current && mv current link && mkdir current")
	change("", "")
	fails("a directory", "There is a directory (not symlink) at")
	site("rmdir current && rm link releases/2/BAD_RELEASE && ln -s releases/2 current")
	if got := page("/release"); got != "200 release 2<nil>" {
		t.Errorf("after deployments that have failed: %s", got)
	}

	// The release has a copy of the settings.
	site("sed -i 's/^APP_NAME=.*/APP_NAME=Other/' shared/.env")
	time.Sleep(3 * time.Second)
	if got := page("/setting"); got != "200 Laravel<nil>" {
		t.Errorf("before config:cache: %s", got)
	}
	site("php current/artisan config:cache")
	eventually(t, "the setting has an effect", func() bool { return page("/setting") == "200 Other<nil>" })

	output(t, "/usr/bin/systemctl", "stop", reloadUnit(spec)+".socket")
	release := regexp.MustCompile(`release \d+`).FindString(page("/release"))
	fails("only the reload", "this site is disabled or has no PHP")
	if got := page("/release"); !strings.HasPrefix(got, "200 release ") || strings.Contains(got, release) {
		t.Errorf("the reload has failed, and the site has %s", got)
	}
	output(t, "/usr/bin/systemctl", "start", reloadUnit(spec)+".socket")
	if out := dev.run("vendor/bin/dep site:reload"); !strings.Contains(out, "site:reload") {
		t.Errorf("%s", out)
	}

	// Between the present release and the one of before are those of deployments that have failed.
	dev.run(docBlock(t, "deployment.md", "sh", "dep rollback\n"))
	if got := page("/release"); got != "200 release 2<nil>" {
		t.Errorf("going back past deployments that have failed: %s", got)
	}
}

// checkReloadLimits looks at the numbers that the page has.
func checkReloadLimits(t *testing.T, page func(string) string, reload func()) {
	t.Helper()
	// Requests of 8 and of 14 seconds, and what comes meanwhile.
	try := func(seconds string, perSecond int, during time.Duration) (long string, wrong int) {
		t.Helper()
		done := make(chan string)
		go func() { done <- page("/release?s=" + seconds) }()
		time.Sleep(time.Second)
		reload()
		var others sync.WaitGroup
		var mu sync.Mutex
		for range int(during.Seconds()) * perSecond {
			others.Go(func() {
				if got := page("/release"); !strings.HasPrefix(got, "200 ") {
					mu.Lock()
					wrong++
					mu.Unlock()
				}
			})
			time.Sleep(time.Second / time.Duration(perSecond))
		}
		others.Wait()
		return <-done, wrong
	}
	if long, wrong := try("8", 10, 6*time.Second); !strings.HasPrefix(long, "200 ") || wrong > 0 {
		t.Errorf("a request of 8 s: %s, and %d others failed", long, wrong)
	}
	if long, wrong := try("30", 10, 9*time.Second); !strings.HasPrefix(long, "502 ") || wrong > 0 {
		t.Errorf("a request of 30 s: %.200s, and %d others failed", long, wrong)
	}
	if _, wrong := try("30", 25, 9*time.Second); wrong == 0 {
		t.Error("25 requests per second are not too many")
	} else {
		t.Logf("%d of 225 requests failed at 25 per second", wrong)
	}
}

// checkProjectFromGit goes the way without Deployer for a project in git, and then brings a new version.
func checkProjectFromGit(t *testing.T) {
	t.Helper()
	const name = "cloned.example.com"
	spec := phpSpec(t, name, "8.4")
	spec.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	spec.PHP.Preset, spec.PHP.MemoryMB = api.PresetLaravel, 256
	mustApply(t, spec)
	visitor := reloadVisitor(t, spec, "cloner")
	for _, part := range []string{"getcomposer.org", "git clone", "artisan migrate", "git pull"} {
		if part == "git pull" {
			asSite(t, spec, "cd /var/www/"+name+"/current && git reset --quiet --hard HEAD~1") // there is something new
		}
		block := docBlock(t, "laravel.md", "sh", part)
		out, code := visitor.run(block)
		t.Logf("%s$ %s\n%s", name, block, out)
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", block, code, out)
		}
		if part == "git pull" && !strings.Contains(out, "Fast-forward") {
			t.Errorf("nothing new has come: %s", out)
		}
		if part != "artisan migrate" && part != "git pull" {
			continue
		}
		if a, err := request("http://"+name+"/", nil); err != nil || a.status != 200 || !strings.Contains(a.body, "Laravel") {
			t.Errorf("after %s: %d %v %.300s", block, a.status, err, a.body)
		}
	}
	checkFailedMigration(t, spec, visitor)
	checkHealthy(t, spec)
}

// checkFailedMigration runs the lines for a new version as they stand in the pages, with a migration that fails.
// Neither visitors nor the queue may get to a database that is half changed. Once that is repaired, the same lines
// do all of it.
func checkFailedMigration(t *testing.T, spec api.SiteSpec, visitor visitorOf) {
	t.Helper()
	const migration = "current/database/migrations/2099_01_01_000000_fails.php"
	status := func() int {
		a, err := request("http://"+spec.Domain.String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		return a.status
	}
	mustSetPrograms(t, spec, []string{"queue 5 php current/artisan queue:work"})
	eventually(t, "the worker runs", func() bool { return programState(t, spec, "queue") == api.ProgramRuns })
	for _, lines := range []struct {
		page, part string
		pauses     bool
	}{{"laravel.md", "git pull", false}, {"deployment.md", "program stop queue", true}} {
		block := docBlock(t, lines.page, "sh", lines.part)
		put(t, spec, migration, "<?php return new class extends Illuminate\\Database\\Migrations\\Migration { public function up(): void { throw new Exception('it fails'); } };")
		out, code := visitor.run(block)
		t.Logf("%s$ %s\n%s", spec.Domain, block, out)
		if code == 0 || !strings.Contains(out, "it fails") || strings.Contains(out, "has been reloaded") {
			t.Errorf("%s: it goes on after a migration that has failed: exit %d", lines.page, code)
		}
		if got := status(); got != http.StatusServiceUnavailable {
			t.Errorf("%s: after a migration that has failed visitors get %d", lines.page, got)
		}
		if state := programState(t, spec, "queue"); (state == api.ProgramPaused) != lines.pauses {
			t.Errorf("%s: after a migration that has failed the queue is %s", lines.page, state)
		}
		if err := os.Remove("/var/www/" + spec.Domain.String() + "/" + migration); err != nil {
			t.Fatal(err)
		}
		if out, code := visitor.run(block); code != 0 || !strings.Contains(out, reloaded) {
			t.Errorf("%s: once it is repaired: exit %d\n%s", lines.page, code, out)
		}
		if got := status(); got != http.StatusOK {
			t.Errorf("%s: once it is repaired visitors get %d", lines.page, got)
		}
		eventually(t, "the worker runs again", func() bool { return programState(t, spec, "queue") == api.ProgramRuns })
	}
	mustSetPrograms(t, spec, nil, "queue")
}

// checkNewDeployment brings the project to a site that has had nothing before, with the settings that
// the page has for that.
func checkNewDeployment(t *testing.T, dev developer, server string) {
	t.Helper()
	const name = "new.example.com"
	spec := phpSpec(t, name, "8.4")
	spec.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	spec.PHP.Preset, spec.PHP.MemoryMB = api.PresetLaravel, 256
	mustApply(t, spec)
	appendTo(t, "/etc/hosts", serverIP+" "+name+"\n")
	applyKeys(t, spec, strings.TrimSpace(string(readOptional("/home/dev/.ssh/id_ed25519.pub"))))
	giveRepositoryKey(t, spec)
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: parse(t, ident.ParseDBName, "fresh"), User: parse(t, ident.ParseDBName, "fresh")})
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(dev.run("php artisan key:generate --show --no-ansi"))
	put(t, spec, "shared/.env", strings.NewReplacer("base64:...", key, "example.com", name, "the name of the database", "fresh", "its user", "fresh", "its password", secret.Password).
		Replace(docBlock(t, "deployment.md", "ini", "APP_KEY")))
	recipe := strings.NewReplacer("github.com", server, "sp_example_com_0123ab", spec.User.String(), "example.com", name).Replace(docBlock(t, "deployment.md", "php", "recipe/laravel.php"))
	if err := os.WriteFile(dev.dir+"/deploy.php", []byte(recipe), 0o644); err != nil {
		t.Fatal(err)
	}
	dev.run(docBlock(t, "deployment.md", "sh", "dep deploy\n"))
	for path, want := range map[string]string{"/": "<title>Shop</title>", "/setting": "Shop", "/release": "release", "/work": "queued"} {
		if a, err := request("http://"+name+path, nil); err != nil || a.status != 200 || !strings.Contains(a.body, want) {
			t.Errorf("%s of a new site: %d %v %.300s", path, a.status, err, a.body)
		}
	}
	if a, err := request("http://"+name+"/nothing", nil); err != nil || a.status != 404 || strings.Contains(a.body, "/var/www") {
		t.Errorf("a page that is not there: %d %v %.300s", a.status, err, a.body)
	}
	checkHealthy(t, spec)
}

// giveRepositoryKey gives a site the key of the first one, which can read all repositories here.
func giveRepositoryKey(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	put(t, spec, ".ssh/id_ed25519", string(readOptional("/var/www/example.com/.ssh/id_ed25519")))
	asSite(t, spec, "chmod 700 /var/www/"+spec.Domain.String()+"/.ssh; chmod 600 /var/www/"+spec.Domain.String()+"/.ssh/id_ed25519")
}

// checkPlainDeployment deploys a project without Laravel and Composer, with the changes that the page
// names for that.
func checkPlainDeployment(t *testing.T, dev developer, server string) {
	t.Helper()
	spec := phpSpec(t, "plain.example.com", "8.4")
	spec.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	mustApply(t, spec)
	appendTo(t, "/etc/hosts", serverIP+" plain.example.com\n")
	applyKeys(t, spec, strings.TrimSpace(string(readOptional("/home/dev/.ssh/id_ed25519.pub"))))
	put(t, spec, "shared/config.php", "<?php return 'configured';")

	lines := strings.SplitAfter(docBlock(t, "deployment.md", "php", "recipe/laravel.php"), "\n")
	lines = slices.DeleteFunc(lines, func(line string) bool { return strings.Contains(line, "artisan") })
	recipe := regexp.MustCompile(`(?s)desc\('Builds.*?after\('deploy:update_code', 'build'\);\n`).ReplaceAllString(strings.Join(lines, ""), "")
	recipe = strings.NewReplacer("recipe/laravel.php", "recipe/common.php", "example.com", "plain.example.com", "sp_example_com_0123ab", spec.User.String(), "you/shop.git", "you/plain.git",
		"github.com", server).Replace(recipe) + docBlock(t, "deployment.md", "php", "shared_files")
	if strings.Contains(recipe, "build") {
		t.Fatalf("%s", recipe)
	}
	giveRepositoryKey(t, spec)

	plain := developer{t, "/home/dev/plain"}
	output(t, "/usr/bin/install", "-d", "-o", "dev", "-g", "dev", plain.dir)
	if err := os.WriteFile(plain.dir+"/deploy.php", []byte(recipe), 0o644); err != nil {
		t.Fatal(err)
	}
	version := func(n int) {
		t.Helper()
		plain.run(fmt.Sprintf("mkdir -p public/uploads; touch public/uploads/.keep; echo '<?php echo \"plain %d \", require __DIR__ . \"/../config.php\", file_exists(__DIR__ . \"/uploads/mine\") ? \" mine\" : \"\";' >public/index.php; git add -A; git commit -qm %d; git push -q origin main; %s/vendor/bin/dep deploy", n, n, dev.dir))
	}
	plain.run("git init -q; git remote add origin git@" + server + ":you/plain.git")
	says := func(want string) {
		t.Helper()
		if a, err := request("http://plain.example.com/", nil); err != nil || a.status != 200 || a.body != want {
			t.Errorf("%d %q %v, want %q", a.status, a.body, err, want)
		}
	}
	version(1)
	says("plain 1 configured")
	put(t, spec, "shared/public/uploads/mine", "")
	version(2)
	says("plain 2 configured mine")
	plain.run(dev.dir + "/vendor/bin/dep rollback")
	says("plain 1 configured mine")
	// Another tool.
	if out := strings.TrimSpace(asSite(t, spec, "cd /var/www/plain.example.com\nexport PATH=/etc/simple-panel/bin/$(id -un):$PATH\n"+docBlock(t, "deployment.md", "sh", "mv -T next current"))); out != strings.TrimSpace(reloaded) {
		t.Errorf("by hand: %s", out)
	}
	says("plain 2 configured mine")
}
