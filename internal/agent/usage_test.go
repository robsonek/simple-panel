package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// usageServer has the site a.test, and answers for the service that counts.
type usageServer struct {
	*server
	clock  time.Time
	counts []string // the user of each
	files  int64    // that the service says, below 0 if the site has closed its directory
	part   bool     // it could not look at everything
	during func(context.Context)
	fails  error
}

func newUsageServer(t *testing.T, sites ...string) *usageServer {
	t.Helper()
	u := &usageServer{server: newServer(t), clock: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), files: 5000}
	u.now = func() time.Time { return u.clock }
	for _, site := range append([]string{"a.test"}, sites...) {
		u.apply(phpSite(t, site))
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
	u.counts = append(u.counts, c.Args[slices.IndexFunc(c.Args, func(arg string) bool { return strings.HasPrefix(arg, "--property=User=") })])
	if u.during != nil {
		u.during(ctx)
	}
	if err := errors.Join(ctx.Err(), u.fails); err != nil {
		return sysrun.Result{}, err
	}
	found := api.CountedUsage{Bytes: map[string]int64{}, AtLeast: u.part || u.files < 0}
	for _, name := range c.Args[slices.Index(c.Args, usageSandbox)+3:] {
		if found.Bytes[name] = 100; name == api.UseFiles {
			found.Bytes[name] = u.files
		}
	}
	if u.files < 0 {
		delete(found.Bytes, api.UseFiles)
	}
	out, err := json.Marshal(found)
	return sysrun.Result{Stdout: string(out)}, err
}

// says returns what a page gets, by name.
func (u *usageServer) says(req api.DiskUsageQuery) (map[string]api.DiskUse, bool) {
	u.t.Helper()
	usage, err := u.diskUsage(u.t.Context(), req, nil)
	if err != nil {
		u.t.Fatal(err)
	}
	all := map[string]api.DiskUse{}
	for _, use := range usage.Uses {
		all[use.Name] = use
	}
	return all, usage.Measuring()
}

func (u *usageServer) site(name string) api.DiskUse {
	u.t.Helper()
	all, _ := u.says(api.DiskUsageQuery{})
	return all[name]
}

// work measures all that waits.
func (u *usageServer) work() {
	for name := u.usage.next(); name != ""; name = u.usage.next() {
		u.measure(u.t.Context(), name)
	}
}

// day has everything measured that is due once a day, a day after the last time.
func (u *usageServer) day() {
	u.clock = u.clock.Add(24 * time.Hour)
	for _, r := range u.usage.records {
		r.tried = time.Time{}
	}
	u.askForTheDay()
	u.work()
}

