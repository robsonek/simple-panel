package ident

import "testing"

func TestParseRedisName(t *testing.T) {
	var cases []parseCase
	for _, name := range RedisNames() {
		cases = append(cases, parseCase{name.String(), name.String(), true})
	}
	// It becomes part of a unit, of a path and of an argument.
	for _, s := range []string{"", "Main", "main ", "main\n", "third", "main-second", "../main", "main.service", "-main"} {
		cases = append(cases, parseCase{s, "", false})
	}
	runParse(t, ParseRedisName, cases)
	if names := RedisNames(); len(names) != 2 || names[0].String() != "main" || names[1].String() != "second" {
		t.Errorf("%v", names)
	}
}
