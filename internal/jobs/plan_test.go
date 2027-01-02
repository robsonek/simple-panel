package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

func TestPlan(t *testing.T) {
	job := func(op, payload string) store.Job {
		return store.Job{Op: op, Payload: json.RawMessage(payload), Status: store.JobQueued}
	}
	run := func(j store.Job) store.Job { j.Status = store.JobRunning; return j }
	var (
		restoreA = job(api.OpBackupRestore, `{"Site":"a.test"}`)
		bringA   = job(api.OpSiteRestore, `{"Site":"a.test"}`)
		deleteB  = job(api.OpSiteDelete, `{"Domain":"b.test"}`)
		applyA   = job(api.OpSiteApply, `{"Domain":"a.test","PHP":{"Version":"8.4"}}`)
		applyB   = job(api.OpSiteApply, `{"Domain":"b.test","PHP":{"Version":"8.4"}}`)
		static   = job(api.OpSiteApply, `{"Domain":"c.test"}`)
		cronB    = job(api.OpCronApply, `{"Site":"b.test"}`)
		install  = job(api.OpPHPInstall, `{"Version":"8.5"}`)
		install4 = job(api.OpPHPInstall, `{"Version":"8.4"}`)
		updates  = job(api.OpUpdatesInstall, `{"ID":"x","Sources":["debian","sury"]}`)
		nginx    = job(api.OpUpdatesInstall, `{"ID":"x","Sources":["nginx"]}`)
		database = job(api.OpUpdatesInstall, `{"ID":"x","Sources":["debian","mariadb"]}`)
		others   = job(api.OpUpdatesInstall, `{"ID":"x","Sources":["other"]}`)
		finish   = job(api.OpUpdatesInstall, `{"ID":"x"}`)
		look     = job(api.OpUpdatesLook, `{}`)
		reboot   = job(api.OpServerReboot, `{"Boot":"x"}`)
		mariadb  = job(api.OpServiceRestart, `{"Name":"mariadb","Site":null}`)
		phpOfA   = job(api.OpServiceRestart, `{"Name":"php","Site":"a.test"}`)
		firewall = job(api.OpFirewallApply, `{}`)
		odd      = job("x", `[1]`)
		remove   = job(api.OpPHPRemove, `{"Version":"8.5"}`)
		imagick  = job(api.OpPHPExtensionAdd, `{"Version":"8.4","Extension":"imagick"}`)
		soap     = job(api.OpPHPExtensionRemove, `{"Version":"8.5","Extension":"soap"}`)
		unread   = job(api.OpSiteDelete, `{"Domain":["b.test"]}`)
		redisA   = job(api.OpRedisApply, `{"Site":"a.test","Instances":[{"Name":"main","MemoryMB":64,"Refuse":false}],"Remove":[]}`)
		redisB   = job(api.OpRedisApply, `{"Site":"b.test","Instances":[],"Remove":["main"]}`)
		programA = job(api.OpProgramsApply, `{"Site":"a.test","Programs":[{"Name":"queue","Command":"x","StopMinutes":10,"Enabled":true}],"Remove":[]}`)
		restart  = job(api.OpProgramRestart, `{"Site":"b.test","Name":"queue"}`)
		drop     = job(api.OpDBDrop, `{"Site":"d.test","Name":"shop","ID":"x"}`)
		open     = job(api.OpDBRemote, `{"Site":"e.test","Name":"shop","ID":"x","From":["192.0.2.7/32"],"Restart":true}`)
		postgres = job(api.OpServiceRestart, `{"Name":"postgresql","Site":"a.test"}`)
		newer    = job(api.OpUpdatesInstall, `{"ID":"x","Sources":["postgresql"]}`)
		server   = job(api.OpDBInstall, `{"Kind":"postgresql"}`)
		ownOne   = job(api.OpDBRemote, `{"Site":"e.test","Name":"shop","ID":"x","Kind":"postgresql","From":["192.0.2.7/32"],"Restart":true}`)
		closing  = job(api.OpDBRemote, `{"Site":"f.test","Name":"shop","ID":"x","Off":true}`)
	)
	seen := map[Reason]bool{}
	for name, tt := range map[string]struct {
		jobs []store.Job
		want string // per job: s starts, r runs, or the number of the job that it waits for
	}{
		"others go on during a restore":                        {[]store.Job{run(restoreA), applyB, static}, "r s 2"},
		"a deleted site comes back next to others":             {[]store.Job{run(bringA), applyB, restoreA, mariadb}, "r s 1 1"},
		"the same site waits":                                  {[]store.Job{run(restoreA), applyA, applyB}, "r 1 s"},
		"one site stays in order":                              {[]store.Job{run(restoreA), applyA, phpOfA, cronB}, "r 1 1 s"},
		"two long ones at once":                                {[]store.Job{restoreA, deleteB, static}, "s s s"},
		"short ones one at a time":                             {[]store.Job{run(applyA), applyB, firewall, odd}, "r 1 1 1"},
		"PHP of another version":                               {[]store.Job{run(install), applyA}, "r s"},
		"PHP of this version":                                  {[]store.Job{run(install4), applyA, static}, "r 1 s"},
		"only one installs":                                    {[]store.Job{run(install), updates, static}, "r 1 s"},
		"an extension for this version":                        {[]store.Job{run(imagick), applyA, static, deleteB}, "r 1 s s"},
		"extensions one after the other":                       {[]store.Job{run(imagick), soap, install}, "r 1 1"},
		"an extension waits for a change of its version":       {[]store.Job{run(applyA), imagick}, "r 1"},
		"Redis needs the packages alone, and no other site":    {[]store.Job{run(redisA), redisB, install, static, look}, "r 1 1 s 1"},
		"Redis waits for its site":                             {[]store.Job{run(restoreA), redisA, redisB}, "r 1 2"},
		"a site waits for its Redis":                           {[]store.Job{run(redisA), applyA, static}, "r 1 s"},
		"programs of two sites, and a change of a third one":   {[]store.Job{run(programA), restart, static, applyA}, "r s 2 1"},
		"programs wait for the restore of their site":          {[]store.Job{run(restoreA), programA, restart}, "r 1 s"},
		"no program starts while PHP is being replaced":        {[]store.Job{run(updates), programA, restart}, "r 1 1"},
		"updates of PHP":                                       {[]store.Job{run(updates), applyA, static}, "r 1 s"},
		"updates of something else":                            {[]store.Job{run(nginx), applyA}, "r s"},
		"nobody reads the lists during an installation":        {[]store.Job{run(nginx), look, applyA}, "r 1 s"},
		"the lists hold up no site":                            {[]store.Job{run(look), applyA, restoreA, nginx}, "r s 2 1"},
		"updates can restart MariaDB":                          {[]store.Job{run(restoreA), database, applyB}, "r 1 s"},
		"unknown updates can too":                              {[]store.Job{run(restoreA), others, finish}, "r 1 1"},
		"other updates hold up nothing":                        {[]store.Job{run(deleteB), nginx, updates, restoreA, drop}, "r s 2 s s"},
		"MariaDB is not restarted in between":                  {[]store.Job{run(restoreA), mariadb, deleteB}, "r 1 2"},
		"a restart of the server comes last":                   {[]store.Job{run(restoreA), applyB, reboot, static}, "r s 1 3"},
		"no site changes while PHP is removed":                 {[]store.Job{run(remove), applyA, firewall, deleteB}, "r 1 1 s"},
		"the removal of PHP waits for a change":                {[]store.Job{run(applyA), remove}, "r 1"},
		"a database is not deleted during its updates":         {[]store.Job{run(database), drop, static}, "r 1 s"},
		"MariaDB is restarted to open a database":              {[]store.Job{run(open), static, drop, nginx, closing}, "r s 1 1 1"},
		"no other site notices that of PostgreSQL":             {[]store.Job{run(restoreA), ownOne, drop, nginx}, "r s s 2"},
		"it waits for what needs MariaDB":                      {[]store.Job{run(restoreA), open, closing}, "r 1 2"},
		"PostgreSQL of a site is not restarted in between":     {[]store.Job{run(restoreA), postgres}, "r 1"},
		"its packages restart nothing":                         {[]store.Job{run(restoreA), newer, closing, drop}, "r s s s"},
		"a server is installed next to a restore":              {[]store.Job{run(restoreA), server, look, static}, "r s 2 s"},
		"a database is closed at any time":                     {[]store.Job{run(restoreA), nginx, closing, applyB}, "r s s s"},
		"nobody knows what it needs, so it runs alone":         {[]store.Job{run(restoreA), unread, applyB}, "r 1 2"},
		"nothing runs during a restart":                        {[]store.Job{run(reboot), applyA, restoreA}, "r 1 1"},
		"one that runs already counts, although it is younger": {[]store.Job{applyA, run(restoreA)}, "2 r"},
	} {
		for i := range tt.jobs {
			tt.jobs[i].ID = int64(i + 1)
		}
		start, waits := plan(tt.jobs)
		var got []string
		for _, j := range tt.jobs {
			text := "?"
			if j.Status == store.JobRunning {
				text = "r"
			}
			for _, s := range start {
				if s.ID == j.ID {
					text = "s"
				}
			}
			if w, ok := waits[j.ID]; ok {
				text = fmt.Sprint(w.For.ID)
				if about := w.Why == SameSite || w.Why == SameVersion; !slices.Contains(Reasons, w.Why) || (w.About != "") != about {
					t.Errorf("%s: job %d waits because %q, %q", name, j.ID, w.Why, w.About)
				}
				seen[w.Why] = true
			}
			got = append(got, text)
		}
		if strings.Join(got, " ") != tt.want {
			t.Errorf("%s: %q, want %q", name, strings.Join(got, " "), tt.want)
		}
	}

	var many []store.Job
	for i := range MaxLong + 2 {
		j := job(api.OpBackupRestore, fmt.Sprintf(`{"Site":"s%d.test"}`, i))
		j.ID = int64(i + 1)
		many = append(many, j)
	}
	start, waits := plan(many)
	if len(start) != MaxLong || len(waits) != 2 {
		t.Errorf("%d start and %d wait", len(start), len(waits))
	}
	for _, w := range waits {
		seen[w.Why] = true
	}
	for _, reason := range Reasons {
		if !seen[reason] {
			t.Errorf("no job waits because of %q", reason)
		}
	}
}

