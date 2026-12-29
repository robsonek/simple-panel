package web

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// calmSite is a panel with a site that has something for each of its tabs, and about which the agent says nothing bad.
type calmSite struct {
	*fullSitePanel
	tls         api.TLSState
	bases       api.DBList
	keys        api.SSHKeysStatus
	network     api.SiteNetwork
	uses        api.DiskUsage
	silence     map[string]error // instead of the answer
	otherAccess bool             // the server has another setting for the tab Access
}

func newCalmSite(t *testing.T) *calmSite {
	t.Helper()
	p := &calmSite{fullSitePanel: newFullSitePanel(t), silence: map[string]error{}}
	d := p.site.Spec.Domain
	names := []api.TLSName{}
	for _, name := range namesOfSite(p.site.Spec) {
		names = append(names, api.TLSName{Name: name, Covered: true})
	}
	p.tls = api.TLSState{Mode: api.TLSLetsEncrypt, Names: names, Redirect: true, Checked: p.time, Certificate: &api.Certificate{Source: api.TLSLetsEncrypt, NotBefore: p.time.Add(-10 * day), NotAfter: p.time.Add(80 * day)}}
	p.bases = api.DBList{Databases: []api.Database{{Name: dbName("shop"), User: dbName("shop"), ID: "id-shop", Size: 5 << 20}}}
	key := numberedKey(t, 0)
	if _, err := p.Store.AddSSHKey(t.Context(), p.site.ID, 0, key, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	p.keys = api.SSHKeysStatus{Keys: []api.PresentKey{{ID: key.Key.Fingerprint(), Name: key.Name}}}
	p.network = api.SiteNetwork{Rules: api.NetworkRulesLoaded, Network: api.NetworkSpec{Closed: true}, Since: p.time.Add(-time.Hour)}
	p.uses = api.DiskUsage{Sites: []api.SiteUse{{Domain: d, Last: &api.SiteCount{Time: p.time.Add(-time.Hour), Files: api.Amount{Bytes: 3 << 30, Files: 1200}}}}}
	p.cron.Jobs[0].Schedule = "*/5 * * * *"
	list, err := p.Store.CronJobs(t.Context(), p.site.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.cron.Jobs[0].Schedule, p.cron.Jobs[0].Looked = list.Jobs[0].Schedule.String(), true
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if err := p.silence[op]; err != nil {
			return nil, err
		}
		var ref api.SiteRef
		if json.Unmarshal(req, &ref) == nil && ref.Domain != d && op != api.OpSiteNetwork && op != api.OpDiskUsage && op != api.OpSiteList {
			return before(op, req, progress)
		}
		switch op {
		case api.OpSiteList:
			if list := p.siteList(req); p.otherAccess && len(list.Sites) > 0 {
				list.Sites[0].Spec.Access.HTTP3 = !list.Sites[0].Spec.Access.HTTP3
				return list, nil
			}
		case api.OpTLSStatus:
			return p.tls, nil
		case api.OpDBList:
			return p.bases, nil
		case api.OpSSHKeysStatus:
			return p.keys, nil
		case api.OpSiteNetwork:
			return p.network, nil
		case api.OpDiskUsage:
			return p.uses, nil
		}
		return before(op, req, progress)
	})
	return p
}

// inPlace has the agent say something about the rules of the network.
func (p *calmSite) inPlace(rules, problem string) {
	p.network.Rules, p.network.Problem = rules, problem
}

