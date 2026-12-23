package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
)

// SetupPath is where "simple-panel setup" keeps what it was told. The agent only
// reads the domain of the panel there.
const SetupPath = configDir + "/setup.json"

// serverStatus implements api.OpServerStatus.
func (a *Agent) serverStatus(ctx context.Context, _ struct{}, _ rpc.Progress) (api.ServerStatus, error) {
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		return api.ServerStatus{}, rpc.Failed("cannot read the configuration of the SSH server", err)
	}
	return api.ServerStatus{SSH: api.SSHStatus{Passwords: conf.Passwords(), Root: conf.Root}}, nil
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
