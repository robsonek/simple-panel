//go:build vm

package vm

import (
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// TestTLSUpgradeFromVersion082AnotherName gives a site another name with the pages of the panel, on a server that began with 0.8.2: a
// real WordPress with a cron job, a program and Redis. It takes the commands for WordPress from the page of the job.
func TestTLSUpgradeFromVersion082AnotherName(t *testing.T) {
	b := setUpWith(t, "/tmp/simple-panel_released-0.8.2.deb", "0.8.2")
	roots := internet(t)
	points(t, "blog.test", publicIP)
	b.jobSucceeds(t, "the site", b.post(t, "/sites", url.Values{"domain": {"blog.test"}, "kind": {"wordpress"}, "php": {setupPHP}, "public_dir": {"public"}}))
	spec := phpSpec(t, "blog.test", setupPHP)
	site := siteOnPage(t, b, "blog.test")
	database := passwordOn(t, b.post(t, site+"/databases", url.Values{"version": {versionOn(t, b.get(t, site+"/databases"))}, "new_name": {"blog"}, "new_user": {"blog"}}))
	key, public := newKey(t, "owner")
	question := b.post(t, site+"/ssh", url.Values{"ssh_version": {b.fieldOf(t, site+"/ssh", "ssh_version")}, "public_key": {public}})
	b.jobSucceeds(t, "a key", b.confirm(t, site+"/ssh", question, `Its name is "owner@test".`))
	owner := visitorOf{t, clientIP(2), spec, key}
	run := func(command string) string {
		t.Helper()
		out, code := owner.run("set -e\n" + command)
		t.Logf("$ %s\n%s", strings.TrimSpace(command), out)
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", command, code, out)
		}
		return out
	}
	eventually(t, "the site has a certificate", func() bool { return trusts(roots, "blog.test", "443") })
	run(docBlock(t, "wordpress.md", "sh", "wordpress.org/latest"))
	run("curl -sSfL -o wp-cli.phar " + wpCLI)
	run("php wp-cli.phar --path=public config create --dbname=blog --dbuser=blog --dbpass='" + database + "'")
	run("php wp-cli.phar --path=public core install --url=https://blog.test --title=Blog --admin_user=ola --admin_password=secret-for-a-test --admin_email=ola@example.com --skip-email")
	for _, option := range []string{"home", "siteurl"} { // which wp-cli guesses wrong from another directory, unlike the browser
		run("php wp-cli.phar --path=public option update " + option + " https://blog.test")
	}
	b.addCronJob(t, site, "* * * * *", "echo ran >>ran.txt")
	put(t, spec, "bot.php", `<?php echo "bot begins\n"; while (true) sleep(1);`)
	pages := programsPage{b, site}
	job(t, b, b.confirm(t, pages.path(), pages.send(t, pages.path(), pages.path(), "name", "bot", "command", "php bot.php"), "Command: php bot.php"), "Succeeded")
	tab := redisPage{b, site + "/redis"}
	tab.add(t, "main", "64", "remove")
	// WordPress uses it as our page recommends, so its address is in there as well.
	config := string(readOptional("/var/www/blog.test/public/wp-config.php"))
	stop := strings.Index(config, "/* That's all, stop editing!")
	if stop < 0 {
		t.Fatalf("wp-config.php has no such comment: %s", config)
	}
	put(t, spec, "public/wp-config.php", config[:stop]+tab.copied(t, "lines-wordpress")+"\n\n"+config[stop:])
	run("php wp-cli.phar --path=public plugin install redis-cache --activate")
	run("php wp-cli.phar --path=public redis enable")

	installDeb(t, newDeb)
	checkInstalled(t, newVersion)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	within(t, 3*time.Minute, "the panel answers with the session from before", func() bool {
		a, err := b.try("GET", "/sites", nil)
		return err == nil && a.status == 200
	})
	within(t, 3*time.Minute, "the site is as this version has it", func() bool {
		out, _ := simplePanel("status", "blog.test", "--json") // which fails as long as something is wrong
		return strings.Contains(out, `"problems": []`)
	})

	home := func(name string) string {
		t.Helper()
		a := get(t, "https://"+name+"/")
		if a.status != 200 || !strings.Contains(a.body, "Hello world!") {
			t.Errorf("%s: %d %.300s", name, a.status, a.body)
		}
		return a.body
	}
	works := func() string { // what must not have started again
		var pids []string
		for _, unit := range []string{fpmUnit(spec) + ".service", programUnit(spec, "bot"), redisUnit(spec, "main")} {
			pid := property(t, unit, "MainPID")
			if pid == "0" || pid == "" {
				t.Errorf("%s does not run", unit)
			}
			pids = append(pids, pid)
		}
		return strings.Join(pids, " ")
	}
	home("blog.test")
	pids := works()
	send := func(name string, redirect bool) answer {
		t.Helper()
		form := formOn(t, b.get(t, site+"/settings"), site+"/name")
		if form.Get("redirect") != "on" {
			t.Errorf("the redirect is not proposed: %v", form)
		}
		form.Set("name", name)
		if !redirect {
			form.Del("redirect")
		}
		return b.post(t, site+"/name", form)
	}
	// commands are those that the page of a job shows.
	commands := func(path string) string {
		t.Helper()
		m := regexp.MustCompile(`(?s)<pre class="commands" id="step-commands">(.*?)</pre>`).FindStringSubmatch(b.get(t, path).body)
		if m == nil {
			t.Fatalf("the page of the job has no commands: %s", b.get(t, path).body)
		}
		return html.UnescapeString(m[1])
	}
	// renamed gives the site a name, and then runs these commands. Only a name that the server does not know needs a code.
	renamed := func(from, to string, redirect bool) {
		t.Helper()
		inRedis(t, spec, "main", "SET", "kept", "yes")
		stop := opensAllTheTime(roots, from, 250*time.Millisecond) // if they are more than WordPress can answer, nginx says 502
		answered := b.confirm
		if to == "blog.test" {
			answered = b.agree
		}
		path := started(t, to, answered(t, site+"/name", send(to, redirect), from+" gets the name "+to))
		status, log := b.jobEnds(t, to, path)
		time.Sleep(time.Second)
		got := stop()
		t.Logf("%s to %s: %s %q, visitors of the old name got %v", from, to, status, log, got)
		if status != "Succeeded" {
			t.Fatalf("%s: %s %q", to, status, log)
		}
		if redirect {
			for answer := range got {
				if answer != "200" && answer != "308 https://"+to+"/" {
					t.Errorf("somebody who has opened %s got %q: %s", from, answer, readOptional("/var/log/simple-panel/sites/blog.test/error.log"))
				}
			}
		}
		if !trusts(roots, to, "443") {
			t.Errorf("%s has no certificate", to)
		}
		if got := inRedis(t, spec, "main", "GET", "kept"); got != "yes" {
			t.Errorf("Redis has %q", got)
		}
		if before := home(to); !strings.Contains(before, "//"+from) {
			t.Errorf("WordPress does not know its old address any more, so the commands prove nothing: %s", before)
		}
		// Addresses of others that only begin with the old name stay.
		links := strings.NewReplacer("NAME", from).Replace("https://NAME/a https://NAME.pl/b https://NAMEing.example/c")
		draft := strings.TrimSpace(run("php wp-cli.phar --path=public post create --post_title=others --post_status=draft --post_content='" + links + "' --porcelain"))
		run(commands(path))
		if got, want := strings.TrimSpace(run("php wp-cli.phar --path=public post get "+draft+" --field=content")), strings.Replace(links, "//"+from+"/a", "//"+to+"/a", 1); got != want {
			t.Errorf("the links are %s, want %s", got, want)
		}
		if after := home(to); strings.Contains(after, "//"+from) || !strings.Contains(after, "//"+to) {
			t.Errorf("WordPress still leads to %s: %s", from, after)
		}
		if now := works(); now != pids {
			t.Errorf("something of the site has started again: %s, and then %s", pids, now)
		}
	}

	// Nothing happens as long as the name does not lead here.
	points(t, "news.test")
	refused := send("news.test", true)
	for _, says := range []string{"news.test does not lead to this server yet: it has no DNS record. Nothing was changed.", "<code>news.test</code>", "Check again"} {
		if refused.status != 422 || !strings.Contains(html.UnescapeString(refused.body), says) {
			t.Errorf("without DNS: %d, and no %q", refused.status, says)
		}
	}
	points(t, "news.test", publicIP)
	renamed("blog.test", "news.test", true)
	if x := get(t, "https://blog.test/a?b=c"); x.status != 308 || x.header.Get("Location") != "https://news.test/a?b=c" {
		t.Errorf("the old name: %+v", x)
	}
	put(t, spec, "ran.txt", "")
	within(t, 2*time.Minute, "the cron job runs", func() bool { return strings.Contains(string(readOptional("/var/www/blog.test/ran.txt")), "ran") })
	wantPage(t, "the list", b.get(t, "/sites"), ">news.test</a>")
	wantPage(t, "the overview", b.get(t, site), "blog.test leads here", "/var/www/blog.test/public")
	wantPage(t, "the server", b.get(t, site+"/server"), "The server matches the settings")
	if out, code := owner.run("simple-panel status"); code != 0 || !strings.Contains(out, "news.test") {
		t.Errorf("the user of the site asks how it is: exit %d %s", code, out)
	}
	mustRun(t, "backup", "run", "--site", "news.test")

	// Let's Encrypt refuses the next one. The site stays what it is, also after another change.
	points(t, refusedName, publicIP)
	path := started(t, "a name that is refused", b.confirm(t, site+"/name", send(refusedName, true), "news.test gets the name "+refusedName))
	if status, log := b.jobEnds(t, "a name that is refused", path); status != "Failed" {
		t.Errorf("a name that is refused: %s %q", status, log)
	}
	wantPage(t, "after that", b.get(t, site+"/settings"), "<h1>news.test</h1>")
	b.jobSucceeds(t, "the settings again", b.post(t, site+"/apply", url.Values{"version": {b.fieldOf(t, site+"/settings", "version")}}))
	if record := string(readOptional("/etc/simple-panel/sites/blog.test.json")); strings.Contains(record, refusedName) || !strings.Contains(record, `"Main": "news.test"`) {
		t.Errorf("the settings on the server: %s", record)
	}
	home("news.test")

	// And back, without the name of the meantime.
	pids = works()
	renamed("news.test", "blog.test", false)
	if trusts(roots, "news.test", "443") {
		t.Error("news.test still leads to the site")
	}
	if spec, err := call[api.SiteState](t, api.OpSiteStatus, api.SiteRef{Domain: spec.Domain}); err != nil || len(spec.Drift) > 0 || spec.Attention != "" {
		t.Errorf("at the end: %+v %v", spec, err)
	}

	// With www, which WordPress takes for a matter of its own.
	points(t, "www.blog.test", publicIP)
	path = started(t, "with www", b.confirm(t, site+"/name", send("www.blog.test", true), "sends everybody back to the old name until you have run the commands"))
	if status, log := b.jobEnds(t, "with www", path); status != "Succeeded" {
		t.Fatalf("with www: %s %q", status, log)
	}
	x := get(t, "https://www.blog.test/")
	if x.status != 301 || x.header.Get("Location") != "https://blog.test/" { // or the question says something that is not so
		t.Errorf("with www, before the commands: %d %s", x.status, fmt.Sprint(x.header))
	}
	run(commands(path))
	if after := home("www.blog.test"); strings.Contains(after, "//blog.test") {
		t.Errorf("with www: %s", after)
	}

	// A name that begins with an earlier one, while WordPress calls itself www. The commands find each of the old names, and not the new
	// one, also if somebody runs them again.
	const longer = "blog.test.example"
	points(t, longer, publicIP)
	post := strings.TrimSpace(run("php wp-cli.phar --path=public post create --post_title=links --post_status=publish --post_content='https://blog.test/a https://www.blog.test/b https://" + longer + "/c and https://blog.test.' --porcelain"))
	path = started(t, longer, b.confirm(t, site+"/name", send(longer, true), "www.blog.test gets the name "+longer))
	if status, log := b.jobEnds(t, longer, path); status != "Succeeded" {
		t.Fatalf("%s: %s %q", longer, status, log)
	}
	for range 2 {
		run(commands(path))
		want := strings.NewReplacer("NEW", longer).Replace("https://NEW/a https://NEW/b https://NEW/c and https://NEW.")
		if got := strings.TrimSpace(run("php wp-cli.phar --path=public post get " + post + " --field=content")); got != want {
			t.Errorf("the links are %s, want %s", got, want)
		}
		if after := home(longer); strings.Contains(after, "//www.blog.test") || strings.Contains(after, "//blog.test/") {
			t.Errorf("%s: %s", longer, after)
		}
	}
}
