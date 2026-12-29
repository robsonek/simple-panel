//go:build vm

package vm

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// cron looks into /etc/cron.d once a minute and compares only times, by the second. This has the cron of Debian meet what it cannot see
// by itself, without waiting for the second in which that happens, and wants the agent to put it right.
func TestCronSeesEveryJob(t *testing.T) {
	a := webServer(t)
	needCron(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	const dir, beat = "/etc/cron.d", "/root/beat"
	table := dir + "/sp-" + spec.User.String()
	write(t, dir+"/zz-beat", "* * * * * root echo >>"+beat+"\n")
	// cron looks before it starts anything.
	looks := func(n int) {
		t.Helper()
		want := len(readOptional(beat)) + n
		within(t, time.Duration(n+2)*time.Minute, "cron looks", func() bool { return len(readOptional(beat)) >= want })
	}
	timesAre := func(at time.Time, paths ...string) {
		t.Helper()
		for _, path := range paths {
			if err := os.Chtimes(path, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	job := func(id int64, what string) api.CronJob { return cronJobSpec(t, id, "* * * * *", "touch "+what) }
	home := "/var/www/a.test/"
	looks(1)

	// A version from before, or an agent that was killed in the middle: the directory has the time that cron has noted, and a new table.
	noted := time.Now().Truncate(time.Second)
	timesAre(noted, dir)
	looks(1)
	applyCron(t, spec, job(1, "first"))
	timesAre(noted, table, dir)
	looks(3)
	if exists(home + "first")() {
		t.Fatal("cron has seen the job by itself, so this proves nothing")
	}
	within(t, 3*time.Minute, "the agent says that the job was due and has not run", func() bool { return !cronStatus(t, spec, 1).Missed.IsZero() })
	write(t, "/etc/simple-panel/setup.json", `{"Finished": true}`)
	if err := a.signal(t, syscall.SIGTERM); err != nil {
		t.Fatalf("the agent ended with %v", err)
	}
	startAgent(t)
	within(t, 3*time.Minute, "the job runs once the agent has started again", exists(home+"first"))
	within(t, 10*time.Second, "and nothing is missed any more", func() bool { state := cronStatus(t, spec, 1); return state.Looked && state.Missed.IsZero() })

	// The same for a table that cron has read before it was changed once more.
	applyCron(t, spec, job(2, "second"))
	within(t, 3*time.Minute, "the second job runs", exists(home+"second"))
	info, err := os.Stat(table)
	if err != nil {
		t.Fatal(err)
	}
	read := info.ModTime()
	applyCron(t, spec, job(3, "third"))
	if info, err := os.Stat(table); err != nil || info.ModTime().Unix() == read.Unix() {
		t.Errorf("the table has the time that cron has read before: %v, %v", info.ModTime(), err)
	}
	within(t, 3*time.Minute, "the third job runs", exists(home+"third"))
	if err := os.Remove(home + "second"); err != nil {
		t.Fatal(err)
	}

	// And for one that must not run any more.
	applyCron(t, spec)
	looks(1)
	if err := os.Remove(home + "third"); err != nil {
		t.Fatal(err)
	}
	looks(2)
	for _, gone := range []string{"second", "third"} {
		if exists(home + gone)() {
			t.Errorf("the job %q still runs", gone)
		}
	}

	// What somebody else puts there right after a change of the agent is seen as well.
	applyCron(t, spec, job(4, "fourth"))
	write(t, dir+"/zz-other", "* * * * * root touch /root/other\n")
	within(t, 3*time.Minute, "cron sees what somebody else has written", exists("/root/other"))
	within(t, 3*time.Minute, "and the job", exists(home+"fourth"))
}
