package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The server for a kind of databases comes with the first database that somebody wants there. The agent looks at the names first, so
// nobody installs one for a name that is taken, and then says that the server is missing. That becomes a question, whose answer is a
// job. Its page leads back to the form, because a password never goes through the queue: the database itself is created there.

// kindView is a kind of databases, as the tab shows it.
type kindView struct {
	Kind                         api.DatabaseKind
	Has                          bool   // the site has a database of it
	Silent                       bool   // see api.DBList
	Absent                       bool   // its server is not installed, for certain
	Connections, NextConnections int    // see api.DBList
	AppPort                      string // where the application finds it, or "" if nobody knows. For the user of the site it is Port

	Installing string // the page of the job that is about to install the server, for whichever site, or ""
	Failed     int64  // the last one for this site, if it has not succeeded and that is news, or 0
}

// kindValue is a kind in the form.
func kindValue(kind api.DatabaseKind) string { return strings.ToLower(kind.String()) }

func kindOfValue(value string) (kind api.DatabaseKind, ok bool) {
	for _, kind := range []api.DatabaseKind{api.MariaDB, api.PostgreSQL} {
		if kindValue(kind) == value {
			return kind, true
		}
	}
	return kind, false
}

// kindsOf says how the kinds are. Without a list, nobody knows more than that there are some.
func kindsOf(list api.DBList) []kindView {
	kinds := []kindView{
		{Kind: api.MariaDB, Connections: list.Connections, NextConnections: list.NextConnections},
		{Kind: api.PostgreSQL, Connections: list.PostgresConnections, NextConnections: list.PostgresConnections},
	}
	for i := range kinds {
		k := &kinds[i]
		k.Has = slices.ContainsFunc(list.Databases, func(db api.Database) bool { return db.Kind == k.Kind })
		k.Silent, k.Absent = isSilent(list, k.Kind), slices.Contains(list.NotInstalled, k.Kind)
	}
	return kinds
}

// isSilent reports whether the server of a kind does not answer.
func isSilent(list api.DBList, kind api.DatabaseKind) bool {
	if kind == api.PostgreSQL {
		return list.PostgresSilent
	}
	return list.Silent
}

func (k kindView) Value() string { return kindValue(k.Kind) }

// applicationPort is where the application of a site finds a server. That of a proxy site runs outside of the site, so the rules of the
// network do not lead it from the usual port to the PostgreSQL of this site.
func applicationPort(spec api.SiteSpec, list api.DBList, kind api.DatabaseKind) string {
	switch {
	case kind != api.PostgreSQL || spec.Proxy == nil:
		return portOf(kind)
	case list.PostgresPort == 0:
		return ""
	}
	return strconv.Itoa(list.PostgresPort)
}

// Host and Port are where a program of the site finds the server.
func (k kindView) Host() string { return hostOf(k.Kind) }
func (k kindView) Port() string { return portOf(k.Kind) }

func hostOf(kind api.DatabaseKind) string {
	if kind == api.PostgreSQL { // "localhost" can be ::1, where it does not listen
		return "127.0.0.1"
	}
	return "localhost"
}

func portOf(kind api.DatabaseKind) string {
	if kind == api.PostgreSQL {
		return api.PostgreSQLPort
	}
	return api.MariaDBPort
}

// TunnelPort is where a tunnel has the server on the computer of the user, who can have one of his own at the usual port.
func (k kindView) TunnelPort() string {
	if k.Kind == api.PostgreSQL {
		return "5433"
	}
	return "3307"
}

// Hint says for whom the kind is, and what there is to know about its server.
func (k kindView) Hint() texts.Text {
	hint := []texts.Text{texts.Of("sites_databases.kind_mariadb")}
	if k.Kind == api.PostgreSQL {
		hint[0] = texts.Of("sites_databases.kind_postgresql")
	}
	switch {
	case k.Installing != "":
		hint = append(hint, texts.Of("sites_databases.kind_installing", "job", k.Installing))
	case k.Failed != 0:
		hint = append(hint, texts.Of("sites_databases.kind_failed", "job", fmt.Sprintf("/jobs/%d", k.Failed)))
	case k.Absent:
		hint = append(hint, texts.Of("sites_databases.kind_absent"))
	}
	return texts.Sentences(hint...)
}

// failureIsNews is for how long the tab says that an installation has failed.
const failureIsNews = 24 * time.Hour

