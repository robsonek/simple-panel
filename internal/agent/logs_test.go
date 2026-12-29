package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

func (s *server) tail(q api.LogQuery) api.LogTail {
	s.t.Helper()
	tail, err := s.tailLog(s.t.Context(), q, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return tail
}

// text returns the only part of a result.
func text(t *testing.T, tail api.LogTail) string {
	t.Helper()
	if len(tail.Parts) != 1 || tail.Parts[0].Job != 0 {
		t.Fatalf("parts %+v", tail.Parts)
	}
	if got := bytes.Count(tail.Parts[0].Text, []byte("\n")); got != tail.Parts[0].Lines {
		t.Errorf("%d lines, but it says %d", got, tail.Parts[0].Lines)
	}
	return string(tail.Parts[0].Text)
}

// numbered returns lines "PREFIX 1" to "PREFIX n".
func numbered(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s %d\n", prefix, i+1)
	}
	return b.String()
}

func TestTailLog(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	dir := "/var/log/simple-panel/sites/a.test/"
	for kind, name := range map[string]string{api.LogAccess: "access.log", api.LogError: "error.log", api.LogPHP: "php.log"} {
		s.write(dir+name, numbered(kind, 5000))
		tail := s.tail(api.LogQuery{Site: spec.Domain, Kind: kind, Lines: 2})
		if got, want := text(t, tail), kind+" 4999\n"+kind+" 5000\n"; got != want || tail.Partial || tail.Shortened || !tail.AllRead {
			t.Errorf("%s: %q, want %q, %+v", kind, got, want, tail)
		}
		if got := text(t, s.tail(api.LogQuery{Site: spec.Domain, Kind: kind, Lines: api.MaxLogLines})); got != numbered(kind, 5000)[strings.Index(numbered(kind, 5000), kind+" 3001\n"):] {
			t.Errorf("%s: 2000 lines are %d bytes from %.20q", kind, len(got), got)
		}
	}
	// Text and not a pattern. Upper and lower case differ.
	s.write(dir+"access.log", "a.b\naxb\nA.B\n[a.b] (x*\nlast (x*")
	for contains, want := range map[string]string{
		"a.b": "a.b\n[a.b] (x*\n", "(x*": "[a.b] (x*\nlast (x*\n", ".*": "", "\\": "", "A": "A.B\n", "": "a.b\naxb\nA.B\n[a.b] (x*\nlast (x*\n",
	} {
		if got := text(t, s.tail(api.LogQuery{Site: spec.Domain, Kind: api.LogAccess, Contains: contains, Lines: 10})); got != want {
			t.Errorf("%q: %q, want %q", contains, got, want)
		}
	}
	// No file, for example of a site that never had PHP.
	if err := os.Remove(s.at(dir + "php.log")); err != nil {
		t.Fatal(err)
	}
	if got := text(t, s.tail(api.LogQuery{Site: spec.Domain, Kind: api.LogPHP, Lines: 10})); got != "" {
		t.Errorf("without a file: %q", got)
	}
}

// Right after a rotation the lines of interest are in the file before.
func TestTailLogGoesOnInTheRotatedFile(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	path := "/var/log/simple-panel/sites/a.test/access.log"
	q := api.LogQuery{Site: spec.Domain, Kind: api.LogAccess, Lines: 4}
	s.write(path+".1", numbered("old", 10))
	s.write(path, "new 1\nnew 2\n")
	if got, want := text(t, s.tail(q)), "old 9\nold 10\nnew 1\nnew 2\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	q.Contains = "0"
	if got := text(t, s.tail(q)); got != "old 10\n" {
		t.Errorf("filtered: %q", got)
	}
	// In the middle of the rotation: renamed, and the new one not created yet.
	q.Contains = ""
	if err := os.Remove(s.at(path)); err != nil {
		t.Fatal(err)
	}
	if got, want := text(t, s.tail(q)), "old 7\nold 8\nold 9\nold 10\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	// Renamed after it was opened: no line comes twice.
	if err := os.Link(s.at(path+".1"), s.at(path)); err != nil {
		t.Fatal(err)
	}
	q.Lines = 100
	if got := text(t, s.tail(q)); got != numbered("old", 10) {
		t.Errorf("the same file twice: %q", got)
	}
}

