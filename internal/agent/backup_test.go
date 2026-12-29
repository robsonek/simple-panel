package agent

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// fakeSnapshot is a snapshot of fakeRestic, with the content of its files.
type fakeSnapshot struct {
	snapshot
	host  string
	tags  []string
	files map[string]string // by path in the sandbox
}

type fakeRepo struct {
	password  string
	snapshots []fakeSnapshot
	locks     []fakeLock
	id        string // of the repository, see identity
}

// identity is the ID that restic gives a repository when it makes it.
func (r *fakeRepo) identity() string {
	if r.id == "" {
		sum := sha256.Sum256([]byte(rand.Text()))
		r.id = hex.EncodeToString(sum[:])
	}
	return r.id
}

// fakeLock is a lock that a program which was killed has left, or that somebody else holds.
type fakeLock struct {
	Time      time.Time `json:"time"`
	Exclusive bool      `json:"exclusive"`
	Hostname  string    `json:"hostname"`
	Damaged   bool      `json:"-"` // nobody can read it, so restic refuses to work next to it
}

// fakeRestic does what restic does in the sandbox, on repositories in memory.
type fakeRestic struct {
	s     *server
	repos map[string]*fakeRepo // by address, and those of copies by their directory on the server
	now   func() time.Time
	// fail makes a command of restic fail with this output, by "COMMAND ADDRESS".
	fail map[string]string
	// during is called while a backup runs.
	during func()
	// listed is called when the snapshots were read, before the caller gets them.
	listed func()
	// unreadable makes the backups of a host lack a file, by host.
	unreadable map[string]bool
	n          int
	hostname   string // in the sandbox, of the last command
	// progress is what a copy says on its way, and lost makes it leave the snapshot out.
	progress string
	lost     bool
}

func resticExit(code int, stderr string) (sysrun.Result, error) {
	return sysrun.Result{Stderr: stderr}, &sysrun.ExitError{Cmd: bubblewrap, Code: code, Stderr: stderr}
}

func (f *fakeRestic) run(c sysruntest.Call) (sysrun.Result, error) {
	binds := map[string]string{} // by path in the sandbox
	i := slices.Index(c.Args, resticProgram)
	for j, arg := range c.Args[:i] {
		if arg == "--bind" || arg == "--ro-bind" {
			binds[c.Args[j+2]] = c.Args[j+1]
		}
		if arg == "--hostname" {
			f.hostname = c.Args[j+1]
		}
	}
	args := c.Args[i+1:]
	address := args[slices.Index(args, "-r")+1]
	env := map[string]string{}
	for _, e := range c.Env {
		name, value, _ := strings.Cut(e, "=")
		env[name] = value
	}
	var command string
	var rest []string
	for j := 0; j < len(args); j++ {
		switch arg := args[j]; {
		case slices.Contains([]string{"-r", "--cache-dir", "-o", "--retry-lock", "--host", "--exclude", "--tag", "--max-unused", "--read-data-subset", "--archive", "--stdin-filename", "--from-repo"}, arg):
			if arg == "--host" {
				rest = append(rest, "host="+args[j+1])
			}
			if arg == "--tag" {
				rest = append(rest, "tag="+args[j+1])
			}
			j++
		case strings.HasPrefix(arg, "-"):
		case command == "":
			command = arg
		default:
			rest = append(rest, arg)
		}
	}
	if stderr, ok := f.fail[command+" "+address]; ok {
		if command == "backup" { // which is the only one that is started with MergeStderr
			return sysrun.Result{Stdout: stderr + "\n"}, &sysrun.ExitError{Cmd: bubblewrap, Code: 1}
		}
		return resticExit(1, stderr)
	}
	key := address
	if address == sandboxCopy {
		key = strings.TrimPrefix(binds[address], f.s.root)
		if there, _ := f.s.exists(key + "/config"); !there {
			delete(f.repos, key) // it is worth what is on the disk
		}
	}
	repo := f.repos[key]
	switch {
	case command == "init" && address == sandboxCopy:
		if repo != nil {
			return resticExit(1, "Fatal: create repository at "+address+" failed: config file already exists")
		}
		f.repos[key] = &fakeRepo{password: env["RESTIC_PASSWORD"]}
		return sysrun.Result{}, os.WriteFile(f.s.at(key+"/config"), nil, 0o600)
	case command == "init":
		if keys, _ := os.ReadDir(f.s.at(localRepository + "/keys")); address == localAddress && len(keys) > 0 {
			return resticExit(1, "Fatal: create key in repository at "+address+" failed: repository already contains keys")
		}
		f.repos[address] = &fakeRepo{password: env["RESTIC_PASSWORD"]}
		return sysrun.Result{}, nil
	case repo == nil:
		return resticExit(10, "Fatal: repository does not exist")
	case repo.password != env["RESTIC_PASSWORD"]:
		return resticExit(12, "Fatal: wrong password or no key found")
	}
	needsAll := command == "forget" || command == "prune"
	if command != "unlock" && !slices.Contains(args, "--no-lock") && slices.ContainsFunc(repo.locks, func(l fakeLock) bool { return l.Exclusive || l.Damaged || needsAll }) {
		return resticExit(11, "Fatal: unable to create lock in backend: repository is already locked")
	}
	switch command {
	case "unlock":
		repo.locks = slices.DeleteFunc(repo.locks, func(l fakeLock) bool {
			return slices.Contains(args, "--remove-all") || f.now().Sub(l.Time) > 30*time.Minute
		})
	case "list":
		var ids []string
		if rest[0] == "locks" {
			for i := range repo.locks {
				ids = append(ids, fmt.Sprintf("%064x\n", i))
			}
		}
		return sysrun.Result{Stdout: strings.Join(ids, "")}, nil
	case "cat":
		if rest[0] == "lock" {
			var i int
			fmt.Sscanf(rest[1], "%x", &i)
			if repo.locks[i].Damaged {
				return resticExit(1, "Fatal: ciphertext verification failed")
			}
			data, err := json.Marshal(repo.locks[i])
			return sysrun.Result{Stdout: string(data)}, err
		}
		return sysrun.Result{Stdout: fmt.Sprintf(`{"version": 2, "id": %q}`+"\n", repo.identity())}, nil
	case "copy":
		source := args[slices.Index(args, "--from-repo")+1]
		from := f.repos[source]
		if from == nil || from.password != env["RESTIC_FROM_PASSWORD"] {
			return resticExit(12, "Fatal: wrong password or no key found")
		}
		if err := os.WriteFile(f.s.at(key+"/data"), nil, 0o600); err != nil {
			return sysrun.Result{}, err
		}
		if stderr, ok := f.fail["copy from "+source]; ok {
			return resticExit(1, stderr)
		}
		for _, snap := range from.snapshots {
			if snap.ID == rest[0] && !f.lost {
				sum := sha256.Sum256([]byte("copy of " + snap.ID))
				snap.ID = hex.EncodeToString(sum[:]) // restic gives it another one
				repo.snapshots = append(repo.snapshots, snap)
			}
		}
		return sysrun.Result{Stdout: f.progress}, nil // also if there was none
	case "backup":
		if f.during != nil {
			f.during()
		}
		f.n++
		snap := fakeSnapshot{files: map[string]string{}}
		snap.ID, snap.Time = fmt.Sprintf("%064x", f.n), f.now()
		for _, arg := range rest {
			if host, ok := strings.CutPrefix(arg, "host="); ok {
				snap.host = host
			} else if tag, ok := strings.CutPrefix(arg, "tag="); ok {
				snap.tags = append(snap.tags, tag)
				if reason, ok := strings.CutPrefix(tag, "reason="); ok {
					snap.Reason = reason
				}
			} else if err := snap.add(binds[arg], arg); err != nil {
				return sysrun.Result{}, err
			}
		}
		repo.snapshots = append(repo.snapshots, snap)
		if f.unreadable[snap.host] {
			out := `{"message_type":"error","error":{"message":"read /files/x: input/output error"},"item":"/files/x"}` + "\n" +
				fmt.Sprintf(`{"message_type":"summary","snapshot_id":%q}`+"\n", snap.ID)
			return sysrun.Result{Stdout: out}, &sysrun.ExitError{Cmd: bubblewrap, Code: 3}
		}
		return sysrun.Result{Stdout: fmt.Sprintf(`{"message_type":"summary","snapshot_id":%q,"total_bytes_processed":%d}`+"\n", snap.ID, snap.size())}, nil
	case "snapshots":
		if f.listed != nil {
			defer f.listed()
		}
		var list []map[string]any
		for _, snap := range repo.snapshots {
			list = append(list, map[string]any{"id": snap.ID, "time": snap.Time, "hostname": snap.host, "tags": snap.tags,
				"summary": map[string]any{"total_bytes_processed": max(snap.Size, int64(snap.size())), "data_added_packed": snap.Added}})
		}
		data, err := json.Marshal(list)
		return sysrun.Result{Stdout: string(data)}, err
	case "forget":
		repo.snapshots = slices.DeleteFunc(repo.snapshots, func(snap fakeSnapshot) bool { return slices.Contains(rest, snap.ID) })
	case "dump":
		id, tree, isTree := strings.Cut(rest[0], ":")
		j := slices.IndexFunc(repo.snapshots, func(snap fakeSnapshot) bool { return snap.ID == id })
		if j < 0 {
			return resticExit(1, "Fatal: failed to find snapshot")
		}
		if isTree {
			return sysrun.Result{Stdout: repo.snapshots[j].tar(tree)}, nil
		}
		content, ok := repo.snapshots[j].files[rest[1]]
		if !ok {
			return resticExit(1, "Fatal: cannot dump file: path not found in snapshot")
		}
		return sysrun.Result{Stdout: content}, nil
	}
	return sysrun.Result{}, nil
}

func (snap *fakeSnapshot) add(source, target string) error {
	return filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || strings.Contains(path, "/.sp/") {
			return err
		}
		data, err := os.ReadFile(path)
		snap.files[target+strings.TrimPrefix(path, source)] = string(data)
		return err
	})
}

func (snap *fakeSnapshot) size() (n int) {
	for _, content := range snap.files {
		n += len(content)
	}
	return n
}

// tar returns the files below a directory as an archive.
func (snap *fakeSnapshot) tar(tree string) string {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, path := range slices.Sorted(maps.Keys(snap.files)) {
		if name, ok := strings.CutPrefix(path, tree+"/"); ok {
			w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(snap.files[path]))})
			io.WriteString(w, snap.files[path])
		}
	}
	w.Close()
	return b.String()
}

const (
	localAddress = "/repository"
	gigabyte     = 1 << 30
	secretKey    = "very-secret-s3-key"
	accessKey    = "AKIDEXAMPLE"
)

// backupServer is a server with backups, the site a.test with the file
// public/index.html, and the database shop of a.test. The time is that of clock.
func backupServer(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	return withBackups.start(t, makeBackupServer)
}

var withBackups made

func makeBackupServer(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	s := newServer(t)
	m := newMariaServer()
	s.mariadb = m.run
	s.mariadbDump = m.dump
	clock := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	r := &fakeRestic{s: s, repos: map[string]*fakeRepo{}, now: func() time.Time { return clock }, fail: map[string]string{}, unreadable: map[string]bool{}}
	s.restic = r.run
	s.space = func(string) (uint64, uint64, error) { return 50 * gigabyte, 100 * gigabyte, nil }
	if err := s.remove(localKeyPath); err != nil {
		t.Fatal(err)
	}
	s.write("/etc/machine-id", "0123456789abcdef0123456789abcdef\n")
	s.write("/etc/hostname", "web1\n")
	made, err := s.SetUpBackups(t.Context(), quiet)
	if err != nil || made.Key == "" || made.Lost {
		t.Fatal(made, err)
	}
	if again, err := s.SetUpBackups(t.Context(), quiet); again != made || err != nil {
		t.Errorf("%+v, and then %+v, %v", made, again, err)
	}
	s.apply(phpSite(t, "a.test"))
	s.write("/var/www/a.test/public/index.html", "one")
	s.createDB(t, "a.test", "shop", "shop")
	m.tables["shop"]["orders"] = "one"
	m.definitions["shop"] = map[string]string{"PROCEDURE p": "shop"}
	s.reset()
	return s, r, m
}

// remote adds a remote repository on S3.
func (s *server) remote(t *testing.T) string {
	t.Helper()
	result, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), Create: true}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created {
		t.Fatalf("result = %+v", result)
	}
	return "s3:https://s3.example/bucket/server1"
}

func s3Config() RemoteConfig {
	return RemoteConfig{S3: &S3Config{Endpoint: "https://s3.example", Bucket: "bucket", Prefix: "server1", AccessKey: accessKey, SecretKey: secretKey}}
}

func (s *server) backUp(t *testing.T) {
	t.Helper()
	if err := s.RunBackups(t.Context(), quiet); err != nil {
		t.Fatal(err)
	}
}

func hosts(r *fakeRepo) []string {
	var all []string
	for _, snap := range r.snapshots {
		all = append(all, snap.host)
	}
	return all
}

// A later setup finds out what is missing and repairs what it can.
func TestSetUpBackupsRepairs(t *testing.T) {
	s, r, _ := backupServer(t)
	key := s.read(localKeyPath)
	if err := s.CheckLocalBackups(t.Context()); err != nil {
		t.Error(err)
	}
	if err := errors.Join(os.Chmod(s.at(localKeyPath), 0o644), os.Chmod(s.at(localRepository), 0o755)); err != nil {
		t.Fatal(err)
	}
	delete(r.repos, localAddress)
	if err := s.CheckLocalBackups(t.Context()); err == nil {
		t.Error("the repository is gone, and nobody says so")
	}
	made, err := s.SetUpBackups(t.Context(), quiet)
	if err != nil || !made.Lost || made.Key != strings.TrimSpace(key) || r.repos[localAddress] == nil {
		t.Errorf("%+v, %v", made, err)
	}
	if a, b := s.mode(localKeyPath), s.mode(localRepository); a != 0o600 || b.Perm() != 0o700 {
		t.Errorf("modes %v and %v", a, b)
	}
	r.repos[localAddress].password = "another"
	if err := s.CheckLocalBackups(t.Context()); err == nil {
		t.Error("the key does not fit, and nobody says so")
	}
	// The timer is the matter of the setup: its owner may have turned it off.
	if lines := strings.Join(s.lines(), "\n"); strings.Contains(lines, backupTimer) {
		t.Errorf("the timer was touched: %s", lines)
	}
}

