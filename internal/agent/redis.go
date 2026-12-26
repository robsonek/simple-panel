package agent

// A site with PHP can have instances of Redis. Each is a service of its own that runs as the user of the
// site, without any network, and that only this user reaches: see redis.service.tmpl. What is wanted
// of an instance is in a record in redisDir. Its data is in redisDataDir, in a directory of the site.
//
// An instance keeps its data on the disk in one of two ways, which it chooses at its start by its
// configuration: a log of all changes if it refuses new data when it is full, otherwise a copy now and
// then. It ignores what it has in the other way. So the configuration only changes once the running
// instance has written all that it has in the new way, see adaptRedis, and what counts for that is the
// file on the disk and never the record.
//
// The site can change what a running instance does, or put a program of its own in its place. So the
// agent asks it only through a child with the rights of the site, and takes no answer for certain.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/redis"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	redisDir     = configDir + "/redis"
	redisDataDir = stateDir + "/redis"

	// redisAside is what the directory with the data has behind its name while a restore puts the
	// databases of the site in place.
	redisAside = ".before"

	// These are what Redis calls its copy and the directory with its log.
	redisCopy = "dump.rdb"
	redisLog  = "appendonlydir"

	redisSavePoints = "900 1 300 100 60 10000"

	// redisGlance is how long an instance has for its answer to a page.
	redisGlance = 1500 * time.Millisecond
)

// Replaced by tests.
var (
	redisPatience = 5 * time.Second // for one answer during a change
	redisPoll     = 200 * time.Millisecond

	// redisCopyLimit is how long an instance may take to write all of its data.
	redisCopyLimit = 10 * time.Minute
)

func redisName(user string, name ident.RedisName) string { return user + "-" + name.String() }
func redisUnit(user string, name ident.RedisName) string { return "sp-redis-" + redisName(user, name) }
func redisData(user string, name ident.RedisName) string {
	return filepath.Join(redisDataDir, redisName(user, name))
}
func redisConfPath(user string, name ident.RedisName) string {
	return filepath.Join(redisDir, redisName(user, name)+".conf")
}
func redisRecordPath(user string, name ident.RedisName) string {
	return filepath.Join(redisDir, redisName(user, name)+".json")
}
func redisUnitPath(user string, name ident.RedisName) string {
	return filepath.Join(unitDir, redisUnit(user, name)+".service")
}

// redisMarker is that of a change of an instance: until it is gone, nobody knows whether the instance
// has read its files. No domain has a colon.
func redisMarker(user string, name ident.RedisName) string { return "redis:" + redisName(user, name) }

// redisRecord is what the agent knows about an instance. Before anything of one is deleted, Gone takes
// its place, and that goes last. So a deletion that was cut off is finished by the next change of the
// site, and its data can never come back in a new instance.
type redisRecord struct {
	api.RedisInstance
	Gone bool `json:",omitempty"`
}

func (a *Agent) loadRedisRecord(user string, name ident.RedisName) (*redisRecord, error) {
	record := new(redisRecord)
	path := redisRecordPath(user, name)
	if ok, err := a.readJSON(path, record); err != nil || !ok {
		return nil, err
	}
	if record.Name != name {
		return nil, fmt.Errorf("%s is about another instance", path)
	}
	return record, nil
}

// loadRedis returns the instances of a site. gone are those whose deletion was cut off.
func (a *Agent) loadRedis(user string) (instances []api.RedisInstance, gone []ident.RedisName, err error) {
	for _, name := range ident.RedisNames() {
		record, err := a.loadRedisRecord(user, name)
		switch {
		case err != nil:
			return nil, nil, err
		case record == nil:
		case record.Gone:
			gone = append(gone, name)
		default:
			instances = append(instances, record.RedisInstance)
		}
	}
	return instances, gone, nil
}

type redisTemplate struct {
	api.RedisInstance
	Domain                ident.Domain
	User, Unit, Slice     string
	Program, Conf, Socket string
	Data                  string
	State                 string // Data, below /var/lib
}

// redisFiles are the configuration and the unit of an instance. The site may read the first one.
func redisFiles(spec api.SiteSpec, gid int, instance api.RedisInstance) (conf, unit file) {
	user := spec.User.String()
	data := redisTemplate{
		RedisInstance: instance, Domain: spec.Domain, User: user,
		Unit: redisUnit(user, instance.Name), Slice: sliceName(user),
		Program: apt.RedisServer, Conf: redisConfPath(user, instance.Name), Socket: api.RedisSocket(spec.User, instance.Name),
		Data: redisData(user, instance.Name), State: strings.TrimPrefix(redisData(user, instance.Name), "/var/lib/"),
	}
	return file{path: data.Conf, data: render("redis.conf", data), mode: 0o640, gid: gid},
		file{path: redisUnitPath(user, instance.Name), data: render("redis.service", data), mode: 0o644}
}

// redisFilesOf are all files from templates that the instances of a site need.
func redisFilesOf(spec api.SiteSpec, gid int, instances []api.RedisInstance) []file {
	if len(instances) == 0 {
		return nil
	}
	files := []file{sliceFile(spec.Domain, spec.User.String())}
	for _, instance := range instances {
		conf, unit := redisFiles(spec, gid, instance)
		files = append(files, conf, unit)
	}
	return files
}

