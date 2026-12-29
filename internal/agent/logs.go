package agent

import (
	"bytes"
	"context"
	_ "embed" // for the configuration of logrotate
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	rotationPath  = "/etc/logrotate.d/simple-panel"
	rotationTimer = unitDir + "/logrotate.timer.d/simple-panel.conf"

	// rotationMarker is the name of the marker for the timer. No domain is called
	// that, because it has no dot.
	rotationMarker = "logrotate"

	// maxLogLine is how much of a line is returned, in bytes, and maxLogText how
	// much text altogether.
	maxLogLine = 4 << 10
	maxLogText = 512 << 10
)

// Replaced by tests: how many bytes of a log are searched, and for how long. A
// page waits for the answer.
var (
	logScan int64 = 64 << 20
	logTime       = 1200 * time.Millisecond
)

var (
	//go:embed templates/logrotate.conf
	rotationData []byte
	//go:embed templates/logrotate.timer.conf
	rotationTimerData []byte
)

func rotationFiles() []file {
	return []file{{path: rotationPath, data: rotationData, mode: 0o644}, {path: rotationTimer, data: rotationTimerData, mode: 0o644}}
}

// ensureLogRotation has logrotate take care of the logs. The files are not part of
// the package: nginx goes on writing when that is gone.
func (a *Agent) ensureLogRotation(ctx context.Context) error {
	write := func(f file) error {
		if err := a.ensureDir(filepath.Dir(f.path), 0o755, 0, 0); err != nil {
			return err
		}
		return a.writeFile(f)
	}
	files := rotationFiles()
	due, err := a.mustWrite(ctx, &files[0])
	if err == nil && due {
		err = write(files[0])
	}
	if err != nil {
		return err
	}
	timer := files[1]
	if due, err = a.mustWrite(ctx, &timer); err != nil {
		return err
	}
	return a.once(rotationMarker, due, func() error {
		if due {
			if err := write(timer); err != nil {
				return err
			}
		}
		if err := a.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
		return a.systemctl(ctx, "try-restart", "logrotate.timer")
	})
}

func validateLogQuery(q api.LogQuery) error {
	switch q.Kind {
	case api.LogAccess, api.LogError, api.LogPHP, api.LogCron:
	default:
		return rpc.Invalid("the log must be access, error, php or cron")
	}
	if q.Lines < 1 || q.Lines > api.MaxLogLines {
		return rpc.Invalid(fmt.Sprintf("the number of lines must be from 1 to %d", api.MaxLogLines))
	}
	if utf8.RuneCountInString(q.Contains) > api.MaxLogFilter || strings.Contains(q.Contains, "\n") {
		return rpc.Invalid(fmt.Sprintf("the text to look for must be one line of at most %d characters", api.MaxLogFilter))
	}
	return nil
}

// tailLog implements api.OpLogsTail.
func (a *Agent) tailLog(ctx context.Context, q api.LogQuery, _ rpc.Progress) (api.LogTail, error) {
	if err := validateLogQuery(q); err != nil {
		return api.LogTail{}, err
	}
	spec, uid, err := a.createdSite(q.Site)
	if err != nil {
		return api.LogTail{}, err
	}
	search := logSearch{contains: []byte(q.Contains), want: q.Lines, scan: logScan, chunk: 256 << 10, deadline: time.Now().Add(logTime)}
	if q.Kind == api.LogCron {
		return a.tailCron(ctx, spec, uid, search)
	}
	if err := a.searchLog(q.Site, q.Kind+".log", &search); err != nil {
		return api.LogTail{}, rpc.Failed("the log cannot be read", err)
	}
	return api.LogTail{Parts: []api.LogPart{search.part(0)}, Partial: search.partial, Shortened: search.shortened, AllRead: true}, nil
}

