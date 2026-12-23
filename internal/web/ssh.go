package web

import (
	"context"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// sshPause is how long pages say that the SSH state is unknown, without asking
// again, after the agent did not answer. Otherwise an agent that hangs, for example while it finishes its work
// before an upgrade, would delay every page.
const sshPause = 30 * time.Second

// sshStatus asks the agent who can log in over SSH.
func (s *server) sshStatus(ctx context.Context) (status api.SSHStatus, known bool) {
	s.sshMu.Lock()
	wait := time.Now().Before(s.sshAskAfter)
	s.sshMu.Unlock()
	if wait {
		return api.SSHStatus{}, false
	}
	server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	if err != nil && ctx.Err() == nil { // not because the client has left
		s.sshMu.Lock()
		s.sshAskAfter = time.Now().Add(sshPause)
		s.sshMu.Unlock()
	}
	return server.SSH, err == nil
}
