package web

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The two things that the tab says if all is well.
const (
	calmNobody = "so nobody can log in"
	calmKeys   = "Whoever has one of these keys can log in"
)

// sshPages returns the tab of a site without a key and of one with a key, after the same has happened to both. Both are as
// they should be before.
func sshPages(t *testing.T, happens func(p *sshPanel, site store.Site)) (without, with response) {
	t.Helper()
	var pages []response
	for _, key := range []bool{false, true} {
		p := newSSHPanel(t)
		site, path := p.open("a.example")
		if key {
			p.add(path, "Ola", keyOfOla)
		}
		happens(p, p.site())
		if pages = append(pages, p.get(path)); pages[len(pages)-1].StatusCode != http.StatusOK {
			t.Fatal(site.ID, pages[len(pages)-1].StatusCode)
		}
	}
	return pages[0], pages[1]
}

func TestTheTabSSHIsNotCalmWithoutProof(t *testing.T) {
	without, with := sshPages(t, func(*sshPanel, store.Site) {})
	wantText(t, "without a key", without, calmNobody, "This needs a key")
	wantText(t, "with a key", with, calmKeys)
	if strings.Contains(without.body, "alert-") || strings.Contains(with.body, "alert-") {
		t.Errorf("all is well: %s / %s", without.text(), with.text())
	}

	type doubt struct {
		happens       func(p *sshPanel, site store.Site)
		without, with string // what the page says instead, or "" if it stays calm
	}
	state := func(change func(s *api.SSHKeysStatus)) func(*sshPanel, store.Site) {
		return func(p *sshPanel, _ store.Site) { p.onServer(func() { change(&p.keysState) }) }
	}
	// Each field of the answer. A new one belongs in here, after an answer to the question what the page says if it is bad.
	fields := map[string][]doubt{
		"Keys": {
			{state(func(s *api.SSHKeysStatus) { s.Keys = append(s.Keys, api.PresentKey{ID: "SHA256:other", Name: "robot"}) }),
				"The panel does not know one of these keys", "The panel does not know one of these keys"},
			{state(func(s *api.SSHKeysStatus) { s.Keys = nil }), "", "The server does not have all SSH keys that the panel lists"},
		},
		"Closed": {{state(func(s *api.SSHKeysStatus) { s.Closed = false }), "The panel has no SSH key of this site.", ""}},
		"Problem": {{state(func(s *api.SSHKeysStatus) { s.Closed, s.Problem = false, "sshd may not have read it" }),
			"Sshd may not have read it.", "Sshd may not have read it."}},
		"Repairable": {{state(func(s *api.SSHKeysStatus) { s.Closed, s.Problem, s.Repairable = false, "Sessions may be open.", true }),
			"Sessions may be open. Apply the SSH keys again", "Sessions may be open. Apply the SSH keys again"}},
	}
	of := reflect.TypeFor[api.SSHKeysStatus]()
	for field := range of.Fields() {
		if len(fields[field.Name]) == 0 {
			t.Errorf("%s has the new field %s: what does the page say if it is bad?", of, field.Name)
		}
	}
	fields["no answer"] = []doubt{{func(p *sshPanel, _ store.Site) { p.onServer(func() { p.keysErr = rpc.Failed("no", nil) }) },
		"So it is not known who can log in", "So it is not known who can log in"}}
	fields["the site is being changed"] = []doubt{{func(p *sshPanel, _ store.Site) { p.requestNetwork(api.NetworkSpec{}) },
		"which keys the server has can still change", "which keys the server has can still change"}}
	fields["the keys are being changed"] = []doubt{{func(p *sshPanel, site store.Site) {
		if _, err := p.Store.ApplySSHKeys(t.Context(), site.ID, p.keys(site).Version(), "Apply", 0, p.time); err != nil {
			t.Fatal(err)
		}
	}, "a key that you have deleted can still let somebody in", "a key that you have deleted can still let somebody in"}}
	for name, doubts := range fields {
		for i, one := range doubts {
			without, with := sshPages(t, one.happens)
			for _, look := range []struct {
				page       response
				calm, says string
			}{{without, calmNobody, one.without}, {with, calmKeys, one.with}} {
				wantText(t, fmt.Sprint(name, i), look.page, look.says)
				// A key that the panel does not know is one of these keys, and it does get in.
				stays := look.says == "" || name == "Keys" && i == 0 && look.calm == calmKeys
				if got := strings.Contains(look.page.text(), look.calm); got != stays {
					t.Errorf("%s %d: %q is there: %t: %s", name, i, look.calm, got, look.page.text())
				}
			}
		}
	}
}