var (
	redisLogLine   = regexp.MustCompile(`(?m)^[ \t]*appendonly[ \t]+"?(yes|no)"?[ \t]*$`)
	redisLimitLine = regexp.MustCompile(`(?m)^[ \t]*maxmemory[ \t]+(\S+)[ \t]*$`)

	// redisOnTheFly are the lines of a configuration that a running instance can be told as well, and
	// comments.
	redisOnTheFly = regexp.MustCompile(`(?m)^(?:(?:maxmemory|maxmemory-policy|appendonly|appendfsync|save|stop-writes-on-bgsave-error) .*|#.*|)\n`)
)

// keepsLog reports whether an instance with this configuration keeps a log, see above. The last line
// counts, as for Redis.
func keepsLog(conf []byte) bool {
	all := redisLogLine.FindAllSubmatch(conf, -1)
	return len(all) > 0 && string(all[len(all)-1][1]) == "yes"
}

// sameButOnTheFly reports whether a running instance need not start again for a new configuration.
func sameButOnTheFly(present, wanted []byte) bool {
	return bytes.Equal(redisOnTheFly.ReplaceAll(present, nil), redisOnTheFly.ReplaceAll(wanted, nil))
}

// limitIn returns the last limit in a configuration, as it is written there.
func limitIn(conf []byte) string {
	all := redisLimitLine.FindAllSubmatch(conf, -1)
	if len(all) == 0 {
		return ""
	}
	return string(all[len(all)-1][1])
}

// redisClient asks one instance.
type redisClient struct {
	a      *Agent
	cred   sysrun.Cred
	socket string
	limit  time.Duration // for an answer
}

func (a *Agent) redisClient(user ident.SiteUser, uid int, name ident.RedisName, limit time.Duration) redisClient {
	return redisClient{a, sysrun.Cred{UID: uint32(uid), GID: uint32(uid)}, api.RedisSocket(user, name), limit}
}

// ask returns one answer for each command.
func (c redisClient) ask(ctx context.Context, commands ...[]string) ([]redis.Reply, error) {
	input, err := json.Marshal(commands)
	if err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	out := &limitedBuffer{limit: 8 * redis.MaxAnswers} // JSON writes some characters longer
	_, err = c.a.run.Run(limited, sysrun.Cmd{Path: panelProgram, Args: []string{redis.Command, c.socket}, Stdin: bytes.NewReader(input), Stdout: out, As: &c.cred})
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		return nil, fmt.Errorf("it has not answered within %s", c.limit)
	}
	if err != nil {
		return nil, withStderr(err)
	}
	var replies []redis.Reply
	if err := json.Unmarshal(out.content.Bytes(), &replies); err != nil || len(replies) != len(commands) {
		return nil, errors.New("its answers make no sense")
	}
	return replies, nil
}

// complaintOf returns what an instance has said instead of an answer, as an error. The site can have
// chosen the words.
func complaintOf(reply redis.Reply) error {
	text := tail(reply.Error)
	if len(text) > 200 {
		text = strings.ToValidUTF8(text[:200], "")
	}
	return fmt.Errorf("it says %q", text)
}

// set changes settings of the running instance, given as names and values.
func (c redisClient) set(ctx context.Context, settings ...string) error {
	var commands [][]string
	for pair := range slices.Chunk(settings, 2) {
		commands = append(commands, []string{"CONFIG", "SET", pair[0], pair[1]})
	}
	replies, err := c.ask(ctx, commands...)
	if err != nil {
		return err
	}
	for _, reply := range replies {
		if reply.Text() != "OK" {
			return complaintOf(reply)
		}
	}
	return nil
}

// redisFacts is what an instance says about itself.
type redisFacts struct {
	log                  bool // it keeps one, or is about to begin
	policy, save         string
	limit, used, evicted int64

	copying, logging bool // it is writing all of its data right now, to a copy or to its log
	waiting          bool // it will write it to its log, at once or after a pause that a failure has brought
	copies, logs     int64
	copyFailed       bool // the last copy
	logFailed        bool // the last attempt to write all of its data to its log
	writeFailed      bool // it could not add the last changes to its log
}

func (c redisClient) facts(ctx context.Context) (f redisFacts, err error) {
	replies, err := c.ask(ctx, []string{"CONFIG", "GET", "maxmemory", "maxmemory-policy", "appendonly", "save"}, []string{"INFO"})
	if err != nil {
		return f, err
	}
	for _, reply := range replies {
		if reply.Error != "" {
			return f, complaintOf(reply)
		}
	}
	says := map[string]string{}
	for pair := range slices.Chunk(replies[0].Values, 2) {
		if len(pair) == 2 {
			says[pair[0]] = pair[1]
		}
	}
	for line := range strings.Lines(replies[1].Text()) {
		if name, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), ":"); ok {
			says[name] = value
		}
	}
	number := func(name string) (n int64) {
		value, ok := says[name]
		n, parseErr := strconv.ParseInt(value, 10, 64)
		if !ok || parseErr != nil || n < 0 {
			err = errors.New("its answers make no sense")
		}
		return n
	}
	text := func(name string) string {
		if _, ok := says[name]; !ok {
			err = errors.New("its answers make no sense")
		}
		return says[name]
	}
	f = redisFacts{
		log: text("appendonly") == "yes", policy: text("maxmemory-policy"), save: text("save"),
		limit: number("maxmemory"), used: number("used_memory"), evicted: number("evicted_keys"),
		copying: number("rdb_bgsave_in_progress") > 0, logging: number("aof_rewrite_in_progress") > 0, waiting: number("aof_rewrite_scheduled") > 0,
		copies: number("rdb_saves"), logs: number("aof_rewrites"), copyFailed: text("rdb_last_bgsave_status") != "ok",
		logFailed: text("aof_last_bgrewrite_status") != "ok", writeFailed: text("aof_last_write_status") != "ok",
	}
	return f, err
}

