package agent

import (
	"context"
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
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// How much each site takes of the disk is measured when somebody opens a page that shows it, and once a night to compare
// with. One thing is measured at a time, by "simple-panel fsop usage" in a service of its own. It has the rights of the
// site, sees nothing but the directories of that one, in another place and read-only, and has little memory: what the
// kernel remembers of a million files would otherwise take that of the sites. A site can hide files from it. How full
// the disk is says the file system.
//
// The logs of a site, and its databases, are in directories in which it can put nothing. Root reads the sizes of the
// files there, and opens none. How many files that are, a site decides with its tables, so eachName has a limit.
//
// It takes no lock, and ends as soon as somebody holds siteLock, for a backup, a restore or a deletion.

const (
	usagePath = stateDir + "/usage.json"
	usageUnit = "simple-panel-usage.service"

	// usageSandbox is where the service sees the directories of the site.
	usageSandbox = "/var/count"

	mariadbDir = "/var/lib/mysql"

	usageLimit = 10 * time.Minute // for one site, or for the backups
	usagePause = time.Minute      // until the same is measured again, however often somebody loads a page
	usageRetry = time.Hour        // the same if nobody has asked

	// usageTurn is how long root works before it rests for as long, as the service does.
	usageTurn = 50 * time.Millisecond

	usageDays = 7 // for which a number of each is kept
)

// Replaced by tests.
var (
	usageFirst = 3 * time.Minute // after the start of the agent, when the server may still be busy
	usageLook  = 10 * time.Minute
	usageWatch = time.Second
	flatLimit  = time.Minute // for what root reads

	// maxNames is how many names root looks at in one directory. More of them would also fill its memory, with what the
	// kernel remembers of each file.
	maxNames = 200_000
)

// usageRecord is what is known about a site, or about one of the others.
type usageRecord struct {
	Time    time.Time
	Parts   map[string]int64
	AtLeast bool     `json:",omitempty"`
	Failed  string   `json:",omitempty"`
	Days    []dayUse // the first whole number of each of the last days, the oldest first

	tried time.Time // by this process
}

type dayUse struct {
	Time  time.Time
	Bytes int64
}

func sameDay(x, y time.Time) bool {
	return x.Local().Format(time.DateOnly) == y.Local().Format(time.DateOnly)
}

func daysBetween(x, y time.Time) int { return int(math.Round(y.Sub(x).Hours() / 24)) }

// use is what a page shows of it.
func (r *usageRecord) use(name string) api.DiskUse {
	u := api.DiskUse{Name: name, Time: r.Time, Parts: r.Parts, AtLeast: r.AtLeast, Failed: r.Failed}
	if len(r.Days) > 0 && !r.AtLeast {
		if u.Days = daysBetween(r.Days[0].Time, r.Time); u.Days > 0 {
			u.Grown = u.Bytes() - r.Days[0].Bytes
		}
	}
	return u
}

// usageKeeper has it in the memory: on a full disk nothing can be stored, and just then it is needed.
type usageKeeper struct {
	// storing is held while the records are changed and written, which a slow disk can make last. Pages wait only for mu,
	// which comes after it.
	storing sync.Mutex

	mu      sync.Mutex
	records map[string]*usageRecord
	queue   []string // what is to be measured
	now     string   // what is being measured, or ""
	wake    chan struct{}
}

// ask has those of names measured for which that is due, before everything else that waits.
func (k *usageKeeper) ask(names []string, due func(*usageRecord) bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	names = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		r := k.records[name]
		return name == k.now || r != nil && !due(r)
	})
	k.queue = append(names, slices.DeleteFunc(k.queue, func(name string) bool { return slices.Contains(names, name) })...)
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// next takes what is measured next, or returns "".
func (k *usageKeeper) next() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.now = ""; len(k.queue) > 0 {
		k.now, k.queue = k.queue[0], k.queue[1:]
	}
	return k.now
}

// change changes the records and stores them.
func (a *Agent) changeUsage(change func(records map[string]*usageRecord)) error {
	k := &a.usage
	k.storing.Lock()
	defer k.storing.Unlock()
	k.mu.Lock()
	change(k.records)
	data, err := json.Marshal(k.records)
	k.mu.Unlock()
	if err != nil {
		return err
	}
	return a.writeJSON(usagePath, json.RawMessage(data))
}

// usedNames are those of all that is measured, in this order.
func (a *Agent) usedNames() ([]string, error) {
	domains, err := a.siteDomains()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, domain := range domains {
		names = append(names, domain.String())
	}
	if there, err := a.isInstalled(a.mariadbServer()); err != nil || there { // what is wrong, the count says
		names = append(names, api.UseMariaDB)
	}
	return append(names, api.UseBackups), nil
}

