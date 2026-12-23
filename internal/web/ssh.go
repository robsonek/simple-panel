package web

import (
	"context"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// sshPause is how long pages do without the SSH status after the agent did not
// answer. Otherwise an agent that hangs, for example while it finishes its work
// before an upgrade, would delay every page.
const sshPause = 30 * time.Second

// sshStatus asks the agent who can log in over SSH. If that is not known, it
// returns the zero value.
func (s *server) sshStatus(ctx context.Context) api.SSHStatus {
	s.sshMu.Lock()
	wait := time.Now().Before(s.sshAskAfter)
	s.sshMu.Unlock()
	if wait {
		return api.SSHStatus{}
	}
	status, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	if err != nil {
		s.sshMu.Lock()
		s.sshAskAfter = time.Now().Add(sshPause)
		s.sshMu.Unlock()
	}
	return status.SSH
}