func TestOtherSitesDoNotWaitForARestore(t *testing.T) {
	release := make(chan struct{})
	q := newQueue(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpBackupRestore {
			<-release
		}
		return nil, nil
	})
	q.start()
	site := func(domain string) any { return map[string]string{"Site": domain} }
	restore := q.enqueue(api.OpBackupRestore, site("a.test"))
	same, other := q.enqueue(api.OpCronApply, site("a.test")), q.enqueue(api.OpCronApply, site("b.test"))
	q.wait(other, store.JobSucceeded)
	if job, _ := q.job(same); job.Status != store.JobQueued {
		t.Errorf("the job of the same site is %s", job.Status)
	}
	if wait, ok, err := q.WaitOf(t.Context(), same); err != nil || !ok || wait.For.ID != restore || wait.Why != SameSite || wait.About != "a.test" {
		t.Errorf("it waits for %+v, %v, %v", wait, ok, err)
	}
	close(release)
	q.wait(restore, store.JobSucceeded)
	q.wait(same, store.JobSucceeded)
	if _, ok, err := q.WaitOf(t.Context(), same); ok || err != nil {
		t.Errorf("it waits after its end: %v", err)
	}
}

// A job that goes on is asked for again after the agent has ended. If it is the reason for
// that, the others would never get their turn.
func TestAJobThatEndsTheAgentIsGivenUp(t *testing.T) {
	var calls atomic.Int32
	q := newQueue(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpUpdatesInstall {
			calls.Add(1)
			return nil, errors.New("hang up")
		}
		return nil, nil
	})
	q.start()
	id := q.enqueue(api.OpUpdatesInstall, nil)
	next := q.enqueue("next", nil)
	job := q.wait(id, store.JobInterrupted) // the installation goes on without the agent
	if n := calls.Load(); n != 3 || !strings.Contains(job.Message, "ended 3 times in a row") || !strings.Contains(job.Message, "journalctl") || !strings.Contains(job.Message, "It is not known what has become of it") {
		t.Errorf("asked %d times: %s", n, job.Message)
	}
	q.wait(next, store.JobSucceeded)
}

