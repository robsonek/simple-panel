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
)

// The panel keeps nothing about databases itself: the agent knows which a site
// has. Creating one and giving it a new password go from the request directly
// to the agent, because the answer is a secret and what goes through the job
// queue is stored. Deleting one is a job.

// maxDBName is the length of the longest ident.DBName.
const maxDBName = 48

// proposeDBName makes the name of a database and its user from the domain of a
// site, one that none of taken is.
func proposeDBName(domain ident.Domain, taken []string) string {
	// Every run of other characters becomes one _.
	base := strings.Join(strings.FieldsFunc(domain.String(), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}), "_")
	shorten := func(s string, max int) string { return strings.TrimRight(s[:min(len(s), max)], "_") }
	// A digit at the start, or a name of the database server.
	if _, err := ident.ParseDBName(shorten(base, maxDBName)); err != nil {
		base = "db_" + base
	}
	name := shorten(base, maxDBName)
	for n := 2; slices.Contains(taken, name); n++ {
		suffix := "_" + strconv.Itoa(n)
		name = shorten(base, maxDBName-len(suffix)) + suffix
	}
	return name
}

// humanSize writes a number of bytes for people. A negative one is not known.
func humanSize(n int64) string {
	switch {
	case n < 0:
		return "Unknown"
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	}
	size, unit := float64(n)/1024, 0
	for ; size >= 1024 && unit < 3; unit++ {
		size /= 1024
	}
	return fmt.Sprintf("%.1f %s", size, []string{"KB", "MB", "GB", "TB"}[unit])
}

// databasesTab is the data of the Databases tab.
type databasesTab struct {
	Databases   []api.Database
	Unlisted    string // why the databases are not known
	Name, User  string // of the database to create
	Errors      map[string]string
	Secret      *dbSecret // that was just made, shown this once
	DeleteName  string    // chosen to be deleted
	DeleteError string    // about the name that confirms a deletion
	Locked      string    // why the forms cannot be used, see lockReason
}

// dbSecret is a new password together with what it is for.
type dbSecret struct{ Title, Name, User, Password string }

// databasesOf asks the agent which databases a site has.
func (s *server) databasesOf(ctx context.Context, site store.Site) ([]api.Database, error) {
	list, err := callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: site.Spec.Domain})
	return list.Databases, err
}

func (s *server) renderDatabases(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string, tab databasesTab) error {
	var err error
	if tab.Databases, err = s.databasesOf(r.Context(), site); err != nil {
		tab.Unlisted = agentProblem(err) + " The databases of the site could not be listed."
	}
	if tab.Errors == nil {
		var taken []string
		for _, db := range tab.Databases {
			taken = append(taken, db.Name.String(), db.User.String())
		}
		tab.Name = proposeDBName(site.Spec.Domain, taken)
		tab.User = tab.Name
	}
	tab.Locked = s.lockReason(r.Context(), site)
	return s.renderSite(w, r, status, "sites_databases", site, notice, tab)
}

func (s *server) siteDatabasesPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderDatabases(w, r, http.StatusOK, site, "", databasesTab{})
}

