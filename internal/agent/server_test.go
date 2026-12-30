package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func TestServerStatusTellsWhoCanLogIn(t *testing.T) {
	for output, want := range map[string]api.SSHStatus{
		"passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\n":               {Port: 22},
		"passwordauthentication yes\nkbdinteractiveauthentication no\npermitrootlogin no\n":              {Passwords: true, Port: 22},
		"passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin without-password\n": {Port: 22}, // only with a key
	} {
		a := New(&sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) {
			return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\n" + output}, nil
		}})
		if got, err := a.serverStatus(t.Context(), struct{}{}, nil); err != nil || got.SSH.Passwords != want.Passwords || got.SSH.Port != want.Port {
			t.Errorf("%q: %+v, %v", output, got, err)
		}
	}
}

// "sshd -T" leaves out Match blocks, so its answer alone would sound safer than SSH is.
func TestServerStatusNamesExceptions(t *testing.T) {
	s := newServer(t)
	socket, root := "ActiveState=inactive\nListen=\n", "no"
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if slices.Contains(c.Args, "--property=StateChangeTimestamp") {
			return sysrun.Result{Stdout: "\n"}, nil // it has never run
		}
		if c.Path == systemctl {
			return sysrun.Result{Stdout: socket}, nil
		}
		return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\npasswordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin " + root + "\n"}, nil
	}
	status := func() api.SSHStatus {
		t.Helper()
		got, err := s.serverStatus(t.Context(), struct{}{}, nil)
		if err != nil || got.SSH.Passwords {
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
	known := socket
	socket = "" // then nobody knows whether SSH runs at all
	if got := status(); !got.Unclear {
		t.Errorf("without an answer of systemd: %+v", got)
	}
	socket = known
	s.write(dropIn, "Match Address 192.0.2.0/24\n  PasswordAuthentication yes\n  PermitRootLogin prohibit-password\n")
	want := []string{
		dropIn + ` allows "PasswordAuthentication yes" below "Match Address 192.0.2.0/24"`,
		dropIn + ` allows "PermitRootLogin prohibit-password" below "Match Address 192.0.2.0/24"`,
	}
	if got := status(); got.Unclear || !slices.Equal(got.Exceptions, want) {
		t.Errorf("%+v", got)
	}
	// If everybody who has a key of root gets in as him, a block about that allows nothing more.
	root = "without-password"
	if got := status(); !slices.Equal(got.Exceptions, want[:1]) {
		t.Errorf("root is the administrator: %+v", got)
	}
	root = "no"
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
	const conf, dir, more = "/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d", "/etc/ssh/more"
	s.write(conf, "Include /etc/ssh/sshd_config.d/*.conf\nInclude more/a.conf\nInclude b.conf\nInclude /etc/extra.conf\n")
	s.write("/etc/extra.conf", "")
	s.write(dir+"/10-a.conf", "")
	s.write(more+"/c.conf", "") // a.conf was deleted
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
	touch(older, conf, dir+"/10-a.conf", dir, more)
	touch(older, "/etc/extra.conf")
	touch(newer, "/etc/ssh", "/etc") // as after every editor, and after each new site
	if stale() {
		t.Error("nothing was changed")
	}
	for _, path := range []string{conf, dir + "/10-a.conf", dir, more} { // that of the directory: a file was deleted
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
	// Somebody has prepared it elsewhere and moved it there, so its content is old.
	touch(older, conf)
	since = fmt.Sprintf("@%d\n", started.Unix())
	byContent := s.changed
	s.changed = func(path string) (time.Time, error) {
		if path == s.at(conf) {
			return newer, nil
		}
		return byContent(path)
	}
	if !stale() {
		t.Error("a file with an old time was put there")
	}
	s.changed = byContent
	// Not to know it is not the same as that all is well.
	handle := s.Handle
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == systemctl {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: "Connection timed out"}
		}
		return handle(c)
	}
	if got, err := s.serverStatus(t.Context(), struct{}{}, nil); err != nil || !got.SSH.Unclear || got.SSH.Stale {
		t.Errorf("systemd does not answer: %+v, %v", got.SSH, err)
	}
}

