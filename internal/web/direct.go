package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// Direct access: a database that is open to some addresses, without SSH. The agent knows how it is. A job opens or closes it, and the
// password for it comes directly from the agent, as that of the application does.

// directRow is a database in the card about that.
type directRow struct {
	databaseRow
	Waits  *store.Job     // that is about to change this access, or nil
	Failed *store.Job     // the last one that was to change it, if it has not succeeded, or nil
	From   []netip.Prefix // who is to get in, or will once that job is done
	Form   directForm
	Open   bool // the form has a mistake in it
	Server directServer

	readOnly bool // is about From
}

// directServer is what programs at other addresses need to know of the server of a database.
type directServer struct {
	Port             string
	Certificate      string // see api.DBList
	CertificateLater bool   // see api.DBList
}

func directServerOf(list api.DBList, kind api.DatabaseKind) directServer {
	if kind == api.PostgreSQL {
		return directServer{Port: strconv.Itoa(list.PostgresPort), Certificate: list.PostgresCertificate}
	}
	return directServer{Port: api.MariaDBPort, Certificate: list.Certificate, CertificateLater: list.CertificateLater}
}

// directForm says whom a database is to be open to, as somebody has typed it.
type directForm struct {
	Name      string // of the database, or "" if nobody has sent the form
	Addresses string
	ReadOnly  bool
	Error     texts.Text // about the addresses, or nil
}

// On reports whether the database is open to other addresses.
func (r directRow) On() bool { return isOpen(r.Database) }

func isOpen(db api.Database) bool { return db.Remote != nil && len(db.Remote.From) > 0 }

// directNotKnown is the state of an access of which nobody knows whom it lets in.
var directNotKnown = statusLabel{texts.Of("common.site_unknown"), "status-orange"}

// Only is who gets in and nobody else, or nil if that is not certain.
func (r directRow) Only() []netip.Prefix {
	if r.State() == directNotKnown {
		return nil
	}
	return r.From
}

// OnlyReads reports whether whoever gets in, now or once a job is done, can change nothing.
func (r directRow) OnlyReads() bool { return len(r.From) > 0 && r.readOnly }

// passwordsOf counts those that were asked for so far for this access.
func passwordsOf(db api.Database) int {
	if db.Remote == nil {
		return 0
	}
	return db.Remote.Passwords
}

// Passwords counts those for this access, and not those of the application.
func (r directRow) Passwords() int { return passwordsOf(r.Database) }

// FieldID is that of the field for the addresses.
func (r directRow) FieldID() string { return "addresses-" + r.Name.String() }

// KindValue is in the address of its certificate.
func (r directRow) KindValue() string { return kindValue(r.Kind) }

func (r directRow) User() string { return api.RemoteUser(r.Name.String()) }

// Trouble says why nobody gets in although the database is open, or that somebody may although it is off. Otherwise it returns nil.
func (r directRow) Trouble() texts.Text { return directTrouble(r.Database) }

func directTrouble(db api.Database) texts.Text {
	if !isOpen(db) {
		if db.Remote != nil && db.Remote.Trouble != "" {
			return texts.Of("sites_databases.direct_not_off")
		}
		return nil
	}
	switch db.Remote.Trouble {
	case "":
		return nil
	case api.RemoteNoFirewall:
		return texts.Of("sites_databases.direct_no_firewall", "firewall", "/firewall")
	case api.RemoteNoRule:
		return texts.Of("sites_databases.direct_no_rule", "firewall", "/firewall")
	case api.RemoteNotListening:
		return texts.Of("sites_databases.direct_not_listening", "server", db.Kind.String())
	case api.RemoteNoIPv6:
		return texts.Of("sites_databases.direct_no_ipv6")
	case api.RemoteLocked:
		if db.Remote.Reason == "" {
			return texts.Of("sites_databases.direct_locked")
		}
		return texts.Of("sites_databases.direct_locked_why", "problem", texts.OnlyEnglish(sentenceEnd(capital(oneLine(db.Remote.Reason)))))
	}
	return texts.Of("sites_databases.direct_unknown", "firewall", "/firewall")
}

