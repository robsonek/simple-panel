package api

import (
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// OpDiskUsage takes a DiskUsageQuery and returns a DiskUsage. It only says what the agent has counted before, which goes
// on by itself.
const OpDiskUsage = "disk.usage"

// DiskUsageQuery asks for one site alone, or for everything.
type DiskUsageQuery struct {
	Site *ident.Domain `json:",omitempty"`
}

// What takes space on a disk. The first five are parts of a site.
const (
	UseFiles     = "files"
	UseTemporary = "temporary" // of its services, in /var/tmp
	UseLogs      = "logs"
	UseRedis     = "redis"
	UseDatabases = "databases"
	UseBackups   = "backups" // of all sites, on this server
	UseMariaDB   = "mariadb" // what it has besides the databases of the sites
)

// Amount is what something takes of a disk.
type Amount struct {
	Bytes int64 // on the disk, which is not how large the files say they are
	Files int64 // with the directories
}

// DiskUsage says what the disks are used for.
type DiskUsage struct {
	Sites  []SiteUse
	Others []OtherUse
	Disks  []DiskUse
	// UnknownDisks are the paths of those that did not answer at the last look, see ServerStatus.
	UnknownDisks []string
	Looked       time.Time // at the disks, which the agent does every few minutes. Zero if it has not yet
}

// SiteUse is how much a site takes.
type SiteUse struct {
	Domain ident.Domain
	Last   *SiteCount // nil if it was never counted
	// Failed says why the last attempt to count it, at Tried, has failed. It is "" if it has not.
	Failed string
	Tried  time.Time
	// Overdue: it should have been counted for a day. How often that is depends on how long it takes.
	Overdue bool
}

// SiteCount is one count of a site.
type SiteCount struct {
	Time time.Time     // when it ended
	Took time.Duration // until then

	Files, Temporary, Logs, Redis Amount
	Databases                     []DatabaseUse

	// OwnDisk: the directory of the site is a disk of its own, so Files is not on the one with the other sites.
	OwnDisk bool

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

// AtLeast reports whether the site can take more than its last count says, also because it could not be counted since.
func (u *SiteUse) AtLeast() bool { return u.Failed != "" || u.Last != nil && u.Last.AtLeast() }

// Total is everything together.
func (c *SiteCount) Total() Amount {
	return c.On([]string{UseFiles, UseTemporary, UseLogs, UseRedis, UseDatabases})
}

// Here returns what of these parts is on the disk that holds them for the sites: not the files, if this one has a disk of
// its own.
func (c *SiteCount) Here(holds []string) []string {
	if !c.OwnDisk {
		return holds
	}
	return slices.DeleteFunc(slices.Clone(holds), func(part string) bool { return part == UseFiles })
}

// On is what is on a disk that holds these parts.
func (c *SiteCount) On(holds []string) Amount {
	all := Amount{}
	add := func(part string, a Amount) {
		if slices.Contains(holds, part) {
			all.Bytes, all.Files = all.Bytes+a.Bytes, all.Files+a.Files
		}
	}
	add(UseFiles, c.Files)
	add(UseTemporary, c.Temporary)
	add(UseLogs, c.Logs)
	add(UseRedis, c.Redis)
	for _, db := range c.Databases {
		add(UseDatabases, db.Amount)
	}
	return all
}

// Sound reports whether no number is below 0.
func (c *SiteCount) Sound() bool {
	ok := c.Took >= 0 && c.Unseen >= 0
	for _, a := range []Amount{c.Files, c.Temporary, c.Logs, c.Redis} {
		ok = ok && a.Bytes >= 0 && a.Files >= 0
	}
	for _, db := range c.Databases {
		ok = ok && db.Bytes >= 0 && db.Files >= 0
	}
	return ok
}

// AtLeast reports whether the site takes more than was counted, or could.
func (c *SiteCount) AtLeast() bool { return c.Unseen > 0 || c.Late || len(c.Unknown) > 0 }

// AtLeastOn is AtLeast for a disk that holds these parts. The logs and the databases are looked at one by one, so what a
// count of the files has not seen says nothing about them.
func (c *SiteCount) AtLeastOn(holds []string) bool {
	return slices.ContainsFunc(holds, func(part string) bool {
		switch part {
		case UseFiles, UseTemporary, UseRedis:
			return c.Late || c.Unseen > 0 || slices.Contains(c.Unknown, part)
		}
		return slices.Contains(c.Unknown, part)
	})
}

// OtherUse is what else the panel knows about. It is not known if Time is zero.
type OtherUse struct {
	Name string // UseBackups or UseMariaDB
	Time time.Time
	// AtLeast: the time was over before all of it was counted.
	AtLeast bool
	Amount
}

// DiskUse is a disk with what is on it.
type DiskUse struct {
	Disk
	Holds   []string // UseFiles and so on
	Growing *Growing // nil if the disk does not fill, or if that is not known yet
}

// Growing says that a disk is full soon if it goes on like this.
type Growing struct {
	Files bool          // it runs out of files and not of space. All numbers are files then
	Span  time.Duration // 20 minutes, 2 hours or a day
	Pace  uint64        // so much more in each of them
	Room  uint64        // that was left at the fullest moment of the last day, or is left now if Span is shorter
	Left  time.Duration // until it is full

	// By are those that have certainly grown, the largest first, and MoreBy is how many there are besides.
	By     []Grown
	MoreBy int
	// Unsure are those that could not be counted as a whole, by the same names, those that failed first.
	Unsure     []string
	MoreUnsure int
	// Open is how many other sites were not counted twice in the time in question, or not lately, and OpenOthers has
	// UseBackups and UseMariaDB if that is so for them.
	Open       int
	OpenOthers []string
	// Steady is how many sites have something on this disk and have certainly not grown much. A site that has nothing there
	// is in none of these.
	Steady int
}

// Grown is a site, by its domain, or UseBackups or UseMariaDB, with its growth between two counts.
type Grown struct {
	Name     string
	More     int64
	From, To time.Time
}
