package web

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth/passkeytest"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// newPasswordNote changes the password and returns where the browser is led to.
func (p *panel) newPasswordNote() string {
	p.t.Helper()
	res := p.post("/account/password", "current", p.password, "password", p.password, "password2", p.password, "code", p.code())
	if !res.says("/account") {
		p.t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	return res.Header.Get("Location")
}

func TestWhatWasDoneIsSaidOnce(t *testing.T) {
	const changed = "Password changed."
	p := signedIn(t)
	says := func(what string, page response, want bool) {
		t.Helper()
		if page.StatusCode != http.StatusOK || strings.Contains(page.text(), changed) != want {
			t.Errorf("%s: %d, it says that something was done: %v", what, page.StatusCode, !want)
		}
	}
	// The session goes on with another token, and hears it.
	address := p.newPasswordNote()
	says("the first time", p.get(address), true)
	says("loaded again", p.get(address), false)

	// Neither the wrong page nor somebody else hears it, or takes it away.
	address = p.newPasswordNote()
	mine := p.cookie
	path, query, _ := strings.Cut(address, "?")
	p.cookie = nil
	if res := p.get(address); !res.redirectsTo("/login") {
		t.Errorf("without a session: %d", res.StatusCode)
	}
	p.signIn()
	says("another session of the same account", p.get(address), false)
	p.cookie = mine
	says("another number", p.get(address+"x"), false)
	says("no number", p.get(path+"?"+saidField+"="), false)
	if note := p.said.find(strings.TrimPrefix(query, saidField+"="), p.session().ID(), "/sites/1/tls", p.now(), true); note != nil {
		t.Error("another page says it")
	}
	// A link on another site: the browser asks for the page without the session first.
	p.cookie = nil
	again := p.get(address, "Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate")
	if !strings.Contains(again.body, `http-equiv="refresh"`) {
		t.Errorf("%d %s", again.StatusCode, again.body)
	}
	p.cookie = mine
	says("the session itself", p.get(address), true)

	// Two at the same time, and one that nobody has fetched for too long.
	now := p.now()
	p.now = func() time.Time { return now }
	first := p.newPasswordNote()
	id := p.session().ID()
	second := p.said.add(id, "/account", texts.Of("account.passkey_added"), now)
	wantText(t, "the second", p.get(second), "The passkey was added.")
	now = now.Add(saidLife)
	says("too late", p.get(first), false)
	if strings.Contains(p.log.String(), saidField) || strings.Contains(strings.Join(p.audited(), "\n"), saidField) {
		t.Error("the number is in a log")
	}
}

// Whoever sends somebody an address must not get the panel to say that something was done, on any of its pages.
func TestAnAddressAloneSaysNothing(t *testing.T) {
	p := newServerPanel(t)
	site := sitePath(p.activeSite("a.example"))
	p.at(panelHost)
	p.signIn()
	p.addPasskey(&passkeytest.Browser{Origin: panelOrigin}, "Laptop")
	pages := 0
	for _, rt := range p.routes {
		if rt.public || !strings.HasPrefix(rt.pattern, "GET ") {
			continue
		}
		_, path := rt.path()
		path = strings.Replace(path, "/sites/1", site, 1)
		page := p.get(path + "?changed&passkey-added&passkey-removed&uploaded=1&said=1&saved&done=1&ok")
		if page.StatusCode != http.StatusOK {
			continue
		}
		pages++
		if n := strings.Count(p.get(path).body, "alert-success"); strings.Count(page.body, "alert-success") != n {
			t.Errorf("%s: %s", path, page.text())
		}
	}
	if pages < 20 {
		t.Errorf("only %d pages", pages)
	}
	// And no form leads to an address that would.
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(file, "_test.go") {
			for _, found := range leadsWithQuery(t, string(content)) {
				t.Errorf("%s: use sayOnce: %s", file, found)
			}
		}
	}
}

// leadsWithQuery returns the functions that redirect and have a string with a query, wherever it stands in them.
func leadsWithQuery(t *testing.T, content string) (found []string) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "", content, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		f, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		redirects, query := false, ""
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				redirects = redirects || n.Sel.Name == "Redirect"
			case *ast.BasicLit:
				if n.Kind == token.STRING && regexp.MustCompile(`\?(\w|%|"|`+"`"+`)`).MatchString(n.Value) {
					query = n.Value
				}
			}
			return true
		})
		if redirects && query != "" {
			found = append(found, f.Name.Name+" "+query)
		}
	}
	return found
}