func TestTailLogRefusals(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	good := api.LogQuery{Site: spec.Domain, Kind: api.LogAccess, Lines: 10}
	for name, change := range map[string]func(*api.LogQuery){
		"kind":            func(q *api.LogQuery) { q.Kind = "../b.test/access" },
		"no kind":         func(q *api.LogQuery) { q.Kind = "" },
		"no lines":        func(q *api.LogQuery) { q.Lines = 0 },
		"too many":        func(q *api.LogQuery) { q.Lines = api.MaxLogLines + 1 },
		"a long filter":   func(q *api.LogQuery) { q.Contains = strings.Repeat("ż", api.MaxLogFilter+1) },
		"a line break":    func(q *api.LogQuery) { q.Contains = "a\nb" },
		"no such site":    func(q *api.LogQuery) { q.Site = domain(t, "b.test") },
		"an endless name": func(q *api.LogQuery) { q.Site = domain(t, strings.Repeat("a.", 124)+"test") },
	} {
		q := good
		change(&q)
		_, err := s.tailLog(t.Context(), q, nil)
		var reported *rpc.Error
		if !errors.As(err, &reported) || reported.Code == rpc.CodeFailed {
			t.Errorf("%s: %v", name, err)
		}
	}
	good.Contains = strings.Repeat("ż", api.MaxLogFilter)
	if _, err := s.tailLog(t.Context(), good, nil); err != nil {
		t.Errorf("a filter of the greatest length: %v", err)
	}
	good.Contains = ""
	// Root made these files, but something else could be there by accident.
	path := s.at("/var/log/simple-panel/sites/a.test/access.log")
	if err := os.Symlink(s.at("/etc/passwd"), path); err != nil {
		t.Fatal(err)
	}
	if tail, err := s.tailLog(t.Context(), good, nil); err == nil {
		t.Errorf("a link was followed: %+v", tail)
	}
}

func TestTailLogIsBounded(t *testing.T) {
	old := logScan
	logScan = 1 << 20
	t.Cleanup(func() { logScan = old })
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	path := "/var/log/simple-panel/sites/a.test/php.log"
	q := api.LogQuery{Site: spec.Domain, Kind: api.LogPHP, Contains: "needle", Lines: 10}

	// The only match is before what is searched.
	s.write(path, "needle\n"+strings.Repeat("hay\n", 1<<19))
	if tail := s.tail(q); len(text(t, tail)) != 0 || !tail.Partial {
		t.Errorf("a match far away: %+v", tail)
	}
	// Enough lines at the end: nobody needs the rest.
	s.write(path, strings.Repeat("hay\n", 1<<19)+numbered("needle", 10))
	if tail := s.tail(q); text(t, tail) != numbered("needle", 10) || tail.Partial {
		t.Errorf("matches at the end: %+v", tail)
	}
	// A line without end. What it has is found wherever it is, and only its start is
	// shown.
	s.write(path, "first\nstart "+strings.Repeat("x", 300_000)+"needle"+strings.Repeat("y", 300_000)+"\nlast\n")
	got := text(t, s.tail(q))
	if !strings.HasPrefix(got, "start xxx") || !strings.HasSuffix(got, "x…\n") || len(got) > maxLogLine+10 {
		t.Errorf("a long line: %d bytes, %.20q", len(got), got)
	}
	// Many long lines.
	s.write(path, strings.Repeat(strings.Repeat("z", 4000)+"\n", 250))
	tail := s.tail(api.LogQuery{Site: spec.Domain, Kind: api.LogPHP, Lines: 2000})
	if got := len(text(t, tail)); got > maxLogText || got < maxLogText-5000 || !tail.Shortened {
		t.Errorf("%d bytes, shortened %v", got, tail.Shortened)
	}
	// Out of time.
	usual := logTime
	logTime = 0
	t.Cleanup(func() { logTime = usual })
	if tail := s.tail(q); !tail.Partial {
		t.Errorf("without time: %+v", tail)
	}
}

// Every way to cut a file into pieces gives the same lines.
func TestTailLinesAtEveryBorder(t *testing.T) {
	const content = "one\n\ntwo needle\nthree\nneedle four\nfive nee\ndle six\nneedle"
	for size := 1; size <= len(content)+1; size++ {
		for contains, want := range map[string]string{"": "\ntwo needle\nthree\nneedle four\nfive nee\ndle six\nneedle\n", "needle": "two needle\nneedle four\nneedle\n"} {
			search := logSearch{contains: []byte(contains), want: 7, scan: 1000, chunk: size, deadline: time.Now().Add(time.Minute)}
			if err := search.read(strings.NewReader(content), int64(len(content))); err != nil {
				t.Fatal(err)
			}
			if got := string(search.part(0).Text); got != want {
				t.Errorf("pieces of %d, %q: %q, want %q", size, contains, got, want)
			}
		}
	}
}

// shrinking is a file that was longer a moment ago.
type shrinking struct{ io.ReaderAt }

func TestTailLinesOfAFileThatShrinks(t *testing.T) {
	search := logSearch{want: 10, scan: 1000, chunk: 8, deadline: time.Now().Add(time.Minute)}
	if err := search.read(shrinking{strings.NewReader("one\ntwo\n")}, 500); err != nil {
		t.Fatal(err)
	}
	if got := string(search.part(0).Text); got != "one\ntwo\n" {
		t.Errorf("%q", got)
	}
}

