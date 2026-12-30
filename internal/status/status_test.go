package status

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func full() Report {
	at := time.Date(2026, 12, 26, 22, 10, 0, 0, time.UTC)
	before := func(hours int) *time.Time { return new(at.Add(-time.Duration(hours) * time.Hour)) }
	return Report{
		About: AboutServer, Time: at,
		Problems: []Problem{
			{Key: "certificate-expired", Level: Danger, Site: "shop.test", Title: "The certificate of shop.test has expired", Text: "Browsers warn everybody who opens it."},
			{Key: "clock", Level: Warning, Title: "The clock of this server is not synchronized", Text: "Once it is wrong, nobody can sign in.\nRun on the server:", Command: "sudo simple-panel setup"},
			{Key: "backup-no-remote", Level: Warning, Title: "The backups are only on this server", Hidden: true},
		},
		Unknown: []Missing{{Site: "blog.test", What: "the programs of blog.test", Reason: "The server did not answer in time.", Keys: []string{"program-broken", "program-stopped"}}},
		Server: &Server{
			Panel: "0.4.0", Address: "https://panel.test", Web: Running, Agent: Running, Started: before(100), CPUs: new(2), Load: []float64{0.42, 0.5, 0.6}, MemoryBytes: new(int64(4 << 30)), MemoryFree: new(int64(3 << 30)),
			Disks: []Disk{{"/", 40 << 30, 100 << 30, 41, new(uint64(300_000)), new(uint64(6_500_000))}}, Services: []Service{{"nginx", "running"}, {"mariadb", "running"}}, Updates: &Updates{Pending: new(3), Security: new(1), Looked: before(2)}, RebootNeeded: new(true),
			Backups:         &Backups{Next: new(at.Add(4 * time.Hour)), Places: []Place{{"local", before(20), false}, {"remote", nil, true}}},
			Versions:        map[string]string{"nginx": "1.28.0", "debian": "13.2", "php8.4": "8.4.15"},
			Recommendations: []Problem{{Key: "ssh-passwords", Title: "SSH accepts passwords", Command: "sudo simple-panel ssh confirm"}, {Key: "open-sites", Names: []string{"blog.test"}, Title: "1 site reaches everything", Text: "Close it on its tab Network."}},
		},
		Sites: []Site{
			{Domain: "blog.test", Kind: "static", State: "disabled", MemoryBytes: new(int64(0)), Redis: []Redis{}, CronJobs: []CronJob{}, Network: &Network{Certain: true}, Backups: []Place{{Name: "local"}}},
			{
				Domain: "shop.test", Kind: "php", State: "active", PHP: &PHP{"8.4", new("running"), 256, 64, 60, 3000, 5}, MemoryBytes: new(int64(120 << 20)), MemoryLimitBytes: new(int64(3 << 30)), Tasks: new(int64(14)), TasksLimit: new(int64(1024)),
				Programs: []Program{{"mailer", "paused", before(1), nil, 0}, {"queue", "running", before(3), new(int64(40 << 20)), 2}},
				Redis:    []Redis{{"main", "running", new(int64(10 << 20)), new(int64(256 << 20)), true}},
				CronJobs: []CronJob{{ID: 7, Schedule: "*/5 * * * *", Enabled: true, Result: CronFailed, Started: before(1), Ended: before(1), ExitCode: new(3), Certain: true}, {ID: 9, Schedule: "@daily", Result: CronNever, Certain: true},
					{ID: 10, Schedule: "@daily", Enabled: true, Result: CronSucceeded, Started: before(90)}, {ID: 11, Schedule: "@daily", Enabled: true, Result: CronSucceeded, Started: before(9), Certain: true}},
				Network:     &Network{true, []string{"port 25 of this server", "10.0.0.5 port 5432"}, true},
				Certificate: &Certificate{before(1), true}, Backups: []Place{{"local", before(20), false}, {"remote", nil, true}}, BackupBytes: new(int64(5 << 20)), Disk: &SiteDisk{at.Add(-2 * time.Hour), 17 << 20, true, 6 << 20, 8 << 20, 1 << 20, 2 << 20}, Differences: []string{"php.log is missing"},
			},
		},
	}
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want, err := os.ReadFile(path); err != nil || got != string(want) {
		t.Errorf("%s differs, %v (go test ./internal/status -update rewrites it):\n%s", path, err, got)
	}
}