// State says how the access is, or what a job makes of it.
func (r directRow) State() statusLabel {
	switch {
	case r.Waits != nil && len(r.From) == 0:
		return statusLabel{texts.Of("sites_databases.direct_turned_off"), "status-blue"}
	case r.Waits != nil && !r.On():
		return statusLabel{texts.Of("sites_databases.direct_turned_on"), "status-blue"}
	case r.Waits != nil:
		return statusLabel{texts.Of("sites_databases.direct_changed"), "status-blue"}
	case r.On() && r.Remote.Trouble == api.RemoteNoIPv6 && slices.ContainsFunc(r.From, func(network netip.Prefix) bool { return network.Addr().Is4() }):
		return statusLabel{texts.Of("sites_databases.direct_on"), "status-orange"} // to the others
	case r.On() && slices.Contains([]string{api.RemoteNoFirewall, api.RemoteNoRule, api.RemoteNotListening, api.RemoteNoIPv6, api.RemoteLocked}, r.Remote.Trouble):
		return statusLabel{texts.Of("sites_databases.direct_closed"), "status-orange"}
	case r.Remote != nil && r.Remote.Trouble != "":
		return directNotKnown
	case r.On():
		return statusLabel{texts.Of("sites_databases.direct_on"), "status-green"}
	}
	return statusLabel{texts.Of("sites_databases.direct_off"), "status-secondary"}
}

// changesOf returns the last job about the direct access to each database of a site, with what it was asked for.
func (s *server) changesOf(ctx context.Context, site store.Site) (map[databaseKey]directChange, error) {
	jobs, err := s.Store.DatabaseChanges(ctx, site.Spec.Domain)
	if err != nil {
		return nil, err
	}
	changes := map[databaseKey]directChange{}
	for _, job := range jobs {
		var req api.DBRemote
		if err := json.Unmarshal(job.Payload, &req); err != nil {
			s.Log.Error("cannot read which database a job is about", "job", job.ID, "error", err)
			continue
		}
		if key := (databaseKey{req.Name, req.ID}); changes[key].job == nil {
			changes[key] = directChange{&job, req}
		}
	}
	return changes, nil
}

type directChange struct {
	job *store.Job
	req api.DBRemote
}

// directRows are the databases that can be open to other addresses. form is what somebody has sent and cannot be done, or empty.
func directRows(usable []databaseRow, list api.DBList, changes map[databaseKey]directChange, address string, form directForm) (rows []directRow) {
	for _, db := range usable {
		row := directRow{databaseRow: db, Form: directForm{Addresses: address}, Server: directServerOf(list, db.Kind)}
		if row.On() {
			row.From, row.readOnly = db.Remote.From, db.Remote.ReadOnly
			row.Form = directForm{Addresses: strings.Join(blockedNames(row.From), "\n"), ReadOnly: db.Remote.ReadOnly}
		}
		switch last := changes[keyOf(db.Database)]; {
		case last.job == nil:
		case isPending(*last.job):
			row.Waits, row.From, row.readOnly = last.job, last.req.From, last.req.ReadOnly
		case last.job.Status != store.JobSucceeded && !hasDirect(db.Database, last.req): // or the look of the agent has finished it
			row.Failed = last.job
		}
		if form.Name == db.Name.String() {
			row.Form, row.Open = form, true
		}
		rows = append(rows, row)
	}
	return rows
}

// hasDirect reports whether an access is as a job was to make it, and works.
func hasDirect(db api.Database, req api.DBRemote) bool {
	if directTrouble(db) != nil || isOpen(db) == req.Off {
		return false
	}
	return req.Off || slices.Equal(db.Remote.From, req.From) && db.Remote.ReadOnly == req.ReadOnly
}

// directRequest is what somebody wants to do with the direct access to a database.
type directRequest struct {
	databaseRequest
	from     []netip.Prefix // nobody for a new password and for turning it off
	readOnly bool
	outside  api.DBOutside // only for a change of who gets in
}