func TestARedirectWithAQueryIsFound(t *testing.T) {
	for code, want := range map[string]int{
		`func f() { http.Redirect(w, r, "/account?changed", 303) }`:                                    1,
		"func f() { http.Redirect(\nw,\nr,\n\"/account\" +\n\"?changed\", 303) }":                      1,
		`func f() { to := fmt.Sprintf("/sites/%d/tls?uploaded=1", id); http.Redirect(w, r, to, 303) }`: 1,
		`func f() { http.Redirect(w, r, path+"?"+field, 303) }`:                                        1,
		`func f() { http.Redirect(w, r, "/account", 303) }`:                                            0,
		`func f() { s.sayOnce(w, r, id, "/account", note) }`:                                           0,
	} {
		if found := leadsWithQuery(t, "package x\n"+code); len(found) != want {
			t.Errorf("%s: %q", code, found)
		}
	}
}

// A page that could not say it, because something has failed or is not known, leaves it for the next time.
func TestANoteWaitsUntilAPageHasShownIt(t *testing.T) {
	p := newTLSPanel(t)
	tab := sitePath(p.staticSite("a.example")) + "/tls"
	const inUse = "The site uses the new certificate."
	address := p.said.add(p.session().ID(), tab, texts.Of("sites_tls.new_in_use"), p.now())
	own := p.certificate(api.TLSCustom, 80*24*time.Hour, "a.example")
	for what, change := range map[string]func(){
		"the agent does not answer": func() { p.stateErr = errors.New("x") },
		"another one is in use": func() {
			p.state = api.TLSState{Mode: api.TLSCustom, Certificate: p.certificate(api.TLSLetsEncrypt, time.Hour, "a.example"), Uploaded: own}
		},
	} {
		change()
		if page := p.get(address); page.StatusCode != http.StatusOK || strings.Contains(page.text(), inUse) {
			t.Errorf("%s: %d %s", what, page.StatusCode, page.text())
		}
		p.stateErr = nil
	}
	p.state = api.TLSState{Mode: api.TLSCustom, Certificate: own, Uploaded: own}
	if first, second := p.get(address), p.get(address); !strings.Contains(first.text(), inUse) || strings.Contains(second.text(), inUse) {
		t.Errorf("the first time: %s\nthe second time: %s", first.text(), second.text())
	}

	// The page Account, which cannot be made at first. All its notes come in this way.
	account := p.said.add(p.session().ID(), "/account", texts.Of("account.changed"), p.now())
	broken := p.pages["account"]
	delete(p.pages, "account")
	if page := p.get(account); page.StatusCode != http.StatusInternalServerError {
		t.Errorf("without its template: %d", page.StatusCode)
	}
	p.pages["account"] = broken
	if first, second := p.get(account), p.get(account); !strings.Contains(first.text(), "Password changed.") || strings.Contains(second.text(), "Password changed.") {
		t.Errorf("the first time: %s\nthe second time: %s", first.text(), second.text())
	}
}

// Whoever has a session can send as many forms as he likes.
func TestNotesHaveALimit(t *testing.T) {
	var said saidOnce
	now := time.Now()
	note := texts.Of("account.changed")
	for i := range maxSaid {
		if address := said.add(fmt.Sprint("session ", i/saidPerOwner), "/account", note, now); address == "/account" {
			t.Fatalf("%d are too many", i)
		}
	}
	if address := said.add("one more", "/account", note, now); address != "/account" || len(said.notes) != maxSaid {
		t.Errorf("%d notes, %s", len(said.notes), address)
	}
	if address := said.add("later", "/account", note, now.Add(saidLife)); address == "/account" || len(said.notes) != 1 {
		t.Errorf("later: %d notes, %s", len(said.notes), address)
	}
}

// One session cannot take the notes of the others away, however many it makes.
func TestASessionOnlyPushesOutItsOwnNotes(t *testing.T) {
	var said saidOnce
	now := time.Now()
	note := texts.Of("account.changed")
	heard := func(address, session string) bool {
		_, number, _ := strings.Cut(address, "=")
		return said.find(number, session, "/account", now, false) != nil
	}
	other := said.add("other", "/account", note, now)
	var mine []string
	for range 3 * maxSaid {
		mine = append(mine, said.add("mine", "/account", note, now))
	}
	if !heard(other, "other") || len(said.notes) != saidPerOwner+1 {
		t.Errorf("%d notes, that of the other session is there: %v", len(said.notes), heard(other, "other"))
	}
	for i, address := range mine {
		if want := i >= len(mine)-saidPerOwner; heard(address, "mine") != want {
			t.Fatalf("note %d of %d is there: %v", i, len(mine), !want)
		}
	}
}
