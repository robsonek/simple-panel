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
// deleted file open. The first is said with the number. The second only shows in how full the disk is, see usagedisk.go.
//
// The logs of a site, and its databases, are in directories in which it can put nothing. Root reads the sizes of the
// files there, and opens none. But how many files that are, others decide: a site makes tables, and every account of the
// server makes names in /var/tmp. So all that root reads itself goes through eachName, which has a limit.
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

	// A site is counted this often, but all of them together only for usageShare of the time, see share.
	usageEvery = 6 * time.Hour
	usageShare = 0.05

	// If a disk has changed much, they are counted this often, for more of the time.
	usageHurry      = time.Hour
	usageHurryShare = 0.1

	// What has failed is tried again after usageSoon, and what was disturbed after usagePause. Each pause is twice as
	// long as the last one, up to usageEvery.
	usageSoon, usagePause = time.Hour, 10 * time.Minute

	usageLate = 24 * time.Hour // is how long a count can be due until somebody has to know

	// maxOfPart is how many directories of one part are counted: a site has one for temporary files with each of its
	// services, and one for each Redis.
	maxOfPart = 50

	// usageTurn is how long root counts before it rests for as long, as the count of a site does.
	usageTurn = 50 * time.Millisecond

	usageLockWait = time.Second

	hostRoot = "/proc/1/root" // what the server has at /. This process has a /tmp and a /var/tmp of its own
	tmpPart  = "tmp"          // a name for the service, for a part of api.UseTemporary

	// The counts of the last hours are kept, one for each day, and always the last one before the present one, however
	// long ago that is.
	usageKeptAll, usageKept = 12 * time.Hour, 31 * 24 * time.Hour
)

