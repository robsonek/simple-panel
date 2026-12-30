package web

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// howBadOn is the worst color of a page: 2 is red, 1 orange. what has the words beside each.
func howBadOn(page response) (worst int, what []string) {
	for n := range page.nodes() {
		classes := strings.Fields(attr(n, "class"))
		var is int
		switch {
		case slices.Contains(classes, "alert-danger") || slices.Contains(classes, "status-red"):
			is = 2
		case slices.Contains(classes, "alert-warning") || slices.Contains(classes, "status-orange"):
			is = 1
		default:
			continue
		}
		worst, what = max(worst, is), append(what, textOf(n.Parent))
	}
	return worst, what
}

// firewallOfAServer is a panel with rules in its list, on a server of which nothing is wrong.
func firewallOfAServer(t *testing.T) *firewallPanel {
	t.Helper()
	p, server := calmFirewall(t), newServerPanel(t)
	p.now = func() time.Time { return p.time }
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpFirewallStatus {
			return p.state, p.stateErr
		}
		return server.agent(op, req, progress)
	})
	return p
}

// Whoever only opens the dashboard must not be calmer than somebody who opens the pages to which it leads. The causes are
// those with which the tests of these pages look for calm words.
func TestTheDashboardIsNeverCalmerThanAPage(t *testing.T) {
	compared := 0
	compare := func(name string, p *panel, paths ...string) {
		t.Helper()
		home := p.get("/")
		is, _ := howBadOn(home)
		if is > 0 && strings.Contains(home.text(), "is in order") {
			t.Errorf("%s: all is in order, and something is not: %s", name, home.text())
		}
		for _, path := range paths {
			compared++
			if name == "CheckedSite.Network" && !strings.Contains(home.text(), "is in order") {
				continue // it only means that there could be a recommendation, and is so each time that a site is changed
			}
			if other, what := howBadOn(p.get(path)); other > is {
				t.Errorf("%s: %s is not as calm: %q: %s", name, path, what, home.text())
			}
		}
	}
	for _, tt := range serverTroubles() {
		p := newServerPanel(t)
		tt.change(p, p.activeSite("a.example"))
		compare(tt.name, p.panel, "/server", "/server/disk", "/backups", "/firewall", "/sites")
	}
	for of, fields := range doubts {
		for field, cases := range fields {
			for _, one := range cases {
				p := calmServer(t)
				one.bad(p)
				compare(of.Name()+"."+field, p.panel, "/server", "/server/disk")
			}
		}
	}
	for of, fields := range doubtsAboutBackups {
		for field, cases := range fields {
			for _, one := range cases {
				p := calmBackups(t)
				one.bad(p)
				compare(of.Name()+"."+field, p.panel, "/backups")
			}
		}
	}
	n := 0
	eachBackupState(t, func(state backupState, p *serverPanel) {
		if n++; n%7 == 0 { // there are hundreds
			compare(fmt.Sprint(state), p.panel, "/backups")
		}
	})
	firewall := func(name string, bad func(*firewallPanel)) {
		p := firewallOfAServer(t)
		if is, what := howBadOn(p.get("/")); is > 0 {
			t.Fatalf("all is well, and the dashboard says %q", what)
		}
		bad(p)
		compare(name, p.panel, "/firewall")
	}
	for of, fields := range firewallDoubts(t) {
		for field, cases := range fields {
			for says, bad := range cases {
				firewall(of.Name()+"."+field+" "+says, bad)
			}
		}
	}
	firewall("a change has failed", func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobFailed, "no") })
	firewall("the server lacks a port", func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobSucceeded, "") })
	if compared < 300 {
		t.Errorf("only %d pages were compared", compared)
	}
}