// The web process may have been taken over. Whoever has it must not be able to get
// rid of backups.
func TestNoOperationEndangersBackups(t *testing.T) {
	server := rpc.NewServer(990, slog.New(slog.DiscardHandler))
	newServer(t).Register(server)
	want := []string{
		"backup.list", "backup.network", "backup.restore", "backup.run", "backup.schedule",
		"cron.apply", "cron.output", "cron.run", "cron.status", "cron.stop",
		"db.create", "db.drop", "db.list", "db.reset_password", "disk.usage",
		"files.list", "files.repair", "firewall.apply", "firewall.status", "logs.tail", "nginx.check", "notify.status", "panel.gate",
		"php.extension-add", "php.extension-remove", "php.install", "php.list", "php.remove", "programs.apply", "programs.output", "programs.restart", "programs.status", "redis.apply", "redis.status", "server.addresses", "server.reboot", "server.settings", "server.status", "server.versions", "service.list", "service.restart",
		"site.apply", "site.check", "site.check-target", "site.cloudflare", "site.delete", "site.hash-password", "site.list", "site.network", "site.restore", "site.status", "site.usage",
		"sshkeys.apply", "sshkeys.status", "tls.check", "tls.email", "tls.issue", "tls.list", "tls.status", "tls.upload", "updates.install", "updates.list", "updates.look", "updates.mode",
	}
	// Before you add an operation here: it must not delete or expire a backup,
	// change how long backups are kept, turn them off or tell a secret of theirs.
	if got := server.Operations(); !slices.Equal(got, want) {
		t.Errorf("operations = %q\nwant %q", got, want)
	}
	// The panel starts others next to these, see jobs.
	if got, want := server.Long(), slices.Sorted(slices.Values(api.LongRunning)); !slices.Equal(got, want) {
		t.Errorf("long operations = %q, want %q", got, want)
	}
	// Nor may an existing one learn to do that by a field of its request.
	for name, want := range map[string]string{
		fmt.Sprintf("%#v", api.BackupRun{}):      `api.BackupRun{Site:(*ident.Domain)(nil)}`,
		fmt.Sprintf("%#v", api.BackupQuery{}):    `api.BackupQuery{Site:(*ident.Domain)(nil)}`,
		fmt.Sprintf("%#v", api.BackupSchedule{}): `api.BackupSchedule{Hours:0}`,
		fmt.Sprintf("%#v", api.SiteRef{}):        `api.SiteRef{Domain:ident.Domain{name:""}}`,
		fmt.Sprintf("%#v", api.BackupRestore{}):  `api.BackupRestore{Site:ident.Domain{name:""}, Place:"", Snapshot:"", Files:false, Databases:false}`,
		fmt.Sprintf("%#v", api.SiteRestore{}):    `api.SiteRestore{Site:ident.Domain{name:""}, Place:"", Snapshot:""}`,
	} {
		if name != want {
			t.Errorf("request %s, want %s", name, want)
		}
	}
}

func TestSchedule(t *testing.T) {
	s, _, _ := backupServer(t)
	for _, hours := range []int{-1, 0, 2, 5, 23, 25, 168} {
		_, err := s.scheduleBackups(t.Context(), api.BackupSchedule{Hours: hours}, quiet)
		wantErr(t, err, rpc.CodeInvalid)
	}
	if list := s.backups(t, ""); list.Hours != 24 || list.Next.Format(time.DateTime) != "2026-12-24 01:25:13" {
		t.Errorf("at first every %d hours, next at %v", list.Hours, list.Next)
	}
	for _, hours := range api.BackupHours {
		s.reset()
		if _, err := s.scheduleBackups(t.Context(), api.BackupSchedule{Hours: hours}, quiet); err != nil {
			t.Fatal(err)
		}
		if list := s.backups(t, ""); list.Hours != hours {
			t.Errorf("hours = %d, want %d", list.Hours, hours)
		}
		want := []string{"/usr/bin/systemctl daemon-reload", "/usr/bin/systemctl enable simple-panel-backup.timer", "/usr/bin/systemctl restart simple-panel-backup.timer"}
		if got := s.lines(); !slices.Equal(got, want) {
			t.Errorf("commands = %q", got)
		}
	}
	golden(t, "backup-timer.conf", []byte(s.read(timerDropIn)))
}

// While the timer runs a backup, systemd has no next time. That is not the same as a timer that is off.
func TestWhenTheNextBackupIsNotKnown(t *testing.T) {
	for name, tt := range map[string]struct {
		state          string
		fails          string
		later, unknown bool
	}{
		"a backup runs":           {state: "active running", later: true},
		"somebody has stopped it": {state: "inactive dead"},
		"it waits for nothing":    {state: "active elapsed"},
		"systemd says nothing":    {state: "active running", fails: "list-timers", unknown: true},
		"nothing about its state": {state: "active running", fails: "Id,ActiveState,SubState", unknown: true},
	} {
		s, _, _ := backupServer(t)
		s.states[backupTimer] = tt.state
		if tt.fails != "" {
			s.fail[tt.fails] = "no"
		}
		if list := s.backups(t, ""); !list.Next.IsZero() || list.NextLater != tt.later || list.NextUnknown != tt.unknown {
			t.Errorf("%s: %v, later: %v, unknown: %v", name, list.Next, list.NextLater, list.NextUnknown)
		}
	}
}

// backups asks for the state, and for the snapshots of a site unless it is "".
func (s *server) backups(t *testing.T, site string) api.BackupList {
	t.Helper()
	var query api.BackupQuery
	if site != "" {
		d := domain(t, site)
		query.Site = &d
	}
	list, err := s.listBackups(t.Context(), query, quiet)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func wantErr(t *testing.T, err error, code string) {
	t.Helper()
	var reported *rpc.Error
	if !errors.As(err, &reported) || reported.Code != code {
		t.Errorf("error = %v, want the code %s", err, code)
	}
}

func TestRetention(t *testing.T) {
	s, _, _ := backupServer(t)
	for _, days := range []int{-1, 0, 1, 2} {
		if err := s.SetRetention(t.Context(), forDays(days), quiet); err == nil {
			t.Errorf("%d days were accepted", days)
		}
	}
	if days := s.backups(t, "").Places[0].Keep.Days; days != 14 {
		t.Errorf("%d days at first, want 14", days)
	}
	if err := s.SetRetention(t.Context(), forDays(3), quiet); err != nil {
		t.Fatal(err)
	}
	if days := s.backups(t, "").Places[0].Keep.Days; days != 3 {
		t.Errorf("%d days, want 3", days)
	}
}

// What the file has decides which backups are deleted for good, so it is read exactly or not at all.
func TestTheFileWithTheRetention(t *testing.T) {
	s, _, _ := backupServer(t)
	said := func(keep keeping) answer { return answer{keep: keep, said: true} }
	both := func(keep keeping) answers {
		return answers{api.BackupLocal: said(keep), api.BackupRemote: said(keep)}
	}
	id := strings.Repeat("0a", 32)
	for text, want := range map[string]answers{
		"14\n":     both(keeping{Days: 14}), // of all versions up to 0.4
		" 100000 ": both(keeping{Days: 100000}),
		"local 14 days 8 weeks\nremote 14 days 8 weeks\n":               both(keeping{Days: 14, Weeks: 8}),
		"local 7 days\nremote not said\n":                               {api.BackupLocal: said(keeping{Days: 7}), api.BackupRemote: {}},
		"local not said\nremote waits\n":                                {api.BackupLocal: {}, api.BackupRemote: {waits: true}},
		"local 7 days\nremote 14 days 8 weeks 12 months\n":              {api.BackupLocal: said(keeping{Days: 7}), api.BackupRemote: said(keeping{Days: 14, Weeks: 8, Months: 12})},
		"remote 3 days 12 months\nlocal not said\n":                     {api.BackupLocal: {}, api.BackupRemote: said(keeping{Days: 3, Months: 12})},
		"local 7 days\nremote 7 days for " + id + "\n":                  {api.BackupLocal: said(keeping{Days: 7}), api.BackupRemote: {keep: keeping{Days: 7}, said: true, of: id}},
		"local 7 days for " + id + "\nremote 7 days 8 weeks for none\n": {api.BackupLocal: {keep: keeping{Days: 7}, said: true, of: id}, api.BackupRemote: {keep: keeping{Days: 7, Weeks: 8}, said: true, of: noRepository}},
	} {
		s.write(retentionPath, text)
		got, err := s.answers()
		if err != nil || !maps.Equal(got, want) {
			t.Errorf("%q: %v, %v", text, got, err)
		}
		s.write(retentionPath, string(got.format()))
		if again, err := s.answers(); err != nil || !maps.Equal(again, want) {
			t.Errorf("%q is written as %q: %v, %v", text, got.format(), again, err)
		}
	}
	for _, text := range []string{"", "\n", "2", "-14", "14 days", "14 8 12", "remote 14 days\n", "local 14 days 8 weeks 12 months\n",
		"local 2 days\nremote 14 days\n", "local 14\nremote 14 days\n", "local 14 days 8 weeks 12\nremote 14 days\n", "local 14 days 12 months 8 weeks\nremote 14 days\n", "local 14 days\nlocal 15 days\n", "local not said\nlocal 14 days\nremote 14 days\n", "other 14 days\nremote 14 days\n",
		"local 99999999999999999999 days\nremote 14 days\n", "local 14 days 99999999999999999999 weeks\nremote 14 days\n", "local -14 days\nremote 14 days\n", "local 14 days -8 weeks\nremote 14 days\n", "local 14 days\n\nremote 14 days\n",
		"local 14 days\nremote 14 days for 0a\n", "local 14 days\nremote 14 days for \n", "local 14 days\nremote waits for " + id + "\n"} {
		s.write(retentionPath, text)
		if got, err := s.answers(); err == nil {
			t.Errorf("%q was read as %v", text, got)
		}
	}
	whole := "local 14 days 8 weeks 12 months\nremote 14 days 8 weeks 12 months for " + id + "\n"
	for end := range len(whole) {
		s.write(retentionPath, whole[:end])
		if got, err := s.answers(); err == nil {
			t.Errorf("%q, which is cut off, was read as %v", whole[:end], got)
		}
	}
	if got := string(both(keeping{Days: 14}).format()); got != "14\n" {
		t.Errorf("days alone are written as %q, which an earlier version cannot read", got)
	}
	// An earlier version takes only a number, and deletes nothing without one.
	if _, err := strconv.Atoi(strings.TrimSpace(string(both(keeping{Days: 14, Weeks: 1}).format()))); err == nil {
		t.Error("an earlier version would read the days and delete the weekly backups")
	}
}

func times(n int) *int { return &n }

func TestChangingTheRetention(t *testing.T) {
	s, _, _ := backupServer(t)
	s.remote(t)
	var said []string
	set := func(change RetentionChange) error {
		said = nil
		return s.SetRetention(t.Context(), change, func(line string) { said = append(said, line) })
	}
	good := func(change RetentionChange, file string, lines ...string) {
		t.Helper()
		if err := set(change); err != nil {
			t.Fatal(err)
		}
		if got := s.read(retentionPath); got != file {
			t.Errorf("the file has %q, want %q", got, file)
		}
		for _, line := range lines {
			if !slices.Contains(said, line) {
				t.Errorf("%q is missing in %q", line, said)
			}
		}
	}
	refused := func(change RetentionChange, part string) {
		t.Helper()
		before, _ := s.exists(retentionPath)
		text := ""
		if before {
			text = s.read(retentionPath)
		}
		if err := set(change); err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("error %v, want %q", err, part)
		}
		if after, _ := s.exists(retentionPath); after != before || after && s.read(retentionPath) != text {
			t.Error("the file has changed")
		}
	}
	refused(RetentionChange{}, "say how many")
	refused(RetentionChange{Weeks: times(8)}, "nobody has said yet for how many days backups are kept on this server")
	refused(RetentionChange{Days: times(14), Weeks: times(-1)}, "less than 0")
	refused(RetentionChange{Days: times(2), Weeks: times(8)}, "at least 3 days")
	refused(forDays(math.MaxInt), "at most")
	good(RetentionChange{Days: times(14), Weeks: times(8), Months: times(12)}, "local 14 days 8 weeks 12 months\nremote 14 days 8 weeks 12 months\n",
		"From now on, backups are kept for 14 days, and the newest one of each of the last 8 weeks and 12 months that have one. It was 14 days")
	// Several messages tell to say the days again. That ends nothing else.
	good(forDays(10), "local 10 days 8 weeks 12 months\nremote 10 days 8 weeks 12 months\n")
	good(RetentionChange{Weeks: times(0), Months: times(3), Only: api.BackupLocal}, "local 10 days 3 months\nremote 10 days 8 weeks 12 months\n",
		"From now on, backups on this server are kept for 10 days, and the newest one of each of the last 3 months that have one. It was 10 days, and the newest one of each of the last 8 weeks and 12 months that have one")
	good(forDays(7), "local 7 days 3 months\nremote 7 days 8 weeks 12 months\n", "From now on, backups in the remote place are kept for 7 days, and the newest one of each of the last 8 weeks and 12 months that have one. It was 10 days, and the newest one of each of the last 8 weeks and 12 months that have one")
	good(RetentionChange{Weeks: times(0), Months: times(0)}, "7\n")
	good(forDays(7), "7\n", "From now on, backups are kept for 7 days")

	// Nobody knows what a damaged file has had, so nothing of it is taken for none.
	s.write(retentionPath, "local 7 days\nremote 7 days 8 wee")
	refused(forDays(7), "say everything")
	refused(RetentionChange{Days: times(7), Weeks: times(8), Months: times(12), Only: api.BackupRemote}, "say everything")
	good(RetentionChange{Days: times(7), Weeks: times(8), Months: times(0)}, "local 7 days 8 weeks\nremote 7 days 8 weeks\n", "From now on, backups are kept for 7 days, and the newest one of each of the last 8 weeks that have one")
}