// Replaced by tests.
var (
	usageFirst = 3 * time.Minute // after the start of the agent, when the server may still be busy
	usageLook  = 10 * time.Minute
	usageWatch = time.Second
	flatLimit  = time.Minute // for what root reads: the names in a directory, the logs of a site, or all its databases

	// maxNames is how many names root looks at in one directory. More of them would also fill its memory, with what the
	// kernel remembers of each file.
	maxNames = 200_000

	// maxDatabases is how many of one site are counted. Each is in every count that is kept.
	maxDatabases = 1000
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

// errDisturbed: something else needs the site, so nothing was found out. errBusy is the same before anything was counted.
var errDisturbed, errBusy = errors.New("something else began to work on the site"), errors.New("something else is at work on the site")

// attempt is what this process knows about the last count of a site, also if nothing could be recorded.
type attempt struct {
	uid   int       // of the site: another one of the same name begins anew
	seen  time.Time // when the site was there for the first time, by the clock
	ended time.Time // zero if there was none
	took  time.Duration
	row   int           // how often in a row it came to nothing
	pause time.Duration // the first one after that
}

// load is how long the count of a site takes, and how often it is wanted.
type load struct{ took, every time.Duration }

// loadOf returns that for the next count. After one that came to nothing, that is one after a pause.
func loadOf(r *usageRecord, t attempt, every time.Duration) load {
	l := load{t.took, every}
	if last := r.last(); last != nil {
		l.took = max(l.took, last.Took)
	}
	if t.row > 0 {
		l.every = min(t.pause<<min(t.row-1, 10), usageEvery)
	}
	return l
}

// share divides a part of the time among sites and returns how long each has to rest between two counts. Those that
// need little get what they want, and the others share equally what is left. So a site that takes long, on purpose or
// not, is counted seldom, and keeps no other one from its turn.
func share(loads map[ident.Domain]load, part float64) map[ident.Domain]time.Duration {
	rest := map[ident.Domain]time.Duration{}
	need := func(d ident.Domain) float64 { return float64(loads[d].took) / float64(loads[d].every) }
	sites := slices.SortedFunc(maps.Keys(loads), func(a, b ident.Domain) int {
		return cmp.Or(cmp.Compare(need(a), need(b)), strings.Compare(a.String(), b.String()))
	})
	for i, site := range sites {
		get := min(need(site), part/float64(len(sites)-i))
		if rest[site] = loads[site].every; get < need(site) {
			rest[site] = time.Duration(float64(loads[site].took) / get)
		}
		part -= get
	}
	return rest
}

// due reports whether it is time to count a site again, which rests that long between two counts.
func (r *usageRecord) due(t attempt, rest time.Duration, now time.Time) bool {
	past := func(at time.Time, span time.Duration) bool {
		return at.After(now) || now.Sub(at) >= span // the clock was ahead, or it is long ago
	}
	if !t.ended.IsZero() {
		return time.Since(t.ended) >= rest // also if the clock has changed since
	}
	if r.Failed != "" && !past(r.Tried, usageSoon) {
		return false
	}
	last := r.last()
	return last == nil || past(last.Time, rest)
}

// keep adds a count, and leaves out some of those before, but never the last one.
func (r *usageRecord) keep(count api.SiteCount) {
	r.Failed, r.Tried = "", time.Time{}
	var earlier, last []api.SiteCount
	if n := len(r.Counts) - 1; n >= 0 {
		earlier = r.Counts[:n]
		if r.Counts[n].Time.Before(count.Time) { // and not from a clock that was ahead
			last = r.Counts[n:]
		}
	}
	kept := thinOut(earlier, count.Time, func(c api.SiteCount) time.Time { return c.Time }, usageKeptAll, 24*time.Hour, usageKept)
	r.Counts = append(append(kept, last...), count)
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

// countSites counts all sites that are due, one after the other. After each it looks anew who is, because with many
// large sites that takes days, and a site that was added meanwhile must not wait for the end.
func (a *Agent) countSites(ctx context.Context) error {
	records, busy := map[ident.Domain]*usageRecord{}, map[ident.Domain]bool{}
	for {
		domain, found, err := a.nextCount(records, busy)
		if err != nil || !found {
			return err
		}
		began := time.Now()
		err = a.CountSite(ctx, domain)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errBusy) {
			busy[domain] = true // nothing was done, so it is tried again at the next look
			continue
		}
		t := a.tried[domain]
		t.ended, t.took = time.Now(), time.Since(began)
		switch {
		case err == nil:
			t.row = 0
		case errors.Is(err, errDisturbed):
			t.row, t.pause = t.row+1, usagePause
		default:
			t.row, t.pause = t.row+1, usageSoon
			slog.Warn("cannot count what a site takes of the disk", "site", domain.String(), "error", err)
		}
		a.tried[domain] = t
		delete(records, domain) // there is another one now
	}
}

// nextCount returns the site that is due and waits the longest, and says from when on each count is overdue. records
// has what was read before, and those in busy are left out. What was counted before a disk has changed much is due earlier.
func (a *Agent) nextCount(records map[ident.Domain]*usageRecord, busy map[ident.Domain]bool) (next ident.Domain, found bool, err error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return next, false, err
	}
	var domains []ident.Domain
	usual, sooner := map[ident.Domain]load{}, map[ident.Domain]load{}
	now := a.now()
	for _, acct := range accts.Users {
		domain := acct.Domain
		domains = append(domains, domain)
		t := a.tried[domain]
		if t.seen.IsZero() || t.uid != acct.UID {
			t = attempt{seen: now, uid: acct.UID}
			a.tried[domain] = t
			delete(records, domain)
		}
		if records[domain] == nil {
			record, err := a.loadUsage(domain)
			if err != nil {
				slog.Error("the record of what a site takes of the disk cannot be read and starts anew", "site", domain.String(), "error", err)
				record = new(usageRecord)
			}
			records[domain] = record
		}
		usual[domain], sooner[domain] = loadOf(records[domain], t, usageEvery), loadOf(records[domain], t, usageHurry)
	}
	a.dropUsage(domains)
	rest, late := share(usual, usageShare), map[ident.Domain]time.Time{}
	soon, asked := share(sooner, usageHurryShare), a.usage.now().Asked
	slices.SortFunc(domains, func(a, b ident.Domain) int { return strings.Compare(a.String(), b.String()) })
	var waits time.Time // since when next waits, zero if it was never counted
	for _, domain := range domains {
		t, last := a.tried[domain], records[domain].last()
		since := time.Time{}
		if late[domain] = t.seen.Add(usageLate); last != nil {
			since = last.Time
			late[domain] = since.Add(rest[domain] + usageLate)
		}
		wait := rest[domain]
		if !asked.IsZero() && (last == nil || last.Time.Add(-last.Took).Before(asked)) { // it does not know what has changed
			wait = soon[domain]
		}
		if !busy[domain] && records[domain].due(t, wait, now) && (!found || since.Before(waits)) {
			next, waits, found = domain, since, true
		}
	}
	a.setLate(late)
	return next, found, nil
}

func (a *Agent) setLate(late map[ident.Domain]time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lateAt = late
}

