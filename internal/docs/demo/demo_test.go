package demo

import (
	"bytes"
	"context"
	"go/parser"
	"go/token"
	"io/fs"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const homePage = "../../index.html"

// built is one run for all tests that only read.
var built = sync.OnceValues(func() (map[string][]byte, error) { return Build(context.Background(), texts.English(), homePage) })

func theDemo(t *testing.T) map[string][]byte {
	t.Helper()
	all, err := built()
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// parsed has the pages of the demo as trees.
var parsed = sync.OnceValues(func() (map[string]*html.Node, error) {
	files, err := built()
	all := map[string]*html.Node{}
	for name, content := range files {
		if strings.HasSuffix(name, ".html") && err == nil {
			all[name], err = html.Parse(bytes.NewReader(content))
		}
	}
	return all, err
})

func pages(t *testing.T) map[string]*html.Node {
	t.Helper()
	all, err := parsed()
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func has(n *html.Node, key string) bool {
	return slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == key })
}

func within(n *html.Node, is func(*html.Node) bool) bool {
	for ; n != nil; n = n.Parent {
		if is(n) {
			return true
		}
	}
	return false
}

func isForm(n *html.Node) bool { return n.Data == "form" }

// text returns what a reader of the page sees.
func text(doc *html.Node) string {
	var b strings.Builder
	for n := range doc.Descendants() {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// ids returns the anchors of a page, and finds those that are there twice.
func ids(t *testing.T, name string, doc *html.Node) map[string]bool {
	t.Helper()
	all := map[string]bool{}
	for _, n := range elements(doc) {
		if id := attr(n, "id"); id != "" {
			if all[id] {
				t.Errorf("%s: the ID %q is there twice", name, id)
			}
			all[id] = true
		}
	}
	return all
}

// titleOf is what the tab of the browser shows.
func titleOf(doc *html.Node) string {
	for n := range doc.Descendants() {
		if n.Data == "title" && n.FirstChild != nil {
			return n.FirstChild.Data
		}
	}
	return ""
}

// outside are the links at the end of each page, which lead away from the demo as they do from the panel.
var outside = []string{"https://github.com/robsonek/simple-panel/blob/main/LICENSE", "https://github.com/robsonek/simple-panel/issues", "https://robsonek.github.io/simple-panel/"}

func TestEveryLinkLeadsToAPageOfTheSite(t *testing.T) {
	anchors := map[string]map[string]bool{homePage: {}}
	for name, doc := range pages(t) {
		anchors[name] = ids(t, name, doc)
	}
	manual, err := docs.New(docs.SitePage)
	if err != nil {
		t.Fatal(err)
	}
	for _, chapter := range manual.Chapters {
		for _, page := range chapter.Pages {
			doc, err := html.Parse(strings.NewReader(string(page.HTML)))
			if err != nil {
				t.Fatal(err)
			}
			anchors[docsDir+page.Link] = ids(t, page.Link, doc)
		}
	}
	for name, doc := range pages(t) {
		for _, n := range elements(doc) {
			if n.Data != "a" {
				continue
			}
			if slices.Contains(outside, attr(n, "href")) && attr(n, "target") == "_blank" && attr(n, "rel") == "noopener noreferrer" {
				continue
			}
			page, anchor, _ := strings.Cut(attr(n, "href"), "#")
			if page == "" {
				page = name
			}
			if there, ok := anchors[page]; !ok || anchor != "" && !there[anchor] {
				t.Errorf("%s: %q leads to nothing", name, attr(n, "href"))
			}
		}
	}
}

// Whatever somebody clicks has an answer, and what he types stays where it is, also without a script.
func TestNothingCanBeSent(t *testing.T) {
	for name, doc := range pages(t) {
		for _, n := range elements(doc) {
			switch n.Data {
			case "form":
				signOut := strings.TrimSpace(text(n)) == "Sign out" || strings.HasPrefix(text(n), "Sign out Ends the session")
				if signOut && attr(n, "action") != homePage || !signOut && (attr(n, "action") != noticePage || !has(n, noticed) || !has(n, "novalidate")) || attr(n, "method") != "get" {
					t.Errorf("%s: a form leads to %q: %s", name, attr(n, "action"), text(n))
				}
			case "button":
				answered := within(n, isForm) || has(n, "data-theme-switch") || has(n, "data-copy") || hasClass(n, "menu-button") || within(n, func(n *html.Node) bool { return hasClass(n, "demo-message") })
				if !answered || within(n, func(n *html.Node) bool { return has(n, "disabled") }) {
					t.Errorf("%s: nothing answers the button %q", name, text(n))
				}
			}
			for _, a := range n.Attr {
				if strings.HasPrefix(a.Key, "hx-") || strings.HasPrefix(a.Key, "on") || a.Key == "formaction" || a.Key == "form" || a.Key == "style" ||
					a.Key == "name" && slices.Contains([]string{"input", "select", "textarea", "button"}, n.Data) && attr(n, "type") != "radio" {
					t.Errorf("%s: <%s %s=%q>", name, n.Data, a.Key, a.Val)
				}
			}
			if attr(n, "type") == "hidden" || n.Data == "noscript" {
				t.Errorf("%s: <%s> is of no use here", name, n.Data)
			}
		}
	}
}

// What a page needs is in the directory of the demo, so it works from any address, also from files.
func TestNothingComesFromElsewhere(t *testing.T) {
	all := theDemo(t)
	for name, content := range all {
		if bytes.Contains(content, []byte("/static/")) {
			t.Errorf("%s has an address of the panel", name)
		}
		if name == "app.css" || name == "demo.css" || name == "tabler.min.css" {
			for _, address := range regexp.MustCompile(`(?i)@import|url\(\s*["']?([^)]{0,5})`).FindAllStringSubmatch(string(content), -1) {
				if address[1] != "data:" {
					t.Errorf("%s loads %q", name, address[0])
				}
			}
		}
	}
	for name, doc := range pages(t) {
		policy := false
		for _, n := range elements(doc) {
			if n.Data == "meta" && attr(n, "http-equiv") == "Content-Security-Policy" {
				policy = attr(n, "content") == contentPolicy
			}
			address := attr(n, "src")
			switch n.Data {
			case "link":
				address = attr(n, "href")
			case "script":
				if address == "" {
					t.Errorf("%s has a script within the page", name)
				}
			case "style", "iframe", "object", "embed", "base":
				t.Errorf("%s has <%s>", name, n.Data)
			}
			if address == "" {
				continue
			}
			if !policy {
				t.Errorf("%s: %s is loaded before the policy says what may be", name, address)
			}
			if all[address] == nil {
				t.Errorf("%s: there is no %s", name, address)
			}
		}
		if !strings.Contains(string(all[name]), `<a class="brand" href="`+homePage+`"`) {
			t.Errorf("%s: the name of the panel does not lead to the home page", name)
		}
		noindex := strings.Contains(string(all[name]), `<meta name="robots" content="noindex"`)
		if noindex != (name != "index.html") {
			t.Errorf("%s: hidden from search engines: %t", name, noindex)
		}
		if !strings.Contains(text(doc), "This is a demo, so nothing happens.") || !strings.HasSuffix(titleOf(doc), " · simple-panel demo") {
			t.Errorf("%s does not say that it is a demo", name)
		}
	}
}

// The session, the password and the secrets of the accounts are others in each run, so this also
// shows that none of them is in a page.
func TestTwoRunsMakeTheSameFiles(t *testing.T) {
	again, err := Build(context.Background(), texts.English(), homePage)
	if err != nil {
		t.Fatal(err)
	}
	first := theDemo(t)
	if len(first) != len(again) {
		t.Errorf("%d files, and then %d", len(first), len(again))
	}
	size := 0
	for name, content := range first {
		size += len(content)
		if !bytes.Equal(content, again[name]) {
			t.Errorf("%s is another one in the second run", name)
		}
		for _, secret := range []string{"__Host-", "$argon2", "$6$", "/tmp/"} {
			if bytes.Contains(content, []byte(secret)) {
				t.Errorf("%s has %s", name, secret)
			}
		}
	}
	t.Logf("%d files with %d bytes", len(first), size)
	if size > 5<<19 { // 2.5 MB. The layout has 3 KB for each page, of which the words of app.js are most.
		t.Errorf("the demo has grown to %d bytes; is all of that needed?", size)
	}
}

// shown has a page of the demo for each template of the panel, and words that only this one has.
var shown = map[string][2]string{
	"account":           {"account.html", "All accounts of this panel"},
	"audit":             {"server-audit.html", "Entries stay for a year at least."},
	"backups":           {"backups.html", "Remote In order last complete backup"},
	"backups_restore":   {"backups-restore-old.example.com.html", "The server does not have this site. A backup brings all of it back"},
	"dashboard":         {"index.html", "Last jobs"},
	"firewall":          {"firewall.html", "Ports of the server"},
	"job":               {"jobs-1.html", "Time zone: UTC"},
	"jobs":              {"jobs.html", "Install PHP 8.4"},
	"php":               {"php.html", "A new version begins without the extensions"},
	"server":            {"server.html", "Automatic updates: on for everything"},
	"server_disk":       {"server-disk.html", "Making room"},
	"sites_access":      {"sites-1-access.html", "These cannot open the site"},
	"sites_backups":     {"sites-1-backups.html", "What to restore"},
	"sites_cron":        {"sites-3-cron.html", "Add a cron job"},
	"sites_cron_job":    {"sites-3-cron-1789461060.html", "Runs at the times of the schedule"},
	"sites_cron_output": {"sites-3-cron-1789461060-output.html", "Output of the last run"},
	"sites_databases":   {"sites-3-databases.html", "Delete a database"},
	"sites_list":        {"sites.html", "Sites on this server, by domain"},
	"sites_logs":        {"sites-1-logs.html", "Only lines with this text"},
	"sites_network":     {"sites-5-network.html", "Mail server (postfix)"},
	"sites_new":         {"sites-new.html", "What it gets"},
	"sites_php":         {"sites-3-php.html", "Memory"},
	"sites_program":     {"sites-5-program-horizon.html", "Horizon started successfully."},
	"sites_programs":    {"sites-5-programs.html", "205.0 MB"},
	"sites_redis":       {"sites-5-redis.html", "Remove what was used least recently"},
	"sites_settings":    {"sites-1-settings.html", "Delete this site"},
	"sites_show":        {"sites-1.html", "The server matches the settings."},
	"sites_ssh":         {"sites-1-ssh.html", "Office computer"},
	"sites_tls":         {"sites-1-tls.html", "Certificate in use"},
}

// notShown are the other templates, and why.
var notShown = map[string]string{
	"layout": "it is the frame of all pages", "blocks": "it has parts of pages", "site_blocks": "it has parts of pages",
	"docs": "the documentation is on the site already", "error": "nothing goes wrong here",
	"confirm": "it answers a form", "account_passkey": "it answers a form", "login": "nobody has to sign in", "setup": "it has secrets", "recovery": "it has secrets",
}

func TestEveryPageOfThePanelIsShown(t *testing.T) {
	templates, err := filepath.Glob("../../web/templates/*.html")
	if err != nil || len(templates) == 0 {
		t.Fatal(templates, err)
	}
	all := pages(t)
	for _, file := range templates {
		name := strings.TrimSuffix(filepath.Base(file), ".html")
		page, ok := shown[name]
		if ok == (notShown[name] != "") {
			t.Errorf("the page %s has to be in either shown or notShown", name)
		}
		if !ok {
			continue
		}
		if all[page[0]] == nil {
			t.Errorf("%s: there is no %s", name, page[0])
			continue
		}
		if !strings.Contains(text(all[page[0]]), page[1]) {
			t.Errorf("%s does not have %q", page[0], page[1])
		}
	}
	if len(templates) != len(shown)+len(notShown) {
		t.Errorf("%d templates, but %d are named here", len(templates), len(shown)+len(notShown))
	}
}

// The data fits together: the panel has nothing to say about it but what it is meant to.
func TestOnlyTheCertificateNeedsSomebody(t *testing.T) {
	for name, doc := range pages(t) {
		for _, n := range elements(doc) {
			if !hasClass(n, "alert") || within(n, func(n *html.Node) bool { return hasClass(n, "demo-message") }) {
				continue
			}
			about := "The certificate of wiki.example.com ends on 30 Dec 2026"
			if strings.HasPrefix(name, "sites-4-") {
				about = "The site is disabled, " // which is as it should be
			}
			if !strings.HasPrefix(text(n), about) {
				t.Errorf("%s: %s", name, text(n))
			}
		}
	}
	for name, words := range map[string]string{
		"index.html": "The certificate of wiki.example.com ends on 30 Dec 2026", "server.html": "MariaDB has too little memory for its data", "server-disk.html": "61.0 of 157.0 GB used, 88.0 GB left", "sites-1.html": "In order The server matches the settings. Certificate Valid", "sites-3.html": "2.5 GB, counted on", "sites-4.html": "Disabled The server matches the settings. PHP Turned off", "sites-5.html": "In order The server matches the settings. PHP Settings in force",
		"sites-6.html": "Something is wrong The server matches the settings. Something is wrong with: Cron. Look at: Certificate. PHP", "sites-1-backups.html": "Saved Its last backup there is from", "sites.html": "autumn.example.com PHP application PHP 8.4 Disk: 1.1 GB Disabled",
		"jobs-34.html": "Failed app.example.com has no DNS record.", "sites-6-cron.html": "Failed with exit code 1", "sites-6-tls.html": "Expires soon", "sites-1-tls.html": "Valid The certificate from Let's Encrypt covers all names", "sites-3-php.html": "PHP of this site runs with what is saved here.", "sites-5-cron.html": "2 runs are going at the same time.",
		"sites-5-programs-fill-queue.html": "The form is filled for a queue worker", "sites-5-programs.html": "php current/artisan horizon",
		"backups.html": "old.example.com last backup 11 Dec 2026", noticePage: "This is a demo, so nothing happens.",
	} {
		if doc := pages(t)[name]; doc == nil || !strings.Contains(text(doc), words) {
			t.Errorf("%s does not have %q", name, words)
		}
	}
	if !strings.Contains(text(pages(t)["index.html"]), "1 recommendation") {
		t.Error("the dashboard does not count the one recommendation")
	}
}

// Nothing is about a real server or person.
func TestOnlyNamesAndAddressesForExamples(t *testing.T) {
	var reserved []netip.Prefix
	for _, network := range []string{"192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "2001:db8::/32", "127.0.0.0/8", "10.0.0.0/24", "169.254.0.0/16"} {
		reserved = append(reserved, netip.MustParsePrefix(network))
	}
	address := regexp.MustCompile(`(?:\d{1,3}\.){3}\d{1,3}|\b2[0-9a-f]{3}:[0-9a-f:]*[0-9a-f]`)
	email := regexp.MustCompile(`[\w.+-]+@[\w.-]+\w`)
	for name, doc := range pages(t) {
		words := text(doc)
		for _, browser := range browsers {
			words = strings.ReplaceAll(words, browser, "")
		}
		for _, found := range address.FindAllString(words, -1) {
			addr, err := netip.ParseAddr(found)
			if err == nil && !slices.ContainsFunc(reserved, func(p netip.Prefix) bool { return p.Contains(addr) }) {
				t.Errorf("%s: the address %s", name, found)
			}
		}
		for _, found := range email.FindAllString(words, -1) {
			if !strings.HasSuffix(found, "example.com") {
				t.Errorf("%s: the e-mail address %s", name, found)
			}
		}
	}
}

// The program that is released has neither the demo nor the agent that answers everybody.
func TestOnlyTheSiteHasTheDemo(t *testing.T) {
	const module = "github.com/robsonek/simple-panel/"
	users := map[string][]string{}
	err := filepath.WalkDir("../../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == "dist" || strings.HasPrefix(entry.Name(), ".") && len(strings.Trim(entry.Name(), ".")) > 0) {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			name := strings.TrimPrefix(strings.Trim(spec.Path.Value, `"`), module)
			users[name] = append(users[name], filepath.ToSlash(filepath.Dir(strings.TrimPrefix(path, "../../../"))))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"internal/docs/demo": "internal/docs/site", "internal/rpc/rpctest": "internal/docs/demo", "internal/docs/site": ""} {
		if got := strings.Join(users[name], " "); got != want {
			t.Errorf("%s is used by %q, want %q", name, got, want)
		}
	}
}

// Whoever looks at a translation gets the demo in it, also before the panel offers it.
func TestTheDemoInAnotherLanguage(t *testing.T) {
	all, err := texts.Choices()
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range all[1:] {
		language, err := one.Ready()
		if err != nil {
			t.Fatal(err)
		}
		files, err := Build(context.Background(), language, "../"+homePage)
		if err != nil || !bytes.Contains(files["index.html"], []byte(`<html lang="`+language.Tag+`"`)) || !bytes.Contains(files["index.html"], []byte(`href="../`+homePage+`"`)) {
			t.Errorf("%s: %v", language.Tag, err)
		}
	}
}