// await asks again and again until done, or until all of that takes longer than redisCopyLimit.
func (c redisClient) await(ctx context.Context, done func(redisFacts) (bool, error)) error {
	limited, cancel := context.WithTimeout(ctx, redisCopyLimit)
	defer cancel()
	for {
		f, err := c.facts(limited)
		if err == nil {
			var ok bool
			if ok, err = done(f); ok {
				return nil
			}
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-limited.Done():
			return fmt.Errorf("it has not written its data within %s", redisCopyLimit)
		case <-time.After(redisPoll):
		}
	}
}

var errNotWritten = errors.New("it could not write its data. The disk may be full, or the memory may not suffice for a second process")

// beginLog has an instance keep a log, and returns once all of its data is there. A log that it has begun
// before, and could not write so far, it begins anew: otherwise it would wait for up to an hour.
func (c redisClient) beginLog(ctx context.Context, now redisFacts) error {
	var settings []string
	if now.log && now.logFailed {
		settings, now.log = []string{"appendonly", "no"}, false
	}
	if !now.log {
		if err := c.set(ctx, append(settings, "appendfsync", "everysec", "appendonly", "yes")...); err != nil {
			return err
		}
	}
	return c.await(ctx, func(f redisFacts) (bool, error) {
		switch {
		case f.logging:
			return false, nil
		case !f.log:
			return false, errors.New("it does not keep a log")
		case f.logFailed && f.logs != now.logs || f.writeFailed:
			return false, errNotWritten // it would try that again and again
		case f.waiting || f.logFailed:
			return false, nil // something else comes first, such as a copy
		}
		return true, nil
	})
}

// copyNow has an instance write a copy of all that it has.
func (c redisClient) copyNow(ctx context.Context) error {
	before := int64(-1)
	return c.await(ctx, func(f redisFacts) (bool, error) {
		switch {
		case f.copying || f.logging:
			return false, nil // Redis does one at a time
		case before >= 0 && f.copies != before && !f.copyFailed:
			return true, nil
		case before >= 0:
			return false, errNotWritten
		}
		replies, err := c.ask(ctx, []string{"BGSAVE"})
		if err == nil && replies[0].Error != "" {
			err = complaintOf(replies[0])
		}
		before = f.copies
		return false, err
	})
}

// adaptRedis brings a running instance to what is wanted of it, without its files. After that, the disk
// has all of its data as the new configuration needs it, and still as the present one does. That can
// take as long as the data is large. It can be repeated, and is quick then. copied says that there is a
// copy from a moment ago already. An instance without files is no matter of this.
//
// undo has the instance do as before.
func (a *Agent) adaptRedis(ctx context.Context, user ident.SiteUser, uid int, wanted api.RedisInstance, copied bool, p rpc.Progress) (undo func(), err error) {
	undo = func() {}
	present, err := os.ReadFile(a.at(redisConfPath(user.String(), wanted.Name)))
	if errors.Is(err, fs.ErrNotExist) {
		return undo, nil
	}
	if err != nil {
		return undo, err
	}
	if ok, err := a.exists(redisUnitPath(user.String(), wanted.Name)); err != nil || !ok {
		return undo, err
	}
	hadLog := keepsLog(present)
	changes := hadLog != wanted.Refuse || limitIn(present) != fmt.Sprintf("%dmb", wanted.MemoryMB)
	// With its present files: whatever it has on the disk, only that way it reads it.
	if err := a.startRedis(ctx, user.String(), wanted.Name, "start"); err != nil {
		if !changes {
			return undo, nil // it is started once more later, which says why it does not
		}
		return undo, err
	}
	c := a.redisClient(user, uid, wanted.Name, redisPatience)
	now, err := c.facts(ctx)
	if err == nil {
		var back func()
		undo = func() {
			// Otherwise somebody else has changed it since, and it does as he has asked.
			if after, err := os.ReadFile(a.at(redisConfPath(user.String(), wanted.Name))); err == nil && bytes.Equal(after, present) {
				back()
			}
		}
		back, err = a.adapt(ctx, c, now, user.String(), hadLog, changes, wanted, copied, p)
		if err == nil && hadLog == wanted.Refuse && (now.log != wanted.Refuse || (now.save == "") != wanted.Refuse) {
			// The site has turned on by itself what its file does not have.
			err = a.dropOtherWay(ctx, user, uid, wanted)
		}
	}
	if err == nil || isReported(err) || ctx.Err() != nil {
		return undo, err
	}
	undo = func() {}
	if !changes {
		// Its files are right. A script that never ends must not keep the other instance from being
		// changed.
		slog.Warn("an instance of Redis does not do as it is told", "unit", redisUnit(user.String(), wanted.Name), "error", err)
		p(fmt.Sprintf("Warning: Redis %s was not told its settings again: %v", wanted.Name, err))
		return undo, nil
	}
	return undo, rpc.Failed(fmt.Sprintf("Redis %s stays as it was, because %v", wanted.Name, err), err)
}