// Somebody restores a site from its oldest backup in the moment in which that expires. A site that was
// deleted would even lose all of them.
func TestWhatIsBeingRestoredDoesNotExpire(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	at := func(days int) time.Time { return s.now().AddDate(0, 0, -days) }
	repo.snapshots = append(daily(s, "a.test", 40, 1), madeAt("gone.test", "", at(21)), madeAt("gone.test", api.BackupBeforeDeletion, at(20)))
	release, err := s.acquire(t.Context(), siteLock(domain(t, "gone.test")))
	if err != nil {
		t.Fatal(err)
	}
	night := func(gone, site int) {
		t.Helper()
		s.setClock(r, s.now().Add(time.Hour))
		s.backUp(t)
		if a, b := count(repo, "gone.test"), count(repo, "a.test"); a != gone || b > site {
			t.Errorf("%d backups of the one that is restored, %d of the other one", a, b)
		}
	}
	night(2, 17)
	release()
	night(0, 18)
}

// A restore begins while the expiry waits for the place. The look before that would not have seen it.
func TestARestoreThatBeginsBeforeTheExpiryIsSeen(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	at := func(days int) time.Time { return s.now().AddDate(0, 0, -days) }
	repo.snapshots = []fakeSnapshot{madeAt("gone.test", "", at(21)), madeAt("gone.test", api.BackupBeforeDeletion, at(20)), madeAt("other.test", "", at(21)), madeAt("other.test", api.BackupBeforeDeletion, at(20))}
	local, err := s.localRepository()
	if err != nil {
		t.Fatal(err)
	}
	found, err := s.contentsOf(t.Context(), local, "")
	if err != nil {
		t.Fatal(err)
	}
	reading, err := s.lockRepository(t.Context(), local, syscall.LOCK_SH, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.forgetExpired(t.Context(), local, found, nil, quiet) }()
	for held := false; !held; {
		if held, err = s.isHeld(expiryLock); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // for whoever would look too early
	restoring, err := s.acquire(t.Context(), siteLock(domain(t, "gone.test")))
	if err != nil {
		t.Fatal(err)
	}
	defer restoring()
	reading()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if count(repo, "gone.test") != 2 || count(repo, "other.test") != 0 {
		t.Errorf("left: %q", hosts(repo))
	}
}

// While backups are deleted, nobody else reads the place, until the last one has gone: those of deletions have a call
// of their own.
func TestThePlaceIsLockedWhileBackupsAreDeleted(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	at := func(days int) time.Time { return s.now().AddDate(0, 0, -days) }
	repo.snapshots = append(daily(s, "a.test", 5, 1), madeAt("gone.test", "", at(21)), madeAt("gone.test", api.BackupBeforeDeletion, at(20)))
	local, err := s.localRepository()
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.restic = func(c sysruntest.Call) (sysrun.Result, error) {
		if slices.Contains(c.Args, "forget") {
			calls++
			if held, err := s.isHeld(local.lock()); err != nil || !held {
				t.Errorf("call %d: somebody can read the place: %v, %v", calls, held, err)
			}
		}
		return r.run(c)
	}
	s.backUp(t)
	if calls != 2 || count(repo, "gone.test") != 0 {
		t.Errorf("%d calls, and %d are left", calls, count(repo, "gone.test"))
	}
}

// A site was deleted long ago, has come back, and has had no new backup yet. Its backups are those of a site that
// is there.
func TestTheBackupsOfASiteThatHasComeBack(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	at := func(days int) time.Time { return s.now().AddDate(0, 0, -days) }
	for _, site := range []string{"a.test", "gone.test"} { // the first one is on the server
		repo.snapshots = append(repo.snapshots, append(daily(s, site, 25, 21), madeAt(site, api.BackupBeforeDeletion, at(20)))...)
	}
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
		t.Fatal(err)
	}
	if a, b := count(repo, "a.test"), count(repo, "gone.test"); a != 6 || b != 1 {
		t.Errorf("%d are left of the site that is there, want all 6, and %d of the other one, want the last", a, b)
	}
}

// If nobody can tell whether a site is being restored, its backups stay.
func TestAnUnknownLockKeepsTheBackups(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	at := func(days int) time.Time { return s.now().AddDate(0, 0, -days) }
	repo.snapshots = append(daily(s, "a.test", 5, 1), madeAt("gone.test", "", at(21)), madeAt("gone.test", api.BackupBeforeDeletion, at(20)))
	lock := s.at(siteLock(domain(t, "gone.test")))
	if err := os.Symlink(lock, lock); err != nil {
		t.Fatal(err)
	}
	s.backUp(t)
	if n := count(repo, "gone.test"); n != 2 {
		t.Errorf("%d of 2 are left", n)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	s.setClock(r, s.now().Add(time.Hour))
	s.backUp(t)
	if n := count(repo, "gone.test"); n != 0 {
		t.Errorf("%d stay for ever", n)
	}
}

// The answer to a clock that was wrong names a number of days. It must be the one of the place, for that
// place alone if the other one has another, or whoever follows it would shorten or answer for the other one.
func TestTheAnswerToAWrongClockChangesNoNumber(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	for text, want := range map[string]string{
		"30\n": "retention --days 30",
		"local 14 days 8 weeks\nremote 14 days\n": "retention --days 14",
		"local 7 days\nremote 30 days\n":          "retention --days 30 --only remote",
		"local not said\nremote 14 days\n":        "retention --days 14 --only remote",
	} {
		r.repos[remote].snapshots = []fakeSnapshot{madeAt("a.test", "", s.now().AddDate(0, 0, 9))}
		s.write(retentionPath, text)
		s.backUp(t)
		if said := s.backups(t, "").Places[1].ExpiryError; !strings.HasSuffix(said, want) {
			t.Errorf("%q: %q, want %q at the end", text, said, want)
		}
	}
}

// The numbers of one place are never those of the other one, whatever is done with them.
func TestOnlyOnePlace(t *testing.T) {
	const remote = remoteAddress
	start := func(file string, days int) (*server, *fakeRestic) {
		t.Helper()
		s, r, _ := backupServer(t)
		s.remote(t)
		for _, address := range []string{localAddress, remote} {
			r.repos[address].snapshots = daily(s, "a.test", 40+days, days)
		}
		s.write(retentionPath, file)
		return s, r
	}
	left := func(r *fakeRestic) [2]int {
		return [2]int{count(r.repos[localAddress], "a.test"), count(r.repos[remote], "a.test")}
	}

	// Ten days without a backup are a pause only for the place that keeps them for five days.
	s, r := start("local 30 days\nremote 5 days\n", 10)
	s.backUp(t)
	if got := left(r); got[0] == 42 || got[1] != 42 {
		t.Errorf("after ten days without a backup %v are left, want less than 42 here and all 42 there", got)
	}
	s, r = start("local 5 days\nremote 30 days\n", 10)
	s.backUp(t)
	if got := left(r); got[0] != 42 || got[1] == 42 {
		t.Errorf("after ten days without a backup %v are left, want all 42 here and less there", got)
	}

	// The command only touches the place that it is about. Backups with a time in the future are only
	// taken for right where root has read of them.
	for _, only := range []string{api.BackupLocal, api.BackupRemote} {
		s, r = start("30\n", 0)
		for _, address := range []string{localAddress, remote} {
			r.repos[address].snapshots = append(r.repos[address].snapshots, madeAt("a.test", "", s.now().AddDate(0, 0, 9)))
		}
		if err := s.SetRetention(t.Context(), RetentionChange{Days: times(5), Only: only}, quiet); err != nil {
			t.Fatal(err)
		}
		if got := left(r); got[1] != 42 || (got[0] == 42) != (only == api.BackupRemote) {
			t.Errorf("--only %s: %v are left of 42", only, got)
		}
		state, err := s.loadBackupState()
		if err != nil {
			t.Fatal(err)
		}
		for _, place := range []string{api.BackupLocal, api.BackupRemote} {
			if noted := len(state.place(place).Misdated) > 0; noted != (place == only) {
				t.Errorf("--only %s: that of %s with a time in the future is noted: %v", only, place, noted)
			}
		}
	}
}

// Each place deletes by its own numbers, night after night, and nothing while they cannot be read.
func TestEachPlaceKeepsWhatWasSaidForIt(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	for _, address := range []string{localAddress, remote} {
		r.repos[address].snapshots = daily(s, "a.test", 100, 1)
	}
	night := func(when string, local, elsewhere int) {
		t.Helper()
		s.setClock(r, s.now().AddDate(0, 0, 1))
		s.backUp(t)
		if a, b := count(r.repos[localAddress], "a.test"), count(r.repos[remote], "a.test"); a != local || b != elsewhere {
			t.Errorf("%s: %d backups on this server and %d in the remote place, want %d and %d", when, a, b, local, elsewhere)
		}
	}
	s.write(retentionPath, "local 3 days\nremote 3 days 8 weeks 12 mon")
	night("the file is damaged", 101, 101)
	if state, err := s.loadBackupState(); err != nil || !strings.Contains(state.place(api.BackupRemote).ExpiryError, "backup retention --days N --weeks N --months N") {
		t.Errorf("the nightly run says %q, %v", state.place(api.BackupRemote).ExpiryError, err)
	}
	if _, err := s.listBackups(t.Context(), api.BackupQuery{}, quiet); err == nil || !strings.Contains(err.Error(), "so none is deleted") || !strings.Contains(err.Error(), "backup retention --days N --weeks N --months N") {
		t.Errorf("the panel says %v", err)
	}
	for _, line := range []string{"local", "remote"} { // the other place then has the usual 14 days
		if err := s.SetRetention(t.Context(), RetentionChange{Days: times(3), Weeks: times(0), Months: times(0), Only: line}, quiet); err == nil {
			t.Error("a damaged file was replaced for one place")
		}
	}
	if err := s.SetRetention(t.Context(), RetentionChange{Days: times(200), Weeks: times(4), Months: times(3)}, quiet); err != nil {
		t.Fatal(err)
	}
	night("longer than there are any", 102, 102)
	if err := s.SetRetention(t.Context(), RetentionChange{Days: times(3), Weeks: times(0), Months: times(0), Only: api.BackupLocal}, quiet); err != nil {
		t.Fatal(err)
	}
	if n := count(r.repos[remote], "a.test"); n != 102 {
		t.Errorf("%d are left in the remote place, about which nothing was said", n)
	}
	if err := s.SetRetention(t.Context(), RetentionChange{Days: times(3), Only: api.BackupRemote}, quiet); err != nil {
		t.Fatal(err)
	}
	if n := count(r.repos[localAddress], "a.test"); n != 3 { // none was made on the first day of this test
		t.Errorf("%d are left on this server", n)
	}
	list := s.backups(t, "")
	if a, b := list.Places[0].Keep, list.Places[1].Keep; a != (keeping{Days: 3}) || b != (keeping{Days: 3, Weeks: 4, Months: 3}) {
		t.Errorf("the panel shows %+v and %+v", a, b)
	}
	for range 40 {
		s.setClock(r, s.now().AddDate(0, 0, 1))
		s.backUp(t)
	}
	weeks, months := map[time.Time]bool{}, map[time.Time]bool{}
	for _, snap := range r.repos[remote].snapshots {
		if snap.host == "a.test" {
			weeks[monday(snap.Time)], months[firstOfMonth(snap.Time)] = true, true
		}
	}
	if n := count(r.repos[localAddress], "a.test"); n != 4 || len(weeks) < 4 || len(months) != 3 {
		t.Errorf("after 40 nights %d on this server, %d weeks and %d months in the remote place", n, len(weeks), len(months))
	}
}

func TestSecretsStayOutOfArgumentsAndAnswers(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	r.fail["forget "+remote] = "Fatal: access denied for " + accessKey + " with " + secretKey
	r.fail["check "+remote] = "Fatal: " + secretKey
	s.backUp(t)
	r.fail["backup "+remote] = "Fatal: the key " + accessKey + " is not known, secret " + secretKey
	if err := s.RunBackups(t.Context(), quiet); err == nil || strings.Contains(err.Error(), secretKey) {
		t.Errorf("error = %v", err)
	}
	if _, err := s.restoreBackup(t.Context(), api.BackupRestore{Site: domain(t, "a.test"), Place: api.BackupRemote, Snapshot: r.repos[remote].snapshots[0].ID, Files: true}, quiet); err != nil {
		t.Fatal(err)
	}
	password := strings.TrimSpace(s.read(localKeyPath))
	if len(password) < 40 {
		t.Fatalf("password %q", password)
	}
	list := s.backups(t, "")
	if list.Places[0].Address != localRepository || list.Places[1].Address != remote {
		t.Errorf("the places are at %q and %q", list.Places[0].Address, list.Places[1].Address)
	}
	answer, err := json.Marshal([]any{list, s.backups(t, "a.test")})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, c := range s.Calls() {
		said = append(said, strings.Join(c.Args, " "))
	}
	for _, secret := range []string{password, secretKey, accessKey} {
		if bytes.Contains(answer, []byte(secret)) {
			t.Errorf("an answer has %q: %s", secret, answer)
		}
		if strings.Contains(strings.Join(said, "\n"), secret) {
			t.Errorf("a program got %q as an argument", secret)
		}
	}
	for _, path := range []string{localKeyPath, remoteKeyPath, remotePath, backupStatePath} {
		info, err := os.Stat(s.at(path))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s has the mode %v", path, info.Mode())
		}
	}
	if info, _ := os.Stat(s.at(backupDir)); info.Mode().Perm() != 0o700 {
		t.Errorf("%s has the mode %v", backupDir, info.Mode())
	}
}

// What restic gets to see decides what a site can smuggle into its backup.
func TestSandbox(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	var args []string
	for _, c := range s.Calls() {
		if c.Path == bubblewrap && slices.Contains(c.Args, "a.test") {
			args = c.Args
		}
	}
	line := strings.ReplaceAll(strings.Join(args, " "), s.root, "")
	line = strings.ReplaceAll(line, s.serverID(), "SERVERID")
	golden(t, "restic-sandbox.args", []byte(strings.ReplaceAll(line, " --", "\n--")+"\n"))
	if strings.Contains(line, "/proc") {
		t.Error("the sandbox has /proc")
	}
}

