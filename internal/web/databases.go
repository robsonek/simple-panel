package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The panel keeps nothing about databases itself: the agent knows which a site
// has. Creating one and giving it a new password go from the request directly
// to the agent, because the answer is a secret and what goes through the job
// queue is stored. Deleting one is a job.

// proposeDBName makes the name of a database and its user from the domain of a
// site, one that none of taken is.
func proposeDBName(domain ident.Domain, taken []string) string {
	// Every run of other characters becomes one _.
	base := strings.Join(strings.FieldsFunc(domain.String(), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}), "_")
	// A digit at the start, or a name of the database server.
	if name, err := ident.ParseDBName(shorten(base, ident.MaxDBName)); err != nil || api.PostgreSQL.CheckName(name) != nil {
		base = "db_" + base
	}
	return freeName(base, taken)
}

func shorten(s string, max int) string { return strings.TrimRight(s[:min(len(s), max)], "_") }

// freeName shortens a name to what a database can be called and numbers it, if
// need be, so that none of taken is.
func freeName(base string, taken []string) string {
	name := shorten(base, ident.MaxDBName)
	for n := 2; slices.Contains(taken, name); n++ {
		suffix := "_" + strconv.Itoa(n)
		name = shorten(base, ident.MaxDBName-len(suffix)) + suffix
	}
	return name
}

// databasesTab is the data of the Databases tab.
type databasesTab struct {
	Rows        []databaseRow
	Unlisted    texts.Text // why the databases are not known, or nil
	Kinds       []kindView
	Kind        api.DatabaseKind // of the database to create, as the next two
	Name, User  string
	Filled      bool   // somebody has chosen these three before, see fromAddress
	NoPgsql     string // the version of PHP that cannot connect to PostgreSQL although the site has a database there, or ""
	Errors      map[string]texts.Text
	Secret      *dbSecret      // that was just made, shown this once
	Deletable   []api.Database // without those of a deletion that waits
	DeleteName  string         // chosen to be deleted
	DeleteError texts.Text     // about the name that confirms a deletion, or nil
	Locked      texts.Text     // why the forms cannot be used, see lockReason
	Target      sshTarget      // for programs that come through SSH
	Way         sshTab         // what the tab SSH says about who can log in
	Direct      []directRow    // see direct.go
	DirectForm  directForm     // that was sent and cannot be done, or empty
	Address     string         // of the user, see usualNetwork
}

// NoKey reports whether the site certainly has no key, neither in the panel nor on the server.
func (t databasesTab) NoKey() bool { return t.Way.NeedsKey && t.Way.Unknown == nil }

// WayTrouble reports whether the tab SSH shows a problem, or a key that the server does not have.
func (t databasesTab) WayTrouble() bool { return t.Way.Problem != "" || t.Way.Missing }

// Usable returns the databases of a kind whose user can sign in, as far as its server has answered. A deletion takes the user first,
// so one that has not succeeded can have left the database without him, until he gets a new password.
func (t databasesTab) Usable(kind api.DatabaseKind) []databaseRow {
	return slices.DeleteFunc(t.usable(), func(row databaseRow) bool { return row.Kind != kind })
}

