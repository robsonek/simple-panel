package agent

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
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
	later := func(d time.Duration) {
		now := s.now()
		s.now = func() time.Time { return now.Add(d) }
	}
	later(nginxKept)
	if got := s.checked(); got.Problem == "" {
		t.Error("the answer counts for ever")
	}
	// And it is back in its place, or a name can be looked up again. No file has changed.
	delete(s.fail, "nginx -t")
	if later(mistakeKept / 2); s.checked().Problem == "" {
		t.Error("a mistake is tested for every page")
	}
	if later(mistakeKept / 2); s.checked().Problem != "" {
		t.Error("a mistake that is gone is still shown")
	}
	// Whoever runs the command that the page names has not to wait for that.
	s.fail["nginx -t"] = mistake
	if later(nginxKept); s.checked().Problem == "" {
		t.Error("no mistake")
	}
	delete(s.fail, "nginx -t")
	if err := s.ReloadNginx(t.Context(), quiet); err != nil {
		t.Fatal(err)
	}
	if got := s.checked(); got.Problem != "" {
		t.Errorf("after nginx reload: %+v", got)
	}

	// Before the end of the setup there is nothing to test. Later, nginx says what is missing.
	s.mustRemove(nginxConf)
	s.fail["nginx -t"] = `nginx: [emerg] open() "` + nginxConf + `" failed (2: No such file or directory)`
	if got := s.checked(); got != (api.NginxCheck{}) {
		t.Errorf("before the setup: %+v", got)
	}
	s.write(SetupPath, `{"Finished": true}`)
	if got := s.checked(); got.Problem != s.fail["nginx -t"] {
		t.Errorf("without its main file: %+v", got)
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

// If nothing has changed, the last good answer stands until there is a new one.
func TestASlowTestOfNginxMakesNoGoodAnswerUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		s.now = time.Now
		if got := s.checked(); got != (api.NginxCheck{}) {
			t.Fatalf("%+v", got)
		}
		s.before = func(line string) {
			if strings.Contains(line, "nginx -t") {
				time.Sleep(10 * time.Second)
			}
		}
		time.Sleep(nginxKept)
		if got := s.checked(); got != (api.NginxCheck{}) {
			t.Errorf("a good answer that is old: %+v", got)
		}
		// Something changes while that test runs. Its answer is not about the present files.
		s.write(nginxConf, s.read(nginxConf)+"# more\n")
		if got := s.checked(); !strings.Contains(got.Unknown, "still being tested") {
			t.Errorf("a test from before a change: %+v", got)
		}
		time.Sleep(time.Minute)
	})
}

// A name server that does not answer must not keep everybody else from changing a site.
func TestTheTestOfNginxGivesTheLockBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		tests := 0
		s.fail["nginx -t"] = "nginx: [emerg] no"
		s.hang = func(line string) bool {
			if strings.Contains(line, "nginx -t") {
				tests++
			}
			return tests == 2
		}
		s.checked()
		began := time.Now()
		release, err := s.acquireWithin(t.Context(), changeLock, time.Minute)
		if err != nil || time.Since(began) > nginxLockLimit+time.Second {
			t.Errorf("%v after %s", err, time.Since(began))
		}
		release()
		synctest.Wait()
	})
}