// troublesOfTabs are what can be wrong on the tabs, each with the tab that shows it. The causes of TestNoKeyOfASiteIsLostWithIt
// come on top.
func troublesOfTabs() map[string]func(p *calmSite) {
	place := func(change func(p *calmSite, place *api.BackupPlace)) func(p *calmSite) {
		return func(p *calmSite) { change(p, &p.backups.Places[0]) }
	}
	all := map[string]func(p *calmSite){
		"certificate, over": func(p *calmSite) { p.tls.Certificate.NotAfter = p.time.Add(-time.Hour) },
		"certificate, late": func(p *calmSite) {
			p.tls.Certificate.NotBefore, p.tls.Certificate.NotAfter = p.time.Add(-70*day), p.time.Add(20*day)
		},
		"certificate, order":     func(p *calmSite) { p.tls.Error = "no" },
		"certificate, name":      func(p *calmSite) { p.tls.Names[1].Covered, p.tls.Names[1].Problem = false, "x" },
		"certificate, none":      func(p *calmSite) { p.tls.Certificate = nil },
		"certificate, not told":  func(p *calmSite) { p.tls = api.TLSState{} },
		"certificate, foreign":   func(p *calmSite) { p.tls.Foreign = true },
		"certificate, unstored":  func(p *calmSite) { p.tls.Mode, p.tls.Certificate.Source = api.TLSCustom, api.TLSCustom },
		"certificate, stalled":   func(p *calmSite) { p.tls.Names[1].Covered, p.tls.Checked = false, p.time.Add(-5*time.Hour) },
		"PHP, down":              func(p *calmSite) { p.services.Services[4].State = api.ServiceFailed },
		"PHP, not told":          func(p *calmSite) { p.services.Services = nil },
		"PHP, over":              func(p *calmSite) { p.time = time.Date(2029, 1, 2, 0, 0, 0, 0, time.UTC); p.signIn() },
		"changed by hand":        func(p *calmSite) { p.state.Drift, p.state.ByHand = []string{"/etc/x was changed"}, []string{"/etc/x"} },
		"changed":                func(p *calmSite) { p.state.Drift = []string{"php.log is missing"} },
		"needs somebody":         func(p *calmSite) { p.state.Attention = "x" },
		"databases, silent":      func(p *calmSite) { p.bases.Silent = true },
		"databases, missing":     func(p *calmSite) { p.bases.Databases[0].Missing = true },
		"databases, unfinished":  func(p *calmSite) { p.bases.Databases[0].Unfinished = true },
		"redis, missing":         func(p *calmSite) { p.redis = nil },
		"redis, other":           func(p *calmSite) { p.redis[0].MemoryMB, p.redis[0].LimitBytes = 64, 64<<20 },
		"redis, only there":      func(p *calmSite) { p.redis = append(p.redis, running(secondRedis, 64, false, 1)) },
		"cron, stopped":          func(p *calmSite) { p.cron.Problem = "cron does not run" },
		"cron, failed":           func(p *calmSite) { p.cron.Jobs[0].Last.ExitCode = 3 },
		"cron, no result":        func(p *calmSite) { p.cron.Jobs[0].Last.End = time.Time{} },
		"cron, problem of a job": func(p *calmSite) { p.cron.Jobs[0].Problem = "x" },
		"cron, missed":           func(p *calmSite) { p.cron.Jobs[0].Missed = p.time.Add(-10 * time.Minute) },
		"cron, not looked":       func(p *calmSite) { p.cron.Jobs[0].Looked = false },
		"cron, due before":       func(p *calmSite) { p.cron.Jobs[0].Before = p.time.Add(-10 * time.Minute) },
		"cron, left out":         func(p *calmSite) { p.cron.Jobs[0].Skipped = p.time },
		"cron, changed":          func(p *calmSite) { p.cron.Drift = []string{"/etc/cron.d/x was changed"} },
		"cron, shared":           func(p *calmSite) { p.cron.Shared = []string{"/etc/y was changed"} },
		"cron, missing":          func(p *calmSite) { p.cron.Jobs = nil },
		"cron, only there": func(p *calmSite) {
			p.cron.Jobs = append(p.cron.Jobs, api.CronJobStatus{ID: 99, Schedule: "1 1 * * *", Command: "x", Enabled: true})
		},
		"cron, off there":           func(p *calmSite) { p.cron.SiteEnabled = new(false) },
		"programs, broken":          func(p *calmSite) { p.programs[0].State = api.ProgramBroken },
		"programs, stopped":         func(p *calmSite) { p.programs[0].State = api.ProgramOff },
		"programs, paused":          func(p *calmSite) { p.programs[0].State = api.ProgramPaused },
		"programs, pause not known": func(p *calmSite) { p.programs[0].PauseUnknown = true },
		"programs, unfinished":      func(p *calmSite) { p.programs[0].Unfinished = true },
		"programs, missing":         func(p *calmSite) { p.programs = nil },
		"programs, only there": func(p *calmSite) {
			p.programs = append(p.programs, api.ProgramStatus{Program: api.Program{Name: programName("bot"), Command: "x", StopMinutes: 1, Enabled: true}, State: api.ProgramRuns, Since: p.time.Add(-day)})
		},
		"programs, crashed": func(p *calmSite) {
			p.programs[0].Crashes, p.programs[0].LastEnd = 2, &api.ProgramEnd{At: p.time, ExitCode: 1}
		},
		"SSH, problem":          func(p *calmSite) { p.keys.Problem = "nobody can log in" },
		"SSH, missing":          func(p *calmSite) { p.keys.Keys = nil },
		"SSH, only there":       func(p *calmSite) { p.keys.Keys = append(p.keys.Keys, api.PresentKey{ID: "SHA256:x", Name: "robot"}) },
		"network, open":         func(p *calmSite) { p.network.Network.Closed = false },
		"network, no rules":     func(p *calmSite) { p.inPlace(api.NetworkRulesMissing, "x") },
		"network, not certain":  func(p *calmSite) { p.inPlace(api.NetworkRulesUnknown, "x") },
		"network, not known":    func(p *calmSite) { p.inPlace(api.NetworkRulesUnknown, "") },
		"network, with trouble": func(p *calmSite) { p.network.Problem = "x" },
		"backups, none":         func(p *calmSite) { p.backups.Ready = false },
		"backups, no timer":     func(p *calmSite) { p.backups.Next = time.Time{} },
		"backups, next unknown": func(p *calmSite) { p.backups.NextUnknown = true },
		"backups, damaged":      place(func(_ *calmSite, place *api.BackupPlace) { place.CheckError = "x" }),
		"backups, cut off":      place(func(p *calmSite, place *api.BackupPlace) { place.CutOff = p.time.Add(-time.Hour) }),
		"backups, failed":       func(p *calmSite) { p.place.Error = "x" },
		"backups, old":          func(p *calmSite) { p.place.LastSuccess = p.time.Add(-100 * time.Hour) },
		"backups, whole place":  place(func(_ *calmSite, place *api.BackupPlace) { place.Own = &api.PlaceItself{Error: "x", Whole: true} }),
		"backups, no retention": place(func(_ *calmSite, place *api.BackupPlace) { place.AsksRetention = true }),
	}
	for op, tab := range map[string]string{api.OpTLSStatus: "certificate", api.OpServiceList: "PHP", api.OpDBList: "databases", api.OpRedisStatus: "redis", api.OpCronStatus: "cron",
		api.OpProgramsStatus: "programs", api.OpSSHKeysStatus: "SSH", api.OpSiteNetwork: "network", api.OpBackupList: "backups", api.OpSiteList: "settings", api.OpSiteStatus: "state"} {
		all[tab+", no answer"] = func(p *calmSite) { p.silence[op] = rpc.Failed("no", nil) }
	}
	for key, cause := range causes() {
		all["key "+key] = func(p *calmSite) {
			cause(p.fullSitePanel)
			if key == "site-missing" { // the two answers of the agent agree
				p.state = api.SiteState{}
			}
			if key == "php-old" {
				p.signIn()
			}
		}
	}
	return all
}

