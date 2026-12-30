package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const gb = 1 << 30

// diskServer has a disk with 100 GB, and another one for the backups.
type diskServer struct {
	*usageServer
	used uint64
}

func newDiskServer(t *testing.T, sites ...string) *diskServer {
	d := &diskServer{newUsageServer(t, sites...), 10 * gb}
	d.disk = func(path string) (api.Disk, uint64, error) {
		if ok, _ := d.exists(strings.TrimPrefix(path, d.root)); !ok {
			return api.Disk{}, 0, os.ErrNotExist
		}
		if strings.HasPrefix(path, d.at("/var/backups")) {
			return api.Disk{Used: 5, Total: 100}, 2, nil
		}
		return api.Disk{Used: d.used, Free: 100*gb - d.used, Total: 100 * gb, Files: 10, FreeFiles: 90}, 1, nil
	}
	d.write(localRepository+"/data/00/0011", strings.Repeat("x", 9000))
	d.write(mariadbDir+"/ibdata1", strings.Repeat("x", 9000))
	d.write(mariadbDir+"/mysql/user.frm", strings.Repeat("x", 9000))
	return d
}

// asks reports whether the next look asks for an earlier count.
func (d *diskServer) asks() bool {
	before := d.usage.now().Asked
	d.lookAtDisks()
	return !d.usage.now().Asked.Equal(before)
}

// passes is the time that passes, and what the agent does then.
func (d *diskServer) passes(time time.Duration) {
	d.t.Helper()
	d.clock, d.tried = d.clock.Add(time), map[ident.Domain]attempt{}
	d.count()
}

func (d *diskServer) says() api.DiskUsage {
	d.t.Helper()
	usage, err := d.diskUsage(d.t.Context(), api.DiskUsageQuery{}, nil)
	if err != nil {
		d.t.Fatal(err)
	}
	return usage
}

func TestTheDisksAreFollowed(t *testing.T) {
	d := newDiskServer(t)
	if d.asks() {
		t.Error("the first look is no change")
	}
	usage := d.says()
	if len(usage.Disks) != 2 || usage.Disks[0].Path != "/" || !slices.Equal(usage.Disks[1].Holds, []string{api.UseBackups}) || !usage.Looked.Equal(d.clock) ||
		!slices.Equal(usage.Disks[0].Holds, []string{api.UseFiles, api.UseTemporary, api.UseLogs, api.UseRedis, api.UseDatabases, api.UseMariaDB}) {
		t.Errorf("%+v", usage)
	}
	// Nothing that is counted is on a disk of its own for the system: that is an answer, also after a restart.
	boot := newDiskServer(t)
	disk := boot.disk
	boot.write("/boot/vmlinuz", "x")
	boot.disk = func(path string) (api.Disk, uint64, error) {
		if strings.HasPrefix(path, boot.at("/boot")) {
			return api.Disk{Used: 1, Total: 2}, 3, nil
		}
		return disk(path)
	}
	boot.lookAtDisks()
	boot.usage.state, boot.usage.loaded = diskState{}, false
	boot.changeDiskState(func(*diskState) {})
	if disks := boot.says().Disks; len(disks) != 3 || disks[2].Path != "/boot" || disks[2].Holds == nil || len(disks[2].Holds) != 0 {
		t.Errorf("%+v", disks)
	}
	// Another agent goes on with what was stored, and a full disk takes nothing away.
	d.usage.state, d.usage.loaded = diskState{}, false
	d.Agent.write = func(string, []byte, fs.FileMode, int, int) error { return errors.New("no space left on device") }
	d.changeDiskState(func(*diskState) {})
	if again := d.says(); len(again.Disks) != 2 || !again.Looked.Equal(usage.Looked) {
		t.Errorf("after a restart: %+v", again)
	}
	d.clock = d.clock.Add(usageLook)
	d.lookAtDisks()
	if again := d.says(); !again.Looked.Equal(d.clock) {
		t.Errorf("on a full disk: %+v", again)
	}
	// A damaged record begins anew.
	d.write(diskRecord, "damaged")
	d.usage.loaded = false
	d.lookAtDisks()
	if again := d.says(); len(again.Disks) != 2 {
		t.Errorf("after a damaged record: %+v", again)
	}
}

