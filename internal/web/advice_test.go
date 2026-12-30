package web

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// goodSettings are those of a server that needs no advice.
func goodSettings() api.ServerSettings {
	return api.ServerSettings{ClockSynced: true, ClockKnown: true, Zone: "Europe/Warsaw"}
}

func TestAdviceOf(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*api.ServerSettings)
		want   string // key and state of each, and "!" if it has no command
	}{
		{"all well", func(*api.ServerSettings) {}, ""},

		{"new accounts get numbers of sites", func(s *api.ServerSettings) { s.NumbersOfSites = true }, "user-numbers sites"},
		{"a person has one, and it is not certain that he is let alone", func(s *api.ServerSettings) {
			s.People, s.PeopleDoubt = []api.Person{{Name: "jan", UID: 20001}}, "of this"
		}, "people 0ab344aa59fd1970fb85e2463984bf1e-closed!"},
		{"he was seen to be let alone", func(s *api.ServerSettings) {
			s.People = []api.Person{{Name: "jan", UID: 20001}}
		}, "people 0ab344aa59fd1970fb85e2463984bf1e!"},
		{"somebody shares that of a site", func(s *api.ServerSettings) {
			s.Shared = []api.SharedNumber{{Person: api.Person{Name: "alias", UID: 20000}, Site: domain("a.test")}}
		}, "shared-numbers 25cb7f2ffda13f11a32fe97534903577!"},
		{"it is not known who has which", func(s *api.ServerSettings) {
			s.PeopleUnknown, s.NumbersOfSites, s.People = true, true, []api.Person{{Name: "jan", UID: 20001}}
		}, ""},

		{"all at once", func(s *api.ServerSettings) {
			s.NumbersOfSites, s.People = true, []api.Person{{Name: "jan", UID: 20001}}
		}, "user-numbers sites, people 0ab344aa59fd1970fb85e2463984bf1e!"},
	} {
		s := goodSettings()
		tt.change(&s)
		var got []string
		for _, a := range adviceOf(s) {
			text := a.Key + " " + a.State
			if a.Command == "" {
				text += "!"
			}
			got = append(got, text)
			if why := texts.InEnglish(a.Why); a.Title == nil || !strings.HasSuffix(why, ".") || strings.Count(why, ". ") > 3 || strings.Contains(a.Command, "\n") {
				t.Errorf("%s: %+v", tt.name, a)
			}
			if adviceTopics[a.Key] == "" {
				t.Errorf("%s: nobody can hide the advice about %s", tt.name, a.Key)
			}
		}
		if text := strings.Join(got, ", "); text != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, text, tt.want)
		}
	}
}

func TestAdviceNamesWhatIsNotKnown(t *testing.T) {
	for _, tt := range []struct {
		change func(*api.ServerSettings)
		want   string
	}{
		{func(*api.ServerSettings) {}, ""},
		{func(s *api.ServerSettings) { s.ClockKnown = false }, "whether the clock is right"},
		{func(s *api.ServerSettings) { s.ClockKnown, s.ClockSoon = false, true }, "whether the clock is right (The server has only just started, and it takes some minutes until the clock is set.)"},
		{func(s *api.ServerSettings) { *s = api.ServerSettings{PeopleUnknown: true} }, "whether the clock is right, whether an account of a person has a number that is meant for sites"},
	} {
		s := goodSettings()
		tt.change(&s)
		var got []string
		for _, u := range unknownSettings(s) {
			text := strings.Join(wordsOf(u.What), ", ")
			if u.Reason != inAgentLog {
				text += " (" + texts.InEnglish(u.Reason) + ")"
			}
			got = append(got, text)
		}
		if text := strings.Join(got, ", "); text != tt.want {
			t.Errorf("%q, want %q", text, tt.want)
		}
	}
}

// advicePage returns the keys of the entries of the card: those that are open, and the hidden ones.
func (p *serverPanel) advicePage() (open, hidden []string, page response) {
	p.t.Helper()
	page = p.get("/server")
	for n := range page.nodes() {
		id := attr(n, "id")
		if text, ok := strings.CutPrefix(id, "advice-of-"); ok {
			open = append(open, text)
		} else if text, ok := strings.CutPrefix(id, "hidden-advice-of-"); ok {
			hidden = append(hidden, text)
		}
	}
	return open, hidden, page
}

func (p *serverPanel) wantAdvice(when string, open, hidden []string) response {
	p.t.Helper()
	gotOpen, gotHidden, page := p.advicePage()
	if !slices.Equal(gotOpen, open) || !slices.Equal(gotHidden, hidden) {
		p.t.Errorf("%s: open %q and hidden %q, want %q and %q", when, gotOpen, gotHidden, open, hidden)
	}
	return page
}