func (a *Agent) adapt(ctx context.Context, c redisClient, now redisFacts, user string, hadLog, changes bool, wanted api.RedisInstance, copied bool, p rpc.Progress) (undo func(), err error) {
	limit := int64(wanted.MemoryMB) << 20
	if wanted.Refuse && changes && now.used > limit {
		return func() {}, rpc.Conflict(fmt.Sprintf("Redis %s has %d MB in use, which is more than the %d MB that it is to have, and it is not to remove anything. Nothing was changed. Give it more memory, or delete something from it first",
			wanted.Name, (now.used+1<<20-1)>>20, wanted.MemoryMB))
	}
	undo = func() {
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*redisPatience)
		defer cancel()
		err := c.set(back, "maxmemory", strconv.FormatInt(now.limit, 10), "maxmemory-policy", now.policy, "save", now.save)
		if err == nil && !now.log {
			err = c.set(back, "appendonly", "no")
		}
		if err == nil && hadLog != wanted.Refuse { // what it has written for the other way
			err = a.dropData(back, user, wanted.Name, c.cred, map[bool]string{true: redisLog, false: redisCopy}[wanted.Refuse])
		}
		if err != nil {
			slog.Error("an instance of Redis has other settings than its file until it starts again", "socket", c.socket, "error", err)
		}
	}
	defer func() {
		if err != nil {
			undo()
			undo = func() {}
		}
	}()
	if wanted.Refuse {
		// First of all it must not remove anything any more.
		if err := c.set(ctx, "maxmemory-policy", "noeviction", "maxmemory", strconv.FormatInt(limit, 10)); err != nil {
			return undo, err
		}
		if hadLog && now.log {
			return undo, nil
		}
		p(fmt.Sprintf("Writing everything in Redis %s to the disk", wanted.Name))
		return undo, c.beginLog(ctx, now)
	}
	if err := c.set(ctx, "stop-writes-on-bgsave-error", "no", "save", redisSavePoints); err != nil {
		return undo, err
	}
	if (hadLog || now.log) && !copied {
		p(fmt.Sprintf("Writing everything in Redis %s to the disk", wanted.Name))
		if err := c.copyNow(ctx); err != nil {
			return undo, err
		}
	}
	return undo, c.set(ctx, "maxmemory", strconv.FormatInt(limit, 10), "maxmemory-policy", "allkeys-lru")
}

// dropData deletes a file or directory that an instance has left. The site owns it, so its rights are
// enough for that.
func (a *Agent) dropData(ctx context.Context, user string, name ident.RedisName, cred sysrun.Cred, left string) error {
	limited, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	_, err := a.run.Run(limited, sysrun.Cmd{Path: "/usr/bin/rm", Args: []string{"-rf", "--", filepath.Join(redisData(user, name), left)}, As: &cred})
	return withStderr(err)
}

// dropOtherWay ends the way in which an instance has kept its data before, once its new files are there,
// and deletes what that has left.
func (a *Agent) dropOtherWay(ctx context.Context, user ident.SiteUser, uid int, instance api.RedisInstance) error {
	settings, left := []string{"appendonly", "no"}, redisLog
	if instance.Refuse {
		settings, left = []string{"save", ""}, redisCopy
	}
	c := a.redisClient(user, uid, instance.Name, redisPatience)
	if err := c.set(ctx, settings...); err != nil {
		return err
	}
	return a.dropData(ctx, user.String(), instance.Name, c.cred, left)
}

// redisTrouble is the error if an instance does not start, or does not do as it is told, which a site can
// bring about. The rest of the site works without it. Whoever has asked for just that gets the error.
type redisTrouble struct{ reported *rpc.Error }

func (e redisTrouble) Error() string { return e.reported.Error() }
func (e redisTrouble) Unwrap() error { return e.reported }

// redisTroubleOf makes one of an error that is meant for the panel, and leaves others as they are.
func redisTroubleOf(err error) error {
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return redisTrouble{reported}
	}
	return err
}

// startRedis starts or restarts an instance. One with much data can take longer than anybody waits here.
func (a *Agent) startRedis(ctx context.Context, user string, name ident.RedisName, verb string) error {
	unit := redisUnit(user, name) + ".service"
	state, err := a.unitState(ctx, unit)
	if err != nil {
		return err
	}
	if verb == "start" && state.running() {
		return nil
	}
	began := time.Now()
	err = a.systemctlWithin(ctx, restartLimit, verb, unit)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if state, err := a.unitState(ctx, unit); err == nil && state.active == "activating" && !state.failing() {
			tell(ctx, fmt.Sprintf("Redis %s is still reading its data, and is ready once it has all of it", name))
			return nil
		}
	}
	return redisTrouble{rpc.Failed(fmt.Sprintf("Redis %s does not start: %s", name, a.journal(ctx, unit, began)), err)}
}

// redisWork is what somebody has asked for, and what was done for it before changeLock was taken.
type redisWork struct {
	copied map[ident.RedisName]bool // instances with a copy from a moment ago
	p      rpc.Progress
}

// syncRedis makes the instances of a site those of instances, and removes gone. All others stay as
// they are. work is nil if nobody has asked for just that: then an instance that does its work is only
// told something if its files change. own is the context for the files of the instances and ctx that for
// the slice, which others use as well. The caller has changeLock.
//
// It can be repeated after an interruption at any point.
func (a *Agent) syncRedis(ctx, own context.Context, spec api.SiteSpec, uid int, instances []api.RedisInstance, gone []ident.RedisName, work *redisWork) error {
	user := spec.User.String()
	if err := a.removeRedis(ctx, user, gone); err != nil {
		return err
	}
	if len(instances) == 0 {
		return nil
	}
	for _, dir := range []string{redisDir, redisDataDir} {
		if err := a.ensureDir(dir, 0o711, 0, 0); err != nil {
			return err
		}
	}
	slice := sliceFile(spec.Domain, user)
	if due, err := a.mustWrite(ctx, &slice); err != nil {
		return err
	} else if due {
		if err := errors.Join(a.writeFile(slice), a.reloadSlice(ctx, sliceName(user))); err != nil {
			return err
		}
	}
	var trouble []error
	for _, instance := range instances {
		err := a.settleRedis(ctx, own, spec, uid, instance, work)
		if _, ok := errors.AsType[redisTrouble](err); ok {
			trouble = append(trouble, err) // the other one can work nevertheless
		} else if err != nil {
			return err
		}
	}
	return errors.Join(trouble...)
}