func TestEverythingIsMeasured(t *testing.T) {
	u := newUsageServer(t)
	user := phpSite(t, "a.test").User.String()
	all, measuring := u.says(api.DiskUsageQuery{})
	if got := slices.Sorted(maps.Keys(all)); !slices.Equal(got, []string{"a.test", api.UseBackups, api.UseMariaDB}) || measuring || !all["a.test"].Time.IsZero() {
		t.Errorf("at first: %+v, %v", all, measuring)
	}
	u.write(redisDataDir+"/"+user+"-cache/dump.rdb", "x")
	u.write(redisDataDir+"/sp_b_test_012345-cache/dump.rdb", "x")
	u.write(siteLogDir+"/a.test/php.log", strings.Repeat("x", 9000))
	u.write(databasesPath, `{"Databases": {"shop": {"ID": "id-shop", "Site": "a.test", "User": "shop", "Complete": true}, "gone": {"ID": "id-gone", "Site": "a.test", "User": "gone", "Complete": true}, "other": {"ID": "id-other", "Site": "b.test", "User": "other", "Complete": true}}}`)
	u.write(mariadbDir+"/shop/a.ibd", strings.Repeat("x", 200_000))
	u.write(mariadbDir+"/other/a.ibd", strings.Repeat("x", 200_000))
	u.write(mariadbDir+"/mysql/db.frm", strings.Repeat("x", 20_000))
	u.write(localRepository+"/data/00/0011", strings.Repeat("x", 9000))

	if _, measuring := u.says(api.DiskUsageQuery{Measure: true}); !measuring {
		t.Error("nothing is measured")
	}
	u.work()
	all, measuring = u.says(api.DiskUsageQuery{})
	parts := all["a.test"].Parts
	if measuring || parts[api.UseFiles] != 5000 || parts[api.UseRedis] != 100 || parts[api.UsePostgreSQL] != 100 || parts[api.UseLogs] < 9000 || parts[api.UseDatabases] < 200_000 || parts[api.UseDatabases] > 300_000 || all["a.test"].AtLeast || !all["a.test"].Time.Equal(u.clock) {
		t.Errorf("%+v", all["a.test"])
	}
	// Its own files and databases, but not what is in that of a site.
	if own := all[api.UseMariaDB].Bytes(); own < 20_000 || own > 100_000 {
		t.Errorf("MariaDB: %+v", all[api.UseMariaDB])
	}
	if all[api.UseBackups].Bytes() < 9000 {
		t.Errorf("the backups: %+v", all[api.UseBackups])
	}
	args := ""
	for _, c := range u.Calls() {
		if c.Path == systemdRun {
			args = strings.Join(c.Args, "\n") + "\n"
		}
	}
	uid := fmt.Sprint(u.uidOf(t, user))
	if strings.Count(args, "\n--property=User="+uid+"\n") != 1 {
		t.Errorf("not as the user %s of the site:\n%s", uid, args)
	}
	golden(t, "usage.args", []byte(strings.NewReplacer("="+uid+"\n", "=UID\n").Replace(args)))

	// An agent that starts knows it.
	known := map[string]*usageRecord{}
	if _, err := u.readJSON(usagePath, &known); err != nil || !slices.Equal(slices.Sorted(maps.Keys(known)), []string{"a.test", api.UseBackups, api.UseMariaDB}) {
		t.Errorf("%+v, %v", known, err)
	}
}

// Whoever loads a page again and again brings one measurement a minute.
func TestNothingIsMeasuredTwiceWithinAMinute(t *testing.T) {
	u := newUsageServer(t, "b.test")
	a := domain(t, "a.test")
	for range 3 {
		u.says(api.DiskUsageQuery{Measure: true})
	}
	u.work()
	if len(u.counts) != 2 {
		t.Errorf("counted: %q", u.counts)
	}
	if _, measuring := u.says(api.DiskUsageQuery{Measure: true}); measuring {
		t.Error("the page asks for ever")
	}
	u.usage.records["a.test"].tried = time.Now().Add(-usagePause)
	if all, measuring := u.says(api.DiskUsageQuery{Site: &a, Measure: true}); len(all) != 1 || !measuring {
		t.Errorf("after a minute: %+v, %v", all, measuring)
	}
	b := domain(t, "b.test")
	if _, measuring := u.says(api.DiskUsageQuery{Site: &b}); measuring {
		t.Error("b.test is not measured")
	}
	if u.work(); len(u.counts) != 3 {
		t.Errorf("counted: %q", u.counts)
	}
	// What a page asks for comes before what is due at night.
	u.usage.records["b.test"].tried = time.Time{}
	u.clock = u.clock.Add(24 * time.Hour)
	for _, r := range u.usage.records {
		r.tried = time.Time{}
	}
	u.askForTheDay()
	if u.says(api.DiskUsageQuery{Site: &b, Measure: true}); u.usage.queue[0] != "b.test" || len(u.usage.queue) != 4 {
		t.Errorf("the queue is %q", u.usage.queue)
	}
}