// What is only on the page Firewall or Backups is on the dashboard, but not in the report: nobody has to be woken up for it.
func TestTheNotesOfTheDashboard(t *testing.T) {
	p := calmBackups(t)
	wantText(t, "all is well", p.get("/"), "Everything that the panel checks is in order.", "Firewall On")
	p.backups.Places[1].Checked = p.time.Add(-30 * day)
	p.backups.Places[1].CutOff = p.time.Add(-2 * time.Hour)
	home := p.get("/")
	wantText(t, "a place", home, "Can wait Warning: Something about the backups is not as usual Remote: Cut off and Not checked. Go to the backups", "Last backup Warning: 23 Dec 2026")
	if strings.Contains(home.text(), "is in order") || p.serverReport().ExitCode() != 0 {
		t.Errorf("%s, %+v", home.text(), p.serverReport().Problems)
	}
	// If the place has failed as well, both are there, and the failure is on top.
	p.backups.Places[1].Own.Error = "no route"
	wantText(t, "failed", p.get("/"), "Dashboard Remote: the last backup did not succeed. No route.", "Can wait Warning: Something about the backups is not as usual Remote: Cut off and Not checked.")
	// A site of which files are missing is one thing, and that nobody gets into it over SSH is another.
	p = calmBackups(t)
	p.backups.Places[1].Sites[0].Note, p.status.SSH.ShutOut = "2 files", []ident.Domain{domain("a.example")}
	if got := shownOn(p.get("/")); !slices.Equal(got, []string{"warning Nobody can log in to a.example over SSH", "warning Something about the backups is not as usual"}) {
		t.Errorf("%q", got)
	}
	// A new backup that is on its way needs nobody.
	p = calmBackups(t)
	for i := range p.backups.Places {
		p.backups.Places[i].Own.LastSuccess, p.backups.Places[i].LastRun, p.backups.Places[i].Sites = p.time.Add(-100*time.Hour), p.time.Add(-100*time.Hour), nil
	}
	p.status.Started, p.backups.Running = p.time.Add(-time.Minute), true
	if home := p.get("/"); len(shownOn(home)) > 0 || !strings.Contains(home.text(), "Nothing needs you right now.") {
		t.Errorf("the server was off: %s", home.text())
	}

	// A site that has failed has a row that says more than "Not complete".
	p = calmBackups(t)
	failing := api.BackupSite{Domain: domain("a.example"), LastSuccess: p.time.Add(-8 * time.Hour), Error: "x", OfRun: true}
	p.backups.Places[1].Sites, p.backups.Places[1].Failing = []api.BackupSite{failing}, []api.BackupSite{failing}
	if got := shownOn(p.get("/")); !slices.Equal(got, []string{"warning The last backup of a.example did not succeed"}) {
		t.Errorf("a site has failed: %q", got)
	}
	// Two things that are wrong with a place are two bars.
	p.backups.Places[1].Own.Error, p.backups.Places[1].CheckError = "no route", "bad pack"
	if got := shownOn(p.get("/")); !slices.Contains(got, "danger Remote: the last backup did not succeed") || !slices.Contains(got, "danger Remote: backups may be damaged") {
		t.Errorf("failed and damaged: %q", got)
	}

	// Each site is named with what is wrong with it, also beside another one that has failed, and none of them is green.
	p, sites := sitesWith(t, 3)
	for i := range p.backups.Places {
		at := &p.backups.Places[i]
		at.Own = &api.PlaceItself{LastSuccess: at.LastSuccess}
		for _, site := range sites {
			at.Sites = append(at.Sites, api.BackupSite{Domain: site.Spec.Domain, LastSuccess: at.LastSuccess, OfRun: true})
		}
	}
	at := &p.backups.Places[1]
	at.Sites[0].Note = "2 files"
	at.Sites[1].Error, at.Failing = "x", []api.BackupSite{at.Sites[1]}
	home = p.get("/")
	wantText(t, "two sites", home, "Something about the backups is not as usual s00.example: Lacks files (Remote). Go to", "Sites 2 to look at 1 active")
	if got := shownOn(home); !slices.Equal(got, []string{"warning The last backup of s01.example did not succeed", "warning Something about the backups is not as usual"}) {
		t.Errorf("two sites: %q", got)
	}
	// Many are five, and how many more there are. None of them is green.
	at.Failing = nil
	for i := range 8 {
		name := domain(fmt.Sprintf("x%d.example", i))
		at.Sites = append(at.Sites, api.BackupSite{Domain: name, LastSuccess: at.LastSuccess, OfRun: true, Note: "2 files"})
	}
	wantText(t, "many", p.get("/"), "x2.example: Lacks files (Remote). The page Backups names 5 other sites. Go to")
	at.Sites = at.Sites[:3]
	// A failure that the agent only has in the list of the sites is in no warning.
	at.Failing = nil
	wantText(t, "in one list", p.get("/"), "s00.example: Lacks files (Remote). s01.example: Failed (Remote). Go to")
	// Nor is one of which no place has a recent backup, although none has failed. That is as bad as a failure.
	at.Sites[0].Note, at.Sites[1].Error, at.Failing = "", "", nil
	for i := range p.backups.Places {
		p.backups.Places[i].Sites[2].LastSuccess = p.time.Add(-300 * time.Hour)
	}
	home = p.get("/")
	if wantText(t, "an old one", home, "s02.example has no recent backup. New changes are saved nowhere.", "s02.example: Too old (On this server); Too old (Remote).", "Sites 1 with a problem 2 active"); !strings.Contains(p.get("/backups").text(), "s02.example has no recent backup") {
		t.Error("the page Backups does not say it")
	}

	// Whatever else is wrong takes that away only if it says the same.
	const unsaved = "danger s02.example has no recent backup"
	for name, change := range map[string]func(){
		"its certificate ends": func() { p.certs.Certificates[3].NotAfter = p.time.Add(day) },
		"its PHP has stopped":  func() { p.services.Services[6].State = api.ServiceFailed },
		"another one has failed": func() {
			p.backups.Places[1].Failing = []api.BackupSite{{Domain: sites[0].Spec.Domain, LastSuccess: p.time.Add(-time.Hour), Error: "x", OfRun: true}}
		},
		"the place has failed": func() {
			p.backups.Places[1].Own.Error, p.backups.Places[1].Own.Whole = "no route", true
			p.backups.Places[1].Failing = []api.BackupSite{{Domain: sites[2].Spec.Domain, LastSuccess: p.time.Add(-300 * time.Hour), Error: "no route", OfRun: true}}
		},
	} {
		was, certs, services := p.backups, slices.Clone(p.certs.Certificates), slices.Clone(p.services.Services)
		p.backups.Places = slices.Clone(was.Places)
		own := *was.Places[1].Own
		p.backups.Places[1].Own = &own
		change()
		if got := shownOn(p.get("/")); !slices.Contains(got, unsaved) || len(got) < 3 {
			t.Errorf("%s: %q", name, got)
		}
		p.backups, p.certs.Certificates, p.services.Services = was, certs, services
	}
	p.backups.Places[1].Sites[2].Error = "x"
	p.backups.Places[1].Failing = []api.BackupSite{p.backups.Places[1].Sites[2]}
	if got := shownOn(p.get("/")); strings.Count(strings.Join(got, "|"), "s02.example has no recent backup") != 1 {
		t.Errorf("it has failed, too: %q", got)
	}

	const differs = "danger The firewall is not as in the panel"
	for name, tt := range map[string]struct {
		change  func(*firewallPanel)
		differs bool
		want    string
	}{
		"as listed":      {func(*firewallPanel) {}, false, "Firewall On Last backup"},
		"a change waits": {func(p *firewallPanel) { p.add("port", "3001") }, false, "Firewall On Last backup"},
		"it has failed, but the server has the rule": {func(p *firewallPanel) {
			p.add("port", "3001")
			p.finish(store.JobFailed, "no")
			p.state.Rules = inOrder(append(p.state.Rules, serverRule(t, "ufw allow 3001/tcp", true))...)
		}, true, "Firewall Error: On, but not all is as usual"},
		"the server lacks a rule": {func(p *firewallPanel) { p.add("port", "3001"); p.finish(store.JobSucceeded, "") }, true, "Firewall Error: On, but not all is as usual"},
		"it is off":               {func(p *firewallPanel) { p.state.Active = false }, false, "Firewall Error: Off"},
	} {
		p := firewallOfAServer(t)
		tt.change(p)
		home := p.get("/")
		if wantText(t, name, home, tt.want); slices.Contains(shownOn(home), differs) != tt.differs {
			t.Errorf("%s: %q", name, shownOn(home))
		}
	}

	// What a rule keeps everybody from is to be looked at, and what only some reach can be on purpose.
	p, _ = sitesWith(t, 2)
	p.firewall.Fixed = []api.FixedPort{{Port: "22", Proto: "tcp", Purpose: "SSH", Open: true}, {Port: "80", Proto: "tcp", Purpose: "Websites", Closed: "ufw deny 80"}, {Port: "443", Proto: "tcp", Purpose: "Websites"}}
	home = p.get("/")
	wantText(t, "closed ports", home, "Dashboard 2 ports that this server needs are closed. 80/tcp, websites: Closed. Because of the rule ufw deny 80 . The setup leaves that as it is. 443/tcp, websites: Not open to everybody. No rule opens it to everybody.", "Go to the firewall : 2 ports",
		"Sites 2 without a problem of their own", "Firewall Warning: On, but not all is as usual")
	if !strings.Contains(home.body, `<div class="alert alert-warning notice" role="status">`) || strings.Contains(home.text(), "Can wait") || strings.Contains(home.text(), "Nothing needs you") || p.serverReport().ExitCode() != 0 {
		t.Errorf("closed ports: %s", home.text())
	}
	p.firewall.Fixed = []api.FixedPort{{Port: "443", Proto: "tcp", Purpose: "Websites and the panel", Closed: "ufw deny 443"}}
	wantText(t, "one", p.get("/"), "A port that this server needs is closed. 443/tcp, websites and the panel: Closed.")
	p.firewall.Fixed = []api.FixedPort{{Port: "80", Proto: "tcp", Purpose: "Websites", Only: "IPv4", Closed: "ufw deny 80 (v6)"}}
	home = p.get("/")
	if wantText(t, "for one kind", home, "A port that this server needs is not open to everybody. 80/tcp, websites: Only for IPv4."); strings.Contains(home.text(), "is closed") {
		t.Errorf("for one kind: %s", home.text())
	}
	p.firewall.Fixed = append(p.firewall.Fixed, api.FixedPort{Port: "443", Proto: "tcp", Purpose: "Websites", Closed: "ufw deny 443"})
	wantText(t, "one of each", p.get("/"), "2 ports that this server needs are not open to everybody. 80/tcp, websites: Only for IPv4.", "443/tcp, websites: Closed.")
	// Without HTTP/3, browsers take HTTP/2.
	p.firewall.Fixed = []api.FixedPort{{Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3", Closed: "ufw deny 443/udp"}}
	home = p.get("/")
	if wantText(t, "HTTP/3", home, "Nothing needs you right now.", "Sites 2 active", "Firewall Warning: On, but not all is as usual"); len(shownOn(home)) > 0 || strings.Contains(home.body, "alert-warning") {
		t.Errorf("HTTP/3: %s", home.text())
	}

	p = newServerPanel(t)
	p.firewall.Fixed = []api.FixedPort{{Port: "22", Proto: "tcp", Purpose: "SSH", Limited: "Only for me"}}
	home = p.get("/")
	if wantText(t, "a port for some", home, "Firewall Warning: On, but not all is as usual", "Nothing needs you right now."); len(shownOn(home)) > 0 {
		t.Errorf("%q", shownOn(home))
	}
}

// Whatever is wrong with a place or a site comes with everything else that is: nothing hides another thing.
func TestTheDashboardSaysEverythingAboutAPlace(t *testing.T) {
	eachPair(t, func(p *serverPanel, a, b placeTrouble) {
		at := &p.backups.Places[1]
		at.Failing = slices.DeleteFunc(slices.Clone(at.Sites), func(one api.BackupSite) bool { return one.Error == "" }) // as the agent does
		text := strings.ToLower(p.get("/").text())
		for _, one := range []placeTrouble{a, b} {
			// These are said in other words, or are nothing on the page Backups either.
			want := map[string]string{
				"failed": "access denied", "nothing saved": "no route", "old": "remote: no recent backup", "none has ended": "remote: no complete backup", "damaged": "remote: backups may be damaged",
				"nothing expires": "no old one is deleted", "nothing recorded about the site": "", "the site has failed": "the last backup of a.example did not succeed", "the site lacks a database": "the backups of a.example lack a database",
				"the site is old": "too old", "the site was left out": "left out", "the site has a time to come": "time not certain", "the site lacks files": "lacks files",
			}
			words, other := want[one.name]
			if !other {
				words = strings.ToLower(one.word)
			}
			if a.name == "nothing saved" || b.name == "nothing saved" { // then every site has failed there, which the place says
				words = strings.NewReplacer("the last backup of a.example did not succeed", "no route", "the backups of a.example lack a database", "no route").Replace(words)
			}
			if !strings.Contains(text, words) {
				t.Errorf("%s, and %s: no %q: %s", a.name, b.name, words, text)
			}
		}
		if strings.Contains(text, "in order") || strings.Contains(text, "nothing needs you") {
			t.Errorf("%s, and %s: %s", a.name, b.name, text)
		}
		if about := a.about + b.about; (strings.Contains(about, "site") || strings.Contains(about, "note") || strings.Contains(about, "began")) && strings.Contains(text, "sites 1 active") &&
			a.name != "nothing recorded about the site" && b.name != "nothing recorded about the site" {
			t.Errorf("%s, and %s: the site is well: %s", a.name, b.name, text)
		}
	})
}

// sitesWith returns a panel with so many sites with PHP, of which nothing is wrong.
func sitesWith(t *testing.T, n int) (*serverPanel, []store.Site) {
	t.Helper()
	p := newServerPanel(t)
	p.networks = map[string]*api.NetworkSpec{}
	var sites []store.Site
	for i := range n {
		site := p.activeSite(fmt.Sprintf("s%02d.example", i), "kind", "php")
		sites, p.networks[site.Spec.Domain.String()] = append(sites, site), &api.NetworkSpec{Closed: true}
		p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns})
		p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: p.time.Add(60 * day)})
	}
	return p, sites
}