// settleRedis is syncRedis for one instance that is wanted.
func (a *Agent) settleRedis(ctx, own context.Context, spec api.SiteSpec, uid int, instance api.RedisInstance, work *redisWork) error {
	user, name := spec.User.String(), instance.Name
	conf, unit := redisFiles(spec, uid, instance)
	marker := redisMarker(user, name)
	kind, err := a.unfinished(marker)
	if err != nil {
		return err
	}
	cut := kind != ""
	confDue, err := a.mustWrite(own, &conf)
	if err != nil {
		return err
	}
	unitDue, err := a.mustWrite(own, &unit)
	if err != nil {
		return err
	}
	present, err := os.ReadFile(a.at(conf.path))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fresh := err != nil
	// Somebody has changed the file so that it keeps its data in the other way. As long as his file stays,
	// so does that.
	his := !fresh && !confDue && keepsLog(present) != instance.Refuse
	if !fresh && !his && (work != nil || confDue || cut) {
		copied, p := false, rpc.Progress(func(line string) { tell(ctx, line) })
		if work != nil {
			copied, p = work.copied[name], work.p
		}
		if _, err := a.adaptRedis(ctx, spec.User, uid, instance, copied, p); err != nil {
			return redisTroubleOf(err)
		}
	}
	// Not before, because until here a refusal changes nothing.
	if err := a.recordRedis(user, redisRecord{RedisInstance: instance}); err != nil {
		return err
	}
	service := redisUnit(user, name) + ".service"
	if err := a.once(marker, confDue || unitDue, func() error {
		if confDue {
			if err := a.writeFile(conf); err != nil {
				return err
			}
		}
		if unitDue {
			if err := a.writeFile(unit); err != nil {
				return err
			}
		}
		if err := a.reloadSlice(ctx, sliceName(user)); err != nil {
			return err
		}
		state, err := a.unitState(ctx, service)
		if err != nil || !state.running() {
			return err // it reads its files when it starts
		}
		if !his && !fresh && (cut || keepsLog(present) != instance.Refuse) {
			if err := a.dropOtherWay(ctx, spec.User, uid, instance); ctx.Err() != nil {
				return ctx.Err()
			} else if err != nil {
				return redisTrouble{rpc.Failed(fmt.Sprintf("Redis %s has its new settings, but still does some of what it did before. Save it again to try once more: %v", name, err), err)}
			}
		}
		if cut || unitDue || !sameButOnTheFly(present, conf.data) && confDue {
			return a.startRedis(ctx, user, name, "restart")
		}
		return nil
	}); err != nil {
		return err
	}
	if state, err := a.unitState(ctx, service); err != nil {
		return err
	} else if !state.enabled {
		if err := a.systemctl(ctx, "enable", service); err != nil {
			return err
		}
	}
	return a.startRedis(ctx, user, name, "start")
}

func (a *Agent) recordRedis(user string, record redisRecord) error {
	if now, err := a.loadRedisRecord(user, record.Name); err == nil && now != nil && *now == record {
		return nil
	}
	return a.writeJSON(redisRecordPath(user, record.Name), record)
}

// followRedis brings the instances of a site in line with its spec, after that was applied. Trouble with
// one is no reason to go without the rest of the site.
func (a *Agent) followRedis(ctx context.Context, spec api.SiteSpec, uid int) error {
	err := a.renewRedis(ctx, spec, uid)
	if trouble, ok := errors.AsType[redisTrouble](err); ok {
		slog.Error("the Redis of a site is not as it should be", "site", spec.Domain.String(), "error", err)
		tell(ctx, "Warning: "+trouble.reported.Message)
		return nil
	}
	return err
}

// renewRedis is followRedis for a caller who tries it again if there is redisTrouble.
func (a *Agent) renewRedis(ctx context.Context, spec api.SiteSpec, uid int) error {
	instances, gone, err := a.loadRedis(spec.User.String())
	if err != nil {
		return err
	}
	return a.syncRedis(ctx, ctx, spec, uid, instances, gone, nil)
}

// removeRedis deletes instances with all of their data. It is not an error if there is nothing of them.
func (a *Agent) removeRedis(ctx context.Context, user string, names []ident.RedisName) error {
	var known []ident.RedisName
	var units []string // with a file
	for _, name := range names {
		if slices.Contains(known, name) {
			continue
		}
		there := false
		for _, path := range []string{redisRecordPath(user, name), redisConfPath(user, name), redisUnitPath(user, name), redisData(user, name), redisData(user, name) + redisAside} {
			ok, err := a.exists(path)
			if err != nil {
				return err
			}
			if there = there || ok; ok && path == redisUnitPath(user, name) {
				units = append(units, redisUnit(user, name)+".service")
			}
		}
		if there {
			known = append(known, name)
		}
	}
	if len(known) == 0 {
		return nil
	}
	if err := a.ensureDir(redisDir, 0o711, 0, 0); err != nil {
		return err
	}
	for _, name := range known {
		if err := a.recordRedis(user, redisRecord{api.RedisInstance{Name: name}, true}); err != nil {
			return err
		}
	}
	for _, verb := range []string{"stop", "disable"} {
		if len(units) == 0 {
			break
		}
		if err := a.systemctl(ctx, append([]string{verb}, units...)...); err != nil {
			return err
		}
	}
	for _, name := range known {
		for _, path := range []string{redisUnitPath(user, name), redisConfPath(user, name), markerPath(redisMarker(user, name))} {
			if err := a.remove(path); err != nil {
				return err
			}
		}
	}
	// Even if the files were gone: an interrupted attempt may not have got here.
	if err := a.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	for _, name := range known {
		// One that had to be ended stays listed as failed. This fails for the others.
		if err := a.resetFailed(ctx, redisUnit(user, name)+".service"); err != nil {
			slog.Debug("nothing to reset", "unit", redisUnit(user, name), "error", err)
		}
		// Nothing of the site can write there any more.
		for _, path := range []string{redisData(user, name), redisData(user, name) + redisAside} {
			if ok, err := a.exists(path); err != nil {
				return err
			} else if !ok {
				continue
			}
			if err := a.removeTree(ctx, path); err != nil {
				return err
			}
		}
		if err := a.remove(redisRecordPath(user, name)); err != nil {
			return err
		}
	}
	return nil
}

