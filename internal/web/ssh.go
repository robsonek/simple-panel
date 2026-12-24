package web

import (
	"context"
	"errors"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// sshPause is how long pages say that the SSH state is unknown, without asking
// again, after the agent did not answer. Otherwise an agent that hangs, for example while it finishes its work
// before an upgrade, would delay every page.
const sshPause = 30 * time.Second

const (
	sshNoAgent = "SSH state unknown: the server agent does not answer, so the panel cannot tell whether SSH still accepts passwords or logins of root."
	sshBroken  = "SSH state unknown: the SSH server cannot read its configuration. It goes on with the previous one, but does not start again, so nobody could log in after a restart. To see the reason, run as root: sshd -t"
)

// sshStatus asks the agent who can log in over SSH. unknown says why that is not known.
func (s *server) sshStatus(ctx context.Context) (status api.SSHStatus, unknown string) {
	s.sshMu.Lock()
	wait := time.Now().Before(s.sshAskAfter)
	s.sshMu.Unlock()
	if wait {
		return api.SSHStatus{}, sshNoAgent
	}
	server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	var reported *rpc.Error
	if errors.As(err, &reported) { // the agent works, and this is all that can go wrong there
		return api.SSHStatus{}, sshBroken
	}
	if err != nil && ctx.Err() == nil { // not because the client has left
		s.sshMu.Lock()
		s.sshAskAfter = time.Now().Add(sshPause)
		s.sshMu.Unlock()
	}
	if err != nil {
		return api.SSHStatus{}, sshNoAgent
	}
	return server.SSH, ""
}
