package ident

import (
	"maps"
	"slices"
	"time"
)

// phpEOL maps every supported PHP version to its end of life: the last day on which PHP itself
// supports it, as https://www.php.net/supported-versions.php says.
var phpEOL = map[string]time.Time{
	"7.4": date(2022, time.November, 28),
	"8.0": date(2023, time.November, 26),
	"8.1": date(2025, time.December, 31),
	"8.2": date(2026, time.December, 31),
	"8.3": date(2027, time.December, 31),
	"8.4": date(2028, time.December, 31),
	"8.5": date(2029, time.December, 31),
	"8.6": date(2030, time.December, 31),
}

func date(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// PHPVersion is a supported PHP release such as "8.3".
type PHPVersion struct{ version string }

// DefaultPHP is the version that the setup installs on a new server, and that a new site gets if it is
// installed. A server that was set up with an earlier one keeps that and gets no other by itself.
func DefaultPHP() PHPVersion { return PHPVersion{"8.5"} }

func ParsePHPVersion(s string) (PHPVersion, error) {
	if _, ok := phpEOL[s]; !ok {
		return PHPVersion{}, invalid("PHP version", s, "supported versions are 7.4 and 8.0 to 8.6")
	}
	return PHPVersion{s}, nil
}

// PHPVersions returns every supported version, the oldest first.
func PHPVersions() []PHPVersion {
	var versions []PHPVersion
	for _, v := range slices.Sorted(maps.Keys(phpEOL)) {
		versions = append(versions, PHPVersion{v})
	}
	return versions
}

// EOL is the last day on which PHP itself supports a version, or the zero time for an unset version.
func (v PHPVersion) EOL() time.Time { return phpEOL[v.version] }

func (v PHPVersion) String() string { return v.version }

func (v PHPVersion) MarshalJSON() ([]byte, error) { return marshalString("PHP version", v.version) }

func (v *PHPVersion) UnmarshalJSON(data []byte) error {
	return unmarshalString(v, data, ParsePHPVersion)
}
