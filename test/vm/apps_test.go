//go:build vm

package vm

import (
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/notify/mailtest"
)

// These checks go through real applications in sites as the panel makes them, whose network is closed and has no exceptions:
// what they need works, and what is refused looks as the documentation says and works after the button that it names.

// panelWithRules is signedInPanel on a server whose setup has come to its end: only then does the agent keep the rules, and say
// whether they are in place.
func panelWithRules(t *testing.T) *browser {
	t.Helper()
	needRules(t)
	if err := os.MkdirAll("/etc/simple-panel", 0o755); err != nil {
		t.Fatal(err)
	}
	finishedSetup(t)
	b := signedInPanel(t)
	eventually(t, "the rules are there", tableLoaded)
	return b
}

const providerName = "smtp.provider.test"

// mailProvider is a mail server in the internet, as far as the rules know. It is one of our own, so no mail leaves the VM.
func mailProvider(t *testing.T) *mailtest.Server {
	t.Helper()
	var provider *mailtest.Server
	var err error
	listening := make(chan struct{})
	go func() {
		defer close(listening)
		runtime.LockOSThread() // never unlocked, so the thread ends with this goroutine
		var ns *os.File
		if ns, err = os.Open("/run/netns/" + outside); err != nil {
			return
		}
		defer ns.Close()
		if err = unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			return
		}
		provider, err = mailtest.Start(clientIP(2)+":587", mailtest.How{Name: providerName, Auth: "PLAIN LOGIN", User: "me", Password: "secret"})
	}()
	<-listening
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	appendTo(t, "/etc/hosts", clientIP(2)+" "+providerName+"\n")
	if err := os.WriteFile("/usr/local/share/ca-certificates/provider.crt", provider.CA(), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/sbin/update-ca-certificates")
	return provider
}

