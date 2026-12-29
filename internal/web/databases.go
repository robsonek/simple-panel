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
	"github.com/robsonek/simple-panel/internal/status"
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
	if _, err := ident.ParseDBName(shorten(base, ident.MaxDBName)); err != nil {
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

// humanSize writes a number of bytes for people. A negative one is not known.
func humanSize(n int64) string { return status.Size(n) }

// databasesTab is the data of the Databases tab.
type databasesTab struct {
	Rows                         []databaseRow
	Unlisted                     texts.Text // why the databases are not known, or nil
	Silent                       bool       // see api.DBList
	Connections, NextConnections int        // see api.DBList
	Name, User                   string     // of the database to create
	Errors                       map[string]texts.Text
	Secret                       *dbSecret      // that was just made, shown this once
	Deletable                    []api.Database // without those of a deletion that waits
	DeleteName                   string         // chosen to be deleted
	DeleteError                  texts.Text     // about the name that confirms a deletion, or nil
	Locked                       texts.Text     // why the forms cannot be used, see lockReason
	SSH                          sshTarget
	NoKey                        bool // the panel has no key for the site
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
	Name, User, Password string
}

// databasesOf asks the agent which databases a site has.
func (s *server) databasesOf(ctx context.Context, site store.Site) (api.DBList, error) {
	return callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: site.Spec.Domain})
}

// lastDeletions returns the last job that was to delete a database of a site, by the ID of the database.
func (s *server) lastDeletions(ctx context.Context, site store.Site) (map[string]store.Job, error) {
	const most = 200 // a site has few databases, and hardly anybody needs more than one attempt
	jobs, err := s.Store.LastSiteJobs(ctx, api.OpDBDrop, site.Spec.Domain, most)
	if err != nil {
		return nil, err
	}
	deletions := map[string]store.Job{}
	for _, job := range jobs {
		var req api.DBDrop
		if err := json.Unmarshal(job.Payload, &req); err != nil {
			s.Log.Error("cannot read which database a job is about", "job", job.ID, "error", err)
			continue
		}
		if _, newer := deletions[req.ID]; !newer {
			deletions[req.ID] = job
		}
	}
	return deletions, nil
}

func isPending(job store.Job) bool {
	return job.Status == store.JobQueued || job.Status == store.JobRunning
}

// repairedSince reports whether a database got a new password after a job, which also gives it its user back.
func (s *server) repairedSince(ctx context.Context, site store.Site, db api.Database, job store.Job) (bool, error) {
	target := site.Spec.Domain.String() + " " + db.Name.String()
	entries, err := s.Store.SearchAudit(ctx, api.OpDBResetPassword+" "+target, 0, 100)
	return slices.ContainsFunc(entries, func(e store.AuditEntry) bool {
		return e.Action == api.OpDBResetPassword && e.Target == target && e.Result == resultOK && e.At.After(job.FinishedAt)
	}), err
}