// One number of each day is kept, for a week.
func TestHowMuchSomethingHasGrown(t *testing.T) {
	u := newUsageServer(t)
	for day := range 10 {
		u.files = int64(day+1) * 1_000_000
		u.day()
		site := u.site("a.test")
		if want := min(day, usageDays); site.Days != want || site.Grown != int64(want)*1_000_000 {
			t.Fatalf("on day %d: %+v", day, site)
		}
	}
	counts := len(u.counts)
	for _, r := range u.usage.records {
		r.tried = time.Time{}
	}
	u.askForTheDay()
	if u.work(); len(u.counts) != counts {
		t.Error("it is counted twice on the same day")
	}
	// A number that is not a whole one is compared with nothing, now or later.
	u.part = true
	u.day()
	if site := u.site("a.test"); !site.AtLeast || site.Days != 0 || site.Grown != 0 {
		t.Errorf("%+v", site)
	}
	u.part, u.files = false, 4_000_000
	for range 3 {
		u.day()
	}
	if site := u.site("a.test"); site.Days != 7 || site.Grown != -3_000_000 {
		t.Errorf("%+v", site)
	}
	for range 4 { // seven days after that number
		u.day()
	}
	if site := u.site("a.test"); site.Days != 6 || site.Grown != 0 {
		t.Errorf("it is compared with a number that was not a whole one: %+v", site)
	}
}

// What cannot be counted is said, and the last number stays.
func TestAFailedCount(t *testing.T) {
	u := newUsageServer(t)
	u.day()
	before := u.site("a.test")
	u.files = -1
	u.day()
	if site := u.site("a.test"); !strings.Contains(site.Failed, "closed its own directory") || !site.Time.Equal(before.Time) || site.Bytes() != before.Bytes() {
		t.Errorf("%+v", site)
	}
	u.files, u.fails = 5000, errors.New("no memory")
	u.day()
	if site := u.site("a.test"); site.Failed == "" || strings.Contains(site.Failed, "closed") {
		t.Errorf("%+v", site)
	}
	if last := u.Calls()[len(u.Calls())-1]; !slices.Equal(last.Args, []string{"stop", usageUnit}) {
		t.Errorf("its service can go on: %+v", last)
	}
	u.fails = nil
	u.day()
	if site := u.site("a.test"); site.Failed != "" || site.Time.Equal(before.Time) {
		t.Errorf("%+v", site)
	}
	// The files are known, and the logs not.
	if os.Getuid() == 0 {
		return
	}
	dir := u.at(mariadbDir)
	u.write(mariadbDir+"/shop/a.ibd", "x")
	u.write(databasesPath, `{"Databases": {"shop": {"ID": "id-shop", "Site": "a.test", "User": "shop", "Complete": true}}}`)
	if err := os.Chmod(filepath.Join(dir, "shop"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "shop"), 0o755) })
	u.day()
	if site := u.site("a.test"); !site.AtLeast || site.Failed != "" || site.Parts[api.UseFiles] != 5000 {
		t.Errorf("without its database: %+v", site)
	}
}