// searchLog searches a log and, if there is not enough in it, the file that was
// rotated last. logrotate may do that at any moment. Only root can put files into
// the directory, so there is no way for a site to have others read.
func (a *Agent) searchLog(domain ident.Domain, name string, search *logSearch) error {
	dir, err := os.OpenRoot(a.at(siteLogs(domain)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	var newer fs.FileInfo
	for _, name := range []string{name, name + ".1"} {
		if search.done() {
			break
		}
		f, err := sysrun.OpenRegular(dir, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if newer != nil && os.SameFile(newer, info) {
			break // it was renamed since it was opened
		}
		newer = info
		if err := search.read(f, info.Size()); err != nil {
			return err
		}
	}
	return nil
}

// tailCron returns the end of the output of every job. Its files belong to the
// site, which can also hold up whoever reads them.
func (a *Agent) tailCron(ctx context.Context, spec api.SiteSpec, uid int, search logSearch) (api.LogTail, error) {
	tail := api.LogTail{AllRead: true}
	jobs, err := a.loadCronJobs(spec.User.String())
	if err != nil {
		return tail, err
	}
	home, err := a.siteFS(spec.Domain, uid)
	if err != nil {
		return tail, err
	}
	ctx, cancel := context.WithDeadline(ctx, search.deadline)
	defer cancel()
	cut := false
	for _, job := range jobs {
		slot := 0
		if job.Overlap {
			var last *api.CronRun
			if last, slot, _ = a.lastCronRun(ctx, home, jobUnit{job.ID, true}, nil, time.Time{}); last == nil {
				// It has not run yet, or the site has made its records unreadable, and nobody knows which output is the last.
				_, err := home.ReadTail(ctx, api.CronRunFile(job.ID, slot), 0)
				tail.AllRead = tail.AllRead && errors.Is(err, fs.ErrNotExist)
			}
		}
		output, err := home.ReadTail(ctx, api.CronLogFile(job.ID, slot), api.CronOutputLimit)
		if ctx.Err() != nil {
			tail.Partial = true
			break
		}
		if err != nil {
			// Usually it has not run yet. Whatever else is there, the site has put there.
			tail.AllRead = tail.AllRead && errors.Is(err, fs.ErrNotExist)
			continue
		}
		cut = cut || len(output) >= api.CronOutputLimit // that is all that is kept of a longer one
		search.lines = nil
		if err := search.read(bytes.NewReader(output), int64(len(output))); err != nil {
			return tail, err
		}
		if len(search.lines) > 0 {
			tail.Parts = append(tail.Parts, search.part(job.ID))
		}
	}
	tail.Partial, tail.Shortened = tail.Partial || search.partial, search.shortened || cut
	return tail, nil
}

// logSearch collects the last lines of logs, going backwards.
type logSearch struct {
	contains []byte
	want     int   // so many lines are enough
	scan     int64 // so many bytes may still be read
	chunk    int   // read at once
	deadline time.Time

	lines              [][]byte // the newest first
	size               int      // of all lines
	partial, shortened bool     // see api.LogTail
}

func (s *logSearch) done() bool { return len(s.lines) >= s.want || s.partial || s.shortened }

// read goes on in a file of this size, which may be written at the same time.
// What is added meanwhile is left out.
func (s *logSearch) read(r io.ReaderAt, size int64) error {
	buf := make([]byte, s.chunk)
	var line logLine
	begun := false // there is a line that ends after what is read next
	for end := size; end > 0 && !s.done(); {
		if s.scan <= 0 || !time.Now().Before(s.deadline) {
			s.partial = true
			return nil
		}
		n := min(int64(len(buf)), end, s.scan)
		got, err := r.ReadAt(buf[:n], end-n)
		if err != nil && !errors.Is(err, io.EOF) { // it has become shorter
			return err
		}
		end -= n
		s.scan -= n
		data := buf[:got]
		for !s.done() {
			i := bytes.LastIndexByte(data, '\n')
			if rest := data[i+1:]; len(rest) > 0 {
				line.prepend(rest, s.contains)
				begun = true
			}
			if i < 0 {
				break
			}
			if begun {
				s.add(line)
			}
			line, begun, data = logLine{}, true, data[:i]
		}
	}
	if begun && !s.done() {
		s.add(line)
	}
	return nil
}

func (s *logSearch) add(line logLine) {
	if len(s.contains) > 0 && !line.matched {
		return
	}
	text := slices.Clone(line.start)
	if line.cut {
		text = append(text, "…"...)
	}
	text = append(text, '\n')
	if s.size+len(text) > maxLogText {
		s.shortened = true
		return
	}
	s.size += len(text)
	s.lines = append(s.lines, text)
}

// part returns the lines in the order of the file.
func (s *logSearch) part(job int64) api.LogPart {
	slices.Reverse(s.lines)
	return api.LogPart{Job: job, Lines: len(s.lines), Text: bytes.Join(s.lines, nil)}
}

// logLine is a line that is read from its end. A site can write one of any length,
// so only the start is kept.
type logLine struct {
	start   []byte
	cut     bool // there is more after start
	matched bool // it has the text that is looked for
}

func (l *logLine) prepend(text, contains []byte) {
	if n := len(contains); n > 0 && !l.matched {
		// What is looked for may begin in text and end in what follows.
		border := append(slices.Clone(text[max(0, len(text)-n+1):]), l.start[:min(len(l.start), n-1)]...)
		l.matched = bytes.Contains(text, contains) || bytes.Contains(border, contains)
	}
	l.cut = l.cut || len(text)+len(l.start) > maxLogLine
	start := slices.Clone(text[:min(len(text), maxLogLine)])
	l.start = append(start, l.start[:min(len(l.start), maxLogLine-len(start))]...)
}
