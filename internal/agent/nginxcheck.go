package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The first page asks whether nginx could start again with its present files. With many sites the
// test takes longer than a page waits, so the answer is remembered.

const (
	// nginxKept is for how long an answer counts although no file has changed: certificates and the
	// names of other servers, which nginx looks at as well, can change without that.
	nginxKept = 5 * time.Minute
	// nginxTestLimit is how long a test may take.
	nginxTestLimit = time.Minute
)

// nginxAnswer is the remembered answer.
type nginxAnswer struct {
	mu      sync.Mutex
	stamp   string // of the files that it is about, "" if there is none
	at      time.Time
	problem string
	looking *nginxTest // the one that runs, or nil
}

type nginxTest struct {
	done   chan struct{} // closed at the end
	answer api.NginxCheck
}

// checkNginx implements api.OpNginxCheck.
func (a *Agent) checkNginx(ctx context.Context, _ struct{}, _ rpc.Progress) (api.NginxCheck, error) {
	if ok, err := a.exists(nginxConf); err != nil || !ok {
		return api.NginxCheck{}, err // the setup has not got there yet
	}
	stamp := a.nginxStamp()
	c := &a.nginx
	c.mu.Lock()
	if age := a.now().Sub(c.at); c.stamp == stamp && age >= 0 && age < nginxKept {
		defer c.mu.Unlock()
		return api.NginxCheck{Problem: c.problem}, nil
	}
	test := c.looking
	if test == nil {
		test = &nginxTest{done: make(chan struct{})}
		c.looking = test
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), nginxTestLimit)
			defer cancel()
			test.answer = a.tryNginx(ctx)
			// Whatever has changed meanwhile was maybe not tested.
			known := test.answer.Unknown == "" && a.nginxStamp() == stamp
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.looking = nil; known {
				c.stamp, c.at, c.problem = stamp, a.now(), test.answer.Problem
			} else {
				c.stamp = ""
			}
			close(test.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-test.done:
		return test.answer, nil
	case <-ctx.Done():
	case <-time.After(lookWait):
	}
	return api.NginxCheck{Unknown: "It is still being tested. Load this page again in a moment."}, nil
}

// nginxStamp changes with the files that nginx reads.
func (a *Agent) nginxStamp() string {
	var b strings.Builder
	for _, path := range a.nginxFiles() {
		if info, err := os.Stat(a.at(path)); err != nil {
			fmt.Fprintf(&b, "%s: %v\n", path, err)
		} else {
			fmt.Fprintf(&b, "%s %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String()
}

// tryNginx tests the files. A complaint counts only if nobody is in the middle of a change.
func (a *Agent) tryNginx(ctx context.Context) api.NginxCheck {
	test := func() (string, error) {
		_, err := a.run.Run(ctx, sysrun.Cmd{Path: nginxProgram, Args: []string{"-t", "-q", "-c", nginxConf}})
		if text := complaint(err); text != "" && ctx.Err() == nil {
			return text, nil
		}
		return "", err
	}
	failed := func(err error) api.NginxCheck {
		slog.Error("the configuration of nginx cannot be tested", "error", withStderr(err))
		return api.NginxCheck{Unknown: "It could not be tested. The reason is in the log of the agent."}
	}
	text, err := test()
	if err != nil {
		return failed(err)
	}
	if text == "" {
		return api.NginxCheck{}
	}
	release, err := a.acquireWithin(ctx, changeLock, statusTest/2)
	if err != nil {
		return api.NginxCheck{Unknown: "Something else is changing this server right now. Load this page again in a moment."}
	}
	defer release()
	if text, err = test(); err != nil {
		return failed(err)
	}
	return api.NginxCheck{Problem: withoutValues(text)}
}

var (
	quoted = regexp.MustCompile(`"[^"\n]*"`)
	// harmless is what nginx quotes and nobody keeps secret: the name of a directive or of a file.
	harmless = regexp.MustCompile(`^"([a-z_]{1,40}|/(etc|run|usr|var)/[\w.*/@+-]*)"$`)
)

// withoutValues leaves out of a complaint of nginx what it quotes from a file and can be a secret,
// such as a password in a header that has lost its semicolon. The file and the line stay.
func withoutValues(complaint string) string {
	return quoted.ReplaceAllStringFunc(complaint, func(text string) string {
		if harmless.MatchString(text) {
			return text
		}
		return `"..."`
	})
}
