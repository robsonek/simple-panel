package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// changeLock is held while the files of a site or of the panel change, from the first
// one until the services have read them or everything is as before. nginx reads all of
// them at once, so whoever reloads it in between has it use half a change of somebody
// else. It is a file, because the commands of root are other processes.
const changeLock = "/run/simple-panel-agent.lock"

// changeLockWait is how long an operation waits for changeLock.
const changeLockWait = 2 * time.Minute

// lockPoll is how often a lock is tried. Tests replace it.
var lockPoll = 50 * time.Millisecond

// acquire takes a lock that other processes may have. It is free again when
// release is called, or when the process ends.
func (a *Agent) acquire(ctx context.Context, path string) (release func(), err error) {
	f, err := os.OpenFile(a.at(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}

func (a *Agent) acquireWithin(ctx context.Context, path string, limit time.Duration) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return a.acquire(ctx, path)
}

// exclusively makes an operation hold changeLock. If the client leaves before the
// operation has it, nothing happens.
func exclusively[Req, Resp any](a *Agent, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return exclusivelyWithin(a, changeLockWait, h)
}

// exclusivelyWithin is exclusively for an operation that cannot wait as long.
func exclusivelyWithin[Req, Resp any](a *Agent, wait time.Duration, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return func(ctx context.Context, req Req, p rpc.Progress) (Resp, error) {
		var none Resp
		waiting, begin := rpc.Waiting(ctx)
		release, err := a.acquireWithin(waiting, changeLock, wait)
		if err == nil {
			defer release()
		}
		if gone := begin(); gone != nil {
			return none, gone
		}
		if err != nil {
			return none, rpc.Failed("another command is changing this server, try again in a moment", err)
		}
		return h(ctx, req, p)
	}
}

// Exclusively waits until no operation of the agent changes a site and calls
// change. None begins before that has returned.
func Exclusively(ctx context.Context, r sysrun.Runner, change func() error) error {
	release, err := New(r).acquireWithin(ctx, changeLock, changeLockWait)
	if err != nil {
		return fmt.Errorf("wait for the agent, which is changing a site: %w", err)
	}
	defer release()
	return change()
}