// More, or less, than two percent of the disk are a reason to count earlier, but not more often than each hour.
func TestAChangeOfADiskIsCountedEarlier(t *testing.T) {
	for name, change := range map[string]struct {
		by   int64
		want bool
	}{"more": {5 * gb, true}, "room was made": {-5 * gb, true}, "a little": {2*gb - 1, false}} {
		d := newDiskServer(t)
		d.lookAtDisks()
		d.count()
		d.countOthers(t.Context())
		d.used = uint64(int64(d.used) + change.by)
		d.write(localRepository+"/data/00/new", "x")
		d.clock = d.clock.Add(usageLook)
		if d.asks() != change.want {
			t.Errorf("%s: asked %v", name, !change.want)
		}
		// Another agent knows it as well.
		d.usage.state, d.usage.loaded = diskState{}, false
		d.lookAtDisks()
		for _, tt := range []struct {
			after time.Duration
			want  bool
		}{{usageHurry - usageLook - time.Minute, false}, {time.Minute, change.want}} {
			d.passes(tt.after)
			d.countOthers(t.Context())
			if d.counts == 2 != tt.want || d.says().Others[0].Files == 5 != tt.want {
				t.Errorf("%s, %s later: %d counts, %+v", name, tt.after, d.counts, d.says().Others[0])
			}
		}
		if !change.want {
			continue
		}
		// That was the change. It is no reason a second time.
		d.passes(2 * usageHurry)
		d.write(localRepository+"/data/00/newer", "x")
		if d.countOthers(t.Context()); d.counts != 2 || d.asks() || d.says().Others[0].Files != 5 {
			t.Errorf("%s: after %d counts, it is asked for again without a change", name, d.counts)
		}
	}
}

// A large site has to wait for hours even then. Nothing but its own count may end the wish for one.
func TestALargeSiteIsCountedAfterAChange(t *testing.T) {
	d := newDiskServer(t, "b.test")
	a := domain(t, "a.test")
	d.count()
	record, err := d.loadUsage(a)
	if err != nil {
		t.Fatal(err)
	}
	record.Counts[0].Took = 30 * time.Minute
	if err := d.writeJSON(usagePath(a), record); err != nil {
		t.Fatal(err)
	}
	d.lookAtDisks()
	counted := func() int { record, _ := d.loadUsage(a); return len(record.Counts) }
	d.clock, d.used = d.clock.Add(usageHurry), d.used+5*gb
	d.lookAtDisks()
	d.counts = 0
	if d.passes(0); d.counts != 1 || counted() != 1 {
		t.Fatalf("an hour later, the small one alone has its turn: %d counts", d.counts)
	}
	// With ten percent of the time for all, and next to nothing for the small one, 30 minutes come back after five hours.
	for _, tt := range []struct {
		after time.Duration
		want  int
	}{{4*time.Hour - 10*time.Minute, 1}, {20 * time.Minute, 2}} {
		d.lookAtDisks()
		if d.passes(tt.after); counted() != tt.want {
			t.Errorf("%s later: %d counts of the large one, want %d", tt.after, counted(), tt.want)
		}
	}
}

// What has changed while something is counted is not in its number.
func TestAChangeDuringACount(t *testing.T) {
	d := newDiskServer(t)
	d.lookAtDisks()
	change := func() {
		d.used += 5 * gb
		d.lookAtDisks()
	}
	d.during = func(context.Context) {
		d.during = nil
		d.clock = d.clock.Add(time.Minute)
		change()
		time.Sleep(5 * time.Millisecond) // so that it has begun before that
	}
	d.count()
	if d.counts != 1 || !d.usage.now().Asked.Equal(d.clock) {
		t.Fatalf("%d counts, asked at %s", d.counts, d.usage.now().Asked)
	}
	d.passes(usageHurry)
	if d.passes(2 * usageHurry); d.counts != 2 {
		t.Errorf("%d counts of the site after a change during the first", d.counts)
	}
	asked := 0
	d.now = func() time.Time {
		if asked++; asked == 3 { // after whether it is due and the time of the attempt: the backups have been counted
			d.clock = d.clock.Add(time.Minute)
			change()
		}
		return d.clock
	}
	d.countOthers(t.Context())
	d.now = func() time.Time { return d.clock }
	d.write(localRepository+"/data/00/new", "x")
	if files := d.says().Others[0].Files; files != 4 || !d.usage.now().Asked.Equal(d.clock) {
		t.Fatalf("%d files, asked at %s", files, d.usage.now().Asked)
	}
	d.clock = d.clock.Add(usageHurry)
	if d.countOthers(t.Context()); d.says().Others[0].Files != 5 {
		t.Errorf("an hour later: %+v", d.says().Others[0])
	}
}

