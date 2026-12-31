package web

import (
	"cmp"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The password that nginx asks for in front of the sign-in, on the page about the server. The form is that of the tab Access of
// a site. The panel does not keep whether there is one: the server knows it, and root can change it as well.

// gateForm is the form for it.
type gateForm struct {
	User      string
	Except    string                // as typed: the addresses that are not asked for it
	Errors    map[string]texts.Text // by field
	CodeError texts.Text
	Open      bool // it has come back
	Typed     bool // with a new password, which is not sent back, so that an empty field does not keep the present one
	Changed   bool // the list is another one than now

	Opens []texts.Text // what it says before somebody confirms it, see unread
	Read  string
}

// Access says how the server has it, or nil if that is not known.
func (v machineView) Access() *api.PanelAccess {
	if v.Settings == nil {
		return nil
	}
	return v.Settings.Access
}

// GateUser is the name that the form begins with: the present one, or none. Whatever the panel proposed, everybody could guess.
func (v machineView) GateUser() string {
	if access := v.Access(); !v.Gate.Open && access != nil && len(access.Users) > 0 {
		return access.Users[0]
	}
	return v.Gate.User
}

// GateExcept are the addresses that the form begins with, one in each line.
func (v machineView) GateExcept() string {
	if access := v.Access(); !v.Gate.Open && access != nil {
		return strings.Join(blockedNames(access.Except), "\n")
	}
	return v.Gate.Except
}

func (s *server) renderGate(w http.ResponseWriter, r *http.Request, status int, notice texts.Text, form gateForm) error {
	form.Open = true
	return s.renderMachine(w, r, status, machineView{Notice: notice, Gate: form})
}

// newGate reads the form. ok is false if it has answered. How the server has it now counts for what the form opens, so without that
// nothing is changed. The page has no form then either.
func (s *server) newGate(w http.ResponseWriter, r *http.Request) (form gateForm, gate api.PanelGate, ok bool, err error) {
	now, err := s.gateNow(r)
	if err != nil {
		return form, gate, false, s.renderServer(w, r, http.StatusServiceUnavailable, texts.Of("server.no_answer_nothing_written", "problem", aboutAgent(err)))
	}
	form = gateForm{User: strings.TrimSpace(r.PostForm.Get("user")), Except: r.PostForm.Get("except"), Errors: map[string]texts.Text{}}
	if problem := userNameProblem(form.User); problem != nil {
		form.Errors["user"] = problem
	}
	except, wrong, err := parseNetworks(form.Except)
	if errors.Is(err, ident.ErrEverybody) { // the check names its kind
		everybody := netip.IPv4Unspecified()
		if strings.Contains(wrong, ":") {
			everybody = netip.IPv6Unspecified()
		}
		except, err = []netip.Prefix{netip.PrefixFrom(everybody, 0)}, nil
	}
	if err == nil {
		err = api.CheckGateExcept(except)
	}
	if err != nil {
		form.Errors["except"] = ruleText(err)
	} else {
		form.ask(r, now, except)
	}
	password := r.PostForm.Get("password")
	form.Typed = password != "" || r.PostForm.Get("password_typed") != ""
	switch {
	case password == "" && form.Typed:
		form.Errors["password"] = passwordAgain
	case password == "" && now.Gate: // it stays
	case password == "":
		form.Errors["password"] = texts.Of("sites_access.password_missing")
	default:
		if err := api.CheckGatePassword(password); err != nil {
			form.Errors["password"] = ruleText(err)
		} else if len(form.Errors) > 0 {
			form.Errors["password"] = passwordAgain
		}
	}
	if len(form.Errors) > 0 {
		return form, gate, false, s.renderGate(w, r, http.StatusUnprocessableEntity, nil, form)
	}
	return form, api.PanelGate{Auth: &api.BasicAuth{User: form.User}, Except: except}, true, nil
}

// gateNow returns how the server has it.
func (s *server) gateNow(r *http.Request) (api.PanelAccess, error) {
	settings, err := callAgent[api.ServerSettings](r.Context(), s, api.OpServerSettings, struct{}{})
	if err != nil {
		return api.PanelAccess{}, err
	}
	if settings.Access == nil {
		return api.PanelAccess{}, errors.New("the agent does not know it")
	}
	return *settings.Access, nil
}

// ask has the form say which addresses are not asked any more. If there is no password yet, nobody is asked now, and nothing opens.
func (f *gateForm) ask(r *http.Request, now api.PanelAccess, except []netip.Prefix) {
	f.Changed = !slices.Equal(except, now.Except)
	if !now.Gate {
		return
	}
	added := slices.DeleteFunc(slices.Clone(except), func(network netip.Prefix) bool {
		return slices.ContainsFunc(now.Except, func(n netip.Prefix) bool { return n.Bits() <= network.Bits() && n.Contains(network.Addr()) })
	})
	if len(added) > 0 {
		f.Opens = []texts.Text{texts.Of("server.ask_gate_except", "addresses", plain(blockedNames(added)))}
		f.Read = readID(r, f.description())
	}
}

// description is what a code confirms.
func (f *gateForm) description() texts.Text {
	return texts.Lines(append([]texts.Text{texts.Of("server.ask_gate", "user", f.User)}, f.Opens...)...)
}

// prepareGate checks everything about a new password except the code. The form itself says what happens. If more addresses are
// not asked for it, it comes back with them first, as the form for the password of a site does.
func (s *server) prepareGate(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	form, _, ok, err := s.newGate(w, r)
	if !ok {
		return nil, false, err
	}
	switch {
	case !unread(r, form.Opens, form.description()):
		return form.description(), true, nil
	case r.PostForm.Get(confirmPasskeyField) == beginPasskey: // the script sends the form then
		askBrowser(w, []byte(`{"ask":true}`))
		return nil, false, nil
	}
	if r.PostForm.Get("password") != "" {
		form.Errors["password"] = passwordAgain
	}
	return nil, false, s.renderGate(w, r, http.StatusConflict, texts.Of("common.also_opens"), form)
}

// askGateAgain shows the form again if the code is missing or wrong.
func (s *server) askGateAgain(w http.ResponseWriter, r *http.Request, status int, codeError texts.Text) error {
	form, _, ok, err := s.newGate(w, r)
	if !ok {
		return err
	}
	form.CodeError = codeError
	if r.PostForm.Get("password") != "" {
		form.Errors["password"] = passwordAgain
	}
	return s.renderGate(w, r, status, nil, form)
}

// setGate runs after prepareGate and with a valid code. As for a site, the agent hashes the password directly: what goes through
// the job queue is stored.
func (s *server) setGate(w http.ResponseWriter, r *http.Request) error {
	form, gate, ok, err := s.newGate(w, r)
	password := r.PostForm.Get("password")
	r.PostForm.Del("password")
	if !ok {
		return err
	}
	if len(form.Opens) > 0 && !visitOf(r).confirms(form.description()) { // since a moment ago
		if password != "" {
			form.Errors["password"] = passwordAgain
		}
		return s.renderGate(w, r, http.StatusConflict, texts.Of("common.also_opens"), form)
	}
	title := texts.Of("titles.gate_except", "user", form.User)
	if password != "" { // otherwise the present one stays
		title = texts.Of("titles.gate", "user", form.User)
		if gate.Auth.Hash, err = s.hashSitePassword(r.Context(), password); err != nil {
			s.Log.Warn("the password in front of the panel was not hashed", "error", err)
			form.Errors["password"] = passwordAgain
			return s.renderGate(w, r, http.StatusBadGateway, texts.Of("sites_access.not_hashed"), form)
		}
	}
	if err := s.startJob(w, r, api.OpPanelGate, gate, title); err != nil {
		return err
	}
	if form.Changed { // the title of the job does not have them
		s.audit(r, visitOf(r).session.Login, "panel.gate.except", cmp.Or(strings.Join(blockedNames(gate.Except), " "), "none"), "requested")
	}
	return nil
}

func (s *server) prepareGateRemoval(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	return texts.Of("server.ask_gate_off"), true, nil
}

// removeGate runs after prepareGateRemoval and with a valid code.
func (s *server) removeGate(w http.ResponseWriter, r *http.Request) error {
	return s.startJob(w, r, api.OpPanelGate, api.PanelGate{Off: true}, texts.Of("titles.gate_off"))
}