// databaseRows adds to each database of the list what the jobs about it say.
func (s *server) databaseRows(ctx context.Context, site store.Site, list []api.Database, deletions map[string]store.Job) (rows []databaseRow, err error) {
	for _, db := range list {
		row := databaseRow{Database: db}
		if job, ok := deletions[db.ID]; ok && isPending(job) {
			row.Deletion = job.ID
		} else if ok && job.Status != store.JobSucceeded {
			repaired, err := s.repairedSince(ctx, site, db, job)
			if err != nil {
				return nil, err
			}
			if !repaired {
				row.NotFinished = job.ID
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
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
	if tab.Errors == nil {
		tab.Name = proposeDBName(site.Spec.Domain, namesOf(list.Databases))
		tab.User = tab.Name
	}
	tab.Locked = s.lockReason(r.Context(), site)
	keys, err := s.Store.SSHKeys(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab.SSH, tab.NoKey = s.sshTargetOf(r, site), len(keys.Keys) == 0
	return s.renderSite(w, r, status, "sites_databases", site, notice, tab)
}

// askDatabases fills in how the databases of a site are, for the tab and for the overview.
func (s *server) askDatabases(ctx context.Context, site store.Site, tab *databasesTab) (list api.DBList, err error) {
	deletions, err := s.lastDeletions(ctx, site) // before the list, or one that ends meanwhile would leave a wrong row
	if err != nil {
		return list, err
	}
	list, err = s.databasesOf(ctx, site)
	tab.Silent, tab.Connections, tab.NextConnections = list.Silent, list.Connections, list.NextConnections
	if err != nil {
		tab.Unlisted = texts.Of("sites_databases.unlisted", "reason", aboutAgent(err))
	}
	tab.Rows, err = s.databaseRows(ctx, site, list.Databases, deletions)
	return list, err
}

func (s *server) siteDatabasesPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderDatabases(w, r, http.StatusOK, site, nil, databasesTab{})
}

// refuseDatabaseForm answers a form of the tab that cannot be used now. It
// returns false if it can.
func (s *server) refuseDatabaseForm(w http.ResponseWriter, r *http.Request, site store.Site) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderDatabases(w, r, http.StatusConflict, site, texts.Of("common.site_changed_meanwhile"), databasesTab{})
	case site.Status() == store.SiteWorking:
		return true, s.renderDatabases(w, r, http.StatusConflict, site, texts.Of("common.site_busy_nothing_done"), databasesTab{})
	case s.lockReason(r.Context(), site) != nil:
		return true, s.renderDatabases(w, r, http.StatusConflict, site, nil, databasesTab{})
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
	tab := databasesTab{Name: strings.TrimSpace(r.PostForm.Get("new_name")), User: strings.TrimSpace(r.PostForm.Get("new_user")), Errors: map[string]texts.Text{}}
	name, err := ident.ParseDBName(tab.Name)
	if err != nil {
		tab.Errors["new_name"] = texts.Verbatim(sentence(err))
	}
	user, err := ident.ParseDBName(tab.User)
	if err != nil {
		tab.Errors["new_user"] = texts.Verbatim(sentence(err))
	}
	if len(tab.Errors) > 0 {
		return s.renderDatabases(w, r, http.StatusUnprocessableEntity, site, nil, tab)
	}
	req := api.DBCreate{Site: site.Spec.Domain, Name: name, User: user}
	password, status, problem := s.secretFromAgent(r, api.OpDBCreate, site, name, req, texts.Of("sites_databases.maybe_created"))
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
		return s.renderDatabases(w, r, status, site, problem.Text, databasesTab{})
	}
	return s.renderDatabases(w, r, http.StatusOK, site, nil, databasesTab{
		Secret: &dbSecret{Title: texts.Of("sites_databases.created"), Name: name.String(), User: user.String(), Password: password},
	})
}

// passwordRequest is what the form for a new password is about.
type passwordRequest struct {
	site   store.Site
	db     api.Database
	silent bool // see api.DBList
}

// waitsForDeletion says that a job is about to delete a database, or returns nil. The page has no button for one then, but
// somebody can have opened it before.
func (s *server) waitsForDeletion(ctx context.Context, site store.Site, db api.Database) (texts.Text, error) {
	deletions, err := s.lastDeletions(ctx, site)
	if job, ok := deletions[db.ID]; ok && isPending(job) {
		return texts.Of("sites_databases.deletion_waits", "name", db.Name, "job", fmt.Sprintf("/jobs/%d", job.ID)), nil
	}
	return nil, err
}

// databaseForPassword reads the form for a new password. ok is false if it has answered.
func (s *server) databaseForPassword(w http.ResponseWriter, r *http.Request) (req passwordRequest, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return req, false, err
	}
	if refused, err := s.refuseDatabaseForm(w, r, site); refused || err != nil {
		return req, false, err
	}
	refuse := func(status int, notice texts.Text) (passwordRequest, bool, error) {
		return req, false, s.renderDatabases(w, r, status, site, notice, databasesTab{})
	}
	name, err := ident.ParseDBName(r.PostForm.Get("name"))
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, texts.Verbatim(sentence(err)))
	}
	passwords, err := strconv.Atoi(r.PostForm.Get("passwords"))
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, texts.Of("sites_databases.incomplete_form"))
	}
	list, err := s.databasesOf(r.Context(), site)
	if err != nil {
		return refuse(http.StatusServiceUnavailable, texts.Of("sites_databases.no_answer_nothing_changed", "reason", aboutAgent(err)))
	}
	i := slices.IndexFunc(list.Databases, func(db api.Database) bool { return db.Name == name })
	switch {
	case i < 0:
		return refuse(http.StatusConflict, texts.Of("sites_databases.gone"))
	case list.Databases[i].ID != r.PostForm.Get("id") || list.Databases[i].Passwords != passwords:
		// The agent refuses that as well. Loading the answer again sends the same request
		// again, which must not make the password useless that was just copied.
		return refuse(http.StatusConflict, texts.Of("sites_databases.other_password", "name", name))
	}
	if waits, err := s.waitsForDeletion(r.Context(), site, list.Databases[i]); waits != nil || err != nil {
		if err != nil {
			return req, false, err
		}
		return refuse(http.StatusConflict, waits)
	}
	return passwordRequest{site, list.Databases[i], list.Silent}, true, nil
}

