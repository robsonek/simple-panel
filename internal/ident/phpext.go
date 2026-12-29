package ident

import (
	"slices"
	"strings"
)

// phpExtensions are the extensions that the panel can add to a version of PHP. Sury has each of them
// for every version of PHPVersions, for amd64 and arm64. What is not here is so on purpose:
//   - igbinary is there already, because redis needs it, and would take that along when it goes.
//   - memcached brings a second extension that would stay, and needs a server that the panel does not
//     install. redis does the same.
//   - xdebug and everything that runs programs or listens on a port would open the sites to others.
var phpExtensions = []string{"apcu", "gmp", "imagick", "ldap", "mongodb", "pgsql", "soap"}

// comesWithPHP are the extensions that each version has from the start: those that the panel installs, and what they bring
// along, some of it only with some versions.
var comesWithPHP = []string{"bcmath", "curl", "gd", "igbinary", "intl", "json", "mbstring", "mysql", "opcache", "readline", "redis", "sqlite3", "xml", "zip"}

// ComesWithPHP reports whether an extension is one of these. Any other one was added, by the panel or by somebody on the server.
func ComesWithPHP(name string) bool { return slices.Contains(comesWithPHP, name) }

// PHPExtension is an extension that the panel can add to PHP, such as "imagick".
type PHPExtension struct{ name string }

func ParsePHPExtension(s string) (PHPExtension, error) {
	if !slices.Contains(phpExtensions, s) {
		return PHPExtension{}, invalid("PHP extension", s, "the panel can add %s", strings.Join(phpExtensions, ", "))
	}
	return PHPExtension{s}, nil
}

// PHPExtensions returns all of them, sorted.
func PHPExtensions() []PHPExtension {
	extensions := make([]PHPExtension, len(phpExtensions))
	for i, name := range phpExtensions {
		extensions[i] = PHPExtension{name}
	}
	return extensions
}

func (e PHPExtension) String() string { return e.name }

func (e PHPExtension) MarshalJSON() ([]byte, error) { return marshalString("PHP extension", e.name) }

func (e *PHPExtension) UnmarshalJSON(data []byte) error {
	return unmarshalString(e, data, ParsePHPExtension)
}