func TestTailCronLogs(t *testing.T) {
	s := cronServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 3, "@daily", "true", true), cronJob(t, 4, "@daily", "true", true), cronJob(t, 7, "@daily", "true", true))
	s.write("/var/www/a.test/.sp/cron/3.log", numbered("three", 5))
	s.write("/var/www/a.test/.sp/cron/7.log", "seven")
	s.write("/var/www/a.test/.sp/cron/9.log", "no such job")
	s.reset()
	tail := s.tail(api.LogQuery{Site: spec.Domain, Kind: api.LogCron, Lines: 2})
	if got, want := fmt.Sprintf("%+v", tail.Parts), fmt.Sprintf("%+v", []api.LogPart{{Job: 3, Lines: 2, Text: []byte("three 4\nthree 5\n")}, {Job: 7, Lines: 1, Text: []byte("seven\n")}}); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	for _, c := range s.Calls() {
		if c.As == nil || c.As.UID != 20000 || c.Args[0] != "fsop" {
			t.Errorf("%s %v ran as %v", c.Path, c.Args, c.As)
		}
	}
	tail = s.tail(api.LogQuery{Site: spec.Domain, Kind: api.LogCron, Contains: "seven", Lines: 2})
	if len(tail.Parts) != 1 || tail.Parts[0].Job != 7 {
		t.Errorf("filtered: %+v", tail)
	}
	if !tail.AllRead || tail.Shortened {
		t.Errorf("one job has not run yet: %+v", tail)
	}
	query := api.LogQuery{Site: spec.Domain, Kind: api.LogCron, Contains: "x", Lines: 2}
	// Only the end of a long output is kept.
	s.write("/var/www/a.test/.sp/cron/7.log", strings.Repeat("s", api.CronOutputLimit))
	if tail := s.tail(query); !tail.Shortened || !tail.AllRead {
		t.Errorf("a long output: %+v", tail)
	}
	s.write("/var/www/a.test/.sp/cron/7.log", strings.Repeat("s", api.CronOutputLimit-1))
	if tail := s.tail(query); tail.Shortened {
		t.Errorf("as long as it is: %+v", tail)
	}
	// The site puts something in the place of a file that nobody can read.
	s.mustDo(errors.Join(os.Remove(s.at("/var/www/a.test/.sp/cron/7.log")), os.Mkdir(s.at("/var/www/a.test/.sp/cron/7.log"), 0o755)))
	if tail := s.tail(query); tail.AllRead {
		t.Errorf("a directory in place of a file: %+v", tail)
	}
	s.mustDo(os.Remove(s.at("/var/www/a.test/.sp/cron/7.log")))
	// For a job that may overlap, the records say which output is the last.
	overlaps := cronJob(t, 7, "@daily", "true", true)
	overlaps.Overlap = true
	s.mustApplyCron(spec, cronJob(t, 3, "@daily", "true", true), overlaps)
	if tail := s.tail(query); !tail.AllRead {
		t.Errorf("one that has not run yet: %+v", tail)
	}
	s.write(filepath.Join("/var/www/a.test", api.CronRunFile(7, 1)), "nonsense")
	if tail := s.tail(query); tail.AllRead {
		t.Errorf("a record that says nothing: %+v", tail)
	}
	// A site that holds the reading up.
	old := logTime
	logTime = 50 * time.Millisecond
	t.Cleanup(func() { logTime = old })
	s.hang = func(line string) bool { return strings.Contains(line, "read-tail") }
	began := time.Now()
	if tail := s.tail(api.LogQuery{Site: spec.Domain, Kind: api.LogCron, Lines: 2}); !tail.Partial || len(tail.Parts) != 0 {
		t.Errorf("a site that hangs: %+v", tail)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
}

func TestLogRotation(t *testing.T) {
	s := newServer(t) // the base prepares it
	golden(t, "logrotate.conf", []byte(s.read(rotationPath)))
	golden(t, "logrotate.timer.conf", []byte(s.read(rotationTimer)))
	if got := s.mode(rotationPath); got != 0o644 {
		t.Errorf("mode %v", got)
	}
	s.reset()
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if got := s.lines(); len(got) > 0 {
		t.Errorf("again: %q", got)
	}
	if err := s.remove(rotationTimer); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(s.lines(), "\n"), systemctl+" daemon-reload\n"+systemctl+" try-restart logrotate.timer"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	// systemd did not load the timer, or the agent was killed before.
	for _, step := range []string{"daemon-reload", "try-restart logrotate.timer"} {
		for _, how := range []string{"fails", "is killed"} {
			if err := s.remove(rotationTimer); err != nil {
				t.Fatal(err)
			}
			if how == "fails" {
				s.fail[step] = "no"
				if err := s.ensureNginxBase(t.Context(), nil); err == nil {
					t.Errorf("%s %s: no error", step, how)
				}
				clear(s.fail)
			} else {
				s.killedAt(step, func() { s.ensureNginxBase(t.Context(), nil) })
			}
			s.reset()
			if err := s.ensureNginxBase(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(s.lines(), "\n"); got != systemctl+" daemon-reload\n"+systemctl+" try-restart logrotate.timer" {
				t.Errorf("%s %s, and again: %q", step, how, got)
			}
			if marker := s.files(unfinishedDir); marker != "" {
				t.Errorf("markers %q", marker)
			}
		}
	}
	if filepath.Dir(rotationPath) != "/etc/logrotate.d" {
		t.Error("logrotate does not read " + rotationPath)
	}
}