// shown is what a page or a row says that is not calm: how bad the worst is, and the words of each label that needs somebody.
type shown struct {
	worst  howBad
	labels []string
}

func shownIn(root *html.Node) (is shown) {
	for n := range root.Descendants() {
		class := strings.Fields(attr(n, "class"))
		has := func(name string) bool { return slices.Contains(class, name) }
		folded := false // a warning within a form that unfolds is about the form
		for above := n.Parent; above != nil; above = above.Parent {
			folded = folded || above.Data == "details"
		}
		switch {
		case folded:
		case has("status-red"), has("alert-danger"):
			is.worst = isBad
		case has("status-orange"), has("alert-warning"):
			is.worst = max(is.worst, isOdd)
		}
		if has("status") && (has("status-red") || has("status-orange")) {
			is.labels = append(is.labels, strings.TrimSpace(textBelow(n)))
		}
	}
	return is
}

func textBelow(n *html.Node) string {
	var words strings.Builder
	for child := range n.Descendants() {
		if child.Type == html.TextNode {
			words.WriteString(child.Data + " ")
		}
	}
	return spaces.ReplaceAllString(words.String(), " ")
}

// onlyOnTheDashboard are the causes that no page of a site has: they are in answers of the agent about the whole server.
var onlyOnTheDashboard = []string{"key certificate-missing", "key certificate-expired", "key certificate-ends", "key certificate-not-real", "key service-old-program", "key ssh-sites"}

// tabsWithRows are what the page of each tab loads at once and afterwards.
var tabsWithRows = map[string][]string{"PHP": {"/php"}, "Certificate": {"/tls"}, "Access": {"/access?now=1"}, "Databases": {"/databases"}, "Redis": {"/redis"}, "Cron": {"/cron"},
	"Programs": {"/programs"}, "SSH": {"/ssh"}, "Network": {"/network?now=1"}, "Backups": {"/backups"}}

// wantNoCalmerRows compares each tab with its row on the overview.
func (p *calmSite) wantNoCalmerRows(state string) {
	p.t.Helper()
	overview := p.get(sitePath(p.site) + "/server")
	if overview.StatusCode != 200 {
		p.t.Fatalf("%s: %d", state, overview.StatusCode)
	}
	rows := map[string]*html.Node{}
	for n := range overview.nodes() {
		if n.Data == "li" {
			if tab, _, ok := strings.Cut(strings.TrimSpace(textBelow(n)), " "); ok {
				rows[tab] = n
			}
		}
	}
	if len(rows) == 0 { // it says that there is nothing to say, or that nothing is known
		if strings.Contains(overview.body, "status-green") {
			p.t.Errorf("%s: calm without a row: %s", state, overview.text())
		}
		return
	}
	worst := isCalm
	for tab, paths := range tabsWithRows {
		row := rows[tab]
		if row == nil {
			p.t.Errorf("%s: no row for %s", state, tab)
			continue
		}
		has := shownIn(row)
		worst = max(worst, has.worst)
		for _, path := range paths {
			// What stands on every page of the site is on the overview as well.
			_, tabOnly, _ := strings.Cut(p.get(sitePath(p.site)+path).body, `<nav class="tabs"`)
			content, err := html.Parse(strings.NewReader(tabOnly))
			if err != nil {
				p.t.Fatal(err)
			}
			for n := range content.Descendants() {
				if attr(n, "class") == "alert alert-danger" && strings.Contains(textBelow(n), "Show the job") {
					n.Attr = nil
				}
			}
			tabHas := shownIn(content)
			if tabHas.worst > has.worst {
				p.t.Errorf("%s: %s is calmer on the overview: %s", state, tab, textBelow(row))
			}
			for _, label := range tabHas.labels {
				if tab == "Certificate" && slices.Contains([]string{"Not possible yet", "Not in the certificate", "Not on the server yet", "Not possible now"}, label) {
					continue // of a name, which the state of the certificate has in another way
				}
				if !slices.Contains(has.labels, label) {
					p.t.Errorf("%s: the tab %s says %q, and the overview %s", state, tab, label, textBelow(row))
				}
			}
		}
	}
	if worst > isUnknown && strings.Contains(overview.body[:strings.Index(overview.body, "overview-rows")], "status-green") {
		p.t.Errorf("%s: in order, although a row says something else: %s", state, overview.text())
	}
}

