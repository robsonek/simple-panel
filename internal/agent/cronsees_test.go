package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// debianCron is what the cron of Debian has read, by the rules of load_database in cron 3.0pl1.
type debianCron struct {
	s      *server
	dir    int64
	tables map[string]cronTable
}

type cronTable struct {
	at      int64
	content string
}

// look is what cron does once a minute.
func (c *debianCron) look() {
	c.s.t.Helper()
	second := func(path string) int64 {
		info, err := os.Stat(c.s.at(path))
		if errors.Is(err, fs.ErrNotExist) {
			return 0
		}
		if err != nil {
			c.s.t.Fatal(err)
		}
		return info.ModTime().Unix()
	}
	dir := second(crontabDir)
	changed := dir != c.dir
	for name, table := range c.tables {
		if at := second(crontabDir + "/" + name); at != table.at || table.at == 0 {
			changed = true
		}
	}
	if !changed {
		return
	}
	entries, err := os.ReadDir(c.s.at(crontabDir))
	if err != nil {
		c.s.t.Fatal(err)
	}
	now := map[string]cronTable{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := crontabDir + "/" + e.Name()
		if known, ok := c.tables[e.Name()]; ok && known.at == second(path) {
			now[e.Name()] = known
		} else {
			now[e.Name()] = cronTable{second(path), c.s.read(path)}
		}
	}
	c.dir, c.tables = dir, now
}

// wrong says what cron believes after its next look that is not so, apart from some files.
func (c *debianCron) wrong(but map[string]bool) (wrong []string) {
	c.s.t.Helper()
	c.look()
	entries, err := os.ReadDir(c.s.at(crontabDir))
	if err != nil {
		c.s.t.Fatal(err)
	}
	there := map[string]bool{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") || but[e.Name()] {
			continue
		}
		there[e.Name()] = true
		if table, ok := c.tables[e.Name()]; !ok {
			wrong = append(wrong, e.Name()+" is not known")
		} else if now := c.s.read(crontabDir + "/" + e.Name()); table.content != now {
			wrong = append(wrong, e.Name()+" is known as\n"+table.content+"and is\n"+now)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.tables)) {
		if !there[name] && !but[name] {
			wrong = append(wrong, name+" is gone and still known")
		}
	}
	return wrong
}

// watchedCron is a server with cron, and what that has read.
func watchedCron(t *testing.T) (*server, *debianCron) {
	t.Helper()
	s := cronServer(t)
	c := &debianCron{s: s}
	c.look()
	return s, c
}

// inOneSecond has the kernel write this time wherever it writes the present one, for what the agent does through a.write. between is
// called after a file was created next to its place, and before it gets there.
func (s *server) inOneSecond(at time.Time, between func()) {
	s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
		if filepath.Dir(path) != s.at(crontabDir) {
			return sysrun.WriteFile(path, data, mode, uid, gid)
		}
		if err := os.Chtimes(filepath.Dir(path), at, at); err != nil { // the temporary file
			return err
		}
		between()
		err := sysrun.WriteFile(path, data, mode, uid, gid)
		return errors.Join(err, os.Chtimes(path, at, at), os.Chtimes(filepath.Dir(path), at, at))
	}
}