// redisUnitsOf returns the services of the instances of a site that have a file.
func (a *Agent) redisUnitsOf(user string) (units []string, err error) {
	for _, name := range ident.RedisNames() {
		ok, err := a.exists(redisUnitPath(user, name))
		if err != nil {
			return nil, err
		}
		if ok {
			units = append(units, redisUnit(user, name)+".service")
		}
	}
	return units, nil
}

// emptyRedis gives the instances of a site an empty directory at their next start. The previous one stays
// next to it until dropRedisAside, for returnRedis. They must not run.
func (a *Agent) emptyRedis(ctx context.Context, user string) (some bool, err error) {
	for _, name := range ident.RedisNames() {
		data := redisData(user, name)
		if ok, err := a.exists(data); err != nil {
			return some, err
		} else if !ok {
			continue
		}
		if err := a.dropAside(ctx, user, name); err != nil { // of a restore that nobody could clean up after
			return some, err
		}
		if err := os.Rename(a.at(data), a.at(data+redisAside)); err != nil {
			return some, err
		}
		some = true
	}
	return some, nil
}

// returnRedis undoes emptyRedis.
func (a *Agent) returnRedis(ctx context.Context, user string) error {
	for _, name := range ident.RedisNames() {
		data := redisData(user, name)
		if ok, err := a.exists(data + redisAside); err != nil {
			return err
		} else if !ok {
			continue
		}
		// It may still run if the site could not be stopped, and would write what it has over this.
		if err := a.systemctl(ctx, "stop", redisUnit(user, name)+".service"); err != nil {
			return err
		}
		if ok, err := a.exists(data); err != nil {
			return err
		} else if ok {
			if err := a.removeTree(ctx, data); err != nil {
				return err
			}
		}
		if err := os.Rename(a.at(data+redisAside), a.at(data)); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) dropRedisAside(ctx context.Context, user string) error {
	for _, name := range ident.RedisNames() {
		if err := a.dropAside(ctx, user, name); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) dropAside(ctx context.Context, user string, name ident.RedisName) error {
	aside := redisData(user, name) + redisAside
	if ok, err := a.exists(aside); err != nil || !ok {
		return err
	}
	return a.removeTree(ctx, aside)
}

// redisDrift adds how the instances of a site differ from what they should be.
func (a *Agent) redisDrift(ctx context.Context, spec api.SiteSpec, uid int, add func(string, error) error) error {
	user := spec.User.String()
	instances, gone, err := a.loadRedis(user)
	if err != nil {
		return err
	}
	for _, name := range gone {
		add(fmt.Sprintf("the deletion of Redis %s was interrupted", name), nil)
	}
	for _, f := range redisFilesOf(spec, uid, instances) {
		if runsPHP(spec) && f.path == slicePath(user) {
			continue // checked with the other files of PHP
		}
		if err := add(a.checkWritten(f)); err != nil {
			return err
		}
	}
	for _, instance := range instances {
		if kind, err := a.unfinished(redisMarker(user, instance.Name)); err != nil {
			return err
		} else if kind != "" {
			add(fmt.Sprintf("the last change of Redis %s was interrupted", instance.Name), nil)
		}
		unit := redisUnit(user, instance.Name) + ".service"
		state, err := a.unitState(ctx, unit)
		if err != nil {
			return err
		}
		switch {
		case state.failing():
			add(unit+" keeps failing", nil)
		case state.stopped() || !state.enabled:
			add(unit+" is not running", nil)
		}
	}
	return nil
}

func validateRedis(req api.RedisApply) error {
	if req.User != ident.DeriveSiteUser(req.Site) {
		return rpc.Invalid(fmt.Sprintf("the user of %s must be %s", req.Site, ident.DeriveSiteUser(req.Site)))
	}
	if req.Remove == nil {
		return rpc.Invalid("it is missing which instances of Redis are to go")
	}
	seen := map[ident.RedisName]bool{}
	for _, name := range req.Remove {
		seen[name] = true
	}
	for _, instance := range req.Instances {
		if seen[instance.Name] {
			return rpc.Invalid(fmt.Sprintf("Redis %s is given twice, or is to go and to stay", instance.Name))
		}
		seen[instance.Name] = true
		if instance.MemoryMB < api.MinRedisMemory || instance.MemoryMB > api.RedisMemoryLimit {
			return rpc.Invalid(fmt.Sprintf("Redis %s must have at least %d MB of memory, and at most %d MB", instance.Name, api.MinRedisMemory, api.RedisMemoryLimit))
		}
	}
	for _, name := range req.New {
		if !slices.ContainsFunc(req.Instances, func(instance api.RedisInstance) bool { return instance.Name == name }) {
			return rpc.Invalid(fmt.Sprintf("Redis %s is new, but not among the instances", name))
		}
	}
	return nil
}

// siteForRedis returns the site of a request, if it can have what that asks for.
func (a *Agent) siteForRedis(ctx context.Context, req api.RedisApply) (spec api.SiteSpec, uid int, present []api.RedisInstance, gone []ident.RedisName, err error) {
	if spec, uid, err = a.changingSite(ctx, req.Site); err != nil {
		return spec, uid, nil, nil, err
	}
	if present, gone, err = a.loadRedis(spec.User.String()); err != nil {
		return spec, uid, nil, nil, err
	}
	if len(req.Instances) > 0 && spec.PHP == nil {
		return spec, uid, nil, nil, rpc.Conflict("only a site with PHP can have Redis")
	}
	for _, instance := range present {
		if slices.Contains(req.New, instance.Name) {
			return spec, uid, nil, nil, rpc.Conflict(fmt.Sprintf("the server has Redis %s of %s already, which the panel did not know. Nothing was changed. The tab Redis shows how it is there", instance.Name, req.Site))
		}
	}
	total, _ := a.memoryMB()
	most := api.MaxRedisMemory(total)
	for _, instance := range req.Instances {
		// One that has more already keeps that, for example if the server had more before.
		had := slices.ContainsFunc(present, func(p api.RedisInstance) bool {
			return p.Name == instance.Name && p.MemoryMB >= instance.MemoryMB
		})
		if most > 0 && instance.MemoryMB > most && !had {
			return spec, uid, nil, nil, rpc.Invalid(fmt.Sprintf("Redis %s can have at most %d MB, which is half of the memory of this server", instance.Name, most))
		}
	}
	return spec, uid, present, gone, nil
}

// applyRedis implements api.OpRedisApply. Whatever can take long comes before changeLock: the packages,
// and the writing of data in another way.
func (a *Agent) applyRedis(ctx context.Context, req api.RedisApply, p rpc.Progress) (struct{}, error) {
	var none struct{}
	if err := validateRedis(req); err != nil {
		return none, err
	}
	ctx = telling(ctx, p)
	if len(req.Instances) > 0 {
		// Otherwise a server could get the packages for nothing.
		if _, _, _, _, err := a.siteForRedis(ctx, req); err != nil {
			return none, err
		}
		if states, err := a.lookAtRedis(ctx); err != nil {
			return none, err
		} else if !states.complete() {
			if err := a.oncePer("an installation of Redis was begun", maxPHP, ""); err != nil {
				return none, err
			}
		}
		if err := a.installRedis(ctx, p); err != nil {
			return none, err
		}
	}
	// Two changes of the same instance at once would each spoil what the other one waits for. This also
	// keeps restores and deletions away.
	waiting, begin := rpc.Waiting(ctx)
	release, err := lockFor(waiting, begin, func(ctx context.Context) (func(), error) { return a.lockSite(ctx, req.Site, p) })
	if err != nil {
		return none, err
	}
	defer release()
	work := &redisWork{map[ident.RedisName]bool{}, p}
	undo, err := a.prepareRedis(ctx, req, work)
	if err != nil {
		return none, err
	}
	changes, err := a.acquireSaying(ctx, changeLock, operationWait, p)
	if err != nil {
		undo()
		return none, rpc.Failed("another command is changing this server, try again in a moment", err)
	}
	defer changes()
	if err := a.setRedis(ctx, req, work); err != nil {
		undo()
		return none, err
	}
	return none, nil
}

// prepareRedis has the present instances write their data as they will need it.
func (a *Agent) prepareRedis(ctx context.Context, req api.RedisApply, work *redisWork) (undo func(), err error) {
	_, uid, present, _, err := a.siteForRedis(ctx, req)
	if err != nil {
		return nil, err
	}
	var undos []func()
	undo = func() {
		for _, undo := range undos {
			undo()
		}
	}
	for _, wanted := range req.Instances {
		if !slices.ContainsFunc(present, func(p api.RedisInstance) bool { return p.Name == wanted.Name }) {
			continue
		}
		back, err := a.adaptRedis(ctx, req.User, uid, wanted, false, work.p)
		if err != nil {
			undo()
			return nil, err
		}
		undos = append(undos, back)
		work.copied[wanted.Name] = true
	}
	return undo, nil
}

// setRedis does what a request asks for. The packages are there, and the caller has changeLock and the
// lock of the site.
func (a *Agent) setRedis(ctx context.Context, req api.RedisApply, work *redisWork) error {
	defer a.begin(req.Site)()
	spec, uid, present, gone, err := a.siteForRedis(ctx, req)
	if err != nil {
		return err
	}
	work.p("Setting up Redis for " + req.Site.String())
	// What the panel does not know must not go without a word.
	unknown := slices.DeleteFunc(present, func(p api.RedisInstance) bool {
		return slices.Contains(req.Remove, p.Name) || slices.ContainsFunc(req.Instances, func(known api.RedisInstance) bool { return known.Name == p.Name })
	})
	for _, instance := range unknown {
		work.p(fmt.Sprintf("Keeping Redis %s, which the server has and the panel does not know", instance.Name))
	}
	if len(req.Instances) > 0 {
		err = a.joinSlice(ctx, spec, uid, work.p) // the site may be from an earlier version
	}
	if err == nil {
		err = a.syncRedis(ctx, overwriting(ctx, work.p), spec, uid, req.Instances, append(gone, req.Remove...), work) // somebody has just chosen them
	}
	if err != nil && !isReported(err) {
		return rpc.Failed("cannot set up Redis, save it again", err)
	}
	return err
}

// recreateRedis brings back the instances of a site that was created anew, all of them empty. The caller
// has changeLock, and has seen to the packages, see missRedis.
func (a *Agent) recreateRedis(ctx context.Context, record *siteRecord, p rpc.Progress) {
	if len(record.Redis) == 0 {
		return
	}
	req := api.RedisApply{Site: record.Spec.Domain, User: record.Spec.User, Remove: []ident.RedisName{}}
	total, _ := a.memoryMB()
	for _, instance := range record.Redis {
		if most := api.MaxRedisMemory(total); most > 0 && instance.MemoryMB > most {
			p(fmt.Sprintf("Redis %s gets %d MB of memory instead of %d MB, because this server has less", instance.Name, most, instance.MemoryMB))
			instance.MemoryMB = most
		}
		req.Instances = append(req.Instances, instance)
	}
	if err := a.setRedis(ctx, req, &redisWork{p: p}); err != nil {
		slog.Error("the Redis of a restored site is not set up", "site", record.Spec.Domain.String(), "error", err)
		p("Warning: the site is back, but its Redis is not as it was: " + strings.TrimSuffix(plain(err), ".") + ". Save it again on the tab Redis once that is solved")
		return
	}
	p("Redis is empty now, because its data is in no backup")
}

// missRedis installs the packages for the instances in a backup. If that is not possible, the site has to
// do without them.
func (a *Agent) missRedis(ctx context.Context, record *siteRecord, p rpc.Progress) error {
	if len(record.Redis) == 0 {
		return nil
	}
	err := a.installRedis(ctx, p)
	if err == nil || ctx.Err() != nil {
		return err
	}
	slog.Error("a site is restored without its Redis", "site", record.Spec.Domain.String(), "error", err)
	p("Warning: the site is restored without its Redis: " + strings.TrimSuffix(plain(err), ".") + ". Add it again on the tab Redis once that is solved")
	record.Redis = nil
	return nil
}

// redisStatus implements api.OpRedisStatus.
func (a *Agent) redisStatus(ctx context.Context, ref api.SiteRef, _ rpc.Progress) (api.RedisStatus, error) {
	status := api.RedisStatus{Instances: []api.RedisInstanceStatus{}}
	version, err := a.redisVersion(ctx)
	if err != nil {
		slog.Warn("cannot tell which version of Redis is installed", "error", err)
	}
	status.Version, status.Unclear = version, err != nil
	spec, uid, err := a.createdSite(ref.Domain)
	if isReported(err) {
		return status, nil // the site is not on the server yet
	}
	if err != nil {
		return status, err
	}
	instances, _, err := a.loadRedis(spec.User.String())
	if err != nil || len(instances) == 0 {
		return status, err
	}
	var units []string
	for _, instance := range instances {
		units = append(units, redisUnit(spec.User.String(), instance.Name)+".service")
	}
	shown, err := a.showUnits(ctx, "Id,LoadState,ActiveState,SubState,UnitFileState", units)
	if err != nil {
		return status, rpc.Failed("systemd does not tell how Redis is", err)
	}
	status.Instances = make([]api.RedisInstanceStatus, len(instances))
	var all sync.WaitGroup
	for i, instance := range instances {
		one := &status.Instances[i]
		one.RedisInstance, one.Socket = instance, api.RedisSocket(spec.User, instance.Name)
		one.State, _ = serviceState(shown[units[i]])
		if one.State != api.ServiceRuns {
			one.Problem = notRunning(one.State, units[i])
			continue
		}
		all.Go(func() {
			facts, err := a.redisClient(spec.User, uid, instance.Name, redisGlance).facts(ctx)
			if err != nil {
				slog.Debug("an instance of Redis gives no answer", "unit", units[i], "error", err)
				one.Problem = "It runs, but gives no answer that makes sense: " + tail(err.Error()) + ". A long script of the site can be the reason."
				return
			}
			facts.describe(one)
		})
	}
	all.Wait()
	return status, nil
}

func notRunning(state, unit string) string {
	switch state {
	case api.ServiceStarting:
		return "It is reading its data and takes nothing yet."
	case api.ServiceMissing:
		return "It is not set up on the server. Save it again."
	}
	return "It does not run. To see why, run on the server: sudo journalctl -u " + unit
}

// describe fills in what an instance says about itself.
func (f redisFacts) describe(status *api.RedisInstanceStatus) {
	status.UsedBytes, status.LimitBytes, status.Evicted = f.used, f.limit, f.evicted
	status.Refusing = f.policy == "noeviction" && f.limit > 0 && f.used >= f.limit
	var problems []string
	if f.log && f.writeFailed {
		status.Refusing = true
		problems = append(problems, "It cannot write to the disk, and takes no new data until it can. The disk may be full.")
	}
	if !f.log && f.copyFailed {
		problems = append(problems, "Its last copy to the disk has failed, so it would lose what came since the one before. The disk may be full, or the memory may not suffice for a second process.")
	}
	policy := map[bool]string{true: "noeviction", false: "allkeys-lru"}[status.Refuse]
	if f.log != status.Refuse || f.policy != policy || f.limit != int64(status.MemoryMB)<<20 {
		problems = append(problems, "The site has given it other settings, which hold until it starts again. To have yours back at once, save it again.")
	}
	status.Problem = strings.Join(problems, " ")
}
