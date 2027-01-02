package web

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
)

// silentSince is before the time of each panel in a test and after the start of its services.
var silentSince = time.Date(2026, 12, 23, 9, 58, 30, 500, time.UTC)

func silentMariaDB(sites ...string) []api.SilentServer {
	one := api.SilentServer{Kind: api.MariaDB, Since: silentSince}
	for _, site := range sites {
		one.Sites = append(one.Sites, domain(site))
	}
	return []api.SilentServer{one}
}

// silentPostgres gives each of these sites a PostgreSQL that runs and does not answer.
func (p *serverPanel) silentPostgres(sites ...string) {
	for _, name := range sites {
		site := domain(name)
		p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePostgreSQL, Site: &site}, State: api.ServiceRuns, Since: p.time.Add(-time.Hour)})
		p.status.Silent = append(p.status.Silent, api.SilentServer{Kind: api.PostgreSQL, Sites: []ident.Domain{site}, Since: silentSince})
	}
}

// The word for it is on every page about services, and the button beside it asks before it restarts anything.
func TestSilentDatabasesHaveAButton(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	p.silentPostgres("a.example")
	p.status.Silent = append(p.status.Silent, silentMariaDB("a.example")...)
	for _, path := range []string{"/", "/server"} {
		page := p.get(path)
		wantText(t, path, page, "MariaDB runs, but does not answer.", "PostgreSQL of a.example runs, but does not answer.", "Restart it on the page Server")
		for _, bar := range strings.Split(page.body, `<div class="alert alert-danger notice"`)[1:] {
			if bar, _, _ = strings.Cut(bar, "<section"); !strings.Contains(bar, `action="/server/services/restart"`) {
				t.Errorf("%s: nothing to press: %s", path, bar)
			}
		}
	}
	// Several sites are one bar, which leads to their rows.
	p.activeSite("b.example")
	p.silentPostgres("b.example")
	for path, want := range map[string]string{"/": "a.example , b.example", "/server": "These sites cannot reach their databases there."} {
		if page := p.get(path); strings.Count(page.body, "alert-danger notice") != 2 {
			t.Errorf("%s: %s", path, page.text())
		} else {
			wantText(t, path, page, "PostgreSQL of 2 sites runs, but does not answer. "+want)
		}
	}
	// A site that only the server has cannot be restarted here.
	p = newServerPanel(t)
	p.silentPostgres("gone.example")
	wantText(t, "not listed", p.get("/"), "PostgreSQL of gone.example runs, but does not answer. As long as that is so, the site cannot reach its databases there. This site is not in the list of the panel.")
	// The report and the mails know of no button either.
	for _, problem := range p.serverReport().Problems {
		if problem.Key == databaseSilent && (strings.Contains(problem.Text, "Restart") || !strings.Contains(problem.Text, "not in the list")) {
			t.Errorf("the report: %+v", problem)
		}
	}
}

// The service has its own warning if it does not run, and nothing is taken for solved then.
func TestOnlyAServerThatRunsIsSilent(t *testing.T) {
	for _, state := range valuesNextTo(t, "server.go", "ServiceStarting") {
		p := newFullSitePanel(t)
		p.silentPostgres("shop.example")
		p.status.Silent = append(p.status.Silent, silentMariaDB("shop.example")...)
		for i := range p.services.Services {
			if _, ok := databaseServices[p.services.Services[i].Name]; ok {
				p.services.Services[i].State = state
			}
		}
		r := p.serverReport()
		found := 0
		for _, problem := range r.Problems {
			if problem.Key == databaseSilent {
				found++
			}
		}
		if runs := state == api.ServiceRuns; runs && found != 2 || !runs && (found > 0 || !r.CanHave(databaseSilent, "") || !r.CanHave(databaseSilent, "shop.example")) {
			t.Errorf("%s: %q, %+v", state, problemsOf(r), r.Skipped)
		}
	}
}

// The user of a site hears of his own databases, and nothing about the server, other sites or what only root can do.
func TestWhatTheUserOfASiteHearsOfSilentDatabases(t *testing.T) {
	p := newFullSitePanel(t)
	p.silentPostgres("shop.example", "other.example")
	p.status.Silent = append(p.status.Silent, silentMariaDB("shop.example")...)
	shop, other := domain("shop.example"), domain("other.example")
	about := func(r status.Report) (titles []string) {
		for _, problem := range r.Problems {
			if problem.Key == databaseSilent {
				titles = append(titles, problem.Title)
			}
		}
		return titles
	}
	for site, want := range map[ident.Domain]string{
		shop:  "PostgreSQL of shop.example runs, but does not answer|The databases of shop.example in MariaDB do not answer",
		other: "PostgreSQL of other.example runs, but does not answer",
	} {
		for _, owner := range []bool{false, true} {
			r := p.siteReport(site, owner)
			got := about(r)
			if len(got) == 2 && strings.HasPrefix(got[0], "The") {
				got[0], got[1] = got[1], got[0]
			}
			if strings.Join(got, "|") != want {
				t.Errorf("%s, its user: %t: %q", site, owner, got)
			}
			for _, problem := range r.Problems {
				if owner && (problem.Command != "" || strings.Contains(problem.Text, "Restart") || !strings.Contains(problem.Text, seeAdministrator)) {
					t.Errorf("%s: %+v", site, problem)
				}
			}
		}
	}
	// A site without a database in MariaDB has nothing to do with it, also if it does not run. What the owner of one that has reads is
	// that nobody can tell.
	p.services.Services[1].State = api.ServiceStopped
	for site, hears := range map[ident.Domain]bool{shop: true, other: false} {
		r := p.siteReport(site, true)
		if says := slices.ContainsFunc(r.Skipped, func(one status.Missing) bool { return strings.Contains(one.What, "MariaDB") }); says != hears || len(about(r)) != 1 {
			t.Errorf("%s, and MariaDB is stopped: %q, %+v", site, about(r), r.Skipped)
		}
	}
	// Without an answer about the server, it is not known, and the report says so.
	p.silent[api.OpServerStatus] = true
	if r := p.siteReport(shop, true); len(about(r)) > 0 || !r.CanHave(databaseSilent, "shop.example") || r.ExitCode() != 2 {
		t.Errorf("%+v", r)
	}
}