func (t databasesTab) usable() (rows []databaseRow) {
	for _, row := range t.Rows {
		if !row.Unfinished && !row.Missing && row.Deletion == 0 && row.NotFinished == 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

// ThroughSSH returns the kinds that the site has, which somebody reaches through SSH. Before its first database that is MariaDB, if it
// is there, and if nobody knows the databases, each that can be there.
func (t databasesTab) ThroughSSH() (kinds []kindView) {
	for _, k := range t.Kinds {
		if k.Has || len(t.Rows) == 0 && !k.Absent && (k.Kind == api.MariaDB || t.Unlisted != nil) {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

// Programs are those on a computer whose fields the tab names, for the kinds that the site has.
func (t databasesTab) Programs() texts.Text {
	programs := []string{"TablePlus", "DBeaver", "HeidiSQL"}
	for _, k := range t.ThroughSSH() {
		programs = append(programs, map[api.DatabaseKind]string{api.MariaDB: "MySQL Workbench", api.PostgreSQL: "pgAdmin"}[k.Kind])
	}
	names := make([]texts.Text, len(programs))
	for i, name := range programs {
		names[i] = texts.Verbatim(name)
	}
	return texts.Commas(names)
}

// Adding reports whether the form for a new database is unfolded: if there is nothing else to do, or something about it to read.
func (t databasesTab) Adding() bool {
	return t.Errors != nil || t.Filled || len(t.Rows) == 0 && t.Unlisted == nil || slices.ContainsFunc(t.Kinds, func(k kindView) bool { return k.Failed != 0 })
}

// Connections says how many connections there can be at once, or returns nil if there is no database. In MariaDB that is a limit for
// each user, and in PostgreSQL one that all users of the site share.
func (t databasesTab) Connections() texts.Text {
	of := map[api.DatabaseKind]int{}
	for _, k := range t.Kinds {
		if k.Has {
			of[k.Kind] = k.Connections
		}
	}
	switch mariadb, postgresql := of[api.MariaDB], of[api.PostgreSQL]; {
	case mariadb > 0 && postgresql > 0:
		return texts.Of("sites_databases.connections_both", "mariadb", texts.Count(int64(mariadb)), "postgresql", texts.Count(int64(postgresql)))
	case postgresql > 0:
		return texts.Of("sites_databases.connections_shared", "n", postgresql)
	case mariadb > 0:
		return texts.Of("sites_databases.connections", "n", mariadb)
	}
	return nil
}

// Full reports whether the agent would refuse another database.
func (t databasesTab) Full() bool { return len(t.Rows) >= api.MaxSiteDatabases }

// Limit is how many databases a site can get. It has more if a restore has brought them back.
func (t databasesTab) Limit() int { return api.MaxSiteDatabases }

type databaseRow struct {
	api.Database
	Deletion    int64 // the job that is about to delete it, or 0
	NotFinished int64 // the job that was to delete it and has not succeeded, or 0
}

// States says what is not as it should be about a database, in the order of the page. Without any, it is there as far as
// MariaDB has answered.
func (r databaseRow) States() (states []statusLabel) {
	switch {
	case r.Unfinished:
		states = append(states, statusLabel{texts.Of("sites_databases.not_complete"), "status-orange"})
	case r.Missing:
		states = append(states, statusLabel{texts.Of("sites_databases.missing"), "status-red"})
	}
	if r.NotFinished != 0 {
		states = append(states, statusLabel{texts.Of("sites_databases.not_deleted"), "status-orange"})
	}
	if r.Deletion != 0 {
		states = append(states, statusLabel{texts.Of("sites_databases.being_deleted"), "status-blue"})
	}
	return states
}

// dbSecret is a new password together with what it is for.
type dbSecret struct {
	Title                texts.Text
	Kind                 api.DatabaseKind
	Name, User, Password string

	AppPort string // as kindView.AppPort

	Direct *directServer // it is for direct access, or nil
	Job    int64         // that turns this on, or 0
}

// Host is where the application finds the database.
func (d dbSecret) Host() string { return hostOf(d.Kind) }

// Port is where the application finds the database, or a program at another address if it is for direct access. It is "" if nobody knows.
func (d dbSecret) Port() string {
	if d.Direct != nil {
		return d.Direct.Port
	}
	return d.AppPort
}

// databasesOf asks the agent which databases a site has.
func (s *server) databasesOf(ctx context.Context, site store.Site) (api.DBList, error) {
	return callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: site.Spec.Domain})
}

// databaseKey tells a database of a site from any other one, also from one that had its name before.
type databaseKey struct {
	Name ident.DBName
	ID   string
}

func keyOf(db api.Database) databaseKey { return databaseKey{db.Name, db.ID} }

// deletionsOf returns the jobs that are about to delete a database of a site, or have failed in that and still matter.
func (s *server) deletionsOf(ctx context.Context, site store.Site) (map[databaseKey]store.Job, error) {
	jobs, err := s.Store.DatabaseDeletions(ctx, site.Spec.Domain)
	if err != nil {
		return nil, err
	}
	deletions := map[databaseKey]store.Job{}
	for _, job := range jobs {
		var req api.DBDrop
		if err := json.Unmarshal(job.Payload, &req); err != nil {
			s.Log.Error("cannot read which database a job is about", "job", job.ID, "error", err)
			continue
		}
		key := databaseKey{req.Name, req.ID}
		if last, ok := deletions[key]; !ok || isPending(job) && !isPending(last) {
			deletions[key] = job
		}
	}
	return deletions, nil
}

func isPending(job store.Job) bool {
	return job.Status == store.JobQueued || job.Status == store.JobRunning
}

// databaseRows adds to each database of the list what the jobs about it say.
func databaseRows(list []api.Database, deletions map[databaseKey]store.Job) (rows []databaseRow) {
	for _, db := range list {
		row := databaseRow{Database: db}
		if job, ok := deletions[keyOf(db)]; ok && isPending(job) {
			row.Deletion = job.ID
		} else if ok {
			row.NotFinished = job.ID
		}
		rows = append(rows, row)
	}
	return rows
}

// namesOf returns the names of the databases and of their users.
func namesOf(list []api.Database) []string {
	var names []string
	for _, db := range list {
		names = append(names, db.Name.String(), db.User.String())
	}
	return names
}

func (s *server) renderDatabases(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text, tab databasesTab) error {
	list, err := s.askDatabases(r.Context(), site, &tab)
	if err != nil {
		return err
	}
	for _, row := range tab.Rows {
		if row.Deletion == 0 {
			tab.Deletable = append(tab.Deletable, row.Database)
		}
	}
	if taken := namesOf(list.Databases); tab.Errors == nil && (!tab.Filled || slices.Contains(taken, tab.Name)) {
		tab.Name = proposeDBName(site.Spec.Name(), taken)
		tab.User, tab.Filled = tab.Name, false
	}
	if err := s.fillInstallations(r.Context(), site, tab.Kinds); err != nil {
		return err
	}
	if tab.Secret != nil && tab.Secret.Kind == api.PostgreSQL || slices.ContainsFunc(tab.Kinds, func(k kindView) bool { return k.Has && k.Kind == api.PostgreSQL }) {
		tab.NoPgsql = s.withoutPgsql(r.Context(), site)
	}
	tab.Locked = s.lockReason(r.Context(), site)
	keys, err := s.Store.SSHKeys(r.Context(), site.ID)
	if err != nil {
		return err
	}
	changes, err := s.changesOf(r.Context(), site)
	if err != nil {
		return err
	}
	tab.Address = usualNetwork(visitOf(r).addr)
	tab.Direct = directRows(tab.usable(), list, changes, tab.Address, tab.DirectForm)
	tab.Target = s.sshTargetOf(r, site)
	tab.Way.fill(site, keys, s.askSSH(r.Context(), site, keys))
	return s.renderSite(w, r, status, "sites_databases", site, notice, tab)
}

// askDatabases fills in how the databases of a site are, for the tab and for the overview.
func (s *server) askDatabases(ctx context.Context, site store.Site, tab *databasesTab) (list api.DBList, err error) {
	deletions, err := s.deletionsOf(ctx, site) // before the list, or one that ends meanwhile would leave a wrong row
	if err != nil {
		return list, err
	}
	list, silent := s.databasesOf(ctx, site)
	tab.Kinds = kindsOf(list)
	for i := range tab.Kinds {
		tab.Kinds[i].AppPort = applicationPort(site.Spec, list, tab.Kinds[i].Kind)
	}
	if tab.Secret != nil {
		tab.Secret.AppPort = applicationPort(site.Spec, list, tab.Secret.Kind)
	}
	if silent != nil {
		tab.Unlisted = texts.Of("sites_databases.unlisted", "reason", aboutAgent(silent))
	}
	tab.Rows = databaseRows(list.Databases, deletions)
	return list, nil
}

func (s *server) siteDatabasesPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	tab := databasesTab{}
	tab.fromAddress(r)
	return s.renderDatabases(w, r, http.StatusOK, site, nil, tab)
}

// refuseDatabaseForm answers a form of the tab that cannot be used now. It
// returns false if it can.
func (s *server) refuseDatabaseForm(w http.ResponseWriter, r *http.Request, site store.Site) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderDatabases(w, r, http.StatusConflict, site, texts.Of("common.site_changed_meanwhile"), typedDatabase(r))
	case site.Status() == store.SiteWorking:
		return true, s.renderDatabases(w, r, http.StatusConflict, site, texts.Of("common.site_busy_nothing_done"), typedDatabase(r))
	case s.lockReason(r.Context(), site) != nil:
		return true, s.renderDatabases(w, r, http.StatusConflict, site, nil, typedDatabase(r))
	}
	return false, nil
}