func TestTheOverviewIsNeverCalmerThanATab(t *testing.T) {
	troubles := troublesOfTabs()
	p := newCalmSite(t)
	wantText(t, "all is well", p.get(sitePath(p.site)+"/server"), "In order The server matches the settings. PHP In force Certificate Valid Access Open to everybody Databases 1 database Redis Running : main Cron 1 cron job Programs Running : queue SSH 1 key Network Closed Backups Saved : On this server Saved : Remote Disk space 3.0 GB")
	p.wantNoCalmerRows("all is well")
	for name, cause := range troubles {
		p := newCalmSite(t)
		cause(p)
		p.wantNoCalmerRows(name)
		if text := p.get(sitePath(p.site) + "/server").text(); strings.HasPrefix(text, "In order The") && !slices.Contains(onlyOnTheDashboard, name) {
			t.Errorf("%s: in order: %s", name, text)
		}
	}
	// Two at a time, each with another one: what is worst must not hide the rest.
	names := slices.Sorted(maps.Keys(troubles))
	for i := 0; i < len(names); i += 3 {
		name, other := names[i], names[(i+len(names)/2)%len(names)]
		p := newCalmSite(t)
		func() {
			defer func() { _ = recover() }() // the first one can have taken away what the other one changes
			troubles[name](p)
			troubles[other](p)
		}()
		p.wantNoCalmerRows(name + " and " + other)
	}
}

// Every tab but Settings and Logs has a row, so a new one is not forgotten.
func TestEveryTabHasARow(t *testing.T) {
	p := newCalmSite(t)
	for _, tab := range siteTabs {
		label := map[string]string{"": "", "/settings": "", "/logs": ""}
		if _, without := label[tab.Path]; without {
			continue
		}
		found := false
		for n := range p.get(sitePath(p.site) + "/server").nodes() {
			found = found || n.Data == "a" && attr(n, "href") == sitePath(p.site)+tab.Path
		}
		if !found {
			t.Errorf("no row leads to %s", tab.Path)
		}
	}
	static := p.activeSite("static.example", "kind", "static")
	for _, tab := range []string{"PHP", "Redis", "Programs"} {
		if row := p.overviewRow(static, tab); row != "" {
			t.Errorf("a site without PHP has a row for %s: %s", tab, row)
		}
	}
}

// "In order" goes away with whatever the agent says about a site that is not as usual. A new field says here what it does.
func TestInOrderIsOnlyWithoutADoubt(t *testing.T) {
	doubts := map[string]struct {
		change func(state *api.SiteState)
		says   string
	}{
		"Exists":    {func(s *api.SiteState) { s.Exists = false }, "Missing The site does not exist on the server."},
		"Busy":      {func(s *api.SiteState) { s.Busy = true }, "Working The site is being changed right now."},
		"Deleting":  {func(s *api.SiteState) { s.Deleting = true; s.Attention = "The deletion was cut off." }, "Needs attention The deletion was cut off."},
		"Drift":     {func(s *api.SiteState) { s.Drift = []string{"<b>x</b> was changed"} }, "Changed This is no longer as the panel left it: <b>x</b> was changed"},
		"OfServer":  {nil, ""}, // is among Drift or Warnings
		"ByHand":    {func(s *api.SiteState) { s.ByHand, s.Drift = []string{"/x"}, []string{"/x was changed"} }, "What somebody has changed by hand is lost, and no copy of it is kept."},
		"Applied":   {func(s *api.SiteState) { s.Applied = "other" }, "Changed The server has other settings for this site than the panel"},
		"Attention": {func(s *api.SiteState) { s.Attention = "Look at <it>." }, "Needs attention Look at <it>."},
		"Empty":     {func(s *api.SiteState) { s.Empty = true }, "The site has no files yet, so visitors get an error."},
		"Warnings":  {func(s *api.SiteState) { s.Warnings = []string{"The target is <loose>."} }, "In order, with a warning The server matches the settings. The target is <loose>."},
	}
	for field := range reflect.TypeFor[api.SiteState]().Fields() {
		doubt, ok := doubts[field.Name]
		if !ok {
			t.Errorf("what does the overview say if %s is bad?", field.Name)
		}
		if doubt.change == nil {
			continue
		}
		p := newCalmSite(t)
		doubt.change(&p.state)
		page := p.get(sitePath(p.site) + "/server")
		wantText(t, field.Name, page, doubt.says)
		if strings.HasPrefix(page.text(), "In order The") && field.Name != "Empty" {
			t.Errorf("%s: %s", field.Name, page.text())
		}
	}
}

