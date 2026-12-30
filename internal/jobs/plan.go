package jobs

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
)

// Most jobs run one after another, as the agent does with their operations. Those of
// api.LongRunning run next to them. A job waits for an earlier one if both need the same thing
// and one of them needs it alone.

// MaxLong is how many jobs of api.LongRunning run at the same time. Each can need as much of
// the memory and of the disk as a restore.
const MaxLong = 4

// need is something that a job needs, alone or together with others.
type need struct {
	what  string
	alone bool
}

const (
	needServer    = "server"    // that it runs
	needDatabases = "databases" // that MariaDB runs
	needPackages  = "packages"  // that nobody else installs any
	needPHP       = "php"       // that its packages stay as they are
	needSite      = "site "     // and the domain
	needVersion   = "php "      // and the version
	needEmail     = "email"     // that the last address is the one that counts
)

// needs reads what a job needs from its request.
func needs(job store.Job) []need {
	// The names are the same in all requests. What is missing or of another kind stays empty.
	var req struct {
		Domain, Site, Version, Name string
		Sources                     []string
		Off                         bool
		PHP                         *struct{ Version string }
	}
	if err := json.Unmarshal(job.Payload, &req); err != nil {
		return []need{{needServer, true}} // nobody knows what it needs
	}
	list := []need{{needServer, job.Op == api.OpServerReboot}}
	switch job.Op {
	case api.OpBackupRestore, api.OpSiteRestore, api.OpSiteDelete, api.OpDBDrop:
		list = append(list, need{needDatabases, false})
	case api.OpDBRemote: // to open one can take a restart of MariaDB
		list = append(list, need{needDatabases, !req.Off})
		if !req.Off {
			list = append(list, need{needPackages, true})
		}
	case api.OpServiceRestart:
		list = append(list, need{needPackages, true})
		if req.Name == api.ServiceMariaDB {
			list = append(list, need{needDatabases, true})
		}
	case api.OpUpdatesLook, api.OpRedisApply: // the first instance brings the package
		list = append(list, need{needPackages, true})
	case api.OpUpdatesInstall:
		list = append(list, need{needPackages, true})
		// Without sources, it finishes what somebody has begun, which can be anything. The
		// agent looks at the packages themselves. This only keeps jobs from failing there, and
		// must not make all of them wait for a restore whenever Debian has an update.
		if len(req.Sources) == 0 || slices.Contains(req.Sources, api.SourceMariaDB) || slices.Contains(req.Sources, api.SourceOther) {
			list = append(list, need{needDatabases, true})
		}
		if len(req.Sources) == 0 || slices.Contains(req.Sources, api.SourceSury) {
			list = append(list, need{needPHP, true})
		}
	case api.OpPHPInstall, api.OpPHPRemove, api.OpPHPExtensionAdd, api.OpPHPExtensionRemove:
		list = append(list, need{needPackages, true}, need{needVersion + req.Version, true})
	case api.OpProgramsApply, api.OpProgramRestart: // what starts runs with the PHP of the site
		list = append(list, need{needPHP, false})
	case api.OpTLSEmail:
		list = append(list, need{needEmail, true})
	}
	if req.PHP != nil {
		list = append(list, need{needPHP, false}, need{needVersion + req.PHP.Version, false})
	}
	for _, site := range []string{req.Domain, req.Site} {
		if site != "" {
			list = append(list, need{needSite + site, true})
		}
	}
	return list
}

// long reports whether a job runs next to others. The removal of PHP does not, although the agent
// can do it next to others: nothing can change a site while its packages go away.
func long(job store.Job) bool {
	return slices.Contains(api.LongRunning, job.Op) && job.Op != api.OpPHPRemove
}

// Wait says for which other job a job waits, and why.
type Wait struct {
	For   store.Job
	Why   Reason
	About string // the domain or the version that both are about, for SameSite and SameVersion
}

// Reason is why a job waits for another one. The page of the job has a sentence for each.
type Reason string

const (
	SameSite       Reason = "site"
	SameVersion    Reason = "version"     // of PHP
	RunsAlone      Reason = "alone"       // one of them, such as a restart of the server
	StopsDatabases Reason = "databases"   // which one of them needs
	OnePackageJob  Reason = "packages"    // changes them, and no service is restarted meanwhile
	PHPIsUpdated   Reason = "php"         // so nothing starts with it
	SameEmail      Reason = "email"       // for Let's Encrypt
	OneChange      Reason = "one change"  // at a time
	EnoughLongOnes Reason = "enough long" // see MaxLong
)

// Reasons has all of them.
var Reasons = []Reason{SameSite, SameVersion, RunsAlone, StopsDatabases, OnePackageJob, PHPIsUpdated, SameEmail, OneChange, EnoughLongOnes}

// plan returns the waiting jobs that can start now, and for each of the others what it waits
// for. unfinished are all jobs that wait or run, the oldest first.
func plan(unfinished []store.Job) (start []store.Job, waits map[int64]Wait) {
	waits = map[int64]Wait{}
	needed := map[int64][]need{}
	var before []store.Job // whose needs count: all that run, and the waiting ones that are older
	for _, job := range unfinished {
		needed[job.ID] = needs(job)
		if job.Status == store.JobRunning {
			before = append(before, job)
		}
	}
	running := slices.Clone(before)
	for _, job := range unfinished {
		if job.Status != store.JobQueued {
			continue
		}
		wait, blocked := blockedBy(needed, job, before)
		if !blocked {
			wait, blocked = noRoom(job, running)
		}
		if before = append(before, job); blocked {
			waits[job.ID] = wait
			continue
		}
		start, running = append(start, job), append(running, job)
	}
	return start, waits
}

func blockedBy(needed map[int64][]need, job store.Job, before []store.Job) (Wait, bool) {
	for _, other := range before {
		for _, mine := range needed[job.ID] {
			for _, theirs := range needed[other.ID] {
				if mine.what == theirs.what && (mine.alone || theirs.alone) {
					return because(other, mine.what), true
				}
			}
		}
	}
	return Wait{}, false
}

// noRoom is for jobs that could run at the same time if there were not too many.
func noRoom(job store.Job, running []store.Job) (Wait, bool) {
	same := slices.DeleteFunc(slices.Clone(running), func(other store.Job) bool { return long(other) != long(job) })
	if !long(job) && len(same) > 0 {
		return Wait{For: same[0], Why: OneChange}, true
	}
	if long(job) && len(same) >= MaxLong {
		return Wait{For: same[0], Why: EnoughLongOnes}, true
	}
	return Wait{}, false
}

func because(other store.Job, what string) Wait {
	if site, ok := strings.CutPrefix(what, needSite); ok {
		return Wait{other, SameSite, site}
	}
	if version, ok := strings.CutPrefix(what, needVersion); ok {
		return Wait{other, SameVersion, version}
	}
	return Wait{For: other, Why: map[string]Reason{
		needServer:    RunsAlone,
		needDatabases: StopsDatabases,
		needPackages:  OnePackageJob,
		needPHP:       PHPIsUpdated,
		needEmail:     SameEmail,
	}[what]}
}
