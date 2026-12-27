package api

import (
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// OpDiskUsage takes an empty object and returns a DiskUsage. It only says what the agent has counted before, which goes
// on by itself.
const OpDiskUsage = "disk.usage"

// The parts of a site that take space on a disk.
const (
	UseFiles     = "files"
	UseTemporary = "temporary" // of its services, in /var/tmp
	UseLogs      = "logs"
	UseRedis     = "redis"
	UseDatabases = "databases"
)

// Amount is what something takes of a disk.
type Amount struct {
	Bytes int64 // on the disk, which is not how large the files say they are
	Files int64 // with the directories
}

// DiskUsage says what takes space on the disks.
type DiskUsage struct{ Sites []SiteUse }

// SiteUse is how much a site takes.
type SiteUse struct {
	Domain ident.Domain
	Last   *SiteCount // nil if it was never counted
	// Failed says why the last attempt to count it, at Tried, has failed. It is "" if it has not.
	Failed string
	Tried  time.Time
}

// SiteCount is one count of a site.
type SiteCount struct {
	Time time.Time     // when it ended
	Took time.Duration // until then

	Files, Temporary, Logs, Redis Amount
	Databases                     []DatabaseUse

	// Unseen are directories and files that the count could not look at, because the site has closed them, for example.
	// Late: the time was over before the end. Unknown are the parts that nothing is known about.
	Unseen  int64
	Late    bool
	Unknown []string
}

// DatabaseUse is what the files of a database take. Room in them that was free again since counts as well.
type DatabaseUse struct {
	Name ident.DBName
	Amount
}

// Total is everything together.
func (c *SiteCount) Total() Amount {
	all := Amount{}
	add := func(a Amount) { all.Bytes, all.Files = all.Bytes+a.Bytes, all.Files+a.Files }
	add(c.Files)
	add(c.Temporary)
	add(c.Logs)
	add(c.Redis)
	for _, db := range c.Databases {
		add(db.Amount)
	}
	return all
}

// AtLeast reports whether the site takes more than was counted, or could.
func (c *SiteCount) AtLeast() bool { return c.Unseen > 0 || c.Late || len(c.Unknown) > 0 }
