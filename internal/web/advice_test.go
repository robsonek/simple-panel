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
	return api.ServerSettings{
		MemoryMB: 8000, SwapMB: 2047, FreeMB: 20000, ClockSynced: true, ClockKnown: true, Zone: "Europe/Warsaw",
		Database: &api.DatabaseMemory{PoolMB: 1024, DataMB: 700},
	}
}

func TestAdviceOf(t *testing.T) {
	pool := func(memory, pool, data int) func(*api.ServerSettings) {
		return func(s *api.ServerSettings) {
			s.MemoryMB, s.Database = memory, &api.DatabaseMemory{PoolMB: pool, DataMB: data}
		}
	}
	swap := func(swap, free int) func(*api.ServerSettings) {
		return func(s *api.ServerSettings) { s.SwapMB, s.FreeMB = swap, free }
	}
	for _, tt := range []struct {
		name   string
		change func(*api.ServerSettings)
		want   string // key and state of each, and "!" if it has no command
	}{
		{"all well", func(*api.ServerSettings) {}, ""},

		{"the clock is not set", func(s *api.ServerSettings) { s.ClockSynced = false }, "clock unsynchronized"},
		{"the clock is not known", func(s *api.ServerSettings) { s.ClockSynced, s.ClockKnown = false, false }, ""},
		{"the server has just started", func(s *api.ServerSettings) { s.ClockSynced, s.ClockKnown, s.ClockSoon = false, false, true }, ""},

		{"no swap", swap(0, 20000), "swap make"},
		{"a little swap", swap(1, 20000), ""},
		{"swap is not known", swap(-1, 20000), ""},
		{"no swap, just enough space", swap(0, 6144), "swap make"},
		{"no swap, too little space", swap(0, 6143), "swap no-room!"},
		{"no swap, a full disk", swap(0, 0), "swap no-room!"},
		{"no swap, space not known", swap(0, -1), "swap unknown-room!"},
		{"swap, a full disk", swap(100, 0), ""},
		{"no swap, but a file", func(s *api.ServerSettings) { s.SwapMB, s.FreeMB, s.SwapFile = 0, 3000, true }, "swap make"},

		{"the data fits", pool(8000, 700, 700), ""},
		{"half as much again", pool(8000, 700, 1050), ""},
		{"more than that", pool(8000, 700, 1051), "buffer-pool raise-1408"},
		{"steps of 128 MB", pool(8000, 128, 820), "buffer-pool raise-1152"}, // 1025
		{"the end of a step", pool(8000, 128, 819), "buffer-pool raise-1024"},
		{"a little less data", pool(8000, 128, 818), "buffer-pool raise-1024"}, // the same advice
		{"larger steps", pool(64000, 128, 3300), "buffer-pool raise-4608"},     // 4125, in steps of 512
		{"no more than a quarter", pool(8000, 128, 50000), "buffer-pool raise-1920"},
		{"as much as was advised", pool(8000, 1920, 50000), ""}, // or the advice would never go
		{"nearly as much", pool(8000, 1600, 50000), ""},         // not worth a restart
		{"much less than that", pool(8000, 1500, 50000), "buffer-pool raise-1920"},
		{"a quarter", pool(8000, 2000, 50000), ""},
		{"more than a quarter", pool(8000, 2100, 50000), ""},
		{"a small server", pool(976, 128, 5000), ""}, // there is nothing to gain
		{"a server with 2 GB", pool(1976, 128, 5000), "buffer-pool raise-384"},
		{"a large server", pool(257000, 128, 40000), "buffer-pool raise-53248"}, // 50000, in steps of 4096
		{"small data", pool(8000, 128, 192), ""},
		{"a little more", pool(8000, 128, 193), "buffer-pool raise-256"},
		{"no data", pool(8000, 128, 0), ""},

		{"60 % of the memory", pool(8000, 4800, 6000), ""},
		{"more than that", pool(8000, 4801, 6000), "buffer-pool lower-1920"},
		{"more than that, with little data", pool(8000, 4801, 10), "buffer-pool lower-128"},
		{"more than all", pool(1976, 8192, 100), "buffer-pool lower-128"},
		{"it cannot be less", pool(200, 128, 10), ""},
		{"much, but enough is left", pool(128000, 82000, 100000), ""}, // somebody has chosen that
		{"much, and too little is left", pool(128000, 119809, 100000), "buffer-pool lower-30720"},
		{"much, and just enough is left", pool(128000, 119808, 100000), ""},

		{"the memory is not known", pool(0, 128, 5000), ""},
		{"MariaDB is not known", func(s *api.ServerSettings) { s.Database, s.DatabaseUnknown = nil, "x" }, ""},
		{"Redis can write", func(s *api.ServerSettings) { s.Redis, s.Overcommit = true, 1 }, ""},
		{"Redis may not be able to", func(s *api.ServerSettings) { s.Redis = true }, "overcommit guess"},
		{"somebody has chosen that", func(s *api.ServerSettings) { s.Redis, s.Overcommit = true, 2 }, ""},
		{"it is not known whether it can", func(s *api.ServerSettings) { s.Redis, s.Overcommit = true, -1 }, ""},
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
			s.ClockSynced, s.SwapMB, s.Database.PoolMB, s.Redis = false, 0, 128, true
		}, "clock unsynchronized, swap make, buffer-pool raise-896, overcommit guess"},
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