// The word on top says how bad the worst of the rows is, and the sentences name each of them.
func TestTheWordOnTopOfTheOverview(t *testing.T) {
	late := func(p *calmSite) { p.tls.Certificate.NotAfter = p.time.Add(day) }
	broken := func(p *calmSite) { p.programs[0].State = api.ProgramBroken }
	silent := func(p *calmSite) { p.silence[api.OpDBList] = rpc.Failed("no", nil) }
	starting := func(p *calmSite) { p.redis[0].State = api.ServiceStarting }
	disabled := func(p *calmSite) {
		site := p.latest(p.site.ID)
		if _, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
		p.state.Applied, p.cron.SiteEnabled, p.programs[0].State = p.latest(p.site.ID).Spec.Fingerprint(), new(false), api.ProgramOff
		p.services.Services[4].State = api.ServiceOff
	}
	for name, tt := range map[string]struct {
		changes []func(p *calmSite)
		want    string
	}{
		"odd":             {[]func(p *calmSite){late}, "Needs a look The server matches the settings. Look at: Certificate. PHP"},
		"broken":          {[]func(p *calmSite){broken}, "Something is wrong The server matches the settings. Look at: Programs. PHP"},
		"broken and odd":  {[]func(p *calmSite){late, broken}, "Something is wrong The server matches the settings. Look at: Certificate and Programs. PHP"},
		"not known":       {[]func(p *calmSite){silent}, "Not certain The server matches the settings. Not known: Databases. PHP"},
		"under way":       {[]func(p *calmSite){starting}, "Not all is ready yet The server matches the settings. Under way or still to come: Redis. PHP"},
		"odd, not known":  {[]func(p *calmSite){late, silent}, "Needs a look The server matches the settings. Look at: Certificate. Not known: Databases. PHP"},
		"changed as well": {[]func(p *calmSite){broken, func(p *calmSite) { p.state.Applied = "x" }}, "Changed The server has other settings"},
		// The keys go on although the site is off, and only that is no word about calm.
		"disabled": {[]func(p *calmSite){disabled}, "Needs a look The server matches the settings. Look at: SSH. PHP Turned off Certificate Valid Access Disabled The site is disabled, so visitors only see an error."},
		"disabled without a key": {[]func(p *calmSite){disabled, func(p *calmSite) {
			list, err := p.Store.SSHKeys(t.Context(), p.site.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Store.DeleteSSHKey(t.Context(), p.site.ID, list.Version(), list.Keys[0].ID, "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			p.finish(store.JobSucceeded, "")
			p.keys = api.SSHKeysStatus{Closed: true}
		}}, "Disabled The server matches the settings. PHP Turned off"},
	} {
		p := newCalmSite(t)
		for _, change := range tt.changes {
			change(p)
		}
		if page := p.get(sitePath(p.site) + "/server"); !strings.HasPrefix(page.text(), tt.want) {
			t.Errorf("%s: %s, want %s", name, page.text(), tt.want)
		}
	}
}

// All parts of the overview go by the same answers, and what several of them need is asked once.
func TestTheOverviewAsksOnce(t *testing.T) {
	p := newCalmSite(t)
	asked := map[string]int{}
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		p.mu.Lock()
		asked[op+string(req)]++
		p.mu.Unlock()
		return before(op, req, progress)
	})
	p.get(sitePath(p.site) + "/server")
	for question, n := range asked {
		if n > 1 && !strings.HasPrefix(question, api.OpServerStatus) { // the frame of a page asks that as well
			t.Errorf("%d times: %s", n, question)
		}
	}
	if len(asked) < 10 {
		t.Errorf("only %d questions", len(asked))
	}
}

// Without JavaScript nothing is loaded afterwards, so the page has a link to itself with everything.
func TestTheOverviewWithoutJavaScript(t *testing.T) {
	p := newCalmSite(t)
	page := p.get(sitePath(p.site))
	if !strings.Contains(page.body, `href="`+sitePath(p.site)+`?now=1"`) || !strings.Contains(page.body, `hx-get="`+sitePath(p.site)+`/server"`) || strings.Contains(page.text(), "In order") {
		t.Errorf("no way to the state: %s", page.body)
	}
	page = p.get(sitePath(p.site) + "?now=1")
	if wantText(t, "at once", page, "In order The server matches the settings.", "Backups Saved"); strings.Contains(page.body, `/server"`) && strings.Contains(page.body, `hx-trigger="load"`) {
		t.Error("it is loaded again")
	}
	p.applies()
	for _, path := range []string{"", "?now=1"} {
		if page := p.get(sitePath(p.site) + path); !strings.Contains(page.text(), "Checked again when the job has ended.") || strings.Contains(page.body, `hx-get="`+sitePath(p.site)+`/server"`) {
			t.Errorf("while a job runs: %s", page.text())
		}
	}
}

