package apt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Upstream are the repositories that the setup adds to every server.
var Upstream = []Repo{Sury, Nginx}

// Wanted are those that the agent adds once a site wants what they have.
var Wanted = []Repo{MariaDB, PostgreSQL, Redis}

const (
	// PanelName is the Name of the repository of the panel itself.
	PanelName = "panel"

	// PanelSource is its source, which install.sh writes.
	PanelSource = "/etc/apt/sources.list.d/simple-panel.sources"

	// AutomaticConf says from where unattended-upgrades installs. apt merges its lists over all
	// files and takes the last of single values, so this name has to sort after those of
	// Debian: 20auto-upgrades and 50unattended-upgrades.
	AutomaticConf = "/etc/apt/apt.conf.d/52simple-panel-unattended-upgrades"

	aptConfig = "/usr/bin/apt-config"
)

// periodic turns the daily run on. A file that apt reads later can turn it off again, see
// Automatic.Off.
const periodic = `APT::Periodic::Enable "1";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
`

// ErrNoAddress means that the file of a repository does not say where it is, so somebody has
// changed it.
var ErrNoAddress = errors.New("it has no address of the repository; run install.sh again")

// ReadPanelRepo returns the repository of the panel from the file that install.sh has written,
// or nil if there is none: the package may have been installed in another way. The owner may
// have written the file in another way, as deb822 allows it.
func ReadPanelRepo(path string) (*Repo, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if uri := firstURI(string(data)); uri != "" {
		return &Repo{Name: PanelName, Origin: "simple-panel", Suite: "stable", Components: []string{"main"}, URI: uri}, nil
	}
	return nil, fmt.Errorf("%s: %w", path, ErrNoAddress)
}

// firstURI returns the first address in a deb822 source file, or "". The names of fields can be
// written in any letters, and a value can go on in lines that begin with a space.
func firstURI(source string) string {
	in := false
	for line := range strings.Lines(source) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		value := line
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			var name string
			name, value, _ = strings.Cut(line, ":")
			in = strings.EqualFold(strings.TrimSpace(name), "URIs")
		}
		if fields := strings.Fields(value); in && len(fields) > 0 && strings.Contains(fields[0], "://") {
			return fields[0]
		}
	}
	return ""
}

// RenderAutomatic returns the content of AutomaticConf. The repositories whose names are in
// manual are left out: their updates wait until somebody installs them.
func RenderAutomatic(repos []Repo, manual []string) []byte {
	return append(RenderOrigins(repos, manual...), periodic...)
}

// Automatic is what apt and unattended-upgrades do by themselves, as apt reads it from all of
// its files. Those of the owner count as well.
type Automatic struct {
	patterns  []string // of Origins-Pattern and Allowed-Origins, as in Origins-Pattern
	Blacklist []string // regular expressions of packages that are left out
	Only      []string // if there are any, all other packages are left out
	Days      []string // if there are any, nothing is installed on others
	values    map[string]string
}

var configLine = regexp.MustCompile(`^(APT::Periodic::[A-Za-z-]+|Unattended-Upgrade::(?:Origins-Pattern|Allowed-Origins|Package-Blacklist|Package-Whitelist|Update-Days)::) "(.*)";$`)

// ReadAutomatic asks apt.
func ReadAutomatic(ctx context.Context, r sysrun.Runner) (Automatic, error) {
	res, err := r.Run(ctx, sysrun.Cmd{Path: aptConfig, Args: []string{"dump"}})
	if err != nil {
		return Automatic{}, fmt.Errorf("apt cannot read its configuration: %w", withStderr(err))
	}
	return parseAutomatic(res.Stdout), nil
}

