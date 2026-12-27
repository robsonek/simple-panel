package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// How much of the disk each site takes is counted by "simple-panel fsop usage", in a service of its own. It has the
// rights of the site, sees nothing but the directories of that one, in another place and read-only, and has little
// memory: what the kernel remembers of a million files would otherwise take that of the sites. No process of the site
// can reach it, because those have namespaces of their own for processes. A site can still close a directory or keep a
// deleted file open. The first is said with the number. The second only shows in how full the disk is.
//
// The logs of a site, and its databases, are in directories in which it can put nothing. Root reads the sizes of the
// files there, and opens none.
//
// A count takes no lock while it runs, and ends as soon as somebody holds siteLock, for a backup, a restore or a
// deletion. Only to write what it has found it takes that lock itself, for a moment, so that nothing stays of a site
// that has gone.

const (
	usageDir  = stateDir + "/usage" // a file for each site
	usageUnit = "simple-panel-usage.service"

	// usageSandbox is where the service sees the directories of the site.
	usageSandbox = "/var/count"

	mariadbDir = "/var/lib/mysql"

	usageLimit = 30 * time.Minute // for the directories of one site
	flatLimit  = time.Minute      // for its logs, or for one database

	// A site is counted this often, but each takes at most 1 % of the time: usageRest times as long as a count took nobody
	// begins with the next one. What has failed is tried again after usageSoon.
	usageEvery, usageRest = 6 * time.Hour, 100
	usageSoon             = time.Hour

	// maxOfPart is how many directories of one part are counted: a site has one for temporary files with each of its
	// services, and one for each Redis.
	maxOfPart = 50

	usageLockWait = time.Second

	hostRoot = "/proc/1/root" // what the server has at /. This process has a /tmp and a /var/tmp of its own

	usageKeptAll, usageKept = 12 * time.Hour, 9 * 24 * time.Hour
)

// Replaced by tests.
var (
	usageFirst = 3 * time.Minute // after the start of the agent, when the server may still be busy
	usageLook  = 10 * time.Minute
	usageWatch = time.Second
)

func usagePath(domain ident.Domain) string { return filepath.Join(usageDir, domain.String()+".json") }

// usageRecord is what is known about a site.
type usageRecord struct {
	Counts []api.SiteCount // the newest last
	Tried  time.Time       `json:",omitzero"`
	Failed string          `json:",omitempty"`
}

func (r *usageRecord) last() *api.SiteCount {
	if len(r.Counts) == 0 {
		return nil
	}
	return &r.Counts[len(r.Counts)-1]
}

func (a *Agent) loadUsage(domain ident.Domain) (*usageRecord, error) {
	record := new(usageRecord)
	if _, err := a.readJSON(usagePath(domain), record); err != nil {
		return record, err
	}
	err := ident.RequireSet(record)
	if err == nil && slices.ContainsFunc(record.Counts, func(c api.SiteCount) bool { return !c.Sound() }) {
		err = errors.New("it has numbers below 0")
	}
	if err != nil {
		err = fmt.Errorf("%s: %w", usagePath(domain), err)
	}
	return record, err
}

// errDisturbed: something else needs the site, so nothing was found out.
var errDisturbed = errors.New("something else is at work on the site")

// due reports whether it is time to count a site again.
func (r *usageRecord) due(now time.Time) bool {
	past := func(t time.Time, span time.Duration) bool {
		return t.After(now) || now.Sub(t) >= span // the clock was ahead, or it is long ago
	}
	if r.Failed != "" && !past(r.Tried, usageSoon) {
		return false
	}
	last := r.last()
	return last == nil || past(last.Time, max(usageEvery, usageRest*last.Took))
}

// keep adds a count. Those of the last hours stay, and of those before one for each half of a day.
func (r *usageRecord) keep(count api.SiteCount) {
	r.Failed, r.Tried = "", time.Time{}
	r.Counts = append(thinOut(r.Counts, count.Time, func(c api.SiteCount) time.Time { return c.Time }, usageKeptAll, 12*time.Hour, usageKept), count)
}

// thinOut leaves out what is older than all, except for the first of each span until most. What comes from a clock that
// was ahead goes as well. The spans begin at fixed times: counted from now, they would move on, and nothing would
// ever become old.
func thinOut[T any](from []T, now time.Time, of func(T) time.Time, all, span, most time.Duration) []T {
	var kept []T
	var last time.Time // the span of the last one
	for _, one := range from {
		t := of(one)
		age := now.Sub(t)
		if age <= 0 || age >= most || age > all && t.Truncate(span).Equal(last) {
			continue
		}
		last = t.Truncate(span)
		kept = append(kept, one)
	}
	return kept
}

