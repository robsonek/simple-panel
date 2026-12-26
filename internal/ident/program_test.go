package ident

import (
	"strings"
	"testing"
)

func TestParseProgramName(t *testing.T) {
	longest := "a" + strings.Repeat("b", 30)
	var cases []parseCase
	for _, name := range []string{"horizon", "queue", "a", "queue-2", "a--b", longest} {
		cases = append(cases, parseCase{name, name, true})
	}
	// It becomes part of a unit, of paths and of arguments, and of a pattern for systemctl.
	for _, s := range []string{"", "Horizon", "-a", "a-", "2a", "a b", "a\n", "a.b", "a/b", "../a", "a*", "a@1", "a_b", "ż", longest + "c"} {
		cases = append(cases, parseCase{s, "", false})
	}
	runParse(t, ParseProgramName, cases)
}
