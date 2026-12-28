package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// The file systems say themselves how full they are, whatever a site does. The agent asks them every few minutes, so
// that a page has what is used beside what was counted, and that the panel can warn before one is full, see
// usagegrowth.go. If one fills, or has changed much since the sites were counted, they are counted earlier.

const diskRecord = stateDir + "/usage.json"

// backupsLimit is for the backups on this server, as for a site. Replaced by tests.
var backupsLimit = 30 * time.Minute

// diskState is what diskRecord has.
type diskState struct {
	Disks   []api.DiskUse             // as they were at the last look
	Looked  time.Time                 // when that was
	Counted map[string]uint64         // what was used when the last round of the sites began
	Round   time.Time                 // when that was
	Samples map[string][]diskSample   // what each disk has said, by its path, the newest last
	Growing map[string]*diskGrowth    // those that fill
	Before  map[string][]api.OtherUse // the counts of Others of the last days, the newest last
	Others  []api.OtherUse
	Tried   time.Time // when Others were last counted, or could not be

	// Changes is how often a disk was found to have changed much, and Seen how often that was when Others were last counted.
	Changes, Seen int
}

// usageKeeper has it in the memory: on a full disk nothing can be stored, and just then it is needed.
type usageKeeper struct {
	writing sync.Mutex // for diskRecord, taken before mu. Who only reads must not wait for a disk
	mu      sync.Mutex
	state   diskState
	loaded  bool
	unsaid  bool          // that it cannot be stored was said
	changed chan struct{} // a disk has changed much, so the sites are counted earlier
}

// usagePlaces are the directories with what is counted.
var usagePlaces = []struct{ name, path string }{
	{api.UseFiles, webDir}, {api.UseTemporary, "/var/tmp"}, {api.UseLogs, siteLogDir}, {api.UseRedis, redisDataDir},
	{api.UseDatabases, mariadbDir}, {api.UseMariaDB, mariadbDir}, {api.UseBackups, localRepository},
}

// now returns what is known, for reading.
func (k *usageKeeper) now() diskState {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.state
	now.Disks, now.Others, now.Samples = slices.Clone(now.Disks), slices.Clone(now.Others), nil
	now.Growing, now.Before = maps.Clone(now.Growing), maps.Clone(now.Before)
	return now
}

// changeDiskState changes the state and stores it.
func (a *Agent) changeDiskState(change func(*diskState)) {
	k := &a.usage
	k.writing.Lock()
	defer k.writing.Unlock()
	if !k.loaded {
		var state diskState
		if _, err := a.readJSON(diskRecord, &state); err != nil {
			slog.Error("the record of how full the disks were cannot be read and starts anew", "error", err)
			state = diskState{}
		}
		k.mu.Lock()
		k.state, k.loaded = state, true
		k.mu.Unlock()
	}
	k.mu.Lock()
	change(&k.state)
	data, err := json.Marshal(&k.state)
	k.mu.Unlock()
	if err == nil {
		err = a.writeFile(file{path: diskRecord, data: append(data, '\n'), mode: 0o600})
	}
	if err != nil && !k.unsaid {
		slog.Warn("cannot store how full the disks are, so that is lost when the agent restarts", "error", err)
	}
	k.unsaid = err != nil
}

// KeepUsage looks at the disks and counts until ctx ends. Each of the three goes on if another one hangs, for example
// because the disk with the backups does not answer.
func (a *Agent) KeepUsage(ctx context.Context) {
	a.changeDiskState(func(*diskState) {}) // so that a page has what was known before
	every := func(first time.Duration, now <-chan struct{}, do func(now bool)) func() {
		return func() {
			for wait := first; ; wait = usageLook {
				select {
				case <-ctx.Done():
					return
				case <-now:
					do(true)
				case <-time.After(wait):
					do(false)
				}
			}
		}
	}
	var all sync.WaitGroup
	all.Go(every(0, nil, func(bool) { a.lookAtDisks() }))
	all.Go(every(usageFirst, nil, func(bool) { a.countOthers(ctx) }))
	all.Go(func() {
		// One that an agent has left behind that was killed would keep the first count from its start.
		a.stopCount(ctx)
		every(usageFirst, a.usage.changed, func(hurry bool) {
			if err := a.countAll(ctx, hurry); err != nil && ctx.Err() == nil {
				slog.Error("cannot count what the sites take of the disk", "error", err)
			}
		})()
	})
	all.Wait()
}

// lookAtDisks asks the file systems. If one fills or has changed much, everything is counted earlier.
func (a *Agent) lookAtDisks() {
	var holds map[string][]string
	disks, _ := a.disks.look(func() ([]api.Disk, []string) {
		var found []api.Disk
		var unknown []string
		found, unknown, holds = a.findUsedDisks()
		return found, unknown
	})
	if len(disks) == 0 {
		return // none has answered, which every page says
	}
	changed := false
	a.changeDiskState(func(s *diskState) {
		now := a.now().UTC()
		age := now.Sub(s.Round)
		s.Disks, s.Looked = nil, now
		// Of a disk that does not answer now, only what it has said before stays, for some days.
		samples, growing := map[string][]diskSample{}, map[string]*diskGrowth{}
		for path, of := range s.Samples {
			if len(of) > 0 && now.Sub(of[len(of)-1].Time) < diskKept {
				samples[path] = of
			}
		}
		for _, d := range disks {
			s.Disks = append(s.Disks, api.DiskUse{Disk: d, Holds: holds[d.Path]})
			before, ok := s.Counted[d.Path]
			changed = changed || ok && max(d.Used, before)-min(d.Used, before) > max(1<<30, d.Total/50)
			samples[d.Path] = keepSamples(samples[d.Path], diskSample{Time: now, Used: d.Used, Free: d.Free, Files: d.Files, FreeFiles: d.FreeFiles})
			if g := fills(samples[d.Path], s.Growing[d.Path]); g != nil {
				// Two counts say who it is. With days, the usual ones are often enough.
				growing[d.Path], changed = g, changed || g.Span < 24*time.Hour
			}
		}
		s.Samples, s.Growing = samples, growing
		if changed = changed && (age < 0 || age >= usageSoon); changed {
			s.Changes++
		}
	})
	if changed {
		select {
		case a.usage.changed <- struct{}{}:
		default: // that is asked for already
		}
	}
}

