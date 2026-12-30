package ident

import (
	"regexp"
	"strings"
)

var programNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// ProgramName tells the programs of a site apart that run all the time.
type ProgramName struct{ name string }

func ParseProgramName(s string) (ProgramName, error) {
	if !programNamePattern.MatchString(s) || strings.HasSuffix(s, "-") {
		return ProgramName{}, invalid("name of a program", s, "use up to 31 lower-case letters from a to z, digits or -, starting with a letter and not ending with -")
	}
	return ProgramName{s}, nil
}

func (n ProgramName) String() string { return n.name }

func (n ProgramName) MarshalJSON() ([]byte, error) {
	return marshalString("name of a program", n.name)
}

func (n *ProgramName) UnmarshalJSON(data []byte) error {
	return unmarshalString(n, data, ParseProgramName)
}