// barsOn returns the text of each red bar, but for those within another one.
func barsOn(home response) (bars []string) {
	for n := range home.nodes() {
		if slices.Contains(strings.Fields(attr(n, "class")), "alert-danger") && n.Parent.Data == "main" {
			bars = append(bars, textOf(n))
		}
	}
	return bars
}

func TestTheSameTroubleOfManySitesIsSaidOnce(t *testing.T) {
	p, sites := sitesWith(t, 8)
	for i := range 7 {
		p.certs.Certificates[1+i].NotAfter = p.time.Add(-time.Hour)
	}
	p.certs.Certificates[8].NotAfter = p.time.Add(day)
	p.services.Services[4].State, p.services.Services[5].State = api.ServiceFailed, api.ServiceStopped
	home := p.get("/")
	bars := barsOn(home)
	if len(bars) != 2 || !strings.HasPrefix(bars[0], "PHP of 2 sites does not run. s00.example , s01.example Show each of them PHP of s00.example does not run. As long as that is so, the site shows only errors. Go to the server") ||
		!strings.HasPrefix(bars[1], "The certificates of 7 sites have expired. s00.example , s01.example , s02.example , s03.example , s04.example , 2 others Show each of them The certificate of s00.example has expired. Browsers warn everybody who opens this address. Go to the certificate") {
		t.Errorf("%q", bars)
	}
	for i, site := range sites[:7] { // each leads to its place, also those that are folded
		if n := strings.Count(home.body, `href="`+sitePath(site)+`/tls"`); n != map[bool]int{true: 2, false: 1}[i < 5] {
			t.Errorf("%d links to %s", n, site.Spec.Domain)
		}
	}
	if !strings.Contains(home.body, `href="/server#services-title">s00.example`) {
		t.Error("the names do not lead to where their PHP is started")
	}
	if got := shownOn(home); len(got) != 10 {
		t.Errorf("%q", got)
	}
	wantText(t, "one alone", home, "Can wait Warning: The certificate of s07.example ends on")
	p.wantSameReport(home)

	// What is no site is one as well.
	p = newServerPanel(t)
	for _, name := range []string{"nginx", "sury", "panel"} {
		p.source(name).Auto, p.source(name).Really = false, false
	}
	home = p.get("/")
	if wantText(t, "sources", home, "Warning: Automatic updates are not as usual for", "Automatic updates of this panel are turned off. No update is waiting right now."); strings.Count(home.body, "fold-line") != 1 || !strings.Contains(home.body, `class="btn btn-sm" href="/server#automatic-title"`) {
		t.Errorf("%s", home.text())
	}
	p.wantSameReport(home)
	p = newServerPanel(t)
	p.source("nginx").Altered, p.source("sury").Altered = "/etc/x", "/etc/y"
	home = p.get("/")
	if wantText(t, "repositories", home, "Warning: Something is wrong with the repositories of"); strings.Count(home.body, "fold-line") != 1 {
		t.Errorf("%s", home.text())
	}

	// A site with two troubles of a kind is one name.
	many := []warning{{Key: "program-differs", Site: "a.example"}, {Key: "program-differs", Site: "a.example"}, {Key: "program-differs", Site: "b.example"}}
	if same := sameTroubleOf(many); !slices.Equal(same.Names, []namedPlace{{"a.example", ""}, {"b.example", ""}}) || same.Others != 0 || len(same.Each) != 3 {
		t.Errorf("%+v", same)
	}
}