// A clock that was ahead must not have everything counted each hour until that time comes.
func TestAWishFromTheFuture(t *testing.T) {
	d := newDiskServer(t)
	d.lookAtDisks()
	d.changeDiskState(func(s *diskState) { s.Asked = d.clock.Add(1000 * time.Hour) })
	if !d.asks() || !d.usage.now().Asked.Equal(d.clock) {
		t.Errorf("asked at %s", d.usage.now().Asked)
	}
}

// Something that is counted can be on a disk of its own that the panel knows for nothing else.
func TestEachPartHasItsDisk(t *testing.T) {
	d := newDiskServer(t)
	disk := d.disk
	broken := ""
	d.disk = func(path string) (api.Disk, uint64, error) {
		switch path = strings.TrimPrefix(path, d.root); {
		case broken != "" && within(path, broken):
			return api.Disk{}, 0, errors.New("input/output error")
		case path == "/var/backups":
			return disk(d.at("/var"))
		case path == "/var/tmp":
			return api.Disk{Used: 7, Total: 9}, 3, nil
		}
		return disk(d.at(path))
	}
	d.lookAtDisks()
	holds := map[string][]string{}
	for _, one := range d.says().Disks {
		holds[one.Path] = one.Holds
	}
	want := map[string][]string{"/": {api.UseFiles, api.UseLogs, api.UseRedis, api.UseDatabases, api.UseMariaDB}, "/var/tmp": {api.UseTemporary}, localRepository: {api.UseBackups}}
	if fmt.Sprint(holds) != fmt.Sprint(want) {
		t.Errorf("%v, want %v", holds, want)
	}
	if disks, _ := d.findDisks(); len(disks) != 3 {
		t.Errorf("the other pages have %+v", disks)
	}
	// If one does not answer, that is said once, and the others do not have what is on it.
	broken = "/var/backups"
	for range 2 {
		d.lookAtDisks()
	}
	if usage := d.says(); !slices.Equal(usage.UnknownDisks, []string{"/var/backups"}) || len(usage.Disks) != 2 || slices.ContainsFunc(usage.Disks, func(one api.DiskUse) bool { return slices.Contains(one.Holds, api.UseBackups) }) {
		t.Errorf("%+v", usage)
	}
}

// Somebody can mount a disk at the directory of a site, or of a database. That takes nothing of the one with the others.
func TestWhatIsOnADiskOfItsOwn(t *testing.T) {
	d := newDiskServer(t, "b.test")
	disk := d.disk
	d.disk = func(path string) (api.Disk, uint64, error) {
		answer, device, err := disk(path)
		if p := strings.TrimPrefix(path, d.root); within(p, siteHome(domain(t, "a.test"))) || within(p, mariadbDir+"/away") || within(p, mariadbDir+"/other") {
			device = 9
		}
		return answer, device, err
	}
	d.space = func(path string) (uint64, uint64, error) {
		if strings.HasSuffix(path, webDir) {
			return 0, 100, nil // so what is on the other one is not compared with this one
		}
		return 0, 1 << 40, nil
	}
	d.write(databasesPath, `{"Databases": {"away": {"ID": "id-away", "Site": "b.test", "User": "x", "Complete": true}, "gone": {"ID": "id-gone", "Site": "b.test", "User": "x", "Complete": true}, "here": {"ID": "id-here", "Site": "a.test", "User": "x", "Complete": true}}}`)
	for _, name := range []string{"away", "here", "other"} {
		d.write(mariadbDir+"/"+name+"/a.ibd", strings.Repeat("x", 90_000))
	}
	d.count()
	d.countOthers(t.Context())
	if last := d.site("a.test").Last; !last.OwnDisk || last.Files.Bytes != 5000 || last.AtLeast() || len(last.Databases) != 1 {
		t.Errorf("a.test: %+v", last)
	}
	if last := d.site("b.test").Last; last.OwnDisk || !slices.Contains(last.Unknown, api.UseDatabases) {
		t.Errorf("b.test: %+v", last)
	}
	if all := d.says().Others[1]; all.AtLeast || all.Bytes > 80_000 || all.Time.IsZero() {
		t.Errorf("MariaDB: %+v", all)
	}
	// If that cannot be told, nothing is taken for right.
	usual := d.disk
	for path, wrong := range map[string]func() bool{
		siteHome(domain(t, "a.test")): func() bool { return d.site("a.test").Failed == "" },
		mariadbDir + "/here":          func() bool { return !slices.Contains(d.site("a.test").Last.Unknown, api.UseDatabases) },
		hostRoot + "/tmp":             func() bool { return !slices.Contains(d.site("a.test").Last.Unknown, api.UseTemporary) },
		mariadbDir + "/other":         func() bool { return !d.says().Others[1].Time.IsZero() },
	} {
		d.disk = func(asked string) (api.Disk, uint64, error) {
			if asked == d.at(path) {
				return api.Disk{}, 0, errors.New("input/output error")
			}
			return usual(asked)
		}
		d.passes(usageEvery)
		d.countOthers(t.Context())
		if wrong() {
			t.Errorf("%s does not answer: %+v, %+v", path, d.site("a.test"), d.says().Others)
		}
	}
}

