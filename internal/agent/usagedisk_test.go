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
	d.lookAtDisks()
	select {
	case <-d.usage.changed:
		return true
	default:
		return false
	}
}

func (d *diskServer) all(hurry bool) {
	d.t.Helper()
	if err := d.countAll(d.t.Context(), hurry); err != nil {
		d.t.Fatal(err)
	}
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
	d.all(false)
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

// More, or less, than two percent of the disk are a reason to count the sites earlier, but not more often than each hour.
func TestAChangeOfADiskIsCountedEarlier(t *testing.T) {
	for name, change := range map[string]struct {
		by   int64
		want bool
	}{"more": {5 * gb, true}, "room was made": {-5 * gb, true}, "a little": {2*gb - 1, false}} {
		d := newDiskServer(t)
		d.lookAtDisks()
		d.all(false)
		d.countOthers(t.Context())
		d.used = uint64(int64(d.used) + change.by)
		d.clock = d.clock.Add(usageLook)
		if d.asks() {
			t.Errorf("%s: the sites were counted ten minutes ago", name)
		}
		d.clock = d.clock.Add(usageSoon)
		for range 2 { // and it goes on until they are counted
			if d.asks() != change.want {
				t.Errorf("%s: asked %v", name, !change.want)
			}
		}
		d.write(localRepository+"/data/00/new", "x")
		d.countOthers(t.Context())
		if again := d.says().Others[0].Files == 5; again != change.want {
			t.Errorf("%s: the backups are counted again: %v", name, again)
		}
		if !change.want {
			continue
		}
		d.tried = map[ident.Domain]attempt{}
		d.all(true)
		d.clock = d.clock.Add(2 * usageSoon)
		if d.counts != 2 || d.asks() {
			t.Errorf("%s: after %d counts, it is asked for again without a change", name, d.counts)
		}
	}
}

// Somebody deletes backups while they are counted, which can take half an hour. The number is wrong then, and must not
// stay for six hours.
func TestAChangeDuringTheCountOfTheBackups(t *testing.T) {
	d := newDiskServer(t)
	d.lookAtDisks()
	d.all(false)
	d.clock = d.clock.Add(usageEvery)
	asked := 0
	d.now = func() time.Time {
		if asked++; asked == 3 { // after whether it is due and the time of the attempt: the backups have been counted
			d.used -= 5 * gb
			d.lookAtDisks()
		}
		return d.clock
	}
	d.countOthers(t.Context())
	d.now = func() time.Time { return d.clock }
	files := func() int64 { return d.says().Others[0].Files }
	if state := d.usage.now(); files() != 4 || state.Changes != 1 || !state.Tried.Equal(d.clock) {
		t.Fatalf("%d files, %+v", files(), state)
	}
	d.write(localRepository+"/data/00/new", "x")
	for _, tt := range []struct {
		after time.Duration
		files int64
	}{{usageSoon - time.Minute, 4}, {time.Minute, 5}} {
		d.clock = d.clock.Add(tt.after)
		if d.countOthers(t.Context()); files() != tt.files {
			t.Errorf("%s later: %d files, want %d", tt.after, files(), tt.files)
		}
	}
	// That was the change. It is no reason a second time.
	d.write(localRepository+"/data/00/newer", "x")
	d.clock = d.clock.Add(usageEvery - time.Minute)
	if d.countOthers(t.Context()); files() != 5 {
		t.Error("they are counted each hour from now on")
	}
}

// All databases that belong to no site have the time of one directory together, however many there are.
func TestTheDatabasesOfNobodyHaveOneLimit(t *testing.T) {
	d := newDiskServer(t)
	for i := range 1000 {
		d.write(fmt.Sprintf("%s/other%d/a.ibd", mariadbDir, i), "")
	}
	took := func(do func() error) time.Duration {
		t.Helper()
		began := time.Now()
		if err := do(); err != nil {
			t.Fatal(err)
		}
		return time.Since(began)
	}
	all := func() error { _, err := d.countMariaDB(t.Context()); return err }
	names := func() error { _, err := d.flatSize(t.Context(), mariadbDir); return err }
	old := flatLimit
	defer func() { flatLimit = old }()
	// Enough for the names and for each database alone, and far from enough for all of them. The computer can be busy with
	// something else in between, so it has some attempts.
	for range 10 {
		flatLimit = old
		_ = all() // so that the system has seen the files
		one, whole := took(names), took(all)
		flatLimit = one + (whole-one)/4
		size, err := d.countMariaDB(t.Context())
		if errors.Is(err, context.DeadlineExceeded) && size.Files > 1000 {
			return
		}
	}
	t.Error("each database has a limit of its own")
}

// In a hurry the sites have ten percent of the time together.
func TestAHurryHasALimit(t *testing.T) {
	d := newDiskServer(t)
	a := domain(t, "a.test")
	count := func(took, ago time.Duration, hurry bool) bool {
		d.tried = map[ident.Domain]attempt{a: {seen: d.clock, uid: d.uidOf(t, phpSite(t, "a.test").User.String()), took: took, ended: time.Now().Add(-ago)}}
		before := d.counts
		d.all(hurry)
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
}

func TestWhatElseIsOnTheDisk(t *testing.T) {
	d := newDiskServer(t)
	d.write(databasesPath, `{"Databases": {"shop": {"Site": "a.test", "User": "shop", "Complete": true}}}`)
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