func TestCronSeesEveryChangeWithinOneSecond(t *testing.T) {
	s, cron := watchedCron(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	at := time.Now().Truncate(time.Second)
	s.inOneSecond(at, cron.look) // cron always looks at the worst moment
	table := filepath.Base(cronTablePath(spec.User.String()))
	first, second := cronJob(t, 1, "* * * * *", "true", true), cronJob(t, 2, "@daily", "true", true)
	changed := cronJob(t, 2, "@weekly", "true", true)
	for _, step := range []struct {
		what string
		jobs []api.CronJob
	}{
		{"a new table", []api.CronJob{first}},
		{"a second job", []api.CronJob{first, second}},
		{"another schedule", []api.CronJob{first, changed}},
		{"one that goes", []api.CronJob{changed}},
		{"one that is turned off", []api.CronJob{cronJob(t, 2, "@weekly", "true", false)}},
		{"it comes back", []api.CronJob{changed}},
		{"none", nil},
		{"all come back", []api.CronJob{first, second}},
	} {
		s.mustApplyCron(spec, step.jobs...)
		if wrong := cron.wrong(nil); len(wrong) > 0 {
			t.Errorf("%s: %s", step.what, wrong)
		}
		if _, ok := cron.tables[table]; ok != (len(step.jobs) > 0 && step.what != "one that is turned off") {
			t.Errorf("%s: cron has the tables %v", step.what, cron.tables)
		}
	}
	// Two changes between two looks.
	s.mustApplyCron(spec, first)
	s.mustApplyCron(spec, second)
	if wrong := cron.wrong(nil); len(wrong) > 0 {
		t.Errorf("two changes: %s", wrong)
	}
}

// The clock is set back, somebody else changes the directory, and the record is gone or from before.
func TestCronSeesChangesWhateverTheClockSays(t *testing.T) {
	s, cron := watchedCron(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	now := time.Now().Truncate(time.Second)
	n := int64(0)
	for _, at := range []time.Time{now, now.Add(-time.Hour), now, now, now.Add(24 * time.Hour), now, now.Add(-time.Hour)} {
		for _, what := range []string{"", "another package", "no record", "an old record", "a damaged record"} {
			s.inOneSecond(at, cron.look)
			switch what {
			case "another package":
				s.write(fmt.Sprintf("%s/other-%d", crontabDir, n), "* * * * * root true\n")
				if err := os.Chtimes(s.at(crontabDir), at, at); err != nil {
					t.Fatal(err)
				}
			case "no record":
				if err := os.Remove(s.at(cronTold)); err != nil {
					t.Fatal(err)
				}
			case "an old record":
				s.write(cronTold, "1\n")
			case "a damaged record":
				s.write(cronTold, "x")
			}
			n++
			s.mustApplyCron(spec, cronJob(t, n, "* * * * *", "true", true))
			if wrong := cron.wrong(nil); len(wrong) > 0 {
				t.Errorf("at %s, %s: %s", at, what, wrong)
			}
		}
	}
}

// The agent is killed after it has written the table and before it has said so, and a server has a table from a version that did not
// say it. The start of the agent does.
func TestCronSeesWhatWasLeftUnfinished(t *testing.T) {
	s, cron := watchedCron(t)
	s.write("/etc/simple-panel/setup.json", `{"Finished": true}`)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "* * * * *", "true", true))
	cron.look()
	at := time.Now().Truncate(time.Second)
	path := cronTablePath(spec.User.String())
	for _, left := range []string{"new", "changed"} {
		content := s.read(path)
		if left == "new" {
			if err := os.Remove(s.at(path)); err != nil {
				t.Fatal(err)
			}
		}
		set := func(paths ...string) {
			t.Helper()
			for _, p := range paths {
				if err := os.Chtimes(s.at(p), at, at); err != nil {
					t.Fatal(err)
				}
			}
		}
		set(crontabDir)
		if left == "changed" {
			s.write(path, content+"# before\n")
			set(path, crontabDir)
		}
		cron.look()
		s.write(path, content)
		set(path, crontabDir)
		if len(cron.wrong(nil)) == 0 {
			t.Fatalf("%s: cron sees it by itself, so this proves nothing", left)
		}
		if err := s.tellCronAll(); err != nil {
			t.Fatal(err)
		}
		if wrong := cron.wrong(nil); len(wrong) > 0 {
			t.Errorf("%s: %s", left, wrong)
		}
	}

	// Once all is said, a look changes nothing: cron would read all tables again each time.
	before, told := cron.dir, s.read(cronTold)
	if err := s.tellCronAll(); err != nil {
		t.Fatal(err)
	}
	if cron.look(); cron.dir != before || s.read(cronTold) != told {
		t.Error("cron is told again although nothing has changed")
	}
	// Without cron there is nothing to do, and nothing is made.
	if err := os.RemoveAll(s.at(crontabDir)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.tellCronAll(), s.remove(path)); err != nil {
		t.Error(err)
	}
	if ok, _ := s.exists(crontabDir); ok {
		t.Error("there is a directory for a cron that is not there")
	}
}

// The start of the agent and its look every six hours do it, also if nothing else is to be written.
func TestTheRenewalTellsCron(t *testing.T) {
	s, cron := watchedCron(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "* * * * *", "true", true))
	at := time.Now().Truncate(time.Second)
	for _, path := range []string{cronTablePath(spec.User.String()), crontabDir} {
		if err := os.Chtimes(s.at(path), at, at); err != nil {
			t.Fatal(err)
		}
	}
	r := &renewal{}
	s.renewServer(gently(context.Background()), r, nil)
	if i := slices.IndexFunc(r.Problems, func(p partProblem) bool { return p.Part == cronPart }); i >= 0 {
		t.Error(r.Problems[i])
	}
	info, err := os.Stat(s.at(crontabDir))
	if err != nil || !isCronTime(info.ModTime()) {
		t.Errorf("%v, %v", info.ModTime(), err)
	}
	if wrong := cron.wrong(nil); len(wrong) > 0 {
		t.Error(wrong)
	}
}

// On a full disk a job still has to end, and cron has to see that.
func TestCronSeesTheEndOfAJobOnAFullDisk(t *testing.T) {
	s, cron := watchedCron(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.mustApplyCron(spec, cronJob(t, 1, "* * * * *", "true", true))
	cron.look()
	s.Agent.write = func(string, []byte, fs.FileMode, int, int) error { return errors.New("no space left on device") }
	for range 2 { // the number must grow without the record
		before := cron.dir
		if err := s.tellCron(cronTablePath(spec.User.String())); err != nil {
			t.Fatal(err)
		}
		if cron.look(); cron.dir != before+1 {
			t.Errorf("the directory has the time %d after %d", cron.dir, before)
		}
	}
	if err := s.remove(cronTablePath(spec.User.String())); err != nil {
		t.Fatal(err)
	}
	if wrong := cron.wrong(nil); len(wrong) > 0 || len(cron.tables) > 0 {
		t.Errorf("%s, %v", wrong, cron.tables)
	}
}