// A reload that opens another port than the present one can lock the owner out.
func TestServerStatusTellsOfAnotherPort(t *testing.T) {
	const more = "   1: 00000000:08AE 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 %d 1 0 100 0 0 10 0\n"
	child := func(s *sshServer, socket string) {
		s.write("/proc/651/status", "Name:\tsshd\nUid:\t0\t0\t0\t0\n")
		s.write("/proc/651/comm", "sshd\n")
		s.link(sshd.Program, "/proc/651/exe")
		s.link("socket:["+socket+"]", "/proc/651/fd/3")
	}
	second := func(s *sshServer) { // that the owner has started himself, at port 2222
		s.write("/proc/net/tcp", s.read("/proc/net/tcp")+fmt.Sprintf(more, 4712))
		child(s, "4712")
	}
	asked := false
	main := "650"
	for name, tt := range map[string]struct {
		runs  func(s *sshServer)
		ports string
		want  bool
	}{
		"the same":    {func(*sshServer) {}, "listenaddress 0.0.0.0:22\nlistenaddress [::]:22\n", false},
		"another one": {func(*sshServer) {}, "listenaddress 0.0.0.0:2222\n", true},
		"one more":    {func(*sshServer) {}, "listenaddress 0.0.0.0:22\nlistenaddress 0.0.0.0:2222\n", true},
		"one less": {func(s *sshServer) {
			s.write("/proc/net/tcp", s.read("/proc/net/tcp")+fmt.Sprintf(more, 4711))
		}, "listenaddress 0.0.0.0:22\n", true},
		"a second server":                                  {second, "listenaddress 0.0.0.0:22\n", false},
		"a second server, and another port":                {second, "listenaddress 0.0.0.0:2222\n", true},
		"a second server at the port that is new":          {second, "listenaddress 0.0.0.0:22\nlistenaddress 0.0.0.0:2222\n", true},
		"a second server, and nobody says which one it is": {func(s *sshServer) { second(s); main = "" }, "listenaddress 0.0.0.0:22\n", true},
		"a process of the server for a new connection": {func(s *sshServer) { // it still has its socket for a moment
			child(s, "4711")
		}, "listenaddress 0.0.0.0:22\n", false},
		"a process of the server, and another port": {func(s *sshServer) { child(s, "4711") }, "listenaddress 0.0.0.0:2222\n", true},
		"one that systemd has not started":          {func(*sshServer) { main = "0" }, "listenaddress 0.0.0.0:2222\n", true},
		"systemd does not say which one it is":      {func(*sshServer) { main = "" }, "listenaddress 0.0.0.0:2222\n", true},
		"nobody can tell":                           {func(s *sshServer) { s.write("/proc/net/tcp", "0: 00000000:XX 0 0A 0 0 0 0 0 0 1\n") }, "listenaddress 0.0.0.0:22\n", true},
		"none runs":                                 {func(s *sshServer) { s.write("/proc/net/tcp", "") }, "listenaddress 0.0.0.0:2222\n", false},
	} {
		s := newSSHServer(t)
		main, asked = "650", false
		s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
			if c.Path == systemctl && slices.Contains(c.Args, "--property=MainPID") {
				asked = true
				if main == "" {
					return sysrun.Result{}, &sysrun.ExitError{Cmd: c.Path, Code: 1}
				}
				return sysrun.Result{Stdout: main + "\n"}, nil
			}
			if c.Path == systemctl {
				return sysrun.Result{Stdout: "@1\n"}, nil
			}
			return sysrun.Result{Stdout: tt.ports + "passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\n"}, nil
		}
		tt.runs(s)
		if got, err := s.serverStatus(t.Context(), struct{}{}, nil); err != nil || got.SSH.OtherPort != tt.want {
			t.Errorf("%s: %+v, %v", name, got.SSH, err)
		}
		if name == "the same" && asked { // every page asks for this
			t.Error("systemd is asked without need")
		}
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

// Root has changed directives of his own. "nginx -t" would look at a file that nginx does not use.
func TestReloadNginxTestsWhatItUses(t *testing.T) {
	s := newServer(t)
	const test, reload = "/usr/sbin/nginx -t -q -c " + nginxConf, "/usr/bin/systemctl reload-or-restart " + nginxService
	var said []string
	p := func(line string) { said = append(said, line) }
	if err := s.ReloadNginx(t.Context(), p); err != nil || !slices.Contains(s.lines(), test) || !slices.Contains(s.lines(), reload) {
		t.Errorf("%v, %q", err, s.lines())
	}
	s.reset()
	s.fail[test] = `nginx: [emerg] unknown directive "gzipp" in /etc/nginx/simple-panel.d/a.test/own.conf:1`
	if err := s.ReloadNginx(t.Context(), p); err == nil || !strings.Contains(err.Error(), "own.conf:1") || !strings.Contains(err.Error(), "Nothing was reloaded") || slices.Contains(s.lines(), reload) {
		t.Errorf("a mistake: %v, %q", err, s.lines())
	}
	delete(s.fail, test)
	s.fail["reload-or-restart"] = "Job for nginx.service failed."
	if err := s.ReloadNginx(t.Context(), p); err == nil || !strings.Contains(err.Error(), "Job for nginx.service failed") {
		t.Errorf("systemd refuses: %v", err)
	}
	// Somebody at the terminal sees why nothing happens.
	delete(s.fail, "reload-or-restart")
	synctest.Test(t, func(t *testing.T) {
		release, err := s.acquire(t.Context(), changeLock)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(time.Minute, release)
		said = nil
		if err := s.ReloadNginx(t.Context(), p); err != nil || len(said) != 2 || !strings.HasPrefix(said[0], "Waiting") {
			t.Errorf("while something else works: %v, %q", err, said)
		}
	})
}

// "nginx -t" calls it right if a port is taken, and the reload only sends a signal.
func TestARefusedReloadIsNoticed(t *testing.T) {
	quickReloads(t)
	const (
		bind   = "2026/12/25 03:00:25 [emerg] 100#100: bind() to 0.0.0.0:8081 failed (98: Address already in use)\n"
		taken  = bind + bind + "2026/12/25 03:00:25 [emerg] 100#100: still could not bind()\n"
		zone   = "2026/12/25 03:00:30 [emerg] 100#100: limit_req \"a\" uses the \"$args\" key while previously it used the \"$uri\" key\n"
		before = "2026/12/24 03:00:30 [emerg] 100#100: from yesterday\n"
	)
	for name, tt := range map[string]struct {
		log     string
		workers []string // after the reload
		refused string
		says    string
	}{
		"all is well":        {"", []string{"101", "103"}, "", "nginx uses it"},
		"a port became free": {bind, []string{"103"}, "", "nginx uses it"},
		"a port is taken":    {taken, []string{"101"}, "bind() to 0.0.0.0:8081 failed (98: Address already in use)", ""},
		"it still tries":     {bind, []string{"101"}, "bind() to 0.0.0.0:8081 failed", ""},
		"a zone with a key":  {zone, []string{"101"}, `limit_req "a" uses the "$args" key`, ""},
		"it says nothing":    {"", []string{"101"}, "", "Whether it does is not known yet"},
		// As nginx writes the path "/a\n2026/12/25 ... still could not bind()\nb" of a visitor.
		"a visitor": {"2026/12/25 03:00:25 [error] 101#101: *1 open() \"/var/www/a [emerg] 100#100: x\" failed\n2026/12/25 03:00:25 [emerg] 1#1: " +
			"limit_req from a visitor\n2026/12/25 03:00:25 [emerg] 101#101: *2 [emerg] 100#100: x\n [emerg] 100#100: x\n", []string{"101"}, "", "Whether it does is not known yet"},
		"no end of the line yet": {"2026/12/25 03:00:25 [emerg] 100#100: limit_req", []string{"101"}, "", "Whether it does is not known yet"},
		"only another warning":   {"2026/12/25 03:00:30 [warn] 1#1: x\n", []string{"101"}, "", "Whether it does is not known yet"},
	} {
		s := newServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.write(nginxErrors, before)
		s.workers("101")
		s.before = func(line string) {
			if strings.Contains(line, "reload-or-restart nginx") {
				s.write(nginxErrors, s.read(nginxErrors)+tt.log)
				s.workers(tt.workers...)
			}
		}
		var said string
		err := s.ReloadNginx(t.Context(), func(line string) { said += line })
		if (err != nil) != (tt.refused != "") || err != nil && (!strings.Contains(err.Error(), tt.refused) || strings.Contains(err.Error(), "yesterday")) || !strings.Contains(said, tt.says) {
			t.Errorf("%s: %v, said %q", name, err, said)
		}
		// The change of a site is no success either, and is taken back.
		s.workers("101")
		spec.Aliases = []ident.Domain{domain(t, "b.test")}
		told := false
		_, err = exclusively(s.Agent, s.applySite)(t.Context(), spec, func(line string) {
			told = told || strings.Contains(line, "It is not known yet whether it uses that")
		})
		if told != strings.HasPrefix(tt.says, "Whether") {
			t.Errorf("%s: a job says that it is not known: %v", name, told)
		}
		if err != nil && strings.Contains(err.Error(), "$args") { // only root sees a value
			t.Errorf("%s: the job says %v", name, err)
		}
		if (err != nil) != (tt.refused != "") || strings.Contains(s.read(vhostPath(spec.Domain)), "b.test") != (tt.refused == "") {
			t.Errorf("%s: a change of a site: %v", name, err)
		}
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
		_, err := s.applyNginx(t.Context(), func(txn *sysrun.Txn) error {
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

func TestServerStatusDescribesTheMachine(t *testing.T) {
	s := newSSHServer(t)
	s.now = func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) }
	s.write("/proc/loadavg", "0.50 1.25 2.00 1/200 3000\n")
	s.write("/proc/meminfo", "MemTotal:        2048000 kB\nMemFree: 100 kB\nMemAvailable:    1024000 kB\n")
	s.write("/proc/uptime", "3600.50 100.00\n")
	s.write("/proc/sys/kernel/random/boot_id", "one\n")
	devices := map[string]uint64{"/": 1, "/var": 1, "/var/www": 2, "/boot": 3, redisDataDir: 4, siteLogDir: 5, localRepository: 2}
	s.disk = func(path string) (api.Disk, uint64, error) {
		path = "/" + strings.TrimPrefix(strings.TrimPrefix(path, s.root), "/")
		device, ok := devices[path]
		if !ok {
			return api.Disk{}, 0, os.ErrNotExist
		}
		return api.Disk{Used: 1, Total: 2, Percent: 50}, device, nil
	}
	status := func() api.ServerStatus {
		t.Helper()
		got, err := s.serverStatus(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := status()
	if got.MemoryMB != 2000 || got.FreeMB != 1000 || got.Load != [3]float64{0.5, 1.25, 2} || got.CPUs < 1 || got.Boot != "one" || !got.Started.Equal(time.Date(2026, 12, 24, 8, 59, 59, 0, time.UTC)) || got.Reboot != nil {
		t.Errorf("%+v", got)
	}
	var paths []string
	for _, disk := range got.Disks {
		paths = append(paths, disk.Path)
	}
	if !slices.Equal(paths, []string{"/", "/var/www", "/boot", redisDataDir, siteLogDir}) {
		t.Errorf("disks %q", paths)
	}

	// One that fails is named, whatever the others say.
	disk := s.disk
	s.disk = func(path string) (api.Disk, uint64, error) {
		if strings.HasSuffix(path, "/var/lib/mysql") {
			return api.Disk{}, 0, errors.New("input/output error")
		}
		return disk(path)
	}
	if got := status(); len(got.Disks) != 5 || !slices.Equal(got.UnknownDisks, []string{"/var/lib/mysql"}) {
		t.Errorf("disks %+v, not known %q", got.Disks, got.UnknownDisks)
	}
	if err := os.Remove(s.at("/proc/loadavg")); err != nil {
		t.Fatal(err)
	}
	if got := status(); got.Load[0] >= 0 {
		t.Errorf("load %v", got.Load)
	}

	s.write(rebootFile, "*** System restart required ***\n")
	if got := status().Reboot; got == nil || len(got.Packages) > 0 || got.Since.IsZero() {
		t.Errorf("without a list: %+v", got)
	}
	s.write(rebootFile+".pkgs", "linux-image-6.12\nlibc6\nlibc6\n<script>\n")
	if got := status().Reboot; got == nil || !slices.Equal(got.Packages, []string{"linux-image-6.12", "libc6"}) {
		t.Errorf("%+v", got)
	}
}

func TestDiskOf(t *testing.T) {
	d, device, err := diskOf(t.TempDir())
	if err != nil || device == 0 || d.Total == 0 || d.Used > d.Total || d.Percent < 0 || d.Percent > 100 {
		t.Errorf("%+v, %d, %v", d, device, err)
	}
	for _, tt := range [][3]uint64{{0, 0, 0}, {0, 10, 0}, {10, 10, 100}, {1, 1000, 1}, {849, 1000, 85}} {
		if got := percent(tt[0], tt[1]); got != int(tt[2]) {
			t.Errorf("percent(%d, %d) = %d, want %d", tt[0], tt[1], got, tt[2])
		}
	}
}

func TestRebootServer(t *testing.T) {
	const reboot = systemctl + " reboot"
	start := func(t *testing.T) *sshServer {
		s := newSSHServer(t)
		s.write("/proc/sys/kernel/random/boot_id", "one\n")
		for _, unit := range []string{nginxService, panelSocketUnit, agentSocketUnit, sshService, "systemd-networkd.service"} {
			s.enabled[unit], s.running[unit] = true, true
		}
		s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
			if slices.Contains(c.Args, "--property=StateChangeTimestamp") {
				return sysrun.Result{Stdout: "@1798138674\n"}, nil
			}
			return s.handleSSH(c)
		}
		for _, path := range []string{"/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d", "/etc/ssh/sshd_config.d/50-provider.conf"} {
			if err := os.Chtimes(s.at(path), time.Unix(1798130000, 0), time.Unix(1798130000, 0)); err != nil {
				t.Fatal(err)
			}
		}
		s.reset()
		return s
	}
	ask := func(s *sshServer, ctx context.Context, boot string) (said string, err error) {
		_, err = s.rebootServer(ctx, api.ServerReboot{Boot: boot}, func(line string) { said += line + "\n" })
		return said, err
	}
	old := rebootWait
	rebootWait = time.Second // for what is not refused, although it should be
	defer func() { rebootWait = old }()
	asked := func(s *sshServer) bool { return slices.Contains(s.lines(), reboot) }

	t.Run("programs may finish their work", func(t *testing.T) {
		s := start(t)
		if said, _ := ask(s, t.Context(), "one"); strings.Contains(said, "Programs of sites") {
			t.Errorf("there are none, but %q", said)
		}
		s = start(t)
		s.write(programUnitPath("sp_a", "queue"), "")
		if said, _ := ask(s, t.Context(), "one"); !strings.Contains(said, "may finish that first, for at most 10 minutes") {
			t.Errorf("said %q", said)
		}
		if old <= api.ShutdownMinutes*time.Minute {
			t.Errorf("the agent gives the restart up after %s, while programs still work", old)
		}
	})
	t.Run("the server stops the agent", func(t *testing.T) {
		s := start(t)
		stopping, stop := context.WithCancel(t.Context())
		s.before = func(line string) {
			if line == reboot {
				stop()
			}
		}
		before, err := ask(s, rpc.Attached(t.Context(), stopping), "one")
		if wantErr(t, err, rpc.CodeGoesOn); !asked(s) {
			t.Errorf("ran %q", s.lines())
		}
		// The agent after the restart is asked the same.
		s.write("/proc/sys/kernel/random/boot_id", "two\n")
		s.reset()
		after, err := ask(s, t.Context(), "one")
		if err != nil || asked(s) || !strings.HasPrefix(after, before) || !strings.Contains(after, "has restarted") {
			t.Errorf("before %q, after %q, %v", before, after, err)
		}
	})
	t.Run("nothing happens", func(t *testing.T) {
		old := rebootWait
		rebootWait = time.Millisecond
		defer func() { rebootWait = old }()
		_, err := ask(start(t), t.Context(), "one")
		wantError(t, err, rpc.CodeFailed, "has not restarted within")
	})
	for name, tt := range map[string]struct {
		boot       string
		change     func(*sshServer)
		code, says string
	}{
		"no boot":  {"", func(*sshServer) {}, rpc.CodeInvalid, "which start"},
		"packages": {"one", func(s *sshServer) { s.held[packageLocks[1]] = true }, rpc.CodeConflict, "packages are being installed"},
		"a backup": {"one", func(s *sshServer) { s.running[backupService] = true }, rpc.CodeConflict, "a backup is running"},
		"half a kernel": {"one", func(s *sshServer) {
			s.dpkg = "installed nginx\nunpacked linux-image-6.12\nconfig-files old\n"
		}, rpc.CodeConflict, "linux-image-6.12"},
		"half an initramfs": {"one", func(s *sshServer) { s.dpkg = "triggers-pending initramfs-tools\n" }, rpc.CodeConflict, "\"Finish the installation\""},
		"a boot loader":     {"one", func(s *sshServer) { s.dpkg = "half-configured grub-efi-arm64\n" }, rpc.CodeConflict, "grub-efi-arm64"},
		"dpkg says nothing": {"one", func(s *sshServer) { s.fail["dpkg-query"] = "no such file" }, rpc.CodeFailed, "half installed"},
		"nginx is off":      {"one", func(s *sshServer) { delete(s.enabled, nginxService) }, rpc.CodeConflict, "sudo systemctl enable nginx.service"},
		"the panel is off":  {"one", func(s *sshServer) { delete(s.enabled, panelSocketUnit) }, rpc.CodeConflict, "sudo systemctl enable simple-panel.socket"},
		"MariaDB is in use": {"one", func(s *sshServer) {
			release, err := s.useMariaDB(s.t.Context(), time.Second)
			if err != nil {
				s.t.Fatal(err)
			}
			s.t.Cleanup(release)
		}, rpc.CodeConflict, "a backup, a restore"},
		"packages begin right after the look": {"one", func(s *sshServer) {
			s.Agent.holdPackages = func() (func(), error) { return nil, nil }
		}, rpc.CodeConflict, "packages are being installed"},
		"SSH is off":     {"one", func(s *sshServer) { delete(s.enabled, sshService) }, rpc.CodeConflict, "sudo systemctl enable ssh.service"},
		"SSH is masked":  {"one", func(s *sshServer) { s.shown[sshService] = "LoadState=masked\nUnitFileState=masked\n" }, rpc.CodeConflict, "sudo systemctl unmask ssh.service && sudo systemctl enable ssh.service && sudo systemctl reboot"},
		"another target": {"one", func(s *sshServer) { s.notInTree[sshService] = true }, rpc.CodeConflict, "systemctl get-default"},
		"an SSH server that systemd does not know": {"one", func(s *sshServer) { s.running[sshService] = false }, rpc.CodeConflict, "(PID 650) was not started by systemd"},
		"an SSH server that systemd has lost": {"one", func(s *sshServer) {
			s.running[sshService] = false
			s.write("/proc/650/cgroup", "0::/system.slice/ssh.service\n")
		}, rpc.CodeConflict, "Do not end or restart the SSH server now"},
		"an SSH server that systemd has lost, and that is masked": {"one", func(s *sshServer) {
			s.running[sshService], s.shown[sshService] = false, "LoadState=masked\n"
			s.write("/proc/650/cgroup", "0::/system.slice/ssh.service\n")
		}, rpc.CodeConflict, "sudo systemctl unmask ssh.service && sudo systemctl enable ssh.service && sudo systemctl reboot"},
		"no SSH server": {"one", func(s *sshServer) {
			s.running[sshService] = false
			s.write("/proc/net/tcp", "")
		}, rpc.CodeConflict, "no SSH server runs"},
		"the socket is off": {"one", func(s *sshServer) { s.running[sshSocket] = true }, rpc.CodeConflict, "sudo systemctl enable ssh.socket"},
		"the service of the socket": {"one", func(s *sshServer) {
			s.running[sshSocket], s.enabled[sshSocket], s.running[sshService] = true, true, false
			s.shown[sshService] = "LoadState=masked\n"
		}, rpc.CodeConflict, "sudo systemctl unmask ssh.service"},
		"SSH is not to be run": {"one", func(s *sshServer) { s.write(sshNotToBeRun, "") }, rpc.CodeConflict, "sudo rm " + sshNotToBeRun},
		"files that nobody tried": {"one", func(s *sshServer) {
			at := time.Now().Add(-time.Minute)
			s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
				if slices.Contains(c.Args, "--property=StateChangeTimestamp") {
					return sysrun.Result{Stdout: fmt.Sprintf("@%d\n", at.Add(-time.Hour).Unix())}, nil
				}
				return s.handleSSH(c)
			}
			if err := os.Chtimes(s.at("/etc/ssh/sshd_config"), at, at); err != nil {
				s.t.Fatal(err)
			}
		}, rpc.CodeConflict, "sudo systemctl reload ssh.service"},
		"files that nobody tried, with another port": {"one", func(s *sshServer) {
			s.write("/etc/ssh/sshd_config.d/50-provider.conf", "Port 2222\n")
		}, rpc.CodeConflict, "Run on the server: sudo simple-panel setup."},
		"the network is off":      {"one", func(s *sshServer) { delete(s.enabled, "systemd-networkd.service") }, rpc.CodeConflict, "sudo systemctl enable systemd-networkd.service"},
		"no network that we know": {"one", func(s *sshServer) { s.running["systemd-networkd.service"] = false }, rpc.CodeConflict, "what brings up its network"},
		"the network has failed": {"one", func(s *sshServer) {
			s.running["systemd-networkd.service"] = false
			s.enabled["networking.service"], s.states["networking.service"] = true, "failed failed"
		}, rpc.CodeConflict, "systemctl status networking.service"},
		"something it needs is masked": {"one", func(s *sshServer) {
			s.shown[sshService], s.shown["keys.service"] = "Requires=sysinit.target -.mount keys.service\n", "LoadState=masked\n"
		}, rpc.CodeConflict, "sudo systemctl unmask keys.service"},
		"systemd is silent":  {"one", func(s *sshServer) { s.fail["list-dependencies"] = "Connection timed out" }, rpc.CodeFailed, "whether you could log in"},
		"nginx is broken":    {"one", func(s *sshServer) { s.fail[nginxProgram+" -t"] = "nginx: [emerg] unknown directive" }, rpc.CodeFailed, "unknown directive"},
		"systemd refuses it": {"one", func(s *sshServer) { s.fail[reboot] = "Operation inhibited" }, rpc.CodeFailed, "Operation inhibited"},
	} {
		t.Run(name, func(t *testing.T) {
			instantChecks(t)
			s := start(t)
			tt.change(s)
			_, err := ask(s, t.Context(), tt.boot)
			wantError(t, err, tt.code, tt.says)
			if name != "systemd refuses it" && asked(s) {
				t.Errorf("ran %q", s.lines())
			}
		})
	}
	t.Run("other ways that work", func(t *testing.T) {
		for name, change := range map[string]func(*sshServer){
			"by the socket": func(s *sshServer) {
				s.running[sshSocket], s.enabled[sshSocket], s.running[sshService] = true, true, false
				delete(s.enabled, sshService)
			},
			"while it reads its files": func(s *sshServer) { s.states[sshService] = "reloading reload" },
			"netplan": func(s *sshServer) {
				const networkd = "systemd-networkd.service"
				s.shown[networkd] = "UnitFileState=enabled-runtime\n"
				s.write("/run/systemd/generator.early/multi-user.target.wants/"+networkd, "")
			},
		} {
			s := start(t)
			change(s)
			hold, err := s.mayReboot(t.Context())
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			// Until the server goes down.
			if _, what, err := s.holdMariaDB(t.Context()); err != nil || what == "" {
				t.Errorf("%s: MariaDB can be restarted: %v", name, err)
			}
			if _, err := s.useMariaDB(t.Context(), 0); err == nil || !s.held[packageLocks[0]] {
				t.Errorf("%s: something can begin", name)
			}
			hold()
			if release, err := s.useMariaDB(t.Context(), time.Second); err != nil || s.held[packageLocks[0]] {
				t.Errorf("%s: not free afterwards: %v", name, err)
			} else {
				release()
			}
		}
	})
	t.Run("nobody could log in", func(t *testing.T) {
		s := start(t)
		s.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
			if c.Path == systemctl {
				return sysrun.Result{Stdout: "@1798138674\n"}, nil
			}
			return sysrun.Result{Stderr: "Bad configuration option"}, &sysrun.ExitError{Code: 255, Stderr: "Bad configuration option"}
		}
		_, err := ask(s, t.Context(), "one")
		if wantError(t, err, rpc.CodeFailed, "SSH server would not start again: Bad configuration option"); asked(s) {
			t.Errorf("ran %q", s.lines())
		}
	})
}

// A disk in the network that does not answer must not hold up every page.
func TestADiskThatDoesNotAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l diskLook
		var asked atomic.Int32
		slow := func() ([]api.Disk, []string) {
			asked.Add(1)
			time.Sleep(time.Minute)
			return []api.Disk{{Path: "/"}}, nil
		}
		for range 3 {
			began := time.Now()
			if got, _ := l.look(slow); got != nil || time.Since(began) > diskWait {
				t.Errorf("%+v after %s", got, time.Since(began))
			}
		}
		if n := asked.Load(); n != 1 {
			t.Errorf("asked %d times", n)
		}
		time.Sleep(2 * time.Minute)
		if got, _ := l.look(func() ([]api.Disk, []string) { return []api.Disk{{Path: "/"}}, nil }); len(got) != 1 {
			t.Errorf("once it answers: %+v", got)
		}
	})
}

