package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// usageServer has the site a.test, and answers for the service that counts.
type usageServer struct {
	*server
	clock  time.Time
	counts int
	// says is what the service says about each directory, "done" by default at the end.
	files, end string
	during     func(context.Context)
	fails      error
}

func newUsageServer(t *testing.T, sites ...string) *usageServer {
	t.Helper()
	u := &usageServer{server: newServer(t), clock: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), files: "5000 7 0", end: "done"}
	u.now = func() time.Time { return u.clock }
	u.space = func(string) (uint64, uint64, error) { return 1 << 30, 1 << 40, nil }
	for _, site := range append([]string{"a.test"}, sites...) {
		u.apply(phpSite(t, site))
	}
	if err := os.MkdirAll(u.at("/proc/1/root/var/tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	u.reset()
	u.run = u
	old := usageWatch
	usageWatch = 5 * time.Millisecond
	t.Cleanup(func() { usageWatch = old })
	return u
}

func (u *usageServer) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if c.Path != systemdRun {
		return u.server.Run(ctx, c)
	}
	if _, err := u.Fake.Run(ctx, c); err != nil {
		return sysrun.Result{}, err
	}
	u.counts++
	if u.during != nil {
		u.during(ctx)
	}
	if ctx.Err() != nil {
		return sysrun.Result{}, ctx.Err()
	}
	if u.fails != nil {
		return sysrun.Result{}, u.fails
	}
	var out strings.Builder
	at := slices.Index(c.Args, usageSandbox)
	for _, name := range c.Args[at+3:] {
		says := "100 1 0"
		if name == api.UseFiles {
			says = u.files
		}
		fmt.Fprintf(&out, "%s %s\n", name, says)
	}
	return sysrun.Result{Stdout: out.String() + u.end + "\n"}, nil
}

func (u *usageServer) site(name string) api.SiteUse {
	u.t.Helper()
	usage, err := u.diskUsage(u.t.Context(), api.DiskUsageQuery{}, nil)
	if err != nil {
		u.t.Fatal(err)
	}
	for _, site := range usage.Sites {
		if site.Domain.String() == name {
			return site
		}
	}
	u.t.Fatalf("%s is missing in %+v", name, usage)
	return api.SiteUse{}
}

func (u *usageServer) count() {
	u.t.Helper()
	if err := u.countSites(u.t.Context()); err != nil {
		u.t.Fatal(err)
	}
}

func TestASiteIsCounted(t *testing.T) {
	u := newUsageServer(t)
	user := phpSite(t, "a.test").User.String()
	if site := u.site("a.test"); site.Last != nil || site.Failed != "" {
		t.Errorf("before the first count: %+v", site)
	}
	u.write(redisDataDir+"/"+user+"-cache/dump.rdb", "x")
	u.private("/var/tmp", "sp-fpm-"+user+".service")
	u.private("/var/tmp", "sp-fpm-sp_b_test_012345.service")
	u.private("/tmp", "sp-cron-"+user+"-7.service")
	u.write(siteLogDir+"/a.test/php.log", strings.Repeat("x", 9000))
	u.write(databasesPath, `{"Databases": {"shop": {"ID": "id-shop", "Site": "a.test", "User": "shop", "Complete": true}, "gone": {"ID": "id-gone", "Site": "a.test", "User": "gone", "Complete": true}, "other": {"ID": "id-other", "Site": "b.test", "User": "other", "Complete": true}}}`)
	u.write(mariadbDir+"/shop/a.ibd", strings.Repeat("x", 20000))
	u.write(mariadbDir+"/other/a.ibd", strings.Repeat("x", 20000))

	u.count()
	last := u.site("a.test").Last
	if last == nil {
		t.Fatal("nothing was counted")
	}
	if last.Files != (api.Amount{Bytes: 5000, Files: 7}) || last.Redis != (api.Amount{Bytes: 100, Files: 1}) || last.Temporary != (api.Amount{Bytes: 200, Files: 2}) || !last.Time.Equal(u.clock) {
		t.Errorf("%+v", last)
	}
	if last.Logs.Bytes < 9000 || !slices.Equal(last.Unknown, []string{api.UseDatabases}) || !last.AtLeast() {
		t.Errorf("without the directory of MariaDB: %+v", last)
	}
	args := strings.Join(u.Calls()[len(u.Calls())-1].Args, "\n") + "\n"
	uid := fmt.Sprint(u.uidOf(t, user))
	if strings.Count(args, "\n"+"--property=User="+uid+"\n") != 1 {
		t.Errorf("not as the user %s of the site:\n%s", uid, args)
	}
	golden(t, "usage.args", []byte(strings.NewReplacer("="+uid+"\n", "=UID\n").Replace(args)))

	u.write(mariadbDir+"/mysql/db.frm", "x")
	u.clock = u.clock.Add(usageEvery)
	if err := os.Rename(u.at("/proc/1/root/var/tmp"), u.at("/away")); err != nil {
		t.Fatal(err)
	}
	u.tried = map[ident.Domain]attempt{}
	if u.count(); !slices.Equal(u.site("a.test").Last.Unknown, []string{api.UseTemporary}) {
		t.Errorf("temporary files that nobody can see: %+v", u.site("a.test").Last)
	}
	if err := os.Rename(u.at("/away"), u.at("/proc/1/root/var/tmp")); err != nil {
		t.Fatal(err)
	}
	u.clock = u.clock.Add(usageEvery)
	u.tried = map[ident.Domain]attempt{}
	u.count()
	last = u.site("a.test").Last
	if len(last.Databases) != 2 || last.Databases[1].Name.String() != "shop" || last.Databases[1].Bytes < 20000 || last.Databases[0].Bytes != 0 || last.AtLeast() {
		t.Errorf("%+v", last)
	}
	if total := last.Total(); total.Bytes != 5300+last.Logs.Bytes+last.Databases[1].Bytes {
		t.Errorf("total %+v of %+v", total, last)
	}
}