func TestBackupOfASite(t *testing.T) {
	s, r, m := backupServer(t)
	s.write("/var/www/a.test/.sp/sessions/sess_1", "session")
	s.write("/etc/cron.d/.placeholder", "")
	s.mustApplyCron(phpSite(t, "a.test"), cronJob(t, 7, "0 3 * * *", "php artisan", true))
	s.write(customPath(domain(t, "a.test")), "uploaded certificate")
	s.backUp(t)
	repo := r.repos[localAddress]
	if got := hosts(repo); !slices.Equal(got, []string{"a.test", panelHost}) {
		t.Fatalf("snapshots of %q", got)
	}
	snap := repo.snapshots[0]
	if got := slices.Sorted(maps.Keys(snap.files)); !slices.Equal(got, []string{"/databases/shop.sql", "/files/public/index.html", "/site.json"}) {
		t.Errorf("files = %q", got)
	}
	var record siteRecord
	if err := json.Unmarshal([]byte(snap.files["/site.json"]), &record); err != nil {
		t.Fatal(err)
	}
	switch {
	case record.Spec.Domain.String() != "a.test",
		len(record.CronJobs) != 1 || record.CronJobs[0].Command != "php artisan",
		record.Certificates["custom.pem"] != "uploaded certificate",
		len(record.Databases) != 1 || record.Databases[0].Hash != m.users["shop"]:
		t.Errorf("record = %+v", record)
	}
	list := s.backups(t, "a.test")
	if len(list.Snapshots) != 1 || list.Snapshots[0].ID != snap.ID || list.Places[0].Site.LastSuccess.IsZero() || list.Places[0].LastSuccess.IsZero() {
		t.Errorf("list = %+v", list)
	}
	// Nothing of it stays outside of the repository.
	if left, _ := filepath.Glob(s.at(stagingDir + "/*")); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

func TestFailingDumpLeavesNoSnapshot(t *testing.T) {
	s, r, m := backupServer(t)
	m.failDump = "mariadb-dump: Got error: 1412: Table definition has changed"
	err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet)
	if err == nil || !strings.Contains(err.Error(), "the database shop") {
		t.Errorf("error = %v", err)
	}
	if got := hosts(r.repos[localAddress]); len(got) > 0 {
		t.Errorf("snapshots of %q", got)
	}
	m.failDump = ""
	m.cutDump = true // it ends early without an error
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err == nil {
		t.Error("an incomplete dump was accepted")
	}
	if got := hosts(r.repos[localAddress]); len(got) > 0 {
		t.Errorf("snapshots of %q", got)
	}
	place := s.backups(t, "a.test").Places[0]
	if place.Site == nil || !strings.Contains(place.Site.Error, "shop") || len(place.Failing) != 1 {
		t.Errorf("place = %+v", place)
	}
}

// A site that is gone has the newest of its backups in each place in the list.
func TestTheListHasTheNewestBackupsOfASiteThatIsGone(t *testing.T) {
	s, r, _ := backupServer(t)
	began := s.now()
	for i := range 2 {
		s.now = func() time.Time { return began.Add(time.Duration(i) * time.Hour) }
		r.now = s.now
		s.backUp(t)
	}
	before := s.backups(t, "a.test").Snapshots
	accts, err := s.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	delete(accts.Users, ident.DeriveSiteUser(domain(t, "a.test")).String())
	if err := s.saveAccounts(accts); err != nil {
		t.Fatal(err)
	}
	list := s.backups(t, "")
	i := slices.IndexFunc(list.Deleted, func(d api.DeletedSite) bool { return d.Domain == domain(t, "a.test") })
	if i < 0 || len(list.Deleted[i].Newest) != len(list.Deleted[i].Places) || len(list.Deleted[i].Places) == 0 {
		t.Fatalf("%+v", list.Deleted)
	}
	for j, snap := range list.Deleted[i].Newest {
		k := slices.IndexFunc(before, func(one api.BackupSnapshot) bool { return one.Place == snap.Place })
		if snap.Place != list.Deleted[i].Places[j] || snap != before[k] || snap.Time.Sub(began) != time.Hour {
			t.Errorf("%+v, want %+v", snap, before[k])
		}
	}
}

// The list of all sites has how large each is in its last backup, without another question for each.
func TestTheListOfAllSitesHasTheirNewestBackups(t *testing.T) {
	s, r, _ := backupServer(t)
	began := s.now()
	for i := range 2 {
		s.now = func() time.Time { return began.Add(time.Duration(i) * time.Hour) }
		r.now = s.now
		if err := s.RunBackups(t.Context(), quiet); err != nil {
			t.Fatal(err)
		}
	}
	all, one := s.backups(t, ""), s.backups(t, "a.test")
	for i, place := range all.Places {
		if len(place.Sites) == 0 || one.Places[i].Sites != nil {
			t.Errorf("%s: %+v, and for one site %+v", place.Name, place.Sites, one.Places[i].Sites)
		}
		for _, site := range place.Sites {
			if site.Newest == nil || site.Newest.Place != place.Name || site.Newest.Size <= 0 {
				t.Errorf("%s: %+v", place.Name, site)
				continue
			}
			if site.Newest.Time.Sub(began) < time.Hour {
				t.Errorf("%s: %s is not the newest one: %s", place.Name, site.Domain, site.Newest.Time)
			}
			if site.Domain != domain(t, "a.test") {
				continue
			}
			if j := slices.IndexFunc(one.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == place.Name }); *site.Newest != one.Snapshots[j] {
				t.Errorf("%s: %+v, want %+v", place.Name, *site.Newest, one.Snapshots[j])
			}
		}
	}
}

func TestSourcesThatCannotBeRead(t *testing.T) {
	message := func(text string) string {
		data, _ := json.Marshal(map[string]any{"message_type": "error", "item": "/files/x", "error": map[string]string{"message": text}})
		return string(data) + "\n"
	}
	const done = `{"message_type":"summary","snapshot_id":"abc","total_bytes_processed":5}` + "\n"
	for _, test := range []struct {
		output  string
		left    int
		refused bool
	}{
		{message("lstat /files/x: no such file or directory") + done, 0, false},
		{message("open /files/x: too many levels of symbolic links") + message("open /files/x/y: not a directory") + done, 0, false},
		{message("lstat /files/"+strings.Repeat("d/", 100)+": file name too long") + done, 1, false},
		{message("read /files/x: input/output error") + done, 0, true},
		{"", 0, true}, // it ended without a snapshot
	} {
		var out resticOutput
		io.WriteString(&out, test.output)
		result, err := out.result(&sysrun.ExitError{Code: 3})
		if (err != nil) != test.refused || result.LeftOut != test.left {
			t.Errorf("%.80q: %+v, %v", test.output, result, err)
		}
	}
	var out resticOutput
	if _, err := out.result(&sysrun.ExitError{Code: 1}); err == nil {
		t.Error("another failure was accepted")
	}
}

func TestNoSpaceLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, _ := backupServer(t)
		s.backUp(t)
		r.repos[localAddress].snapshots[0].Time = s.now().AddDate(0, 0, -400) // long expired
		before := hosts(r.repos[localAddress])

		// Before it begins.
		s.space = func(string) (uint64, uint64, error) { return gigabyte / 2, 100 * gigabyte, nil }
		err := s.RunBackups(t.Context(), quiet)
		if err == nil || !strings.Contains(err.Error(), "free") || !strings.Contains(err.Error(), "512.0 MB") {
			t.Errorf("error = %v", err)
		}
		if got := hosts(r.repos[localAddress]); !slices.Equal(got, before) {
			t.Errorf("snapshots of %q, before %q", got, before)
		}

		// While it runs.
		var free atomic.Uint64
		free.Store(50 * gigabyte)
		s.space = func(string) (uint64, uint64, error) { return free.Load(), 100 * gigabyte, nil }
		s.hang = func(line string) bool {
			if strings.Contains(line, " backup ") && strings.Contains(line, resticProgram) {
				free.Store(gigabyte / 2)
				return true
			}
			return false
		}
		r.fail["backup "+localAddress] = "" // it has not saved anything when it is stopped
		err = s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet)
		if err == nil || !strings.Contains(err.Error(), "free") {
			t.Errorf("error = %v", err)
		}
		if got := hosts(r.repos[localAddress]); !slices.Equal(got, before) {
			t.Errorf("snapshots of %q, before %q", got, before)
		}
		if !slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, " prune ") }) {
			t.Error("what the attempt has written stays")
		}
		if slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, " forget ") }) {
			t.Error("a backup that failed for lack of space has deleted old ones")
		}
	})
}

// A fast disk is full before anybody looks how much space is left. What restic has written
// must go then as well, or no later backup would fit.
func TestTheDiskIsFullBeforeAnybodyLooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, _ := backupServer(t)
		s.backUp(t)
		before := hosts(r.repos[localAddress])
		var free atomic.Uint64
		free.Store(50 * gigabyte)
		s.space = func(string) (uint64, uint64, error) { return free.Load(), 100 * gigabyte, nil }
		s.before = func(line string) {
			if strings.Contains(line, " backup ") && strings.Contains(line, resticProgram) {
				synctest.Wait() // until the space was looked at, which happens once a second
				free.Store(10 << 20)
			}
		}
		r.fail["backup "+localAddress] = "Save(<data/be0860b494>) failed: write /repository/data/be/x: no space left on device"
		s.reset()
		err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet)
		if err == nil || !strings.Contains(err.Error(), "has only 10.0 MB free") {
			t.Errorf("error = %v", err)
		}
		if !slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, " prune ") }) {
			t.Error("what the attempt has written stays")
		}
		if got := hosts(r.repos[localAddress]); !slices.Equal(got, before) {
			t.Errorf("snapshots of %q, before %q", got, before)
		}
	})
}

// The network fails while the disk of this server is a little too full as well.
func TestALowDiskDoesNotHideTheReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, r, _ := backupServer(t)
		remote := s.remote(t)
		var free atomic.Uint64
		free.Store(50 * gigabyte)
		s.space = func(string) (uint64, uint64, error) { return free.Load(), 100 * gigabyte, nil }
		s.restic = func(c sysruntest.Call) (sysrun.Result, error) {
			if slices.Contains(c.Args, remote) && slices.Contains(c.Args, "backup") {
				synctest.Wait() // until the space was looked at, which happens once a second
				free.Store(10 << 20)
				return sysrun.Result{Stdout: "Fatal: network is unreachable\n"}, &sysrun.ExitError{Cmd: bubblewrap, Code: 1}
			}
			return r.run(c)
		}
		err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet)
		if err == nil || !strings.Contains(err.Error(), "network is unreachable") || !strings.Contains(err.Error(), "has only 10.0 MB free") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestPlacesAreIndependent(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	r.fail["cat "+remote] = "Fatal: the network is down"
	err := s.RunBackups(t.Context(), quiet)
	if err == nil || !strings.Contains(err.Error(), "the network is down") {
		t.Errorf("error = %v", err)
	}
	if got := hosts(r.repos[localAddress]); len(got) != 2 {
		t.Errorf("local snapshots of %q", got)
	}
	list := s.backups(t, "")
	if len(list.Places) != 2 || list.Places[0].Error != "" || list.Places[0].LastSuccess.IsZero() || !strings.Contains(list.Places[1].Error, "network") || !list.Places[1].LastSuccess.IsZero() {
		t.Errorf("places = %+v", list.Places)
	}
	delete(r.fail, "cat "+remote)
	r.fail["cat "+localAddress] = "Fatal: broken"
	if err := s.RunBackups(t.Context(), quiet); err == nil {
		t.Error("no error for the local repository")
	}
	if got := hosts(r.repos[remote]); len(got) != 2 {
		t.Errorf("remote snapshots of %q", got)
	}
}

func TestExpired(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	at := func(site string, days int) snapshot {
		return snapshot{ID: fmt.Sprintf("%s-%d", site, days), Host: site, Time: now.AddDate(0, 0, -days)}
	}
	deletion := func(site string, days int) snapshot {
		snap := at(site, days)
		snap.Reason = api.BackupBeforeDeletion
		return snap
	}
	lacking := func(snap snapshot) snapshot {
		snap.Lacking = true
		return snap
	}
	all := []snapshot{
		at("here.test", 0), at("here.test", 13), at("here.test", 14), at("here.test", 15), at("here.test", 40),
		at("stuck.test", 20), at("stuck.test", 30), at("stuck.test", 35), // its backups do not work any more
		// Days count from the backup of the deletion, and then all go. Those of a site with that
		// name on a server that was lost may be older.
		deletion("gone.test", 10), at("gone.test", 13), at("gone.test", 15), at("gone.test", 16), at("gone.test", 90),
		deletion("over.test", 15), at("over.test", 16), at("over.test", 17),
		// The last one could not dump a database.
		lacking(deletion("part.test", 15)), at("part.test", 16),
		at("lost.test", 90), at("lost.test", 103), at("lost.test", 105), at(panelHost, 0), at(panelHost, 20),
	}
	present := func(host string) bool { return host == "here.test" || host == "stuck.test" || host == panelHost }
	for days := 41; days <= 60; days++ {
		all = append(all, at("here.test", days))
	}
	// Of the 14 last days that have one, here.test has 5 up to the day 40.
	want := []string{"over.test-15", "over.test-16", "over.test-17", "part.test-15", "part.test-16"}
	for days := 50; days <= 60; days++ {
		want = append(want, fmt.Sprintf("here.test-%d", days))
	}
	if got := expired(all, present, now, keeping{Days: 14}); !slices.Equal(got, want) {
		t.Errorf("expired = %q\nwant %q", got, want)
	}
}

func madeAt(host, reason string, at time.Time) fakeSnapshot {
	snap := fakeSnapshot{snapshot: snapshot{ID: fmt.Sprintf("%064x", sha256.Sum256([]byte(host+at.String())))[:64], Time: at, Reason: reason}, host: host}
	if reason != "" {
		snap.tags = []string{"reason=" + reason}
	}
	return snap
}

// If nothing can be saved, nothing may expire, also not what is left of deleted sites.
// And a site that is not here counts as deleted only if somebody has deleted it.
func TestNothingExpiresWithoutNewBackups(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	repo := r.repos[localAddress]
	old := s.now().AddDate(0, 0, -20)
	repo.snapshots = append(repo.snapshots, madeAt("deleted.test", api.BackupBeforeDeletion, old), madeAt("lost.test", "", old))
	r.fail["backup "+localAddress] = "Fatal: disk error"
	if err := s.RunBackups(t.Context(), quiet); err == nil {
		t.Fatal("no error")
	}
	if !slices.Contains(hosts(repo), "deleted.test") {
		t.Error("the backup of a deleted site has expired although new backups fail")
	}
	delete(r.fail, "backup "+localAddress)
	s.setClock(r, s.now().Add(time.Hour))
	s.backUp(t)
	if slices.Contains(hosts(repo), "deleted.test") {
		t.Error("the backup of a deleted site stays for ever")
	}
	if !slices.Contains(hosts(repo), "lost.test") {
		t.Error("the only backup of a site that nobody has deleted has expired")
	}
}

