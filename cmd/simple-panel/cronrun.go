package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	cronRunUsage = "usage: simple-panel cron-run ID [SLOT]"

	// cronStopGrace is how long the command has to end after systemd has asked
	// the unit to stop. It is less than TimeoutStopSec of the unit, so that the
	// end can still be recorded.
	cronStopGrace = 3 * time.Second

	// cronSaveEvery is how often the output of a running job is written out.
	cronSaveEvery = time.Second

	// cronDrain is how long the output is read after the command has ended, in
	// case it left a process behind that holds it open.
	cronDrain = time.Second
)

// cronEnv is what cron-run works with.
type cronEnv struct {
	user, home        string
	configDir, binDir string // api.CronDir and api.SiteBinDir
}

// cronRunCommand is "simple-panel cron-run ID [SLOT]", which the unit of a job starts
// as the user of the site. SLOT is the instance of the unit if the job may overlap. uid is that of
// the process.
func cronRunCommand(uid int, args []string, stderr io.Writer) int {
	fail := func(code int, message any) int {
		fmt.Fprintf(stderr, "cron-run: %v\n", message)
		return code
	}
	if uid == 0 {
		return fail(1, "refusing to run as root")
	}
	if len(args) != 1 && len(args) != 2 {
		return fail(2, cronRunUsage)
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || id <= 0 {
		return fail(2, cronRunUsage)
	}
	slot := 0
	if len(args) == 2 {
		if slot, err = strconv.Atoi(args[1]); err != nil || slot < 1 || slot > api.MaxCronOverlap {
			return fail(2, cronRunUsage)
		}
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return fail(1, err)
	}
	if _, err := ident.ParseSiteUser(u.Username); err != nil {
		return fail(1, u.Username+" is not the user of a site")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// systemd signals every process of the unit, the command included. This one
	// stays to record how the command ended.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		<-signals
		time.AfterFunc(cronStopGrace, cancel)
	}()
	e := cronEnv{user: u.Username, home: u.HomeDir, configDir: api.CronDir, binDir: api.SiteBinDir}
	if err := e.run(ctx, id, slot); err != nil {
		return fail(1, err)
	}
	return 0
}

// run runs the job and records the result and the end of the output in the
// directory of the site, in the files of slot: see api.CronRunFile. A job runs even if that cannot be done; the error then
// makes the unit fail. It is nil once the result of the command is recorded,
// whatever it is.
func (e cronEnv) run(ctx context.Context, id int64, slot int) error {
	dir, dirErr := e.resultDir()
	if dir != nil {
		defer dir.Close()
	}

	record := api.CronRun{Start: time.Now()}
	save := func(out *cronOutput) error {
		if dirErr != nil {
			return dirErr
		}
		data, truncated := out.end()
		record.Truncated = truncated
		// Each of the two is of use without the other.
		logErr := sysrun.WriteIn(dir, filepath.Base(api.CronLogFile(id, slot)), data, 0o600, -1, -1)
		encoded, err := json.Marshal(record)
		if err == nil {
			err = sysrun.WriteIn(dir, filepath.Base(api.CronRunFile(id, slot)), encoded, 0o600, -1, -1)
		}
		return errors.Join(logErr, err)
	}
	out := &cronOutput{}

	job, err := e.job(id)
	if err != nil {
		record.Error, record.End = "the command of the job cannot be read", time.Now()
		return errors.Join(err, save(out))
	}
	record.Of = api.CronCommandID(job.Command)
	_ = save(out) // the last one tells whether the result can be recorded

	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = io.Copy(out, r) // until the end of the output, or until r is closed
	}()
	finished, saved := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(saved)
		every := time.NewTicker(cronSaveEvery)
		defer every.Stop()
		var written int64
		for first := true; ; first = false {
			// The first line is worth showing soon.
			var soon <-chan time.Time
			if first {
				soon = time.After(cronSaveEvery / 5)
			}
			select {
			case <-finished:
				return
			case <-soon:
			case <-every.C:
			}
			if n := out.length(); n != written {
				written = n
				_ = save(out) // the last one counts
			}
		}
	}()

	reserveThreads(cronThreads)
	_, err = sysrun.Exec{}.Run(ctx, sysrun.Cmd{
		Path: "/bin/bash", Args: []string{"-c", "--", job.Command},
		Dir: e.home,
		Env: []string{
			"HOME=" + e.home,
			"USER=" + e.user,
			"LANG=C.UTF-8",
			"PATH=" + filepath.Join(e.binDir, e.user) + ":/usr/local/bin:/usr/bin:/bin",
			"PHP_INI_SCAN_DIR=" + filepath.Join(e.binDir, e.user) + ":", // for mail(), before the directory of Debian
		},
		Stdout: w, MergeStderr: true,
	})
	w.Close()
	select {
	case <-read:
	case <-time.After(cronDrain):
	}
	r.Close()
	<-read
	close(finished)
	<-saved

	record.End = time.Now()
	var exit *sysrun.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		record.ExitCode, record.Signal = max(exit.Code, 0), int(exit.Signal)
	case ctx.Err() != nil:
		record.Signal = int(syscall.SIGKILL)
	default:
		record.Error = "bash could not be run"
		return errors.Join(err, save(out))
	}
	return save(out)
}

// cronThreads is enough for all that happens while a command runs.
const cronThreads = 16

// reserveThreads makes sure that the runtime has n threads to spare. A command can use up
// all tasks that its site may have. The runtime ends the program if it then wants another
// thread and gets none, and nobody would record how the command has ended.
func reserveThreads(n int) {
	var all sync.WaitGroup
	enough := make(chan struct{})
	for range n {
		all.Add(1)
		go func() {
			runtime.LockOSThread() // for itself, so that the others need more
			defer runtime.UnlockOSThread()
			all.Done()
			<-enough
		}()
	}
	all.Wait()
	close(enough) // the threads stay for whoever needs one
}

// resultDir opens the directory of the results, below that of the site. The
// process has the rights of the site, so this only keeps a mistake of its user
// from spreading files elsewhere.
func (e cronEnv) resultDir() (*os.Root, error) {
	home, err := os.OpenRoot(e.home + "/.")
	if err != nil {
		return nil, err
	}
	defer home.Close()
	if err := home.MkdirAll(api.CronResultDir, 0o700); err != nil {
		return nil, err
	}
	return home.OpenRoot(api.CronResultDir + "/.")
}

// job reads the job as the agent wrote it.
func (e cronEnv) job(id int64) (api.CronJob, error) {
	var job api.CronJob
	data, err := os.ReadFile(filepath.Join(e.configDir, e.user, api.CronJobFile(id)))
	if err != nil {
		return job, err
	}
	if err := json.Unmarshal(data, &job); err != nil {
		return job, err
	}
	return job, ident.CheckCronCommand(job.Command)
}

// cronOutput keeps the end of what a job writes, however much that is.
type cronOutput struct {
	mu   sync.Mutex
	data []byte // at most twice api.CronOutputLimit
	n    int64  // bytes written so far
}

func (o *cronOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.n += int64(len(p))
	o.data = append(o.data, p...)
	// Trimming only at twice the limit keeps the cost per byte constant.
	if len(o.data) > 2*api.CronOutputLimit {
		o.data = o.data[:copy(o.data, o.data[len(o.data)-api.CronOutputLimit:])]
	}
	return len(p), nil
}

func (o *cronOutput) length() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n
}

// end returns the last bytes and whether there were more.
func (o *cronOutput) end() (data []byte, truncated bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	start := max(0, len(o.data)-api.CronOutputLimit)
	return slices.Clone(o.data[start:]), o.n > api.CronOutputLimit
}
