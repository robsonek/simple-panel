package api

import (
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// OpDiskUsage takes a DiskUsageQuery and returns a DiskUsage at once: what was measured last. How full a disk is comes
// with OpServerStatus.
const OpDiskUsage = "disk.usage"

// DiskUsageQuery asks for one site alone, or for everything.
type DiskUsageQuery struct {
	Site *ident.Domain `json:",omitempty"`
	// Measure has it measured anew in the background, unless that was done within the last minute.
	Measure bool
}

// What takes space on a disk. The first five are parts of a site.
const (
	UseFiles      = "files"
	UseLogs       = "logs"
	UseRedis      = "redis"
	UseDatabases  = "databases"  // the files of those in MariaDB
	UsePostgreSQL = "postgresql" // everything that the one of the site has, also if its databases are empty
	UseBackups    = "backups"    // of all sites, on this server
	UseMariaDB    = "mariadb"    // what it has besides the databases of the sites
)

// DiskUsage says what takes how much.
type DiskUsage struct{ Uses []DiskUse }

// Measuring reports whether at least one of them is being measured.
func (u DiskUsage) Measuring() bool {
	return slices.ContainsFunc(u.Uses, func(u DiskUse) bool { return u.Measuring })
}

// DiskUse is what a site takes, or something else.
type DiskUse struct {
	Name string    // the domain of a site, UseBackups or UseMariaDB
	Time time.Time // of the number, zero if there is none yet

	// Parts has the bytes on the disk, which is not how large the files say they are, by UseFiles and so on.
	Parts   map[string]int64
	AtLeast bool   // something could not be looked at
	Failed  string // why the last attempt has brought no number, or ""

	Measuring bool // it is being measured anew, or waits for its turn

	Grown int64 // since Days ago, below 0 if it is less now
	Days  int   // 7 at most, and 0 if there is nothing to compare with
}

// Bytes is all of it.
func (u DiskUse) Bytes() (all int64) {
	for _, bytes := range u.Parts {
		all += bytes
	}
	return all
}

// Incomplete reports whether it can be more than Bytes by now: not all could be counted, or the last attempt has failed.
func (u DiskUse) Incomplete() bool { return u.AtLeast || u.Failed != "" }

// IsSite reports whether it is about a site.
func (u DiskUse) IsSite() bool { return u.Name != UseBackups && u.Name != UseMariaDB }

// CountedUsage is what "simple-panel fsop usage" writes: the bytes of each directory that it could open.
type CountedUsage struct {
	Bytes   map[string]int64
	AtLeast bool
}
