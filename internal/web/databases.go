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
	Databases                    []api.Database
	Unlisted                     string // why the databases are not known
	Silent                       bool   // see api.DBList
	Connections, NextConnections int    // see api.DBList
	Name, User                   string // of the database to create
	Errors                       map[string]string
	Secret                       *dbSecret // that was just made, shown this once
	DeleteName                   string    // chosen to be deleted
	DeleteError                  string    // about the name that confirms a deletion
	Locked                       string    // why the forms cannot be used, see lockReason
	SSH                          sshTarget
	NoKey                        bool   // nobody can log in to the site over SSH
	Remains                      string // of a database after its deletion
}

// dbSecret is a new password together with what it is for.
type dbSecret struct{ Title, Name, User, Password string }

// databasesOf asks the agent which databases a site has.
func (s *server) databasesOf(ctx context.Context, site store.Site) ([]api.Database, error) {
	list, err := callAgent[api.DBList](ctx, s, api.OpDBList, api.SiteRef{Domain: site.Spec.Domain})
	return list.Databases, err
}

// namesOf returns the names of the databases and of their users.
func namesOf(list []api.Database) []string {
	var names []string
	for _, db := range list {
		names = append(names, db.Name.String(), db.User.String())
	}
	return names
}

func (s *server) renderDatabases(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string, tab databasesTab) error {
	list, err := callAgent[api.DBList](r.Context(), s, api.OpDBList, api.SiteRef{Domain: site.Spec.Domain})
	tab.Databases, tab.Silent = list.Databases, list.Silent
	tab.Connections, tab.NextConnections = list.Connections, list.NextConnections
	if err != nil {
		tab.Unlisted = agentProblem(err) + " The databases of the site could not be listed."
	}
	if tab.Errors == nil {
		tab.Name = proposeDBName(site.Spec.Domain, namesOf(tab.Databases))
		tab.User = tab.Name
	}
	if len(tab.Databases) > 0 {
		tab.Remains = s.databaseAfterDeletion(r.Context(), site)
	}
	tab.Locked = s.lockReason(r.Context(), site)
	keys, err := s.Store.SSHKeys(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab.SSH, tab.NoKey = s.sshTargetOf(r, site), len(keys.Keys) == 0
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
		// What the agent says about a name that is taken belongs at its field.
		for _, f := range []struct{ field, what, name string }{
			{"new_name", "database", tab.Name},
			{"new_user", "user", tab.User},
		} {
			if status == http.StatusConflict && strings.HasPrefix(problem, "The "+f.what+" "+f.name+" already exists") {
				// The list only has the names of this site, so another may be taken too.
				list, _ := s.databasesOf(r.Context(), site)
				tab.Errors[f.field] = problem + " Free to try: " + freeName(f.name, append(namesOf(list), f.name)) + "."
				return s.renderDatabases(w, r, status, site, "", tab)
			}
		}
		return s.renderDatabases(w, r, status, site, problem, databasesTab{})
	}
	return s.renderDatabases(w, r, http.StatusOK, site, "", databasesTab{
		Secret: &dbSecret{Title: "The database was created", Name: name.String(), User: user.String(), Password: password},
	})
}

// passwordRequest is what the form for a new password is about.
type passwordRequest struct {
	site store.Site
	db   api.Database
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
	refuse := func(status int, notice string) (passwordRequest, bool, error) {
		return req, false, s.renderDatabases(w, r, status, site, notice, databasesTab{})
	}
	name, err := ident.ParseDBName(r.PostForm.Get("name"))
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, sentence(err))
	}
	passwords, err := strconv.Atoi(r.PostForm.Get("passwords"))
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, "This form is incomplete, so nothing was changed. Use the button in the list.")
	}
	list, err := s.databasesOf(r.Context(), site)
	if err != nil {
		return refuse(http.StatusServiceUnavailable, agentProblem(err)+" So nothing was changed. Try again in a moment.")
	}
	i := slices.IndexFunc(list, func(db api.Database) bool { return db.Name == name })
	switch {
	case i < 0:
		return refuse(http.StatusConflict, "The site has no such database any more, so nothing was changed.")
	case list[i].ID != r.PostForm.Get("id") || list[i].Passwords != passwords:
		// The agent refuses that as well. Loading the answer again sends the same request
		// again, which must not make the password useless that was just copied.
		return refuse(http.StatusConflict, fmt.Sprintf("A new password for the database %s was asked for since you have opened this page, or it was deleted and created again. So nothing was changed now. This is the present list.", name))
	}
	return passwordRequest{site, list[i]}, true, nil
}

