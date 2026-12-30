package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// The password that nginx asks for in front of the panel. Whether it does is in the record of the
// setup, and the virtual host is made from that, see PanelHost.

func gateFile(auth api.BasicAuth, webGID int) file {
	return file{path: PanelPasswords, data: []byte(auth.User + ":" + auth.Hash + "\n"), mode: 0o640, gid: webGID}
}

// changeGate implements api.OpPanelGate. It holds SetupLock, because the commands of root write the
// same record.
func (a *Agent) changeGate(ctx context.Context, req api.PanelGate, p rpc.Progress) (struct{}, error) {
	if err := req.Check(); err != nil {
		return struct{}{}, rpc.Invalid(err.Error())
	}
	waiting, begin := rpc.Waiting(ctx)
	releaseSetup, err := a.acquireWithin(waiting, SetupLock, changeLockWait)
	if err == nil {
		defer releaseSetup()
		var release func()
		if release, err = a.acquireWithin(waiting, changeLock, changeLockWait); err == nil {
			defer release()
		}
	}
	if gone := begin(); gone != nil {
		return struct{}{}, gone
	}
	if err != nil {
		return struct{}{}, rpc.Failed("another command is changing this server, try again in a moment", err)
	}
	return struct{}{}, a.setGate(telling(ctx, p), req, p)
}

// setGate gives the gate a user name and a password, or takes it away without them. The password comes
// before the virtual host that asks for it and goes after it, and the record before both: whatever
// is cut off here, the agent makes the virtual host from the record when it starts.
func (a *Agent) setGate(ctx context.Context, req api.PanelGate, p rpc.Progress) error {
	auth := req.Auth
	setup, err := a.panelSetup()
	if err != nil {
		return err
	}
	if !setup.Finished {
		return rpc.Conflict("this server is not set up yet")
	}
	was := setup
	setup.NoGate, setup.Ungated = req.Off, req.Except
	host := panelVhostFile(setup)
	record, err := a.setupRecord(map[string]any{"NoGate": setup.NoGate, "Ungated": setup.Ungated})
	if err != nil {
		return err
	}
	files := []file{record, host}
	if auth != nil && auth.Hash == "" {
		if was.NoGate {
			return rpc.Invalid("there is no password yet that could stay")
		}
		if auth, err = a.presentGate(auth.User); err != nil {
			return err
		}
	}
	if auth != nil {
		webGID, err := a.webGID()
		if err != nil {
			return err
		}
		files = append([]file{gateFile(*auth, webGID)}, files...)
	}
	c, err := a.newChange(nginxMarker, files...)
	if err != nil {
		return err
	}
	if !c.pending() {
		return a.dropGatePassword(true)
	}
	unit, err := a.unitState(ctx, nginxService)
	if err != nil {
		return err
	}
	p("Changing what nginx asks for")
	used := true
	err = a.commitNginxBase(ctx, c, unit.running(), func(ctx context.Context) (err error) {
		if unit.running() { // otherwise it reads the files when it starts
			used, err = a.rereadNginx(ctx)
		}
		return err
	}, func() error {
		if !used {
			return errNotReadYet
		}
		return a.dropGatePassword(used)
	})
	if errors.Is(err, errNotReadYet) { // the marker stays, so the page says that it is not certain
		if auth == nil {
			p("The present password stays until nginx has certainly read this. The agent finishes that by itself")
		}
		return nil
	}
	if err != nil {
		return rpc.Failed("the password in front of the panel was not changed: "+plain(err), err)
	}
	switch {
	case !unit.running():
		p("This is saved, but nginx does not run now, so nobody can reach the panel")
	case auth == nil:
		p("nginx asks for no password in front of the panel any more")
	case req.Auth.Hash == "":
		p("nginx does this now. The password is still the one from before")
	default:
		p("nginx asks for the new password now, also in pages that are open")
	}
	return nil
}

// presentGate returns the present password for a user name, which can be another one.
func (a *Agent) presentGate(user string) (*api.BasicAuth, error) {
	entries, err := a.gateEntries()
	if err != nil {
		return nil, err
	}
	if len(entries) != 1 {
		return nil, rpc.Conflict("the present password cannot stay, because there is none or more than one. Enter a new one")
	}
	return &api.BasicAuth{User: user, Hash: entries[0].Hash}, nil
}

// errNotReadYet leaves the marker of a change of nginx, so that the next look of the agent, or its next
// start, has nginx read the files once more.
var errNotReadYet = errors.New("it is not known yet whether nginx has read its files")

// dropGatePassword removes the password in front of the panel if nothing asks for it any more. That comes last:
// as long as nginx asks for it, nobody gets in without the file. used says whether nginx has certainly read the
// present virtual host. The caller holds changeLock.
func (a *Agent) dropGatePassword(used bool) error {
	setup, err := a.panelSetup()
	if err != nil || !setup.Finished || !setup.NoGate {
		return err
	}
	if there, err := a.exists(PanelPasswords); err != nil || !there {
		return err
	}
	if wrong, err := a.check(panelVhostFile(setup)); err != nil || wrong != "" { // somebody has it ask for one
		return err
	}
	if !used {
		return errNotReadYet
	}
	if err := a.remove(PanelPasswords); err != nil { // it harms nobody
		slog.Warn("the password in front of the panel is not used any more, but its file is still there", "error", err)
	}
	return nil
}

// ReadNginxLater has the agent finish what a command of root has changed, see errNotReadYet.
func ReadNginxLater(root string, owner func(uid, gid int) (int, int)) error {
	a := New(nil)
	a.root, a.owner = root, owner
	return a.mark(nginxMarker, markApply)
}

// panelAccess is for the page about the server.
func (a *Agent) panelAccess() (api.PanelAccess, error) {
	setup, err := a.panelSetup()
	if err != nil {
		return api.PanelAccess{}, err
	}
	access := api.PanelAccess{Gate: !setup.NoGate}
	if access.Gate {
		entries, err := a.gateEntries()
		if err != nil {
			return access, err
		}
		for _, entry := range entries {
			access.Users = append(access.Users, entry.User)
		}
		access.Except = setup.Ungated
	}
	wrong, err := a.check(panelVhostFile(setup))
	if err != nil {
		return access, err
	}
	unread, err := a.unfinished(nginxMarker)
	if err != nil {
		return access, err
	}
	access.Unclear = wrong != "" || unread != "" || access.Gate && len(access.Users) == 0
	return access, nil
}

// gateEntries returns the names and passwords that the gate takes. Root may have added others by hand.
func (a *Agent) gateEntries() (entries []api.BasicAuth, err error) {
	data, err := os.ReadFile(a.at(PanelPasswords))
	if os.IsNotExist(err) {
		return nil, nil // nobody gets in then
	}
	for line := range bytes.Lines(data) {
		if name, hash, ok := strings.Cut(strings.TrimSpace(string(line)), ":"); ok && name != "" && hash != "" && !strings.HasPrefix(name, "#") {
			entries = append(entries, api.BasicAuth{User: name, Hash: hash})
		}
	}
	return entries, err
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