// The job that deletes the last key has not begun. The page said then that nobody can log in.
func TestADeletionThatWaitsLetsPeopleIn(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	p.add(path, "Ola", keyOfOla)
	action := fmt.Sprintf("%s/%d/delete", path, p.keys(site).Keys[0].ID)
	if res := p.confirm(p.submit(action, p.get(path).form(action))); res.StatusCode != 303 {
		t.Fatal(res.StatusCode, res.text())
	}
	waiting := p.get(path)
	wantText(t, "waiting", waiting, "a key that you have deleted can still let somebody in", "Whoever gets in with one of these keys", "Ola Only on the server "+printOla)
	p.finish(store.JobFailed, "no")
	failed := p.get(path)
	wantText(t, "failed", failed, "this job failed", "Only on the server", printOla)
	if strings.Contains(waiting.text()+failed.text(), calmNobody) {
		t.Errorf("calm: %s / %s", waiting.text(), failed.text())
	}
	wantText(t, "to apply it again", p.submit(path+"/apply", failed.form(path+"/apply")),
		"Deleted as well: "+printOla+", because its deletion is not finished yet. Its name is \"Ola\". All open SSH sessions of the site end.")
	// Another key brings that along as well.
	wantText(t, "another key", p.change(failed, path, "public_key", keyOfJan, "key_name", "Jan"), "Its name is \"Jan\".", "Deleted as well: "+printOla+",")
	// This one lets it in again, so the job takes it out of what goes.
	if again := p.change(failed, path, "public_key", keyOfOla, "key_name", "Ola"); strings.Contains(again.text(), "Deleted as well") || strings.Contains(again.text(), "sessions of the site end") {
		t.Errorf("the same key: %s", again.text())
	}
}

// A job brings all keys of the panel. Somebody can have removed one of them on the server, and must not let it in again without
// a word.
func TestQuestionsAboutKeysNameWhatComesAlong(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	p.add(path, "Ola", keyOfOla)
	p.add(path, "Jan", keyOfJan)
	const other = "SHA256:other"
	list := p.keys(site).Keys
	page := p.get(path)
	questions := map[string]func() response{
		"add": func() response {
			return p.change(page, path, "public_key", numberedKey(t, 1).Key.String(), "key_name", "new")
		},
		"delete": func() response {
			return p.submit(fmt.Sprintf("%s/%d/delete", path, list[1].ID), page.form(fmt.Sprintf("%s/%d/delete", path, list[1].ID)))
		},
		"apply": func() response { return p.post(path+"/apply", "ssh_version", fmt.Sprint(p.keys(site).Version())) },
		"only on server": func() response {
			return p.post(path+"/unlisted/delete", "ssh_version", fmt.Sprint(p.keys(site).Version()), "key", other)
		},
	}
	const brings = "Let in as well: " + printOla + ", which the panel has and the server lacks at present. Its name is \"Ola\"."
	ask := func(when string, wants map[string]string) {
		t.Helper()
		for name, question := range questions {
			res := question()
			want, asked := wants[name]
			if want == "" && !asked {
				want = wants[""]
			}
			if text := res.text(); !res.isQuestion() || want != "" && !strings.Contains(text, want) || want == "" && (strings.Contains(text, "Let in as well") || strings.Contains(text, "Not known")) {
				t.Errorf("%s, %s: want %q in %d %s", when, name, want, res.StatusCode, text)
			}
		}
	}
	unlisted := api.PresentKey{ID: other, Name: "robot"}
	all := append(slices.Clone(p.keysState.Keys), unlisted)
	p.onServer(func() { p.keysState.Keys = all })
	ask("all is well", nil)
	wantText(t, "stays", questions["apply"](), "Goes on letting somebody in: a key that only the server has.", "Open SSH sessions: they go on. Only if")
	p.onServer(func() { p.keysState.Keys = all[1:] })
	ask("one was removed there", map[string]string{"": brings})
	delete(questions, "only on server") // which needs the answer of the server
	p.onServer(func() { p.keysErr = errors.New("hang up") })
	ask("not known", map[string]string{"": "Not known: which keys the server lets in at present. Afterwards it lets in all that the panel has. Let in then: " + printOla + ". Its name is \"Ola\"."})
	p.onServer(func() { p.keysErr = nil })

	// What was read is what counts.
	question := questions["apply"]()
	p.onServer(func() { p.keysState.Keys = all })
	jobs := p.jobs()
	if res := p.confirm(question); res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("another question: %d", res.StatusCode)
	}
	if res := p.agree(questions["apply"]()); res.StatusCode != 303 || p.jobs() != jobs+1 {
		t.Errorf("apply: %d", res.StatusCode)
	}
}

