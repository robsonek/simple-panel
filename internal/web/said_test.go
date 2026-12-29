package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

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
	if note := p.said.take(strings.TrimPrefix(query, saidField+"="), p.session().ID(), "/sites/1/tls", p.now()); note != nil {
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
	leads := regexp.MustCompile(`http\.Redirect\([^\n]*\?[^\n]*`)
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if found := leads.FindString(string(content)); found != "" && !strings.HasSuffix(file, "_test.go") {
			t.Errorf("%s: use sayOnce: %s", file, found)
		}
	}
}

// Whoever has a session can send as many forms as he likes.
func TestNotesHaveALimit(t *testing.T) {
	var said saidOnce
	now := time.Now()
	note := texts.Of("account.changed")
	for i := range maxSaid {
		if address := said.add(fmt.Sprint("session ", i), "/account", note, now); address == "/account" {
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