// Each kind of trouble that several sites can have has words for that.
func TestWordsForTheSameTroubleOfMany(t *testing.T) {
	// The reports about single sites have these alone, and one warning is about all sites with the others.
	alone := []string{"", "site-differs", "site-attention", "cron-failed", "cron-stopped", "ssh-sites", "backup-old", "backup-failed", "backup-lacks"}
	for key := range causes() {
		h := &health{Warnings: []warning{{Key: key, Site: "a.example"}, {Key: key, Site: "b.example"}, {Key: key, Site: "b.example", Kind: "danger"}, {Key: key}}}
		if many := h.alike(h.Warnings[0]); (len(many) == 2) == slices.Contains(alone, key) {
			t.Errorf("%s: %d are alike", key, len(many))
		} else if len(many) == 2 && !strings.Contains(texts.InEnglish(titleOfMany(key, many)), "2 sites") {
			t.Errorf("%s: %q", key, texts.InEnglish(titleOfMany(key, many)))
		}
	}
	if h := (&health{Warnings: []warning{{Key: "program-differs", Site: "a.example"}, {Key: "program-differs", Site: "a.example"}}}); h.alike(h.Warnings[0]) != nil {
		t.Error("two troubles of one site are one")
	}
}

func TestTheWorstComesFirst(t *testing.T) {
	p, sites := sitesWith(t, 3)
	for _, tt := range serverTroubles() {
		if slices.Contains([]string{"SSH", "failed backup", "a mistake in a file for nginx", "service", "half an installation", "disk", "restart needed", "expired certificate"}, tt.name) {
			tt.change(p, sites[0])
		}
	}
	p.firewall.Active, p.status.SSH.Down = false, true
	p.status.Disks = append(p.status.Disks, api.Disk{Path: "/srv", Percent: 97})
	home := p.get("/")
	if got, want := shownOn(home), []string{"danger MariaDB does not run", "danger nginx cannot start again with its present files", "danger The disk with /srv is 97% full", "danger The firewall is off", "danger No SSH server runs",
		"danger Packages are only half installed", "danger The certificate of s00.example has expired", "danger Remote: the last backup did not succeed",
		"warning The disk with / is 90% full", "warning Somebody has changed the files of the SSH server, and it has not read them since", "warning The server has to be restarted"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	// What has no page has its text and its command in sight.
	if !strings.Contains(home.body, `<details class="fold fold-title" open>`) || strings.Count(home.body, `<details class="fold fold-title" open>`) != 1 {
		t.Error("the row about SSH leads nowhere and is folded, or others are not")
	}
	// Red comes before what nobody could check, and that before what can wait.
	p.status.UnknownDisks = []string{"/x"}
	text := p.get("/").text()
	if red, unknown, orange := strings.Index(text, "MariaDB does not run"), strings.Index(text, "could not be checked"), strings.Index(text, "Can wait"); red < 0 || red > unknown || unknown > orange {
		t.Errorf("%d, %d, %d: %s", red, unknown, orange, text)
	}
	for _, key := range worstFirst {
		if causes()[key] == nil && !slices.Contains(notOfASite, key) {
			t.Errorf("there is no key %s", key)
		}
	}
}

// Whatever has no command leads to a page.
func TestEveryWarningOfTheDashboardHelps(t *testing.T) {
	p, sites := sitesWith(t, 2)
	gone := domain("gone.example") // which the panel does not have
	p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &gone, NotAfter: p.time.Add(-time.Hour)})
	p.status.SSH.ShutOut = []ident.Domain{gone, sites[1].Spec.Domain}
	home := p.get("/")
	if way := buttonOf(home, "The certificate of gone.example has expired"); way != "/sites" {
		t.Errorf("the certificate leads to %q", way)
	}
	if way := buttonOf(home, "Nobody can log in to 2 sites over SSH"); way != sitePath(sites[1])+"/ssh" {
		t.Errorf("the sites that nobody gets into lead to %q", way)
	}
	for _, tt := range serverTroubles() {
		p := newServerPanel(t)
		tt.change(p, p.activeSite("a.example"))
		for n := range p.get("/").nodes() {
			classes := strings.Fields(attr(n, "class"))
			if !slices.Contains(classes, "fold-line") && !slices.Contains(classes, "alert-danger") {
				continue
			}
			helps := false
			for c := range n.Descendants() {
				helps = helps || c.Data == "a" || c.Data == "button" || c.Data == "code"
			}
			if !helps {
				t.Errorf("%s: %s", tt.name, textOf(n))
			}
		}
	}
}