// diskUsage implements api.OpDiskUsage.
func (a *Agent) diskUsage(_ context.Context, req api.DiskUsageQuery, _ rpc.Progress) (api.DiskUsage, error) {
	usage := api.DiskUsage{Uses: []api.DiskUse{}}
	names, err := a.usedNames()
	if err != nil {
		return usage, err
	}
	if req.Site != nil {
		names = slices.DeleteFunc(names, func(name string) bool { return name != req.Site.String() })
	}
	k := &a.usage
	if req.Measure {
		k.ask(names, func(r *usageRecord) bool { return time.Since(r.tried) >= usagePause })
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, name := range names {
		use := api.DiskUse{Name: name}
		if r := k.records[name]; r != nil {
			use = r.use(name)
		}
		use.Measuring = name == k.now || slices.Contains(k.queue, name)
		usage.Uses = append(usage.Uses, use)
	}
	return usage, nil
}

// KeepUsage measures what somebody asks for, and everything once a night, until ctx ends.
func (a *Agent) KeepUsage(ctx context.Context) {
	known := map[string]*usageRecord{}
	if _, err := a.readJSON(usagePath, &known); err != nil || known == nil {
		slog.Error("the record of what takes the disk cannot be read and starts anew", "error", err)
		known = map[string]*usageRecord{}
	}
	maps.DeleteFunc(known, func(_ string, r *usageRecord) bool { return r == nil })
	a.usage.mu.Lock()
	a.usage.records = known
	a.usage.mu.Unlock()
	a.stopCount(ctx) // one that an agent has left behind that was killed would keep the first one from its start
	for look := time.After(usageFirst); ; {
		select {
		case <-ctx.Done():
			return
		case <-a.usage.wake:
		case <-look:
			look = time.After(usageLook)
			a.askForTheDay()
		}
		for name := a.usage.next(); name != "" && ctx.Err() == nil; name = a.usage.next() {
			a.measure(ctx, name)
		}
	}
}

// askForTheDay asks for all that has no number of today yet, and forgets what is not on this server any more.
func (a *Agent) askForTheDay() {
	names, err := a.usedNames()
	if err != nil {
		slog.Error("cannot tell which sites there are, so nothing is measured", "error", err)
		return
	}
	a.usage.mu.Lock()
	maps.DeleteFunc(a.usage.records, func(name string, _ *usageRecord) bool { return !slices.Contains(names, name) })
	a.usage.mu.Unlock()
	a.usage.ask(names, func(r *usageRecord) bool { return !sameDay(r.Time, a.now()) && time.Since(r.tried) >= usageRetry })
}

// forgetUsage forgets what a site has taken that is deleted.
func (a *Agent) forgetUsage(domain ident.Domain) error {
	return a.changeUsage(func(records map[string]*usageRecord) { delete(records, domain.String()) })
}

// errDisturbed: something else needs the site, so nothing was found out.
var errDisturbed = errors.New("something else is at work on the site")

// measure measures one thing and records that.
func (a *Agent) measure(ctx context.Context, name string) {
	var found api.CountedUsage
	var err error
	switch name {
	case api.UseBackups:
		found, err = wholeOf(name)(a.countBackups(ctx))
	case api.UseMariaDB:
		found, err = wholeOf(name)(a.countMariaDB(ctx))
	default:
		found, err = a.countSite(ctx, name)
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil && !errors.Is(err, errDisturbed) {
		slog.Warn("cannot measure what something takes of the disk", "what", name, "error", err)
	}
	if err := a.changeUsage(func(records map[string]*usageRecord) {
		r := records[name]
		if r == nil {
			r = new(usageRecord)
			records[name] = r
		}
		r.note(found, err, a.now())
	}); err != nil {
		slog.Warn("cannot store what takes the disk, so that is lost when the agent restarts", "error", err)
	}
}

// note takes in what was found.
func (r *usageRecord) note(found api.CountedUsage, err error, now time.Time) {
	r.tried = time.Now()
	if errors.Is(err, errDisturbed) {
		return
	}
	if r.Failed = ""; err != nil {
		r.Failed = plain(err)
		return
	}
	r.Time, r.Parts, r.AtLeast = now.UTC(), found.Bytes, found.AtLeast
	r.Days = slices.DeleteFunc(r.Days, func(d dayUse) bool { return d.Time.After(now) || daysBetween(d.Time, now) > usageDays })
	if n := len(r.Days); !r.AtLeast && (n == 0 || !sameDay(r.Days[n-1].Time, now)) {
		r.Days = append(r.Days, dayUse{r.Time, r.use("").Bytes()})
	}
}

// wholeOf makes the answer out of a size. If the limit has ended it, what was found until then is true and not all.
func wholeOf(name string) func(int64, error) (api.CountedUsage, error) {
	return func(bytes int64, err error) (api.CountedUsage, error) {
		found := api.CountedUsage{Bytes: map[string]int64{name: bytes}}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errTooMany) {
			found.AtLeast, err = true, nil
		}
		return found, err
	}
}

// countSite measures all parts of a site.
func (a *Agent) countSite(ctx context.Context, name string) (found api.CountedUsage, err error) {
	domain, err := ident.ParseDomain(name)
	if err != nil {
		return found, err
	}
	spec, uid, err := a.createdSite(domain)
	if _, incomplete := errors.AsType[*rpc.Error](err); incomplete {
		return found, errDisturbed // it is being created or deleted
	}
	if err != nil {
		return found, err
	}
	free, stop := a.whileFree(ctx, domain)
	defer stop()
	if found, err = a.countIn(free, spec, uid); err != nil {
		if free.Err() != nil {
			return found, errDisturbed
		}
		return found, err
	}
	for part, count := range map[string]func() (int64, error){
		api.UseLogs:      func() (int64, error) { return a.flatSize(free, siteLogs(domain)) },
		api.UseDatabases: func() (int64, error) { return a.countDatabases(free, domain) },
	} {
		if found.Bytes[part], err = count(); err != nil {
			slog.Warn("cannot measure all that a part of a site takes", "site", name, "part", part, "error", err)
			found.AtLeast = true
		}
	}
	if free.Err() != nil {
		return found, errDisturbed
	}
	if _, now, err := a.createdSite(domain); err != nil || now != uid {
		return found, errDisturbed // it is another one, or none
	}
	return found, nil
}

// whileFree returns a context that ends when somebody holds the lock of a site. After stop, nobody here looks at the lock
// any more, so that it can be taken.
func (a *Agent) whileFree(ctx context.Context, domain ident.Domain) (free context.Context, stop func()) {
	free, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	look := func() {
		if held, err := a.isHeld(siteLock(domain)); err != nil || held {
			cancel()
		}
	}
	look()
	go func() {
		defer close(ended)
		for {
			select {
			case <-free.Done():
				return
			case <-time.After(usageWatch):
				look()
			}
		}
	}()
	return free, func() { cancel(); <-ended }
}

// usageService are the properties of the service that counts, besides the user and the directories. With PartOf it ends
// when the agent is stopped. An agent that starts ends one that was left behind, see KeepUsage. The limits for the
// memory include what the kernel remembers of the files; without MemorySwapMax it would write that of the program to the
// disk instead of slowing the count down.
var usageService = append(slices.Clone(background),
	"PartOf=simple-panel-agent.service", "RuntimeMaxSec="+strconv.Itoa(int((usageLimit+time.Minute).Seconds())),
	"MemoryHigh=64M", "MemoryMax=256M", "MemorySwapMax=0", "TasksMax=64", "LimitNOFILE=8192",
	"NoNewPrivileges=yes", "CapabilityBoundingSet=", "PrivateNetwork=yes", "PrivateDevices=yes", "PrivateIPC=yes", "ProtectProc=invisible",
	"ProtectSystem=strict", "ProtectHome=yes", "TemporaryFileSystem=/var:ro", "InaccessiblePaths=-/etc/simple-panel -/run/simple-panel -/run/simple-panel-web -/run/dbus",
	"ProtectControlGroups=yes", "ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes", "RestrictNamespaces=yes", "RestrictSUIDSGID=yes", "LockPersonality=yes", "MemoryDenyWriteExecute=yes",
	"RestrictAddressFamilies=AF_UNIX", "SystemCallArchitectures=native", "SystemCallFilter=@system-service", "SystemCallFilter=~@privileged @resources", "SystemCallErrorNumber=EPERM")

// stopCount ends the service. It is no error if there is none, which is usually so.
func (a *Agent) stopCount(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, _ = a.run.Run(ctx, sysrun.Cmd{Path: systemctl, Args: []string{"stop", usageUnit}}) // systemd kills it later if it does not end
}

// countIn runs the service for the directories into which the site itself can write: its own, that of its PostgreSQL and those
// of its Redis, whose names only root makes.
func (a *Agent) countIn(ctx context.Context, spec api.SiteSpec, uid int) (found api.CountedUsage, err error) {
	args := []string{"--quiet", "--collect", "--wait", "--pipe", "--unit=" + usageUnit, "--service-type=exec", "--property=User=" + strconv.Itoa(uid), "--property=Group=" + strconv.Itoa(uid)}
	for _, property := range usageService {
		args = append(args, "--property="+property)
	}
	names := []string{api.UseFiles, api.UsePostgreSQL}
	args = append(args, "--property=BindReadOnlyPaths="+siteHome(spec.Domain)+":"+usageSandbox+"/"+api.UseFiles,
		"--property=BindReadOnlyPaths=-"+postgresData(spec.User.String())+":"+usageSandbox+"/"+api.UsePostgreSQL) // which most sites do not have
	entries, err := os.ReadDir(a.at(redisDataDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return found, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), spec.User.String()+"-") {
			name := api.UseRedis + strconv.Itoa(len(names)-2)
			names = append(names, name)
			args = append(args, "--property=BindReadOnlyPaths=-"+filepath.Join(redisDataDir, entry.Name())+":"+usageSandbox+"/"+name)
		}
	}
	args = append(append(args, "--", panelProgram, "fsop", "usage", usageSandbox, ".", strconv.Itoa(int(usageLimit.Seconds()))), names...)
	limited, cancel := context.WithTimeout(ctx, usageLimit+2*time.Minute)
	defer cancel()
	res, err := a.run.Run(limited, sysrun.Cmd{Path: systemdRun, Args: args})
	if err != nil {
		// Without systemd-run, or if that has only given up, the service would go on, and keep the next one from its start.
		a.stopCount(context.WithoutCancel(ctx))
		return found, fmt.Errorf("the count has failed: %w", withStderr(err))
	}
	var counted api.CountedUsage
	if err := json.Unmarshal([]byte(res.Stdout), &counted); err != nil {
		return found, fmt.Errorf("what the count says makes no sense: %w", err)
	}
	files, open := counted.Bytes[api.UseFiles]
	if !open {
		return found, rpc.Conflict("the site has closed its own directory, so nobody can count what is in it")
	}
	found = api.CountedUsage{Bytes: map[string]int64{api.UseFiles: files, api.UsePostgreSQL: counted.Bytes[api.UsePostgreSQL], api.UseRedis: 0}, AtLeast: counted.AtLeast}
	for name, bytes := range counted.Bytes {
		if strings.HasPrefix(name, api.UseRedis) {
			found.Bytes[api.UseRedis] += bytes
		}
	}
	return found, nil
}