// ownMailServer is one of the owner on this server. As that of Debian, it offers TLS with a certificate that is not for 127.0.0.1.
func ownMailServer(t *testing.T) *mailtest.Server {
	t.Helper()
	s, err := mailtest.Start("127.0.0.1:25", mailtest.How{Name: "mail.example.com", Open: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// siteOnPage returns the address of a site in the panel.
func siteOnPage(t *testing.T, b *browser, name string) string {
	t.Helper()
	m := regexp.MustCompile(`<a href="(/sites/\d+)">` + regexp.QuoteMeta(name) + `</a>`).FindStringSubmatch(b.get(t, "/sites").body)
	if m == nil {
		t.Fatalf("the panel does not list %s", name)
	}
	return m[1]
}

// allowPort is what the documentation says about a refused port of this server: the tab lists it, and its form allows it.
func allowPort(t *testing.T, b *browser, name, port string) {
	t.Helper()
	tab := siteOnPage(t, b, name) + "/network"
	page := b.get(t, tab)
	if !strings.Contains(html.UnescapeString(page.body), `it is most likely in the list above, and its log has "Connection refused" or "Could not connect to server", with an address and a port. Allow just that.`) {
		t.Errorf("the tab does not say what to do: %s", page.body)
	}
	list := strings.Join(strings.Fields(html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(b.get(t, tab+"/now").body, " "))), " ")
	if _, refused, found := strings.Cut(list, "Refused lately"); !found || !strings.Contains(refused, "Port "+port+" of this server") {
		t.Errorf("the tab does not list port %s: %s", port, list)
	}
	question := b.post(t, tab+"/allow-port", url.Values{"version": {versionOn(t, page)}, "port": {port}})
	job(t, b, b.confirm(t, tab+"/allow-port", question, "This lets "+name+" reach port "+port+" of this server"), "Succeeded")
}

// wasRefused makes sure that a site was refused this and nothing else, such as "25" for a port of this server. So nothing that the
// application has done by itself needs an exception that the documentation does not name. Pings and the addresses at which clouds
// hand out secrets are refused without a note, so nothing is said about them.
func wasRefused(t *testing.T, spec api.SiteSpec, want ...string) {
	t.Helper()
	network := networkOf(t, spec)
	if !network.Network.Closed || network.Rules != api.NetworkRulesLoaded || network.Problem != "" || network.Since.IsZero() {
		t.Errorf("nobody can tell what %s was refused: %+v", spec.Domain, network)
	}
	refused := network.Refused
	var got []string
	for _, note := range slices.Concat(refused.Here, refused.Away, refused.Helpers) {
		var words []string
		if note.Address != nil {
			words = append(words, note.Address.String())
		}
		if note.Port != nil {
			words = append(words, note.Port.String())
		}
		got = append(got, strings.Join(words, " "))
	}
	slices.Sort(got)
	if got = slices.Compact(got); !slices.Equal(got, want) || refused.HereFull || refused.AwayFull || refused.HelpersFull || refused.More > 0 {
		t.Errorf("%s was refused %q, want %q: %+v", spec.Domain, got, want, refused)
	}
}

// arrives waits until a server has mails with these subjects, in this order and no others.
func arrives(t *testing.T, what string, server *mailtest.Server, subjects ...string) {
	t.Helper()
	becomes(20*time.Second, func() bool { return len(server.Mails()) >= len(subjects) })
	var got []string
	for _, mail := range server.Mails() {
		got = append(got, mail.Subject())
	}
	if !slices.Equal(got, subjects) {
		t.Errorf("%s: mails about %q have arrived, want %q: %q", what, got, subjects, server.Said())
	}
}

// siteHealth prints what WordPress says about its server under Site Health, as far as it asks somebody for that.
const siteHealth = `<?php
require __DIR__ . '/wp-load.php';
require_once ABSPATH . 'wp-admin/includes/admin.php';
require_once ABSPATH . 'wp-admin/includes/class-wp-site-health.php';
wp_set_current_user(1);
foreach (['loopback_requests', 'rest_availability', 'dotorg_communication', 'background_updates', 'http_requests'] as $name) {
    $result = WP_Site_Health::get_instance()->{"get_test_$name"}();
    echo $name, ': ', $result['status'], ' ', $result['label'], $result['status'] == 'good' ? '' : strip_tags($result['description']), "\n";
}
$answer = wp_remote_get('http://127.0.0.1:3000/');
echo 'port 3000: ', is_wp_error($answer) ? $answer->get_error_message() : 'reached', "\n";
`

// checkWordPressOnAClosedSite has the guide for WordPress from its cron job to its mails, and what WordPress does by itself.
func checkWordPressOnAClosedSite(t *testing.T, b *browser, spec api.SiteSpec, run func(string) string) {
	t.Helper()
	name := spec.Domain.String()
	const wp = "php wp-cli.phar --path=public "
	appendTo(t, "/etc/hosts", serverIP+" "+name+"\n"+serverIPv6+" "+name+"\n") // as its DNS has it
	page := siteOnPage(t, b, name)
	provider := mailProvider(t)
	const reset = "[Blog] Password Reset"

	for _, option := range []string{"home", "siteurl"} { // which wp-cli guesses wrong from another directory, unlike the browser
		run(wp + "option update " + option + " http://" + name)
	}

	// Updates of the core and of a plugin.
	latest := strings.TrimSpace(run(wp + "core version"))
	run(`curl -sSf https://api.wordpress.org/core/version-check/1.7/ | php -r '$all = array_unique(array_column(json_decode(stream_get_contents(STDIN), true)["offers"], "version")); echo array_values($all)[1];' >older
` + wp + `core update --version="$(cat older)" --force`)
	if older := strings.TrimSpace(run(wp + "core version")); older == latest {
		t.Fatalf("%s is the oldest version that there is", older)
	}
	run(wp + "core update --version=" + latest)
	run(wp + "core update-db")
	if now := strings.TrimSpace(run(wp + "core version")); now != latest {
		t.Errorf("after the update WordPress is %s, want %s", now, latest)
	}
	run(wp + "plugin install akismet --version=5.0 --force")
	if out := run(wp + "plugin update akismet"); !strings.Contains(out, "Updated 1 of 1 plugins") {
		t.Errorf("the update of a plugin: %s", out)
	}

	// What it asks itself and wordpress.org.
	put(t, spec, "public/health.php", siteHealth)
	owner := newGuest(t, name) // the check of the REST API hands on who has logged in
	owner.get("/wp-login.php")
	login, err := owner.client.PostForm("http://"+name+"/wp-login.php", url.Values{"log": {"ola"}, "pwd": {"secret-for-a-test"}, "testcookie": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	login.Body.Close()
	answer, err := owner.client.Get("http://" + name + "/health.php")
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	data, err := io.ReadAll(answer.Body)
	if err != nil {
		t.Fatal(err)
	}
	health := string(data)
	t.Logf("Site Health of %s:\n%s", name, health)
	if strings.Count(health, ": good ") != 5 || !strings.Contains(health, "port 3000: cURL error 7: Failed to connect to 127.0.0.1 port 3000") || !strings.Contains(health, "Could not connect to server") {
		t.Errorf("Site Health of a closed site: %s", health)
	}

	// The cron job of the guide. A run that a visitor has started keeps others off for a minute.
	config := "/var/www/" + name + "/public/wp-config.php"
	clean := string(readOptional(config))
	const stop = "/* That's all, stop editing!"
	set := func(lines string) {
		t.Helper()
		if !strings.Contains(clean, stop) {
			t.Fatalf("wp-config.php has no such comment: %s", clean)
		}
		put(t, spec, "public/wp-config.php", strings.Replace(clean, stop, lines+"\n"+stop, 1))
		run("simple-panel site reload") // PHP would go on with the file from before for two seconds
	}
	withoutCron := docBlock(t, "wordpress.md", "php", "DISABLE_WP_CRON")
	set(withoutCron)
	put(t, spec, "public/wp-content/mu-plugins/due.php", "<?php add_action('sp_due', fn () => file_put_contents('/var/www/"+name+"/due', 'done'));")
	run(wp + `eval 'wp_schedule_single_event(time() - 5, "sp_due");'`)
	id := b.addCronJob(t, page, "0 0 29 2 *", strings.TrimSpace(docBlock(t, "wordpress.md", "sh", "wp-cron.php")))
	if !becomes(100*time.Second, func() bool {
		if out := runNow(t, spec, id); out.Last.ExitCode != 0 || len(out.Output) > 0 {
			t.Fatalf("the cron job: %+v %s", out.Last, out.Output)
		}
		return exists("/var/www/" + name + "/due")()
	}) {
		t.Error("the cron job does not do what is due")
	}

	// Mails. The plugin takes its settings from the configuration.
	run(wp + "plugin install wp-mail-smtp --activate")
	mails := func(settings string) {
		set(withoutCron + "define('WPMS_ON', true); define('WPMS_MAILER', 'smtp'); define('WPMS_MAIL_FROM', 'blog@example.com'); define('WPMS_MAIL_FROM_FORCE', true);\n" + settings)
	}
	lostPassword := func() string {
		t.Helper()
		a, err := httpClient.PostForm("http://"+name+"/wp-login.php?action=lostpassword", url.Values{"user_login": {"ola"}, "redirect_to": {""}})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Body.Close()
		if a.StatusCode == http.StatusFound && strings.Contains(a.Header.Get("Location"), "checkemail=confirm") {
			return "sent"
		}
		return get(t, "http://"+name+"/failed.php").body
	}
	// WordPress tells a visitor nothing about the reason. A plugin shows it on the page for a test mail.
	put(t, spec, "public/failed.php", "<?php require __DIR__ . '/wp-load.php'; add_action('wp_mail_failed', fn ($error) => print($error->get_error_message())); wp_mail('reader@example.com', 'test', 'test');")
	mails("define('WPMS_SMTP_HOST', '" + providerName + "'); define('WPMS_SMTP_PORT', 587); define('WPMS_SSL', 'tls'); define('WPMS_SMTP_AUTH', true); define('WPMS_SMTP_USER', 'me'); define('WPMS_SMTP_PASS', 'secret');")
	if got := lostPassword(); got != "sent" {
		t.Errorf("with a provider: %s", got)
	}
	arrives(t, "a provider", provider, reset)
	const here = "define('WPMS_SMTP_HOST', '127.0.0.1'); define('WPMS_SMTP_PORT', 25); define('WPMS_SSL', ''); define('WPMS_SMTP_AUTH', false); "
	server := ownMailServer(t)
	mails(here + "define('WPMS_SMTP_AUTOTLS', false);")
	if got := lostPassword(); !strings.Contains(got, "Could not connect to SMTP host. Failed to connect to server") {
		t.Errorf("with the mail server of this server: %q", got)
	}
	allowPort(t, b, name, "25")
	if got := lostPassword(); got != "sent" {
		t.Errorf("after port 25 was allowed: %s", got)
	}
	arrives(t, "this server", server, reset)
	mails(here + "define('WPMS_SMTP_AUTOTLS', true);")
	if got := lostPassword(); !strings.Contains(got, "stream_socket_enable_crypto") {
		t.Errorf("with TLS as the plugin has it: %q", got)
	}
	arrives(t, "this server without a certificate", server, reset)

	wasRefused(t, spec, "25", "3000")
	run(wp + "plugin uninstall wp-mail-smtp --deactivate")
	put(t, spec, "public/wp-config.php", clean)
	run("rm public/failed.php public/health.php public/wp-content/mu-plugins/due.php")
}

const closedLaravel = `
Route::get('/closed/own', fn () => Illuminate\Support\Facades\Http::get('http://shop.test/up')->status());
Route::get('/closed/port', fn () => Illuminate\Support\Facades\Http::get('http://127.0.0.1:3000')->status());
Route::get('/closed/mail', function () { App\Jobs\Note::dispatchSync('at once'); return 'sent'; });
Route::get('/closed/queue', function () { App\Jobs\Note::dispatch('queued'); return 'queued'; });
Route::get('/invoice/{number}', function ($number) {
    abort_if($number != 1, 503);
    file_put_contents(storage_path('printed'), 'invoice '.$number);
    return '<title>Invoice of the test</title><h1>Invoice</h1>';
});
function closedPDF(string $of) {
    $file = storage_path('app/invoice.pdf');
    if (file_exists($file)) unlink($file);
    match ($of) {
        'url' => (function () { URL })(),
        'missing' => (function () { MISSING })(),
        'html' => (function () { HTML })(),
    };
    $pdf = file_get_contents($file);
    return substr($pdf, 0, 5).(str_contains($pdf, 'Invoice of the test') ? ' of the invoice' : ' of something else');
}
Route::get('/closed/pdf/{of}', fn ($of) => closedPDF($of));
`

// checkLaravelOnAClosedSite has what the guide for Laravel says besides the queue and Redis. uses gives the project a file .env.
func checkLaravelOnAClosedSite(t *testing.T, b *browser, spec api.SiteSpec, site func(string) string, uses func(string)) {
	t.Helper()
	const project, home = "/var/www/shop.test/current/", "http://shop.test"
	appendTo(t, "/etc/hosts", serverIP+" shop.test\n"+serverIPv6+" shop.test\n")
	provider := mailProvider(t)
	// The project is in the directory current again, as the page has it, and no link to a release.
	site(`release=$(readlink -f current); [ -L current ] && rm current && cp -a "$release" current`)
	pdf := docBlock(t, "laravel.md", "php", "Browsershot::url(")
	const documented = `Browsershot::url('https://example.com/invoice/1')`
	if !strings.Contains(pdf, documented) {
		t.Fatalf("the page about Laravel has another example: %s", pdf)
	}
	prints := func(what string) string {
		return strings.Replace(pdf, documented, `\Spatie\Browsershot\Browsershot::`+what, 1)
	}
	routes := strings.NewReplacer("URL", prints("url('"+home+"/invoice/1')"), "MISSING", prints("url('"+home+"/invoice/2')"),
		"HTML", prints("html('<title>Invoice of the test</title><h1>Invoice</h1>')")).Replace(closedLaravel)
	put(t, spec, "current/app/Jobs/Note.php", `<?php namespace App\Jobs;
class Note implements \Illuminate\Contracts\Queue\ShouldQueue {
    use \Illuminate\Foundation\Queue\Queueable;
    public function __construct(public string $subject) {}
    public function handle(): void { \Illuminate\Support\Facades\Mail::raw('x', fn ($mail) => $mail->to('reader@example.com')->subject($this->subject)); }
}`)
	put(t, spec, "current/routes/web.php", string(readOptional(project+"routes/web.php"))+routes)
	put(t, spec, "current/routes/console.php", string(readOptional(project+"routes/console.php"))+"\nIlluminate\\Support\\Facades\\Schedule::call(fn () => file_put_contents(storage_path('scheduled'), 'done'))->everyMinute();\n")
	env := string(readOptional(project + ".env"))
	withMail := func(lines string) {
		uses(regexp.MustCompile(`(?m)^MAIL_(MAILER|SCHEME|URL|HOST|PORT|USERNAME|PASSWORD)=.*\n`).ReplaceAllString(env, "") + "\n" + lines)
	}
	says := func(when, path, want string) {
		t.Helper()
		if a := get(t, home+path); a.status != http.StatusOK || a.body != want {
			t.Errorf("%s: %s says %d %.600s, want %q", when, path, a.status, a.body, want)
		}
	}
	const errors = `grep "ERROR: " current/storage/logs/laravel.log | tail -n 1 | cut -c -600`
	refused := func(path, want string) {
		t.Helper()
		if a := get(t, home+path); a.status != http.StatusInternalServerError {
			t.Errorf("%s: %d %.300s", path, a.status, a.body)
		}
		if log := site(errors); !strings.Contains(log, want) {
			t.Errorf("%s: the log has %s, want %q", path, log, want)
		}
	}
	work := func() { site("php current/artisan queue:work --stop-when-empty") }

	withMail("MAIL_MAILER=smtp\nMAIL_HOST=" + providerName + "\nMAIL_PORT=587\nMAIL_USERNAME=me\nMAIL_PASSWORD=secret\n")
	says("its own domain", "/closed/own", "200")
	id := b.addCronJob(t, siteOnPage(t, b, "shop.test"), "0 0 29 2 *", strings.TrimSpace(docBlock(t, "laravel.md", "sh", "schedule:run")))
	if out := runNow(t, spec, id); out.Last.ExitCode != 0 || !exists(project+"storage/scheduled")() {
		t.Errorf("the scheduler: %+v %s", out.Last, out.Output)
	}
	says("a provider", "/closed/mail", "sent")
	says("a provider", "/closed/queue", "queued")
	work()
	arrives(t, "a provider", provider, "at once", "queued")
	refused("/closed/port", "cURL error 7: Failed to connect to 127.0.0.1 port 3000")

	// The mail server of this server: refused, allowed, and what has failed is done again.
	server := ownMailServer(t)
	withMail(docBlock(t, "laravel.md", "ini", "MAIL_URL"))
	refused("/closed/mail", "Unable to connect to 127.0.0.1:25 (Connection refused)")
	says("this server", "/closed/queue", "queued")
	work()
	arrives(t, "refused", server)
	if failed := site("php current/artisan queue:failed"); !strings.Contains(failed, `App\Jobs\Note`) {
		t.Errorf("the job is not among those that have failed: %s", failed)
	}
	allowPort(t, b, "shop.test", "25")
	site("php current/artisan queue:retry all")
	work()
	arrives(t, "after port 25 was allowed", server, "queued")
	says("this server", "/closed/mail", "sent")
	arrives(t, "after port 25 was allowed", server, "queued", "at once")

	// A PDF. The browser talks to its helper at a port of the kernel's choice.
	command := strings.Fields(strings.Replace(docBlock(t, "laravel.md", "sh", "apt-get install chromium"), "sudo apt-get", "", 1))
	aptGet(t, command...)
	site(docBlock(t, "laravel.md", "sh", "spatie/browsershot"))
	says("a PDF", "/closed/pdf/url", "%PDF- of the invoice")
	if printed := string(readOptional(project + "storage/printed")); printed != "invoice 1" {
		t.Errorf("the browser has printed another page: %q", printed)
	}
	says("a PDF of a finished page", "/closed/pdf/html", "%PDF- of the invoice")
	refused("/closed/pdf/missing", "503")
	wasRefused(t, spec, "25", "3000")
	uses(env)
}

// A build with Node over SSH, as somebody does it who has no other computer for that, and a site in front of an application that
// listens at a port of this server. Both sites are made in the panel, and nothing is allowed until the end.
func TestNodeOnAClosedSite(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	needSandbox(t)
	b := panelWithRules(t)
	outsideNetwork(t)
	phpAsInstalled(t, "8.4")
	aptGet(t, "install", "nodejs", "npm")
	job(t, b, b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {"8.4"}, "public_dir": {"public"}}), "Succeeded")
	question := b.post(t, "/sites", url.Values{"domain": {"app.test"}, "kind": {"proxy"}, "proxy": {"http://127.0.0.1:3000"}})
	job(t, b, b.confirm(t, "/sites", question, "The network of the site is closed."), "Succeeded")
	in := func(name string) func(string) (string, int) {
		visitor := reloadVisitor(t, openSpec(t, name, "8.4"), "owner-of-"+name)
		appendTo(t, "/etc/hosts", serverIP+" "+name+"\n"+serverIPv6+" "+name+"\n")
		return func(command string) (string, int) {
			began := time.Now()
			out, code := visitor.run(command)
			t.Logf("%s$ %s\n%s[exit %d after %s]", name, command, out, code, time.Since(began).Round(time.Second))
			return out, code
		}
	}
	app, shop := in("app.test"), in("shop.test")
	must := func(command string) string {
		t.Helper()
		out, code := app("set -e -o pipefail\nexport CI=1 NEXT_TELEMETRY_DISABLED=1\n" + command)
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", command, code, out)
		}
		return out
	}

	// GitHub and the registry are in the internet.
	must("git clone --quiet --depth 1 https://github.com/laravel/laravel.git clone; test -f clone/composer.json")
	if out, _ := app("ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -T git@github.com"); !strings.Contains(out, "Permission denied (publickey)") {
		t.Errorf("GitHub over SSH, without a key: %s", out)
	}
	must("npx --yes create-next-app@latest next --yes --use-npm 2>&1 | tail -n 5")
	// Its workers talk to each other at ports of the kernel's choice.
	must("cd next; npm run build")
	if out, code := app("cd next; npm start"); code == 0 || !strings.Contains(out, "listen EPERM") {
		t.Errorf("an application that listens in a site: exit %d %s", code, out)
	}

	// The application is a service of its own, as the page about sites says.
	output(t, "/usr/sbin/useradd", "--system", "--no-create-home", "nextapp")
	write(t, "/etc/systemd/system/nextapp.service", "[Service]\nUser=nextapp\nWorkingDirectory=/srv/nextapp\nExecStart=/usr/bin/node node_modules/next/dist/bin/next start -H 127.0.0.1 -p 3000\n")
	output(t, "/usr/bin/cp", "-a", "/var/www/app.test/next", "/srv/nextapp")
	output(t, "/usr/bin/chown", "-R", "nextapp:", "/srv/nextapp")
	output(t, "/usr/bin/systemctl", "daemon-reload")
	output(t, "/usr/bin/systemctl", "start", "nextapp.service")
	t.Cleanup(func() { exec.Command("/usr/bin/systemctl", "stop", "nextapp.service").Run() })
	within(t, time.Minute, "the site shows its application", func() bool {
		a, err := request("http://app.test/", nil)
		return err == nil && a.status == http.StatusOK && strings.Contains(a.body, "<title>")
	})
	const status = "curl -sS -o /dev/null -w '%{http_code}\\n' "
	if out := must(status + "http://127.0.0.1:3000/"); out != "200\n" {
		t.Errorf("the application from its own site: %s", out)
	}

	// Another site reaches it by its domain, and by its port only once somebody has allowed that.
	if out, _ := shop(status + "http://app.test/"); out != "200\n" {
		t.Errorf("by its domain: %s", out)
	}
	for command, want := range map[string]string{ // as the table of the page about sites has them
		"curl -sS http://127.0.0.1:3000/":                                       "Failed to connect to 127.0.0.1 port 3000",
		`php -r 'file_get_contents("http://127.0.0.1:3000/");'`:                 "Connection refused",
		`php -r 'new mysqli("10.0.0.5", "me", "none");'`:                        "Connection refused",
		`php -r '(new Redis)->connect("127.0.0.1", 6379);'`:                     "Connection refused",
		`node -e 'fetch("http://127.0.0.1:3000/").catch(e => console.log(e))'`:  "ECONNREFUSED",
		"mariadb -h 10.0.0.5 -u me -pnone -e 'select 1'":                        "Can't connect to server on '10.0.0.5'",
		"ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new me@127.0.0.1": "port 22: Connection refused",
		"git ls-remote git@10.0.0.5:you/shop.git":                               "port 22: Connection refused",
		"git ls-remote https://10.0.0.5/you/shop.git":                           "Could not connect to server",
		`php -r 'fwrite(fsockopen("udp://10.0.0.5", 514), "x");'`:               "Operation not permitted",
		"ping -c 1 -W 1 10.0.0.5":                                               "Operation not permitted",
	} {
		if out, _ := shop(command); !strings.Contains(out, want) {
			t.Errorf("%s says %s, and the documentation %q", command, out, want)
		}
	}
	wasRefused(t, openSpec(t, "app.test", "8.4")) // which is worth something only if a refusal is seen there:
	app("curl -sS http://127.0.0.1:22/")
	wasRefused(t, openSpec(t, "app.test", "8.4"), "22")
	wasRefused(t, openSpec(t, "shop.test", "8.4"), "10.0.0.5 22", "10.0.0.5 3306", "10.0.0.5 443", "10.0.0.5 514", "22", "3000", "6379")
	allowPort(t, b, "shop.test", "3000")
	if out, _ := shop(status + "http://127.0.0.1:3000/"); out != "200\n" {
		t.Errorf("after its port was allowed: %s", out)
	}
	for _, name := range []string{"app.test", "shop.test"} {
		checkHealthy(t, openSpec(t, name, "8.4"))
	}
}