// refuseDatabaseForm answers a form of the tab that cannot be used now. It
// returns false if it can.
func (s *server) refuseDatabaseForm(w http.ResponseWriter, r *http.Request, site store.Site) (refused bool, err error) {
	switch {
	case versionOf(r) != site.Version():
		return true, s.renderDatabases(w, r, http.StatusConflict, site, "This site was changed meanwhile, so nothing was done. This is its current state.", databasesTab{})
	case site.Status() == store.SiteWorking:
		return true, s.renderDatabases(w, r, http.StatusConflict, site, "A job of this site has not ended yet, so nothing was done. Send the form again once it has.", databasesTab{})
	case s.lockReason(r.Context(), site) != "":
		return true, s.renderDatabases(w, r, http.StatusConflict, site, "", databasesTab{})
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
	tab := databasesTab{Name: strings.TrimSpace(r.PostForm.Get("new_name")), User: strings.TrimSpace(r.PostForm.Get("new_user")), Errors: map[string]string{}}
	name, err := ident.ParseDBName(tab.Name)
	if err != nil {
		tab.Errors["new_name"] = sentence(err)
	}
	user, err := ident.ParseDBName(tab.User)
	if err != nil {
		tab.Errors["new_user"] = sentence(err)
	}
	if len(tab.Errors) > 0 {
		return s.renderDatabases(w, r, http.StatusUnprocessableEntity, site, "", tab)
	}
	req := api.DBCreate{Site: site.Spec.Domain, Name: name, User: user}
	password, status, problem := s.secretFromAgent(r, api.OpDBCreate, site, name, req,
		"so it is not known whether the database was created. If it is in the list below, give it a new password. If not, create it again.")
	if problem != "" {
		return s.renderDatabases(w, r, status, site, problem, databasesTab{})
	}
	return s.renderDatabases(w, r, http.StatusOK, site, "", databasesTab{
		Secret: &dbSecret{Title: "The database was created", Name: name.String(), User: user.String(), Password: password},
	})
}

func (s *server) resetDatabasePassword(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseDatabaseForm(w, r, site); refused || err != nil {
		return err
	}
	name, err := ident.ParseDBName(r.PostForm.Get("name"))
	if err != nil {
		return s.renderDatabases(w, r, http.StatusUnprocessableEntity, site, sentence(err), databasesTab{})
	}
	password, status, problem := s.secretFromAgent(r, api.OpDBResetPassword, site, name, api.DBRef{Site: site.Spec.Domain, Name: name},
		"so it is not known whether the password was changed. Ask for a new password once more: programs need the new one then.")
	if problem != "" {
		return s.renderDatabases(w, r, status, site, problem, databasesTab{})
	}
	// The user is for the page only. If the list cannot be had, it says so.
	secret := &dbSecret{Title: "The password was changed", Name: name.String(), Password: password}
	list, _ := s.databasesOf(r.Context(), site)
	if i := slices.IndexFunc(list, func(db api.Database) bool { return db.Name == name }); i >= 0 {
		secret.User = list[i].User.String()
	}
	return s.renderDatabases(w, r, http.StatusOK, site, "", databasesTab{Secret: secret})
}

// secretFromAgent runs an operation that returns a password and records it. It
// waits no longer than databaseTimeout. Without a password it says why, and
// with which status; unknown ends the sentence for the case that the agent has
// begun but not answered.
func (s *server) secretFromAgent(r *http.Request, op string, site store.Site, name ident.DBName, req any, unknown string) (password string, status int, problem string) {
	ctx, cancel := context.WithTimeout(r.Context(), s.databaseTimeout)
	defer cancel()
	// The agent reports progress once it begins. Until then it waits for another
	// change to end, and gives up when the panel leaves.
	begun := false
	secret, err := rpc.Call[any, api.DBSecret](ctx, s.Agent, op, req, func(string) { begun = true })
	domain := site.Spec.Domain.String()
	result := resultOK
	var reported *rpc.Error
	switch {
	case err == nil && secret.Password != "":
	case errors.As(err, &reported) && (reported.Code == rpc.CodeConflict || reported.Code == rpc.CodeInvalid):
		result, status, problem = "refused", http.StatusConflict, sentence(errors.New(reported.Message))
	case errors.As(err, &reported):
		result, status, problem = "failed", http.StatusBadGateway, sentence(errors.New(reported.Message))
	case errors.Is(err, rpc.ErrNotConnected):
		result, status, problem = "not sent", http.StatusServiceUnavailable, "The panel cannot reach its agent, so nothing was changed. Try again in a moment."
	case !begun && errors.Is(err, context.DeadlineExceeded):
		result, status, problem = "agent busy", http.StatusServiceUnavailable,
			"The server is busy with another change, such as the installation of a PHP version, so this was not started. Try again once that has ended; Jobs shows what runs."
	default:
		result, status, problem = "unknown", http.StatusBadGateway, "The server agent did not answer, "+unknown
	}
	if problem != "" && err != nil {
		s.Log.Warn("no password from the agent", "op", op, "site", domain, "database", name.String(), "error", err)
	}
	s.audit(r, visitOf(r).session.Login, op, domain+" "+name.String(), result)
	return secret.Password, status, problem
}

// prepareDatabaseDeletion checks everything about a deletion except the code.
func (s *server) prepareDatabaseDeletion(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, err := s.siteOf(r)
	if err != nil {
		return "", false, err
	}
	if refused, err := s.refuseDatabaseForm(w, r, site); refused || err != nil {
		return "", false, err
	}
	name := r.PostForm.Get("name")
	refuse := func(reason string) (string, bool, error) {
		return "", false, s.renderDatabases(w, r, http.StatusUnprocessableEntity, site, "", databasesTab{DeleteName: name, DeleteError: reason})
	}
	parsed, err := ident.ParseDBName(name)
	if err != nil {
		return refuse(sentence(err))
	}
	user := "its user"
	// Without the list, the agent still refuses what is not the site's.
	if list, err := s.databasesOf(r.Context(), site); err == nil {
		i := slices.IndexFunc(list, func(db api.Database) bool { return db.Name == parsed })
		if i < 0 {
			return refuse("The site has no such database.")
		}
		user += " " + list[i].User.String()
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("confirm_name")), name) {
		return refuse(fmt.Sprintf("Enter %s to delete this database.", name))
	}
	return fmt.Sprintf("This deletes the database %s of %s with all its data, and %s. It cannot be undone.", name, site.Spec.Domain, user), true, nil
}

// deleteDatabase runs after prepareDatabaseDeletion and with a valid code.
func (s *server) deleteDatabase(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	name, err := ident.ParseDBName(r.PostForm.Get("name"))
	if err != nil {
		return err
	}
	return s.startJob(w, r, api.OpDBDrop, api.DBRef{Site: site.Spec.Domain, Name: name},
		fmt.Sprintf("Delete the database %s of %s", name, site.Spec.Domain))
}

// databaseOf returns the site whose database a job was about, or nil.
func (s *server) databaseOf(ctx context.Context, job store.Job) (*store.Site, error) {
	if job.Op != api.OpDBDrop {
		return nil, nil
	}
	var ref api.DBRef
	if err := json.Unmarshal(job.Payload, &ref); err != nil {
		return nil, fmt.Errorf("job %d: %w", job.ID, err)
	}
	return s.siteNamed(ctx, ref.Site)
}