func TestFlatSizeOpensNothing(t *testing.T) {
	u := newUsageServer(t)
	u.write("/var/log/x/closed", strings.Repeat("x", 9000))
	u.write("/var/log/x/deeper/large", strings.Repeat("x", 90000))
	if err := errors.Join(os.Chmod(u.at("/var/log/x/closed"), 0), os.Symlink("/dev/zero", u.at("/var/log/x/link"))); err != nil {
		t.Fatal(err)
	}
	if got, err := u.flatSize(t.Context(), "/var/log/x"); err != nil || got < 9000 || got > 50000 {
		t.Errorf("%d, %v", got, err)
	}
	if _, err := u.flatSize(t.Context(), "/var/log/x/link"); err == nil {
		t.Error("a link in the place of the directory")
	}
	if got, err := u.flatSize(t.Context(), "/var/log/none"); err != nil || got != 0 {
		t.Errorf("nothing: %d, %v", got, err)
	}

	// Root reads no more than its limits, and what it has found until then counts.
	oldLimit, oldNames := flatLimit, maxNames
	t.Cleanup(func() { flatLimit, maxNames = oldLimit, oldNames })
	flatLimit = 0
	if _, err := u.flatSize(t.Context(), "/var/log/x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("without time: %v", err)
	}
	flatLimit, maxNames = oldLimit, 1
	got, err := u.flatSize(t.Context(), "/var/log/x")
	if found, err := wholeOf("x")(got, err); err != nil || !found.AtLeast {
		t.Errorf("too many names: %+v, %v", found, err)
	}
	seen := 0
	if err := u.eachName(t.Context(), "/var/log/x", func(string) error { seen++; return fs.ErrPermission }); !errors.Is(err, fs.ErrPermission) || seen != 1 {
		t.Errorf("%d names after an error, %v", seen, err)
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
	var release func()
	u.during = func(ctx context.Context) {
		release = hold()
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
			t.Error("the count goes on")
		}
	}
	u.day()
	release()
	if site := u.site("a.test"); !site.Time.IsZero() || site.Failed != "" {
		t.Errorf("next to a backup: %+v", site)
	}
	u.during = nil
	u.day()
	if u.site("a.test").Time.IsZero() {
		t.Error("it was not counted afterwards")
	}
}

func TestADeletedSiteLeavesNoNumber(t *testing.T) {
	u := newUsageServer(t, "b.test")
	u.day()
	if err := u.forgetUsage(domain(t, "a.test")); err != nil {
		t.Fatal(err)
	}
	if u.usage.records["a.test"] != nil || u.usage.records["b.test"] == nil || strings.Contains(u.read(usagePath), "a.test") {
		t.Errorf("%+v", u.usage.records)
	}
	// Also if that was cut off: the regular look finds it.
	u.usage.records["gone.test"] = &usageRecord{}
	u.day()
	if u.usage.records["gone.test"] != nil {
		t.Error("it is still there")
	}
}

// A disk that is slow keeps the next number waiting, and no page. What is stored in the end is the last of them.
func TestNoPageWaitsForTheRecord(t *testing.T) {
	u := newUsageServer(t)
	u.day()
	old, writing, goOn := u.Agent.write, make(chan struct{}, 2), make(chan struct{})
	u.Agent.write = func(path string, data []byte, mode os.FileMode, uid, gid int) error {
		if strings.HasSuffix(path, usagePath) {
			writing <- struct{}{}
			<-goOn
		}
		return old(path, data, mode, uid, gid)
	}
	var all sync.WaitGroup
	store := func(bytes int64) {
		if err := u.changeUsage(func(records map[string]*usageRecord) { records["a.test"].Parts = map[string]int64{api.UseFiles: bytes} }); err != nil {
			t.Error(err)
		}
	}
	all.Go(func() { store(1) })
	<-writing
	said := make(chan int64, 1)
	go func() { said <- u.site("a.test").Bytes() }()
	select {
	case bytes := <-said:
		if bytes != 1 {
			t.Errorf("%d bytes", bytes)
		}
	case <-time.After(10 * time.Second):
		t.Error("a page waits for the disk")
	}
	all.Go(func() { store(2) })
	close(goOn)
	all.Wait()
	if stored := u.read(usagePath); !strings.Contains(stored, `"files": 2`) {
		t.Errorf("stored: %s", stored)
	}
}

// The agent measures by itself, begins with what it knows, and ends with its context.
func TestTheAgentMeasuresByItself(t *testing.T) {
	u := newUsageServer(t)
	old := usageFirst
	usageFirst = 0
	t.Cleanup(func() { usageFirst = old })
	u.write(usagePath, `{"b.test": null}`) // which nobody can use
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); u.KeepUsage(ctx) }()
	for deadline := time.Now().Add(time.Minute); u.site(api.UseBackups).Time.IsZero(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nothing is measured")
		}
	}
	if u.site("a.test").Time.IsZero() {
		t.Error("the site comes after the backups")
	}
	cancel()
	<-ended
}
