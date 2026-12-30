package ident

import (
	"encoding/json"
	"regexp"
	"strings"
)

// An allow-list, because the directory is written into the nginx configuration.
var publicDirPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

const maxPublicDirLen = 255

// PanelDir is the directory of the panel within that of a site. nginx cannot read
// it, and its content is not for visitors.
const PanelDir = ".sp"

// PublicDir is the served directory, relative to the site root. The zero value
// is the site root itself and is valid.
type PublicDir struct{ path string }

func ParsePublicDir(s string) (PublicDir, error) {
	fail := func(reason string, values ...any) (PublicDir, error) {
		return PublicDir{}, invalid("public directory", s, reason, values...)
	}
	if s == "" {
		return PublicDir{}, nil
	}
	if len(s) > maxPublicDirLen {
		return fail("the path is too long")
	}
	if !publicDirPattern.MatchString(s) {
		return fail("use a relative path such as public or current/public, with letters from a to z or A to Z, digits, . _ -")
	}
	if strings.Contains(s, "..") {
		return fail(".. is not allowed")
	}
	if first, _, _ := strings.Cut(s, "/"); first == PanelDir {
		return fail("%s belongs to the panel", PanelDir)
	}
	for part := range strings.SplitSeq(s, "/") {
		switch {
		case part == ".":
			return fail(". is not allowed")
		case strings.HasPrefix(part, "-"):
			return fail("a name cannot start with -")
		// A URI-based nginx rule would not see these in the root path.
		case part == ".git" || part == ".ssh":
			return fail(".git and .ssh cannot be served")
		}
	}
	return PublicDir{s}, nil
}

func (d PublicDir) String() string { return d.path }

func (d PublicDir) MarshalJSON() ([]byte, error) { return json.Marshal(d.path) }

func (d *PublicDir) UnmarshalJSON(data []byte) error {
	return unmarshalString(d, data, ParsePublicDir)
}