// It can also end to answer between two questions.
func TestADiskThatIsSilentAMomentLater(t *testing.T) {
	d := newDiskServer(t)
	disk, asked := d.disk, 0
	d.disk = func(path string) (api.Disk, uint64, error) {
		if path == d.at(siteLogDir) {
			if asked++; asked == 2 {
				return api.Disk{}, 0, errors.New("input/output error")
			}
		}
		return disk(path)
	}
	d.write(siteLogDir+"/a.test/access.log", "x")
	if _, unknown, holds := d.findUsedDisks(); asked != 2 || !slices.Equal(unknown, []string{siteLogDir}) || slices.Contains(holds["/"], api.UseLogs) || !slices.Contains(holds["/"], api.UseRedis) {
		t.Errorf("asked %d times, %q, %v", asked, unknown, holds)
	}
}

// What was found until a limit is no number to throw away.
func TestWhatWasFoundUntilTheLimitCounts(t *testing.T) {
	d := newDiskServer(t)
	old, oldDatabases := maxNames, maxDatabases
	defer func() { maxNames, maxDatabases = old, oldDatabases }()
	d.write(databasesPath, `{"Databases": {"large": {"ID": "id-large", "Site": "a.test", "User": "x", "Complete": true}, "small": {"ID": "id-small", "Site": "a.test", "User": "x", "Complete": true}}}`)
	for i := range 12 {
		d.write(fmt.Sprintf("%s/large/%d.ibd", mariadbDir, i), "x")
		d.write(fmt.Sprintf("%s/other/%d.ibd", mariadbDir, i), "x")
	}
	d.write(mariadbDir+"/small/a.ibd", "x")
	maxNames = 9
	d.count()
	d.countOthers(t.Context())
	if last := d.site("a.test").Last; !slices.Equal(last.Unknown, []string{api.UseDatabases}) || len(last.Databases) != 1 || last.Databases[0].Files != 9 {
		t.Errorf("the databases of a site: %+v", last)
	}
	// Five names in the directory itself, nine of the other one, and MariaDB's own database if that came first.
	if all := d.says().Others[1]; !all.AtLeast || all.Files < 14 || all.Time.IsZero() {
		t.Errorf("MariaDB: %+v", all)
	}
	maxNames, maxDatabases = old, 1
	d.passes(usageEvery)
	if last := d.site("a.test").Last; !slices.Equal(last.Unknown, []string{api.UseDatabases}) || len(last.Databases) != 1 || last.Databases[0].Files != 12 {
		t.Errorf("more databases than are counted: %+v", last)
	}
}

// All databases that belong to no site have the time of one directory together, however many there are.
func TestTheDatabasesOfNobodyHaveOneLimit(t *testing.T) {
	d := newDiskServer(t)
	for i := range 20 {
		d.write(fmt.Sprintf("%s/other%d/a.ibd", mariadbDir, i), "")
	}
	disk := d.disk
	d.disk = func(path string) (api.Disk, uint64, error) {
		if strings.HasPrefix(path, d.at(mariadbDir+"/other")) {
			time.Sleep(flatLimit / 10)
		}
		return disk(path)
	}
	// Ten of the twenty have their turn within the limit, by a clock that only goes on while somebody sleeps.
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		if _, err := d.countMariaDB(t.Context()); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > flatLimit+flatLimit/10 {
			t.Errorf("each database has a limit of its own: %v after %s", err, time.Since(began))
		}
	})
}

