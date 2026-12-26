package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func answerOf(t *testing.T, r status.Report) string {
	t.Helper()
	r.Finish()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func TestWrongUseOfStatus(t *testing.T) {
	for _, args := range [][]string{{"--yaml"}, {"--json", "--json"}, {"a.test", "b.test"}, {""}, {"-x"}} {
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"status"}, args...), nil, &stdout, &stderr); code != 2 || stderr.String() != statusUsage+"\n" || stdout.Len() > 0 {
			t.Errorf("%q: exit %d, %q", args, code, stderr.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"status", "--help"}, nil, &stdout, &stderr); code != 0 || stdout.String() != statusUsage+"\n" {
		t.Errorf("help: exit %d, %q", code, stdout.String())
	}
	if os.Getuid() != 0 {
		if code := run([]string{"status"}, nil, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "run this as root") {
			t.Errorf("not as root: exit %d, %q", code, stderr.String())
		}
	}
	domain, err := ident.ParseDomain("a.test")
	if err != nil {
		t.Fatal(err)
	}
	site := siteAccount{domain, ident.DeriveSiteUser(domain).String()}
	for command, want := range map[string]string{"status b.test": "always about your own site", "status a.test --json": "always about your own site", "status --yaml": "usage: simple-panel site reload"} {
		var stderr bytes.Buffer
		if code := site.ownCommand(t.Context(), strings.Fields(command), io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%s: exit %d, %q", command, code, stderr.String())
		}
	}
}

// Root has the user of the panel look, and adds what the panel cannot say itself.
func TestStatusForRoot(t *testing.T) {
	const runs, stopped = "ActiveState=active\nSubState=running\n", "ActiveState=inactive\nSubState=dead\n"
	well := status.Report{About: status.AboutServer, Server: &status.Server{Web: status.NotSure}}
	bad := well
	bad.Problems = []status.Problem{{Key: "clock"}}
	failure := errors.New("no")
	for name, tt := range map[string]struct {
		answer     string
		fails      error
		web        string
		webFails   error
		code       int
		keys, web2 string
	}{
		"all is well":                   {answerOf(t, well), nil, runs, nil, 0, "", status.Running},
		"it reads its files":            {answerOf(t, well), nil, "ActiveState=reloading\nSubState=x\n", nil, 0, "", status.Running},
		"trouble":                       {answerOf(t, bad), nil, runs, nil, 1, "clock", status.Running},
		"the web interface is stopped":  {answerOf(t, well), nil, stopped, nil, 1, "panel-stopped", status.Stopped},
		"it has failed":                 {answerOf(t, well), nil, "ActiveState=failed\nSubState=failed\n", nil, 1, "panel-stopped", status.Stopped},
		"it ends after each start":      {answerOf(t, well), nil, "ActiveState=activating\nSubState=auto-restart\n", nil, 1, "panel-stopped", status.Stopped},
		"stopped, and there is trouble": {answerOf(t, bad), nil, stopped, nil, 1, "panel-stopped clock", status.Stopped},
		"systemd is silent":             {answerOf(t, well), nil, "", failure, 2, "", status.NotSure},
		"systemd says nothing":          {answerOf(t, well), nil, "", nil, 2, "", status.NotSure},
		"nobody can look":               {"", failure, runs, nil, 2, "", ""},
		"nobody can look, and stopped":  {"", failure, stopped, nil, 1, "panel-stopped", ""},
		"nonsense":                      {"{", nil, runs, nil, 2, "", ""},
		"another version":               {`{"version":2,"status":"ok"}`, nil, runs, nil, 2, "", ""},
	} {
		fake := &sysruntest.Fake{}
		fake.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
			if c.Path == "/usr/bin/systemctl" {
				return sysrun.Result{Stdout: tt.web}, tt.webFails
			}
			if c.As == nil || c.As.UID != 990 || strings.Join(c.Args, " ") != "panel-status server" {
				t.Errorf("%s: %+v", name, c)
			}
			return sysrun.Result{Stdout: tt.answer}, tt.fails
		}
		var stdout, stderr bytes.Buffer
		code := rootStatus{run: fake, as: sysrun.Cred{UID: 990, GID: 990}}.report(t.Context(), []string{"server"}, true, &stdout, &stderr)
		var got status.Report
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v: %s", name, err, stdout.String())
		}
		var keys []string
		for _, p := range got.Problems {
			keys = append(keys, p.Key)
			if status.Keys[p.Key] == "" {
				t.Errorf("%s: nobody knows the key %s", name, p.Key)
			}
		}
		web := ""
		if got.Server != nil {
			web = got.Server.Web
		}
		if code != tt.code || got.ExitCode() != code || strings.Join(keys, " ") != tt.keys || web != tt.web2 {
			t.Errorf("%s: exit %d, %q, %q, %s", name, code, keys, web, stderr.String())
		}
	}
}