// prepareDatabasePassword checks everything about a new password except the code.
func (s *server) prepareDatabasePassword(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	req, ok, err := s.databaseForPassword(w, r)
	if !ok {
		return "", false, err
	}
	text := fmt.Sprintf("This gives the user %s of the database %s of %s a new password, which the next page shows once. Whoever has it can read and change everything in the database.\n"+
		"Programs with the present password are cut off until they get the new one.", req.db.User, req.db.Name, req.site.Spec.Domain)
	if req.db.Missing || req.db.Unfinished {
		text = fmt.Sprintf("This creates the database %s of %s, empty, because MariaDB does not have it completely. Its user %s gets a new password, which the next page shows once.", req.db.Name, req.site.Spec.Domain, req.db.User)
	}
	return text, true, nil
}

// resetDatabasePassword runs after prepareDatabasePassword and with a valid code.
func (s *server) resetDatabasePassword(w http.ResponseWriter, r *http.Request) error {
	req, ok, err := s.databaseForPassword(w, r)
	if !ok {
		return err
	}
	site, db := req.site, req.db
	password, status, problem := s.secretFromAgent(r, api.OpDBResetPassword, site, db.Name,
		api.DBReset{Site: site.Spec.Domain, Name: db.Name, ID: db.ID, Passwords: db.Passwords},
		"so it is not known whether the password was changed. Ask for a new password once more: programs need the new one then.")
	if problem != "" {
		return s.renderDatabases(w, r, status, site, problem, databasesTab{})
	}
	return s.renderDatabases(w, r, http.StatusOK, site, "", databasesTab{
		Secret: &dbSecret{Title: "The password was changed", Name: db.Name.String(), User: db.User.String(), Password: password},
	})
}

// secretFromAgent runs an operation that returns a password and records it. The
// agent has databaseTimeout to begin. After that the panel takes the request back,
// and only if the agent confirms that it has not begun does the user hear so: the
// password may otherwise have changed. Once it has begun, it is done within
// databaseTimeout. Without a password this says why, and with which status; unknown
// ends the sentence for the case that nobody can tell what has happened.
func (s *server) secretFromAgent(r *http.Request, op string, site store.Site, name ident.DBName, req any, unknown string) (password string, status int, problem string) {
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
			"The server is busy with another change, such as the installation of a PHP version, so this was not started. Try again once that has ended; Jobs shows what runs."
	case errors.As(err, &reported) && (reported.Code == rpc.CodeConflict || reported.Code == rpc.CodeInvalid):
		result, status, problem = "refused", http.StatusConflict, sentence(errors.New(reported.Message))
	case errors.As(err, &reported):
		result, status, problem = "failed", http.StatusBadGateway, sentence(errors.New(reported.Message))
	case errors.Is(err, rpc.ErrNotConnected):
		result, status, problem = "not sent", http.StatusServiceUnavailable, "The panel cannot reach its agent, so nothing was changed. Try again in a moment."
	default:
		result, status, problem = "unknown", http.StatusBadGateway, "The server agent did not answer, "+unknown
	}
	if problem != "" && err != nil {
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
		switch {
		case i < 0:
			return refuse("The site has no such database.")
		case list[i].ID != id:
			return refuse("This database was deleted and created again since you have opened the page. Choose it again if you want to delete the new one.")
		}
		user += " " + list[i].User.String()
	}
	if !strings.EqualFold(strings.TrimSpace(r.PostForm.Get("confirm_name")), name) {
		return refuse(fmt.Sprintf("Enter %s to delete this database.", name))
	}
	return fmt.Sprintf("This deletes the database %s of %s with all its data, and %s. %s", name, site.Spec.Domain, user, s.databaseAfterDeletion(r.Context(), site)), true, nil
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

// databaseOf returns the site whose database a job was about, or nil.
func (s *server) databaseOf(ctx context.Context, job store.Job) (*store.Site, error) {
	if job.Op != api.OpDBDrop {
		return nil, nil
	}
	var ref api.DBDrop
	if err := json.Unmarshal(job.Payload, &ref); err != nil {
		return nil, fmt.Errorf("job %d: %w", job.ID, err)
	}
	return s.siteNamed(ctx, ref.Site)
}