// countDatabases returns what the files of the databases of a site in MariaDB take. MariaDB could say it as well, but opens every
// table for that, and does not count what is free in their files. With an error, it is what was found until then.
func (a *Agent) countDatabases(ctx context.Context, domain ident.Domain) (all int64, err error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, flatLimit)
	defer cancel()
	for _, name := range dbs.ofKind(api.MariaDB).of(domain) {
		bytes, err := a.flatSize(ctx, filepath.Join(mariadbDir, name))
		if all += bytes; err != nil {
			return all, err
		}
	}
	return all, nil
}

// countBackups counts the repository on this server, into which only root gets.
func (a *Agent) countBackups(ctx context.Context) (all int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, usageLimit)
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
				all += onDisk(info)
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
func (a *Agent) countMariaDB(ctx context.Context) (all int64, err error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return 0, err
	}
	dbs = dbs.ofKind(api.MariaDB)
	ctx, cancel := context.WithTimeout(ctx, flatLimit)
	defer cancel()
	entries, err := os.ReadDir(a.at(mariadbDir)) // a site cannot make names here
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return all, err
		}
		all += onDisk(info)
		if _, ofSite := dbs.Databases[entry.Name()]; ofSite || !entry.IsDir() {
			continue
		}
		bytes, err := a.flatSize(ctx, filepath.Join(mariadbDir, entry.Name()))
		if all += bytes; err != nil {
			return all, err
		}
	}
	return all, nil
}