// Without --json the same is there as text, and about a site nobody asks how the web interface does.
func TestStatusOfOneSiteForRoot(t *testing.T) {
	fake := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		if strings.Join(c.Args, " ") != "panel-status site a.test" {
			t.Errorf("%+v", c)
		}
		return sysrun.Result{Stdout: answerOf(t, status.Report{About: "a.test", Sites: []status.Site{{Domain: "a.test", State: "active"}}})}, nil
	}}
	var stdout bytes.Buffer
	code := rootStatus{run: fake, as: sysrun.Cred{UID: 990, GID: 990}}.report(t.Context(), []string{"site", "a.test"}, false, &stdout, io.Discard)
	if code != 0 || !strings.HasPrefix(stdout.String(), "a.test, ") || !strings.Contains(stdout.String(), "Everything that is looked at is in order.") {
		t.Errorf("exit %d, %s", code, stdout.String())
	}
}

func TestStatusForTheUserOfASite(t *testing.T) {
	domain, err := ident.ParseDomain("a.test")
	if err != nil {
		t.Fatal(err)
	}
	well := answerOf(t, status.Report{About: "a.test"})
	bad := answerOf(t, status.Report{About: "a.test", Problems: []status.Problem{{Key: "cron-failed", Title: "It has failed"}}})
	other := answerOf(t, status.Report{About: "b.test"})
	for name, tt := range map[string]struct {
		answers []string
		code    int
		asked   int32
		says    string
	}{
		"all is well":            {[]string{well}, 0, 1, `"status": "ok"`},
		"trouble":                {[]string{bad}, 1, 1, "It has failed"},
		"dropped at first":       {[]string{"", "", well}, 0, 3, `"status": "ok"`},
		"cut off at first":       {[]string{well[:len(well)/2], well}, 0, 2, `"status": "ok"`},
		"dropped all the time":   {[]string{""}, 2, 0, "There was no answer."},
		"nobody ends the answer": {[]string{"nothing"}, 2, 1, "There was no answer."},
		"about another site":     {[]string{other}, 2, 0, "There was no answer."},
	} {
		r, asked := reloadServer(t, tt.answers...)
		client := statusClient{socket: r.socket, about: domain, limit: 300 * time.Millisecond, pause: 5 * time.Millisecond}
		if tt.code != 2 {
			client.limit = 10 * time.Second
		}
		var stdout, stderr bytes.Buffer
		if code := client.report(t.Context(), true, &stdout, &stderr); code != tt.code || !strings.Contains(stdout.String(), tt.says) || strings.Contains(stdout.String(), "b.test") || stderr.Len() > 0 {
			t.Errorf("%s: exit %d, %s %s", name, code, stdout.String(), stderr.String())
		}
		if n := asked.Load(); tt.asked > 0 && n != tt.asked {
			t.Errorf("%s: %d questions, want %d", name, n, tt.asked)
		}
	}
	client := statusClient{socket: filepath.Join(t.TempDir(), "s"), about: domain, limit: 10 * time.Second, pause: time.Second}
	var stdout bytes.Buffer
	if began, code := time.Now(), client.report(t.Context(), false, &stdout, io.Discard); code != 2 || time.Since(began) > 5*time.Second || !strings.Contains(stdout.String(), "Apply its settings again in the panel") {
		t.Errorf("without a socket: exit %d after %s, %s", code, time.Since(began), stdout.String())
	}
	for _, about := range []string{api.StatusSocket("sp_a_test_x"), api.ReloadSocket("sp_a_test_x")} {
		if len(about) > 107 {
			t.Errorf("%s is too long for a socket", about)
		}
	}
}

func TestPanelStatus(t *testing.T) {
	dir := t.TempDir()
	path, socket := filepath.Join(dir, "panel.db"), filepath.Join(dir, "none")
	ask := func(uid int, args ...string) (int, status.Report, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := panelStatusFrom(context.Background(), uid, path, socket, args, &stdout, &stderr)
		var r status.Report
		if err := json.Unmarshal(stdout.Bytes(), &r); code == 0 && err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		return code, r, stderr.String()
	}
	if code, _, stderr := ask(0, "server"); code != 1 || !strings.Contains(stderr, "refusing to run as root") {
		t.Errorf("as root: exit %d, %s", code, stderr)
	}
	for _, args := range [][]string{nil, {"all"}, {"server", "x"}, {"own"}, {"own", "../x"}, {"site", "a.test", "b.test"}} {
		if code, _, _ := ask(990, args...); code != 2 {
			t.Errorf("%q: exit %d", args, code)
		}
	}
	reason := func(want string, args ...string) {
		t.Helper()
		if code, r, stderr := ask(990, args...); code != 0 || r.ExitCode() != 2 || len(r.Unknown) != 1 || !strings.Contains(r.Unknown[0].Reason, want) || strings.Contains(r.Unknown[0].Reason, dir) {
			t.Errorf("%q: exit %d, %+v, %s, want %q", args, code, r, stderr, want)
		}
	}
	reason("The panel has no database yet.", "server")
	if err := os.WriteFile(path, []byte("this is no database, but some other file that somebody has put there"), 0o600); err != nil {
		t.Fatal(err)
	}
	reason("cannot be read", "own", "a.test")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	reason("The panel does not list this site.", "own", "a.test")
	if code, r, _ := ask(990, "server"); code != 0 || r.ExitCode() != 2 || r.Server == nil || r.Server.Agent != status.Stopped || r.Server.Panel != version {
		t.Errorf("without the agent: exit %d, %+v", code, r)
	}
}
