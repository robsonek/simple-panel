//go:build vm

package vm

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// From the button on the page PHP to an extension that works in the pages, the cron jobs and the SSH
// sessions of a site, and back. Each extension of the list is loaded in the sandbox of a site. A site with another version sees nothing of it.
func TestPHPExtensions(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	needCron(t)
	needSandbox(t)
	outsideNetwork(t)
	aptGet(t, "update")
	b := signedInPanel(t)
	b.does(t, "complete PHP 8.4", "/php/install", url.Values{"php": {"8.4"}, "repair": {"1"}}) // the VM has only a part of it

	// It draws an image, so that ImageMagick has to load what it needs as well.
	const draw = `if (!extension_loaded("imagick")) { echo "none"; } else { $i = new Imagick(); $i->newImage(20, 20, "red"); $i->setImageFormat("png"); echo "png ", strlen($i->getImageBlob()) > 50 ? "drawn" : "empty"; }`
	a := b.post(t, "/sites", url.Values{"domain": {"one.test"}, "kind": {"php"}, "php": {"8.4"}, "public_dir": {"public"}})
	if a.status != http.StatusSeeOther {
		t.Fatalf("new site: %d %s", a.status, a.body)
	}
	within(t, time.Minute, "the site is created", func() bool { return strings.Contains(b.get(t, "/sites/1").body, ">Active</span>") })
	one, other := phpSpec(t, "one.test", "8.4"), phpSpec(t, "other.test", "8.3")
	mustApply(t, other)
	for _, spec := range []api.SiteSpec{one, other} {
		put(t, spec, "public/index.php", "<?php "+draw)
	}
	key, public := newKey(t, "ola")
	applyKeys(t, one, public)
	ola := visitorOf{t, clientIP(2), one, key}
	applyCron(t, one, cronJobSpec(t, 1, never, "php draw.php"))
	put(t, one, "draw.php", "<?php "+draw)

	page := func(spec api.SiteSpec) string {
		t.Helper()
		answer, err := request("http://"+spec.Domain.String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		return answer.body
	}
	says := func(when, want string) {
		t.Helper()
		eventually(t, when+": the page of one.test says "+want, func() bool { return page(one) == want })
		if got := page(other); got != "none" {
			t.Errorf("%s: the page of a site with PHP 8.3 says %q", when, got)
		}
		if out, code := ola.run("php draw.php"); code != 0 || strings.TrimSpace(out) != want {
			t.Errorf("%s: SSH says %q, %d", when, out, code)
		}
		began := time.Now().Add(-time.Second)
		startCron(t, one, 1)
		if out := ranSince(t, one, 1, began, time.Minute); strings.TrimSpace(string(out.Output)) != want {
			t.Errorf("%s: the cron job says %q", when, out.Output)
		}
	}
	units := []string{"sp-fpm-" + one.User.String() + ".service", "sp-fpm-" + other.User.String() + ".service"}
	change := func(what string, form url.Values, want string) (log []string) {
		t.Helper()
		path := "/php/extensions/" + what
		status, log := b.jobEnds(t, what, started(t, what, b.confirm(t, path, b.post(t, path, form), want)))
		if status != "Succeeded" {
			t.Fatalf("%s: %s\n%s", what, status, strings.Join(log, "\n"))
		}
		return log
	}
	says("before", "none")
	before := mainPIDs(t, units...)
	imagick := url.Values{"php": {"8.4"}, "extension": {"imagick"}}
	wantPage(t, "page PHP", b.get(t, "/php"), `id="extensions-8.4"`, `Add<span class="visually-hidden">: imagick, PHP 8.4</span>`)
	log := change("add", imagick, "All sites with this version get it, also in their cron jobs, programs and SSH sessions: one.test.")
	if got := strings.Join(log, "\n"); !strings.Contains(got, "Restarting the PHP of one.test") || strings.Contains(got, "other.test") {
		t.Errorf("the job says\n%s", got)
	}
	after := mainPIDs(t, units...)
	if after[units[0]] == before[units[0]] || after[units[1]] != before[units[1]] {
		t.Errorf("PIDs %v, then %v", before, after)
	}
	says("added", "png drawn")
	if path, err := exec.LookPath("gs"); err == nil {
		t.Errorf("Ghostscript was installed: %s", path)
	}
	wantPage(t, "page PHP", b.get(t, "/php"), `Remove<span class="visually-hidden">: imagick, PHP 8.4</span>`)
	checkHealthy(t, one)
	// What the tabs of a site say if all is well has to come true on a real server, and what they say if PHP does not run.
	wantPage(t, "tab PHP", b.get(t, "/sites/1/php"), "PHP of this site runs with what is saved here.")
	wantPage(t, "tab Certificate", b.get(t, "/sites/1/tls"), ">Self-signed</span>", "o certificate from Let's Encrypt yet, ")
	output(t, "/usr/bin/systemctl", "stop", units[0])
	wantPage(t, "tab PHP", b.get(t, "/sites/1/php"), "PHP of this site does not run, so the site shows only errors.")
	output(t, "/usr/bin/systemctl", "start", units[0])
	mainPIDs(t, units...)
	wantPage(t, "tab PHP", b.get(t, "/sites/1/php"), "PHP of this site runs with what is saved here.")

	// One that PHP cannot load goes again, and no site is restarted.
	module := phpModule(t, "8.4", "gmp")
	output(t, "/usr/bin/dpkg-divert", "--local", "--rename", "--divert", "/usr/lib/php/away-gmp.so", "--add", module)
	before = mainPIDs(t, units...)
	version, gmp := parse(t, ident.ParsePHPVersion, "8.4"), parse(t, ident.ParsePHPExtension, "gmp")
	_, err := call[struct{}](t, api.OpPHPExtensionAdd, api.PHPExtensionRef{Version: version, Extension: gmp})
	if err == nil || !strings.Contains(err.Error(), "PHP 8.4 does not load it") || !strings.Contains(err.Error(), "was removed again") {
		t.Errorf("an extension without its file: %v", err)
	}
	if status := output(t, "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status}", "php8.4-gmp"); status == "installed" {
		t.Error("it is still installed")
	}
	if after := mainPIDs(t, units...); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("PIDs %v, then %v", before, after)
	}

	output(t, "/usr/bin/dpkg-divert", "--local", "--rename", "--divert", "/usr/lib/php/away-gmp.so", "--remove", module)

	var names []string
	for _, extension := range ident.PHPExtensions() {
		names = append(names, extension.String())
		if _, err := call[struct{}](t, api.OpPHPExtensionAdd, api.PHPExtensionRef{Version: version, Extension: extension}); err != nil {
			t.Errorf("%s: %v", extension, err)
		}
	}
	all := strings.Join(names, " ")
	loaded := `<?php echo implode(" ", array_filter(explode(" ", "` + all + `"), "extension_loaded"));`
	put(t, one, "public/loaded.php", loaded)
	put(t, one, "loaded.php", loaded)
	if a, err := request("http://one.test/loaded.php", nil); err != nil || a.body != all {
		t.Errorf("the pages of a site have %q, %v", a.body, err)
	}
	if out, _ := ola.run("php loaded.php"); strings.TrimSpace(out) != all {
		t.Errorf("SSH has %q", out)
	}
	if _, err := exec.LookPath("gs"); err == nil {
		t.Error("one of them brings Ghostscript")
	}
	// PHP that has started before an extension was added is named, as after an interruption.
	list := func() api.PHPList {
		t.Helper()
		list, err := call[api.PHPList](t, api.OpPHPList, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	if got := list(); len(got.Outdated) > 0 || got.Ghostscript {
		t.Errorf("every site has them: %+v", got)
	}
	aptGet(t, "remove", "php8.4-soap")
	output(t, "/usr/bin/systemctl", "restart", units[0])
	mainPIDs(t, units...)
	aptGet(t, "install", "php8.4-soap")
	if got := list(); len(got.Outdated["8.4"]) != 1 || got.Outdated["8.4"][0] != "one.test" {
		t.Errorf("a site without soap: %v", got.Outdated)
	}
	wantPage(t, "page PHP", b.get(t, "/php"), "Not all sites with PHP 8.4 use its extensions yet:")

	change("remove", imagick, "All sites with this version lose it")
	says("removed", "none")
	checkHealthy(t, one)
	noErrors(t)
}

// phpModule is where the package of an extension puts its file.
func phpModule(t *testing.T, version, name string) string {
	t.Helper()
	dir := strings.TrimSpace(output(t, "/usr/bin/php"+version, "-r", "echo ini_get('extension_dir');"))
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	return dir + "/" + name + ".so"
}