// However much is wrong, the page stays a page, and each kind of trouble is named on it.
func TestABadDay(t *testing.T) {
	p, sites := sitesWith(t, 50)
	for i, site := range sites {
		p.certs.Certificates[1+i].NotAfter = p.time.Add(-time.Hour)
		p.services.Services[4+i].State = api.ServiceFailed
		if i%5 == 0 {
			p.broken[site.Spec.Domain.String()] = api.SiteNoFiles
		} else if i%5 == 1 {
			p.broken[site.Spec.Domain.String()] = "gone"
		}
	}
	p.services.Services[0].State, p.services.Services[1].State = api.ServiceFailed, api.ServiceFailed
	p.firewall.Active, p.status.SSH.Down, p.nginx.Problem = false, true, "x"
	p.updates.Unfinished, p.updates.Security = []string{"libc6"}, false
	p.status.Disks[0].Percent = 97
	p.backups.Places[0].Error, p.backups.Places[1].CheckError = "no room", "bad pack"
	home := p.get("/")
	bars := barsOn(home)
	if len(bars) != mostBars+1 {
		t.Fatalf("%d bars: %q", len(bars), bars)
	}
	const rest = "And 6 more: PHP of 50 sites does not run; The certificates of 50 sites have expired; The files or the system users of 10 sites are gone; 10 sites are not on this server any more; On this server: the last backup did not succeed; Remote: backups may be damaged."
	if last := bars[mostBars]; !strings.HasPrefix(last, rest) || !strings.Contains(last, "The certificate of s49.example has expired.") {
		t.Errorf("%.900s", last)
	}
	wantText(t, "the sites", home, "Sites 50 with a problem")
	// Nine are nine.
	p.broken, p.backups.Places[0].Error, p.backups.Places[1].CheckError, p.updates.Security = map[string]string{}, "", "", true
	if bars := barsOn(p.get("/")); len(bars) != 9 || strings.HasPrefix(bars[8], "And ") {
		t.Errorf("%d bars: %.300q", len(bars), bars)
	}
}