// Whoever follows the advice about MariaDB is not advised again, whatever the server is like, and not
// before the data has grown by half either.
func TestAdviceAboutMariaDBGoesOnceItIsFollowed(t *testing.T) {
	for memory := 100; memory < 300000; memory += memory/7 + 1 {
		for data := 0; data < 600000; data += data/5 + 1 {
			for _, pool := range []int{5, 128, memory / 5, memory / 2, memory} {
				s := goodSettings()
				s.MemoryMB, s.Database = memory, &api.DatabaseMemory{PoolMB: pool, DataMB: data}
				for _, a := range adviceOf(s) {
					_, size, _ := strings.Cut(a.State, "-")
					if _, err := fmt.Sscan(size, &s.Database.PoolMB); err != nil {
						t.Fatal(err)
					}
					if a.Command != "sudo simple-panel server mariadb-memory "+size+"M" {
						t.Fatalf("%d MB: %s", s.Database.PoolMB, a.Command)
					}
					for _, later := range []int{data / 2, data, data * 3 / 2} {
						s.Database.DataMB = later
						if again := adviceOf(s); len(again) > 0 {
							t.Fatalf("memory %d, data %d and then %d, pool %d: first %q, and then %q", memory, data, later, pool, a.State, again[0].State)
						}
					}
				}
			}
		}
	}
}

// Data that grows by a hundredth a day must not have anybody restart MariaDB, or hide the advice, again
// and again.
func TestGrowingDataBringsLittleAdvice(t *testing.T) {
	for memory, most := range map[int]int{4000: 6, 16000: 6, 128000: 6} {
		for _, hides := range []bool{false, true} {
			s := goodSettings()
			s.MemoryMB, s.Database = memory, &api.DatabaseMemory{PoolMB: 128}
			hidden := map[string]string{}
			last, times := -1, 0
			for day, data := 0, 1000.0; day < 365; day, data = day+1, data*1.01 {
				s.Database.DataMB = int(data)
				h := &health{Settings: &s}
				h.aboutSettings(hidden)
				if len(h.Advice) == 0 {
					continue
				}
				if times > 0 && day-last <= 31 {
					t.Errorf("%d MB, hidden %t: advised on day %d and again on day %d", memory, hides, last, day)
				}
				last, times = day, times+1
				if state := h.Advice[0].State; hides {
					hidden[poolAdvice] = state
				} else if _, err := fmt.Sscanf(state, poolRaise+"%d", &s.Database.PoolMB); err != nil {
					t.Fatal(err)
				}
			}
			if times == 0 || times > most {
				t.Errorf("%d MB, hidden %t: advised %d times within a year", memory, hides, times)
			}
			t.Logf("%d MB, hidden %t: advised %d times", memory, hides, times)
		}
	}
}

func TestWhatHidesAdvice(t *testing.T) {
	for _, tt := range []struct {
		key, state, now string
		want            bool
	}{
		{swapAdvice, "make", "make", true}, {swapAdvice, "no-room", "make", false},
		{poolAdvice, "raise-1024", "raise-1024", true}, {poolAdvice, "raise-1024", "raise-512", true},
		{poolAdvice, "raise-1024", "raise-1920", true}, {poolAdvice, "raise-1024", "raise-2048", false},
		{poolAdvice, "raise-1024", "lower-1024", false}, {poolAdvice, "lower-1024", "raise-1024", false},
		{poolAdvice, "lower-1024", "lower-4096", true}, {poolAdvice, "raise-", "raise-128", false}, {poolAdvice, "x", "raise-128", false},
	} {
		if got := (advice{Key: tt.key, State: tt.now}).hiddenBy(tt.state); got != tt.want {
			t.Errorf("%s: %s hides %s: %t", tt.key, tt.state, tt.now, got)
		}
	}
}

