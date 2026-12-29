package web

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"rsc.io/qr"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

type setupForm struct {
	Reset     bool   // of an existing account
	Fixed     bool   // the link is for this login
	Login     string // that of the link, or what the user typed
	Secret    string // the TOTP secret in groups of four
	QR        template.URL
	ExpiresAt time.Time
	Error     texts.Text            // about the form as a whole
	Errors    map[string]texts.Text // by field
}

func (s *server) setupPage(w http.ResponseWriter, r *http.Request) error {
	pending, err := s.Auth.PendingSetup(r.Context(), r.PathValue("token"))
	if err != nil {
		return setupError(err)
	}
	return s.renderSetup(w, r, http.StatusOK, pending, setupForm{Login: pending.Login})
}

// setup creates or resets an account and shows its recovery codes. They are in
// the answer to the POST request because they cannot be read again.
func (s *server) setup(w http.ResponseWriter, r *http.Request) error {
	pending, err := s.Auth.PendingSetup(r.Context(), r.PathValue("token"))
	if err != nil {
		if errors.Is(err, auth.ErrSetupToken) {
			// Not in the audit log, which anybody could fill this way. The other log could lose the lines about failed
			// sign-ins if there were too many of these.
			s.wrongLinks.add(store.AuditEntry{At: time.Now(), Action: "invalid setup link", Addr: visitOf(r).addr.String(), Result: "refused"})
		}
		return setupError(err)
	}
	form := setupForm{Login: r.PostForm.Get("login")}
	again := func(status int) error { return s.renderSetup(w, r, status, pending, form) }

	password := r.PostForm.Get("password")
	if password != r.PostForm.Get("password2") {
		form.Errors = map[string]texts.Text{"password2": texts.Of("common.passwords_differ")}
		return again(http.StatusUnprocessableEntity)
	}
	action := "account.create"
	if pending.Reset {
		action = "account.reset"
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout)
	defer cancel()
	codes, account, err := s.Auth.RedeemSetupToken(ctx, r.PathValue("token"), form.Login, password, r.PostForm.Get("code"))
	if err == nil {
		s.audit(r, actor(account), action, actor(account), resultOK)
		return s.render(w, r, http.StatusOK, "recovery", texts.Of("recovery.title"), codes)
	}
	fields := map[error]string{
		auth.ErrInvalidLogin: "login", auth.ErrLoginTaken: "login",
		auth.ErrPasswordLength: "password", auth.ErrSetupCode: "code",
	}
	if field, ok := fields[err]; ok {
		if errors.Is(err, auth.ErrSetupCode) {
			s.audit(r, actor(account), action, actor(account), resultWrongCode)
		}
		form.Errors = map[string]texts.Text{field: aboutAuth(err)}
		return again(http.StatusUnprocessableEntity)
	}
	if status, message, result, ok := refusal(ctx, err, nil); ok {
		s.audit(r, actor(account), action, actor(account), result)
		form.Error = message
		return again(status)
	}
	return setupError(err)
}

func setupError(err error) error {
	if errors.Is(err, auth.ErrSetupToken) {
		return &statusError{http.StatusNotFound, texts.Of("setup.link_gone")}
	}
	return err
}

func (s *server) renderSetup(w http.ResponseWriter, r *http.Request, status int, pending auth.PendingSetup, form setupForm) error {
	form.Reset, form.Fixed = pending.Reset, pending.Login != ""
	if form.Fixed {
		form.Login = pending.Login
	}
	form.ExpiresAt = pending.ExpiresAt
	form.Secret = groups(pending.TOTP.Text())

	// The name of the server tells entries of several panels apart in the app.
	name := r.Host
	if host, _, err := net.SplitHostPort(r.Host); err == nil {
		name = host
	}
	if pending.Login != "" {
		name = pending.Login + "@" + name
	}
	code, err := qr.Encode(pending.TOTP.URI("simple-panel", name), qr.M)
	if err != nil {
		return fmt.Errorf("QR code: %w", err)
	}
	form.QR = template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()))

	title := texts.Of("setup.title")
	if form.Reset {
		title = texts.Of("setup.title_reset")
	}
	return s.render(w, r, status, "setup", title, form)
}

// groups splits text into groups of four characters.
func groups(text string) string {
	var parts []string
	for part := range slices.Chunk([]byte(text), 4) {
		parts = append(parts, string(part))
	}
	return strings.Join(parts, " ")
}
