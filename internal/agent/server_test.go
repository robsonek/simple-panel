package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func TestServerStatusTellsWhoCanLogIn(t *testing.T) {
	for output, want := range map[string]api.SSHStatus{
		"passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\n":               {Port: 22},
		"passwordauthentication yes\nkbdinteractiveauthentication no\npermitrootlogin no\n":              {Passwords: true, Port: 22},
		"passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin without-password\n": {Root: true, Port: 22},
	} {
		a := New(&sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) {
			return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\n" + output}, nil
		}})
		if got, err := a.serverStatus(t.Context(), struct{}{}, nil); err != nil || got.SSH.Passwords != want.Passwords || got.SSH.Root != want.Root {
			t.Errorf("%q: %+v, %v", output, got, err)
		}
	}
}

// "sshd -T" leaves out Match blocks, so its answer alone would sound safer than SSH is.
func TestServerStatusNamesExceptions(t *testing.T) {
	s := newServer(t)
	s.Handle = func(sysruntest.Call) (sysrun.Result, error) {
		return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\npasswordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\n"}, nil
	}
	status := func() api.SSHStatus {
		t.Helper()
		got, err := s.serverStatus(t.Context(), struct{}{}, nil)
		if err != nil || got.SSH.Passwords || got.SSH.Root {
			t.Fatalf("%+v, %v", got, err)
		}
		return got.SSH
	}
	if got := status(); !got.Unclear || got.Exceptions != nil { // there is no sshd_config
		t.Errorf("without the file: %+v", got)
	}
	const conf, dropIn = "/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d/10-office.conf"
	s.write(conf, "Include /etc/ssh/sshd_config.d/*.conf\nPasswordAuthentication no\nMatch User sp_*\n  PasswordAuthentication no\n")
	if got := status(); got.Unclear || got.Exceptions != nil {
		t.Errorf("without exceptions: %+v", got)
	}
	s.write(dropIn, "Match Address 192.0.2.0/24\n  PasswordAuthentication yes\n  PermitRootLogin prohibit-password\n")
	want := []string{
		dropIn + ` allows "PasswordAuthentication yes" below "Match Address 192.0.2.0/24"`,
		dropIn + ` allows "PermitRootLogin prohibit-password" below "Match Address 192.0.2.0/24"`,
	}
	if got := status(); got.Unclear || !slices.Equal(got.Exceptions, want) {
		t.Errorf("%+v", got)
	}
	s.write(dropIn, "Match Address 192.0.2.0/24\n"+strings.Repeat("PasswordAuthentication yes\n", 9))
	if got := status(); len(got.Exceptions) != maxExceptions+1 || got.Exceptions[maxExceptions] != "and more" {
		t.Errorf("%+v", got)
	}
}

// The agent works then, and only sshd does not.
func TestServerStatusWithABrokenSSHServer(t *testing.T) {
	s := newServer(t)
	s.Handle = func(sysruntest.Call) (sysrun.Result, error) {
		return sysrun.Result{}, &sysrun.ExitError{Code: 255, Stderr: "line 3: Bad configuration option"}
	}
	if got, err := s.serverStatus(t.Context(), struct{}{}, nil); err != nil || !got.SSH.Broken {
		t.Errorf("%+v, %v", got, err)
	}
}

