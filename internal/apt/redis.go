package apt

// Everything that depends on who the packages of Redis come from is in this file.

const (
	// RedisLine is the line of versions that the panel installs and updates. A new version of the panel
	// moves on to the next one: the support of a line ends some months after the next has come out.
	RedisLine = "8.12"

	// RedisServer is the program, RedisClient the one that talks to it, and RedisService the service that
	// comes with the package. That is masked: each instance has a unit of its own.
	RedisServer  = "/usr/bin/redis-server"
	RedisClient  = "/usr/bin/redis-cli"
	RedisService = "redis-server.service"

	// RedisSource and RedisPreferences are files of the repository. Unlike those of Upstream, it is
	// only on servers on which a site has wanted an instance.
	RedisSource      = "/etc/apt/sources.list.d/simple-panel-redis.sources"
	RedisPreferences = "/etc/apt/preferences.d/simple-panel-redis.pref"
)

// Redis is the repository of the project itself. The key that signed it until December 2026 was
// exposed in a break-in and must never be accepted again: 54318FA4052D1E61A6B6F7BB5F4349D6BF53AA0C.
var Redis = Repo{
	Name:         "redis",
	Program:      "Redis",
	URI:          "https://packages.redis.io/deb/",
	Suite:        "trixie",
	Components:   []string{"main"},
	KeyURL:       "https://packages.redis.io/keys/deb",
	Fingerprints: []string{"7D18B3118601AE8E7164060C1DAFBC586C45B649"},
	Origin:       "packages.redis.io",
	Packages:     RedisPackages(),
	Version:      "6:" + RedisLine + ".*", // 6 is their epoch, and Debian has 5
}

// RedisPackages are what an instance needs: the server, and the tools with redis-cli, which the server
// needs in the same version.
func RedisPackages() []string { return []string{"redis-server", "redis-tools"} }

// ForeignRedis are the packages with a server that somebody can have installed himself. The panel does
// not take over any of them.
func ForeignRedis() []string { return []string{"redis-server", "valkey-server"} }