// fillInstallations adds what the jobs say about the servers that are not installed.
func (s *server) fillInstallations(ctx context.Context, site store.Site, kinds []kindView) error {
	if !slices.ContainsFunc(kinds, func(k kindView) bool { return k.Absent }) {
		return nil
	}
	jobs, err := s.Store.DatabaseInstallations(ctx)
	if err != nil {
		return err
	}
	for i := range kinds {
		k, seen := &kinds[i], false
		for _, job := range jobs { // the newest first
			var req api.DBInstall
			if err := json.Unmarshal(job.Payload, &req); err != nil {
				s.Log.Error("cannot read which database server a job is about", "job", job.ID, "error", err)
				continue
			}
			if !k.Absent || req.Kind != k.Kind {
				continue
			}
			if isPending(job) {
				k.Installing = installationPage(job.ID, site, nil)
			}
			if own := req.For != nil && req.For.Site == site.Spec.Domain; own && !seen {
				if seen = true; !isPending(job) && job.Status != store.JobSucceeded && s.now().Sub(job.FinishedAt) < failureIsNews {
					k.Failed = job.ID
				}
			}
		}
	}
	return nil
}

// installQuestion is what somebody reads before a server is installed. The sizes are in MB, as measured with a fresh one.
func installQuestion(wanted api.DBCreate) texts.Text {
	version, takes := apt.MariaDBLine, texts.Of("sites_databases.ask_mariadb_takes", "disk", texts.Count(400), "memory", texts.Count(200))
	if wanted.Kind == api.PostgreSQL { // each site has one of its own, all from the same programs
		version, takes = apt.PostgreSQLMajor, texts.Of("sites_databases.ask_postgresql_takes", "disk", texts.Count(120), "site_disk", texts.Count(40), "memory", texts.Count(20))
	}
	return texts.Lines(
		texts.Of("sites_databases.ask_install", "server", wanted.Kind.String(), "version", version),
		takes,
		texts.Of("sites_databases.ask_install_then", "name", wanted.Name))
}

// installing returns the job that is about to install the server for a kind, or 0.
func (s *server) installing(ctx context.Context, kind api.DatabaseKind) (int64, error) {
	jobs, err := s.Store.PendingJobs(ctx, api.OpDBInstall)
	for _, job := range jobs {
		var req api.DBInstall
		if json.Unmarshal(job.Payload, &req) == nil && req.Kind == kind {
			return job.ID, nil
		}
	}
	return 0, err
}

// installFor asks whether the server for a database is to be installed, and begins that once somebody has read it. It needs no code:
// nothing is opened, and nothing goes. The question is that of the same form, so if the server is there by the time of the
// answer, the database is created instead. If somebody has asked for it already, whoever it was, this leads to his job, and from
// there back to the form of this request.
func (s *server) installFor(w http.ResponseWriter, r *http.Request, site store.Site, wanted api.DBCreate) error {
	if job, err := s.installing(r.Context(), wanted.Kind); err != nil {
		return err
	} else if job != 0 {
		http.Redirect(w, r, installationPage(job, site, &wanted), http.StatusSeeOther)
		return nil
	}
	r.PostForm.Set(backField, filledForm(site, wanted)) // Cancel keeps what was typed
	confirmed, err := s.confirm(w, r, route{asks: "Install " + wanted.Kind.String(), prepare: func(http.ResponseWriter, *http.Request) (texts.Text, bool, error) {
		return installQuestion(wanted), true, nil
	}})
	if !confirmed || err != nil {
		return err
	}
	return s.startJobOnce(w, r, api.OpDBInstall, api.DBInstall{Kind: wanted.Kind, For: &wanted}, texts.Of("titles.database_server", "server", wanted.Kind.String()))
}

// installationPage is the address of the page of an installation for somebody who comes from a site. One job is for all who want the
// server, so the way back is in the address and not in the job: to the form with the database that he has typed, or only to the tab.
func installationPage(job int64, site store.Site, wanted *api.DBCreate) string {
	way := url.Values{}
	if wanted != nil {
		way = databaseFields(*wanted)
	}
	way.Set("site", fmt.Sprint(site.ID))
	return fmt.Sprintf("/jobs/%d?%s", job, way.Encode())
}

// wayBack is what installationPage has written into an address, for the next request of the same page.
func wayBack(query url.Values) string {
	way := url.Values{}
	for _, field := range []string{"site", "kind", "new_name", "new_user"} {
		if value := query.Get(field); value != "" {
			way.Set(field, value)
		}
	}
	return way.Encode()
}