const bootOfTest = "0123456789abcdef0123456789abcdef"

// private makes a directory for the temporary files of a unit as systemd does, and returns its path.
func (u *usageServer) private(in, unit string) string {
	u.t.Helper()
	dir := hostRoot + in + "/systemd-private-" + bootOfTest + "-" + unit + "-AbCdEf"
	u.write(dir+"/tmp/x", "x")
	for path, mode := range map[string]fs.FileMode{dir: 0o700, dir + "/tmp": fs.ModeSticky | 0o777} {
		if err := errors.Join(os.Chown(u.at(path), -1, os.Getgid()), os.Chmod(u.at(path), mode)); err != nil {
			u.t.Fatal(err)
		}
	}
	return dir
}

// Every account of the server can make names in /var/tmp, and root mounts what the agent finds there.
func TestOnlyTemporaryDirectoriesOfSystemdCount(t *testing.T) {
	u := newUsageServer(t)
	user := phpSite(t, "a.test").User.String()
	var want []string
	for _, unit := range []string{"sp-fpm-" + user + ".service", "sp-cron-" + user + "-7.service", "sp-cron-" + user + "-7@1.service", "sp-program-" + user + "-queue.service", "sp-redis-" + user + "-main.service"} {
		want = append(want, filepath.Base(u.private("/var/tmp", unit))+"/tmp")
	}
	slices.Sort(want)
	// These are of others, or of services that do not run as the site, and nobody has to hear about them.
	for _, unit := range []string{"sp-fpm-" + user + "0.service", "sp-fpm-sp_b_test_012345.service", "nginx.service"} {
		u.private("/var/tmp", unit)
	}
	odd := 0
	change := func(unit string, change func(dir string) error) {
		odd++
		if err := change(u.at(u.private("/var/tmp", unit))); err != nil {
			t.Fatal(err)
		}
	}
	nothing := func(string) error { return nil }
	change("sp-x-"+user+".a /tmp", nothing)
	change("sp-fpm-"+user+".service:/", nothing)
	change("sp-status-"+user+"@1.service", nothing)
	change("sp-fpm-"+user+".other", func(dir string) error { return os.Chmod(dir, 0o755) })
	change("sp-fpm-"+user+".link", func(dir string) error {
		return errors.Join(os.RemoveAll(dir+"/tmp"), os.Symlink("/etc", dir+"/tmp"))
	})
	change("sp-fpm-"+user+".file", func(dir string) error { return errors.Join(os.RemoveAll(dir), os.Symlink("/etc", dir)) })
	got, others, err := u.privateDirs(t.Context(), hostRoot+"/var/tmp", user)
	if err != nil || !slices.Equal(got, want) || others != odd {
		t.Errorf("%q and %d others, want %q and %d; %v", got, others, want, odd, err)
	}
	// What belongs to somebody else.
	u.owner = func(int, int) (int, int) { return os.Getuid() + 1, os.Getgid() }
	if got, _, err := u.privateDirs(t.Context(), hostRoot+"/var/tmp", user); err != nil || len(got) > 0 {
		t.Errorf("those of another account: %q, %v", got, err)
	}
	u.owner = func(int, int) (int, int) { return os.Getuid(), os.Getgid() }
	u.count()
	if last := u.site("a.test").Last; last == nil || last.Unseen != int64(odd) || last.Temporary.Files != int64(len(want)) {
		t.Errorf("%+v", last)
	}

	// More than there can be are not forgotten.
	for i := range maxOfPart {
		u.private("/var/tmp", fmt.Sprintf("sp-cron-%s-%d.service", user, 100+i))
	}
	u.clock, u.tried = u.clock.Add(usageEvery), map[ident.Domain]attempt{}
	u.count()
	if last := u.site("a.test").Last; last.Temporary.Files != maxOfPart || last.Unseen != int64(odd+len(want)) {
		t.Errorf("%+v", last)
	}
}