// KeepUsage counts the sites until ctx ends.
func (a *Agent) KeepUsage(ctx context.Context) {
	// One that an agent has left behind that was killed would keep the first count from its start.
	a.stopCount(ctx)
	for wait := usageFirst; ; wait = usageLook {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err := a.countSites(ctx); err != nil && ctx.Err() == nil {
			slog.Error("cannot count what the sites take of the disk", "error", err)
		}
	}
}

// countSites counts all sites that are due, one after the other.
func (a *Agent) countSites(ctx context.Context) error {
	domains, err := a.siteDomains()
	if err != nil {
		return err
	}
	a.dropUsage(domains)
	type site struct {
		domain ident.Domain
		last   time.Time
	}
	var due []site
	for _, domain := range domains {
		record, err := a.loadUsage(domain)
		if err != nil {
			slog.Error("the record of what a site takes of the disk cannot be read and starts anew", "site", domain.String(), "error", err)
			record = new(usageRecord)
		}
		// Also if nothing could be recorded, for example because the disk is full, a site is not counted all the time.
		if tried, ok := a.tried[domain]; !record.due(a.now()) || ok && time.Since(tried.ended) < max(usageSoon, usageRest*tried.took) {
			continue
		}
		of := site{domain: domain}
		if last := record.last(); last != nil {
			of.last = last.Time
		}
		due = append(due, of)
	}
	// The one that waits the longest comes first, or the last ones would never have their turn.
	slices.SortStableFunc(due, func(a, b site) int { return a.last.Compare(b.last) })
	for _, site := range due {
		began := time.Now()
		err := a.CountSite(ctx, site.domain)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errDisturbed) {
			continue // at the next look
		}
		a.tried[site.domain] = usageAttempt{time.Now(), time.Since(began)}
		if err != nil {
			slog.Warn("cannot count what a site takes of the disk", "site", site.domain.String(), "error", err)
		}
	}
	return nil
}

// usageAttempt is when a site was last counted by this process, and how long that took.
type usageAttempt struct {
	ended time.Time
	took  time.Duration
}

// dropUsage removes the records of sites that are not on this server any more. The deletion of a site does that as well.
func (a *Agent) dropUsage(domains []ident.Domain) {
	maps.DeleteFunc(a.tried, func(d ident.Domain, _ usageAttempt) bool { return !slices.Contains(domains, d) })
	files, err := os.ReadDir(a.at(usageDir))
	if err != nil {
		return // there is none yet, or the next to write one says why
	}
	for _, f := range files {
		name, _ := strings.CutSuffix(f.Name(), ".json")
		if slices.ContainsFunc(domains, func(d ident.Domain) bool { return d.String() == name }) {
			continue
		}
		if err := a.remove(filepath.Join(usageDir, f.Name())); err != nil {
			slog.Warn("cannot remove what a site has taken of the disk that is gone", "file", f.Name(), "error", err)
		}
	}
}

// CountSite counts one site now and records that. Only countSites calls it, and the tests in a VM.
func (a *Agent) CountSite(ctx context.Context, domain ident.Domain) error {
	spec, uid, err := a.createdSite(domain)
	if _, incomplete := errors.AsType[*rpc.Error](err); incomplete {
		return errDisturbed // it is being created or deleted
	}
	if err != nil {
		return err
	}
	began := time.Now()
	quiet, stop := a.whileFree(ctx, domain)
	count, countErr := a.countParts(quiet, spec, uid)
	disturbed := quiet.Err() != nil
	stop()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if disturbed {
		return errDisturbed
	}
	release, err := a.acquireWithin(ctx, siteLock(domain), usageLockWait)
	if err != nil {
		return errDisturbed
	}
	defer release()
	if _, now, err := a.createdSite(domain); err != nil || now != uid {
		return errDisturbed // it is another one, or none
	}
	record, err := a.loadUsage(domain)
	if err != nil {
		record = new(usageRecord) // which countSites has said
	}
	if countErr != nil {
		record.Failed, record.Tried = plain(countErr), a.now().UTC()
	} else {
		count.Time, count.Took = a.now().UTC(), time.Since(began).Round(time.Millisecond)
		record.keep(count)
	}
	if err := os.MkdirAll(a.at(usageDir), 0o700); err != nil {
		return errors.Join(countErr, err)
	}
	return errors.Join(countErr, a.writeJSON(usagePath(domain), record))
}

