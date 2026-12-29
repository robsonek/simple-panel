package web

import (
	"cmp"
	"net/http"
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
	Errors    map[string]texts.Text // by field
	CodeError texts.Text
	Open      bool // it has come back
}

// Access says how the server has it, or nil if that is not known.
func (v machineView) Access() *api.PanelAccess {
	if v.Settings == nil {
		return nil
	}
	return v.Settings.Access
}

// PanelName is the address of the panel at its domain, or "" if it has none.
func (v machineView) PanelName() string {
	if v.Server == nil || v.Server.Panel == (ident.Domain{}) {
		return ""
	}
	return "https://" + v.Server.Panel.String()
}

// GateUser is the name that the form begins with.
func (v machineView) GateUser() string {
	if access := v.Access(); v.Gate.User == "" && access != nil && len(access.Users) > 0 {
		return access.Users[0]
	}
	return cmp.Or(v.Gate.User, "panel")
}

func (s *server) renderGate(w http.ResponseWriter, r *http.Request, status int, notice texts.Text, form gateForm) error {
	form.Open = true
	return s.renderMachine(w, r, status, machineView{Notice: notice, Gate: form})
}

// gateBusy answers a request while the password is being changed: the last of two forms would not have to be the one that
// counts.
func (s *server) gateBusy(w http.ResponseWriter, r *http.Request) (busy bool, err error) {
	pending, err := s.Store.PendingJobs(r.Context(), api.OpPanelGate)
	if err != nil || len(pending) == 0 {
		return false, err
	}
	return true, s.renderServer(w, r, http.StatusConflict, texts.Of("server.gate_changing"))
}

// prepareGate checks everything about a new password except the code. The form itself says what happens.
func (s *server) prepareGate(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	if busy, err := s.gateBusy(w, r); busy || err != nil {
		return nil, false, err
	}
	form := gateForm{User: strings.TrimSpace(r.PostForm.Get("user")), Errors: map[string]texts.Text{}}
	if err := api.CheckSiteUser(form.User); err != nil {
		form.Errors["user"] = ruleText(err)
	}
	if password := r.PostForm.Get("password"); password == "" {
		form.Errors["password"] = texts.Of("sites_access.password_missing")
	} else if err := api.CheckGatePassword(password); err != nil {
		form.Errors["password"] = ruleText(err)
	} else if len(form.Errors) > 0 {
		form.Errors["password"] = passwordAgain
	}
	if len(form.Errors) > 0 {
		return nil, false, s.renderGate(w, r, http.StatusUnprocessableEntity, nil, form)
	}
	return texts.Of("server.ask_gate", "user", form.User), true, nil
}

// askGateAgain shows the form again if the code is missing or wrong.
func (s *server) askGateAgain(w http.ResponseWriter, r *http.Request, status int, codeError texts.Text) error {
	return s.renderGate(w, r, status, nil, gateForm{
		User: strings.TrimSpace(r.PostForm.Get("user")), CodeError: codeError, Errors: map[string]texts.Text{"password": passwordAgain},
	})
}

// setGate runs after prepareGate and with a valid code. As for a site, the agent hashes the password directly: what goes through
// the job queue is stored.
func (s *server) setGate(w http.ResponseWriter, r *http.Request) error {
	password := r.PostForm.Get("password")
	r.PostForm.Del("password")
	auth := api.BasicAuth{User: strings.TrimSpace(r.PostForm.Get("user"))}
	var err error
	if auth.Hash, err = s.hashSitePassword(r.Context(), password); err != nil {
		s.Log.Warn("the password in front of the panel was not hashed", "error", err)
		return s.renderGate(w, r, http.StatusBadGateway, texts.Of("sites_access.not_hashed"), gateForm{User: auth.User})
	}
	return s.startJob(w, r, api.OpPanelGate, api.PanelGate{Auth: &auth}, texts.Of("titles.gate", "user", auth.User))
}

func (s *server) prepareGateRemoval(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	if busy, err := s.gateBusy(w, r); busy || err != nil {
		return nil, false, err
	}
	return texts.Of("server.ask_gate_off"), true, nil
}

// removeGate runs after prepareGateRemoval and with a valid code.
func (s *server) removeGate(w http.ResponseWriter, r *http.Request) error {
	return s.startJob(w, r, api.OpPanelGate, api.PanelGate{}, texts.Of("titles.gate_off"))
}
