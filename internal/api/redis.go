package api

import "github.com/robsonek/simple-panel/internal/ident"

// Operations on the instances of Redis of sites. An instance runs as the user of its site, and only
// that user can reach it.
const (
	// OpRedisApply takes a RedisApply, gives the instances in it these settings, and removes those that
	// it names. The first one on a server also brings the package and its repository, so
	// this can take minutes. The instances of a disabled site go on.
	OpRedisApply = "redis.apply"

	// OpRedisStatus takes a SiteRef and returns a RedisStatus.
	OpRedisStatus = "redis.status"
)

const (
	// MinRedisMemory is the least that an instance can have, in MB. The most is half of the memory of
	// the server, see MaxRedisMemory. DefaultRedisMemory is what a new one gets.
	MinRedisMemory     = 16
	DefaultRedisMemory = 256

	// RedisMemoryLimit only keeps nonsense away where nobody knows the memory of the server, and from
	// a backup.
	RedisMemoryLimit = 1 << 20 // MB
)

// MaxRedisMemory returns the most that an instance can have on a server with that much memory, or 0 if
// that is not known. Both are in MB.
func MaxRedisMemory(serverMB int) int {
	if serverMB <= 0 {
		return 0
	}
	return max(MinRedisMemory, serverMB/2)
}

// RedisInstance is an instance as somebody wants it.
type RedisInstance struct {
	Name     ident.RedisName
	MemoryMB int // from MinRedisMemory to MaxRedisMemory
	// Refuse: when it is full, it takes no new data and keeps all that it has, also over a crash, but
	// for the last second. That is for a queue and for sessions. Without it, what was used least
	// recently goes when it is full, and what has come within the last minutes is lost in a crash.
	// That is for a cache.
	Refuse bool
}

// RedisApply has the instances of a site that are to be set up or changed. All others stay as they are: a
// request about one of them says nothing about another one, which can be different on the server than the
// panel shows it.
type RedisApply struct {
	Site      ident.Domain
	User      ident.SiteUser // ident.DeriveSiteUser(Site)
	Instances []RedisInstance
	// Remove has the names of those that go, with all of their data, if they are there. It must be
	// there even if it is empty.
	Remove []ident.RedisName
	// New has those of Instances that the server does not have, so far as the panel knows. If it has one
	// of them, nothing is done: nobody has seen it, and it can have data that these settings would
	// remove. Without it, an instance that is there gets the settings of this request.
	New []ident.RedisName `json:",omitempty"`
}

// RedisSocket is where the user of a site reaches one of its instances. It is next to the data, because the
// site cannot write anywhere on /run. The path of a socket can have 107 characters, and this has 76 at most.
func RedisSocket(user ident.SiteUser, name ident.RedisName) string {
	return "/var/lib/simple-panel/redis/" + user.String() + "-" + name.String() + "/redis.sock"
}

// RedisStatus describes the instances of a site as they are on the server.
type RedisStatus struct {
	Version   string                // of the installed Redis, "" if there is none
	Unclear   bool                  // it is not known whether there is one
	Instances []RedisInstanceStatus // in the order of ident.RedisNames
}

// RedisInstanceStatus describes one instance. What follows after Socket is what the instance says
// about itself. The site can change that, so nothing of it is certain.
type RedisInstanceStatus struct {
	RedisInstance        // as it was applied last
	State         string // one of those of ServiceState
	Socket        string // see RedisSocket

	UsedBytes  int64
	LimitBytes int64 // 0 if it has none, or did not answer
	Evicted    int64 // how many entries have gone since its start because it was full
	// Refusing: it takes no new data right now, because it is full or cannot write to the disk.
	Refusing bool
	// Altered: it has another limit or does something else when it is full than was applied. During a change
	// that is on its way, otherwise the site has done it.
	Altered bool
	// Problem says in sentences what is wrong with it, or is empty.
	Problem string
}