func TestTheSitesAtAGlance(t *testing.T) {
	const three = "Sites 3 active Show all 3 sites"
	for name, tt := range map[string]struct {
		change func(p *serverPanel, sites []store.Site)
		want   string
	}{
		"well":        {func(*serverPanel, []store.Site) {}, three},
		"no database": {func(p *serverPanel, _ []store.Site) { p.services.Services[1].State = api.ServiceFailed }, "Sites 3 without a problem of their own Show"},
		"no backups":  {func(p *serverPanel, _ []store.Site) { p.backups = api.BackupList{} }, "Sites 3 without a problem of their own Show"},
		"a place":     {func(p *serverPanel, _ []store.Site) { p.backups.Places[1].Error = "x" }, "Sites 3 without a problem of their own Show"},
		"it can wait": {func(p *serverPanel, _ []store.Site) { p.status.Reboot = &api.RebootNeeded{} }, three},
		"one PHP":     {func(p *serverPanel, _ []store.Site) { p.services.Services[4].State = api.ServiceFailed }, "Sites 1 with a problem 2 active Show"},
		"one ends":    {func(p *serverPanel, _ []store.Site) { p.certs.Certificates[2].NotAfter = p.time.Add(day) }, "Sites 1 to look at 2 active Show"},
		"both at once": {func(p *serverPanel, _ []store.Site) {
			p.certs.Certificates[1].NotAfter = p.time.Add(day)
			p.services.Services[4].State = api.ServiceFailed
		}, "Sites 1 with a problem 2 active Show"},
		"shut out": {func(p *serverPanel, sites []store.Site) {
			p.status.SSH.ShutOut = []ident.Domain{sites[1].Spec.Domain, sites[2].Spec.Domain}
		}, "Sites 2 to look at 1 active Show"},
		"no backup of one": {func(p *serverPanel, sites []store.Site) {
			p.backups.Places[1].Own = &api.PlaceItself{LastSuccess: p.time.Add(-time.Hour)}
			p.backups.Places[1].Failing = []api.BackupSite{{Domain: sites[0].Spec.Domain, Error: "x", OfRun: true}}
		}, "Sites 1 with a problem 2 active Show"},
		"a lost database": {func(p *serverPanel, sites []store.Site) {
			p.backups.Places[1].Own = &api.PlaceItself{LastSuccess: p.time.Add(-time.Hour)}
			p.backups.Places[1].Failing = []api.BackupSite{{Domain: sites[0].Spec.Domain, Error: "x", Lacks: []string{"shop"}, LastSaved: p.time.Add(-time.Hour), OfRun: true}}
		}, "Sites 1 to look at 2 active Show"},
		"no answer about backups":  {func(p *serverPanel, _ []store.Site) { p.silent[api.OpBackupList] = true }, "Sites 3 not checked Show"},
		"nobody knows who gets in": {func(p *serverPanel, _ []store.Site) { p.status.SSH.ShutOutUnknown = true }, "Sites 3 not checked Show"},
		"closed ones": {func(p *serverPanel, sites []store.Site) {
			p.networks[sites[0].Spec.Domain.String()] = &api.NetworkSpec{}
			p.status.NetworkProblem, p.status.NetworkClosed, p.status.NetworkInPlace, p.status.NetworkIdle = "x", true, true, sites[1].Spec.Domain.String()
		}, "Sites 2 to look at 1 active Show"},
		"no answer":        {func(p *serverPanel, _ []store.Site) { p.silent[api.OpServiceList] = true }, "Sites 3 not checked Show"},
		"another answer":   {func(p *serverPanel, _ []store.Site) { p.silent[api.OpNginxCheck] = true }, three},
		"a strange answer": {func(p *serverPanel, _ []store.Site) { p.services.Services[4].State = "something new" }, "Sites 1 not checked 2 active Show"},
		"busy":             {func(p *serverPanel, sites []store.Site) { p.broken[sites[0].Spec.Domain.String()] = api.SiteBusy }, "Sites 1 being changed 2 active Show"},
	} {
		p, sites := sitesWith(t, 3)
		tt.change(p, sites)
		if home := p.get("/"); !strings.Contains(home.text(), tt.want) {
			t.Errorf("%s: %s", name, home.text())
		}
	}
	p, sites := sitesWith(t, 2)
	if _, err := p.Store.UpdateSite(t.Context(), sites[0].ID, sites[0].Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "x", 0, p.time); err != nil {
		t.Fatal(err)
	}
	wantText(t, "a job", p.get("/"), "Sites 1 being changed 1 active Show all 2 sites")
	p.finish(store.JobSucceeded, "")
	wantText(t, "disabled", p.get("/"), "Sites 1 active 1 disabled Show all 2 sites", "Nothing needs you right now.")
	wantText(t, "none", newServerPanel(t).get("/"), "Sites No sites yet.", "Add the first site")
}

