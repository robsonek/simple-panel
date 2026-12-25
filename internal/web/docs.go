package web

import (
	"regexp"
	"strings"
)

// documentation is where the documentation is that fits the version of this program.
type documentation string

// releaseVersion is the version of a package that was made from a tag, see scripts/build-deb.sh. A
// build from any other commit has "+git" or "~git" in it.
var releaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(~[a-z0-9.]+)?$`)

// documentationOf returns that of a release, or the newest one if the version has no tag.
func documentationOf(version string) documentation {
	tag := "main"
	if releaseVersion.MatchString(version) && !strings.Contains(version, "~git") {
		tag = "v" + strings.Replace(version, "~", "-", 1)
	}
	return documentation("https://github.com/robsonek/simple-panel/blob/" + tag + "/")
}

// page returns the address of a file of the repository.
func (d documentation) page(file string) string { return string(d) + file }