// flatSize returns what the files in a directory take that belongs to root or MariaDB. It opens none of them and no
// other directory. There is nothing in one that does not exist.
func (a *Agent) flatSize(ctx context.Context, dir string) (all int64, err error) {
	err = a.eachName(ctx, dir, func(name string) error {
		info, err := os.Lstat(filepath.Join(a.at(dir), name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil {
			all += onDisk(info)
		}
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	return all, err
}

// errTooMany: there are more names than are looked at.
var errTooMany = errors.New("that is too much to look at all of it")

// eachName calls look for the names in a directory, in no order, until that returns an error. How many there are, somebody
// else can decide. So it reads a few at once, rests as long as it works, and gives up with an error after flatLimit or
// maxNames.
func (a *Agent) eachName(ctx context.Context, dir string, look func(name string) error) error {
	ctx, cancel := context.WithTimeout(ctx, flatLimit)
	defer cancel()
	d, err := os.Open(a.at(dir) + "/.") // which fails for anything but a directory
	if err != nil {
		return err
	}
	defer d.Close()
	began, seen := time.Now(), 0
	for {
		names, err := d.Readdirnames(500)
		for _, name := range names {
			if worked := time.Since(began); worked > usageTurn {
				select {
				case <-ctx.Done():
				case <-time.After(worked):
				}
				began = time.Now()
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if seen++; seen > maxNames {
				return fmt.Errorf("%s has more than %d files: %w", dir, maxNames, errTooMany)
			}
			if err := look(name); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// onDisk is what a file or directory takes on the disk.
func onDisk(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return info.Size()
}