// Root has broken something of his own. A change of a site fails, and nginx refuses the previous files
// as well. If it has never used others, nothing is left half done.
func TestAChangeThatNginxHasNeverReadIsUndone(t *testing.T) {
	quickReloads(t)
	const (
		refused = "2026/12/25 03:00:25 [emerg] 100#100: unknown directive \"nonsense\"\n"
		test    = "nginx -t"
		reload  = "reload-or-restart nginx"
	)
	for name, tt := range map[string]struct {
		rejects string                                // what "nginx -t" says
		first   func(s *server, cancel func()) string // at the first test or reload, and what is in the log then
		at      string
		half    bool
	}{
		"the test finds it": {rejects: `nginx: [emerg] unknown directive "nonsense"`},
		"only the reload":   {},
		// Then it may have read the change.
		"somebody else reloads before the test":   {`nginx: [emerg] unknown directive "nonsense"`, func(s *server, _ func()) string { s.workers("102"); return "" }, test, true},
		"somebody else reloads before the reload": {"", func(s *server, _ func()) string { s.workers("102"); return "" }, test, true},
		"the time is up": {"", func(_ *server, cancel func()) string { cancel(); return "" }, reload, true},
	} {
		s := newServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.workers("101")
		s.write(nginxErrors, "")
		if tt.rejects != "" {
			s.fail[test] = tt.rejects
		}
		ctx, cancel := context.WithCancel(t.Context())
		first := tt.first
		s.before = func(line string) {
			text := refused
			if first != nil && strings.Contains(line, tt.at) {
				text, first = first(s, cancel), nil
			}
			if strings.Contains(line, reload) {
				s.write(nginxErrors, s.read(nginxErrors)+text)
			}
		}
		changed := spec
		changed.Aliases = []ident.Domain{domain(t, "b.test")}
		_, err := s.applySite(ctx, changed, quiet)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "nonsense") {
			t.Errorf("%s: %v", name, err)
		}
		s.before = nil
		if state := s.status(spec); strings.Contains(state.Attention, "interrupted") != tt.half || strings.Contains(s.read(vhostPath(spec.Domain)), "b.test") {
			t.Errorf("%s: afterwards %+v", name, state)
		}
	}
}