// A new server is connected to the repository of one that was lost long ago. Its nightly
// backup must not touch what is to be restored.
func TestAReplacementServerKeepsTheBackupsOfTheLostOne(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := "s3:https://s3.example/bucket/server1"
	at := func(days int) time.Time { return s.now().AddDate(0, 0, -days) }
	r.repos[remote] = &fakeRepo{password: "old key", snapshots: []fakeSnapshot{
		madeAt("shop.test", "", at(90)), madeAt("shop.test", "", at(61)), madeAt("shop.test", "", at(60)),
		madeAt("gone.test", "", at(70)), madeAt("gone.test", api.BackupBeforeDeletion, at(69)),
		madeAt(panelHost, "", at(60)),
	}}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil { // before that nothing expires
		t.Fatal(err)
	}
	s.backUp(t)
	// Of the lost server, and of this one. For the first run this looks like a clock that is
	// far ahead, so nothing expires at all.
	want := []string{"shop.test", "shop.test", "shop.test", "gone.test", "gone.test", panelHost, "a.test", panelHost}
	if got := hosts(r.repos[remote]); !slices.Equal(got, want) {
		t.Errorf("snapshots of %q, want %q", got, want)
	}
	s.setClock(r, s.now().AddDate(0, 0, 1))
	s.backUp(t)
	want = []string{"shop.test", "shop.test", "shop.test", panelHost, "a.test", panelHost, "a.test", panelHost}
	if got := hosts(r.repos[remote]); !slices.Equal(got, want) {
		t.Errorf("after two nights: snapshots of %q, want %q", got, want)
	}
}

// Somebody creates a site of the lost server by hand, sees that it is empty and deletes it, to
// restore it. The backup of the empty site must not take those of the real one with it.
func TestASiteCreatedByHandLeavesTheBackupsOfTheLostOne(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := "s3:https://s3.example/bucket/server1"
	const days = 14 // that have a backup, the last one 16 days ago
	r.repos[remote] = &fakeRepo{password: "old key", snapshots: append(daily(s, "shop.test", days+15, 16), madeAt(panelHost, "", s.now().AddDate(0, 0, -16)))}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil { // before that nothing expires
		t.Fatal(err)
	}
	night := func() {
		t.Helper()
		s.setClock(r, s.now().AddDate(0, 0, 1))
		s.backUp(t)
	}
	left := func(when string, want int) {
		t.Helper()
		if n := count(r.repos[remote], "shop.test"); n != want {
			t.Errorf("%s: %d backups of the site, want %d", when, n, want)
		}
	}
	night()
	night()
	left("nothing done", days)
	shop := phpSite(t, "shop.test")
	s.apply(shop)
	night()
	left("created by hand", days) // the new one takes the place of the oldest
	s.setClock(r, s.now().Add(time.Hour))
	if err := s.RunBackup(t.Context(), shop.Domain, api.BackupBeforeDeletion, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSite(t.Context(), shop.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	night()
	real := count(r.repos[remote], "shop.test")
	if real < days {
		t.Errorf("the night after the deletion: %d backups", real)
	}

	// Both ways to restore say that there is more than the empty one.
	newest := ""
	for _, snap := range r.repos[remote].snapshots {
		if snap.host == "shop.test" && snap.Reason == "" {
			newest = fmt.Sprintf("before the deletion is %.8s from %s", snap.ID, backupTime(snap.Time))
		}
	}
	var said []string
	say := func(line string) { said = append(said, line) }
	if _, err := s.RestoreAll(t.Context(), "", say); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(t.Context(), RestoreOptions{Site: shop.Domain}, say); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(said, "\n")
	if strings.Count(text, newest) != 2 || strings.Count(text, "sudo simple-panel backup list --site shop.test") != 2 {
		t.Errorf("not twice: %s\n\n%s", newest, text)
	}
	if err := s.DeleteSite(t.Context(), shop.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}

	for range days - 1 {
		night()
	}
	left("as long as backups are kept", real)
	night()
	left("after that", 0)
}

// The clock of the server was once far ahead.
func TestExpiredIgnoresTheFuture(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	snaps := []snapshot{
		{ID: "future", Host: "a.test", Time: now.AddDate(10, 0, 0)},
		{ID: "now", Host: "a.test", Time: now},
		{ID: "recent", Host: "a.test", Time: now.AddDate(0, 0, -13)},
		{ID: "old", Host: "a.test", Time: now.AddDate(0, 0, -15)},
		{ID: "only", Host: "b.test", Time: now.AddDate(10, 0, 0)},
	}
	for days := 1; days <= 12; days++ {
		snaps = append(snaps, snapshot{ID: strconv.Itoa(days), Host: "a.test", Time: now.AddDate(0, 0, -days)})
	}
	if got := expired(snaps, func(string) bool { return true }, now, keeping{Days: 14}); !slices.Equal(got, []string{"old"}) {
		t.Errorf("expired = %q", got)
	}
}

// restic notes the time of a backup to the nanosecond, so two of a site are only from the same moment if somebody
// has given both that time by hand. The rule keeps the newest one of a day, a week and a month: then that is one of
// the two, whatever their order in the list, and also when the next expiry only sees what this one has left.
func TestOneOfTwoFromTheSameMomentStays(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	then := now.AddDate(0, 0, -25) // in the month before
	always := func(string) bool { return true }
	twin := func(id, reason string, lacking bool) snapshot {
		return snapshot{ID: id, Host: "a.test", Time: then, Reason: reason, Lacking: lacking}
	}
	for name, keep := range map[string]keeping{"days": {Days: 5}, "weeks": {Days: 3, Weeks: 4}, "months": {Days: 3, Months: 2}} {
		for _, tt := range []struct {
			name  string
			other snapshot
			want  string // the one that has to stay, or "" for any
		}{
			{"alike", twin("two", "", false), ""},
			{"before a restore", twin("two", api.BackupBeforeRestore, false), "one"},
			{"without a database", twin("two", "", true), "one"},
			{"before a deletion", twin("two", api.BackupBeforeDeletion, false), ""},
		} {
			pair := []snapshot{twin("one", "", false), tt.other}
			for range 2 {
				slices.Reverse(pair)
				// Newer ones of three days in the present month, in two weeks.
				all := slices.Clone(pair)
				for _, days := range []int{8, 1, 0} {
					all = append(all, snapshot{ID: strconv.Itoa(days), Host: "a.test", Time: now.AddDate(0, 0, -days)})
				}
				left := without(all, expired(all, always, now, keep))
				if again := expired(left, always, now, keep); len(again) > 0 {
					t.Errorf("%s, %s: %q go only the second time", name, tt.name, again)
				}
				stays := slices.DeleteFunc(idsOf(left), func(id string) bool { return id != "one" && id != "two" })
				if len(stays) == 0 || tt.want != "" && !slices.Contains(stays, tt.want) {
					t.Errorf("%s, %s: %q of the two stay, want %q", name, tt.name, stays, cmp.Or(tt.want, "one of them"))
				}
			}
		}
	}
}

// A server that has been backed up every night for two years.
func TestExpiredKeepsWeeksAndMonths(t *testing.T) {
	now := time.Date(2026, 12, 23, 2, 10, 0, 0, time.UTC) // a Wednesday
	var nights []snapshot
	for days := 730; days >= 0; days-- {
		at := now.AddDate(0, 0, -days)
		nights = append(nights, snapshot{ID: at.Format(time.DateOnly), Host: "a.test", Time: at})
	}
	always := func(string) bool { return true }
	threeDays := []string{"2026-12-20", "2026-12-21", "2026-12-22", "2026-12-23"}
	months := []string{"2026-07-31", "2026-08-31", "2026-09-30", "2026-10-31", "2026-11-30"}
	weeks := []string{"2026-12-06", "2026-12-13"} // Sundays; that of the 20th is among the days
	for name, test := range map[string]struct {
		keep keeping
		want []string
	}{
		"days alone":         {keeping{Days: 3}, threeDays},
		"weeks":              {keeping{Days: 3, Weeks: 4}, slices.Concat(weeks, threeDays)},
		"months":             {keeping{Days: 3, Months: 6}, slices.Concat(months, threeDays)},
		"both":               {keeping{Days: 3, Weeks: 4, Months: 6}, slices.Concat(months, weeks, threeDays)},
		"only the present":   {keeping{Days: 3, Weeks: 1, Months: 1}, threeDays},
		"numbers below 0":    {keeping{Days: 3, Weeks: -1, Months: -5}, threeDays},
		"more than there is": {keeping{Days: math.MaxInt, Weeks: math.MaxInt, Months: math.MaxInt}, idsOf(nights)},
		// Nobody can have said these, so nothing goes.
		"nothing said": {keeping{}, idsOf(nights)},
		"too few days": {keeping{Days: 2, Weeks: 4}, idsOf(nights)},
		"days below 0": {keeping{Days: -14}, idsOf(nights)},
	} {
		if left := idsOf(without(nights, expired(nights, always, now, test.keep))); !slices.Equal(left, test.want) {
			t.Errorf("%s: %q are left, want %q", name, left, test.want)
		}
	}

	keep := keeping{Days: 3, Weeks: 4, Months: 6}
	left := without(nights, expired(nights, always, now, keep))
	// The server was off, or was replaced by another one: what has no backup does not count, so only
	// one month, one week and one day go for the new one.
	later := now.AddDate(0, 5, 0)
	left = append(left, snapshot{ID: "new", Host: "a.test", Time: later})
	if got, want := expired(left, always, later, keep), []string{"2026-07-31", "2026-12-06", "2026-12-21"}; !slices.Equal(got, want) {
		t.Errorf("after five months, %q go, want %q", got, want)
	}
	// Somebody has deleted the site. Once that is longer ago than the days, all goes.
	left[len(left)-1].Reason = api.BackupBeforeDeletion
	never := func(string) bool { return false }
	if got := expired(left, never, later.AddDate(0, 0, 3), keep); len(got) != 3 {
		t.Errorf("three days after the deletion, %q go", got)
	}
	if got := expired(left, never, later.AddDate(0, 0, 3).Add(time.Second), keep); len(got) != len(left) {
		t.Errorf("after that, only %q of %d go", got, len(left))
	}
}

// One week or month is the latest one that has a backup. That matters if all of its newer backups are of states that somebody wanted
// to get rid of.
func TestExpiredKeepsTheOrdinaryOneOfTheWeek(t *testing.T) {
	monday := time.Date(2026, 12, 21, 2, 10, 0, 0, time.UTC)
	snaps := []snapshot{{ID: "ordinary", Host: "a.test", Time: monday}}
	for days := 1; days < 7; days++ {
		snaps = append(snaps, snapshot{ID: strconv.Itoa(days), Host: "a.test", Time: monday.AddDate(0, 0, days), Reason: api.BackupBeforeRestore})
	}
	now := monday.AddDate(0, 0, 6)
	always := func(string) bool { return true }
	for _, test := range []struct {
		keep keeping
		want []string
	}{{keeping{Days: 3}, []string{"ordinary", "1", "2"}}, {keeping{Days: 3, Weeks: 1}, []string{"1", "2"}}, {keeping{Days: 3, Months: 1}, []string{"1", "2"}}} {
		if got := expired(snaps, always, now, test.keep); !slices.Equal(got, test.want) {
			t.Errorf("%+v: %q go, want %q", test.keep, got, test.want)
		}
	}
}

// Whoever wants to keep everything may give any number, also one that no date can be computed with.
func TestExpiredWithHugeNumbers(t *testing.T) {
	now := time.Date(2026, 12, 23, 2, 10, 0, 0, time.UTC)
	var snaps []snapshot
	for i := range 100 { // several a day, so that the days which have one do not suffice
		snaps = append(snaps, snapshot{ID: strconv.Itoa(i), Host: "a.test", Time: now.Add(-time.Duration(100-i) * 100 * time.Hour / 20)})
	}
	snaps[99].Reason = api.BackupBeforeDeletion
	for days := 1000; days > 0; days *= 10 { // until it is too much for an int
		for _, n := range []int{days, math.MaxInt - days} {
			if got := expired(snaps, func(string) bool { return false }, now, keeping{Days: n}); len(got) > 0 {
				t.Errorf("%d days: %d backups go", n, len(got))
			}
			if afterPause(snaps, now, n) {
				t.Errorf("%d days: the backup of some hours ago counts as one before a pause", n)
			}
		}
		if days > math.MaxInt/10 {
			break
		}
	}
}

// The limit for the days must not be one that somebody can mean.
func TestExpiredKeepsManyYears(t *testing.T) {
	now := time.Date(2026, 12, 23, 2, 10, 0, 0, time.UTC)
	var snaps []snapshot
	for i := range 2 * 50 * 366 { // two a day, so that the last one of each day does not suffice
		snaps = append(snaps, snapshot{ID: strconv.Itoa(i), Host: "a.test", Time: now.Add(-time.Duration(i) * 12 * time.Hour)})
	}
	for _, days := range []int{1000, 10_000, 50 * 366} {
		if left := len(snaps) - len(expired(snaps, func(string) bool { return true }, now, keeping{Days: days})); left < min(2*days, len(snaps)) {
			t.Errorf("%d days: %d backups are left", days, left)
		}
	}
}

// The first days of a year can belong to the last week of the one before.
func TestWeeksOverNewYear(t *testing.T) {
	for day, want := range map[string]string{
		"2026-12-27T23:59:59Z": "2026-W52", "2026-12-28T00:00:00Z": "2026-W53", "2026-12-31T12:00:00Z": "2026-W53", "2027-01-03T23:59:59Z": "2026-W53", "2027-01-04T00:00:00Z": "2027-W1",
		"2024-12-30T00:00:00Z": "2025-W1", "2025-01-05T00:00:00Z": "2025-W1", "2027-01-04T01:00:00+02:00": "2026-W53",
	} {
		at, err := time.Parse(time.RFC3339, day)
		if err != nil {
			t.Fatal(err)
		}
		if got := weekOf(at); got != want {
			t.Errorf("%s is in %s, want %s", day, got, want)
		}
	}
	// It is the last evening of the year there, and the first morning of the next one in UTC.
	at := time.Date(2026, 12, 31, 23, 0, 0, 0, time.FixedZone("", -5*3600))
	if day, month := dayOf(at), monthOf(at); day != "2027-01-01" || month != "2027-01" {
		t.Errorf("%s is on %s in %s", at, day, month)
	}
}

// A snapshot that lacks files must not pass for a backup, wherever it cannot be deleted.
func TestIncompleteSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, test := range []struct {
			name       string
			appendOnly bool
			busy       bool // something else uses the repository
		}{{"it can be deleted", false, false}, {"append-only", true, false}, {"the lock is taken", false, true}} {
			s, r, _ := backupServer(t)
			config := s3Config()
			config.AppendOnly = test.appendOnly
			if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, Create: true}, quiet); err != nil {
				t.Fatal(err)
			}
			remote := "s3:https://s3.example/bucket/server1"
			s.backUp(t)
			good := r.repos[remote].snapshots[0].ID
			clock := s.now()
			s.now = func() time.Time { return clock.Add(time.Hour) }
			r.now = s.now
			var release func()
			if test.busy {
				var err error
				if release, err = s.acquireAs(t.Context(), "/run/simple-panel-backup-remote.lock", syscall.LOCK_SH); err != nil {
					t.Fatal(err)
				}
			}
			r.unreadable["a.test"] = true
			if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err == nil || !strings.Contains(err.Error(), "input/output error") {
				t.Errorf("%s: error %v", test.name, err)
			}
			r.unreadable["a.test"] = false
			if release != nil {
				release()
			}
			check := func(which string, s *server) {
				t.Helper()
				site := domain(t, "a.test")
				snaps, _, err := s.Snapshots(t.Context(), &site, api.BackupRemote)
				if err != nil || len(snaps) != 1 || snaps[0].ID != good {
					t.Errorf("%s, %s: snapshots %+v, %v", test.name, which, snaps, err)
				}
			}
			check("this server", s)
			if state := s.backups(t, "a.test").Places[1].Site; !state.LastSuccess.Equal(clock) || state.Error == "" {
				t.Errorf("%s: state %+v", test.name, state)
			}

			next, other, _ := makeBackupServer(t) // with a key of its own
			other.repos[remote] = r.repos[remote]
			if _, err := next.SetUpRemote(t.Context(), RemoteOptions{Config: config, RecoveryKey: r.repos[remote].password}, quiet); err != nil {
				t.Fatal(err)
			}
			check("a new server", next)

			// It neither stays for ever nor takes good ones with it.
			s.now = func() time.Time { return clock.AddDate(0, 0, 13) }
			r.now = s.now
			s.backUp(t)
			if !slices.ContainsFunc(r.repos[remote].snapshots, func(snap fakeSnapshot) bool { return snap.ID == good }) {
				t.Errorf("%s: the good backup has expired", test.name)
			}
			if got := len(r.repos[remote].snapshots); !test.appendOnly && got != 4 { // two of the site and two of the panel
				t.Errorf("%s: %d snapshots are left: %q", test.name, got, hosts(r.repos[remote]))
			}
		}
	})
}