// Everybody can fill /var/tmp, and a site makes as many tables as it likes. Root looks at so many names and no more, and
// what it has not seen is not known.
func TestRootReadsNoMoreThanItsLimit(t *testing.T) {
	u := newUsageServer(t)
	user := phpSite(t, "a.test").User.String()
	u.private("/var/tmp", "sp-fpm-"+user+".service")
	u.write(siteLogDir+"/a.test/access.log", "x")
	u.write(databasesPath, `{"Databases": {"shop": {"ID": "id-shop", "Site": "a.test", "User": "shop", "Complete": true}}}`)
	for _, path := range []string{"/mysql/db.frm", "/shop/a.ibd", "/shop/b.ibd"} {
		u.write(mariadbDir+path, "x")
	}
	oldNames, oldDatabases := maxNames, maxDatabases
	t.Cleanup(func() { maxNames, maxDatabases = oldNames, oldDatabases })
	again := func() *api.SiteCount {
		t.Helper()
		u.clock, u.tried = u.clock.Add(usageEvery), map[ident.Domain]attempt{}
		u.count()
		site := u.site("a.test")
		if site.Failed != "" || site.Last == nil || !site.Last.Time.Equal(u.clock) {
			t.Fatalf("%+v", site)
		}
		return site.Last
	}
	const names = 1200 // more than are read at once
	maxNames = names
	for i := range names - 1 {
		u.write(fmt.Sprintf(hostRoot+"/var/tmp/%0200d", i), "")
	}
	if last := again(); last.AtLeast() || last.Temporary.Files != 1 {
		t.Errorf("as many as there may be: %+v", last)
	}
	u.write(hostRoot+"/var/tmp/one-more", "")
	if last := again(); !slices.Equal(last.Unknown, []string{api.UseTemporary}) || last.Temporary != (api.Amount{}) || last.Files.Files == 0 || last.Logs.Files == 0 {
		t.Errorf("one more: %+v", last)
	}
	// Those in /tmp are temporary files as well, and it is said once.
	for i := range names + 1 {
		u.write(fmt.Sprintf(hostRoot+"/tmp/%d", i), "")
	}
	if last := again(); !slices.Equal(last.Unknown, []string{api.UseTemporary}) {
		t.Errorf("both directories: %+v", last)
	}
	if err := os.Remove(u.at(hostRoot + "/var/tmp/one-more")); err != nil {
		t.Fatal(err)
	}
	if last := again(); !slices.Equal(last.Unknown, []string{api.UseTemporary}) || last.Temporary.Files != 1 {
		t.Errorf("only /tmp: %+v", last)
	}
	u.write(hostRoot+"/var/tmp/one-more", "")
	seen := 0
	if err := u.eachName(t.Context(), hostRoot+"/var/tmp", func(string) error { seen++; return nil }); err == nil || seen != names {
		t.Errorf("%d names, %v", seen, err)
	}

	// It ends at once if something else needs the site, and with the first error.
	ctx, cancel := context.WithCancel(t.Context())
	seen = 0
	if err := u.eachName(ctx, hostRoot+"/var/tmp", func(string) error { seen++; cancel(); return nil }); !errors.Is(err, context.Canceled) || seen != 1 {
		t.Errorf("%d names after the end, %v", seen, err)
	}
	seen = 0
	if err := u.eachName(t.Context(), hostRoot+"/var/tmp", func(string) error { seen++; return fs.ErrPermission }); !errors.Is(err, fs.ErrPermission) || seen != 1 {
		t.Errorf("%d names after an error, %v", seen, err)
	}

	// Databases: too many files of one, and too many of them.
	if err := errors.Join(os.RemoveAll(u.at(hostRoot+"/var/tmp")), os.RemoveAll(u.at(hostRoot+"/tmp"))); err != nil {
		t.Fatal(err)
	}
	u.private("/var/tmp", "sp-fpm-"+user+".service")
	if last := again(); last.AtLeast() || len(last.Databases) == 0 {
		t.Fatalf("all is well again: %+v", last)
	}
	maxDatabases = 0
	if last := again(); !slices.Equal(last.Unknown, []string{api.UseDatabases}) || last.Databases != nil || last.Logs.Files == 0 {
		t.Errorf("too many databases: %+v", last)
	}
	maxDatabases = oldDatabases
	maxNames = 1
	if last := again(); !slices.Contains(last.Unknown, api.UseDatabases) {
		t.Errorf("too many files in one: %+v", last)
	}
}

// Whoever makes many directories that look like those of a site must not fill the log as well.
func TestManyOddDirectoriesAreOneLine(t *testing.T) {
	u := newUsageServer(t)
	user := phpSite(t, "a.test").User.String()
	for i := range 40 {
		u.write(fmt.Sprintf(hostRoot+"/var/tmp/systemd-private-%d-sp-fpm-%s.service", i, user), "")
	}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	_, odd, err := u.privateDirs(t.Context(), hostRoot+"/var/tmp", user)
	slog.SetDefault(old)
	if err != nil || odd != 40 || strings.Count(log.String(), "\n") != 1 || !strings.Contains(log.String(), "number=40") {
		t.Errorf("%d, %v, %s", odd, err, log.String())
	}
}

