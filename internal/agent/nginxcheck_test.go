package agent

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

func (s *server) checked() api.NginxCheck {
	s.t.Helper()
	got, err := s.checkNginx(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return got
}

const ownConf = customDir + "/a.test/own.conf"

// A mistake in a file of root shows only once nginx starts again, unless somebody asks.
func TestAMistakeForNginxIsFoundBeforeItsNextStart(t *testing.T) {
	const mistake = `nginx: [emerg] unknown directive "gzipp" in ` + ownConf + ":1"
	s := newServer(t)
	s.now = time.Now
	s.apply(staticSite(t, "a.test"))
	tests := 0
	s.before = func(line string) {
		if strings.Contains(line, "nginx -t") {
			tests++
		}
	}
	for range 3 {
		if got := s.checked(); got != (api.NginxCheck{}) {
			t.Errorf("all is well: %+v", got)
		}
	}
	if tests != 1 {
		t.Errorf("%d tests for three pages", tests)
	}

	s.fail["nginx -t"] = mistake
	s.write(ownConf, "gzipp on;\n") // a file that nobody has seen before
	for range 3 {
		if got := s.checked(); got.Problem != mistake {
			t.Errorf("a mistake: %+v", got)
		}
	}
	if tests != 3 { // once more with the lock
		t.Errorf("%d tests", tests)
	}
	delete(s.fail, "nginx -t")
	s.write(ownConf, "gzip on;\n")
	if got := s.checked(); got != (api.NginxCheck{}) {
		t.Errorf("corrected: %+v", got)
	}
	// Such as a certificate that is gone, which no file of the configuration tells.
	s.fail["nginx -t"] = mistake
	if got := s.checked(); got.Problem != "" {
		t.Errorf("it asks although nothing has changed: %+v", got)
	}
	s.now = func() time.Time { return time.Now().Add(nginxKept) }
	if got := s.checked(); got.Problem == "" {
		t.Error("the answer counts for ever")
	}
	// Before the setup there is nothing to test.
	s.mustRemove(nginxConf)
	if got := s.checked(); got != (api.NginxCheck{}) {
		t.Errorf("without nginx: %+v", got)
	}
}

// Files that are half changed look like a mistake.
func TestTheTestOfNginxDoesNotJudgeAChange(t *testing.T) {
	s := newServer(t)
	s.fail["nginx -t"] = "nginx: [emerg] half"
	release, err := s.acquire(t.Context(), changeLock)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.checked(); got.Problem != "" || !strings.Contains(got.Unknown, "Something else is changing this server") {
		t.Errorf("during a change: %+v", got)
	}
	release()
	if got := s.checked(); got.Problem != "nginx: [emerg] half" || got.Unknown != "" {
		t.Errorf("afterwards: %+v", got)
	}
}

// With many sites the test takes longer than a page waits, and other pages do not begin another one.
func TestTheTestOfNginxHoldsUpNoPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		s.now = time.Now
		var tests atomic.Int32
		s.before = func(line string) {
			if strings.Contains(line, "nginx -t") {
				tests.Add(1)
				time.Sleep(10 * time.Second)
			}
		}
		for range 3 {
			began := time.Now()
			if got := s.checked(); got.Problem != "" || !strings.Contains(got.Unknown, "still being tested") || time.Since(began) > 2*time.Second {
				t.Errorf("%+v after %s", got, time.Since(began))
			}
		}
		time.Sleep(time.Minute)
		if got := s.checked(); got != (api.NginxCheck{}) || tests.Load() != 1 {
			t.Errorf("%+v after %d tests", got, tests.Load())
		}
	})
}

func TestATestOfNginxThatDoesNotRunIsNoAnswer(t *testing.T) {
	s := newServer(t)
	s.run = refusing{}
	if got := s.checked(); got.Problem != "" || !strings.Contains(got.Unknown, "could not be tested") {
		t.Errorf("%+v", got)
	}
}

type refusing struct{}

func (refusing) Run(_ context.Context, _ sysrun.Cmd) (sysrun.Result, error) {
	return sysrun.Result{}, os.ErrPermission
}

func TestWithoutValues(t *testing.T) {
	const in = " in /etc/nginx/simple-panel.d/a.test/own.conf:3"
	for text, want := range map[string]string{
		`unknown directive "gzipp"` + in:                                     `unknown directive "gzipp"` + in,
		`unknown directive "Bearer"` + in:                                    `unknown directive "..."` + in,
		`invalid value "S3cret-x" in "gzip" directive, it must be "on"` + in: `invalid value "..." in "gzip" directive, it must be "on"` + in,
		`cannot load certificate "/etc/ssl/x.pem": BIO_new_file() failed`:    `cannot load certificate "/etc/ssl/x.pem": BIO_new_file() failed`,
		`unexpected "}"` + in:                                                `unexpected "..."` + in,
	} {
		if got := withoutValues(text); got != want {
			t.Errorf("%s: %s", text, got)
		}
	}
}