const allInOrder = "Recommendations None right now."

func TestAdviceIsOnTheServerPage(t *testing.T) {
	p := newServerPanel(t)
	page := p.wantAdvice("all is well", nil, nil)
	wantText(t, "all is well", page, allInOrder, "Time zone Europe/Warsaw ( change")

	p.lacksTwo()
	page = p.wantAdvice("two", twoTopics, nil)
	wantText(t, "two", page, "SSH accepts passwords", "sudo simple-panel ssh confirm", "sudo simple-panel notify setup", "Copy the command")
	if !strings.Contains(page.body, `href="/docs/server#the-time-zone"`) {
		t.Error("the time zone has no link to its commands")
	}
	for _, text := range []string{allInOrder, "hidden"} {
		if strings.Contains(page.text(), text) {
			t.Errorf("the page also has %q", text)
		}
	}
	for _, id := range []string{"command-ssh-passwords", "command-notifications"} {
		if !strings.Contains(page.body, `data-copy="`+id+`"`) || !strings.Contains(page.body, `id="`+id+`"`) {
			t.Errorf("nothing copies %s", id)
		}
	}
}

// lacksTwo gives the server two recommendations, twoTopics.
func (p *serverPanel) lacksTwo() { p.status.SSH.Passwords, p.notify = true, api.NotifyStatus{} }

var twoTopics = []string{sshAdvice, mailAdvice}

// "None" is only said if nothing that there could be a recommendation about is unknown.
func TestNoRecommendationIsOnlySaidIfAllIsKnown(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.networks = map[string]*api.NetworkSpec{"a.example": {Closed: true}}
	wantText(t, "all is known", p.wantAdvice("all is known", nil, nil), allInOrder)
	for name, change := range map[string]func(){
		"the network of a site": func() { p.networks["a.example"] = nil },
		"the rules":             func() { p.status.NetworkUnknown = true },
		"who has which number":  func() { p.settings.PeopleUnknown = true },
		api.OpServerSettings:    func() { p.silent[api.OpServerSettings] = true },
		api.OpNotifyStatus:      func() { p.silent[api.OpNotifyStatus] = true },
		api.OpServerStatus:      func() { p.silent[api.OpServerStatus] = true },
		api.OpSiteCheck:         func() { p.silent[api.OpSiteCheck] = true },
	} {
		change()
		page := p.wantAdvice(name, nil, nil)
		wantText(t, name, page, "None so far, but not all could be checked.")
		if name != "the network of a site" { // which is so for a moment, while it is changed
			wantText(t, name, page, "This could not be checked: ")
		}
		p.networks["a.example"], p.status.NetworkUnknown, p.settings, p.silent = &api.NetworkSpec{Closed: true}, false, goodSettings(), map[string]bool{}
	}
}

