package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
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

func (s *server) setTimes(at time.Time, paths ...string) {
	s.t.Helper()
	for _, path := range paths {
		if err := os.Chtimes(s.at(path), at, at); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *server) timeOf(path string) time.Time {
	s.t.Helper()
	info, err := os.Stat(s.at(path))
	if err != nil {
		s.t.Fatal(err)
	}
	return info.ModTime()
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
				s.setTimes(time.Unix(firstCronTime+1, 0), cronTold)
			case "a damaged record":
				s.setTimes(now, cronTold)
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
	for _, left := range []string{"new", "changed", "new, and its time is right"} {
		content := s.read(path)
		if left != "changed" {
			if err := os.Remove(s.at(path)); err != nil {
				t.Fatal(err)
			}
		}
		s.setTimes(at, crontabDir)
		if left == "changed" {
			s.write(path, content+"# before\n")
			s.setTimes(at, path, crontabDir)
		}
		cron.look()
		s.write(path, content)
		s.setTimes(at, path, crontabDir)
		if left == "new, and its time is right" {
			s.setTimes(time.Unix(firstCronTime+5*cronLeap, 0), path)
		}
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
	before, told := cron.dir, s.timeOf(cronTold)
	if err := s.tellCronAll(); err != nil {
		t.Fatal(err)
	}
	if cron.look(); cron.dir != before || !s.timeOf(cronTold).Equal(told) {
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
	s.setTimes(at, cronTablePath(spec.User.String()), crontabDir)
	r := &renewal{}
	s.renewServer(gently(context.Background()), r, nil)
	if i := slices.IndexFunc(r.Problems, func(p partProblem) bool { return p.Part == cronPart }); i >= 0 {
		t.Error(r.Problems[i])
	}
	if at := s.timeOf(crontabDir); !isCronTime(at) {
		t.Errorf("the directory has the time %v", at)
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
	for range 2 { // the number grows, although nothing can be written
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

// Within one minute, the last table goes, somebody else changes the directory, and a new table comes. No time is left there that
// tells the last number. The disk was full for the first of these, and the record can have been lost.
func TestCronNeverGetsANumberTwice(t *testing.T) {
	for _, record := range []string{"there", "missing", "from before", "missing, and cannot be made"} {
		t.Run(record, func(t *testing.T) {
			s, cron := watchedCron(t)
			one, two := phpSite(t, "a.test"), phpSite(t, "b.test")
			s.apply(one)
			s.apply(two)
			job := cronJob(t, 1, "* * * * *", "true", true)
			s.mustApplyCron(one, job)
			early := s.timeOf(cronTold)
			s.mustApplyCron(two, job)
			s.mustApplyCron(two)
			s.mustApplyCron(two, job)
			full := func(string, []byte, fs.FileMode, int, int) error { return errors.New("no space left on device") }
			if strings.HasPrefix(record, "missing") {
				if err := os.Remove(s.at(cronTold)); err != nil {
					t.Fatal(err)
				}
			}
			s.Agent.write = full
			if err := s.remove(cronTablePath(two.User.String())); err != nil {
				t.Fatal(err)
			}
			if record != "missing, and cannot be made" {
				s.Agent.write = sysrun.WriteFile
			}
			if record == "from before" {
				s.setTimes(early, cronTold)
			}
			cron.look() // notes the number
			s.write(crontabDir+"/other", "* * * * * root true\n")
			s.write(cronTablePath(two.User.String()), "* * * * * root again\n")
			if err := s.tellCron(cronTablePath(two.User.String())); err != nil {
				t.Fatal(err)
			}
			if wrong := cron.wrong(nil); len(wrong) > 0 {
				t.Error(wrong)
			}
		})
	}
}

// A job is asked for again after an attempt that has failed, or was cut off, when the table was in place already.
func TestCronSeesAJobThatIsAskedForAgain(t *testing.T) {
	s, cron := watchedCron(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	at := time.Now().Truncate(time.Second)
	s.setTimes(at, crontabDir)
	cron.look()
	job := cronJob(t, 1, "* * * * *", "true", true)
	s.mustApplyCron(spec, job)
	s.setTimes(at, cronTablePath(spec.User.String()), crontabDir)
	if len(cron.wrong(nil)) == 0 {
		t.Fatal("cron sees it by itself, so this proves nothing")
	}
	s.mustApplyCron(spec, job)
	if wrong := cron.wrong(nil); len(wrong) > 0 {
		t.Error(wrong)
	}
}

// Only a hand can bring a number to the end of the ten years. The numbers must not stop there.
func TestCronSeesChangesAtTheEndOfTheNumbers(t *testing.T) {
	end := time.Unix(lastCronTime-1, 0)
	for name, paths := range map[string][]string{"a table": {"/etc/cron.d/sp-other"}, "the directory": {crontabDir}, "the record": {cronTold},
		"all": {"/etc/cron.d/sp-other", crontabDir, cronTold}, "a table, and there is no record": {"/etc/cron.d/sp-other"}} {
		t.Run(name, func(t *testing.T) {
			s, cron := watchedCron(t)
			spec := phpSite(t, "a.test")
			s.apply(spec)
			s.mustApplyCron(spec, cronJob(t, 1, "* * * * *", "true", true))
			s.write("/etc/cron.d/sp-other", "* * * * * root true\n")
			s.setTimes(end, paths...)
			if strings.HasSuffix(name, "no record") {
				if err := os.Remove(s.at(cronTold)); err != nil {
					t.Fatal(err)
				}
				s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
					if path == s.at(cronTold) {
						return errors.New("no space left on device")
					}
					return sysrun.WriteFile(path, data, mode, uid, gid)
				}
			}
			cron.look()
			seen := map[int64]bool{cron.dir: true}
			for n := range int64(4) {
				s.mustApplyCron(spec, cronJob(t, n+2, "* * * * *", "true", true))
				if wrong := cron.wrong(nil); len(wrong) > 0 {
					t.Errorf("change %d: %v", n, wrong)
				}
				if seen[cron.dir] || !isCronTime(time.Unix(cron.dir, 0)) {
					t.Errorf("change %d gets the time %d, which was there before or is no number", n, cron.dir)
				}
				seen[cron.dir] = true
			}
			if s.timeOf("/etc/cron.d/sp-other").Equal(end) {
				t.Error("the time from the end stays, and is the highest one for ever")
			}
		})
	}
}

// The time must not go to the file that a link leads to.
func TestTellingCronFollowsNoLink(t *testing.T) {
	s, _ := watchedCron(t)
	path, target := cronTablePath("sp_a"), "/root/mine"
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	s.write(target, "mine")
	s.setTimes(at, target)
	if err := os.Symlink(s.at(target), s.at(path)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.tellCron(path), s.tellCronAll()); err != nil {
		t.Fatal(err)
	}
	if now := s.timeOf(target); !now.Equal(at) {
		t.Errorf("the file has the time %v and not %v", now, at)
	}
}

// Whoever looks for a change of somebody else finds the time in the log. What fails is no file of an earlier version.
func TestWhatIsSaidAboutTheTimesOfCron(t *testing.T) {
	s, _ := watchedCron(t)
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	at := time.Date(2026, 12, 24, 3, 4, 5, 0, time.UTC)
	s.write(cronTablePath("sp_a"), "* * * * * root true\n")
	s.setTimes(at, cronTablePath("sp_a"), crontabDir)
	if err := s.tellCronAll(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{crontabDir, cronTablePath("sp_a")} {
		if want := "path=" + path + " changed=2026-12-24T03:04:05Z\n"; !strings.Contains(log.String(), want) {
			t.Errorf("no %q in\n%s", want, log.String())
		}
	}

	s.write(SetupPath, `{"Finished": true}`)
	s.renewal = &renewal{Problems: []partProblem{{Part: cronPart, Text: "read-only file system"}, {Part: redisPart, Text: "no systemd"}, {Part: logPart, Text: "something"}}}
	list, err := s.listFiles(t.Context(), struct{}{}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Problems) != 1 || !strings.HasPrefix(list.Problems[0], logPart) {
		t.Errorf("problems %q", list.Problems)
	}
	for what, why := range map[string]string{"a new job may not start": "read-only file system", "every site could reach it": "no systemd"} {
		if !slices.ContainsFunc(list.Notes, func(note string) bool { return strings.Contains(note, what) && strings.HasSuffix(note, why) }) {
			t.Errorf("notes %q, want one with %q and %q", list.Notes, what, why)
		}
	}
}

// Somebody has put back a record from one change before, and the highest number is still there to be seen.
func TestTheRecordOfWhatCronWasToldIsPutRight(t *testing.T) {
	for _, record := range []string{"from before", "missing", "a link", "a directory"} {
		t.Run(record, func(t *testing.T) {
			s, cron := watchedCron(t)
			one, two := phpSite(t, "a.test"), phpSite(t, "b.test")
			s.apply(one)
			s.apply(two)
			s.mustApplyCron(one, cronJob(t, 1, "* * * * *", "true", true))
			early := s.timeOf(cronTold)
			s.mustApplyCron(two, cronJob(t, 1, "* * * * *", "true", true))
			if wrong := cron.wrong(nil); len(wrong) > 0 {
				t.Fatal(wrong)
			}
			s.write("/root/mine", "mine")
			mine := time.Now().Add(-time.Hour).Truncate(time.Second)
			s.setTimes(mine, "/root/mine")
			if record == "from before" {
				s.setTimes(early, cronTold)
			} else if err := os.Remove(s.at(cronTold)); err != nil {
				t.Fatal(err)
			}
			switch record {
			case "a link":
				if err := os.Symlink(s.at("/root/mine"), s.at(cronTold)); err != nil {
					t.Fatal(err)
				}
			case "a directory":
				if err := os.Mkdir(s.at(cronTold), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.tellCronAll(); err != nil {
				t.Fatal(err)
			}
			if told := s.timeOf(cronTold); told.Unix() <= s.timeOf(cronTablePath(two.User.String())).Unix() || !told.Equal(s.timeOf(crontabDir)) {
				t.Errorf("the record says %v, and the directory %v", told, s.timeOf(crontabDir))
			}
			if now := s.timeOf("/root/mine"); !now.Equal(mine) {
				t.Errorf("the file that the link leads to has the time %v", now)
			}
			cron.look()
			s.mustApplyCron(two, cronJob(t, 1, "@daily", "true", true))
			if wrong := cron.wrong(nil); len(wrong) > 0 {
				t.Error(wrong)
			}
			// It does so once.
			told := s.timeOf(cronTold)
			if err := s.tellCronAll(); err != nil {
				t.Fatal(err)
			}
			if now := s.timeOf(cronTold); !now.Equal(told) {
				t.Errorf("a look with nothing to do gives the time %v after %v", now, told)
			}
		})
	}
}

// Root has made the directory unchangeable (chattr +i). Applying a site changes nothing there, so it goes on. For the jobs themselves
// it is an error that says how to undo it.
func TestTheTimesOfCronCannotBeSet(t *testing.T) {
	s, cron := watchedCron(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	job := cronJob(t, 1, "* * * * *", "true", true)
	s.mustApplyCron(spec, job)
	s.setTimes(time.Now(), crontabDir)
	s.setTime = func(path string, accessed, changed time.Time) error {
		if path == s.at(crontabDir) {
			return fs.ErrPermission
		}
		return os.Chtimes(path, accessed, changed)
	}
	s.apply(spec)
	if err := s.applyCron(spec, job); err == nil || !strings.Contains(err.Error(), `"sudo chattr -i /etc/cron.d" undoes that`) {
		t.Errorf("the same jobs again: %v", err)
	}
	s.setTime = os.Chtimes
	s.mustApplyCron(spec, job)
	if wrong := cron.wrong(nil); len(wrong) > 0 || !isCronTime(s.timeOf(crontabDir)) {
		t.Errorf("%v, %v", wrong, s.timeOf(crontabDir))
	}
}