// directOf reads a form about direct access that fits says is as it has to be. off says that it only closes the access: then a job that waits
// is no reason to refuse it, because the jobs of a site run in their order. ok is false if it has answered.
func (s *server) directOf(w http.ResponseWriter, r *http.Request, off bool, fits func(api.Database) bool) (req directRequest, ok bool, err error) {
	refuse := func(status int, notice texts.Text) (directRequest, bool, error) {
		return req, false, s.renderDatabases(w, r, status, req.site, notice, databasesTab{})
	}
	if req.databaseRequest, ok, err = s.databaseOf(w, r, passwordsOf); !ok {
		return req, false, err
	}
	changes, err := s.changesOf(r.Context(), req.site)
	if err != nil {
		return req, false, err
	}
	if last := changes[keyOf(req.db)]; last.job != nil && isPending(*last.job) {
		if off && !last.req.Off {
			return req, true, nil
		}
		return refuse(http.StatusConflict, texts.Of("sites_databases.direct_waits", "name", req.db.Name, "job", fmt.Sprintf("/jobs/%d", last.job.ID)))
	}
	if !fits(req.db) {
		return refuse(http.StatusConflict, texts.Of("sites_databases.direct_other", "name", req.db.Name))
	}
	return req, true, nil
}

// directChangeOf reads the form that says who gets in.
func (s *server) directChangeOf(w http.ResponseWriter, r *http.Request, on bool) (req directRequest, ok bool, err error) {
	if req, ok, err = s.directOf(w, r, false, func(db api.Database) bool { return isOpen(db) == on }); !ok {
		return req, false, err
	}
	form := directForm{Name: req.db.Name.String(), Addresses: r.PostForm.Get("addresses"), ReadOnly: r.PostForm.Get("rights") == "read"}
	req.readOnly = form.ReadOnly
	if req.from, form.Error = parseVisitors(form.Addresses); form.Error != nil {
		return req, false, s.renderDatabases(w, r, http.StatusUnprocessableEntity, req.site, nil, databasesTab{DirectForm: form})
	}
	// The agent refuses it if the firewall lets everybody in. Nobody has to wait for a job to read that.
	state, err := s.firewallState(r)
	if err == nil {
		req.outside, err = callAgent[api.DBOutside](r.Context(), s, api.OpDBOutside, api.DBOutsideOf{Site: req.site.Spec.Domain, Kind: req.db.Kind})
	}
	if err != nil {
		return req, false, s.renderDatabases(w, r, http.StatusServiceUnavailable, req.site, texts.Of("sites_databases.no_answer_nothing_changed", "reason", aboutAgent(err)), databasesTab{DirectForm: form})
	} else if !state.Installed || !state.Active || !state.Refuses {
		return req, false, s.renderDatabases(w, r, http.StatusConflict, req.site, texts.Of("sites_databases.direct_needs_firewall", "server", req.db.Kind.String(), "firewall", "/firewall"), databasesTab{DirectForm: form})
	}
	return req, true, nil
}

// parseVisitors reads to whom a database is to be open. wrong says what is not right, or is nil.
func parseVisitors(typed string) (from []netip.Prefix, wrong texts.Text) {
	from, word, err := parseNetworks(typed)
	short := ident.Shortest(from)
	switch {
	case errors.Is(err, ident.ErrEverybody):
		return nil, texts.Of("sites_databases.direct_everybody", "network", word)
	case err != nil:
		return nil, ruleText(err)
	case len(from) == 0:
		return nil, texts.Of("sites_databases.direct_nobody")
	case len(short) > api.MaxRemoteAddresses:
		return nil, texts.Of("sites_databases.direct_too_many")
	case ident.CoveredFamily(from) != "":
		return nil, texts.Of("sites_databases.direct_everybody", "network", blockedNames(from))
	}
	return short, nil
}

// opens reports whether somebody gets in who does not now, or can do more.
func (req directRequest) opens() bool {
	before := req.db.Remote
	return !isOpen(req.db) || req.outside.Restart || before.ReadOnly && !req.readOnly || len(newOnes(before.From, req.from)) > 0
}

