// Package randomtest is for tests that do random things and compare the result with a rule or a
// model. Each seed always does the same, so every failure can be repeated. "make test" only takes
// a few seeds, the same ones each time, and "make random" many others.
package randomtest

import (
	"os"
	"strconv"
	"testing"
)

// Each calls run in a test of its own for every seed: from 1 to usual, or to short with -short.
// RANDOM_SEEDS is another number of them, and RANDOM_FROM another first one. A failure of
// TestX/123 comes back with
//
//	RANDOM_FROM=123 RANDOM_SEEDS=1 go test ./internal/... -run 'TestX$'
func Each(t *testing.T, usual, short int, run func(t *testing.T, seed uint64)) {
	t.Helper()
	count, first := uint64(usual), uint64(1)
	if testing.Short() {
		count = uint64(short)
	}
	for name, value := range map[string]*uint64{"RANDOM_SEEDS": &count, "RANDOM_FROM": &first} {
		text := os.Getenv(name)
		if text == "" {
			continue
		}
		var err error
		if *value, err = strconv.ParseUint(text, 10, 64); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for seed := first; seed < first+count; seed++ {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) { run(t, seed) })
	}
}
