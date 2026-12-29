package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// emailMarker, which is no domain, is there while the account at Let's Encrypt may have another
// address than the record.
const emailMarker = "email"

// accountLimit is for certbot, which only asks Let's Encrypt for a small change.
const accountLimit = time.Minute

// changeEmail implements api.OpTLSEmail.
func (a *Agent) changeEmail(ctx context.Context, req api.TLSEmail, p rpc.Progress) (struct{}, error) {
	waiting, begin := rpc.Waiting(ctx)
	release, err := a.acquireWithin(waiting, SetupLock, changeLockWait)
	if err == nil {
		defer release()
	}
	if gone := begin(); gone != nil {
		return struct{}{}, gone
	}
	if err != nil {
		return struct{}{}, rpc.Failed("a command of simple-panel is changing this server, try again once it has ended", err)
	}
	if err := a.oncePer("the e-mail address was changed", maxEmails, ". Until then, run on the server: sudo simple-panel email ADDRESS"); err != nil {
		return struct{}{}, err
	}
	return struct{}{}, a.setEmail(ctx, req.Email, p)
}

// SetEmail does that for a command of root that holds SetupLock.
func SetEmail(ctx context.Context, r sysrun.Runner, email ident.Email, p rpc.Progress) error {
	return New(r).setEmail(ctx, email, p)
}

// setEmail records the address for new accounts and then gives it to the present account of
// certbot, if there is one. The second part is done also if the record has the address already,
// because an earlier attempt may have got no further.
func (a *Agent) setEmail(ctx context.Context, email ident.Email, p rpc.Progress) error {
	record, err := a.setupRecord(map[string]any{"Email": email})
	if err != nil {
		return err
	}
	if err := a.mark(emailMarker, markApply); err != nil {
		return err
	}
	p("Saving the address for new certificates")
	if err := a.writeFile(record); err != nil {
		return err
	}
	if err := a.updateAccount(ctx, email, p); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return rpc.Failed("the address is saved, but it is not certain that the account at Let's Encrypt has it. Try again later. The reason: "+plain(err), err)
	}
	return a.remove(markerPath(emailMarker))
}

// setupRecord returns the record of the setup with other values. The caller holds SetupLock.
func (a *Agent) setupRecord(values map[string]any) (file, error) {
	data, err := os.ReadFile(a.at(SetupPath))
	if err != nil {
		return file{}, rpc.Failed("this server is not set up yet", err)
	}
	var record map[string]json.RawMessage // most of it is only known to the setup
	if err := json.Unmarshal(data, &record); err != nil {
		return file{}, fmt.Errorf("%s: %w", SetupPath, err)
	}
	for name, value := range values {
		if record[name], err = json.Marshal(value); err != nil {
			return file{}, err
		}
	}
	data, err = json.MarshalIndent(record, "", "  ")
	return file{path: SetupPath, data: append(data, '\n'), mode: 0o600}, err
}

func (a *Agent) updateAccount(ctx context.Context, email ident.Email, p rpc.Progress) error {
	// First of all: the order of the first certificate makes the account, with the address from
	// before if it has begun before.
	p("Waiting until no certificate is being ordered")
	release, err := a.acquireWithin(ctx, certbotLock, orderLimit)
	if err != nil {
		return errors.New("a certificate is being ordered right now")
	}
	defer release()
	server, err := a.acmeServer()
	if err != nil {
		return err
	}
	if ok, err := a.hasAccount(server); err != nil {
		return err
	} else if !ok {
		p("There is no account at Let's Encrypt yet. It is made with the first certificate, with this address.")
		return nil
	}
	if ok, err := a.exists(certbot); err != nil {
		return err
	} else if !ok {
		return errors.New("certbot is not installed on this server")
	}
	p("Changing the account at Let's Encrypt")
	ctx, cancel := context.WithTimeout(ctx, accountLimit)
	defer cancel()
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: certbot, Args: []string{"update_account", "--non-interactive", "--agree-tos", "--email=" + email.String(), "--server", server}})
	output := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
	a.toJournal(ctx, certbotLog, output)
	var exit *sysrun.ExitError
	switch {
	case errors.As(err, &exit) && strings.Contains(output, "Another instance of Certbot is already running"):
		return errors.New("certbot is at work")
	case errors.As(err, &exit):
		return errors.New(explainOutput(output))
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("Let's Encrypt does not answer")
	}
	return err
}

// hasAccount reports whether certbot has an account at an ACME server.
func (a *Agent) hasAccount(server string) (bool, error) {
	u, err := url.Parse(server)
	if err != nil {
		return false, err
	}
	accounts, err := filepath.Glob(filepath.Join(a.at(letsencryptDir+"/accounts"), u.Host, u.Path, "*", "regr.json"))
	return len(accounts) > 0, err
}