// question says what a change does, or returns nil if nobody has to read or confirm anything.
func (req directRequest) question() texts.Text {
	var asked []texts.Text
	if req.opens() {
		if from := blockedNames(req.from); req.readOnly {
			asked = append(asked, texts.Of("sites_databases.ask_direct_read", "name", req.db.Name, "site", req.site.Spec.Name(), "from", from))
		} else {
			asked = append(asked, texts.Of("sites_databases.ask_direct", "name", req.db.Name, "site", req.site.Spec.Name(), "from", from))
		}
		if isOpen(req.db) {
			if who := newOnes(req.db.Remote.From, req.from); len(who) > 0 {
				asked = append(asked, texts.Of("firewall.ask_new", "from", networkTexts(who)))
			}
		}
		if req.outside.Restart { // its server begins to listen for others
			if req.db.Kind == api.PostgreSQL {
				asked = append(asked, texts.Of("sites_databases.ask_direct_restart_postgresql"))
			} else {
				asked = append(asked, texts.Of("sites_databases.ask_direct_restart"))
			}
			if len(req.outside.Others) > 0 {
				asked = append(asked, texts.Of("sites_databases.ask_direct_others", "accounts", req.outside.Others))
			}
		}
	}
	if req.db.Remote == nil {
		asked = append(asked, texts.Of("sites_databases.ask_direct_password"))
	} else if !isOpen(req.db) {
		asked = append(asked, texts.Of("sites_databases.ask_direct_same_password"))
	}
	if isOpen(req.db) { // also a network of which only a part stays
		if who := newOnes(req.from, req.db.Remote.From); len(who) > 0 {
			asked = append(asked, texts.Of("sites_databases.ask_direct_less", "name", req.db.Name, "from", blockedNames(who)))
		}
	}
	if len(asked) == 0 {
		return nil
	}
	return texts.Lines(asked...)
}