func (s *server) createDatabase(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseDatabaseForm(w, r, site); refused || err != nil {
		return err
	}
	tab := typedDatabase(r)
	if !tab.Filled {
		return &statusError{http.StatusBadRequest, texts.Of("sites_databases.no_kind")}
	}
	kind := tab.Kind
	tab.Errors = map[string]texts.Text{}
	parse := func(field, typed string) ident.DBName {
		name, err := ident.ParseDBName(typed)
		if err == nil {
			err = kind.CheckName(name)
		}
		if err != nil {
			tab.Errors[field] = ruleText(err)
		}
		return name
	}
	name, user := parse("new_name", tab.Name), parse("new_user", tab.User)
	if len(tab.Errors) > 0 {
		return s.renderDatabases(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	req := api.DBCreate{Site: site.Spec.Domain, Name: name, User: user, Kind: kind}
	password, status, problem := s.secretFromAgent(r, api.OpDBCreate, site, name, req, texts.Of("sites_databases.maybe_created"))
	if problem.NoServer {
		return s.installFor(w, r, site, req)
	}
	if problem.Text != nil {
		// What the agent says about a name that is taken belongs at its field.
		for _, f := range []struct{ field, what, name string }{
			{"new_name", "database", tab.Name},
			{"new_user", "user", tab.User},
		} {
			if status == http.StatusConflict && strings.HasPrefix(problem.Agent, "The "+f.what+" "+f.name+" already exists") {
				// The list only has the names of this site, so another may be taken too.
				list, _ := s.databasesOf(r.Context(), site)
				tab.Errors[f.field] = texts.Of("sites_databases.free_to_try", "problem", problem.Text, "name", freeName(f.name, append(namesOf(list.Databases), f.name)))
				return s.renderDatabases(w, r, status, site, nil, tab)
			}
		}
		return s.renderDatabases(w, r, status, site, problem.Text, typedDatabase(r))
	}
	return s.renderDatabases(w, r, http.StatusOK, site, nil, databasesTab{
		Secret: &dbSecret{Title: texts.Of("sites_databases.created"), Kind: kind, Name: name.String(), User: user.String(), Password: password},
	})
}

// databaseRequest is what a form about a database is about.
type databaseRequest struct {
	site store.Site
	db   api.Database
	list api.DBList // that has it
}

// waitsForDeletion says that a job is about to delete the database that a form is about, or returns nil. The page has no
// button for one then, but somebody can have opened it before. The panel knows its jobs, whether or not the agent answers.
func (s *server) waitsForDeletion(ctx context.Context, site store.Site, db databaseKey) (texts.Text, error) {
	deletions, err := s.deletionsOf(ctx, site)
	if job, ok := deletions[db]; ok && isPending(job) {
		return texts.Of("sites_databases.deletion_waits", "name", db.Name, "job", fmt.Sprintf("/jobs/%d", job.ID)), nil
	}
	return nil, err
}

// databaseOf reads which database a form is about. passwords counts those that were asked for, of the kind of this form. ok is false if it has answered.
func (s *server) databaseOf(w http.ResponseWriter, r *http.Request, passwordsOf func(api.Database) int) (req databaseRequest, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return req, false, err
	}
	if refused, err := s.refuseDatabaseForm(w, r, site); refused || err != nil {
		return req, false, err
	}
	refuse := func(status int, notice texts.Text) (databaseRequest, bool, error) {
		return req, false, s.renderDatabases(w, r, status, site, notice, databasesTab{})
	}
	name, err := ident.ParseDBName(r.PostForm.Get("name"))
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, ruleText(err))
	}
	passwords, err := strconv.Atoi(r.PostForm.Get("passwords"))
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, texts.Of("sites_databases.incomplete_form"))
	}
	if waits, err := s.waitsForDeletion(r.Context(), site, databaseKey{name, r.PostForm.Get("id")}); err != nil {
		return req, false, err
	} else if waits != nil {
		return refuse(http.StatusConflict, waits)
	}
	list, err := s.databasesOf(r.Context(), site)
	if err != nil {
		return refuse(http.StatusServiceUnavailable, texts.Of("sites_databases.no_answer_nothing_changed", "reason", aboutAgent(err)))
	}
	i := slices.IndexFunc(list.Databases, func(db api.Database) bool { return db.Name == name })
	switch {
	case i < 0:
		return refuse(http.StatusConflict, texts.Of("sites_databases.gone"))
	case list.Databases[i].ID != r.PostForm.Get("id") || passwordsOf(list.Databases[i]) != passwords:
		// The agent refuses that as well. Loading the answer again sends the same request
		// again, which must not make the password useless that was just copied.
		return refuse(http.StatusConflict, texts.Of("sites_databases.other_password", "name", name))
	}
	return databaseRequest{site, list.Databases[i], list}, true, nil
}

