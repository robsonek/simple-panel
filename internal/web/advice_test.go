package web

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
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
		want   string // key and state of each, and "!" if it has no commands
	}{
		{"all well", func(*api.ServerSettings) {}, ""},

		{"the clock is not set", func(s *api.ServerSettings) { s.ClockSynced = false }, "clock unsynchronized"},
		{"the clock is not known", func(s *api.ServerSettings) { s.ClockSynced, s.ClockKnown = false, false }, ""},

		{"no swap", swap(0, 20000), "swap make"},
		{"a little swap", swap(1, 20000), ""},
		{"swap is not known", swap(-1, 20000), ""},
		{"no swap, just enough space", swap(0, 6144), "swap make"},
		{"no swap, too little space", swap(0, 6143), "swap no-room!"},
		{"no swap, a full disk", swap(0, 0), "swap no-room!"},
		{"no swap, space not known", swap(0, -1), "swap unknown-room!"},
		{"swap, a full disk", swap(100, 0), ""},

		{"the data fits", pool(8000, 700, 700), ""},
		{"the data does not fit", pool(8000, 700, 701), "buffer-pool raise-896"},
		{"128 MB steps", pool(8000, 128, 820), "buffer-pool raise-1152"}, // 1025
		{"the end of a step", pool(8000, 128, 819), "buffer-pool raise-1024"},
		{"a little more data", pool(8000, 128, 818), "buffer-pool raise-1024"}, // the same advice
		{"no more than a quarter", pool(8000, 128, 50000), "buffer-pool raise-1920"},
		{"as much as was advised", pool(8000, 1920, 50000), ""}, // or the advice would never go
		{"a quarter", pool(8000, 2000, 50000), ""},
		{"more than a quarter", pool(8000, 2100, 50000), ""},
		{"a small server", pool(976, 128, 5000), ""}, // there is nothing to gain
		{"a server with 2 GB", pool(1976, 128, 5000), "buffer-pool raise-384"},
		{"a large server", pool(257000, 128, 40000), "buffer-pool raise-50048"},
		{"small data", pool(8000, 128, 129), "buffer-pool raise-256"},
		{"no data", pool(8000, 128, 0), ""},
		{"a pool below that of MariaDB", pool(8000, 64, 70), "buffer-pool raise-128"},

		{"60 % of the memory", pool(8000, 4800, 6000), ""},
		{"more than that", pool(8000, 4801, 6000), "buffer-pool lower-1920"},
		{"more than that, with little data", pool(8000, 4801, 10), "buffer-pool lower-128"},
		{"more than all", pool(1976, 8192, 100), "buffer-pool lower-128"},
		{"it cannot be less", pool(200, 128, 10), ""},

		{"the memory is not known", pool(0, 128, 5000), ""},
		{"MariaDB is not known", func(s *api.ServerSettings) { s.Database, s.DatabaseUnknown = nil, "x" }, ""},
		{"all at once", func(s *api.ServerSettings) {
			s.ClockSynced, s.SwapMB, s.Database.PoolMB = false, 0, 128
		}, "clock unsynchronized, swap make, buffer-pool raise-896"},
	} {
		s := goodSettings()
		tt.change(&s)
		var got []string
		for _, a := range adviceOf(s) {
			text := a.Key + " " + a.State
			if a.Commands == "" {
				text += "!"
			}
			got = append(got, text)
			if a.Title == "" || !strings.HasSuffix(a.Why, ".") {
				t.Errorf("%s: %+v", tt.name, a)
			}
			if adviceTopics[a.Key] == "" {
				t.Errorf("%s: nobody can hide the advice about %s", tt.name, a.Key)
			}
			if out, err := exec.Command("/bin/sh", "-n", "-c", a.Commands).CombinedOutput(); err != nil {
				t.Errorf("%s: %v: %s", tt.name, err, out)
			}
		}
		if text := strings.Join(got, ", "); text != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, text, tt.want)
		}
	}
}