// directCertificate sends what a program needs to check this server as a file, because that is what they all ask for. It has no secret.
func (s *server) directCertificate(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	kind, known := kindOfValue(r.PathValue("kind"))
	if !known {
		return store.ErrNotFound
	}
	list, err := s.databasesOf(r.Context(), site)
	certificate := directServerOf(list, kind).Certificate
	if err != nil || certificate == "" { // since the page was opened, and that says why
		return s.renderDatabases(w, r, http.StatusConflict, site, nil, databasesTab{})
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="simple-panel-ca.pem"`)
	_, _ = io.WriteString(w, certificate) // unless the visitor has left
	return nil
}

// job is the request to the agent. The server is only restarted if the question has said so.
func (req directRequest) job() api.DBRemote {
	return api.DBRemote{Site: req.site.Spec.Domain, Name: req.db.Name, ID: req.db.ID, Kind: req.db.Kind, Off: len(req.from) == 0, From: req.from, ReadOnly: req.readOnly, Restart: req.outside.Restart}
}

// prepareDirect checks everything about turning direct access on, or about changing it if it is on.
func (s *server) prepareDirect(on bool) prepare {
	return func(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
		req, ok, err := s.directChangeOf(w, r, on)
		if !ok {
			return nil, false, err
		}
		visitOf(r).needsCode = req.opens()
		return req.question(), true, nil
	}
}

// confirmedDirect is directChangeOf for what somebody has confirmed.
func (s *server) confirmedDirect(w http.ResponseWriter, r *http.Request, on bool) (req directRequest, ok bool, err error) {
	if req, ok, err = s.directChangeOf(w, r, on); !ok {
		return req, false, err
	}
	if v := visitOf(r); !v.confirms(req.question()) || req.opens() && !v.needsCode { // since a moment ago
		return req, false, s.renderDatabases(w, r, http.StatusConflict, req.site, texts.Of("sites_databases.direct_other", "name", req.db.Name), databasesTab{})
	}
	return req, true, nil
}

// turnOnDirect runs after prepareDirect and with a valid code. The first time, the page shows a password, which the account gets while it
// is still locked. It stays when the access is turned off for a while.
func (s *server) turnOnDirect(w http.ResponseWriter, r *http.Request) error {
	req, ok, err := s.confirmedDirect(w, r, false)
	if !ok {
		return err
	}
	title := texts.Of("titles.direct_on", "name", req.db.Name, "site", req.site.Spec.Name())
	if req.db.Remote != nil {
		return s.startJob(w, r, api.OpDBRemote, req.job(), title)
	}
	secret, err := s.directPassword(w, r, req)
	if secret == nil {
		return err
	}
	if secret.Job, err = s.addJob(r, api.OpDBRemote, req.job(), title); err != nil { // the password counts already, and nobody else has it
		s.Log.Error("cannot turn on direct access to a database", "site", req.site.Spec.Name().String(), "database", req.db.Name.String(), "error", err)
		return s.renderDatabases(w, r, http.StatusInternalServerError, req.site, texts.Of("sites_databases.direct_not_queued"), databasesTab{Secret: secret})
	}
	return s.renderDatabases(w, r, http.StatusOK, req.site, nil, databasesTab{Secret: secret})
}

// changeDirect runs after prepareDirect, with a code if that opens anything.
func (s *server) changeDirect(w http.ResponseWriter, r *http.Request) error {
	req, ok, err := s.confirmedDirect(w, r, true)
	if !ok {
		return err
	}
	return s.startJob(w, r, api.OpDBRemote, req.job(), texts.Of("titles.direct_change", "name", req.db.Name, "site", req.site.Spec.Name()))
}

// turnOffDirect asks nothing: it takes nobody anything that he cannot have again.
func (s *server) turnOffDirect(w http.ResponseWriter, r *http.Request) error {
	req, ok, err := s.directOf(w, r, true, isOpen)
	if !ok {
		return err
	}
	return s.startJob(w, r, api.OpDBRemote, req.job(), texts.Of("titles.direct_off", "name", req.db.Name, "site", req.site.Spec.Name()))
}

// hasPassword reports whether there is one for direct access, also while that is off: it stays for the next time.
func hasPassword(db api.Database) bool { return db.Remote != nil }

// prepareDirectPassword checks everything about a new password for direct access except the code.
func (s *server) prepareDirectPassword(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	req, ok, err := s.directOf(w, r, false, hasPassword)
	if !ok {
		return nil, false, err
	}
	description = texts.Of("sites_databases.ask_direct_new_password", "name", req.db.Name, "site", req.site.Spec.Name())
	if isOpen(req.db) {
		description = texts.Lines(description, texts.Of("sites_databases.ask_cut_off"))
	}
	return description, true, nil
}

// resetDirectPassword runs after prepareDirectPassword and with a valid code.
func (s *server) resetDirectPassword(w http.ResponseWriter, r *http.Request) error {
	req, ok, err := s.directOf(w, r, false, hasPassword)
	if !ok {
		return err
	}
	secret, err := s.directPassword(w, r, req)
	if secret == nil {
		return err
	}
	return s.renderDatabases(w, r, http.StatusOK, req.site, nil, databasesTab{Secret: secret})
}

// directPassword asks the agent for a new password. It returns nil if there is none, and has answered or returns an error then.
func (s *server) directPassword(w http.ResponseWriter, r *http.Request, req directRequest) (*dbSecret, error) {
	password, status, problem := s.secretFromAgent(r, api.OpDBRemotePassword, req.site, req.db.Name,
		api.DBReset{Site: req.site.Spec.Domain, Name: req.db.Name, ID: r.PostForm.Get("id"), Passwords: passwordsOf(req.db)}, texts.Of("sites_databases.maybe_changed"))
	if problem.Text != nil {
		return nil, s.renderDatabases(w, r, status, req.site, problem.Text, databasesTab{})
	}
	name, direct := req.db.Name.String(), directServerOf(req.list, req.db.Kind)
	return &dbSecret{Title: texts.Of("sites_databases.direct_to", "name", name), Name: name, User: api.RemoteUser(name), Password: password, Kind: req.db.Kind, Direct: &direct}, nil
}