func TestCountInRefusesOddPaths(t *testing.T) {
	u := newUsageServer(t)
	for _, path := range []string{"/var/tmp/a b", "/var/tmp/a:b", `/var/tmp/a\x20`, `/var/tmp/"a"`, "/var/tmp/%h", "var/tmp", "/var//tmp", "/var/tmp\n", ""} {
		if _, err := u.countIn(t.Context(), 1000, map[string]countedDir{api.UseFiles: {path, webDir}}); err == nil || u.counts > 0 {
			t.Errorf("%q was mounted: %v", path, err)
		}
	}
	if _, err := u.countIn(t.Context(), 1000, map[string]countedDir{api.UseFiles: {"/var/www/xn--a.test", webDir}}); err != nil {
		t.Error(err)
	}
}

// Each part is compared with its own disk. One that cannot be true takes nothing from the others.
func TestAPartOnALargerDisk(t *testing.T) {
	u := newUsageServer(t)
	user := phpSite(t, "a.test").User.String()
	u.write(redisDataDir+"/"+user+"-main/dump.rdb", "x")
	u.space = func(path string) (uint64, uint64, error) {
		if strings.HasSuffix(path, redisDataDir) {
			return 0, 50, nil
		}
		return 0, 1 << 40, nil
	}
	u.count()
	if site := u.site("a.test"); site.Failed != "" || site.Last.Files.Bytes != 5000 || site.Last.Redis.Bytes != 0 || !slices.Equal(site.Last.Unknown, []string{api.UseRedis}) || !site.AtLeast() {
		t.Errorf("%+v, %+v", site, site.Last)
	}
	u.space = func(path string) (uint64, uint64, error) {
		if strings.HasSuffix(path, webDir) {
			return 0, 2000, nil
		}
		return 0, 1 << 40, nil
	}
	u.clock, u.tried = u.clock.Add(usageEvery), map[ident.Domain]attempt{}
	u.count()
	if site := u.site("a.test"); site.Failed != "" || site.Last.Redis.Bytes != 100 || !slices.Equal(site.Last.Unknown, []string{api.UseFiles}) {
		t.Errorf("%+v, %+v", site, site.Last)
	}
}

func TestFlatSizeOpensNothing(t *testing.T) {
	u := newUsageServer(t)
	u.write("/var/log/x/closed", strings.Repeat("x", 9000))
	u.write("/var/log/x/deeper/large", strings.Repeat("x", 90000))
	if err := errors.Join(os.Chmod(u.at("/var/log/x/closed"), 0), os.Symlink("/dev/zero", u.at("/var/log/x/link"))); err != nil {
		t.Fatal(err)
	}
	got, err := u.flatSize(t.Context(), "/var/log/x")
	if err != nil || got.Files != 3 || got.Bytes < 9000 || got.Bytes > 50000 {
		t.Errorf("%+v, %v", got, err)
	}
	if _, err := u.flatSize(t.Context(), "/var/log/x/link"); err == nil {
		t.Error("a link in the place of the directory")
	}
	old := flatLimit
	flatLimit = 0
	_, err = u.flatSize(t.Context(), "/var/log/x")
	if flatLimit = old; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("without time: %v", err)
	}
	if got, err := u.flatSize(t.Context(), "/var/log/none"); err != nil || got != (api.Amount{}) {
		t.Errorf("nothing: %+v, %v", got, err)
	}
}

func (s *server) uidOf(t *testing.T, user string) int {
	t.Helper()
	accts, err := s.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	return accts.Users[user].UID
}

// A count never gets in the way of a backup, a restore or a deletion, and records nothing next to one.
func TestACountGivesWay(t *testing.T) {
	u := newUsageServer(t)
	hold := func() func() {
		release, err := u.acquire(t.Context(), siteLock(domain(t, "a.test")))
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	release := hold()
	u.count()
	if u.counts != 0 {
		t.Error("a site was counted during its backup")
	}
	release()

	u.during = func(ctx context.Context) {
		release = hold()
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
			t.Error("the count goes on")
		}
	}
	u.count()
	release()
	if site := u.site("a.test"); u.counts != 1 || site.Last != nil || site.Failed != "" {
		t.Errorf("after %d counts next to a backup: %+v", u.counts, site)
	}
	// It is tried again after a pause.
	u.during, u.tried = nil, map[ident.Domain]attempt{}
	u.count()
	if u.site("a.test").Last == nil {
		t.Error("it was not counted afterwards")
	}
}

