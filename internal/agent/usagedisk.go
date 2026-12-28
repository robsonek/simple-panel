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
	Disks   []api.DiskUse // as they were at the last look
	Unknown []string      // the paths of those that did not answer then
	Looked  time.Time     // when that was

	Samples map[string][]diskSample // what each disk has said, by its path, the newest last
	Growing map[string]*diskGrowth  // those that fill

	// Asked is when a disk was last found to have changed much, and Used what was used on each then. Whatever was counted
	// before Asked is to be counted earlier than usual, however long it takes until it has its turn.
	Asked time.Time
	Used  map[string]uint64

	Others []api.OtherUse
	Tried  time.Time                 // when the last count of Others began
	Before map[string][]api.OtherUse // the counts of Others of the last days, the newest last
}

// usageKeeper has it in the memory: on a full disk nothing can be stored, and just then it is needed.
type usageKeeper struct {
	writing sync.Mutex // for diskRecord, taken before mu. Who only reads must not wait for a disk
	mu      sync.Mutex
	state   diskState
	loaded  bool
	unsaid  bool // that it cannot be stored was said
}

// usagePlaces are the directories with what is counted. Each can be on a disk of its own, see findDisks.
var usagePlaces = []struct{ name, path string }{
	{api.UseFiles, webDir}, {api.UseTemporary, "/var/tmp"}, {api.UseLogs, siteLogDir}, {api.UseRedis, redisDataDir},
	{api.UseDatabases, mariadbDir}, {api.UseMariaDB, mariadbDir}, {api.UseBackups, localRepository},
}

// now returns what is known, for reading.
func (k *usageKeeper) now() diskState {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.state
	now.Disks, now.Unknown, now.Others, now.Samples = slices.Clone(now.Disks), slices.Clone(now.Unknown), slices.Clone(now.Others), nil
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
	every := func(first time.Duration, do func()) func() {
		return func() {
			for wait := first; ; wait = usageLook {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
					do()
				}
			}
		}
	}
	var all sync.WaitGroup
	all.Go(every(0, a.lookAtDisks))
	all.Go(every(usageFirst, func() { a.countOthers(ctx) }))
	all.Go(func() {
		// One that an agent has left behind that was killed would keep the first count from its start.
		a.stopCount(ctx)
		every(usageFirst, func() {
			if err := a.countSites(ctx); err != nil && ctx.Err() == nil {
				slog.Error("cannot count what the sites take of the disk", "error", err)
			}
		})()
	})
	all.Wait()
}

// lookAtDisks asks the file systems. If one fills or has changed much, everything is counted earlier.
func (a *Agent) lookAtDisks() {
	var holds map[string][]string
	disks, unknown := a.disks.look(func() (found []api.Disk, unknown []string) {
		found, unknown, holds = a.findUsedDisks()
		return found, unknown
	})
	if len(disks) == 0 {
		return // none has answered, which every page says
	}
	a.changeDiskState(func(s *diskState) {
		s.Disks, s.Unknown, s.Looked = nil, unknown, a.now().UTC()
		changed, used := s.Asked.After(s.Looked), maps.Clone(s.Used) // the clock was ahead
		if used == nil {
			used = map[string]uint64{}
		}
		// Of a disk that does not answer now, only what it has said before stays, for some days.
		samples, growing := map[string][]diskSample{}, map[string]*diskGrowth{}
		for path, of := range s.Samples {
			if len(of) > 0 && s.Looked.Sub(of[len(of)-1].Time) < diskKept {
				samples[path] = of
			}
		}
		for _, d := range disks {
			s.Disks = append(s.Disks, api.DiskUse{Disk: d, Holds: holds[d.Path]})
			before, ok := s.Used[d.Path]
			if !ok {
				used[d.Path] = d.Used
			}
			changed = changed || ok && max(d.Used, before)-min(d.Used, before) > max(1<<30, d.Total/50)
			samples[d.Path] = keepSamples(samples[d.Path], diskSample{Time: s.Looked, Used: d.Used, Free: d.Free, Files: d.Files, FreeFiles: d.FreeFiles})
			if g := fills(samples[d.Path], s.Growing[d.Path]); g != nil {
				// Two counts say who it is. With days, the usual ones are often enough.
				growing[d.Path], changed = g, changed || g.Span < 24*time.Hour
			}
		}
		s.Samples, s.Growing = samples, growing
		if changed {
			s.Asked = s.Looked
			for _, d := range disks {
				used[d.Path] = d.Used
			}
		}
		s.Used = used
	})
}

// findUsedDisks is findDisks with what is on each of them, by the path of the disk. What is on one that does not answer is
// on none of the others.
func (a *Agent) findUsedDisks() (disks []api.Disk, unknown []string, holds map[string][]string) {
	disks, unknown, devices := a.disksByDevice()
	holds = map[string][]string{}
	for _, d := range disks {
		holds[d.Path] = []string{} // and not nil: it is known that there is nothing
	}
	for _, place := range usagePlaces {
		// The first directory above it that exists, if there is none yet.
		for path := place.path; ; path = filepath.Dir(path) {
			_, device, err := a.disk(a.at(path))
			if errors.Is(err, fs.ErrNotExist) && path != "/" {
				continue
			}
			if on, ok := devices[device]; err == nil && ok {
				holds[on] = append(holds[on], place.name)
			} else if err != nil && !isBelow(path, unknown) { // it has answered a moment ago
				unknown = append(unknown, path)
			}
			break
		}
	}
	return disks, unknown, holds
}

// countOthers counts the backups on this server and what MariaDB has besides the databases of sites, every six hours, or
// after an hour if a disk has changed much since the last count began. What cannot be counted is not known, and does not
// keep an old number.
func (a *Agent) countOthers(ctx context.Context) {
	last, wait := a.usage.now(), usageEvery
	if last.Tried.Before(last.Asked) {
		wait = usageHurry
	}
	if age := a.now().Sub(last.Tried); age >= 0 && age < wait {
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
		if endedByLimit(err) && size.Files > 0 {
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
		s.Others, s.Tried = all, tried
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
		dir := filepath.Join(mariadbDir, name)
		if same, err := a.sameDisk(dir, mariadbDir); err != nil {
			return all, err
		} else if !same {
			continue // it is gone, or on another one and takes nothing of this one
		}
		size, err := a.flatSize(ctx, dir)
		all.Bytes, all.Files = all.Bytes+size.Bytes, all.Files+size.Files
		if err != nil {
			return all, err
		}
	}
	return all, nil
}