// Whoever follows the advice about MariaDB is not advised again, whatever the server is like.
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
					if !strings.Contains(a.Commands, "innodb_buffer_pool_size = "+size+"M\\n") {
						t.Fatalf("%d MB: %s", s.Database.PoolMB, a.Commands)
					}
					if again := adviceOf(s); len(again) > 0 {
						t.Fatalf("memory %d, data %d, pool %d: first %q, and then %q", memory, data, pool, a.State, again[0].State)
					}
				}
			}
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
		{func(s *api.ServerSettings) { s.SwapMB = -1 }, "the swap"},
		{func(s *api.ServerSettings) { s.FreeMB = -1 }, ""}, // nobody needs it then
		{func(s *api.ServerSettings) { s.SwapMB, s.FreeMB = 0, -1 }, "how much of the disk with / is free"},
		{func(s *api.ServerSettings) { s.MemoryMB = 0 }, "how much memory the server has"},
		{func(s *api.ServerSettings) { s.Database, s.DatabaseUnknown = nil, "MariaDB did not answer in time." }, "the memory of MariaDB (MariaDB did not answer in time.)"},
		{func(s *api.ServerSettings) { s.Database = nil }, "the memory of MariaDB"},
		{func(s *api.ServerSettings) { *s = api.ServerSettings{SwapMB: -1, FreeMB: -1} }, "whether the clock is right, the swap, how much memory the server has, the memory of MariaDB"},
	} {
		s := goodSettings()
		tt.change(&s)
		var got []string
		for _, u := range unknownSettings(s) {
			text := strings.Join(u.What, ", ")
			if u.Reason != inAgentLog {
				text += " (" + u.Reason + ")"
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

const allInOrder = "The settings that the panel checks are in order."

func TestAdviceIsOnTheServerPage(t *testing.T) {
	p := newServerPanel(t)
	page := p.wantAdvice("all is well", nil, nil)
	wantText(t, "all is well", page, "Recommendations", allInOrder, "Time zone Europe/Warsaw", "sudo timedatectl set-timezone Area/City && sudo systemctl restart cron")

	p.settings.SwapMB, p.settings.Database.PoolMB = 0, 128
	page = p.wantAdvice("two", []string{"swap", "buffer-pool"}, nil)
	wantText(t, "two", page, "This server has no swap", "sudo mkswap --size 2G --file /swapfile", "innodb_buffer_pool_size = 896M", "gone for some seconds", "Copy the commands")
	for _, text := range []string{"set-ntp", allInOrder, "hidden"} {
		if strings.Contains(page.text(), text) {
			t.Errorf("the page also has %q", text)
		}
	}
	for _, id := range []string{"commands-swap", "commands-buffer-pool"} {
		if !strings.Contains(page.body, `data-copy="`+id+`"`) || !strings.Contains(page.body, `id="`+id+`"`) {
			t.Errorf("nothing copies %s", id)
		}
	}

	p.settings.FreeMB = 3000
	wantText(t, "too little space", p.wantAdvice("too little space", []string{"swap", "buffer-pool"}, nil), "has only 2.9 GB left")
	if page := p.get("/server"); strings.Contains(page.text(), "mkswap") || strings.Contains(page.body, "commands-swap") {
		t.Error("commands that would fill the disk")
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
	if wantText(t, "nothing else", page, "The other settings that the panel checks are in order."); strings.Contains(page.text(), allInOrder) {
		t.Error("the hidden one is not in order")
	}
	p.settings.Database.DataMB += 500
	p.wantAdvice("another advice", []string{"buffer-pool"}, nil)
	p.settings.Database.DataMB -= 500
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

// What is not known is not in order, on either page.
func TestSettingsThatAreNotKnown(t *testing.T) {
	p := newServerPanel(t)
	p.settings.Database, p.settings.DatabaseUnknown = nil, "MariaDB did not answer in time."
	page := p.wantAdvice("MariaDB", nil, nil)
	if wantText(t, "MariaDB", page, "the memory of MariaDB. MariaDB did not answer in time."); strings.Contains(page.text(), "in order") || strings.Count(page.text(), "did not answer in time") != 1 {
		t.Errorf("%s", page.text())
	}
	page = p.get("/")
	if wantText(t, "dashboard", page, "could not be checked", "the memory of MariaDB. MariaDB did not answer in time."); strings.Contains(page.text(), "is in order") {
		t.Errorf("%s", page.text())
	}
	p.settings = api.ServerSettings{SwapMB: -1, FreeMB: -1}
	if page := p.wantAdvice("nothing", nil, nil); strings.Contains(page.text(), "in order") {
		t.Errorf("%s", page.text())
	} else {
		wantText(t, "nothing", page, "Time zone Not known")
	}
	p.silent[api.OpServerSettings] = true
	page = p.wantAdvice("no answer", nil, nil)
	if wantText(t, "no answer", page, "could not be checked", "the settings of the server", "Time zone Not known"); strings.Contains(page.text(), "in order") {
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
	if wantText(t, "the clock", page, "The clock of this server is not synchronized", "Go to the server"); !strings.Contains(page.body, "alert-warning") || strings.Contains(page.text(), "is in order") || strings.Contains(page.text(), "ecommendation") {
		t.Errorf("%s", page.text())
	}
	// It is once on the page of the server, in the card.
	page = p.wantAdvice("the clock", []string{"clock"}, nil)
	if n := strings.Count(page.body, "<strong class=\"entry-title\">The clock of this server is not synchronized</strong>") + strings.Count(page.body, "alert-warning"); n != 1 {
		t.Errorf("said %d times", n)
	}
	p.submit("/server/advice/hide", page.form("/server/advice/hide"))
	if page := p.get("/"); strings.Contains(page.body, "alert-warning") {
		t.Errorf("hidden: %s", page.text())
	}
}