func TestAdviceCanBeHidden(t *testing.T) {
	p := newServerPanel(t)
	mails := p.notify
	p.lacksTwo()
	page := p.wantAdvice("before", twoTopics, nil)
	jobs := p.jobs()
	if form := page.form("/server/advice/hide"); !slices.Equal(form["key"], twoTopics) || !slices.Equal(form["state"], []string{"accepted", "none"}) {
		t.Errorf("the forms have %v", form)
	}
	res := p.post("/server/advice/hide", "key", mailAdvice, "state", "none") // no code
	if !res.redirectsTo("/server#advice-title") {
		t.Fatalf("hide: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | advice.hide | the notifications | " + clientIP + " | ok")
	page = p.wantAdvice("one is hidden", []string{sshAdvice}, []string{mailAdvice})
	wantText(t, "one is hidden", page, "1 hidden recommendation", "Show again")
	wantText(t, "the dashboard counts the others", p.get("/"), "1 recommendation")

	p.status.SSH.Passwords = false
	page = p.wantAdvice("nothing else", nil, []string{mailAdvice})
	wantText(t, "nothing else", page, allInOrder+" 1 hidden recommendation")
	if res := p.submit("/server/advice/show", page.form("/server/advice/show")); !res.redirectsTo("/server#advice-title") {
		t.Fatalf("show: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | advice.show | the notifications | " + clientIP + " | ok")
	p.wantAdvice("shown again", []string{mailAdvice}, nil)

	// Another state is another recommendation, and one that was followed and goes wrong again is not hidden any more.
	p.post("/server/advice/hide", "key", mailAdvice, "state", "another")
	p.wantAdvice("another one was hidden", []string{mailAdvice}, nil)
	p.post("/server/advice/hide", "key", mailAdvice, "state", "none")
	p.wantAdvice("hidden", nil, []string{mailAdvice})
	p.silent[api.OpNotifyStatus] = true
	p.get("/") // nobody knows whether it was followed
	p.silent[api.OpNotifyStatus] = false
	p.wantAdvice("known again", nil, []string{mailAdvice})
	p.notify = mails
	p.get("/") // the dashboard is enough
	p.notify = api.NotifyStatus{}
	p.wantAdvice("wrong again", []string{mailAdvice}, nil)

	for _, path := range []string{"/server/advice/hide", "/server/advice/show"} {
		for _, fields := range [][]string{{"key", ""}, {"key", "other", "state", "x"}, {}} {
			if res := p.post(path, fields...); res.StatusCode != 400 {
				t.Errorf("%s %q: %d", path, fields, res.StatusCode)
			}
		}
	}
	for _, state := range []string{"", strings.Repeat("x", 65)} {
		if res := p.post("/server/advice/hide", "key", sshAdvice, "state", state); res.StatusCode != 400 {
			t.Errorf("the state %q: %d", state, res.StatusCode)
		}
	}
	if p.jobs() != jobs {
		t.Error("a job was started")
	}
}

// What is not known is not in order, on either page.
func TestSettingsThatAreNotKnown(t *testing.T) {
	p := newServerPanel(t)
	p.settings = api.ServerSettings{}
	page := p.wantAdvice("nothing", nil, nil)
	if wantText(t, "nothing", page, "whether the clock is right", "Time zone Not known"); strings.Contains(page.text(), allInOrder) {
		t.Errorf("%s", page.text())
	}
	if page := p.get("/"); strings.Contains(page.text(), "is in order") || !strings.Contains(page.text(), "could not be checked") {
		t.Errorf("%s", page.text())
	}
	p.silent[api.OpServerSettings] = true
	page = p.wantAdvice("no answer", nil, nil)
	if wantText(t, "no answer", page, "could not be checked", "the settings of the server", "Time zone Not known"); strings.Contains(page.text(), allInOrder) {
		t.Errorf("%s", page.text())
	}
}

// Only the clock makes the dashboard yellow, and that is no recommendation. The others can wait.
func TestAdviceOnTheDashboard(t *testing.T) {
	p := newServerPanel(t)
	if page := p.get("/"); strings.Contains(page.text(), "ecommendation") {
		t.Errorf("all is well: %s", page.text())
	}
	mails := p.notify
	p.lacksTwo()
	page := p.get("/")
	if wantText(t, "two", page, "2 recommendations", "Nothing needs you right now"); len(shownOn(page)) > 0 || strings.Contains(page.text(), "is in order") || !strings.Contains(page.body, `href="/server#advice-title"`) {
		t.Errorf("%s", page.text())
	}
	p.status.SSH.Passwords, p.notify, p.settings.ClockSynced = false, mails, false
	page = p.get("/")
	if wantText(t, "the clock", page, "The clock of this server is not synchronized", "Go to the server"); len(shownOn(page)) != 1 || strings.Contains(page.text(), "is in order") || strings.Contains(page.text(), "ecommendation") {
		t.Errorf("%s", page.text())
	}
	page = p.wantAdvice("the clock", nil, nil)
	if wantText(t, "the clock", page, "The clock of this server is not synchronized", "sudo simple-panel setup"); strings.Count(page.text(), "is not synchronized") != 1 {
		t.Errorf("%s", page.text())
	}
	if r := p.serverReport(); len(r.Problems) != 1 || r.Problems[0].Key != "clock" || r.Problems[0].Command != "sudo simple-panel setup" {
		t.Errorf("%+v", r.Problems)
	}
}

// The page of the server says where the mails go. Without any, there is a recommendation, which can be hidden.
func TestNotificationsOnThePageOfTheServer(t *testing.T) {
	p := newServerPanel(t)
	page := p.get("/server").text()
	for _, part := range []string{"Notifications ola@example.com Show", "smtp.example.com:587", "None yet"} {
		if !strings.Contains(page, part) {
			t.Errorf("no %q on the page", part)
		}
	}
	p.notify.LastMail, p.notify.Failing = p.time.Add(-time.Hour), "it says no"
	page = p.get("/server").text()
	for _, part := range []string{"The last attempt did not succeed. The next one comes by itself.", "Last attempt it says no", "23 Dec 2026"} {
		if !strings.Contains(page, part) {
			t.Errorf("no %q on the page", part)
		}
	}
	if home := p.get("/").text(); strings.Contains(home, "it says no") {
		t.Error("the dashboard warns of a single attempt")
	}
	const none = "You get no mail when something goes wrong"
	p.notify = api.NotifyStatus{}
	page = p.get("/server").text()
	if !strings.Contains(page, none) || !strings.Contains(page, "sudo simple-panel notify setup") || strings.Contains(page, "Mail server") {
		t.Error("the page does not recommend mails")
	}
	if r := p.serverReport(); r.ExitCode() != 0 || len(r.Server.Recommendations) != 1 || r.Server.Recommendations[0].Key != mailAdvice {
		t.Errorf("%+v", r.Server.Recommendations)
	}
	if err := p.Store.HideAdvice(t.Context(), mailAdvice, "none"); err != nil {
		t.Fatal(err)
	}
	if home := p.get("/").text(); strings.Contains(home, "1 recommendation") {
		t.Error("it is hidden, and the dashboard still counts it")
	}
	// Whoever sets them up and ends them later sees it again.
	p.notify.On = true
	p.get("/server")
	if hidden, err := p.Store.HiddenAdvice(t.Context()); err != nil || hidden[mailAdvice] != "" {
		t.Errorf("%v, %v", hidden, err)
	}
}

// A kernel that knows no such rules is no reason for a warning for ever, but only as long as no site needs them.
func TestAServerWithoutRulesForTheNetwork(t *testing.T) {
	p := newServerPanel(t)
	warned := func() bool {
		return strings.Contains(p.get("/").body, "The rules for what sites reach in the network are missing or out of date")
	}
	p.status.NetworkProblem = "the rules could not be brought up to date: Operation not supported"
	p.wantAdvice("all sites are open", []string{"network-rules"}, nil)
	if !warned() {
		t.Error("the dashboard says nothing")
	}
	if res := p.post("/server/advice/hide", "key", "network-rules", "state", "all-open"); !res.redirectsTo("/server#advice-title") {
		t.Fatalf("hiding it: %d", res.StatusCode)
	}
	p.wantAdvice("it is hidden", nil, []string{"network-rules"})
	if warned() {
		t.Error("the dashboard still has it")
	}
	// Nothing is in order that nobody knows.
	p.silent[api.OpServerSettings] = true
	if page := p.wantAdvice("without the settings", nil, []string{"network-rules"}); strings.Contains(page.text(), allInOrder) || !strings.Contains(page.text(), "could not be checked: the settings of the server") || !strings.Contains(page.text(), "not all could be checked") {
		t.Errorf("the page says %s", page.text())
	}
	p.silent[api.OpServerSettings] = false
	p.status.NetworkClosed = true
	p.wantAdvice("a site is closed", nil, nil)
	if !warned() {
		t.Error("a closed site is no reason for a warning")
	}
	// The agent has just started: nobody knows whether it was solved.
	p.status.NetworkProblem, p.status.NetworkClosed, p.status.NetworkUnknown = "", false, true
	if page := p.get("/"); !strings.Contains(page.body, "the rules for what sites reach in the network") {
		t.Error("nobody says that it is not known")
	}
}

// Hidden advice about accounts comes back with another account, and names no endless list.
func TestAdviceAboutPeople(t *testing.T) {
	var people []api.Person
	var before advice
	for i := range 12 {
		people = append(people, api.Person{Name: fmt.Sprintf("person%d", i), UID: 20001 + i})
		a := adviceAboutPeople(people, "")
		if a.State == before.State || a.State != adviceAboutPeople(people, "").State || len(a.State) > maxAdviceState {
			t.Errorf("%d people: the state %q after %q", i+1, a.State, before.State)
		}
		if named := strings.Count(texts.InEnglish(a.Why), "person"); named != min(i+1, 10) || strings.Contains(texts.InEnglish(a.Why), "2 more") != (i == 11) {
			t.Errorf("%d people: %s", i+1, texts.InEnglish(a.Why))
		}
		before = a
	}
}

// "Nothing is wrong" is only said if that is so.
func TestAdviceAboutPeopleWhileAGuardFails(t *testing.T) {
	people := []api.Person{{Name: "jan", UID: 20001}}
	if a := adviceAboutPeople(people, "the program x is there"); strings.Contains(texts.InEnglish(a.Why), "Nothing is wrong") || !strings.Contains(texts.InEnglish(a.Why), "there: the program x is there. If this is all right for you, hide it.") || a.State == adviceAboutPeople(people, "").State {
		t.Errorf("%+v", a)
	}
}

func TestOpenSitesAreARecommendation(t *testing.T) {
	p := newServerPanel(t)
	var paths []string
	for _, name := range []string{"b.example", "a.example", "c.example"} {
		paths = append(paths, sitePath(p.activeSite(name, "kind", "static"))+"/network")
	}
	open, closed := &api.NetworkSpec{}, &api.NetworkSpec{Closed: true}
	const some, one, dashboard = "2 sites reach everything on this server", "1 site reaches everything on this server", "Nothing needs you right now."
	p.networks = map[string]*api.NetworkSpec{"a.example": open, "b.example": open, "c.example": closed}

	page := p.wantAdvice("two are open", []string{"open-sites"}, nil)
	wantText(t, "two are open", page, some, "one after the other. a.example , b.example")
	if !strings.Contains(page.body, paths[0]) || !strings.Contains(page.body, paths[1]) || strings.Contains(page.body, paths[2]) {
		t.Error("the page does not lead to the open sites and only to them")
	}
	home := p.get("/")
	wantText(t, "the dashboard", home, some, dashboard, "1 recommendation")
	if len(shownOn(home)) > 0 || !strings.Contains(home.body, `href="/server#advice-of-open-sites"`) {
		t.Errorf("the dashboard: %q", shownOn(home))
	}
	r := p.serverReport()
	if r.ExitCode() != 0 || len(r.Problems) > 0 || len(r.Server.Recommendations) != 1 || !slices.Equal(r.Server.Recommendations[0].Names, []string{"a.example", "b.example"}) {
		t.Errorf("the report: %+v", r)
	}

	// Closed sites that do not start are no reason against it.
	p.status.NetworkProblem, p.status.NetworkInPlace, p.status.NetworkIdle, p.status.NetworkClosed = "they do not start", true, "c.example", true
	p.wantAdvice("a closed site does not start", []string{"open-sites"}, nil)
	p.status.NetworkProblem, p.status.NetworkInPlace, p.status.NetworkIdle, p.status.NetworkClosed = "", false, "", false

	// Nobody can follow it, or nobody knows. Then there is something else to say.
	for name, change := range map[string]func(){
		"the rules cannot be loaded": func() { p.status.NetworkProblem = "no nft" },
		"nobody has looked yet":      func() { p.status.NetworkUnknown = true },
		"no answer about the rules":  func() { p.silent[api.OpServerStatus] = true },
		"no answer about the sites":  func() { p.silent[api.OpSiteCheck] = true },
	} {
		change()
		if strings.Contains(p.get("/server").text(), "reach everything on") {
			t.Errorf("%s: it is there", name)
		}
		p.status.NetworkProblem, p.status.NetworkUnknown, p.silent = "", false, map[string]bool{}
	}

	if res := p.post("/server/advice/hide", "key", "open-sites", "state", "open"); !res.redirectsTo("/server#advice-title") {
		t.Fatalf("hiding it: %d", res.StatusCode)
	}
	hidden := []string{"open-sites"}
	p.wantAdvice("hidden", nil, hidden)
	if home := p.get("/"); strings.Contains(home.text(), "reach everything on") {
		t.Error("the dashboard still has it")
	}
	// It stays so with every further one, and while something is not known.
	p.networks["c.example"] = open
	p.wantAdvice("one more", nil, hidden)
	p.networks = map[string]*api.NetworkSpec{"a.example": closed, "b.example": nil, "c.example": closed}
	p.wantAdvice("one is being changed", nil, nil)
	p.networks["b.example"] = open
	p.wantAdvice("it has changed", nil, hidden)
	p.status.NetworkProblem = "no nft"
	p.wantAdvice("without rules", []string{"network-rules"}, nil)
	p.status.NetworkProblem = ""
	p.wantAdvice("with rules again", nil, hidden)
	// Once all are closed, a new one is something new.
	p.networks["b.example"] = closed
	p.wantAdvice("all are closed", nil, nil)
	p.networks["b.example"] = open
	wantText(t, "one is open again", p.wantAdvice("one is open again", hidden, nil), one)
}

// As on nearly every server from now on: a site is closed, and all is well.
func TestAClosedSiteIsNoTrouble(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example", "kind", "static")
	p.networks = map[string]*api.NetworkSpec{"a.example": {Closed: true}}
	p.status.NetworkClosed = true
	if page := p.get("/"); len(shownOn(page)) > 0 || !strings.Contains(page.text(), "Everything that the panel checks is in order.") {
		t.Errorf("the dashboard warns: %q: %s", shownOn(page), page.text())
	}
	if r := p.serverReport(); r.ExitCode() != 0 || len(r.Problems)+len(r.Unknown) > 0 {
		t.Errorf("the report: %q, %+v", problemsOf(r), r.Unknown)
	}
}
