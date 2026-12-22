package ident

import (
	"encoding/json"
	"regexp"
	"strings"
)

// An allow-list, because the directory is written into the nginx configuration.
var publicDirPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

const maxPublicDirLen = 255

// PublicDir is the served directory, relative to the site root. The zero value
// is the site root itself and is valid.
type PublicDir struct{ path string }

func ParsePublicDir(s string) (PublicDir, error) {
	fail := func(reason string) (PublicDir, error) {
		return PublicDir{}, invalid("public directory", s, reason)
	}
	if s == "" {
		return PublicDir{}, nil
	}
	if len(s) > maxPublicDirLen {
		return fail("the path is too long")
	}
	if !publicDirPattern.MatchString(s) {
		return fail("use a relative path such as public or current/public, with letters, digits, . _ -")
	}
	for part := range strings.SplitSeq(s, "/") {
		if part == "." || part == ".." {
			return fail(". and .. are not allowed")
		}
	}
	return PublicDir{s}, nil
}

func (d PublicDir) String() string { return d.path }

func (d PublicDir) MarshalJSON() ([]byte, error) { return json.Marshal(d.path) }

func (d *PublicDir) UnmarshalJSON(data []byte) error {
	return unmarshalString(d, data, ParsePublicDir)
}