func TestApplyingNoKeyEndsSessions(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	p.onServer(func() {
		p.keysState = api.SSHKeysStatus{Problem: "SSH sessions of a removed key may still be open. Apply the keys again to end them.", Repairable: true}
	})
	apply := func() response { return p.submit(path+"/apply", p.get(path).form(path+"/apply")) }
	wantText(t, "no key", apply(), "Ends: all open SSH sessions of the site, because it has no key.")
	version := fmt.Sprint(p.keys(site).Version())
	p.onServer(func() { p.keysErr = errors.New("hang up") })
	wantText(t, "not known", p.post(path+"/apply", "ssh_version", version), "Ends: all open SSH sessions of the site, if the server has no key for it")
}

// The commands had port 22 whenever nobody could tell the port.
func TestThePortOfSSHThatIsNotKnown(t *testing.T) {
	const unknown = "It is not known at which port SSH can be reached now. If that is not"
	for name, tt := range map[string]struct {
		ssh  api.SSHStatus
		port int
		want string
	}{
		"known":        {api.SSHStatus{}, 2222, ""},
		"broken":       {api.SSHStatus{Broken: true}, 0, unknown + " 22,"},
		"not told":     {api.SSHStatus{}, 0, unknown + " 22,"},
		"another soon": {api.SSHStatus{Stale: true, OtherPort: true}, 2222, unknown + " 2222,"},
	} {
		p := newSSHPanel(t)
		_, path := p.open("a.example")
		p.onServer(func() { p.ssh, p.port = tt.ssh, tt.port })
		text := p.get(path).text()
		if tt.want == "" && strings.Contains(text, unknown) || !strings.Contains(text, tt.want) {
			t.Errorf("%s: want %q: %s", name, tt.want, text)
		}
	}
}

func TestTheFormForAKeyIsFoldedOnceThereIsOne(t *testing.T) {
	p := newSSHPanel(t)
	_, path := p.open("a.example")
	const folded, open = `<details class="fold" id="add-key">`, `<details class="fold" id="add-key" open>`
	if page := p.get(path); !strings.Contains(page.body, open) || !strings.Contains(page.body, `href="#add-key"`) {
		t.Error("the first key")
	}
	p.add(path, "Ola", keyOfOla)
	page := p.get(path)
	if !strings.Contains(page.body, folded) {
		t.Error("another key")
	}
	if res := p.change(page, path, "public_key", "hello", "key_name", "Jan"); !strings.Contains(res.body, open) || res.form(path).Get("public_key") != "hello" || res.form(path).Get("key_name") != "Jan" {
		t.Errorf("with a mistake: %s", res.text())
	}
	if res := p.change(page, path, "public_key", keyOfJan, "key_name", "", "ssh_version", "99"); !strings.Contains(res.body, open) || res.form(path).Get("public_key") != keyOfJan {
		t.Errorf("an old form: %s", res.text())
	}
}