// killedRunner lets the process die after restic has made an incomplete snapshot.
type killedRunner struct {
	sysrun.Runner
	r *fakeRepo
	s *server
}

func (k killedRunner) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if !slices.Contains(c.Args, resticProgram) || !slices.Contains(c.Args, "backup") {
		return k.Runner.Run(ctx, c)
	}
	io.WriteString(c.Stdout, `{"message_type":"error","error":{"message":"read /files/x: input/output error"},"item":"/files/x"}`+"\n")
	k.r.snapshots = append(k.r.snapshots, madeAt("a.test", "", k.s.now()))
	panic(cutOff{})
}

func TestAnIncompleteSnapshotIsKnownAfterACrash(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	repo := r.repos[localAddress]
	good := repo.snapshots[0].ID
	clock := s.now().Add(time.Hour)
	s.now = func() time.Time { return clock }
	r.now = s.now
	before := s.run
	s.run = killedRunner{before, repo, s}
	if !crash(func() { s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet) }) {
		t.Fatal("not cut off")
	}
	s.run = before
	only := func(when string, want ...string) {
		t.Helper()
		snaps, err := s.snapshotsIn(t.Context(), &repository{place: api.BackupLocal, password: repo.password}, "a.test")
		var ids []string
		for _, snap := range snaps {
			ids = append(ids, snap.ID)
		}
		if err != nil || !slices.Equal(ids, want) {
			t.Errorf("%s: snapshots %q, %v", when, ids, err)
		}
	}
	only("after the crash", good)
	// The next backup of the site must not be taken for it, and every server gets to know.
	clock = clock.Add(time.Hour)
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Fatal(err)
	}
	only("after the next backup", good, fmt.Sprintf("%064x", r.n))
	if err := s.remove(backupStatePath); err != nil {
		t.Fatal(err)
	}
	only("for another server", good, fmt.Sprintf("%064x", r.n))
}

// fullRunner lets the disk get too full right after restic has made an incomplete snapshot.
type fullRunner struct {
	killedRunner
	fill func()
	id   bool // restic still tells the ID
}

func (f fullRunner) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if !slices.Contains(c.Args, resticProgram) || !slices.Contains(c.Args, "a.test") || !slices.Contains(c.Args, "backup") {
		return f.Runner.Run(ctx, c)
	}
	io.WriteString(c.Stdout, `{"message_type":"error","error":{"message":"read /files/x: input/output error"},"item":"/files/x"}`+"\n")
	snap := madeAt("a.test", "", f.s.now())
	f.r.snapshots = append(f.r.snapshots, snap)
	if f.id {
		fmt.Fprintf(c.Stdout, `{"message_type":"summary","snapshot_id":%q}`+"\n", snap.ID)
	}
	f.fill()
	<-ctx.Done()
	return sysrun.Result{}, &sysrun.ExitError{Cmd: bubblewrap, Code: 3}
}

func TestAnIncompleteSnapshotIsKnownIfTheDiskGetsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, id := range []bool{true, false} {
			s, r, _ := backupServer(t)
			s.backUp(t)
			repo := r.repos[localAddress]
			good := repo.snapshots[0].ID
			clock := s.now().Add(time.Hour)
			s.now = func() time.Time { return clock }
			r.now = s.now
			var full atomic.Bool
			s.space = func(string) (uint64, uint64, error) {
				if full.Load() {
					return gigabyte / 2, 100 * gigabyte, nil
				}
				return 50 * gigabyte, 100 * gigabyte, nil
			}
			before := s.run
			s.run = fullRunner{killedRunner{before, repo, s}, func() { full.Store(true) }, id}
			err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet)
			if err == nil || !strings.Contains(err.Error(), "free") {
				t.Errorf("ID %v: error %v", id, err)
			}
			s.run = before
			full.Store(false)
			local := &repository{place: api.BackupLocal, password: repo.password}
			snaps, err := s.snapshotsIn(t.Context(), local, "a.test")
			if err != nil || len(snaps) != 1 || snaps[0].ID != good {
				t.Errorf("ID %v: snapshots %+v, %v", id, snaps, err)
			}
			state, err := s.loadBackupState()
			if err != nil {
				t.Fatal(err)
			}
			// Without the ID, the note is all that is known.
			if noted := len(state.notes(local).Suspects) > 0; noted == id {
				t.Errorf("ID %v: suspects %+v", id, state.notes(local).Suspects)
			}
		}
	})
}

func TestSkippedSitesAreProblems(t *testing.T) {
	s, _, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	if err := s.mark("b.test", markDelete); err != nil {
		t.Fatal(err)
	}
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "b.test") {
		t.Errorf("error = %v", err)
	}
	if place := s.backups(t, "").Places[0]; !place.LastSuccess.IsZero() || !strings.Contains(place.Error, "b.test") {
		t.Errorf("place = %+v", place)
	}
}

// One site that cannot be saved is no failure of the place, and does not hide one that comes later.
func TestAPlaceApartFromItsSites(t *testing.T) {
	s, r, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	clock := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	remote := s.remote(t)
	run := func(what string, fails bool, local, there api.PlaceItself) {
		t.Helper()
		clock = clock.Add(time.Hour)
		if err := s.RunBackups(t.Context(), quiet); (err != nil) != fails {
			t.Errorf("%s: %v", what, err)
		}
		for i, want := range []api.PlaceItself{local, there} {
			place := s.backups(t, "").Places[i]
			got := place.Own
			if got == nil || !got.LastSuccess.Equal(want.LastSuccess) || got.Whole != want.Whole || (got.Error == "") != (want.Error == "") || !strings.Contains(got.Error, want.Error) {
				t.Errorf("%s: %s: %+v, want %+v; %+v", what, place.Name, got, want, place)
			}
		}
	}
	at := func(hours int) time.Time { return time.Date(2026, 12, 24, 10+hours, 0, 0, 0, time.UTC) }
	well := func(hours int) api.PlaceItself { return api.PlaceItself{LastSuccess: at(hours)} }
	run("all is well", false, well(1), well(1))
	s.mustDo(s.mark("b.test", markDelete))
	run("one site", true, well(2), well(2))
	if place := s.backups(t, "").Places[0]; !place.LastSuccess.Equal(at(1)) || len(place.Failing) != 1 || !strings.Contains(place.Error, "b.test") {
		t.Errorf("one site: %+v", place)
	}
	r.fail["cat "+remote] = "Fatal: the network is down"
	run("one site, and nobody reaches the other place", true, well(3), api.PlaceItself{LastSuccess: at(2), Error: "the network is down", Whole: true})
	delete(r.fail, "cat "+remote)
	s.write(PanelDatabase, "x") // which nobody can copy without the user of the panel
	run("one site and the panel", true, api.PlaceItself{LastSuccess: at(3), Error: "the panel: "}, api.PlaceItself{LastSuccess: at(2), Error: "the panel: "})
	if got := s.backups(t, "").Places[0].Own.Error; strings.Contains(got, "b.test") {
		t.Errorf("the place is told to have the problem of a site: %s", got)
	}
	s.mustRemove(PanelDatabase)
	s.mustDo(s.mark("a.test", markDelete))
	run("every site", true, api.PlaceItself{LastSuccess: at(3), Error: "a.test: ", Whole: true}, api.PlaceItself{LastSuccess: at(2), Error: "b.test: ", Whole: true})

	// What a version before has written does not tell the two apart. The next run does.
	s.mustDo(s.changeBackupState(func(state *backupState) error {
		place := state.place(api.BackupLocal)
		place.Own, place.LastSuccess = nil, at(1)
		return nil
	}))
	if own := s.backups(t, "").Places[0].Own; own != nil {
		t.Errorf("%+v", own)
	}
	run("after an update", true, api.PlaceItself{LastSuccess: at(1), Error: "a.test: ", Whole: true}, api.PlaceItself{LastSuccess: at(2), Error: "a.test: ", Whole: true})
}

// If a server has one site alone, that one fails for its own reasons, unless there was no room.
func TestTheOnlySiteOfAPlace(t *testing.T) {
	for name, tt := range map[string]struct {
		err   error
		whole bool
	}{
		"a table":        {errors.New("the table orders cannot be read"), false},
		"no room":        {&noSpace{path: "/var"}, true},
		"no room within": {fmt.Errorf("x: %w", &noSpace{path: "/var"}), true},
	} {
		run := &placeRun{sites: []string{"a.test"}}
		run.missed(domain(t, "a.test"), tt.err)
		now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		if got := run.result("a.test: x", time.Time{}, now); got.Whole != tt.whole || (got.Error != "") != tt.whole || got.LastSuccess.Equal(now) == tt.whole {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A disk or a storage can be too full for a large site and have room for a small one. The place is not well then, and no
// fresh backup of another site hides it.
func TestAPlaceWithoutRoomForOneSite(t *testing.T) {
	s, r, _ := backupServer(t)
	clock := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	s.apply(staticSite(t, "b.test"))
	remote := s.remote(t)
	s.backUp(t)
	good := clock
	run := func(what string, begins, ends func()) []api.BackupPlace {
		t.Helper()
		clock = clock.Add(time.Hour)
		err := s.RunBackups(t.Context(), func(text string) {
			switch text {
			case "a.test":
				begins()
			case "b.test":
				ends()
			}
		})
		if err == nil {
			t.Errorf("%s: no error", what)
		}
		return s.backups(t, "").Places
	}
	full := func(what string, place api.BackupPlace, why string) {
		t.Helper()
		if own := place.Own; own == nil || own.Whole || !own.LastSuccess.Equal(good) || !strings.Contains(own.Error, "not enough room for every site: a.test: ") || !strings.Contains(own.Error, why) {
			t.Errorf("%s: %+v", what, own)
		}
		if len(place.Failing) != 1 || place.Failing[0].Domain.String() != "a.test" {
			t.Errorf("%s: %+v", what, place.Failing)
		}
	}
	space := s.space
	places := run("the disk", func() {
		s.space = func(string) (uint64, uint64, error) { return gigabyte / 2, 100 * gigabyte, nil }
	}, func() { s.space = space })
	full("the disk", places[0], "has only 512.0 MB free")

	for line, isFull := range map[string]bool{
		"Fatal: unable to save snapshot: client.PutObject: Storage quota exceeded":             true,
		"Save(<data/be0860b494>) failed: client.PutObject: QuotaExceeded":                      true,
		"Save(<data/be0860b494>) failed: client.PutObject: InsufficientStorage":                true,
		"Save(<data/be0860b494>) failed: write /srv/x: no space left on device":                true,
		"Fatal: unable to save snapshot: the network is down":                                  false,
		"error: open /files/public/no space left on device: input/output error\nFatal: broken": false, // the name of a file
	} {
		s.backUp(t)
		good = clock
		places := run(line, func() { r.fail["backup "+remote] = line }, func() { delete(r.fail, "backup "+remote) })
		if own := places[0].Own; own == nil || own.Error != "" {
			t.Errorf("%s: this server: %+v", line, own)
		}
		if isFull {
			full(line, places[1], "a.test: ")
		} else if own := places[1].Own; own == nil || own.Error != "" || !own.LastSuccess.Equal(clock) || len(places[1].Failing) != 1 {
			t.Errorf("%s: %+v", line, places[1])
		}
	}
}

// That a site lacks a database is still true after the backup before a restore, which lacks it as well. What comes next
// goes on all the same.
func TestASafetyBackupDoesNotHideALostDatabase(t *testing.T) {
	for _, reason := range []string{api.BackupBeforeRestore, api.BackupBeforeDeletion} {
		s, _, m := backupServer(t)
		clock := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return clock }
		s.backUp(t)
		good := clock
		delete(m.tables, "shop")
		clock = clock.Add(time.Hour)
		if err := s.RunBackups(t.Context(), quiet); err == nil {
			t.Error("nobody has to know")
		}
		clock = clock.Add(time.Hour)
		if err := s.RunBackup(t.Context(), domain(t, "a.test"), reason, quiet); err != nil {
			t.Errorf("%s: %v", reason, err)
		}
		place := s.backups(t, "").Places[0]
		if len(place.Failing) != 1 {
			t.Fatalf("%s: the warning is gone: %+v", reason, place)
		}
		if of := place.Failing[0]; !slices.Equal(of.Lacks, []string{"shop"}) || of.Error == "" || !of.LastSuccess.Equal(good) || !of.LastSaved.Equal(clock) {
			t.Errorf("%s: %+v", reason, of)
		}
		if got := s.aboutToBeDeleted(domain(t, "a.test"), clock); got != (reason == api.BackupBeforeDeletion) {
			t.Errorf("%s: about to be deleted: %v", reason, got)
		}
	}
}

// A recent backup only excuses that something else is at work with the site.
func TestALockThatFailsIsNoBusySite(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	lock := s.at(siteLock(domain(t, "a.test")))
	s.mustDo(errors.Join(os.RemoveAll(lock), os.MkdirAll(lock, 0o700)))
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err == nil || strings.Contains(err.Error(), "still running") {
		t.Fatalf("error = %v", err)
	}
	if place := s.backups(t, "").Places[0]; len(place.Failing) != 1 {
		t.Errorf("nobody learns of it: %+v", place)
	}
}

// A restore or a deletion that is running has just made a backup.
func TestABusySiteWithAFreshBackupIsNoProblem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "still running") {
			t.Errorf("without a backup: %v", err)
		}
		if err := s.changeBackupState(func(state *backupState) error {
			state.place(api.BackupLocal).Sites["a.test"] = siteBackupState{LastSuccess: s.now().Add(-time.Minute)}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.RunBackups(t.Context(), quiet); err != nil {
			t.Errorf("with a fresh one: %v", err)
		}
	})
}