func quickReloads(t *testing.T) {
	t.Helper()
	oldDelay, oldGrace, oldRefused := workerDelay, reloadGrace, refusedGrace
	t.Cleanup(func() { workerDelay, reloadGrace, refusedGrace = oldDelay, oldGrace, oldRefused })
	workerDelay, reloadGrace, refusedGrace = time.Millisecond, 50*time.Millisecond, 20*time.Millisecond
}

// Even who knows the number of the main process cannot have a change of a site taken back.
func TestAVisitorCannotRefuseAReload(t *testing.T) {
	quickReloads(t)
	reloadGrace, refusedGrace = time.Minute, time.Minute
	s := newServer(t)
	s.workers("101")
	s.before = func(line string) {
		if strings.Contains(line, "reload-or-restart nginx") {
			s.write(nginxErrors, "2026/12/25 03:00:25 [emerg] 100#100: from a visitor\n")
			time.AfterFunc(20*time.Millisecond, func() { s.write("/proc/102/status", "Name:\tnginx\nState:\tS (sleeping)\nPPid:\t100\n") })
		}
	}
	if used, err := s.watchReload(t.Context()); err != nil || !used {
		t.Errorf("%v, %v", used, err)
	}
}

// Visitors can make the log large, before the reload and meanwhile.
func TestTheLogOfNginxIsReadInParts(t *testing.T) {
	s := newServer(t)
	s.write("/run/nginx.pid", "100\n")
	const refused = "2026/12/25 03:00:25 [emerg] 100#100: limit_req\n"
	other := strings.Repeat("2026/12/25 03:00:25 [error] 101#101: *1 open() failed\n", 1000)
	add := func(text string) {
		t.Helper()
		f, err := os.OpenFile(s.at(nginxErrors), os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			_, err = f.WriteString(text)
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	watch := func() *nginxRefusal {
		t.Helper()
		w, err := s.watchRefusal()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.close)
		return w
	}
	position := func(w *nginxRefusal) int64 {
		t.Helper()
		at, err := w.log.Seek(0, io.SeekCurrent)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}

	s.write(nginxErrors, refused+other)
	before := int64(len(refused + other))
	w := watch()
	w.read()
	if w.reason != "" || position(w) != before {
		t.Errorf("what was there before: %+v", w)
	}
	add(refused[:30]) // a line can come in two parts
	w.read()
	add(refused[30:])
	if w.read(); w.reason != "limit_req" || !w.final {
		t.Errorf("a line in two parts: %+v", w)
	}
	read := position(w)
	add(other)
	if w.read(); position(w) != read {
		t.Error("it goes on although the reason is known")
	}

	w = watch()
	add(refused + strings.Repeat(other, mostErrors/len(other)+1) + refused[:20])
	if w.read(); w.reason != "" || len(w.rest) > 4<<10 {
		t.Errorf("more than is read at once: %q, %d bytes are kept", w.reason, len(w.rest))
	}
	add(refused[20:])
	if w.read(); w.reason != "limit_req" {
		t.Errorf("the last lines of many: %q", w.reason)
	}

	w = watch() // and then the log is begun anew
	if err := os.Rename(s.at(nginxErrors), s.at(nginxErrors+".1")); err != nil {
		t.Fatal(err)
	}
	if w.read(); w.reason != "" {
		t.Errorf("without a log: %q", w.reason)
	}
	s.write(nginxErrors, refused)
	if w.read(); w.reason != "limit_req" {
		t.Errorf("a new log: %q", w.reason)
	}
}
