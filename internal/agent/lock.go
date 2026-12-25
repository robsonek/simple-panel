package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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

// changeLockWait is how long everything else waits for changeLock, such as a command of root.
const changeLockWait = 2 * time.Minute

// operationWait is how long an operation waits for changeLock that somebody has asked for. The
// deletion of a large site has it for minutes, and the removal of PHP for as long as its packages
// take. Meanwhile the panel can start jobs of other sites, which had better wait than fail.
// Whoever does not want to wait leaves: see rpc.Waiting.
const operationWait = 30 * time.Minute

// quietWait is how long acquireSaying waits without a word.
const quietWait = 5 * time.Second

// lockPoll is how often a lock is tried. Tests replace it.
var lockPoll = 50 * time.Millisecond

// acquire takes a lock that other processes may have. It is free again when
// release is called, or when the process ends.
func (a *Agent) acquire(ctx context.Context, path string) (release func(), err error) {
	return a.acquireAs(ctx, path, syscall.LOCK_EX)
}

// acquireAs is acquire for an exclusive or shared lock: syscall.LOCK_EX or LOCK_SH.
func (a *Agent) acquireAs(ctx context.Context, path string, how int) (release func(), err error) {
	f, err := os.OpenFile(a.at(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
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

// acquireSaying is acquireWithin for somebody who watches, and tells him that it waits.
func (a *Agent) acquireSaying(ctx context.Context, path string, limit time.Duration, p rpc.Progress) (release func(), err error) {
	if limit > quietWait && p != nil {
		if release, err = a.acquireWithin(ctx, path, quietWait); err == nil || ctx.Err() != nil {
			return release, err
		}
		p("Waiting until something else that changes this server has ended")
		limit -= quietWait
	}
	return a.acquireWithin(ctx, path, limit)
}

// SetupLock is held by the commands of the panel that change the server, such as the setup.
const SetupLock = "/run/simple-panel-setup.lock"

// isHeld reports whether somebody holds a lock of acquire. It is only taken together with others
// who ask, and for no longer than that takes.
func (a *Agent) isHeld(path string) (bool, error) {
	f, err := os.Open(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

// exclusively makes an operation hold changeLock. If the client leaves before the
// operation has it, nothing happens.
func exclusively[Req, Resp any](a *Agent, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return exclusivelyWithin(a, operationWait, h)
}

// exclusivelyWithin is exclusively for an operation that cannot wait as long.
func exclusivelyWithin[Req, Resp any](a *Agent, wait time.Duration, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return func(ctx context.Context, req Req, p rpc.Progress) (Resp, error) {
		var none Resp
		waiting, begin := rpc.Waiting(ctx)
		release, err := a.acquireSaying(waiting, changeLock, wait, p)
		if err == nil {
			defer release()
		}
		if gone := begin(); gone != nil {
			return none, gone
		}
		if err != nil {
			return none, rpc.Failed("another command is changing this server, try again in a moment", err)
		}
		return h(telling(ctx, p), req, p)
	}
}

// tellKey is for the progress of an operation, for what is too deep in it to have one.
type tellKey struct{}

func telling(ctx context.Context, p rpc.Progress) context.Context {
	return context.WithValue(ctx, tellKey{}, p)
}

func tell(ctx context.Context, line string) {
	if p, _ := ctx.Value(tellKey{}).(rpc.Progress); p != nil {
		p(line)
	}
}

// occupied is what an operation returns that has changed nothing yet, because something else
// is at work that can take minutes, such as another package manager. See onceFree.
type occupied struct{ error }

func (o occupied) Unwrap() error { return o.error }

// onceFree is exclusively for an operation that can return occupied. changeLock is free while
// wait waits. Then the operation begins again with all of its checks, because everything may
// have changed meanwhile. After limit, the error in occupied is the result. If the client
// leaves during the wait, nothing happens.
func onceFree[Req, Resp any](a *Agent, limit time.Duration, wait func(context.Context) error, h func(context.Context, Req, rpc.Progress) (Resp, error)) func(context.Context, Req, rpc.Progress) (Resp, error) {
	return func(ctx context.Context, req Req, p rpc.Progress) (Resp, error) {
		waiting, begin := rpc.Waiting(ctx)
		waiting, cancel := context.WithTimeout(waiting, limit)
		defer cancel()
		said := map[string]bool{}
		once := func(line string) { // every attempt says the same
			if !said[line] {
				said[line] = true
				p(line)
			}
		}
		for {
			resp, err := exclusively(a, h)(ctx, req, once)
			busy, ok := errors.AsType[occupied](err)
			if !ok {
				return resp, err
			}
			if wait(waiting) != nil || waiting.Err() != nil {
				if gone := begin(); gone != nil {
					return resp, gone
				}
				return resp, busy.error
			}
		}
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
