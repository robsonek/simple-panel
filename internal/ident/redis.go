package ident

import (
	"slices"
	"strings"
)

// redisNames are the instances of Redis that a site can have: one for its cache, and a second one that
// must not lose anything when it is full, such as a queue.
var redisNames = []string{"main", "second"}

// RedisName tells the instances of Redis of a site apart.
type RedisName struct{ name string }

func ParseRedisName(s string) (RedisName, error) {
	if !slices.Contains(redisNames, s) {
		return RedisName{}, invalid("name of a Redis instance", s, "expected %s", strings.Join(redisNames, " or "))
	}
	return RedisName{s}, nil
}

// RedisNames returns all of them, the first one that a site gets first.
func RedisNames() []RedisName {
	names := make([]RedisName, len(redisNames))
	for i, name := range redisNames {
		names[i] = RedisName{name}
	}
	return names
}

func (n RedisName) String() string { return n.name }

func (n RedisName) MarshalJSON() ([]byte, error) {
	return marshalString("name of a Redis instance", n.name)
}

func (n *RedisName) UnmarshalJSON(data []byte) error {
	return unmarshalString(n, data, ParseRedisName)
}