// The names in the JSON are what other programs rely on.
func TestGolden(t *testing.T) {
	server := full()
	server.Finish()
	site := full()
	site.About, site.Server, site.Sites, site.Problems = "shop.test", nil, site.Sites[1:], site.Problems[:1]
	site.Finish()
	for name, r := range map[string]Report{"server": server, "site": site, "nothing": Nothing("shop.test", "There was no answer.", server.Time)} {
		var text strings.Builder
		r.Print(&text)
		golden(t, name+".txt", text.String())
		data, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		golden(t, name+".json", string(data)+"\n")
	}
}

func TestExitCodes(t *testing.T) {
	problem, missing := []Problem{{Key: "clock"}}, []Missing{{What: "x"}}
	hidden := []Problem{{Key: "x", Hidden: true}}
	for _, tt := range []struct {
		r      Report
		status string
		code   int
	}{
		{Report{Server: &Server{}}, OK, 0},
		{Report{Sites: []Site{{}}}, OK, 0},
		{Report{Server: &Server{}, Problems: problem}, Attention, 1},
		{Report{Server: &Server{}, Problems: hidden}, OK, 0},
		{Report{Server: &Server{}, Problems: hidden, Unknown: missing}, Unknown, 2},
		{Report{Server: &Server{}, Problems: append(hidden, problem...)}, Attention, 1},
		{Report{Server: &Server{}, Unknown: missing}, Unknown, 2},
		{Report{Sites: []Site{{}}, Unknown: missing}, Unknown, 2},
		{Report{Server: &Server{}, Problems: problem, Unknown: missing}, Attention, 1},
		{Report{Sites: []Site{{}}, Status: OK, Problems: problem}, Attention, 1}, // whoever has written it
		{Report{Sites: []Site{{}}, Status: OK, Unknown: missing}, Unknown, 2},
		// Without anything about the server or a site. A problem can be known nevertheless.
		{Report{}, Unknown, 2},
		{Nothing(AboutServer, "x", time.Now()), Unknown, 2},
		{Report{Status: OK, Unknown: missing}, Unknown, 2},
		{Report{Problems: problem, Unknown: missing}, Attention, 1},
	} {
		tt.r.Finish()
		if tt.r.Status != tt.status || tt.r.ExitCode() != tt.code || tt.r.Version != Version || tt.r.Problems == nil || tt.r.Unknown == nil || tt.r.Sites == nil {
			t.Errorf("%+v: exit code %d, want %s %d", tt.r, tt.r.ExitCode(), tt.status, tt.code)
		}
	}
	if (Report{}).ExitCode() != 2 {
		t.Error("a report that nobody has finished says that all is well")
	}
}

// Of a site that is not there, nothing is said but that and what backups there are.
func TestAMissingSiteInWords(t *testing.T) {
	at := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		site Site
		want string
	}{
		{Site{Kind: "static", State: SiteMissing}, "static, not on the server any more, backups not known"},
		{Site{Kind: "static", State: SiteMissing, Backups: []Place{{Name: "local"}}}, "static, not on the server any more, no backup"},
		{Site{Kind: "php", PHP: &PHP{Version: "8.4"}, State: SiteMissing, Backups: []Place{{Name: "local", LastSuccess: &at}}}, "PHP 8.4, not on the server any more, last backup 26 Dec 2026, 02:00 UTC"},
	} {
		if got := tt.site.brief(); got != tt.want {
			t.Errorf("%q, want %q", got, tt.want)
		}
		var text strings.Builder
		if tt.site.print(&text); strings.Contains(text.String(), "Memory") || strings.Contains(text.String(), "Cron jobs") || !strings.Contains(text.String(), "Backups") {
			t.Errorf("%s", text.String())
		}
	}
}