// dropUsage removes the records of sites that are not on this server any more. The deletion of a site does that as well.
func (a *Agent) dropUsage(domains []ident.Domain) {
	maps.DeleteFunc(a.tried, func(d ident.Domain, _ attempt) bool { return !slices.Contains(domains, d) })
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
		return errBusy // it is being created or deleted
	}
	if err != nil {
		return err
	}
	began := time.Now()
	quiet, stop := a.whileFree(ctx, domain)
	if quiet.Err() != nil {
		stop()
		return cmp.Or(ctx.Err(), errBusy)
	}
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
	if count.Logs, err = a.flatSize(ctx, siteLogs(spec.Domain)); ctx.Err() != nil {
		return count, ctx.Err() // something else needs the site
	} else if err != nil {
		slog.Warn("cannot tell how large the logs of a site are", "site", spec.Domain.String(), "error", err)
		count.Unknown = append(count.Unknown, api.UseLogs)
	}
	if count.Databases, err = a.countDatabases(ctx, spec.Domain); ctx.Err() != nil {
		return count, ctx.Err()
	} else if err != nil {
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
	same, err := a.sameDisk(siteHome(spec.Domain), webDir)
	if err != nil {
		return count, err
	}
	if count.OwnDisk = !same; count.OwnDisk { // somebody has mounted one there
		dirs[api.UseFiles] = countedDir{siteHome(spec.Domain), siteHome(spec.Domain)}
	}
	unknown := func(name string) {
		if part := countedPart(name); !slices.Contains(count.Unknown, part) {
			count.Unknown = append(count.Unknown, part)
		}
	}
	// add takes what find returns. If that fails, it is not known what else there is. One that is odd is not counted.
	add := func(part, in, on string, names []string, odd int, err error) {
		if err != nil {
			slog.Warn("cannot tell what a part of a site takes", "site", spec.Domain.String(), "part", part, "error", err)
			unknown(part)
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
	names, err := a.redisDirs(ctx, user)
	if ctx.Err() != nil {
		return count, ctx.Err() // something else needs the site
	}
	add(api.UseRedis, redisDataDir, redisDataDir, names, 0, err)
	names, odd, err := a.privateDirs(ctx, hostRoot+"/var/tmp", user)
	if ctx.Err() != nil {
		return count, ctx.Err()
	}
	add(api.UseTemporary, "/var/tmp", hostRoot+"/var/tmp", names, odd, err)
	if same, err := a.sameDisk(hostRoot+"/tmp", hostRoot+"/var/tmp"); err != nil {
		add(tmpPart, "/tmp", hostRoot+"/tmp", nil, 0, err)
	} else if same { // it is in the memory by default
		names, odd, err = a.privateDirs(ctx, hostRoot+"/tmp", user)
		if ctx.Err() != nil {
			return count, ctx.Err()
		}
		add(tmpPart, "/tmp", hostRoot+"/tmp", names, odd, err)
	}

	found, err := a.countIn(ctx, uid, dirs)
	if err != nil {
		return count, err
	}
	for _, name := range found.unknown {
		unknown(name)
	}
	if !slices.Contains(count.Unknown, api.UseFiles) && found.parts[api.UseFiles].Files == 0 {
		return count, rpc.Conflict("the site has closed its own directory, so nobody can count what is in it")
	}
	for name, c := range found.parts {
		to := &count.Files
		switch countedPart(name) {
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

// countedPart returns to which part of a site a directory belongs, by its name for the service.
func countedPart(name string) string {
	name = strings.TrimRight(name, "0123456789")
	if name == tmpPart {
		return api.UseTemporary
	}
	return name
}

// sameDisk reports whether two directories are on the same disk. If one does not exist, they are not.
func (a *Agent) sameDisk(one, other string) (bool, error) {
	var devices [2]uint64
	for i, path := range []string{one, other} {
		var err error
		if _, devices[i], err = a.disk(a.at(path)); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return devices[0] == devices[1], nil
}

// redisDirs returns the names of the directories with the data of the Redis of a site, also of one that a restore has
// put aside. Only root makes names there, and there is no such place until a site has had some.
func (a *Agent) redisDirs(ctx context.Context, user string) (names []string, err error) {
	err = a.eachName(ctx, redisDataDir, func(name string) error {
		if strings.HasPrefix(name, user+"-") {
			names = append(names, name)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	slices.Sort(names)
	return names, err
}

// privateDirs returns what systemd has made in a directory for temporary files, for the services of a site, as paths in
// it. Every account of the server can make names there as well. So only what has exactly the name that systemd gives it
// and belongs to root alone counts, in which nobody else can change anything. odd is how many others look alike.
func (a *Agent) privateDirs(ctx context.Context, in, user string) (paths []string, odd int, err error) {
	alike := regexp.MustCompile(`^systemd-private-.*-sp-.*-` + regexp.QuoteMeta(user) + `[^A-Za-z0-9_]`)
	exact := regexp.MustCompile(`^systemd-private-[0-9a-f]{32}-sp-(fpm|cron|program|redis)-` + regexp.QuoteMeta(user) + `[.@-][A-Za-z0-9.@-]*$`)
	var first, reason string // of the odd ones: whoever makes many must not fill the log
	err = a.eachName(ctx, in, func(name string) (err error) {
		if !alike.MatchString(name) {
			return nil
		}
		dir := filepath.Join(in, name)
		wrong := "its name is not one of systemd"
		if exact.MatchString(name) {
			if wrong, err = a.checkOwner(dir, fs.ModeDir|0o700, 0, 0); err == nil && wrong == "" {
				wrong, err = a.checkOwner(filepath.Join(dir, "tmp"), fs.ModeDir|fs.ModeSticky|0o777, 0, 0)
			}
			if err != nil {
				return err
			}
			if there, err := a.exists(dir); err == nil && !there {
				return nil // its service has just ended
			}
		}
		if wrong == "" {
			paths = append(paths, filepath.Join(name, "tmp"))
			return nil
		}
		if odd++; odd == 1 {
			first, reason = dir, wrong
		}
		return nil
	})
	if odd > 0 {
		slog.Warn("directories look like those of the services of a site and are not, so they are not counted", "number", odd, "first", first, "reason", reason)
	}
	if err != nil {
		return nil, 0, err
	}
	slices.Sort(paths)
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
// table for that, and does not count what is free in their files. With an error, it is what was found until then.
func (a *Agent) countDatabases(ctx context.Context, domain ident.Domain) ([]api.DatabaseUse, error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, err
	}
	names := dbs.of(domain)
	if len(names) == 0 {
		return nil, nil
	}
	var tooMany error
	if len(names) > maxDatabases {
		tooMany = fmt.Errorf("the site has %d databases: %w", len(names), errTooMany)
		names = names[:maxDatabases]
	}
	ctx, cancel := context.WithTimeout(ctx, flatLimit)
	defer cancel()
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
		dir := filepath.Join(mariadbDir, name)
		same, err := a.sameDisk(dir, mariadbDir)
		if err != nil {
			return all, err
		}
		if there, err := a.exists(dir); err != nil || there && !same {
			return all, cmp.Or(err, errors.New(dir+" is not on the disk of MariaDB"))
		}
		size, err := a.flatSize(ctx, dir)
		if size.Files > 0 || err == nil {
			all = append(all, api.DatabaseUse{Name: parsed, Amount: size})
		}
		if err != nil {
			return all, err
		}
	}
	return all, tooMany
}

// flatSize returns what the files in a directory take that belongs to root or MariaDB. It opens none of them and no
// other directory. There is nothing in one that does not exist.
func (a *Agent) flatSize(ctx context.Context, dir string) (all api.Amount, err error) {
	err = a.eachName(ctx, dir, func(name string) error {
		info, err := os.Lstat(filepath.Join(a.at(dir), name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil {
			addFile(&all, info)
		}
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	return all, err
}

// errTooMany: there are more names or databases than are looked at.
var errTooMany = errors.New("that is too much to look at all of it")

// endedByLimit reports whether a count was ended by its own limit, so that what it has found is true and not all.
func endedByLimit(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errTooMany)
}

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

// diskUsage implements api.OpDiskUsage.
func (a *Agent) diskUsage(_ context.Context, req api.DiskUsageQuery, _ rpc.Progress) (api.DiskUsage, error) {
	usage := api.DiskUsage{Sites: []api.SiteUse{}}
	a.mu.Lock()
	late := a.lateAt // which is never changed
	a.mu.Unlock()
	domains, err := a.siteDomains()
	if err != nil {
		return usage, err
	}
	records := map[ident.Domain]*usageRecord{}
	for _, domain := range domains {
		if req.Site != nil && domain != *req.Site {
			continue
		}
		record, err := a.loadUsage(domain)
		site := api.SiteUse{Domain: domain}
		if err != nil {
			slog.Error("the record of what a site takes of the disk cannot be read", "site", domain.String(), "error", err)
			site.Failed = "The record of the last count cannot be read. The next one replaces it"
			record = &usageRecord{Failed: site.Failed}
		} else {
			site.Last, site.Failed, site.Tried = record.last(), record.Failed, record.Tried
		}
		if at, known := late[domain]; known {
			site.Overdue = a.now().After(at)
		}
		usage.Sites, records[domain] = append(usage.Sites, site), record
	}
	if req.Site == nil {
		now := a.usage.now()
		usage.Disks, usage.UnknownDisks, usage.Others, usage.Looked = now.Disks, now.Unknown, now.Others, now.Looked
		for i := range usage.Disks {
			if g := now.Growing[usage.Disks[i].Path]; g != nil {
				usage.Disks[i].Growing = g.explain(usage.Disks[i], records, now.Others, now.Before, a.now())
			}
		}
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