// A long list of names unfolds, and the first ones do not.
func TestTheAddressesOfASite(t *testing.T) {
	p := sitesPanel(t)
	few := p.activeSite("a.example", "aliases", "b.example c.example")
	many := p.activeSite("d.example", "aliases", "e.example f.example g.example h.example")
	if page := p.get(sitePath(few)); strings.Contains(page.text(), "more names") || !page.hasLink("https://c.example") || !page.hasLink("http://c.example") {
		t.Errorf("few: %s", page.text())
	}
	if page := p.get(sitePath(many)); !strings.Contains(page.text(), "5 more names") || !page.hasLink("https://d.example") || !page.hasLink("http://h.example") {
		t.Errorf("many: %s", page.text())
	}
}

// What the pages of sites say comes from the files, but for what the agent says and the titles of jobs.
func TestTheOverviewInAnotherLanguage(t *testing.T) {
	troubles := troublesOfTabs()
	troubles["nothing"] = func(*calmSite) {}
	troubles["no files"] = func(p *calmSite) { p.state.Empty = true }
	troubles["agent gone"] = func(p *calmSite) {
		p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.ErrNotConnected })
	}
	troubles["missing"] = func(p *calmSite) { p.state, p.broken["shop.example"] = api.SiteState{}, "gone" }
	troubles["missing, with a backup"] = func(p *calmSite) {
		p.state, p.broken["shop.example"] = api.SiteState{}, "gone"
		p.backups.Deleted = []api.DeletedSite{{Domain: p.site.Spec.Domain, Last: p.time.Add(-time.Hour)}}
	}
	troubles["missing, backups not known"] = func(p *calmSite) {
		p.state, p.broken["shop.example"], p.silence[api.OpBackupList] = api.SiteState{}, "gone", rpc.Failed("no", nil)
	}
	troubles["busy"] = func(p *calmSite) { p.state.Busy = true }
	troubles["not counted"] = func(p *calmSite) { p.uses.Sites[0].Last = nil }
	troubles["not to be counted"] = func(p *calmSite) { p.uses.Sites[0].Last, p.uses.Sites[0].Failed = nil, "x" }
	troubles["counted in part"] = func(p *calmSite) { p.uses.Sites[0].Failed = "x" }
	troubles["size not there"] = func(p *calmSite) { p.uses.Sites = nil }
	troubles["size not known"] = func(p *calmSite) { p.silence[api.OpDiskUsage] = rpc.Failed("no", nil) }
	troubles["refused"] = func(p *calmSite) {
		p.network.Refused.Here = []api.NetworkNote{{Port: new(must(ident.ParsePort("25"))), First: p.time}}
	}
	for _, status := range []store.JobStatus{store.JobRunning, store.JobFailed, store.JobInterrupted} {
		troubles["a job, "+string(status)] = func(p *calmSite) {
			if p.applies(); status != store.JobRunning {
				p.finish(status, "no")
			}
		}
		troubles["a deletion, "+string(status)] = func(p *calmSite) {
			if _, err := p.Store.DeleteSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), "x", 0, p.time); err != nil {
				t.Fatal(err)
			}
			if status != store.JobRunning {
				p.finish(status, "no")
			}
		}
	}
	english := anotherLanguage(t)
	for name, change := range troubles {
		p := newCalmSite(t)
		change(p)
		p.pages = loadPages(p.static, english)
		pages := map[string]response{"the page": siteContent(p.get(sitePath(p.site))), "what it loads": p.get(sitePath(p.site) + "/server")}
		for what, page := range pages {
			values := []string{"shop.example", "www.shop.example", p.site.Spec.User.String(), "curl https://x/?key=" + canary, canary, "https", "http", "UTC", "KB", "queue", "main", "second", "shop", "bot", "robot", "no", "No", "SHA",
				"php.log is missing", "/etc/x was changed", "/etc/y was changed", "/etc/cron.d/x was changed", "cron does not run", "Cron does not run", "The target is loose.", "Nobody can log in", "nobody can log in", "disk_full"}
			for _, key := range numberedKeys(t, 1) {
				values = append(values, key.Name)
			}
			if found := englishOn(page, values...); what != "the page" && page.StatusCode != 200 || len(found) > 0 {
				t.Errorf("%s, %s, in English: %q", name, what, found)
			}
		}
	}
}

func numberedKeys(t *testing.T, n int) (keys []api.SSHKey) {
	for i := range n {
		keys = append(keys, numberedKey(t, i))
	}
	return keys
}