// whileFree returns a context that ends when somebody holds the lock of a site. The caller must call stop, after which
// nobody here looks at the lock any more, so that it can be taken.
func (a *Agent) whileFree(ctx context.Context, domain ident.Domain) (free context.Context, stop func()) {
	free, cancel := context.WithCancel(ctx)
	look := func() bool {
		held, err := a.isHeld(siteLock(domain))
		if err != nil {
			slog.Warn("cannot tell whether something is at work on a site, so it is not counted", "site", domain.String(), "error", err)
		}
		return err == nil && !held
	}
	if !look() {
		cancel()
		return free, cancel
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-free.Done():
				return
			case <-time.After(usageWatch):
			}
			if !look() {
				cancel()
				return
			}
		}
	}()
	return free, func() { cancel(); <-ended }
}

func (a *Agent) countParts(ctx context.Context, spec api.SiteSpec, uid int) (api.SiteCount, error) {
	count, err := a.countDirectories(ctx, spec, uid)
	if err != nil {
		return count, err
	}
	if count.Logs, err = a.flatSize(ctx, siteLogs(spec.Domain)); err != nil {
		slog.Warn("cannot tell how large the logs of a site are", "site", spec.Domain.String(), "error", err)
		count.Unknown = append(count.Unknown, api.UseLogs)
	}
	if count.Databases, err = a.countDatabases(ctx, spec.Domain); err != nil {
		slog.Warn("cannot tell how large the databases of a site are", "site", spec.Domain.String(), "error", err)
		count.Unknown = append(count.Unknown, api.UseDatabases)
	}
	return count, nil
}

// countedDir is a directory for the service that counts.
type countedDir struct {
	path string // for systemd, which mounts it as root
	on   string // a directory on the same disk that this process sees
}

// countDirectories counts what the site itself can write to.
func (a *Agent) countDirectories(ctx context.Context, spec api.SiteSpec, uid int) (count api.SiteCount, err error) {
	user := spec.User.String()
	dirs := map[string]countedDir{api.UseFiles: {siteHome(spec.Domain), webDir}}
	// add takes what find returns. If that fails, it is not known what else there is. One that is odd is not counted.
	add := func(part, in, on string, names []string, odd int, err error) {
		if err != nil {
			slog.Warn("cannot tell what a part of a site takes", "site", spec.Domain.String(), "part", part, "error", err)
			count.Unknown = append(count.Unknown, part)
			return
		}
		if more := len(names) - maxOfPart; more > 0 {
			odd, names = odd+more, names[:maxOfPart]
		}
		count.Unseen += int64(odd)
		for i, name := range names {
			dirs[part+strconv.Itoa(i)] = countedDir{filepath.Join(in, name), on}
		}
	}
	names, err := a.redisDirs(user)
	add(api.UseRedis, redisDataDir, redisDataDir, names, 0, err)
	names, odd, err := a.privateDirs(hostRoot+"/var/tmp", user)
	add(api.UseTemporary, "/var/tmp", hostRoot+"/var/tmp", names, odd, err)

	found, err := a.countIn(ctx, uid, dirs)
	if err != nil {
		return count, err
	}
	for _, name := range found.unknown {
		if part := strings.TrimRight(name, "0123456789"); !slices.Contains(count.Unknown, part) {
			count.Unknown = append(count.Unknown, part)
		}
	}
	if !slices.Contains(count.Unknown, api.UseFiles) && found.parts[api.UseFiles].Files == 0 {
		return count, rpc.Conflict("the site has closed its own directory, so nobody can count what is in it")
	}
	for name, c := range found.parts {
		to := &count.Files
		switch strings.TrimRight(name, "0123456789") {
		case api.UseRedis:
			to = &count.Redis
		case api.UseTemporary:
			to = &count.Temporary
		}
		to.Bytes, to.Files = to.Bytes+c.Bytes, to.Files+c.Files
	}
	count.Unseen, count.Late = count.Unseen+found.unseen, found.late
	return count, nil
}

// redisDirs returns the names of the directories with the data of the Redis of a site, also of one that a restore has
// put aside. Only root makes names there, and there is no such place until a site has had some.
func (a *Agent) redisDirs(user string) (names []string, err error) {
	entries, err := os.ReadDir(a.at(redisDataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), user+"-") {
			names = append(names, e.Name())
		}
	}
	return names, err
}