// Root may include a file that a plugin of a site writes. The site could put anything there.
func TestFilesOfSitesAreNotOpened(t *testing.T) {
	s := newServer(t)
	const own, link = "/var/www/a.test/nginx.conf", customDir + "/a.test/link.conf"
	s.write(nginxConf, "include /var/www/a.test/nginx.conf;\ninclude /var/w*/b.test/*.conf;\ninclude "+customDir+"/a.test/*.conf;\n")
	if err := os.MkdirAll(s.at("/var/www/a.test"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(s.at(own), 0o600); err != nil { // to open it would block for ever
		t.Fatal(err)
	}
	s.write(ownConf, "include /etc/large.conf;\n")
	if err := os.Symlink(s.at(own), s.at(link)); err != nil {
		t.Fatal(err)
	}
	s.write("/etc/large.conf", strings.Repeat("# x\n", mostNginxFile/4+1)+"include /etc/never.conf;\n")
	read := s.readNginxFiles()
	for path, want := range map[string]bool{nginxConf: true, ownConf: true, own: false, link: false, "/var/w*/b.test/*.conf": false, "/etc/large.conf": false} {
		if data, named := read[path]; !named || (data != nil) != want {
			t.Errorf("%s: named %v, read %v", path, named, data != nil)
		}
	}
	if len(read) != 6 {
		t.Errorf("%d files", len(read))
	}
	stamp := s.nginxStamp()
	s.mustRemove(own)
	s.write(own, "other")
	if s.nginxStamp() != stamp {
		t.Error("a file of a site counts")
	}
	s.write(ownConf, "include /etc/large.conf; # mine\n")
	if s.nginxStamp() == stamp {
		t.Error("a file of root does not count")
	}
}

// What nginx 1.26 has printed. SECRET stands for what may be one.
func TestNoValueReachesThePanel(t *testing.T) {
	const (
		time = "2026/12/25 03:50:46 [emerg] 441#441: "
		in   = " in /etc/nginx/simple-panel.d/a.test/own.conf:3"
		end  = "\nnginx: configuration file /etc/simple-panel/nginx/nginx.conf test failed\n"
	)
	long := strings.Repeat("SECRET ", 1000)
	for says, want := range map[string]string{
		time + `unknown directive "gzipp"` + in + end:                                                     `unknown directive "gzipp"` + in,
		time + `invalid number of arguments in "proxy_set_header" directive` + in + end:                   `invalid number of arguments in "proxy_set_header" directive` + in,
		time + `unexpected end of file, expecting ";" or "}"` + in + end:                                  `unexpected end of file, expecting "..."` + in,
		time + `open() "/etc/x.conf" failed (2: No such file or directory)` + in + end:                    `open() "/etc/x.conf" failed (2: No such file or directory)` + in,
		time + `cannot load certificate "/etc/x.pem": BIO_new_file() failed (SSL: error)` + end:           `cannot load certificate "/etc/x.pem": BIO_new_file() failed (SSL: error)`,
		time + `unknown "secret" variable` + end:                                                          `unknown "..."`,
		time + `unknown directive "SECRET"` + in + end:                                                    `unknown directive "..."` + in,
		time + `invalid value "SECRET` + "\n" + `SECRET" in "gzip" directive, it must be "on"` + in + end: `invalid value "..."` + in,
		time + `invalid parameter "SECRET" SECRET"` + in + end:                                            `invalid parameter "..."` + in,
		time + `invalid parameter "` + long + `"` + in + end:                                              `invalid parameter "..."` + in,
		"nginx: [warn] SECRET\n" + time + "bind() to 0.0.0.0:80 failed" + end:                             "bind() to 0.0.0.0:80 failed",
	} {
		s := newServer(t)
		s.fail["nginx -t"] = says
		want = "nginx: [emerg] " + want
		check := s.checked()
		site := staticSite(t, "a.test")
		delete(s.fail, "nginx -t")
		s.apply(site)
		s.fail["nginx -t"] = says
		site.Enabled = false
		_, refused := s.applySite(t.Context(), site, quiet)
		if check.Problem != want || refused == nil || !strings.Contains(refused.Error(), want) || !strings.Contains(s.brokenNginx(t.Context()), want) {
			t.Errorf("want %s\nfirst page: %s\njob: %v\noverview: %s", want, check.Problem, refused, s.brokenNginx(t.Context()))
		}
		for _, text := range []string{check.Problem, refused.Error(), s.brokenNginx(t.Context())} {
			if strings.Contains(strings.ToUpper(text), "SECRET") {
				t.Errorf("%s: %s", says[:min(len(says), 200)], text)
			}
		}
		if err := s.ReloadNginx(t.Context(), quiet); err == nil || strings.Contains(says, "SECRET") && !strings.Contains(err.Error(), "SECRET") {
			t.Errorf("root does not see all of it: %v", err)
		}
	}
	// The two others that reach the panel: a warning that counts as a mistake, and the log.
	s := newServer(t)
	s.warning = `nginx: [warn] SECRET` + "\n" + `nginx: [warn] conflicting server name "b.test" on 0.0.0.0:80, ignored`
	if err := s.testNginx(t.Context()); err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), `conflicting server name "b.test"`) {
		t.Errorf("a name that nginx has twice: %v", err)
	}
	if got := nginxRefusalOf(&sysrun.ExitError{Code: 1, Stderr: "SECRET"}); got == "" || strings.Contains(got, "SECRET") {
		t.Errorf("without a mistake: %q", got)
	}
}