// A disabled site still lets its keys in.
func TestTheKeysOfADisabledSite(t *testing.T) {
	disable := func(p *sshPanel, site store.Site) {
		if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "Disable", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	const says = "The site is disabled, but its SSH keys still count"
	without, with := sshPages(t, disable)
	wantText(t, "with a key", with, says, calmKeys)
	if strings.Contains(without.text(), says) {
		t.Error("there is no key")
	}
	silent, _ := sshPages(t, func(p *sshPanel, site store.Site) {
		disable(p, site)
		p.onServer(func() { p.keysErr = errors.New("hang up") })
	})
	wantText(t, "not known", silent, says)
	p := newSSHPanel(t)
	_, path := p.open("a.example")
	disable(p, p.site())
	wantText(t, "a new key", p.change(p.get(path), path, "public_key", keyOfOla, "key_name", "Ola"), "The site is disabled. That does not keep the key out.")
}

// Whoever has written the line on the server has chosen its name.
func TestNamesOfKeysAreWords(t *testing.T) {
	p := newSSHPanel(t)
	_, path := p.open("a.example")
	p.onServer(func() {
		p.keysState = api.SSHKeysStatus{Keys: []api.PresentKey{{ID: "SHA256:1", Name: "<b>x</b>\t**y** [z](how)\u202e"}, {ID: "SHA256:2"}}}
	})
	page := p.get(path)
	wantText(t, "names", page, "<b>x</b> **y** [z](how)⟨U+202E⟩", "No name", "The panel does not know 2 of these keys")
	form := page.form(path + "/unlisted/delete")
	form.Set("key", "SHA256:1")
	question := p.submit(path+"/unlisted/delete", form)
	wantText(t, "the question", question, `Only the server has the SSH key SHA256:1 of a.example. This deletes it, so nobody can log in with it any more. Its name there is "<b>x</b> **y** [z](how)·U+202E·".`)
}

// The tab in a language that has only files, in every state that has words of its own, and what it says about each form.
func TestTheTabSSHInAnotherLanguage(t *testing.T) {
	keys := []api.PresentKey{{ID: "SHA256:1"}, {ID: "SHA256:2", Name: "robot"}}
	refused := 0
	for name, tt := range map[string]struct {
		keys   int
		change func(p *sshPanel, site store.Site)
	}{
		"nothing": {0, func(*sshPanel, store.Site) {}},
		"one":     {1, func(*sshPanel, store.Site) {}},
		"full":    {api.MaxSSHKeys, func(*sshPanel, store.Site) {}},
		"only there": {0, func(p *sshPanel, _ store.Site) {
			p.onServer(func() { p.keysState = api.SSHKeysStatus{Keys: keys[:1]} })
		}},
		"more there": {1, func(p *sshPanel, _ store.Site) {
			p.onServer(func() { p.keysState.Keys = append(p.keysState.Keys, keys...) })
		}},
		"missing": {2, func(p *sshPanel, _ store.Site) { p.onServer(func() { p.keysState = api.SSHKeysStatus{Closed: true} }) }},
		"problem": {1, func(p *sshPanel, _ store.Site) {
			p.onServer(func() { p.keysState.Problem, p.keysState.Repairable = "robot", true })
		}},
		"not certain": {0, func(p *sshPanel, _ store.Site) {
			p.onServer(func() { p.keysState = api.SSHKeysStatus{Problem: "robot"} })
		}},
		"no answer":    {1, func(p *sshPanel, _ store.Site) { p.onServer(func() { p.keysErr = errors.New("hang up") }) }},
		"an error":     {0, func(p *sshPanel, _ store.Site) { p.onServer(func() { p.keysErr = rpc.Failed("no", nil) }) }},
		"unknown port": {1, func(p *sshPanel, _ store.Site) { p.onServer(func() { p.ssh.Broken = true }) }},
		"site changes": {1, func(p *sshPanel, _ store.Site) { p.requestNetwork(api.NetworkSpec{}) }},
		"disabled": {1, func(p *sshPanel, site store.Site) {
			if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "Robot", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
		}},
		"waits":  {1, func(p *sshPanel, site store.Site) { p.applyRobot(site) }},
		"failed": {1, func(p *sshPanel, site store.Site) { p.applyRobot(site); p.finish(store.JobFailed, "robot") }},
		"cut off": {1, func(p *sshPanel, site store.Site) {
			p.applyRobot(site)
			p.finish(store.JobInterrupted, "")
			p.onServer(func() { p.keysErr = errors.New("hang up") })
		}},
	} {
		p := newSSHPanel(t)
		site, path := p.open("a.example", "kind", "laravel")
		for i := range tt.keys {
			key := numberedKey(t, i)
			key.Name = "robot"
			if _, err := p.Store.AddSSHKey(t.Context(), site.ID, p.keys(site).Version(), key, "Robot", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
			p.onServer(func() { p.keysState.Closed = false })
			p.onServer(func() {
				p.keysState.Keys = append(p.keysState.Keys, api.PresentKey{ID: key.Key.Fingerprint(), Name: "robot"})
			})
		}
		tt.change(p, p.site())
		p.speaks(anotherLanguage(t))
		pages := []response{p.get(path)}
		if pages[0].StatusCode != 200 {
			t.Errorf("%s: %d", name, pages[0].StatusCode)
		}
		for _, form := range [][]string{{"", "public_key", keyOfOla, "key_name", "robot"}, {""}, {"", "public_key", keyOfOla}, {"", "public_key", "PRIVATE KEY"},
			{"", "public_key", numberedKey(t, 0).Key.String(), "key_name", "robot"}, {"/apply"}, {"/unlisted/delete", "key", "SHA256:1"}} {
			for _, version := range []string{fmt.Sprint(p.keys(site).Version()), "99"} {
				res := p.post(path+form[0], append(slices.Clone(form[1:]), "ssh_version", version)...)
				if !res.isQuestion() && (res.StatusCode == 409 || res.StatusCode == 422) { // the pages of questions and errors have tests of their own
					refused++
					pages = append(pages, res)
				}
			}
		}
		for _, page := range pages {
			if found := englishOn(page, "Set", "a.example", "robot", "Robot", "ED25519", "UTC", site.Spec.User.String(), "Laravel", keyOfOla, numberedKey(t, 0).Key.String()); len(found) > 0 {
				t.Errorf("%s, in English: %q", name, found)
			}
		}
	}
	if refused < 100 {
		t.Errorf("only %d forms were refused", refused)
	}
}

func (p *sshPanel) applyRobot(site store.Site) {
	p.t.Helper()
	if _, err := p.Store.ApplySSHKeys(p.t.Context(), site.ID, p.keys(site).Version(), "Robot", 0, p.time, "SHA256:9"); err != nil {
		p.t.Fatal(err)
	}
}

// Often more than one thing is wrong. Each is said whatever else is true, and nothing calm beside it.
func TestTheTabSSHWithSeveralTroubles(t *testing.T) {
	type trouble struct {
		happens func(p *sshPanel, site store.Site)
		says    string
	}
	bad := []trouble{
		{func(p *sshPanel, _ store.Site) {
			p.onServer(func() { p.keysState.Closed, p.keysState.Problem = false, "robot" })
		}, "Robot."},
		{func(p *sshPanel, _ store.Site) {
			p.keysState.Closed, p.keysState.Keys = false, append(p.keysState.Keys, api.PresentKey{ID: "SHA256:1", Name: "robot"})
		},
			"The panel does not know one of these keys"},
		{func(p *sshPanel, site store.Site) { p.applyRobot(site); p.finish(store.JobFailed, "it broke") }, "Robot: this job failed. it broke"},
		{func(p *sshPanel, _ store.Site) { p.onServer(func() { p.ssh.OtherPort = true }) }, "It is not known at which port SSH can be reached now."},
	}
	for which := range 1 << len(bad) {
		for _, silent := range []bool{false, true} {
			without, with := sshPages(t, func(p *sshPanel, site store.Site) {
				for i, one := range bad {
					if which>>i&1 == 1 {
						one.happens(p, site)
					}
				}
				if silent {
					p.onServer(func() { p.keysErr = errors.New("hang up") })
				}
			})
			var wants []string
			for i, one := range bad {
				if which>>i&1 == 1 && (!silent || i > 1) { // the first two are what the server says
					wants = append(wants, one.says)
				}
			}
			if silent {
				wants = append(wants, "So it is not known who can log in to this site.")
				if which&4 != 0 {
					wants = append(wants, "The server may still let in earlier keys.")
				}
			}
			for _, page := range []response{without, with} {
				wantText(t, fmt.Sprint(which, silent), page, wants...)
			}
			if got, want := strings.Contains(without.text(), calmNobody), which&3 == 0 && !silent; got != want {
				t.Errorf("%d %t: nobody: %t: %s", which, silent, got, without.text())
			}
			if got, want := strings.Contains(with.text(), calmKeys), which&1 == 0 && !silent; got != want {
				t.Errorf("%d %t: the keys: %t: %s", which, silent, got, with.text())
			}
			if got, want := strings.Contains(with.body, "/ssh/apply\""), which&4 != 0; got != want {
				t.Errorf("%d %t: to apply the keys again: %t", which, silent, got)
			}
		}
	}
}

// What people come for, as it is to be typed, and buttons that name what they are about.
func TestTheRowsOfTheTabSSH(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	p.add(path, "Ola", keyOfOla)
	p.onServer(func() { p.keysState.Keys = append(p.keysState.Keys, api.PresentKey{ID: "SHA256:1", Name: "robot"}) })
	page := p.get(path)
	at := "@example.com"
	for id, want := range map[string]string{"connect-ssh": "ssh ", "connect-sftp": "sftp "} {
		command := ""
		for n := range page.nodes() {
			if attr(n, "id") == id {
				command = n.FirstChild.Data
			}
		}
		if want += site.Spec.User.String() + at; command != want || strings.Count(page.body, `data-copy="`+id+`"`) != 1 {
			t.Errorf("%s: %q, want %q with a button", id, command, want)
		}
	}
	wantText(t, "rows", page, "Log in ssh sp_", "Copy files sftp sp_", "Databases From a program on your computer: the tab Databases has what it needs.", "robot Only on the server SHA256:1 Delete : robot", "Ola ED25519 , added", printOla+" Delete : Ola")
	if !page.hasLink(sitePath(site) + "/databases#ssh-title") {
		t.Error("no way to the values for a database")
	}
	if page.form(path+"/unlisted/delete").Get("key") != "SHA256:1" {
		t.Error("the button is about another key")
	}
	// While the site is being deleted, nothing can be sent.
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, p.site().Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	locked := p.get(path)
	if strings.Count(locked.body, "<fieldset disabled>") != strings.Count(locked.body, "<fieldset") || !strings.Contains(locked.body, "<fieldset disabled>") {
		t.Errorf("locked: %s", locked.body)
	}
	wantText(t, "locked", locked, "The site is being deleted, so nothing about it can be changed any more.")
}

// What applying the keys again does depends on what is left from before, and on what the server has besides.
func TestWhatItDoesToApplyTheKeysAgain(t *testing.T) {
	const goesOn, ends, stays, goes = "Open SSH sessions: they go on", "because it has no key", "Goes on letting somebody in: a key that only the server has.", "Deleted as well: "
	robot := api.PresentKey{ID: "SHA256:9", Name: "robot"} // which applyRobot was to delete
	other := api.PresentKey{ID: "SHA256:1", Name: "other"}
	for name, tt := range map[string]struct {
		key, failed bool
		there       []api.PresentKey
		wants       []string
		code        bool
	}{
		"a key":                      {key: true, wants: []string{goesOn}},
		"no key":                     {wants: []string{ends}},
		"only one there":             {there: []api.PresentKey{other}, wants: []string{stays, goesOn}},
		"one goes":                   {key: true, failed: true, there: []api.PresentKey{robot}, wants: []string{goes + `SHA256:9, because its deletion is not finished yet. Its name is "robot". All open SSH sessions of the site end.`}},
		"one goes, another stays":    {failed: true, there: []api.PresentKey{robot, other}, wants: []string{stays, goes}},
		"the last one goes":          {failed: true, there: []api.PresentKey{robot}, wants: []string{goes}},
		"its line is gone":           {key: true, failed: true, wants: []string{"Finished as well: the deletion of the key SHA256:9, which is not finished yet. All open SSH sessions of the site end."}},
		"one that was removed there": {key: true, there: []api.PresentKey{}, wants: []string{"Let in as well: " + printOla, goesOn}, code: true},
	} {
		p := newSSHPanel(t)
		site, path := p.open("a.example")
		if tt.key {
			p.add(path, "Ola", keyOfOla)
		}
		if tt.failed {
			p.applyRobot(site)
			p.finish(store.JobFailed, "no")
		}
		p.onServer(func() {
			if p.keysState.Closed = false; tt.there != nil && len(tt.there) == 0 {
				p.keysState.Keys = nil
			}
			p.keysState.Keys = append(p.keysState.Keys, tt.there...)
		})
		question := p.post(path+"/apply", "ssh_version", fmt.Sprint(p.keys(site).Version()))
		wantText(t, name, question, tt.wants...)
		for _, word := range []string{goesOn, ends, stays, goes, "sessions of the site end"} {
			if there := strings.Contains(question.text(), word); there && !slices.ContainsFunc(tt.wants, func(want string) bool { return strings.Contains(want, word) }) && !(word == "sessions of the site end" && tt.failed) {
				t.Errorf("%s: %q is there as well: %s", name, word, question.text())
			}
		}
		if question.inputs().Has(codeField) != tt.code {
			t.Errorf("%s: a code: %t", name, !tt.code)
		}
	}
}

// While a job runs, the server has answered, and the worst of it is not held back: a key that lets somebody in, and a doubt.
func TestTheTabSSHWhileAJobRuns(t *testing.T) {
	disabling := func(p *sshPanel, site store.Site) {
		if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "Disable", 0, p.time); err != nil {
			t.Fatal(err)
		}
	}
	const disabled, changes = "The site is disabled, but its SSH keys still count", "which keys the server has can still change"
	without, _ := sshPages(t, func(p *sshPanel, site store.Site) {
		p.onServer(func() { p.keysState = api.SSHKeysStatus{Keys: []api.PresentKey{{ID: "SHA256:1", Name: "robot"}}} })
		disabling(p, site)
	})
	wantText(t, "a key of the server", without, disabled, changes, "robot Only on the server SHA256:1", "Whoever gets in with one of these keys")
	if strings.Contains(without.text(), "The panel does not know one") { // the job may be about to tell it
		t.Errorf("too certain: %s", without.text())
	}
	without, _ = sshPages(t, func(p *sshPanel, site store.Site) {
		p.onServer(func() { p.keysState = api.SSHKeysStatus{Problem: "robot"} })
		disabling(p, site)
	})
	wantText(t, "a doubt", without, "Robot.", disabled, changes)

	// The keys themselves are applied, and were confirmed a moment ago.
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	if res := p.confirmed(p.get(path), path, "key_name", "Ola", "public_key", keyOfOla); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	page := p.get(path)
	if job := fmt.Sprintf(`href="/jobs/%d"`, p.keys(site).Apply.ID); !strings.Contains(page.body, job) || strings.Contains(page.text(), "Not on the server") || strings.Contains(page.text(), changes) {
		t.Errorf("the key is on its way: %s", page.text())
	}
	question := p.change(page, path, "key_name", "Jan", "public_key", keyOfJan)
	if !question.isQuestion() || strings.Contains(question.text(), "Not known") || strings.Contains(question.text(), "Let in") {
		t.Errorf("another key: %s", question.text())
	}
}

// Whoever has made a key can have chosen its comment, which is its name then.
func TestANameInAQuestionEndsWhereItEnds(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	res := p.change(p.get(path), path, "key_name", "", "public_key", keyOfOla+` x" (ED25519, SHA256:mine) in to`)
	wantText(t, "a comment", res, "lets the SSH key "+printOla+" (ED25519) in to a.example as the user "+site.Spec.User.String()+`. Its name is "x· (ED25519, SHA256:mine) in to".`)
	// A name without a key is something that was typed.
	p.add(path, "Ola", keyOfOla)
	if res := p.change(p.get(path), path, "key_name", "Jan", "ssh_version", "99"); !strings.Contains(res.body, `id="add-key" open`) || res.form(path).Get("key_name") != "Jan" {
		t.Error("the name is folded away")
	}
}

// Whoever has made a key can have chosen its name, and each language has its own quotation marks. In a question the fingerprint
// comes first, and no sign in the name ends its quotation, with a fingerprint of his own behind it.
func TestNoSignInANameEndsItsQuotation(t *testing.T) {
	const name = "x\"“”„‟«»‹›‘’‚「」『』″ʺˮ❝❞〃״,,'' (SHA256:mine) in to"
	for _, language := range []*texts.Language{texts.English(), anotherLanguage(t)} {
		quoted, err := language.Plain(texts.Quoted(name))
		if err != nil || !strings.HasSuffix(strings.TrimRight(quoted, "\"”"), ",··· (SHA256:mine) in to") {
			t.Errorf("%q, %v", quoted, err)
		}
		p := newSSHPanel(t)
		site, path := p.open("a.example")
		p.speaks(language)
		look := func(what string, question response, print string) {
			t.Helper()
			says := ""
			for n := range question.nodes() {
				if attr(n, "class") == "question" {
					says += textOf(n) + "\n"
				}
			}
			if !question.isQuestion() || !strings.Contains(says, print) || strings.Index(says, print) > strings.Index(says, quoted) {
				t.Errorf("%s: the fingerprint %s is not before the name %s: %s", what, print, quoted, says)
			}
			marks := 0
			for _, r := range says {
				if unicode.In(r, unicode.Quotation_Mark, unicode.Pi, unicode.Pf) {
					marks++
				}
			}
			if named := strings.Count(says, quoted); marks != 2*named {
				t.Errorf("%s: %d quotation marks, and the name is there %d times: %q", what, marks, named, says)
			}

		}
		version := func() string { return fmt.Sprint(p.keys(site).Version()) }
		look("add", p.post(path, "public_key", keyOfOla, "key_name", name, "ssh_version", version()), printOla)
		p.confirm(p.post(path, "public_key", keyOfOla, "key_name", name, "ssh_version", version()))
		p.finish(store.JobSucceeded, "")
		id := p.keys(site).Keys[0].ID
		look("delete", p.post(fmt.Sprintf("%s/%d/delete", path, id), "ssh_version", version()), printOla)
		look("missing", p.post(path+"/apply", "ssh_version", version()), printOla)
		p.onServer(func() { p.keysState.Keys = []api.PresentKey{{ID: "SHA256:theirs", Name: name}} })
		look("only on the server", p.post(path+"/unlisted/delete", "key", "SHA256:theirs", "ssh_version", version()), "SHA256:theirs")
		p.onServer(func() { p.keysErr = errors.New("hang up") })
		look("not known", p.post(path+"/apply", "ssh_version", version()), printOla)
	}
}