// Only sshd itself can say that. Anything else, such as the end of the agent, proves nothing
// about its configuration.
func TestServerStatusBlamesSSHOnlyForItsOwnAnswer(t *testing.T) {
	refused := &sysrun.ExitError{Code: 255, Stderr: "line 3: Bad configuration option"}
	for name, tt := range map[string]struct {
		err   error
		ended bool // the context, while sshd works
	}{
		"not started":           {errors.New("fork/exec /usr/sbin/sshd: resource temporarily unavailable"), false},
		"cut off":               {context.Canceled, true},
		"ended by a signal":     {&sysrun.ExitError{Code: -1}, false},
		"refused, but too late": {refused, true},
	} {
		s := newServer(t)
		ctx, cancel := context.WithCancel(t.Context())
		s.Handle = func(sysruntest.Call) (sysrun.Result, error) {
			if tt.ended {
				cancel()
			}
			return sysrun.Result{}, tt.err
		}
		if got, err := s.serverStatus(ctx, struct{}{}, nil); err == nil || got.SSH.Broken {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
		cancel()
	}
}

// "sshd -T" reads the files, and the server that runs may not have.
func TestServerStatusTellsThatFilesWereNotRead(t *testing.T) {
	s := newServer(t)
	started := time.Now().Add(-time.Hour)
	since := fmt.Sprintf("@%d\n", started.Unix())
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == systemctl {
			return sysrun.Result{Stdout: since}, nil
		}
		return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\npasswordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\n"}, nil
	}
	const conf, dir = "/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d"
	s.write(conf, "Include /etc/ssh/sshd_config.d/*.conf\n")
	s.write(dir+"/10-a.conf", "")
	stale := func() bool {
		t.Helper()
		got, err := s.serverStatus(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got.SSH.Stale
	}
	touch := func(at time.Time, paths ...string) {
		t.Helper()
		for _, path := range paths {
			if err := os.Chtimes(s.at(path), at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	older, newer := started.Add(-time.Minute), started.Add(time.Minute)
	touch(older, conf, dir+"/10-a.conf", dir)
	if stale() {
		t.Error("nothing was changed")
	}
	for _, path := range []string{conf, dir + "/10-a.conf", dir} { // that of the directory: a file was deleted
		touch(newer, path)
		if !stale() {
			t.Errorf("%s was changed", path)
		}
		touch(older, path)
	}
	touch(newer, conf)
	// The clock was ahead when the file was written.
	touch(time.Now().Add(2*time.Hour), conf)
	if stale() {
		t.Error("a time that has not come yet counts")
	}
	touch(newer, conf)
	since = fmt.Sprintf("@%d\n", newer.Unix()) // a reload in the same second
	if stale() {
		t.Error("the server was reloaded")
	}
}

func TestPanelDomainBelongsToNoSite(t *testing.T) {
	s := newServer(t)
	s.write(SetupPath, `{"Domain": "panel.example.com", "Email": "a@example.com"}`)
	before := s.snapshot()
	alias := phpSite(t, "example.com")
	alias.Aliases = []ident.Domain{domain(t, "PANEL.example.com")}
	for _, spec := range []api.SiteSpec{phpSite(t, "panel.example.com"), alias} {
		_, err := s.applySite(t.Context(), spec, func(string) {})
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict || !strings.Contains(reported.Message, "panel.example.com is the address of the panel") {
			t.Errorf("%s: %v", spec.Domain, err)
		}
	}
	if after := s.snapshot(); len(after) != len(before) {
		t.Errorf("something was written: %v", after)
	}
	s.apply(phpSite(t, "example.com"))

	// Without a domain the panel only has an address.
	s.write(SetupPath, `{"Email": "a@example.com"}`)
	s.apply(phpSite(t, "panel.example.com"))
	// Nobody knows whether a name is free if this cannot be read.
	s.write(SetupPath, `{`)
	if _, err := s.applySite(t.Context(), phpSite(t, "other.example.com"), func(string) {}); err == nil {
		t.Error("a broken setup file was ignored")
	}
}

func TestApplyNginxRollsBack(t *testing.T) {
	for _, tt := range []struct {
		name, failing, warning string
		reloads                int
	}{
		{"test fails", "nginx -t", "", 1},
		{"a name is taken", "", `nginx: [warn] conflicting server name "a.test" on 0.0.0.0:80, ignored`, 1},
		{"reload fails", "reload-or-restart", "", 2},
		{"all is well", "", "", 1},
	} {
		s := newServer(t)
		s.write(vhostDir+"/panel.conf", "old")
		if tt.failing != "" {
			s.fail[tt.failing] = "broken here"
		}
		s.warning = tt.warning
		err := s.applyNginx(t.Context(), func(txn *sysrun.Txn) error {
			return errors.Join(
				txn.Write(s.at(vhostDir+"/panel.conf"), []byte("new"), 0o644),
				txn.Write(s.at(nginxDir+"/created.conf"), []byte("new"), 0o644))
		})
		fine := tt.failing == "" && tt.warning == ""
		if (err == nil) != fine {
			t.Errorf("%s: %v", tt.name, err)
		}
		want := "old"
		if fine {
			want = "new"
		}
		if got := s.read(vhostDir + "/panel.conf"); got != want {
			t.Errorf("%s: the file is %q", tt.name, got)
		}
		if _, err := os.Stat(s.at(nginxDir + "/created.conf")); (err == nil) != fine {
			t.Errorf("%s: created file: %v", tt.name, err)
		}
		reloads := slices.DeleteFunc(s.lines(), func(l string) bool { return !strings.Contains(l, "reload") })
		if len(reloads) != tt.reloads {
			t.Errorf("%s: %v", tt.name, reloads)
		}
	}
}