func parseAutomatic(dump string) Automatic {
	a := Automatic{values: map[string]string{}}
	for line := range strings.Lines(dump) {
		m := configLine.FindStringSubmatch(strings.TrimRight(line, "\n"))
		if m == nil {
			continue
		}
		switch name, value := m[1], m[2]; name {
		case "Unattended-Upgrade::Origins-Pattern::":
			a.patterns = append(a.patterns, value)
		case "Unattended-Upgrade::Allowed-Origins::":
			// "origin:archive" or "origin archive"
			origin, archive, ok := strings.Cut(value, ":")
			if !ok {
				origin, archive, _ = strings.Cut(value, " ")
			}
			a.patterns = append(a.patterns, "o="+strings.TrimSpace(origin)+",a="+strings.TrimSpace(archive))
		case "Unattended-Upgrade::Package-Blacklist::":
			a.Blacklist = append(a.Blacklist, value)
		case "Unattended-Upgrade::Package-Whitelist::":
			a.Only = append(a.Only, value)
		case "Unattended-Upgrade::Update-Days::":
			a.Days = append(a.Days, value)
		default:
			a.values[name] = value
		}
	}
	return a
}

// Off returns those settings that keep everything from being installed by itself.
func (a Automatic) Off() []string {
	var off []string
	for _, setting := range []string{"APT::Periodic::Enable", "APT::Periodic::Update-Package-Lists", "APT::Periodic::Unattended-Upgrade"} {
		value, ok := a.values[setting]
		if !ok && setting == "APT::Periodic::Enable" {
			continue // it is on unless somebody turns it off
		}
		// A number of days, "12h" and "always" are other ways to turn it on.
		if value == "" || strings.Trim(value, "0") == "" {
			off = append(off, setting)
		}
	}
	return off
}

// release has what a pattern of unattended-upgrades can ask for.
type release struct{ origin, label, archive, codename, component, site string }

var distribution = strings.NewReplacer("${distro_id}", "Debian", "${distro_codename}", "trixie")

// covers returns the first pattern that lets unattended-upgrades install from a release, or "".
func (a Automatic) covers(of release) string {
	for _, pattern := range a.patterns {
		if matches(pattern, of) {
			return pattern
		}
	}
	return ""
}

// matches does what match_whitelist_string of unattended-upgrades does.
func matches(pattern string, of release) bool {
	if strings.TrimSpace(pattern) == "" {
		return false
	}
	for token := range strings.SplitSeq(strings.ReplaceAll(pattern, `\,`, "%2C"), ",") {
		what, want, ok := strings.Cut(token, "=")
		if !ok {
			return false
		}
		var is string
		switch strings.TrimSpace(what) {
		case "o", "origin":
			is = of.origin
		case "l", "label":
			is = of.label
		case "a", "suite", "archive":
			is = of.archive
		case "c", "component":
			is = of.component
		case "site":
			is = of.site
		case "n", "codename":
			is = of.codename
		default:
			return false
		}
		want = distribution.Replace(strings.ReplaceAll(strings.TrimSpace(want), "%2C", ","))
		if !glob(want).MatchString(is) {
			return false
		}
	}
	return true
}

