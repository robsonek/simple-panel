package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func TestTheEmailForLetsEncryptCanChange(t *testing.T) {
	s := newTLS(t)
	s.write(SetupPath, `{"Domain": "panel.example", "Email": "old@example.com", "AdminUser": "admin", "Replaced": [{"User": "x"}], "Finished": true}`)
	s.write(certbot, "")
	var calls [][]string
	refuse := ""
	s.certbot = func(c sysruntest.Call) (sysrun.Result, error) {
		calls = append(calls, c.Args)
		if refuse != "" {
			return sysrun.Result{Stderr: refuse}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: refuse}
		}
		return sysrun.Result{}, nil
	}
	change := func(address string) error {
		email, err := ident.ParseEmail(address)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.changeEmail(t.Context(), api.TLSEmail{Email: email}, func(string) {})
		return err
	}
	saved := func() string {
		var record map[string]any
		if err := json.Unmarshal([]byte(s.read(SetupPath)), &record); err != nil {
			t.Fatal(err)
		}
		if record["AdminUser"] != "admin" || record["Domain"] != "panel.example" || record["Finished"] != true || record["Replaced"] == nil {
			t.Errorf("something else of the record is gone: %v", record)
		}
		return record["Email"].(string)
	}
	// There is no account before the first certificate.
	if err := change("new@example.com"); err != nil || saved() != "new@example.com" || len(calls) > 0 {
		t.Errorf("without an account: %v, %q, %q", err, saved(), calls)
	}
	s.write(letsencryptDir+"/accounts/acme-staging.example/directory/abc/regr.json", "{}")
	if err := change("new@example.com"); err != nil || len(calls) > 0 {
		t.Errorf("with an account at another server: %v, %q", err, calls)
	}
	s.write(letsencryptDir+"/accounts/acme-v02.api.letsencrypt.org/directory/abc/regr.json", "{}")
	refuse = "An unexpected error occurred: Connection refused"
	if err := change("newer@example.com"); err == nil || !strings.Contains(err.Error(), "it is not certain that the account at Let's Encrypt has it") || !strings.Contains(err.Error(), "cannot reach Let's Encrypt") || saved() != "newer@example.com" {
		t.Errorf("without an answer: %v, %q", err, saved())
	}
	// The record has it already, but the account does not.
	calls, refuse = nil, ""
	if err := change("newer@example.com"); err != nil {
		t.Error(err)
	}
	want := []string{"update_account", "--non-interactive", "--agree-tos", "--email=newer@example.com", "--server", defaultACME}
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("certbot %q, want %q", calls, want)
	}
	if got := s.machine().Email; got != "newer@example.com" {
		t.Errorf("the page shows %q", got)
	}
	// Root can have written into the record what the panel refuses. The page still opens, certificates
	// are still ordered, and somebody can correct it.
	s.write(SetupPath, `{"Email": "-x@example.com", "Finished": true}`)
	if got := s.machine().Email; got != "-x@example.com" {
		t.Errorf("the page shows %q", got)
	}
	calls = nil
	if err := s.Agent.runCertbot(t.Context(), domain(t, "a.test"), []string{"a.test"}, defaultACME, s.machine().Email, false); err != nil || !slices.Contains(calls[0], "--email=-x@example.com") {
		t.Errorf("an order: %v, %q", err, calls)
	}
	s.write(SetupPath, `{"Domain": "panel.example", "Email": "newer@example.com", "AdminUser": "admin", "Replaced": [{"User": "x"}], "Finished": true}`)

	// A command of root has the record in memory and would write its own again.
	release, err := s.acquire(t.Context(), SetupLock)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	email, err := ident.ParseEmail("x@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.changeEmail(ctx, api.TLSEmail{Email: email}, func(string) {}); err == nil || saved() != "newer@example.com" {
		t.Errorf("while the setup runs: %v, %q", err, saved())
	}
}

// The first certificate can be on its way with the previous address. Its account comes later, and
// has to get the new one.
func TestAnAccountThatIsBeingMadeGetsTheNewEmail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		s.write(SetupPath, `{"Email": "old@example.com", "Finished": true}`)
		s.write(certbot, "")
		var calls [][]string
		s.certbot = func(c sysruntest.Call) (sysrun.Result, error) {
			calls = append(calls, c.Args)
			return sysrun.Result{}, nil
		}
		release, err := s.acquire(t.Context(), certbotLock)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(time.Minute, func() {
			s.write(letsencryptDir+"/accounts/acme-v02.api.letsencrypt.org/directory/abc/regr.json", "{}")
			release()
		})
		email, err := ident.ParseEmail("new@example.com")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.changeEmail(t.Context(), api.TLSEmail{Email: email}, quiet); err != nil || len(calls) != 1 || !slices.Contains(calls[0], "--email=new@example.com") {
			t.Errorf("%v, certbot %q", err, calls)
		}
	})
}

// The page has the address from the record. That Let's Encrypt has another one must not be lost
// with the job, nor that nobody knows the address.
func TestThePageKnowsWhetherTheEmailHasArrived(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, `{"Domain": "panel.test", "Email": "old@example.com", "Finished": true}`)
	s.write(letsencryptDir+"/accounts/acme-v02.api.letsencrypt.org/directory/abc/regr.json", "{}")
	email, err := ident.ParseEmail("new@example.com")
	if err != nil {
		t.Fatal(err)
	}
	change := func() error {
		_, err := s.changeEmail(t.Context(), api.TLSEmail{Email: email}, quiet)
		return err
	}
	if got := s.machine(); got.Panel.String() != "panel.test" {
		t.Errorf("the domain of the panel: %+v", got)
	}
	if got := s.machine(); got.EmailUnknown || got.EmailPending {
		t.Errorf("at first: %+v", got)
	}
	if err := change(); err == nil { // there is no certbot
		t.Fatal("no error")
	}
	if got := s.machine(); got.Email != "new@example.com" || !got.EmailPending {
		t.Errorf("the account has the previous one: %+v", got)
	}
	s.write(certbot, "")
	s.certbot = func(sysruntest.Call) (sysrun.Result, error) { return sysrun.Result{}, nil }
	if err := change(); err != nil {
		t.Fatal(err)
	}
	if got := s.machine(); got.EmailPending {
		t.Errorf("afterwards: %+v", got)
	}
	s.write(SetupPath, "{")
	if got := s.machine(); !got.EmailUnknown {
		t.Errorf("a record that nobody can read: %+v", got)
	}
}