// Somebody backs up a site by hand, which is saved here at once and then uploaded for hours. The run of everything finds it
// at work, and what it notes then must not stay once that has ended well.
func TestARunDoesNotBlameABackupByHand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		s.now = time.Now
		s.remote(t)
		a := domain(t, "a.test")
		failing := func(what string, want int) {
			t.Helper()
			for _, place := range s.backups(t, "").Places {
				if len(place.Failing) != want {
					t.Errorf("%s: %s: %+v", what, place.Name, place.Failing)
				}
			}
		}
		s.backUp(t)
		time.Sleep(20 * time.Hour)
		repos, err := s.repositories()
		if err != nil {
			t.Fatal(err)
		}
		release, err := s.acquire(t.Context(), siteLock(a))
		if err != nil {
			t.Fatal(err)
		}
		read := s.now()
		if err := s.recordSiteBackup(repos[0], a, siteOutcome{read: read}, quiet); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Hour)
		if err := s.RunBackups(t.Context(), quiet); err != nil {
			t.Errorf("while it is uploaded: %v", err)
		}
		failing("while it is uploaded", 0)
		// It takes so long that the last one in the other place is older than the schedule.
		time.Sleep(3 * time.Hour)
		if err := s.RunBackups(t.Context(), quiet); err == nil {
			t.Error("a site without a recent backup was at work, and nobody says so")
		}
		if list := s.backups(t, ""); len(list.Places[0].Failing) != 0 || len(list.Places[1].Failing) != 1 {
			t.Errorf("%+v", list.Places)
		}
		if err := s.recordSiteBackup(repos[1], a, siteOutcome{read: read}, quiet); err != nil {
			t.Fatal(err)
		}
		release()
		failing("once it has ended", 0)
	})
}

// A site that has lost a database is saved but for that.
func TestABackupWithoutALostDatabase(t *testing.T) {
	s, _, m := backupServer(t)
	clock := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	s.apply(phpSite(t, "b.test"))
	s.createDB(t, "b.test", "blog", "blog")
	s.backUp(t)
	good := clock
	delete(m.tables, "shop")
	delete(m.tables, "blog")
	clock = clock.Add(72 * time.Hour)
	if err := s.RunBackups(t.Context(), quiet); err == nil {
		t.Error("nobody has to know")
	}
	place := s.backups(t, "").Places[0]
	if place.Own == nil || place.Own.Whole || place.Own.Error != "" || len(place.Failing) != 2 {
		t.Fatalf("all sites have lost one, and the place is %+v, %+v", place.Own, place.Failing)
	}
	if of := place.Failing[0]; !of.LastSuccess.Equal(good) || !of.LastSaved.Equal(clock) || !slices.Equal(of.Lacks, []string{"shop"}) || !of.OfRun {
		t.Errorf("%+v", of)
	}
	if one := s.backups(t, "a.test").Places[0].Site; one == nil || !one.LastSaved.Equal(clock) || len(one.Lacks) != 1 {
		t.Errorf("asked for alone: %+v", one)
	}
}

// What was noted about a site is not about another one that gets the name later.
func TestAnotherSiteOfTheSameNameHasNoFailures(t *testing.T) {
	s, _, _ := backupServer(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	b := domain(t, "b.test")
	s.apply(staticSite(t, "b.test"))
	if err := s.recordSiteBackup(repos[0], b, siteOutcome{}, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.recordSiteBackup(repos[0], b, siteOutcome{err: errors.New("no")}, quiet); err == nil {
		t.Fatal("no error")
	}
	if place := s.backups(t, "").Places[0]; len(place.Failing) != 1 || place.Failing[0].LastSuccess.IsZero() {
		t.Fatalf("%+v", place.Failing)
	}
	s.mustDo(s.delete(staticSite(t, "b.test")))
	s.apply(staticSite(t, "b.test"))
	of := func() *api.BackupSite { return s.backups(t, "b.test").Places[0].Site }
	if got := of(); got != nil {
		t.Errorf("the new one has %+v", got)
	}
	// Its first failure takes nothing over from there either.
	if err := s.recordSiteBackup(repos[0], b, siteOutcome{err: errors.New("no")}, quiet); err == nil {
		t.Fatal("no error")
	}
	if got := of(); got == nil || got.Error != "no" || !got.LastSuccess.IsZero() || got.OfRun {
		t.Errorf("%+v", got)
	}
	// A record of an earlier version has no UID, and is about the site that is there.
	s.mustDo(s.changeBackupState(func(state *backupState) error {
		state.place(api.BackupLocal).Sites["b.test"] = siteBackupState{Error: "old"}
		return nil
	}))
	if got := of(); got == nil || got.Error != "old" {
		t.Errorf("%+v", got)
	}
}

// The account comes first. A site that is created while a run comes to it has nothing to save yet.
func TestASiteThatIsBeingCreatedIsNoFailure(t *testing.T) {
	s, _, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	s.mustRemove(specPath(domain(t, "b.test")))
	s.backUp(t)
	place := s.backups(t, "").Places[0]
	if len(place.Failing) != 0 || place.Own == nil || place.Own.Error != "" || slices.ContainsFunc(place.Sites, func(one api.BackupSite) bool { return one.Domain.String() == "b.test" }) {
		t.Errorf("%+v", place)
	}
}

// What cannot be noted for a site is said for the place, and by the job.
func TestWhatCannotBeNotedIsSaid(t *testing.T) {
	for name, fails := range map[string]error{"a backup that is there": nil, "one that has failed": errors.New("the table orders cannot be read")} {
		run := &placeRun{sites: []string{"a.test", "b.test"}}
		run.missed(domain(t, "a.test"), &unrecorded{fails, errors.New("no room for the state")})
		got := run.result("x", time.Time{}, time.Now())
		if got.Whole || !strings.Contains(got.Error, "a.test: ") || !strings.Contains(got.Error, "no room for the state") || fails != nil && !strings.Contains(got.Error, "the table orders") {
			t.Errorf("%s: %+v", name, got)
		}
		if want := map[bool]int{true: 1}[fails != nil]; run.failed != want {
			t.Errorf("%s: %d have failed, want %d", name, run.failed, want)
		}
	}
	// The same in a run: the dump of a site fails, and at that moment the state cannot be written, or the accounts cannot be
	// read when it comes to the site. At the end of the run all is well.
	for name, path := range map[string]string{"the state": backupStatePath, "the accounts": accountsPath} {
		s, _, m := backupServer(t)
		m.failDump = "the table orders is broken"
		aside, away := s.at(path)+".aside", false
		breaks := func() {
			if !away {
				s.mustDo(errors.Join(os.Rename(s.at(path), aside), os.Mkdir(s.at(path), 0o700)))
				away = true
			}
		}
		if path == backupStatePath {
			s.mariadbDump = func(args []string) (string, error) {
				breaks()
				return m.dump(args)
			}
		}
		err := s.RunBackups(t.Context(), func(text string) {
			switch {
			case text == "a.test" && path == accountsPath:
				breaks()
			case text == "The panel" && away:
				s.mustDo(errors.Join(os.Remove(s.at(path)), os.Rename(aside, s.at(path))))
			}
		})
		own := s.backups(t, "").Places[0].Own
		if err == nil || !away || own == nil || own.Whole || !strings.Contains(own.Error, "a.test: ") || !strings.Contains(own.Error, "could not be recorded") || path == backupStatePath && !strings.Contains(own.Error, "the table orders") {
			t.Errorf("%s: %v, %+v", name, err, own)
		}
	}
	// The state of the backups cannot be written.
	s, _, _ := backupServer(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.RemoveAll(s.at(backupStatePath)), os.MkdirAll(s.at(backupStatePath+"/x"), 0o700)); err != nil {
		t.Fatal(err)
	}
	var said []string
	err = s.recordSiteBackup(repos[0], domain(t, "a.test"), siteOutcome{}, func(text string) { said = append(said, text) })
	if _, ok := errors.AsType[*unrecorded](err); !ok || len(said) != 1 || !strings.Contains(said[0], "a.test") {
		t.Errorf("%v, %q", err, said)
	}
}

// A place whose list cannot be tidied up has a problem of its own.
func TestAPlaceThatCannotBeTidiedUp(t *testing.T) {
	s, r, _ := backupServer(t)
	r.fail["snapshots "+localAddress] = "Fatal: no"
	if err := s.RunBackups(t.Context(), quiet); err == nil {
		t.Fatal("no error")
	}
	if own := s.backups(t, "").Places[0].Own; own == nil || own.Error == "" || own.Whole || !own.LastSuccess.IsZero() {
		t.Errorf("%+v", own)
	}
}

// Whoever stops a run is no failure of the site that it was at.
func TestARunThatIsStoppedNotesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		release, err := s.acquire(t.Context(), siteLock(domain(t, "a.test")))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		ctx, stop := context.WithCancel(t.Context())
		go func() {
			time.Sleep(time.Second)
			stop()
		}()
		if err := s.RunBackups(ctx, quiet); !errors.Is(err, context.Canceled) {
			t.Errorf("%v", err)
		}
		if place := s.backups(t, "").Places[0]; len(place.Failing) != 0 || !place.LastRun.IsZero() {
			t.Errorf("%+v", place)
		}
	})
}

// All times of one end are the same, also with a clock that goes on: the panel compares them.
func TestTheTimesOfOneRunAreTheSame(t *testing.T) {
	s, _, _ := backupServer(t)
	at, clock := s.now(), new(sync.Mutex)
	s.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		at = at.Add(time.Nanosecond)
		return at
	}
	s.backUp(t)
	place := s.backups(t, "").Places[0]
	if place.LastRun.IsZero() || !place.LastSuccess.Equal(place.LastRun) || place.Own == nil || !place.Own.LastSuccess.Equal(place.LastRun) {
		t.Errorf("the place: %+v, itself %+v", place, place.Own)
	}
	if place.Since.IsZero() || !place.Since.Before(place.LastBegan) || !place.LastBegan.Before(place.LastRun) {
		t.Errorf("since %v, began %v, ended %v", place.Since, place.LastBegan, place.LastRun)
	}
	for _, one := range place.Sites {
		if !one.LastSaved.Equal(one.LastSuccess) || one.LastSuccess.Before(place.LastBegan) || one.LastSuccess.After(place.LastRun) {
			t.Errorf("%+v", one)
		}
	}
	// The record is lost, and begins anew with the next backup.
	if err := os.Remove(s.at(backupStatePath)); err != nil {
		t.Fatal(err)
	}
	s.backUp(t)
	if again := s.backups(t, "").Places[0]; !again.Since.After(place.LastRun) {
		t.Errorf("since %v", again.Since)
	}
}

