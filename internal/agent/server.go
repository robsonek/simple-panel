package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// SetupPath is where "simple-panel setup" keeps what it was told. The agent only
// reads the domain of the panel there.
const SetupPath = configDir + "/setup.json"

// maxExceptions is how many exceptions of the SSH server every page lists.
const maxExceptions = 5

// serverStatus implements api.OpServerStatus.
func (a *Agent) serverStatus(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServerStatus, error) {
	conf, err := sshd.Effective(ctx, a.run)
	var exit *sysrun.ExitError
	if errors.As(err, &exit) && exit.Code > 0 && ctx.Err() == nil { // not ended by a signal, as at the end of the agent
		slog.Error("cannot read the configuration of the SSH server", "error", err)
		return api.ServerStatus{SSH: api.SSHStatus{Broken: true}}, nil
	}
	if err != nil {
		return api.ServerStatus{}, rpc.Failed("cannot read the configuration of the SSH server", err)
	}
	status := api.SSHStatus{Passwords: conf.Passwords(), Root: conf.Root}
	// sshd leaves out what only holds for some connections.
	lines, err := sshd.Lines(a.root)
	if err != nil {
		slog.Warn("cannot read the files of the SSH server", "error", err)
		status.Unclear = true
	}
	for _, line := range sshd.Exceptions(lines) {
		if len(status.Exceptions) == maxExceptions {
			status.Exceptions = append(status.Exceptions, "and more")
			break
		}
		status.Exceptions = append(status.Exceptions, line.InBlock())
	}
	if status.Stale, err = sshd.Stale(ctx, a.run, a.at("/")); err != nil {
		slog.Warn("cannot tell whether the SSH server has read its files", "error", err)
	}
	return api.ServerStatus{SSH: status}, nil
}

// panelDomain returns the domain at which the panel answers, or "".
func (a *Agent) panelDomain() (string, error) {
	data, err := os.ReadFile(a.at(SetupPath))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var setup struct{ Domain string }
	if err := json.Unmarshal(data, &setup); err != nil {
		return "", fmt.Errorf("%s: %w", SetupPath, err)
	}
	return setup.Domain, nil
}