// privateDirs returns what systemd has made in a directory for temporary files, for the services of a site, as paths in
// it. Every account of the server can make names there as well. So only what has exactly the name that systemd gives it
// and belongs to root alone counts, in which nobody else can change anything. odd is how many others look alike.
func (a *Agent) privateDirs(in, user string) (paths []string, odd int, err error) {
	entries, err := os.ReadDir(a.at(in))
	if err != nil {
		return nil, 0, err
	}
	alike := regexp.MustCompile(`^systemd-private-.*-sp-.*-` + regexp.QuoteMeta(user) + `[^A-Za-z0-9_]`)
	exact := regexp.MustCompile(`^systemd-private-[0-9a-f]{32}-sp-(fpm|cron|program|redis)-` + regexp.QuoteMeta(user) + `[.@-][A-Za-z0-9.@-]*$`)
	for _, e := range entries {
		if !alike.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(in, e.Name())
		wrong := "its name is not one of systemd"
		if exact.MatchString(e.Name()) {
			if wrong, err = a.checkOwner(dir, fs.ModeDir|0o700, 0, 0); err == nil && wrong == "" {
				wrong, err = a.checkOwner(filepath.Join(dir, "tmp"), fs.ModeDir|fs.ModeSticky|0o777, 0, 0)
			}
			if err != nil {
				return nil, 0, err
			}
			if there, err := a.exists(dir); err == nil && !there {
				continue // its service has just ended
			}
		}
		if wrong != "" {
			slog.Warn("a directory looks like one of the services of a site and is not, so it is not counted", "directory", dir, "reason", wrong)
			odd++
			continue
		}
		paths = append(paths, filepath.Join(e.Name(), "tmp"))
	}
	return paths, odd, nil
}