// What a tab says without a label or a bar is in its row as well.
func TestTheRowsOfTheOverviewSayWhy(t *testing.T) {
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	queue := api.Program{Name: programName("worker"), Command: "php artisan queue:work", StopMinutes: 1, Enabled: true}
	for name, tt := range map[string]struct {
		change func(p *calmSite)
		tab    string
		says   []string
	}{
		"nobody has looked at the names": {func(p *calmSite) {
			p.time = p.time.Add(3 * time.Hour) // since the last job of the site
			p.signIn()
			p.tls.Names[1].Covered, p.tls.Checked = false, p.time.Add(-5*time.Hour)
		}, "Certificate",
			[]string{"Incomplete", "The panel should look every 15 minutes and order a certificate by itself, but has not for longer than that."}},
		"an order that has failed":      {func(p *calmSite) { p.tls.Error = "Let's Encrypt could not connect." }, "Certificate", []string{"Order failed The last order failed. Let's Encrypt could not connect.", "It is valid until"}},
		"somebody else's certificate":   {func(p *calmSite) { p.tls.Mode, p.tls.Certificate.Source = api.TLSCustom, api.TLSCustom }, "Certificate", []string{"The server uses your uploaded certificate."}},
		"other settings for the access": {func(p *calmSite) { p.otherAccess = true }, "Access", []string{"Open to everybody", "The server has other settings than the panel, and those of the server count. Different: HTTP/3."}},
		"Redis waits": {func(p *calmSite) {
			_, err := p.Store.AddRedis(t.Context(), p.site.ID, p.instances().Version(), api.RedisInstance{Name: secondRedis, MemoryMB: 64}, false, "x", 0, p.time)
			must(err)
		}, "Redis", []string{"The last change of the Redis of this site is being applied.", "Not on the server : second", "Running : main"}},
		"Redis has failed": {func(p *calmSite) {
			_, err := p.Store.AddRedis(t.Context(), p.site.ID, p.instances().Version(), api.RedisInstance{Name: secondRedis, MemoryMB: 64}, false, "Add it", 0, p.time)
			must(err)
			p.finish(store.JobFailed, "no")
		}, "Redis", []string{"Error: Add it: this job failed."}},
		"a program waits": {func(p *calmSite) {
			_, err := p.Store.AddProgram(t.Context(), p.site.ID, p.lists().Version(), queue, false, "x", 0, p.time)
			must(err)
		}, "Programs", []string{"The last change of the programs is being applied."}},
		"a program was cut off": {func(p *calmSite) {
			_, err := p.Store.AddProgram(t.Context(), p.site.ID, p.lists().Version(), queue, false, "Add it", 0, p.time)
			must(err)
			p.finish(store.JobInterrupted, "")
		}, "Programs", []string{"Error: Add it: this job was cut off."}},
		"a queue with two workers": {func(p *calmSite) {
			p.addCron("php artisan queue:work --stop-when-empty")
			p.finish(store.JobSucceeded, "")
			p.programs[0].Command = "php artisan queue:work"
		}, "Programs", []string{"This site also has a cron job that works on the queue."}},
		"a cron job waits": {func(p *calmSite) { p.addCron("true") }, "Cron", []string{"The last change of the cron jobs is not on the server yet.", "2 cron jobs"}},
		"a cron job has failed": {func(p *calmSite) {
			p.addCron("true")
			p.finish(store.JobFailed, "no")
		}, "Cron", []string{"Error: Add it: this job failed."}},
		"a cron job that may have been due": {func(p *calmSite) { p.cron.Jobs[0].Before = p.time.Add(-10 * time.Minute) }, "Cron",
			[]string{"Succeeded : curl https://x/?key=" + canary + " : It was due again at 23 Dec 2026, 09:51 UTC, and no run is recorded.", "1 cron job"}},
		"a cron job that has missed a start": {func(p *calmSite) { p.cron.Jobs[0].Missed = p.time.Add(-10 * time.Minute) }, "Cron", []string{"Due at 23 Dec 2026, 09:51 UTC, no run recorded : curl https://x/?key=" + canary}},
		"files of cron": {func(p *calmSite) {
			p.cron.Drift, p.cron.Shared = []string{"/etc/cron.d/<x> was changed"}, []string{"/etc/y is missing"}
		}, "Cron",
			[]string{"Error: This is not as the panel has left it, so a job may start at other times than the panel says, or not at all. Each change of a job writes it again. /etc/cron.d/<x> was changed", "Warning: The jobs need this, and it is not as the panel has left it, so they may not run. /etc/y is missing"}},
		"a key waits": {func(p *calmSite) {
			_, err := p.Store.AddSSHKey(t.Context(), p.site.ID, p.sshKeys().Version(), numberedKey(t, 1), "x", 0, p.time)
			must(err)
		}, "SSH", []string{"The SSH keys are being changed on the server.", "2 keys"}},
		"a key has failed": {func(p *calmSite) {
			_, err := p.Store.AddSSHKey(t.Context(), p.site.ID, p.sshKeys().Version(), numberedKey(t, 1), "Add it", 0, p.time)
			must(err)
			p.finish(store.JobFailed, "no")
		}, "SSH", []string{"Error: Add it: this job failed.", "Error: The server does not have all SSH keys that the panel lists.", "Not on the server : key 1"}},
		"rules that are gone":    {func(p *calmSite) { p.inPlace(api.NetworkRulesMissing, "somebody has removed <them>") }, "Network", []string{"Open for now The network should be closed, but the rules for that are missing.", "Somebody has removed <them>."}},
		"something of the rules": {func(p *calmSite) { p.network.Problem = "the unit is gone" }, "Network", []string{"Closed Warning: The unit is gone."}},
		"exceptions": {func(p *calmSite) {
			site := p.latest(p.site.ID)
			_, err := p.Store.UpdateSite(t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Network = closedExcept([]string{"25"}) }, "x", 0, p.time)
			must(err)
			p.finish(store.JobSucceeded, "")
			p.network.Network = closedExcept([]string{"25"})
		}, "Network", []string{"Closed With 1 exception."}},
		"a restore that has failed": {func(p *calmSite) {
			p.backups.LastRestore = &api.BackupRestored{Began: p.time.Add(-time.Hour), Ended: p.time, Error: "the disk is <full>"}
		}, "Backups", []string{"Failed The last restore began on 23 Dec 2026,", "the disk is <full>."}},
		"a restore that was cut off": {func(p *calmSite) { p.backups.LastRestore = &api.BackupRestored{Began: p.time.Add(-time.Hour)} }, "Backups", []string{"Cut off The last restore began on"}},
		"a backup that runs":         {func(p *calmSite) { p.backups.Running = true }, "Backups", []string{"A backup or a restore is running."}},
		"another site in the place": {func(p *calmSite) {
			p.backups.Places[0].Own = &api.PlaceItself{LastSuccess: p.time.Add(-time.Hour), Error: "x of another site"}
		}, "Backups",
			[]string{"The last backup of everything had another problem there: "}},
	} {
		p := newCalmSite(t)
		tt.change(p)
		if row := p.overviewRow(p.site, tt.tab); slices.ContainsFunc(tt.says, func(words string) bool { return !strings.Contains(row, words) }) {
			t.Errorf("%s: %q, want %q", name, row, tt.says)
		}
	}
}

