package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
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
	// nginxKept is for how long a good answer counts although no file has changed: certificates and
	// the names of other servers, which nginx looks at as well, can change without that.
	nginxKept = 5 * time.Minute
	// mistakeKept is the same for a mistake. Nobody must read of one that is gone.
	mistakeKept = 10 * time.Second
	// nginxTestLimit is how long a test may take, and nginxLockLimit one that holds changeLock.
	nginxTestLimit = time.Minute
	nginxLockLimit = 5 * time.Second

	// nginxRead is written when root has had nginx read the present files, which can end a mistake
	// without a change of any of them.
	nginxRead = "/run/simple-panel-nginx-read"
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
	stamp  string
	done   chan struct{} // closed at the end
	answer api.NginxCheck
}

// nginxBusy is the answer while the files may be half changed.
const nginxBusy = "Something else is changing this server right now. Load this page again in a moment."

// checkNginx implements api.OpNginxCheck.
func (a *Agent) checkNginx(ctx context.Context, _ struct{}, _ rpc.Progress) (api.NginxCheck, error) {
	if ok, err := a.exists(nginxConf); err != nil {
		return api.NginxCheck{}, err
	} else if setup, err := a.panelSetup(); !ok && (err != nil || !setup.Finished) {
		return api.NginxCheck{}, err // the setup has not got there yet
	}
	ctx, cancel := context.WithTimeout(ctx, lookWait)
	defer cancel()
	for {
		stamp := a.nginxStamp()
		c := &a.nginx
		c.mu.Lock()
		kept := nginxKept
		if c.problem != "" {
			kept = mistakeKept
		}
		if age := a.now().Sub(c.at); c.stamp == stamp && age >= 0 && age < kept {
			defer c.mu.Unlock()
			return api.NginxCheck{Problem: c.problem}, nil
		}
		wasGood := c.stamp == stamp && c.problem == ""
		if c.looking == nil {
			c.looking = &nginxTest{stamp: stamp, done: make(chan struct{})}
			go a.answerNginx(c.looking)
		}
		test := c.looking
		c.mu.Unlock()
		select {
		case <-test.done:
			if test.stamp == stamp {
				return test.answer, nil
			}
			// That one was about the files from before a change.
		case <-ctx.Done():
			if wasGood { // nothing has changed since, and the test goes on
				return api.NginxCheck{}, nil
			}
			return api.NginxCheck{Unknown: "It is still being tested. Load this page again in a moment."}, nil
		}
	}
}

func (a *Agent) answerNginx(test *nginxTest) {
	ctx, cancel := context.WithTimeout(context.Background(), nginxTestLimit)
	defer cancel()
	test.answer = a.tryNginx(ctx)
	after := a.nginxStamp()
	c := &a.nginx
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.looking = nil; {
	case test.answer.Unknown == nginxBusy: // which says nothing about the last answer
	case test.answer.Unknown == "" && after == test.stamp:
		c.stamp, c.at, c.problem = test.stamp, a.now(), test.answer.Problem
	default: // what has changed meanwhile was maybe not tested
		c.stamp = ""
	}
	close(test.done)
}

// nginxStamp changes with the files that nginx reads. Of those that belong to a site, only the name
// counts, see readNginxFiles.
func (a *Agent) nginxStamp() string {
	paths := []string{nginxRead}
	for path := range a.readNginxFiles() {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	var b strings.Builder
	for _, path := range paths {
		real, ok := a.outsideSites(path)
		if !ok {
			fmt.Fprintf(&b, "%s\n", path)
		} else if info, err := os.Lstat(real); err != nil {
			fmt.Fprintf(&b, "%s: %v\n", path, err)
		} else {
			fmt.Fprintf(&b, "%s %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String()
}

// tryNginx tests the files. A complaint counts only if nobody is in the middle of a change.
func (a *Agent) tryNginx(ctx context.Context) api.NginxCheck {
	test := func(ctx context.Context) (string, error) {
		_, err := a.run.Run(ctx, sysrun.Cmd{Path: nginxProgram, Args: []string{"-t", "-q", "-c", nginxConf}})
		if text := nginxRefusalOf(err); text != "" && ctx.Err() == nil {
			return text, nil
		}
		return "", err
	}
	failed := func(err error) api.NginxCheck {
		slog.Error("the configuration of nginx cannot be tested", "error", err)
		return api.NginxCheck{Unknown: "It could not be tested. The reason is in the log of the agent."}
	}
	text, err := test(ctx)
	if err != nil {
		return failed(err)
	}
	if text == "" {
		return api.NginxCheck{}
	}
	release, err := a.acquireWithin(ctx, changeLock, statusTest/2)
	if err != nil {
		return api.NginxCheck{Unknown: nginxBusy}
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, nginxLockLimit)
	defer cancel()
	if text, err = test(ctx); err != nil {
		return failed(err)
	}
	return api.NginxCheck{Problem: text}
}

var (
	// nginx writes one mistake and then this line. Warnings can come before.
	testFailed = regexp.MustCompile(`\s*nginx: configuration file \S+ test failed\s*$`)
	emergency  = regexp.MustCompile(`(?m)^(?:nginx:|\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[emerg\] (?:\d+#\d+: )?`)
	mistakeAt  = regexp.MustCompile(` in (/[^\s"]+:\d+)\s*$`)
	// noValue has the only quotation marks around the name of a directive or of a file.
	noValue = regexp.MustCompile(`^[^"\n]*(?:directive "[a-z_]{1,40}"|"[a-z_]{1,40}" directive[^"\n]*|"/(?:etc|run|usr|var)/[\w.*/@+-]*"[^"\n]*)$`)
)

// nginxRefusalOf returns what nginx says about a mistake for the panel, or "" if err is no such
// answer. Only "simple-panel nginx reload" shows everything.
func nginxRefusalOf(err error) string {
	exit, ok := errors.AsType[*sysrun.ExitError](err)
	if !ok || strings.TrimSpace(exit.Stderr) == "" {
		return ""
	}
	says := testFailed.ReplaceAllString(exit.Stderr, "")
	begin := emergency.FindStringIndex(says)
	if begin == nil {
		return "something else than a mistake in a file"
	}
	return "nginx: [emerg] " + withoutValues(says[begin[1]:])
}

// withoutValues leaves out of a message of nginx whatever may be a value from a file, and so a
// secret, such as a password in a header that has lost a quotation mark. nginx puts each value in
// quotation marks, but it can have some itself, and line breaks. So nothing counts from the first mark
// on, unless all of the message is known to be harmless. The file and the line stay.
func withoutValues(message string) string {
	where := ""
	if at := mistakeAt.FindStringSubmatchIndex(message); at != nil {
		message, where = message[:at[0]], " in "+message[at[2]:at[3]]
	}
	message = strings.TrimSpace(message)
	if before, _, quoted := strings.Cut(message, `"`); quoted && !noValue.MatchString(message) {
		message = before + `"..."`
	}
	message, _, _ = strings.Cut(message, "\n")
	return tail(message + where)
}