// usageService are the properties of the service that counts, besides the user and the directories. With PartOf it ends
// when the agent is stopped. An agent that starts ends one that was left behind, see KeepUsage. The limits for the
// memory include what the kernel remembers of the files; without MemorySwapMax it would write that of the program to the
// disk instead of slowing the count down.
var usageService = append(slices.Clone(background),
	"PartOf=simple-panel-agent.service", "RuntimeMaxSec="+strconv.Itoa(int((usageLimit+5*time.Minute).Seconds())),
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

// plainPath matches what systemd reads as one path: spaces, colons, quotes, backslashes and percent signs mean something
// in the property with the directories.
var plainPath = regexp.MustCompile(`^(/[A-Za-z0-9._@-]+)+$`)

// countIn runs the service for directories of a site, by the names that they have in it.
func (a *Agent) countIn(ctx context.Context, uid int, dirs map[string]countedDir) (*foundUsage, error) {
	args := []string{"--quiet", "--collect", "--wait", "--pipe", "--unit=" + usageUnit, "--service-type=exec", "--property=User=" + strconv.Itoa(uid), "--property=Group=" + strconv.Itoa(uid)}
	for _, property := range usageService {
		args = append(args, "--property="+property)
	}
	names := slices.Sorted(maps.Keys(dirs))
	most := map[string]int64{}
	for _, name := range names {
		if !plainPath.MatchString(dirs[name].path) {
			return nil, fmt.Errorf("%q is no path for systemd", dirs[name].path)
		}
		if _, total, err := a.space(a.at(dirs[name].on)); err != nil {
			return nil, err
		} else {
			most[name] = int64(min(total, 1<<62))
		}
		optional := "-" // it can have gone since
		if name == api.UseFiles {
			optional = ""
		}
		args = append(args, "--property=BindReadOnlyPaths="+optional+dirs[name].path+":"+usageSandbox+"/"+name)
	}
	args = append(append(args, "--", panelProgram, "fsop", "usage", usageSandbox, ".", strconv.Itoa(int(usageLimit.Seconds()))), names...)
	limited, cancel := context.WithTimeout(ctx, usageLimit+6*time.Minute)
	defer cancel()
	res, err := a.run.Run(limited, sysrun.Cmd{Path: systemdRun, Args: args})
	if err != nil {
		// Without systemd-run, or if that has only given up, the service would go on, and keep the next one from its start.
		a.stopCount(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("the count has failed: %w", withStderr(err))
	}
	return readUsage(res.Stdout, names, most)
}

// foundUsage is what the service says.
type foundUsage struct {
	parts   map[string]api.Amount
	unknown []string // those whose numbers are larger than their disk
	unseen  int64
	late    bool
}

// readUsage reads what "simple-panel fsop usage" has written about the directories with these names. most is how large
// the disk of each is. Whatever makes no sense is an error.
func readUsage(out string, names []string, most map[string]int64) (*foundUsage, error) {
	found := &foundUsage{parts: map[string]api.Amount{}}
	odd := errors.New("what the count says makes no sense")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(names)+1 {
		return nil, odd
	}
	for i, name := range names {
		fields := strings.Fields(lines[i])
		if len(fields) == 2 && fields[0] == name && fields[1] == "-" {
			continue
		}
		if len(fields) != 4 || fields[0] != name {
			return nil, odd
		}
		var numbers [3]int64
		for i := range numbers {
			n, err := strconv.ParseInt(fields[i+1], 10, 64)
			if err != nil || n < 0 {
				return nil, odd
			}
			numbers[i] = n
		}
		found.unseen += min(numbers[2], 1<<40)
		if max(numbers[0], numbers[1]) > most[name] { // also if files share their blocks, as copies do on some file systems
			found.unknown = append(found.unknown, name)
			continue
		}
		found.parts[name] = api.Amount{Bytes: numbers[0], Files: numbers[1]}
	}
	switch lines[len(names)] {
	case "late":
		found.late = true
	case "done":
	default:
		return nil, odd
	}
	return found, nil
}

// countDatabases returns what the files of the databases of a site take. MariaDB could say it as well, but opens every
// table for that, and does not count what is free in their files.
func (a *Agent) countDatabases(ctx context.Context, domain ident.Domain) ([]api.DatabaseUse, error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, err
	}
	names := dbs.of(domain)
	if len(names) == 0 {
		return nil, nil
	}
	// Without its own database, this is not where MariaDB has its data. Otherwise one that is missing is gone.
	if ok, err := a.exists(filepath.Join(mariadbDir, "mysql")); err != nil || !ok {
		return nil, cmp.Or(err, errors.New("MariaDB does not have its data in "+mariadbDir))
	}
	var all []api.DatabaseUse
	for _, name := range names {
		parsed, err := ident.ParseDBName(name)
		if err != nil {
			return nil, err
		}
		size, err := a.flatSize(ctx, filepath.Join(mariadbDir, name))
		if err != nil {
			return nil, err
		}
		all = append(all, api.DatabaseUse{Name: parsed, Amount: size})
	}
	return all, nil
}

// flatSize returns what the files in a directory take that belongs to root or MariaDB. It opens none of them and no
// other directory. There is nothing in one that does not exist.
func (a *Agent) flatSize(ctx context.Context, dir string) (all api.Amount, err error) {
	ctx, cancel := context.WithTimeout(ctx, flatLimit)
	defer cancel()
	d, err := os.Open(a.at(dir) + "/.") // which fails for anything but a directory
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return all, err
	}
	defer d.Close()
	for {
		if ctx.Err() != nil {
			return all, ctx.Err()
		}
		files, err := d.ReadDir(500)
		for _, f := range files {
			info, err := f.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return all, err
			}
			addFile(&all, info)
		}
		if errors.Is(err, io.EOF) {
			return all, nil
		}
		if err != nil {
			return all, err
		}
	}
}

// diskUsage implements api.OpDiskUsage.
func (a *Agent) diskUsage(_ context.Context, _ struct{}, _ rpc.Progress) (api.DiskUsage, error) {
	usage := api.DiskUsage{Sites: []api.SiteUse{}}
	domains, err := a.siteDomains()
	if err != nil {
		return usage, err
	}
	for _, domain := range domains {
		record, err := a.loadUsage(domain)
		site := api.SiteUse{Domain: domain}
		if err != nil {
			slog.Error("the record of what a site takes of the disk cannot be read", "site", domain.String(), "error", err)
			site.Failed = "The record of the last count cannot be read. The next one replaces it"
		} else {
			site.Last, site.Failed, site.Tried = record.last(), record.Failed, record.Tried
		}
		usage.Sites = append(usage.Sites, site)
	}
	return usage, nil
}

// addFile adds what a file or directory takes on the disk.
func addFile(all *api.Amount, info fs.FileInfo) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		all.Bytes += st.Blocks * 512
	}
	all.Files++
}