func TestAFailedCount(t *testing.T) {
	u := newUsageServer(t)
	u.count()
	first := u.site("a.test").Last
	next := func(after time.Duration) {
		u.clock = u.clock.Add(after)
		u.tried = map[ident.Domain]attempt{}
		u.count()
	}
	u.fails = &sysrun.ExitError{Cmd: systemdRun, Code: 1, Stderr: "no memory"}
	next(usageEvery)
	site := u.site("a.test")
	if site.Last == nil || !site.Last.Time.Equal(first.Time) || !strings.Contains(site.Failed, "no memory") || !site.Tried.Equal(u.clock) {
		t.Errorf("the last number with the reason is missing: %+v", site)
	}
	if !slices.ContainsFunc(u.lines(), func(line string) bool { return line == systemctl+" stop "+usageUnit }) {
		t.Error("the service was not stopped")
	}
	next(usageLook)
	if u.counts != 2 {
		t.Error("it was tried again at once")
	}
	u.fails = nil
	for _, says := range []string{"5000 7", "-5 7 0", "5000 7 x", "0 0 1", "-"} {
		u.files = says
		next(usageSoon)
		if site := u.site("a.test"); site.Failed == "" || !site.Last.Time.Equal(first.Time) {
			t.Errorf("%q was believed: %+v", says, site)
		}
	}
	u.files, u.end = "6000 7 2", "late"
	next(usageSoon)
	if site := u.site("a.test"); site.Failed != "" || site.Last.Files.Bytes != 6000 || !site.Last.Late || site.Last.Unseen != 2 || !site.Last.AtLeast() {
		t.Errorf("%+v", site)
	}

	// Nothing can be recorded: that must not make it count all the time.
	counts := u.counts
	u.Agent.write = func(string, []byte, fs.FileMode, int, int) error { return errors.New("no space left on device") }
	u.clock = u.clock.Add(usageEvery)
	u.tried = map[ident.Domain]attempt{}
	u.count()
	u.count()
	if u.counts != counts+1 {
		t.Errorf("%d counts on a full disk", u.counts-counts)
	}
}