func TestLossesAreCountedInARow(t *testing.T) {
	q := newQueue(t, nil)
	id := q.enqueue(api.OpUpdatesInstall, nil)
	if _, err := q.store.StartJob(t.Context(), id, time.Now()); err != nil {
		t.Fatal(err)
	}
	for i, tt := range []struct {
		soon bool
		want int
	}{{true, 1}, {true, 2}, {false, 0}, {true, 1}} {
		if n, err := q.store.LoseJob(t.Context(), id, tt.soon); err != nil || n != tt.want {
			t.Errorf("loss %d: %d, %v, want %d", i, n, err, tt.want)
		}
	}
}

// A job that was put back into the queue starts again only after Run has heard of the end of
// its last call. Otherwise that end would count for the next one, which nobody would wait for.
func TestAJobIsNotStartedTwice(t *testing.T) {
	q := newQueue(t, nil)
	first, second := q.enqueue(api.OpBackupRestore, map[string]string{"Site": "a.test"}), q.enqueue(api.OpBackupRestore, map[string]string{"Site": "b.test"})
	var started []int64
	start := func(job store.Job) { started = append(started, job.ID) }
	if err := q.startJobs(t.Context(), map[int64]bool{first: true}, start); err != nil || len(started) != 1 || started[0] != second {
		t.Errorf("started %v, %v", started, err)
	}
	if job, _ := q.job(first); job.Status != store.JobQueued {
		t.Errorf("the first one is %s", job.Status)
	}
	started = nil
	if err := q.startJobs(t.Context(), map[int64]bool{second: true}, start); err != nil || len(started) != 1 || started[0] != first {
		t.Errorf("then started %v, %v", started, err)
	}
}