// installedFor is the page to go to after the installation of a server: the form, with the database that somebody wants. Who that is, the
// address says, see installationPage, and otherwise the job. As with fromAddress, it takes only what somebody could type.
func (s *server) installedFor(ctx context.Context, job store.Job, query url.Values) (resultPage, error) {
	var req api.DBInstall
	if err := json.Unmarshal(job.Payload, &req); err != nil {
		return resultPage{}, fmt.Errorf("job %d: %w", job.ID, err)
	}
	wanted := req.For
	var site *store.Site
	if id, err := strconv.ParseInt(query.Get("site"), 10, 64); err == nil {
		from, err := s.Store.SiteByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) { // and the one of the job can be that of somebody else
			return menuPage("/server"), nil
		} else if err != nil {
			return resultPage{}, err
		}
		site = &from
		if typed, ok := databaseIn(query); ok && typed.Kind == req.Kind {
			wanted = &typed
		} else if wanted != nil && wanted.Site != from.Spec.Domain {
			wanted = nil
		}
	} else if wanted != nil {
		var err error
		if site, err = s.siteNamed(ctx, wanted.Site); err != nil {
			return resultPage{}, err
		}
	}
	if site == nil { // nobody has said for which, or it was deleted since
		return menuPage("/server"), nil
	}
	page := resultPage{fmt.Sprintf("/sites/%d/databases", site.ID), texts.Of("job.go_to_tab", "tab", texts.Of("site_blocks.tab_databases"), "domain", site.Spec.Name())}
	if wanted != nil {
		page.Path = filledForm(*site, *wanted)
		if job.Status == store.JobSucceeded { // otherwise the form begins with the installation again
			page.Label = texts.Of("job.create_database", "name", wanted.Name)
		}
	}
	return page, nil
}

// filledForm is the address of the form for a new database that has this one in it.
func filledForm(site store.Site, wanted api.DBCreate) string {
	return fmt.Sprintf("/sites/%d/databases?%s#add", site.ID, databaseFields(wanted).Encode())
}

// databaseFields are a new database in an address, and databaseIn reads them.
func databaseFields(wanted api.DBCreate) url.Values {
	return url.Values{"kind": {kindValue(wanted.Kind)}, "new_name": {wanted.Name.String()}, "new_user": {wanted.User.String()}}
}

func databaseIn(query url.Values) (wanted api.DBCreate, ok bool) {
	kind, known := kindOfValue(query.Get("kind"))
	name, nameErr := ident.ParseDBName(query.Get("new_name"))
	user, userErr := ident.ParseDBName(query.Get("new_user"))
	return api.DBCreate{Kind: kind, Name: name, User: user}, known && nameErr == nil && userErr == nil
}

// typedDatabase has what somebody has sent with the form for a new database, whatever it is, so that the next page has it in the
// form again. It is empty for any other form, and for one without a kind.
func typedDatabase(r *http.Request) databasesTab {
	kind, ok := kindOfValue(r.PostForm.Get("kind"))
	if !ok {
		return databasesTab{}
	}
	return databasesTab{Kind: kind, Name: strings.TrimSpace(r.PostForm.Get("new_name")), User: strings.TrimSpace(r.PostForm.Get("new_user")), Filled: true}
}

// fromAddress fills in the form with the database in the address of the page, which only filledForm writes there. Anybody else can
// make such an address as well, so it says nothing but what somebody could type, and does nothing.
func (t *databasesTab) fromAddress(r *http.Request) {
	if typed, ok := databaseIn(r.URL.Query()); ok {
		t.Kind, t.Name, t.User, t.Filled = typed.Kind, typed.Name.String(), typed.User.String(), true
	}
}

// withoutPgsql returns the version of PHP of a site if that certainly cannot connect to PostgreSQL. It is advice, so nothing is said if
// the agent does not know: the page PHP has that.
func (s *server) withoutPgsql(ctx context.Context, site store.Site) string {
	if site.Spec.PHP == nil {
		return ""
	}
	list, err := callAgent[api.PHPList](ctx, s, api.OpPHPList, struct{}{})
	version := site.Spec.PHP.Version.String()
	if extensions, known := list.Extensions[version]; err != nil || !known || slices.Contains(extensions, "pgsql") {
		return ""
	}
	return version
}
