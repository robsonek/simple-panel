package ident

import (
	"slices"
	"testing"
	"time"
)

func TestParsePHPVersion(t *testing.T) {
	var cases []parseCase
	for _, v := range []string{"7.4", "8.0", "8.1", "8.2", "8.3", "8.4", "8.5", "8.6"} {
		cases = append(cases, parseCase{v, v, true})
	}
	for _, v := range []string{"", "7.3", "8.7", "9.0", "8", "8.3.1", "08.3", " 8.3", "8.3\n", "php8.3"} {
		cases = append(cases, parseCase{v, "", false})
	}
	runParse(t, ParsePHPVersion, cases)
}

func TestPHPVersionEOL(t *testing.T) {
	for v, want := range map[string]string{
		"7.4": "2022-11-28", "8.0": "2023-11-26", "8.1": "2025-12-31", "8.2": "2026-12-31",
		"8.3": "2027-12-31", "8.4": "2028-12-31", "8.5": "2029-12-31", "8.6": "2030-12-31",
	} {
		p, err := ParsePHPVersion(v)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.EOL().Format(time.DateOnly); got != want || p.EOL().Location() != time.UTC {
			t.Errorf("EOL(%s) = %v, want %s UTC", v, p.EOL(), want)
		}
	}
	if !(PHPVersion{}).EOL().IsZero() {
		t.Error("EOL of the zero version should be the zero time")
	}
}

func TestPHPVersions(t *testing.T) {
	var got []string
	for _, v := range PHPVersions() {
		got = append(got, v.String())
	}
	if want := []string{"7.4", "8.0", "8.1", "8.2", "8.3", "8.4", "8.5", "8.6"}; !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
}

// A new server and a new site begin with a version that still gets fixes. If this fails, it is time
// for another one, see DefaultPHP.
func TestDefaultPHPStillGetsFixes(t *testing.T) {
	v := DefaultPHP()
	if !slices.Contains(PHPVersions(), v) || !time.Now().AddDate(1, 0, 0).Before(v.EOL()) {
		t.Errorf("PHP %s gets fixes until %v, which is less than a year", v, v.EOL())
	}
}