func TestTheServerAtAGlance(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *serverPanel)
		want   []string
	}{
		"well":              {func(*serverPanel) {}, []string{"Load 0.42 on 2 processors 0.60 within 15 minutes Memory 2.9 of 3.9 GB Disk / 41% of 100.0 GB used", "Updates Up to date Firewall On Last backup 23 Dec 2026, 02:01 UTC"}},
		"no load":           {func(p *serverPanel) { p.status.Load[0] = -1 }, []string{"Load Not known", "Nothing needs you right now."}},
		"no memory":         {func(p *serverPanel) { p.status.MemoryMB = 0 }, []string{"Memory Not known", "Nothing needs you right now."}},
		"a full disk":       {func(p *serverPanel) { p.status.Disks[0].Percent = 96 }, []string{"Disk / Error: 96% of"}},
		"another full disk": {func(p *serverPanel) { p.status.Disks = append(p.status.Disks, api.Disk{Path: "/x", Percent: 91}) }, []string{"Disk / 41% of", "Disk /x Warning: 91% of"}},
		"updates": {func(p *serverPanel) {
			p.updates.Pending = []api.Update{{Name: "a", From: "1", To: "2", Source: api.SourceDebian}}
		}, []string{"Updates 1 pending"}},
		"held back":         {func(p *serverPanel) { p.updates.Kept = []string{"x"} }, []string{"Updates Nothing to install"}},
		"not by themselves": {func(p *serverPanel) { p.updates.Security = false }, []string{"Updates Error: Up to date"}},
		"unknown":           {func(p *serverPanel) { p.updates.Unknown = "x" }, []string{"Updates Warning: Not known"}},
		"at work": {func(p *serverPanel) {
			p.updates.Busy, p.updates.Pending = true, []api.Update{{Name: "a", From: "1", To: "2", Source: api.SourceDebian}}
		}, []string{"Updates Packages are being installed or removed"}},
		"no answer": {func(p *serverPanel) {
			p.silent[api.OpUpdatesList], p.silent[api.OpBackupList], p.silent[api.OpFirewallStatus] = true, true, true
		}, []string{"Updates Not known Firewall Not known Last backup Not known"}},
		"no backups":          {func(p *serverPanel) { p.backups = api.BackupList{} }, []string{"Last backup Error: No backups are made"}},
		"the older place":     {func(p *serverPanel) { p.backups.Places[1].LastSuccess = p.time.Add(-30 * time.Hour) }, []string{"Last backup 22 Dec 2026, 04:01 UTC"}},
		"a place without one": {func(p *serverPanel) { p.backups.Places[1].LastSuccess = time.Time{} }, []string{"Last backup Error: 23 Dec 2026, 02:01 UTC , but not in every place yet"}},
		"none": {func(p *serverPanel) {
			p.backups.Places[0].LastSuccess, p.backups.Places[1].LastSuccess = time.Time{}, time.Time{}
		}, []string{"Last backup Error: None yet"}},
		"the remote has failed":  {func(p *serverPanel) { p.backups.Places[1].Error = "x" }, []string{"Last backup Error: 23 Dec 2026, 02:01 UTC"}},
		"a firewall that is off": {func(p *serverPanel) { p.firewall.Active = false }, []string{"Firewall Error: Off"}},
	} {
		p := newServerPanel(t)
		tt.change(p)
		wantText(t, name, p.get("/"), tt.want...)
	}
}

// If the agent does not run, that is what somebody has to do something about, and not a list of ten things.
func TestTheDashboardWithoutTheAgent(t *testing.T) {
	p, _ := sitesWith(t, 2)
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.ErrNotConnected })
	home := p.get("/")
	wantText(t, "silent", home, "The agent of the panel does not", "sudo systemctl restart simple-panel-agent.socket", "Warning: So hardly anything else is known the disks, the services, the updates", "Sites 2 not checked", "Load, disks Not known Updates Not known Firewall Not known Last backup Not known")
	if bars := barsOn(home); len(bars) != 1 || strings.Contains(home.text(), "Nothing needs you") || strings.Contains(home.text(), "is in order") {
		t.Errorf("%q: %s", bars, home.text())
	}
	r := p.serverReport()
	if got := shownOn(home); len(r.Problems) != 1 || !slices.Equal(got, []string{"danger " + r.Problems[0].Title}) {
		t.Errorf("%q, and the command %+v", got, r.Problems)
	}
}