// prepareDatabasePassword checks everything about a new password except the code.
func (s *server) prepareDatabasePassword(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	req, ok, err := s.databaseForPassword(w, r)
	if !ok {
		return "", false, err
	}
	domain, name, user := req.site.Spec.Domain, req.db.Name, req.db.User
	if req.db.Missing || req.db.Unfinished {
		return inQuestion(texts.Of("sites_databases.ask_empty", "name", name, "site", domain, "user", user)), true, nil
	}
	lines := []string{
		inQuestion(texts.Of("sites_databases.ask_password", "user", user, "name", name, "site", domain)),
		inQuestion(texts.Of("sites_databases.ask_cut_off")),
	}
	if req.silent {
		lines = append(lines, inQuestion(texts.Of("sites_databases.ask_silent")))
	}
	return strings.Join(lines, "\n"), true, nil
}

// resetDatabasePassword runs after prepareDatabasePassword and with a valid code.
func (s *server) resetDatabasePassword(w http.ResponseWriter, r *http.Request) error {
	req, ok, err := s.databaseForPassword(w, r)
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
		Secret: &dbSecret{Title: texts.Of("sites_databases.changed"), Name: db.Name.String(), User: db.User.String(), Password: password},
	})
}

// secretProblem says why there is no password. Text is nil if there is one.
type secretProblem struct {
	Text  texts.Text
	Agent string // what the agent has said, if the text is that
}

func fromAgent(message string) secretProblem {
	message = sentence(errors.New(message))
	return secretProblem{texts.Verbatim(message), message}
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
	s.audit(r, visitOf(r).session.Login, op, domain+" "+name.String(), result)
	return secret.Password, status, problem
}

// databaseChoice is the value of a database in the form that deletes one: its name and
// its ID, because the name alone may belong to another one by the time it is sent.
func databaseChoice(db api.Database) string { return db.Name.String() + " " + db.ID }

// prepareDatabaseDeletion checks everything about a deletion except the code.
func (s *server) prepareDatabaseDeletion(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	if refused, err := s.refuseDatabaseForm(w, r, site); refused || err != nil {
		return "", false, err
	}
	name, id, _ := strings.Cut(r.PostForm.Get("database"), " ") // see databaseChoice
	refuse := func(reason texts.Text) (string, bool, error) {
		return "", false, s.renderDatabases(w, r, http.StatusUnprocessableEntity, site, nil, databasesTab{DeleteName: name, DeleteError: reason})
	}
	parsed, err := ident.ParseDBName(name)
	if err != nil {
		return refuse(texts.Verbatim(sentence(err)))
	}
	domain := site.Spec.Domain
	what := texts.Of("sites_databases.ask_delete_unlisted", "name", name, "site", domain)
	// Without the list, the agent still refuses what is not the site's.
	if list, err := s.databasesOf(r.Context(), site); err == nil {
		i := slices.IndexFunc(list.Databases, func(db api.Database) bool { return db.Name == parsed })
		switch {
		case i < 0:
			return refuse(texts.Of("sites_databases.no_such_database"))
		case list.Databases[i].ID != id:
			return refuse(texts.Of("sites_databases.created_again"))
		}
		if waits, err := s.waitsForDeletion(r.Context(), site, list.Databases[i]); err != nil {
			return "", false, err
		} else if waits != nil {
			return "", false, s.renderDatabases(w, r, http.StatusConflict, site, waits, databasesTab{})
		}
		what = texts.Of("sites_databases.ask_delete", "name", name, "site", domain, "user", list.Databases[i].User)
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("confirm_name")), name) {
		return refuse(texts.Of("sites_databases.enter_name", "name", name))
	}
	return inQuestion(what, texts.Of("sites_databases.ask_delete_stops")) + "\n" + s.databaseAfterDeletion(r.Context(), site), true, nil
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
		fmt.Sprintf("Delete the database %s of %s", name, site.Spec.Domain))
}