// In a hurry the sites have ten percent of the time together.
func TestAHurryHasALimit(t *testing.T) {
	d := newDiskServer(t)
	a := domain(t, "a.test")
	d.count()
	count := func(took, ago time.Duration, hurry bool) bool {
		d.tried = map[ident.Domain]attempt{a: {seen: d.clock, uid: d.uidOf(t, phpSite(t, "a.test").User.String()), took: took, ended: time.Now().Add(-ago)}}
		d.changeDiskState(func(s *diskState) {
			if s.Asked = (time.Time{}); hurry {
				s.Asked = d.clock.Add(time.Minute)
			}
		})
		before := d.counts
		d.count()
		return d.counts > before
	}
	for _, tt := range []struct {
		took, ago time.Duration
		hurry     bool
		want      bool
	}{
		{time.Second, usageHurry, false, false}, {time.Second, usageHurry, true, true}, {time.Second, usageHurry - time.Minute, true, false},
		{30 * time.Minute, 4 * time.Hour, true, false}, {30 * time.Minute, 5 * time.Hour, true, true}, {30 * time.Minute, 9 * time.Hour, false, false},
	} {
		if got := count(tt.took, tt.ago, tt.hurry); got != tt.want {
			t.Errorf("%+v: %v", tt, got)
		}
	}
	// One that has never worked has the usual part of the time as well, if no disk has changed.
	if err := os.Remove(d.at(usagePath(a))); err != nil {
		t.Fatal(err)
	}
	if count(30*time.Minute, 5*time.Hour, false) || !count(30*time.Minute, 5*time.Hour, true) {
		t.Error("a site without a number has more of the time than the others, or not in a hurry")
	}
}

func TestWhatElseIsOnTheDisk(t *testing.T) {
	d := newDiskServer(t)
	d.write(databasesPath, `{"Databases": {"shop": {"ID": "id-shop", "Site": "a.test", "User": "shop", "Complete": true}}}`)
	d.write(mariadbDir+"/shop/large.ibd", strings.Repeat("x", 90_000))
	d.countOthers(t.Context())
	others := d.says().Others
	if len(others) != 2 || others[0].Name != api.UseBackups || others[1].Name != api.UseMariaDB {
		t.Fatalf("%+v", others)
	}
	if others[0].Bytes < 9000 || others[0].Files != 4 || !others[0].Time.Equal(d.clock) {
		t.Errorf("the backups: %+v", others[0])
	}
	// Its own files and databases, and the directory of that of the site, but not what is in it.
	if others[1].Bytes < 18000 || others[1].Bytes > 60_000 {
		t.Errorf("MariaDB: %+v", others[1])
	}
	d.write(localRepository+"/data/00/0012", strings.Repeat("x", 9000))
	d.clock = d.clock.Add(usageEvery - time.Minute)
	if d.countOthers(t.Context()); d.says().Others[0].Files != 4 {
		t.Error("they are counted at every look")
	}
	d.clock = d.clock.Add(time.Minute)
	if d.countOthers(t.Context()); d.says().Others[0].Files != 5 {
		t.Error("they are not counted again")
	}
	// A repository that takes too long has a number nevertheless.
	old := backupsLimit
	backupsLimit = 0
	d.clock = d.clock.Add(usageEvery)
	d.countOthers(t.Context())
	backupsLimit = old
	if others := d.says().Others; others[0].Time.IsZero() || !others[0].AtLeast || others[0].Files != 1 || others[1].AtLeast {
		t.Errorf("without time: %+v", others)
	}
	if os.Getuid() == 0 {
		return
	}
	// What cannot be counted is not known, and is not tried all the time.
	closed := d.at(localRepository + "/data/00")
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(closed, 0o755) })
	d.clock = d.clock.Add(usageEvery)
	d.countOthers(t.Context())
	if others := d.says().Others; !others[0].Time.IsZero() || others[0].Bytes != 0 || others[1].Time.IsZero() {
		t.Errorf("%+v", others)
	}
	if err := os.Chmod(closed, 0o755); err != nil {
		t.Fatal(err)
	}
	d.clock = d.clock.Add(usageLook)
	if d.countOthers(t.Context()); !d.says().Others[0].Time.IsZero() {
		t.Error("it was tried again at once")
	}
}
