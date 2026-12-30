//go:build vm

package vm

import (
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The tab Network with the real agent: what the panel says is what the site reaches. The application behind another site
// waits at port 3000.
func TestNetworkInThePanel(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	aptGet(t, "install", "nftables")
	if err := os.MkdirAll("/etc/simple-panel", 0o755); err != nil {
		t.Fatal(err)
	}
	finishedSetup(t) // before the agent starts, which makes no rules otherwise
	b := signedInPanel(t)
	networkScripts(t)
	spec := phpSpec(t, "app.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/shell.php", shell)
	eventually(t, "the rules are there", tableLoaded)

	m := regexp.MustCompile(`<a href="(/sites/\d+)">app\.test</a>`).FindStringSubmatch(b.get(t, "/sites").body) // which takes it over
	if m == nil {
		t.Fatal("the panel does not list the site")
	}
	site, tab := m[1], m[1]+"/network"
	says := func(when, address string, words ...string) {
		t.Helper()
		page := ""
		if !becomes(time.Minute, func() bool {
			a := b.get(t, address)
			page = strings.Join(strings.Fields(html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(a.body, " "))), " ")
			for _, w := range words {
				if !strings.Contains(page, w) {
					return false
				}
			}
			return a.status == http.StatusOK
		}) {
			t.Fatalf("%s: %s does not say %q: %s", when, address, words, page)
		}
	}
	reaches := func(when string, want bool) {
		t.Helper()
		got := php(t, spec, "python3 "+reachPath+" 'tcp 127.0.0.1 3000' 'tcp 127.0.0.1 3306'")
		if strings.Contains(got, "tcp 127.0.0.1 3000: reached") != want || !strings.Contains(got, "tcp 127.0.0.1 3306: reached") || !strings.Contains(got, "own 127.0.0.1: y") {
			t.Errorf("%s: %s", when, got)
		}
	}
	send := func(action string, fields ...string) answer {
		t.Helper()
		form := url.Values{"version": {versionOn(t, b.get(t, tab))}}
		for i := 0; i < len(fields); i += 2 {
			form.Set(fields[i], fields[i+1])
		}
		return b.post(t, tab+action, form)
	}
	// agree answers a question that needs no code.
	agree := func(action string, question answer, want string) {
		t.Helper()
		if question.status != http.StatusOK || strings.Contains(question.body, `name="confirm_code"`) || !strings.Contains(html.UnescapeString(question.body), want) {
			t.Fatalf("no question without a code, with %q: %d %s", want, question.status, question.body)
		}
		if strings.Contains(question.body, "Changed as well") || strings.Contains(question.body, "Not known") {
			t.Errorf("the panel and the server have the same settings: %s", question.body)
		}
		form := url.Values{}
		for _, field := range hiddenField.FindAllStringSubmatch(question.body, -1) {
			form.Add(html.UnescapeString(field[1]), html.UnescapeString(field[2]))
		}
		job(t, b, b.post(t, tab+action, form), "Succeeded")
	}

	says("closed", tab+"/now", "Closed This site reaches the internet")
	says("closed", tab, "Allow something else", "A port of this server")
	says("closed", site+"/server", "Network Closed")
	reaches("closed", false)
	says("what it was refused", tab+"/now", "There are no exceptions.", "Refused lately", "Port 3000 of this server", "The list also has what an intruder tries: allow above only what you know that the site needs.")
	if page := b.get(t, tab+"/now"); strings.Contains(page.body, "/network/allow-") {
		t.Errorf("a button for it: %s", page.body)
	}
	says("what it was refused", site+"/server", "New on the list of refusals: port 3000 of this server, since")

	if refused := send("/allow-port", "port", "40000"); refused.status != http.StatusUnprocessableEntity || !strings.Contains(refused.body, "is one of those that the system also gives to programs") {
		t.Errorf("a port of the kernel's choice: %d %s", refused.status, refused.body)
	}
	question := send("/allow-port", "port", "3000")
	reaches("before the code", false)
	job(t, b, b.confirm(t, tab+"/allow-port", question, "This lets app.test reach port 3000 of this server"), "Succeeded")
	says("an exception", tab+"/now", "Closed This site reaches", "and what you allow here: Port 3000 of this server Remove")
	says("an exception", site+"/server", "Network Closed With 1 exception.")
	reaches("an exception", true)
	job(t, b, b.confirm(t, tab+"/allow-network", send("/allow-network", "network", "10.1.2.3/24", "network_port", "5432"), "10.1.2.0/24 port 5432"), "Succeeded")

	agree("/remove", send("/remove", "exception", "port 3000 of this server"), "will not reach port 3000 of this server any more")
	says("taken back", tab+"/now", "Closed This site reaches", "and what you allow here: 10.1.2.0/24 port 5432 Remove")
	reaches("taken back", false)

	// Root has taken an exception away on the server. The settings of the panel would bring it back, which needs a code.
	allowed := allowing(t, spec, "3000")
	job(t, b, b.confirm(t, tab+"/allow-port", send("/allow-port", "port", "3000"), "This lets app.test reach port 3000"), "Succeeded")
	mustApply(t, spec)
	const refused = "The server refuses the site now what the settings of the panel allow: port 3000 of this server and 10.1.2.0/24 port 5432."
	says("taken away by root", tab+"/now", "On the server: closed, without exceptions.", "In the panel: closed, except for port 3000 of this server and 10.1.2.0/24 port 5432.")
	question = b.post(t, site+"/apply", url.Values{"version": {versionOn(t, b.get(t, tab))}})
	reaches("before the code", false)
	job(t, b, b.confirm(t, site+"/apply", question, refused), "Succeeded")
	reaches("allowed with a code", true)
	checkHealthy(t, allowed)

	// Turned off, it opens nothing: an SSH session would have it. Only the question before it is enabled says that.
	mustApply(t, spec)
	settings := func(enabled bool) answer {
		t.Helper()
		form := url.Values{"version": {versionOn(t, b.get(t, tab))}, "kind": {"php"}, "php": {"8.4"}, "public_dir": {"public"}}
		if enabled {
			form.Set("enabled", "on")
		}
		return b.post(t, site+"/settings", form)
	}
	session := func(when string, want bool) {
		t.Helper()
		got := output(t, "/usr/sbin/runuser", "-u", spec.User.String(), "--", "/usr/bin/python3", reachPath, "tcp 127.0.0.1 3000")
		if strings.Contains(got, "tcp 127.0.0.1 3000: reached") != want {
			t.Errorf("%s: %s", when, got)
		}
	}
	session("taken away by root", false)
	job(t, b, settings(false), "Succeeded")
	says("turned off", tab+"/now", "On the server: closed, without exceptions.")
	session("turned off", false)
	job(t, b, b.confirm(t, site+"/settings", settings(true), refused), "Succeeded")
	reaches("enabled with a code", true)
	session("enabled with a code", true)
	checkNewSites(t, b, says)
}