// findUsedDisks is findDisks with what is on each of them, by the path of the disk.
func (a *Agent) findUsedDisks() (disks []api.Disk, unknown []string, holds map[string][]string) {
	disks, unknown = a.findDisks()
	devices := map[uint64]string{}
	for _, d := range disks {
		if _, device, err := a.disk(a.at(d.Path)); err == nil {
			devices[device] = d.Path
		}
	}
	holds = map[string][]string{}
	for _, d := range disks {
		holds[d.Path] = []string{} // and not nil: it is known that there is nothing
	}
	for _, place := range usagePlaces {
		// The first directory above it that exists, if there is none yet.
		for path := place.path; ; path = filepath.Dir(path) {
			_, device, err := a.disk(a.at(path))
			if err == nil {
				if on, ok := devices[device]; ok {
					holds[on] = append(holds[on], place.name)
				}
			}
			if !errors.Is(err, fs.ErrNotExist) || path == "/" {
				break
			}
		}
	}
	return disks, unknown, holds
}

// countAll counts the sites that are due. hurry is for a disk that has changed much.
func (a *Agent) countAll(ctx context.Context, hurry bool) error {
	a.changeDiskState(func(s *diskState) {
		began := a.now().UTC()
		if age := began.Sub(s.Round); !hurry && age >= 0 && age < usageEvery {
			return // only those that had no turn at the last round
		}
		s.Round, s.Counted = began, map[string]uint64{}
		for _, d := range s.Disks {
			s.Counted[d.Path] = d.Used
		}
	})
	return a.countSites(ctx, hurry)
}

// countOthers counts the backups on this server and what MariaDB has besides the databases of sites, every six hours, or
// after an hour if a disk has changed much. What cannot be counted is not known, and does not keep an old number.
func (a *Agent) countOthers(ctx context.Context) {
	before, wait := a.usage.now(), usageEvery
	if before.Changes != before.Seen {
		wait = usageSoon
	}
	if age := a.now().Sub(before.Tried); age >= 0 && age < wait {
		return
	}
	tried := a.now().UTC()
	var all []api.OtherUse
	for _, other := range []struct {
		name  string
		count func(context.Context) (api.Amount, error)
	}{{api.UseBackups, a.countBackups}, {api.UseMariaDB, a.countMariaDB}} {
		use := api.OtherUse{Name: other.name}
		size, err := other.count(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) && size.Files > 0 { // of its own limit
			use.AtLeast, err = true, nil
		}
		if err != nil {
			slog.Warn("cannot count something on the disk", "what", other.name, "error", err)
		} else {
			use.Time, use.Amount = a.now().UTC(), size
		}
		all = append(all, use)
	}
	a.changeDiskState(func(s *diskState) {
		// What has changed while they were counted is not in Seen, so they are counted once more.
		s.Others, s.Tried, s.Seen = all, tried, before.Changes
		kept := maps.Clone(s.Before) // the other one may be read right now
		if kept == nil {
			kept = map[string][]api.OtherUse{}
		}
		for _, use := range all {
			if !use.Time.IsZero() {
				kept[use.Name] = append(thinOut(kept[use.Name], use.Time, func(o api.OtherUse) time.Time { return o.Time }, usageKeptAll, 12*time.Hour, usageKept), use)
			}
		}
		s.Before = kept
	})
}

// countBackups counts the repository on this server, into which only root gets.
func (a *Agent) countBackups(ctx context.Context) (all api.Amount, err error) {
	ctx, cancel := context.WithTimeout(ctx, backupsLimit)
	defer cancel()
	turn := time.Now()
	err = filepath.WalkDir(a.at(localRepository), func(_ string, f fs.DirEntry, err error) error {
		if worked := time.Since(turn); worked > usageTurn {
			time.Sleep(worked)
			turn = time.Now()
		}
		if err == nil {
			var info fs.FileInfo
			if info, err = f.Info(); err == nil {
				addFile(&all, info)
			}
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) { // no backups yet, or restic has just deleted it
			return err
		}
		return ctx.Err()
	})
	return all, err
}

// countMariaDB counts everything in the directory of MariaDB, except for what is in the databases of the sites.
func (a *Agent) countMariaDB(ctx context.Context) (all api.Amount, err error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return all, err
	}
	ctx, cancel := context.WithTimeout(ctx, flatLimit)
	defer cancel()
	var others []string
	err = a.eachName(ctx, mariadbDir, func(name string) error {
		info, err := os.Lstat(filepath.Join(a.at(mariadbDir), name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		addFile(&all, info)
		if _, ofSite := dbs.Databases[name]; !ofSite && info.IsDir() {
			others = append(others, name)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return all, err
	}
	for _, name := range others {
		size, err := a.flatSize(ctx, filepath.Join(mariadbDir, name))
		if err != nil {
			return all, err
		}
		all.Bytes, all.Files = all.Bytes+size.Bytes, all.Files+size.Files
	}
	return all, nil
}