// glob is fnmatch of Python.
func glob(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 1 {
				b.WriteString(`\[`)
				continue
			}
			set := strings.ReplaceAll(pattern[i+1:i+1+end], `\`, `\\`)
			if rest, ok := strings.CutPrefix(set, "!"); ok {
				set = "^" + rest
			}
			b.WriteString("[" + set + "]")
			i += end + 1
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	re, err := regexp.Compile(b.String() + "$")
	if err != nil {
		return regexp.MustCompile("^" + regexp.QuoteMeta(pattern) + "$")
	}
	return re
}

// Covers returns the pattern that lets unattended-upgrades install from a repository, or "" if
// it leaves that alone.
func (a Automatic) Covers(repo Repo) string {
	of := release{origin: repo.Origin, codename: repo.Suite, site: repo.Host()}
	// What the repository says about itself, once apt has read that.
	if data, err := repo.releaseFile(); err == nil {
		head, _, _ := strings.Cut(string(data), "\nMD5Sum:")
		head, _, _ = strings.Cut(head, "\nSHA256:")
		for line := range strings.Lines(head) {
			key, value, _ := strings.Cut(strings.TrimSpace(line), ": ")
			switch key {
			case "Origin":
				of.origin = value
			case "Label":
				of.label = value
			case "Suite":
				of.archive = value
			case "Codename":
				of.codename = value
			}
		}
	}
	for _, component := range repo.Components {
		of.component = component
		if pattern := a.covers(of); pattern != "" {
			return pattern
		}
	}
	return ""
}

// CoversSecurity reports whether unattended-upgrades installs the security updates of Debian.
func (a Automatic) CoversSecurity() bool {
	return slices.ContainsFunc([]string{"security.debian.org", "deb.debian.org"}, func(site string) bool {
		return a.covers(release{origin: "Debian", label: "Debian-Security", archive: "stable-security", codename: "trixie-security", component: "main", site: site}) != ""
	})
}

// LeavesOut reports whether the owner has kept a package from being updated by itself, by its name.
// The patterns count from the beginning of the name, as in unattended-upgrades. One that only
// Python understands does not count.
func (a Automatic) LeavesOut(name string) bool {
	name, _, _ = strings.Cut(name, ":")
	has := func(patterns []string) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool {
			re, err := regexp.Compile(`^(?:` + pattern + `)`)
			return err == nil && re.MatchString(name)
		})
	}
	return has(a.ForeignBlacklist()) || len(a.Only) > 0 && !has(a.Only)
}

// ForeignBlacklist are the packages that the owner has kept from being updated by themselves.
func (a Automatic) ForeignBlacklist() []string {
	var own []string
	for _, repo := range Upstream {
		own = append(own, repo.Unversioned...)
	}
	return slices.DeleteFunc(slices.Clone(a.Blacklist), func(pattern string) bool { return slices.Contains(own, pattern) })
}

// Altered returns the file of a repository that is not as this version of the panel writes it,
// or "". Its keyring does not count, because EnsureRepo renews that. Neither do preferences for another
// line of versions, see Outdated.
func (r Repo) Altered() (string, error) {
	for _, f := range []file{{path: r.sourcePath(), want: r.source()}, {path: r.preferencesPath(), want: r.preferences()}} {
		present, err := readOptional(f.path)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(present, f.want) && !(f.path == r.preferencesPath() && r.otherLine(present)) {
			return f.path, nil
		}
	}
	return "", nil
}

// Outdated reports whether the preferences are those of an earlier version of the panel, for another line of
// versions. EnsureRepo brings them up to date.
func (r Repo) Outdated() (bool, error) {
	present, err := readOptional(r.preferencesPath())
	return err == nil && r.otherLine(present), err
}

// versionPin is a pin on a line of versions as the panel writes it, such as 6:8.12.*. Somebody who holds a
// certain version back writes another one, and that stays.
var versionPin = regexp.MustCompile(`(?m)^Pin: version [0-9]+:[0-9]+\.[0-9]+\.\*$`)

// otherLine reports whether preferences differ from those of this version in nothing but the line of
// versions that they allow.
func (r Repo) otherLine(present []byte) bool {
	want := r.preferences()
	if r.Version == "" || bytes.Equal(present, want) {
		return false
	}
	return bytes.Equal(versionPin.ReplaceAll(present, nil), versionPin.ReplaceAll(want, nil))
}

// releaseFile is what apt has downloaded, see indexed.
func (r Repo) releaseFile() ([]byte, error) {
	_, rest, _ := strings.Cut(r.URI, "://")
	name := strings.ReplaceAll(strings.TrimSuffix(rest, "/"), "/", "_") + "_dists_" + r.Suite
	data, err := os.ReadFile(filepath.Join(listsDir, name+"_InRelease"))
	if errors.Is(err, fs.ErrNotExist) {
		data, err = os.ReadFile(filepath.Join(listsDir, name+"_Release"))
	}
	return data, err
}

// ManualPath names the repositories whose updates are not installed by themselves. The agent and
// the setup render AutomaticConf from it.
const ManualPath = "/etc/simple-panel/updates.json"

type manualRecord struct{ Manual []string }

// ReadManual returns the names in a file such as ManualPath. Without the file there are none.
func ReadManual(path string) ([]string, error) {
	data, err := readOptional(path)
	if err != nil || data == nil {
		return nil, err
	}
	var record manualRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return record.Manual, nil
}

// RenderManual is the opposite of ReadManual.
func RenderManual(names []string) []byte {
	data, err := json.MarshalIndent(manualRecord{append([]string{}, names...)}, "", "  ")
	if err != nil {
		panic(err) // it only has texts
	}
	return append(data, '\n')
}