// checkNewSites creates sites on the page for that.
func checkNewSites(t *testing.T, b *browser, says func(when, address string, words ...string)) {
	t.Helper()
	says("the form", "/sites/new", "Its network is closed: it reaches the internet")
	create := func(domain string) url.Values {
		return url.Values{"domain": {domain}, "kind": {"php"}, "php": {"8.4"}, "public_dir": {"public"}}
	}
	job(t, b, b.post(t, "/sites", create("new.test")), "Succeeded")
	spec := phpSpec(t, "new.test", "8.4")
	path := regexp.MustCompile(`<a href="(/sites/\d+)">new\.test</a>`).FindStringSubmatch(b.get(t, "/sites").body)
	if path == nil {
		t.Fatal("the panel does not list the new site")
	}
	says("a new site without files", path[1]+"/server", "The server matches the settings.", "such as a mail server at 127.0.0.1", "allow that")
	says("a new site", path[1]+"/network/now", "Closed This site reaches the internet", "The panel has noted no refusal")
	put(t, spec, "public/shell.php", shell)
	// Its database, but not the application at port 3000. A socket that is a file is no matter of the network.
	file, err := net.Listen("unix", "/run/of-root.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := os.Chmod("/run/of-root.sock", 0o666); err != nil {
		t.Fatal(err)
	}
	got := php(t, spec, "python3 "+reachPath+" 'tcp 127.0.0.1 3000' 'tcp 127.0.0.1 3306'; python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect(\"/run/of-root.sock\"); print(\"the file: reached\")'")
	if strings.Contains(got, "tcp 127.0.0.1 3000: reached") || !strings.Contains(got, "tcp 127.0.0.1 3306: reached") || !strings.Contains(got, "the file: reached") {
		t.Errorf("a new site: %s", got)
	}
	says("its first refusal", path[1]+"/network/now", "Refused lately", "Port 3000 of this server", "The list also has what an intruder tries")
	says("its overview", path[1]+"/server", "Closed New on the list of refusals: port 3000 of this server")

	checkHealthy(t, spec)

	// The server cannot load rules any more.
	output(t, "/usr/bin/mount", "--bind", "/usr/bin/false", nft)
	defer output(t, "/usr/bin/umount", nft)
	output(t, "/usr/bin/systemctl", "restart", devAgent)
	says("without the rules", "/sites/new", "This server cannot close the network of a site at present", "Until that is repaired, the site cannot be created.")
	if a := b.post(t, "/sites", create("open.test")); a.status != http.StatusConflict {
		t.Errorf("a site without the rules: %d %s", a.status, a.body)
	}
}