// prepareDatabasePassword checks everything about a new password except the code.
func (s *server) prepareDatabasePassword(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	req, ok, err := s.databaseOf(w, r, func(db api.Database) int { return db.Passwords })
	if !ok {
		return nil, false, err
	}
	domain, name, user, server := req.site.Spec.Name(), req.db.Name, req.db.User, req.db.Kind.String()
	if req.db.Missing || req.db.Unfinished {
		return texts.Of("sites_databases.ask_empty", "name", name, "site", domain, "user", user, "server", server), true, nil
	}
	lines := []texts.Text{
		texts.Of("sites_databases.ask_password", "user", user, "name", name, "site", domain),
		texts.Of("sites_databases.ask_cut_off"),
	}
	if isSilent(req.list, req.db.Kind) {
		lines = append(lines, texts.Of("sites_databases.ask_silent", "server", server))
	}
	return texts.Lines(lines...), true, nil
}

// resetDatabasePassword runs after prepareDatabasePassword and with a valid code.
func (s *server) resetDatabasePassword(w http.ResponseWriter, r *http.Request) error {
	req, ok, err := s.databaseOf(w, r, func(db api.Database) int { return db.Passwords })
	if !ok {
		return err
	}
	site, db := req.site, req.db
	password, status, problem := s.secretFromAgent(r, api.OpDBResetPassword, site, db.Name,
		// The ID that was confirmed, and not that of the list, so that the agent finds out as well if it is another one by now.
		api.DBReset{Site: site.Spec.Domain, Name: db.Name, ID: r.PostForm.Get("id"), Passwords: db.Passwords},
		texts.Of("sites_databases.maybe_changed"))
	if problem.Text != nil {
		return s.renderDatabases(w, r, status, site, problem.Text, databasesTab{})
	}
	return s.renderDatabases(w, r, http.StatusOK, site, nil, databasesTab{
		Secret: &dbSecret{Title: texts.Of("sites_databases.changed"), Kind: db.Kind, Name: db.Name.String(), User: db.User.String(), Password: password},
	})
}