func TestWhenASiteIsDue(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	counted := func(ago time.Duration) *usageRecord {
		return &usageRecord{Counts: []api.SiteCount{{Time: now.Add(-ago)}}}
	}
	ended := func(ago time.Duration) attempt { return attempt{ended: time.Now().Add(-ago)} }
	for name, tt := range map[string]struct {
		r    *usageRecord
		t    attempt
		rest time.Duration
		want bool
	}{
		"a new site":                        {&usageRecord{}, attempt{}, usageEvery, true},
		"too early":                         {counted(5 * time.Hour), attempt{}, usageEvery, false},
		"long enough":                       {counted(6 * time.Hour), attempt{}, usageEvery, true},
		"a large one":                       {counted(40 * time.Hour), attempt{}, 50 * time.Hour, false},
		"a clock that was ahead":            {counted(-time.Hour), attempt{}, usageEvery, true},
		"nothing recorded, but tried":       {&usageRecord{}, ended(time.Hour), usageEvery, false},
		"tried, and the clock has jumped":   {counted(-time.Hour), ended(time.Hour), usageEvery, false},
		"tried long ago":                    {counted(6 * time.Hour), ended(6 * time.Hour), usageEvery, true},
		"failed before the agent restarted": {&usageRecord{Failed: "x", Tried: now.Add(-usageSoon / 2)}, attempt{}, usageEvery, false},
		"the same, an hour ago":             {&usageRecord{Failed: "x", Tried: now.Add(-usageSoon)}, attempt{}, usageEvery, true},
	} {
		if got := tt.r.due(tt.t, tt.rest, now); got != tt.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// Whatever the sites are like, all of them together never take more than their part of the time.
func TestAllSitesShareTheirPartOfTheTime(t *testing.T) {
	sites := func(took ...time.Duration) map[ident.Domain]load {
		loads := map[ident.Domain]load{}
		for i, d := range took {
			loads[domain(t, fmt.Sprintf("s%03d.test", i))] = load{d, usageEvery}
		}
		return loads
	}
	hundred := func(d time.Duration, more ...time.Duration) map[ident.Domain]load {
		return sites(append(slices.Repeat([]time.Duration{d}, 100), more...)...)
	}
	for name, tt := range map[string]struct {
		loads       map[ident.Domain]load
		first, last time.Duration
	}{
		"none":                          {sites(), 0, 0},
		"one small":                     {sites(time.Second), usageEvery, usageEvery},
		"one large":                     {sites(30 * time.Minute), 10 * time.Hour, 10 * time.Hour},
		"never counted":                 {sites(0, 0), usageEvery, usageEvery},
		"a hundred small":               {hundred(time.Second), usageEvery, usageEvery},
		"a hundred of 216 s":            {hundred(216 * time.Second), 120 * time.Hour, 120 * time.Hour},
		"small ones do not wait for it": {hundred(time.Second, 30*time.Minute), usageEvery, 11 * time.Hour},
		"two large ones share":          {sites(30*time.Minute, 30*time.Minute), 20 * time.Hour, 20 * time.Hour},
	} {
		rest := share(tt.loads, usageShare)
		all, first, last := 0.0, time.Duration(0), time.Duration(0)
		for i, d := range slices.SortedFunc(maps.Keys(rest), func(a, b ident.Domain) int { return strings.Compare(a.String(), b.String()) }) {
			all += float64(tt.loads[d].took) / float64(rest[d])
			if last = rest[d]; i == 0 {
				first = last
			}
		}
		if len(rest) != len(tt.loads) || all > usageShare*1.0001 || first.Round(time.Hour) != tt.first || last.Round(time.Hour) != tt.last {
			t.Errorf("%s: %.4f of the time, the first every %s and the last every %s", name, all, first, last)
		}
	}
}

// A site that is disturbed each time, or fails, is tried after longer and longer pauses.
func TestPausesGrow(t *testing.T) {
	r := &usageRecord{}
	for row, want := range []time.Duration{usageEvery, usagePause, 2 * usagePause, 4 * usagePause, 8 * usagePause, 16 * usagePause, 32 * usagePause, usageEvery, usageEvery} {
		if l := loadOf(r, attempt{row: row, pause: usagePause, took: time.Second}, usageEvery); l.every != want || l.took != time.Second {
			t.Errorf("after %d: %+v, want %s", row, l, want)
		}
	}
	if l := loadOf(r, attempt{row: 500, pause: usagePause}, usageHurry); l.every != usageEvery {
		t.Errorf("after many: %+v", l)
	}
	r.Counts = []api.SiteCount{{Took: time.Hour}}
	for took, want := range map[time.Duration]time.Duration{time.Second: time.Hour, 2 * time.Hour: 2 * time.Hour} {
		if l := loadOf(r, attempt{took: took}, usageEvery); l.took != want {
			t.Errorf("the longer one counts: %+v, want %s", l, want)
		}
	}

	u := newUsageServer(t)
	a := domain(t, "a.test")
	u.during = func(ctx context.Context) {
		release, err := u.acquire(t.Context(), siteLock(a))
		if err != nil {
			t.Error(err)
			return
		}
		<-ctx.Done()
		release()
	}
	for want := 1; want <= 2; want++ {
		u.count()
		if tried := u.tried[a]; u.counts != want || tried.row != want || tried.pause != usagePause || tried.ended.IsZero() {
			t.Errorf("after %d counts: %+v", u.counts, tried)
		}
		u.count() // not at once
		tried := u.tried[a]
		tried.ended = tried.ended.Add(-usageEvery)
		u.tried[a] = tried
	}
	u.during, u.fails = nil, errors.New("no")
	u.count()
	if tried := u.tried[a]; tried.row != 3 || tried.pause != usageSoon {
		t.Errorf("after a failure: %+v", tried)
	}
	u.fails = nil
	u.tried = map[ident.Domain]attempt{a: {row: 3, pause: usageSoon, seen: u.clock, uid: u.uidOf(t, phpSite(t, "a.test").User.String())}}
	u.clock = u.clock.Add(usageSoon)
	u.count()
	if tried := u.tried[a]; tried.row != 0 || u.site("a.test").Last == nil {
		t.Errorf("after a success: %+v", tried)
	}
}

func TestTheOneThatWaitsTheLongestComesFirst(t *testing.T) {
	u := newUsageServer(t, "b.test", "c.test")
	for i, name := range []string{"b.test", "c.test", "a.test"} { // in this order
		if err := u.CountSite(t.Context(), domain(t, name)); err != nil {
			t.Fatal(err)
		}
		u.clock = u.clock.Add(time.Duration(i+1) * time.Minute)
	}
	u.reset()
	u.run = u
	u.clock = u.clock.Add(usageEvery)
	u.count()
	var order []string
	for _, c := range u.Calls() {
		for _, arg := range c.Args {
			if site, ok := strings.CutSuffix(arg, ":"+usageSandbox+"/files"); ok {
				order = append(order, filepath.Base(site))
			}
		}
	}
	if !slices.Equal(order, []string{"b.test", "c.test", "a.test"}) {
		t.Errorf("%q", order)
	}
}

// A count that should have come long ago is said, also if nobody has ever counted the site.
func TestAnOverdueCount(t *testing.T) {
	u := newUsageServer(t, "b.test")
	release, err := u.acquire(t.Context(), siteLock(domain(t, "a.test")))
	if err != nil {
		t.Fatal(err)
	}
	u.count()
	overdue := func() [2]bool { return [2]bool{u.site("a.test").Overdue, u.site("b.test").Overdue} }
	u.clock = u.clock.Add(usageLate)
	if got := overdue(); got != [2]bool{} {
		t.Errorf("too early: %v", got)
	}
	u.clock = u.clock.Add(time.Minute)
	if got := overdue(); got != [2]bool{true, false} {
		t.Errorf("a.test was never counted: %v", got)
	}
	u.clock = u.clock.Add(usageEvery)
	if got := overdue(); got != [2]bool{true, true} {
		t.Errorf("nobody has counted since: %v", got)
	}
	release()
	u.tried = map[ident.Domain]attempt{}
	u.count()
	if got := overdue(); got != [2]bool{} {
		t.Errorf("after a count: %v", got)
	}
}

// The site of that name was deleted and created again while it was counted.
func TestACountOfAnEarlierSiteIsForgotten(t *testing.T) {
	u := newUsageServer(t)
	accts, err := u.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	u.during = func(context.Context) {
		if u.counts > 1 {
			return
		}
		user := phpSite(t, "a.test").User.String()
		acct := accts.Users[user]
		acct.UID++
		accts.Users[user] = acct
		if err := u.saveAccounts(accts); err != nil {
			t.Error(err)
		}
	}
	u.count()
	// The new one is counted right after that, with a number of its own.
	if tried := u.tried[domain(t, "a.test")]; u.counts != 2 || tried.uid != u.uidOf(t, phpSite(t, "a.test").User.String()) || tried.row != 0 || len(u.record("a.test").Counts) != 1 {
		t.Errorf("%d counts, %+v, %+v", u.counts, tried, u.site("a.test"))
	}
}

func (u *usageServer) record(name string) *usageRecord {
	u.t.Helper()
	r, err := u.loadUsage(domain(u.t, name))
	if err != nil {
		u.t.Fatal(err)
	}
	return r
}

// A small site is counted again in a long round, as soon as it is due.
func TestALongRoundKeepsNoSmallSiteWaiting(t *testing.T) {
	u := newUsageServer(t, "b.test", "c.test")
	u.during = func(context.Context) { // each count takes long enough for the next one of a.test
		u.clock = u.clock.Add(usageEvery / 2)
		a := domain(t, "a.test")
		if tried := u.tried[a]; !tried.ended.IsZero() {
			tried.ended = tried.ended.Add(-usageEvery / 2)
			u.tried[a] = tried
		}
		if u.counts == 6 {
			u.during = func(context.Context) {}
		}
	}
	u.count()
	if n := len(u.record("a.test").Counts); n < 2 {
		t.Errorf("a.test was counted %d times in %d counts", n, u.counts)
	}
}

func TestCountsAreKeptForAMonth(t *testing.T) {
	r, now := &usageRecord{}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for range 24 * 60 {
		now = now.Add(time.Hour)
		r.keep(api.SiteCount{Time: now})
	}
	if n := len(r.Counts); n < 40 || n > 46 || !r.last().Time.Equal(now) {
		t.Errorf("%d counts, the last at %s", n, r.last().Time)
	}
	for _, age := range []time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour, 72 * time.Hour, 29 * 24 * time.Hour} {
		if !slices.ContainsFunc(r.Counts, func(c api.SiteCount) bool { a := now.Sub(c.Time); return a >= age && a <= 2*age }) {
			t.Errorf("none from about %s ago: %v", age, r.Counts)
		}
	}
	// The last one is always there, also with a third one on the same day, and before one that is much later.
	r = &usageRecord{}
	for _, ago := range []int{200, 48, 30, 29, 28} { // the hours of three days, of which each keeps its first one
		r.keep(api.SiteCount{Time: now.Add(-time.Duration(ago) * time.Hour)})
		if n := len(r.Counts); ago < 200 && (n < 2 || r.Counts[n-1].Time.Sub(r.Counts[n-2].Time) > 152*time.Hour) {
			t.Errorf("%d hours ago: %v", ago, r.Counts)
		}
	}
	r.keep(api.SiteCount{Time: now})
	if n := len(r.Counts); !r.Counts[n-2].Time.Equal(now.Add(-28 * time.Hour)) {
		t.Errorf("the one before is gone: %v", r.Counts)
	}
	r.keep(api.SiteCount{Time: now.Add(90 * 24 * time.Hour)})
	if len(r.Counts) != 2 || !r.Counts[0].Time.Equal(now) {
		t.Errorf("after 90 days: %v", r.Counts)
	}
	r.keep(api.SiteCount{Time: now.Add(-24 * time.Hour)})
	for _, c := range r.Counts {
		if c.Time.After(now.Add(-24 * time.Hour)) {
			t.Error("one from the future stays")
		}
	}
}

// What share says holds for real: with recorded counts, after one that was never recorded, and with the length that a
// count really had.
func TestTheLimitOfTimeHolds(t *testing.T) {
	u := newUsageServer(t, "b.test")
	a, b := domain(t, "a.test"), domain(t, "b.test")
	for _, d := range []ident.Domain{a, b} {
		if err := errors.Join(os.MkdirAll(u.at(usageDir), 0o700), u.writeJSON(usagePath(d), usageRecord{Counts: []api.SiteCount{{Time: u.clock, Took: 30 * time.Minute}}})); err != nil {
			t.Fatal(err)
		}
	}
	begin := u.clock
	for want, after := range []time.Duration{0: 19 * time.Hour, 2: 20 * time.Hour} { // each has half of 5 %
		if after == 0 {
			continue
		}
		u.clock, u.counts, u.tried = begin.Add(after), 0, map[ident.Domain]attempt{}
		if u.count(); u.counts != want {
			t.Errorf("%d counts after %s, want %d", u.counts, after, want)
		}
	}

	// A count that takes long and fails is remembered with its length.
	u.tried, u.fails = map[ident.Domain]attempt{}, errors.New("no")
	u.during = func(context.Context) { time.Sleep(30 * time.Millisecond) }
	u.clock = u.clock.Add(1000 * time.Hour)
	u.count()
	if tried := u.tried[a]; tried.took < 30*time.Millisecond || tried.row != 1 {
		t.Errorf("%+v", tried)
	}
	u.fails, u.tried = nil, map[ident.Domain]attempt{}
	u.clock = u.clock.Add(1000 * time.Hour)
	u.count()
	if last := u.site("a.test").Last; last.Took < 30*time.Millisecond || last.Took > time.Minute {
		t.Errorf("it took %s", last.Took)
	}
}

// While many sites are counted, one that is added has its turn next, and one that was created again begins anew.
func TestANewSiteDoesNotWaitForAllOthers(t *testing.T) {
	u := newUsageServer(t, "b.test", "c.test")
	u.count()
	u.clock, u.tried = u.clock.Add(usageEvery), map[ident.Domain]attempt{}
	u.reset()
	u.run = u
	added := false
	u.during = func(context.Context) {
		if !added {
			added = true
			run := u.run
			u.run = u.server
			u.apply(phpSite(t, "z.test"))
			u.run = run
		}
	}
	u.count()
	var order []string
	for _, c := range u.Calls() {
		for _, arg := range c.Args {
			if site, ok := strings.CutSuffix(arg, ":"+usageSandbox+"/files"); ok {
				order = append(order, filepath.Base(site))
			}
		}
	}
	if !slices.Equal(order, []string{"a.test", "z.test", "b.test", "c.test"}) {
		t.Errorf("%q", order)
	}

	a := domain(t, "a.test")
	u.tried[a] = attempt{seen: u.clock, uid: u.tried[a].uid + 1, ended: time.Now(), took: time.Hour, row: 5}
	if err := u.remove(usagePath(a)); err != nil {
		t.Fatal(err)
	}
	before := u.counts
	if u.count(); u.counts != before+1 || u.site("a.test").Last == nil || u.tried[a].took >= time.Hour {
		t.Errorf("%d counts of a site that was created again; %+v", u.counts-before, u.tried[a])
	}
}

// The next site with the same name begins without the past of this one.
func TestADeletedSiteLeavesNoCount(t *testing.T) {
	u := newUsageServer(t, "b.test")
	u.count()
	if err := u.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if ok, err := u.exists(usagePath(domain(t, "a.test"))); ok || err != nil {
		t.Errorf("the record is still there: %v", err)
	}
	// One that was left behind, for example by a power cut.
	u.write(usageDir+"/old.test.json", "{}")
	u.count()
	files, err := filepath.Glob(u.at(usageDir + "/*"))
	if err != nil || len(files) != 1 || filepath.Base(files[0]) != "b.test.json" {
		t.Errorf("%q, %v", files, err)
	}
	b := domain(t, "b.test")
	if usage, err := u.diskUsage(t.Context(), api.DiskUsageQuery{Site: &b}, nil); err != nil || len(usage.Sites) != 1 || usage.Sites[0].Domain != b || usage.Disks != nil {
		t.Errorf("about one site: %+v, %v", usage, err)
	}
	for path, mode := range map[string]fs.FileMode{usageDir: fs.ModeDir | 0o700, usagePath(domain(t, "b.test")): 0o600} {
		if info, err := os.Stat(u.at(path)); err != nil || info.Mode() != mode {
			t.Errorf("%s: %v, %v", path, info.Mode(), err)
		}
	}
	for _, record := range []string{"damaged", `{"Counts": [{"Files": {"Bytes": 5}, "Databases": [{"Bytes": 5}]}]}`, `{"Counts": [{"Files": {"Bytes": -5}}]}`} {
		u.write(usagePath(domain(t, "b.test")), record)
		if site := u.site("b.test"); site.Last != nil || site.Failed == "" || !site.AtLeast() {
			t.Errorf("a damaged record: %+v", site)
		}
	}
	u.tried = map[ident.Domain]attempt{}
	u.count()
	if site := u.site("b.test"); site.Last == nil || site.Failed != "" {
		t.Errorf("it does not begin anew: %+v", site)
	}
}