// Many sites that say nothing are one line.
func TestWhatIsNotKnownOfManySites(t *testing.T) {
	p, sites := sitesWith(t, 12)
	for _, site := range sites {
		if _, err := p.Store.AddProgram(t.Context(), site.ID, 0, api.Program{Name: programName("queue"), Command: "x", StopMinutes: 10, Enabled: true}, false, "x", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
	p.silent[api.OpProgramsStatus] = true
	home := p.get("/")
	wantText(t, "twelve", home, "Warning: This could not be checked: the programs of s00.example, the programs of s01.example,", "the programs of s07.example and 4 others the programs of s00.example,", "the programs of s11.example: The server agent could not check this.", "Sites 12 not checked")
	p.wantSameReport(home)
}

// Whatever the agent leaves out, the page is there.
func TestABarWithoutAReason(t *testing.T) {
	p := newServerPanel(t)
	for _, why := range []string{"", " \n "} {
		p.backups.Places[1].Own = &api.PlaceItself{LastSuccess: p.time.Add(-8 * time.Hour), Error: why, Whole: true}
		if home := p.get("/"); home.StatusCode != 200 || !strings.Contains(home.text(), "Remote: the last backup did not succeed.") {
			t.Errorf("%q: %d %s", why, home.StatusCode, home.text())
		}
	}
}

// An agent that answers some questions is not silent, whatever the bar on top says.
func TestTheDashboardWithSomeAnswers(t *testing.T) {
	p := newServerPanel(t)
	p.silent[api.OpServerStatus], p.silent[api.OpServiceList], p.silent[api.OpSiteCheck] = true, true, true
	home := p.get("/")
	if wantText(t, "some answers", home, "This could not be checked:", "Updates Up to date"); strings.Contains(home.text(), "hardly anything else") {
		t.Errorf("%s", home.text())
	}
}

// What a bar of the dashboard starts or finishes is the same as on the page Server.
func TestTheButtonsOnTheDashboard(t *testing.T) {
	p, sites := sitesWith(t, 1)
	p.services.Services[4].State = api.ServiceFailed
	res := p.panel.change(p.get("/"), "/server/services/restart")
	job, payload := p.lastJob()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpServiceRestart || payload != `{"Name":"php","Site":"`+sites[0].Spec.Domain.String()+`"}` {
		t.Errorf("%d %+v %s", res.StatusCode, job, payload)
	}
	p.finish(store.JobSucceeded, "")
	p.services.Services[4].State = api.ServiceRuns
	p.updates.Unfinished, p.updates.Repair = []string{"libc6"}, []api.Update{{Name: "a", To: "2"}}
	if home, server := p.get("/").form("/server/updates/install"), p.get("/server").form("/server/updates/install"); home.Get("finish") != "yes" || home.Encode() != server.Encode() {
		t.Errorf("the dashboard sends %v, and the page Server %v", home, server)
	}
}

// Every way from the dashboard to a part of a page ends there.
func TestTheWaysFromTheDashboard(t *testing.T) {
	cutOff := serverTrouble{name: "cut off, and something is left", change: func(p *serverPanel, _ store.Site) {
		p.updates.Last, p.updates.Pending = &api.UpdatesRun{Began: p.time}, []api.Update{{Name: "a", From: "1", To: "2", Source: api.SourceDebian}}
	}}
	for _, tt := range append(serverTroubles(), cutOff) {
		p := newServerPanel(t)
		p.settings.SwapMB, p.settings.FreeMB = 0, 20000
		tt.change(p, p.activeSite("a.example"))
		for n := range p.get("/").nodes() {
			path, id, some := strings.Cut(attr(n, "href"), "#")
			if n.Data != "a" || !some || id == "main" {
				continue
			}
			if path == "" { // on the dashboard itself
				path = "/"
			}
			if page := p.get(path); page.StatusCode != 200 || !strings.Contains(page.body, `id="`+id+`"`) {
				t.Errorf("%s: %s has no %s: %d", tt.name, path, id, page.StatusCode)
			}
		}
	}
}

// The page in a language that has only files, in all the states that it has words for.
func TestTheDashboardInAnotherLanguage(t *testing.T) {
	var languages []offer // for all states: the templates take a lot of memory
	look := func(state string, p *serverPanel, values ...string) {
		t.Helper()
		if languages == nil {
			p.speaks(anotherLanguage(t))
			languages = p.languages
		}
		p.languages = languages
		h, err := p.pageHealth(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		values = append(values, "/var/www/", "MariaDB", "nginx", "fail2ban", "cron", "cronie", "PHP", "Redis", "Debian", "UTC", "admin", "Create a.example", "a.example", "GB")
		for _, w := range h.Warnings {
			values = append(values, w.Names...)
		}
		home := p.get("/")
		answers, err := json.Marshal([]any{p.status, p.settings, p.services, p.updates, p.backups, p.certs, p.files, p.nginx, p.notify, "MariaDB may not be running.", "Apply the settings of a.example"})
		if err != nil {
			t.Fatal(err)
		}
		said := strings.ToLower(string(answers))
		for _, found := range englishOn(home, values...) {
			for _, word := range regexp.MustCompile(`[A-Za-z]{2,}`).FindAllString(found, -1) {
				if !strings.Contains(said, strings.ToLower(word)) {
					t.Errorf("%s: %d, in English: %q", state, home.StatusCode, found)
					break
				}
			}
		}
	}
	for _, tt := range serverTroubles() {
		p := newServerPanel(t)
		tt.change(p, p.activeSite("a.example"))
		look(tt.name, p)
	}
	for key, change := range causes() {
		p := newFullSitePanel(t)
		if change(p); key == "php-old" {
			fresh(p.serverPanel)
		}
		look(key, p.serverPanel, "shop.example", "other.example", "main", "queue", "php artisan", "Create shop.example", "Create other.example", "shop", "x")
	}
	p := newServerPanel(t)
	p.settings.SwapMB = 0
	look("a recommendation", p)
	for _, op := range slices.Sorted(maps.Keys(map[string]bool{api.OpServerStatus: true, api.OpUpdatesList: true, api.OpBackupList: true, api.OpFirewallStatus: true, api.OpSiteCheck: true})) {
		p := newServerPanel(t)
		p.silent[op] = true
		look("no "+op, p)
	}
	silent := newServerPanel(t)
	silent.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.ErrNotConnected })
	look("no agent", silent)
}