// secretProblem says why there is no password. Text is nil if there is one.
type secretProblem struct {
	Text     texts.Text
	Agent    string // what the agent has said, if the text is that
	NoServer bool   // the request is fine, but the server for it is not installed
}

func fromAgent(message string) secretProblem {
	message = sentence(errors.New(message))
	return secretProblem{Text: texts.OnlyEnglish(message), Agent: message}
}

// secretFromAgent runs an operation that returns a password and records it. The
// agent has databaseTimeout to begin. After that the panel takes the request back,
// and only if the agent confirms that it has not begun does the user hear so: the
// password may otherwise have changed. Once it has begun, it is done within
// databaseTimeout. Without a password this says why, and with which status; unknown
// is for the case that nobody can tell what has happened.
func (s *server) secretFromAgent(r *http.Request, op string, site store.Site, name ident.DBName, req any, unknown texts.Text) (password string, status int, problem secretProblem) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*s.databaseTimeout)
	defer cancel()
	begin, stop := context.WithTimeout(ctx, s.databaseTimeout)
	defer stop()
	secret, err := rpc.CallWithin[any, api.DBSecret](ctx, begin, s.Agent, op, req, nil)
	domain := site.Spec.Domain.String()
	result := resultOK
	var reported *rpc.Error
	switch {
	case err == nil && secret.Password != "":
	case errors.As(err, &reported) && reported.Code == rpc.CodeNotStarted:
		result, status, problem = "agent busy", http.StatusServiceUnavailable,
			secretProblem{Text: texts.Of("sites_databases.server_busy")}
	case errors.As(err, &reported) && reported.Code == rpc.CodeNoServer: // as usual before the first one, and followed by a question
		return "", http.StatusConflict, secretProblem{Text: texts.OnlyEnglish(reported.Message), NoServer: true}
	case errors.As(err, &reported) && (reported.Code == rpc.CodeConflict || reported.Code == rpc.CodeInvalid):
		result, status, problem = "refused", http.StatusConflict, fromAgent(reported.Message)
	case errors.As(err, &reported):
		result, status, problem = "failed", http.StatusBadGateway, fromAgent(reported.Message)
	case errors.Is(err, rpc.ErrNotConnected):
		result, status, problem = "not sent", http.StatusServiceUnavailable, secretProblem{Text: texts.Of("common.nothing_sent")}
	default:
		result, status, problem = "unknown", http.StatusBadGateway, secretProblem{Text: unknown}
	}
	if problem.Text != nil && err != nil {
		s.Log.Warn("no password from the agent", "op", op, "site", domain, "database", name.String(), "error", err)
	}
	s.audit(r, visitOf(r).session.Login, op, store.DatabaseTarget(site.Spec.Name(), name), result)
	return secret.Password, status, problem
}