func TestUpdatesInWords(t *testing.T) {
	at := time.Now()
	for want, u := range map[string]*Updates{
		"not known":                             nil,
		"the server has not looked for any yet": {},
		"0 pending":                             {Looked: &at, Pending: new(0), Security: new(0)},
		"2 pending, 1 of them for the security of Debian": {Looked: &at, Pending: new(2), Security: new(1)},
	} {
		if got := (Server{Updates: u, RebootNeeded: new(false)}).updates(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if got := (Server{Updates: &Updates{Looked: &at}, RebootNeeded: new(false)}).updates(); got != "not known" {
		t.Errorf("looked, and nothing is known: %q", got)
	}
}

// A site has chosen parts of the texts, and an administrator reads them at a terminal.
func TestTextsAreHarmless(t *testing.T) {
	const bad = "a\x1b[2J\u009b31m\u202eb\tc\r\n\nThe site\n  State  active"
	const line = "a[2J31mb c The site State active"
	r := Report{Problems: []Problem{{Title: bad, Text: bad, Command: bad, Names: []string{bad}}}, Unknown: []Missing{{What: bad, Reason: bad}}, Server: &Server{Versions: map[string]string{bad: bad}, Recommendations: []Problem{{Title: bad}}},
		Sites: []Site{{Domain: bad, Differences: []string{bad}, Programs: []Program{{Name: bad}}}}}
	r.Finish()
	if p := r.Problems[0]; p.Title != line || p.Text != line || p.Command != line || p.Names[0] != line || r.Unknown[0].Reason != line || r.Sites[0].Differences[0] != line || r.Sites[0].Programs[0].Name != line || r.Server.Versions[line] != line {
		t.Errorf("%+v", r)
	}
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), `\n`) || strings.Contains(string(data), `\u00`) {
		t.Errorf("%v %s", err, data)
	}
	var text strings.Builder
	r.Print(&text)
	r.Server = nil
	r.Print(&text)
	if found := regexp.MustCompile(`[^\n\x20-\x7e]`).FindString(text.String()); found != "" {
		t.Errorf("the text has %q: %q", found, text.String())
	}
	for one := range strings.Lines(text.String()) {
		if strings.HasPrefix(strings.TrimSpace(one), "State  active") || strings.Contains(one, "The site") && !strings.Contains(one, line) && strings.TrimSpace(one) != "The site" {
			t.Errorf("a site has written the line %q", one)
		}
	}
}

// The text is harmless by itself, also if somebody prints a report that nobody has finished.
func TestAnUnfinishedReportIsHarmless(t *testing.T) {
	var text strings.Builder
	(Report{About: "a\x1b[2J", Problems: []Problem{{Title: "b\u009b31m"}}}).Print(&text)
	if found := regexp.MustCompile(`[^\n\x20-\x7e]`).FindString(text.String()); found != "" {
		t.Errorf("the text has %q: %q", found, text.String())
	}
}

func TestKeysAreShortAndStable(t *testing.T) {
	for key, means := range Keys {
		if !regexp.MustCompile(`^[a-z]+(-[a-z]+)*$`).MatchString(key) || len(key) > 25 || means == "" {
			t.Errorf("%q: %q", key, means)
		}
	}
}

// The documentation has every key, so that nobody has to read the program.
func TestTheDocumentationHasEveryKey(t *testing.T) {
	page, err := os.ReadFile("../../docs/status.md")
	if err != nil {
		t.Fatal(err)
	}
	_, list, _ := strings.Cut(string(page), "\n## Keys of problems\n")
	documented := map[string]string{}
	for _, row := range regexp.MustCompile("(?m)^\\| `([a-z-]+)` \\| (.+) \\|$").FindAllStringSubmatch(list, -1) {
		documented[row[1]] = row[2]
	}
	for key, means := range Keys {
		if want := strings.ToUpper(means[:1]) + means[1:]; documented[key] != want {
			t.Errorf("%s: %q, want %q", key, documented[key], want)
		}
	}
	for key := range documented {
		if Keys[key] == "" {
			t.Errorf("there is no key %s", key)
		}
	}
}

func TestTheNetworkInWords(t *testing.T) {
	one := []string{"port 25 of this server"}
	for want, network := range map[string]*Network{
		"not known":                           nil,
		"open":                                {Certain: true},
		"open by its settings":                {},
		"closed":                              {Closed: true, Certain: true},
		"closed, 1 exception":                 {Closed: true, Certain: true, Exceptions: one},
		"closed, 2 exceptions":                {Closed: true, Certain: true, Exceptions: append(one, "10.0.0.5")},
		"closed by its settings, 1 exception": {Closed: true, Exceptions: one},
	} {
		if got := network.text(); got != want {
			t.Errorf("%+v is %q, want %q", network, got, want)
		}
	}
}