// addCron adds a cron job that the server gets as well.
func (p *calmSite) addCron(command string) {
	p.t.Helper()
	list, err := p.Store.CronJobs(p.t.Context(), p.site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	job, _, err := p.Store.AddCronJob(p.t.Context(), p.site.ID, list.Version(), api.CronJob{Schedule: list.Jobs[0].Schedule, Command: command, Enabled: true}, "Add it", 0, p.time)
	if err != nil {
		p.t.Fatal(err)
	}
	p.cron.Jobs = append(p.cron.Jobs, api.CronJobStatus{ID: job.ID, Schedule: job.Schedule.String(), Command: job.Command, Enabled: true})
}

func (p *calmSite) sshKeys() store.SSHKeyList {
	p.t.Helper()
	list, err := p.Store.SSHKeys(p.t.Context(), p.site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

// A name that somebody else has chosen, however many there are and whatever is in it.
func TestManyThingsInOneRow(t *testing.T) {
	p := newCalmSite(t)
	for i := range 25 {
		p.keys.Keys = append(p.keys.Keys, api.PresentKey{ID: "SHA256:x" + strings.Repeat("y", i), Name: fmt.Sprintf("<b>key</b> %d", i)})
	}
	page := p.get(sitePath(p.site) + "/server")
	if wantText(t, "keys", page, "Only on the server : <b>key</b> 0 , <b>key</b> 1 , ", "<b>key</b> 19 , 5 more", "26 keys"); strings.Contains(page.body, "<b>key") {
		t.Error("a name is HTML")
	}
}

// The page says what the header says as well: the two answers of the agent can be of two moments.
func TestTheOverviewDoesNotSayLessThanTheHeader(t *testing.T) {
	p := newCalmSite(t)
	p.broken["shop.example"] = api.SiteCutOff
	page := p.get(sitePath(p.site) + "/server")
	if !strings.HasPrefix(page.text(), "Not complete The server has said that a moment ago, and now that all is in order. Load this page again.") {
		t.Errorf("%s", page.text())
	}
}

// After a job that has failed, the header has the button. A second one for the same would leave the question open which one
// to take.
func TestTheOverviewAfterAJob(t *testing.T) {
	p := newCalmSite(t)
	p.applies()
	p.finish(store.JobInterrupted, "")
	p.state.Drift = []string{"x is missing"}
	if page := p.get(sitePath(p.site) + "/server"); page.hasLink("/apply") || strings.Contains(page.body, "/apply\"") {
		t.Errorf("a second button: %s", page.text())
	}
	page := p.get(sitePath(p.site))
	wantText(t, "cut off", page, "x: this job was cut off. The panel was restarted or lost contact with the server agent, so the change may be incomplete. It is safe to repeat it. Try again Show the job", "These settings were requested. The server may still use earlier ones.")
}

// Every button on the overview is about the site that the page has shown, or somebody would repeat what another one has changed.
func TestTheButtonsOfTheOverviewHaveTheVersion(t *testing.T) {
	for action, change := range map[string]func(p *calmSite){
		"/apply":    func(p *calmSite) { p.state.Drift = []string{"x is missing"} },
		"/recreate": func(p *calmSite) { p.state, p.broken["shop.example"] = api.SiteState{}, "gone" },
	} {
		p := newCalmSite(t)
		change(p)
		if form := p.get(sitePath(p.site) + "/server").form(sitePath(p.site) + action); form.Get("version") != fmt.Sprint(p.latest(p.site.ID).Version()) {
			t.Errorf("%s: %v", action, form)
		}
	}
}
