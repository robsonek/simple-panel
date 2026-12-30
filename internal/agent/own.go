package agent

import (
	"context"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// serverAddresses implements api.OpServerAddresses.
func (a *Agent) serverAddresses(context.Context, struct{}, rpc.Progress) (api.ServerAddresses, error) {
	own, err := ownNetworks()
	return api.ServerAddresses{Own: own}, err
}