// databaseChoice is the value of a database in the form that deletes one: its name and
// its ID, because the name alone may belong to another one by the time it is sent.
func databaseChoice(db api.Database) string { return db.Name.String() + " " + db.ID }

// prepareDatabaseDeletion checks everything about a deletion except the code.
func (s *server) prepareDatabaseDeletion(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return nil, false, err
	}
	if refused, err := s.refuseDatabaseForm(w, r, site); refused || err != nil {
		return nil, false, err
	}
	name, id, _ := strings.Cut(r.PostForm.Get("database"), " ") // see databaseChoice
	refuse := func(reason texts.Text) (texts.Text, bool, error) {
		return nil, false, s.renderDatabases(w, r, http.StatusUnprocessableEntity, site, nil, databasesTab{DeleteName: name, DeleteError: reason})
	}
	parsed, err := ident.ParseDBName(name)
	if err != nil {
		return refuse(ruleText(err))
	}
	if waits, err := s.waitsForDeletion(r.Context(), site, databaseKey{parsed, id}); err != nil {
		return nil, false, err
	} else if waits != nil {
		return nil, false, s.renderDatabases(w, r, http.StatusConflict, site, waits, databasesTab{})
	}
	what := texts.Of("sites_databases.ask_delete_unlisted", "name", name, "site", site.Spec.Name())
	// Without the list, the agent still refuses what is not the site's.
	if list, err := s.databasesOf(r.Context(), site); err == nil {
		i := slices.IndexFunc(list.Databases, func(db api.Database) bool { return db.Name == parsed })
		switch {
		case i < 0:
			return refuse(texts.Of("sites_databases.no_such_database"))
		case list.Databases[i].ID != id:
			return refuse(texts.Of("sites_databases.created_again"))
		}
		what = texts.Of("sites_databases.ask_delete", "name", name, "site", site.Spec.Name(), "user", list.Databases[i].User)
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("confirm_name")), name) {
		return refuse(texts.Of("sites_databases.enter_name", "name", name))
	}
	return texts.Lines(texts.Sentences(what, texts.Of("sites_databases.ask_delete_stops")), s.databaseAfterDeletion(r.Context(), site)), true, nil
}

// deleteDatabase runs after prepareDatabaseDeletion and with a valid code.
func (s *server) deleteDatabase(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	chosen, id, _ := strings.Cut(r.PostForm.Get("database"), " ") // see databaseChoice
	name, err := ident.ParseDBName(chosen)
	if err != nil {
		return err
	}
	// Between now and its turn, the database can be deleted and created again.
	return s.startJob(w, r, api.OpDBDrop, api.DBDrop{Site: site.Spec.Domain, Name: name, ID: id},
		texts.Of("titles.database_delete", "name", name, "site", site.Spec.Name()))
}