// Without an answer about the lock nobody says that a run was cut off, or that none was.
func TestARunOfWhichNobodyKnowsWhetherItGoesOn(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.changePlace(repos[0], func(_ *backupState, place *placeState) error { place.Began = s.now(); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.RemoveAll(s.at(runLock)), os.Symlink(s.at(runLock), s.at(runLock))); err != nil { // nobody can open it, not even root
		t.Fatal(err)
	}
	list := s.backups(t, "a.test")
	if at := list.Places[0]; !at.CutOff.IsZero() || !at.CutOffUnknown || len(list.Snapshots) == 0 {
		t.Errorf("%+v, with %d backups to restore", at, len(list.Snapshots))
	}
}

// The panel gets to know that the last run was cut off, but not while one goes on, and which sites the last whole run left out.
func TestWhatARunHasNotDoneIsKnown(t *testing.T) {
	s, _, _ := backupServer(t)
	place := func() api.BackupPlace { return s.backups(t, "").Places[0] }
	s.backUp(t)
	if at := place(); at.LastBegan.IsZero() || at.LastBegan.After(at.LastRun) || !at.CutOff.IsZero() || len(at.Sites) == 0 || at.Sites[0].LastSuccess.Before(at.LastBegan) {
		t.Errorf("a whole run: %+v", at)
	}
	before := place()
	ctx, stop := context.WithCancel(t.Context())
	during := time.Time{}
	err := s.RunBackups(ctx, func(string) {
		if ctx.Err() == nil {
			during = place().CutOff
			stop()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !during.IsZero() {
		t.Error("it is called cut off while it goes on")
	}
	if at := place(); at.CutOff.IsZero() || !at.LastRun.Equal(before.LastRun) || !at.LastBegan.Equal(before.LastBegan) {
		t.Errorf("a run that was cut off: %+v", at)
	}
	// It has ended between the question for the record and the one for the lock.
	if at, err := s.cutOffRun(api.BackupLocal, &placeState{Began: s.now().Add(-time.Minute)}, new(RemoteConfig)); err != nil || !at.IsZero() {
		t.Errorf("a record from before the end: %v, %v", at, err)
	}
	// Another one goes on, and the record is still that of the first.
	release, err := s.acquire(t.Context(), runLock)
	if err != nil {
		t.Fatal(err)
	}
	if at := place(); !at.CutOff.IsZero() {
		t.Errorf("while one goes on: %+v", at)
	}
	release()

	// Something else is at work with the site, which has a backup from a moment ago.
	release, err = s.acquire(t.Context(), siteLock(domain(t, "a.test")))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	was := siteTurn
	siteTurn = 10 * time.Millisecond
	defer func() { siteTurn = was }()
	later := s.now().Add(5 * time.Minute)
	s.now = func() time.Time { return later }
	s.backUp(t)
	at := place()
	if i := slices.IndexFunc(at.Sites, func(one api.BackupSite) bool { return one.Domain.String() == "a.test" }); !at.CutOff.IsZero() || i < 0 || at.Sites[i].Error != "" || !at.Sites[i].LastSuccess.Before(at.LastBegan) {
		t.Errorf("a site that was left out: %+v", at)
	}
}

// Backups of a site that was lost and not deleted do not end some day.
func TestOnlyDeletedSitesExpire(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	repo.snapshots = append(repo.snapshots, madeAt("deleted.test", api.BackupBeforeDeletion, s.now()), madeAt("lost.test", "", s.now()))
	s.backUp(t)
	list := s.backups(t, "").Deleted
	if len(list) != 2 || !list[0].Expires || list[1].Expires {
		t.Errorf("sites = %+v", list)
	}
}

func TestALockThatCannotBeOpenedIsAProblem(t *testing.T) {
	s, _, _ := backupServer(t)
	if err := os.Mkdir(s.at(siteLock(domain(t, "a.test"))), 0o700); err != nil {
		t.Fatal(err)
	}
	err := s.RunBackups(t.Context(), quiet)
	if err == nil || !strings.Contains(err.Error(), "a.test") || strings.Contains(err.Error(), "is running") {
		t.Errorf("error = %v", err)
	}
}

func TestAppendOnlyRepositoryKeepsAll(t *testing.T) {
	s, _, _ := backupServer(t)
	config := s3Config()
	config.AppendOnly = true
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, Create: true}, quiet); err != nil {
		t.Fatal(err)
	}
	s.reset()
	s.backUp(t)
	for _, line := range s.lines() {
		if strings.Contains(line, "s3:") && (strings.Contains(line, " forget ") || strings.Contains(line, " prune ") || strings.Contains(line, " unlock")) {
			t.Errorf("in an append-only repository: %s", line)
		}
	}
	if places := s.backups(t, "").Places; !places[1].KeepsAll || places[0].KeepsAll {
		t.Errorf("places = %+v", places)
	}
}

func TestManualBackups(t *testing.T) {
	s, _, _ := backupServer(t)
	site := domain(t, "a.test")
	said := ""
	says := func(line string) { said = line }
	run := func(req api.BackupRun) {
		t.Helper()
		s.reset()
		if _, err := s.runBackup(t.Context(), req, says); err != nil {
			t.Fatal(err)
		}
	}
	for range 25 { // as often as somebody asks
		run(api.BackupRun{Site: &site})
		if want := "The backup was started. The tab Backups of the site shows when it has ended"; said != want {
			t.Fatalf("of a site: %q", said)
		}
	}
	lines := s.lines()
	golden(t, "backup-start.args", []byte(strings.ReplaceAll(lines[len(lines)-1], " --", "\n--")+"\n"))
	run(api.BackupRun{})
	if want := "The backup was started. The page Backups shows when it has ended"; said != want {
		t.Errorf("of everything: %q", said)
	}
	if got := s.lines(); !slices.Equal(got, []string{"/usr/bin/systemctl start --no-block simple-panel-backup.service"}) {
		t.Errorf("commands = %q", got)
	}
	// A second click while the first one is at work.
	s.running[backupUnit("backup", site)] = true
	run(api.BackupRun{Site: &site})
	if said != "A backup of this site is running already" || slices.ContainsFunc(s.lines(), func(line string) bool { return strings.HasPrefix(line, systemdRun) }) {
		t.Errorf("a second one: %q, %q", said, s.lines())
	}
	other := domain(t, "other.test")
	_, err := s.runBackup(t.Context(), api.BackupRun{Site: &other}, quiet)
	wantErr(t, err, rpc.CodeConflict)
}

// Until 0.6, the record had the times of the backups that somebody had started in the panel.
func TestARecordOfBackupsWithTheirStartsIsRead(t *testing.T) {
	s, _, _ := backupServer(t)
	s.write(backupStatePath, `{"Places":{"local":{"LastRun":"2026-12-24T02:00:00Z"}},"Manual":["2026-12-24T10:00:00Z"]}`)
	if err := s.changeBackupState(func(*backupState) error { return nil }); err != nil {
		t.Fatal(err)
	}
	state, err := s.loadBackupState()
	if err != nil || state.Places[api.BackupLocal] == nil || state.Places[api.BackupLocal].LastRun.IsZero() || strings.Contains(s.read(backupStatePath), "Manual") {
		t.Errorf("%+v, %v: %s", state, err, s.read(backupStatePath))
	}
}

// A server without sites has backups too, those of the panel.
func TestTheListTellsWhenThePanelWasSaved(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	early, late := s.now().Add(-2*time.Hour), s.now().Add(-time.Hour)
	r.repos[localAddress].snapshots = []fakeSnapshot{madeAt(panelHost, "", early), madeAt(panelHost, "", late)}
	r.repos[remote].snapshots = nil
	sites, panel, err := s.Snapshots(t.Context(), nil, "")
	if want := []PanelSaved{{api.BackupLocal, late}, {api.BackupRemote, time.Time{}}}; err != nil || len(sites) > 0 || !slices.Equal(panel, want) {
		t.Errorf("%+v, %+v, %v", sites, panel, err)
	}
	r.repos[remote].password = "another"
	if _, panel, err := s.Snapshots(t.Context(), nil, ""); err == nil || !slices.Equal(panel, []PanelSaved{{api.BackupLocal, late}}) {
		t.Errorf("a place that does not answer: %+v, %v", panel, err)
	}
	site := domain(t, "a.test")
	if sites, panel, err := s.Snapshots(t.Context(), &site, api.BackupLocal); err != nil || len(sites) > 0 || panel != nil {
		t.Errorf("of a site: %+v, %+v, %v", sites, panel, err)
	}
}

func TestDeletionNeedsABackup(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	before := s.snapshot()
	s.fail["--reason=deletion"] = "simple-panel backup run: the disk is full\n"
	err := s.delete(spec)
	wantErr(t, err, rpc.CodeFailed)
	if err == nil || !strings.Contains(err.Error(), "the disk is full") || strings.Contains(err.Error(), "simple-panel backup run") {
		t.Errorf("error = %v", err)
	}
	if after := s.snapshot(); !maps.Equal(before, after) {
		t.Error("the refused deletion has changed something")
	}
	if state := s.status(spec); !state.Exists || state.Deleting || state.Attention != "" {
		t.Errorf("state = %+v", state)
	}
	// Root can.
	if err := s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if state := s.status(spec); state.Exists {
		t.Errorf("state = %+v", state)
	}
}

// As every other operation, a deletion that waits for its turn does not begin for a client
// that has given up. Once its last backup has begun, it goes on.
func TestADeletionDoesNotBeginWithoutItsClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		spec := phpSite(t, "a.test")
		remove := func(client context.Context) error {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err := s.deleteSite(rpc.Attached(ctx, client), api.SiteRef{Domain: spec.Domain}, quiet)
			return err
		}

		release, err := s.acquire(t.Context(), siteLock(spec.Domain))
		if err != nil {
			t.Fatal(err)
		}
		before := s.snapshot()
		s.reset()
		short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		wantErr(t, remove(short), rpc.CodeNotStarted)
		release()
		if lines := s.lines(); len(lines) > 0 || !maps.Equal(before, s.snapshot()) {
			t.Errorf("something was done: %q", lines)
		}

		client, leave := context.WithCancel(t.Context())
		s.before = func(line string) {
			if strings.Contains(line, "last-backup") {
				leave()
			}
		}
		if err := remove(client); err != nil {
			t.Errorf("the client left during the last backup: %v", err)
		}
		if ok, err := s.exists(specPath(spec.Domain)); ok || err != nil {
			t.Errorf("the site is still there: %v, %v", ok, err)
		}
	})
}

// The last backup can take hours, and the panel may have been restarted since.
func TestADeletionIsSeenDuringItsLastBackup(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	seen := false
	s.before = func(line string) {
		if !strings.Contains(line, "--reason=deletion") {
			return
		}
		seen = true
		s.before = nil
		if state := s.status(spec); !state.Exists || !state.Deleting || !strings.Contains(state.Attention, "deletion of this site has begun") {
			t.Errorf("state %+v", state)
		}
		_, err := s.applySite(t.Context(), spec, quiet)
		wantErr(t, err, rpc.CodeConflict)
	}
	s.fail["nginx -t"] = "broken by root"
	if err := s.delete(spec); err == nil || !seen {
		t.Fatalf("%v, seen %v", err, seen)
	}
	delete(s.fail, "nginx -t")
	// It has failed, so the site can be changed again.
	if state := s.status(spec); strings.Contains(state.Attention, "has begun") {
		t.Errorf("afterwards: %+v", state)
	}
	// Root deletes it, in another process.
	s.shown[backupUnit("last-backup", spec.Domain)] = "ActiveState=active\n"
	if state := s.status(spec); !state.Deleting {
		t.Errorf("a command of root: %+v", state)
	}
}

func TestInterruptedDeletionNeedsNoSecondBackup(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	s.fail["/usr/sbin/userdel"] = "no"
	if err := s.delete(spec); err == nil {
		t.Fatal("no error")
	}
	delete(s.fail, "/usr/sbin/userdel")
	s.fail["--reason=deletion"] = "half of the site is gone"
	if err := s.delete(spec); err != nil {
		t.Error(err)
	}
}

// nginx refuses to let the site go, so it works on, maybe for days.
func TestDeletionThatChangedNothingNeedsAnotherBackup(t *testing.T) {
	s, _, _ := backupServer(t)
	spec := phpSite(t, "a.test")
	s.fail["nginx -t"] = "broken by root"
	if err := s.delete(spec); err == nil {
		t.Fatal("no error")
	}
	delete(s.fail, "nginx -t")
	s.reset()
	if err := s.delete(spec); err != nil {
		t.Fatal(err)
	}
	if lines := s.lines(); !strings.Contains(lines[0], "--reason=deletion") {
		t.Errorf("no backup of what was added since: %q", lines)
	}
}

func TestDeletionWithoutBackupsIsRefused(t *testing.T) {
	s := newServer(t)
	if err := s.remove(localKeyPath); err != nil {
		t.Fatal(err)
	}
	spec := staticSite(t, "a.test")
	s.apply(spec)
	err := s.delete(spec)
	wantErr(t, err, rpc.CodeConflict)
	if err == nil || !strings.Contains(err.Error(), "simple-panel setup") {
		t.Errorf("error = %v", err)
	}
}

func TestSiteList(t *testing.T) {
	s, _, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	s.apply(staticSite(t, "c.test"))
	if err := s.mark("c.test", markDelete); err != nil {
		t.Fatal(err)
	}
	list, err := s.listSites(t.Context(), api.SiteListQuery{Except: []ident.Domain{domain(t, "b.test")}}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Sites) != 1 || list.Sites[0].Spec.Domain.String() != "a.test" {
		t.Errorf("sites = %+v", list.Sites)
	}
	if len(list.Unsettled) != 1 || list.Unsettled[0].String() != "c.test" {
		t.Errorf("unsettled = %+v", list.Unsettled)
	}
	s.begin(domain(t, "c.test")) // it is being deleted
	if list, err := s.listSites(t.Context(), api.SiteListQuery{}, quiet); err != nil || len(list.Sites) != 2 || len(list.Unsettled) != 0 {
		t.Errorf("while a site changes: %+v, %v", list, err)
	}
}

func TestRecoveryKeyAsTyped(t *testing.T) {
	const key = "ABCDE-FGHIJ-KLMNO-PQRST-UVWXY-Z2345-67ABC-DEFGH"
	for typed, want := range map[string]string{
		key:                               key,
		" " + strings.ToLower(key):        key,
		strings.ReplaceAll(key, "-", " "): key,
		strings.ReplaceAll(key, "-", ""):  key,
		"my own password":                 "my own password", // of a repository from elsewhere
	} {
		if got := NormalizeRecoveryKey(typed); got != want {
			t.Errorf("%q = %q", typed, got)
		}
	}
	if got := newRecoveryKey(); NormalizeRecoveryKey(got) != got || len(got) != len(key) {
		t.Errorf("new key %q", got)
	}
}

func TestUnlockOnlyTouchesOwnLocks(t *testing.T) {
	s, _, _ := backupServer(t)
	remote := s.remote(t)
	s.reset()
	s.backUp(t)
	for _, line := range s.lines() {
		if strings.Contains(line, remote) && strings.Contains(line, "--remove-all") {
			t.Errorf("locks of others were removed: %s", line)
		}
	}
}
