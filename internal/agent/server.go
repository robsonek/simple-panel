package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// SetupPath is where "simple-panel setup" keeps what it was told. The agent only
// reads there.
const SetupPath = configDir + "/setup.json"

// maxExceptions is how many exceptions of the SSH server every page lists.
const maxExceptions = 5

// serverStatus implements api.OpServerStatus.
func (a *Agent) serverStatus(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServerStatus, error) {
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		// Only sshd itself can say that its files are wrong. The question can also be cut
		// off, or not be asked at all.
		if exit := (*sysrun.ExitError)(nil); ctx.Err() != nil || !errors.As(err, &exit) || exit.Code < 0 {
			return api.ServerStatus{}, rpc.Failed("cannot read the configuration of the SSH server", err)
		}
		slog.Error("cannot read the configuration of the SSH server", "error", err)
		return api.ServerStatus{SSH: api.SSHStatus{Broken: true}}, nil
	}
	status := api.SSHStatus{Passwords: conf.Passwords(), Root: conf.Root, Port: conf.Ports()[0]}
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
	return api.ServerStatus{SSH: status, MemoryMB: a.memoryMB()}, nil
}

// memoryMB returns the RAM of the server, or 0 if it cannot be read. The web
// process cannot see it itself: its service hides that part of /proc.
func (a *Agent) memoryMB() int {
	data, err := os.ReadFile(a.at("/proc/meminfo"))
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "MemTotal:" {
			kB, _ := strconv.Atoi(fields[1])
			return kB / 1024
		}
	}
	return 0
}

// panelSetup is what the agent needs of SetupPath. Before the setup it is empty.
type panelSetup struct {
	Domain ident.Domain `json:",omitzero"` // at which the panel answers, or unset
	Email  string       // for Let's Encrypt
	// Finished: the setup has done everything at least once.
	Finished bool
}

func (a *Agent) panelSetup() (panelSetup, error) {
	var setup panelSetup
	data, err := os.ReadFile(a.at(SetupPath))
	if errors.Is(err, fs.ErrNotExist) {
		return setup, nil
	}
	if err != nil {
		return setup, err
	}
	if err := json.Unmarshal(data, &setup); err != nil {
		return panelSetup{}, fmt.Errorf("%s: %w", SetupPath, err)
	}
	return setup, nil
}