// When memory runs out, the units of the panel have the sites go first, and not MariaDB.
func TestAdviceSaysWhatGoesWhenTheMemoryIsFull(t *testing.T) {
	s := goodSettings()
	s.SwapMB, s.Database.PoolMB = 0, 7000
	all := adviceOf(s)
	if len(all) != 2 {
		t.Fatalf("%+v", all)
	}
	for _, a := range all {
		if !strings.Contains(texts.InEnglish(a.Why), "PHP of") || !strings.Contains(texts.InEnglish(a.Why), "visitors see errors") || strings.Contains(texts.InEnglish(a.Why), "often MariaDB") {
			t.Errorf("%s: %s", a.Key, texts.InEnglish(a.Why))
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
		{func(s *api.ServerSettings) { s.SwapMB = -1 }, "the swap"},
		{func(s *api.ServerSettings) { s.FreeMB = -1 }, ""}, // nobody needs it then
		{func(s *api.ServerSettings) { s.SwapMB, s.FreeMB = 0, -1 }, "how much of the disk with / is free"},
		{func(s *api.ServerSettings) { s.MemoryMB = 0 }, "how much memory the server has"},
		{func(s *api.ServerSettings) { s.Database, s.DatabaseUnknown = nil, "MariaDB did not answer in time." }, "the memory of MariaDB (MariaDB did not answer in time.)"},
		{func(s *api.ServerSettings) { s.Database = nil }, "the memory of MariaDB"},
		{func(s *api.ServerSettings) { s.Redis, s.Overcommit = true, -1 }, "whether Redis gets the memory to write its data"},
		{func(s *api.ServerSettings) { *s = api.ServerSettings{SwapMB: -1, FreeMB: -1} }, "whether the clock is right, the swap, how much memory the server has, the memory of MariaDB"},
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

	p.settings.SwapMB, p.settings.Database.PoolMB = 0, 128
	page = p.wantAdvice("two", []string{"swap", "buffer-pool"}, nil)
	wantText(t, "two", page, "This server has no swap", "sudo simple-panel server swap", "sudo simple-panel server mariadb-memory 896M", "for some seconds, sites have no database", "Copy the command")
	if !strings.Contains(page.body, `href="/docs/server#the-time-zone"`) {
		t.Error("the time zone has no link to its commands")
	}
	for _, text := range []string{"server clock", allInOrder, "hidden"} {
		if strings.Contains(page.text(), text) {
			t.Errorf("the page also has %q", text)
		}
	}
	for _, id := range []string{"command-swap", "command-buffer-pool"} {
		if !strings.Contains(page.body, `data-copy="`+id+`"`) || !strings.Contains(page.body, `id="`+id+`"`) {
			t.Errorf("nothing copies %s", id)
		}
	}

	p.settings.FreeMB = 3000
	wantText(t, "too little space", p.wantAdvice("too little space", []string{"swap", "buffer-pool"}, nil), "has only 2.9 GB left")
	if page := p.get("/server"); strings.Contains(page.text(), "server swap") || strings.Contains(page.body, "command-swap") {
		t.Error("a command that would fill the disk")
	}
}

// "None" is only said if nothing that there could be a recommendation about is unknown.
func TestNoRecommendationIsOnlySaidIfAllIsKnown(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.networks = map[string]*api.NetworkSpec{"a.example": {Closed: true}}
	wantText(t, "all is known", p.wantAdvice("all is known", nil, nil), allInOrder)
	for name, change := range map[string]func(){
		"the network of a site": func() { p.networks["a.example"] = nil },
		"the rules":             func() { p.status.NetworkUnknown = true },
		"no swap in the answer": func() { p.settings.SwapMB = -1 },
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
	p.settings.SwapMB, p.settings.Database.PoolMB = 0, 128
	page := p.wantAdvice("before", []string{"swap", "buffer-pool"}, nil)
	jobs := p.jobs()
	if form := page.form("/server/advice/hide"); !slices.Equal(form["key"], []string{"swap", "buffer-pool"}) || !slices.Equal(form["state"], []string{"make", "raise-896"}) {
		t.Errorf("the forms have %v", form)
	}
	res := p.post("/server/advice/hide", "key", "buffer-pool", "state", "raise-896") // no code
	if !res.redirectsTo("/server#advice-title") {
		t.Fatalf("hide: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | advice.hide | the memory of MariaDB | " + clientIP + " | ok")
	page = p.wantAdvice("one is hidden", []string{"swap"}, []string{"buffer-pool"})
	wantText(t, "one is hidden", page, "1 hidden recommendation", "Show again")
	wantText(t, "the dashboard counts the others", p.get("/"), "1 recommendation")

	p.settings.Database.DataMB++
	p.wantAdvice("a little more data", []string{"swap"}, []string{"buffer-pool"})
	p.settings.SwapMB = 2048
	page = p.wantAdvice("nothing else", nil, []string{"buffer-pool"})
	wantText(t, "nothing else", page, allInOrder+" 1 hidden recommendation")
	p.settings.Database.DataMB += 800 // twice as much
	p.wantAdvice("another advice", []string{"buffer-pool"}, nil)
	p.settings.Database.DataMB -= 800
	page = p.wantAdvice("the first again", nil, []string{"buffer-pool"})

	if res := p.submit("/server/advice/show", page.form("/server/advice/show")); !res.redirectsTo("/server#advice-title") {
		t.Fatalf("show: %d %s", res.StatusCode, res.text())
	}
	p.wantAudit("admin | advice.show | the memory of MariaDB | " + clientIP + " | ok")
	p.wantAdvice("shown again", []string{"buffer-pool"}, nil)

	for _, path := range []string{"/server/advice/hide", "/server/advice/show"} {
		for _, fields := range [][]string{{"key", ""}, {"key", "other", "state", "x"}, {}} {
			if res := p.post(path, fields...); res.StatusCode != 400 {
				t.Errorf("%s %q: %d", path, fields, res.StatusCode)
			}
		}
	}
	for _, state := range []string{"", strings.Repeat("x", 65)} {
		if res := p.post("/server/advice/hide", "key", "swap", "state", state); res.StatusCode != 400 {
			t.Errorf("the state %q: %d", state, res.StatusCode)
		}
	}
	if p.jobs() != jobs {
		t.Error("a job was started")
	}
}

// Somebody hides the warning right after a start of the server, and months later the clock really stops
// being set.
func TestHidingEndsOnceTheAdviceWasFollowed(t *testing.T) {
	p := newServerPanel(t)
	bad := func() {
		p.settings.ClockSynced, p.settings.SwapMB, p.settings.Database.PoolMB, p.settings.Redis = false, 0, 128, true
	}
	bad()
	all := []string{"clock", "swap", "buffer-pool", "overcommit"}
	p.wantAdvice("all at once", all, nil)
	for key, state := range map[string]string{"clock": "unsynchronized", "swap": "make", "buffer-pool": "raise-896", "overcommit": "guess"} {
		p.post("/server/advice/hide", "key", key, "state", state)
	}
	p.wantAdvice("hidden", nil, all)
	good := p.settings
	p.settings = api.ServerSettings{SwapMB: -1, FreeMB: -1, Redis: true, Overcommit: -1} // nobody knows whether they were followed
	p.wantAdvice("nothing is known", nil, nil)
	p.silent[api.OpServerSettings] = true
	p.get("/")
	p.silent[api.OpServerSettings] = false
	p.settings = good
	p.wantAdvice("known again", nil, all)
	p.settings = goodSettings()
	p.get("/") // the dashboard is enough
	bad()
	p.wantAdvice("wrong again", all, nil)
	wantText(t, "the dashboard", p.get("/"), "The clock of this server is not synchronized")
}

// What is not known is not in order, on either page.
func TestSettingsThatAreNotKnown(t *testing.T) {
	p := newServerPanel(t)
	p.settings.Database, p.settings.DatabaseUnknown = nil, "MariaDB did not answer in time."
	page := p.wantAdvice("MariaDB", nil, nil)
	if wantText(t, "MariaDB", page, "the memory of MariaDB. MariaDB did not answer in time."); strings.Contains(page.text(), allInOrder) || strings.Count(page.text(), "did not answer in time") != 1 {
		t.Errorf("%s", page.text())
	}
	page = p.get("/")
	if wantText(t, "dashboard", page, "could not be checked", "the memory of MariaDB. MariaDB did not answer in time."); strings.Contains(page.text(), "is in order") {
		t.Errorf("%s", page.text())
	}
	p.settings = api.ServerSettings{SwapMB: -1, FreeMB: -1}
	if page := p.wantAdvice("nothing", nil, nil); strings.Contains(page.text(), allInOrder) {
		t.Errorf("%s", page.text())
	} else {
		wantText(t, "nothing", page, "Time zone Not known")
	}
	p.silent[api.OpServerSettings] = true
	page = p.wantAdvice("no answer", nil, nil)
	if wantText(t, "no answer", page, "could not be checked", "the settings of the server", "Time zone Not known"); strings.Contains(page.text(), allInOrder) {
		t.Errorf("%s", page.text())
	}
}

// Only the clock makes the dashboard yellow. The others can wait.
func TestAdviceOnTheDashboard(t *testing.T) {
	p := newServerPanel(t)
	if page := p.get("/"); strings.Contains(page.text(), "ecommendation") {
		t.Errorf("all is well: %s", page.text())
	}
	p.settings.SwapMB, p.settings.Database.PoolMB = 0, 128
	page := p.get("/")
	if wantText(t, "two", page, "2 recommendations", "Nothing needs you right now"); strings.Contains(page.body, "alert-warning") || strings.Contains(page.text(), "is in order") || !strings.Contains(page.body, `href="/server#advice-title"`) {
		t.Errorf("%s", page.text())
	}
	p.settings = goodSettings()
	p.settings.ClockSynced = false
	page = p.get("/")
	if wantText(t, "the clock", page, "The clock of this server is not synchronized", "Go to the server", "sudo simple-panel server clock"); !strings.Contains(page.body, "alert-warning") || strings.Contains(page.text(), "is in order") || strings.Contains(page.text(), "ecommendation") {
		t.Errorf("%s", page.text())
	}
	// It is once on the page of the server, in the card.
	page = p.wantAdvice("the clock", []string{"clock"}, nil)
	if n := strings.Count(page.body, "<summary>The clock of this server is not synchronized</summary>") + strings.Count(page.body, "status-orange") + strings.Count(page.body, "alert-"); n != 1 {
		t.Errorf("said %d times", n)
	}
	p.submit("/server/advice/hide", page.form("/server/advice/hide"))
	page = p.get("/")
	if wantText(t, "hidden", page, "Nothing needs you right now"); strings.Contains(page.body, "alert-warning") || strings.Contains(page.text(), "is in order") {
		t.Errorf("hidden: %s", page.text())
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
	p.notify.LastMail, p.notify.Failing, p.notify.Limited = p.time.Add(-time.Hour), "it says no", true
	page = p.get("/server").text()
	for _, part := range []string{"The last attempt did not succeed. The next one comes by itself.", "Last attempt it says no", "only urgent ones and the first about each site go out", "23 Dec 2026"} {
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
		if a.hiddenBy(before.State) || !a.hiddenBy(adviceAboutPeople(people, "").State) || len(a.State) > maxAdviceState {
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
	if a := adviceAboutPeople(people, "the program x is there"); strings.Contains(texts.InEnglish(a.Why), "Nothing is wrong") || !strings.Contains(texts.InEnglish(a.Why), "there: the program x is there. If this is all right for you, hide it.") || a.hiddenBy(adviceAboutPeople(people, "").State) {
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
	if len(warningsOn(home)) > 0 || !strings.Contains(home.body, `href="/server#advice-of-open-sites"`) {
		t.Errorf("the dashboard: %q", warningsOn(home))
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
	if page := p.get("/"); len(warningsOn(page)) > 0 || !strings.Contains(page.text(), "Everything that the panel checks is in order.") {
		t.Errorf("the dashboard warns: %q: %s", warningsOn(page), page.text())
	}
	if r := p.serverReport(); r.ExitCode() != 0 || len(r.Problems)+len(r.Unknown) > 0 {
		t.Errorf("the report: %q, %+v", problemsOf(r), r.Unknown)
	}
}
