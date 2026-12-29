package plan

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Test is a test for the VMs.
type Test struct {
	Name string
	Base string // what run.sh clones for it: clean or web
	// Seconds is how long it takes, from durations.txt. Known is false for a test that is not there yet.
	Seconds int
	Known   bool
}

// unknown is how long a test counts that is not in durations.txt. That is more than most take.
const unknown = 300

// Tests returns all tests of the files in dir, by name.
func Tests(dir string) ([]Test, error) {
	code, err := Read(dir)
	if err != nil {
		return nil, err
	}
	seconds, err := durations(filepath.Join(dir, "durations.txt"))
	if err != nil {
		return nil, err
	}
	var tests []Test
	for name := range code {
		if !strings.HasPrefix(name, "Test") || name == "TestMain" {
			continue
		}
		test := Test{Name: name, Base: "clean", Seconds: unknown}
		if names, _ := Used(code, name); names["needWebBase"] {
			test.Base = "web"
		}
		if n, ok := seconds[name]; ok {
			test.Seconds, test.Known = n, true
		}
		tests = append(tests, test)
	}
	slices.SortFunc(tests, func(a, b Test) int { return strings.Compare(a.Name, b.Name) })
	return tests, nil
}

// durations reads lines with a name and a number of seconds.
func durations(path string) (map[string]int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	seconds := map[string]int{}
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		line, _, _ := strings.Cut(lines.Text(), "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		n := 0
		if len(fields) == 2 {
			n, err = strconv.Atoi(fields[1])
		}
		if len(fields) != 2 || err != nil || n <= 0 || seconds[fields[0]] != 0 {
			return nil, fmt.Errorf("%s: %q is no name with its seconds, or is there twice", path, lines.Text())
		}
		seconds[fields[0]] = n
	}
	return seconds, lines.Err()
}

// atOnce is how many VMs run.sh has at a time in a share, and around is what each of them takes besides the test: to clone and to
// start it.
const (
	atOnce = 2
	around = 40
)

// Shares divides the tests among n computers so that all of them take about as long. Each test is in exactly one share.
func Shares(tests []Test, n int) [][]Test {
	shares := make([][]Test, n)
	// The longest ones first, each to whoever would be done first with it.
	for _, test := range slices.SortedFunc(slices.Values(tests), longestFirst) {
		best := 0
		for i := range shares {
			if Takes(append(slices.Clip(shares[i]), test)) < Takes(append(slices.Clip(shares[best]), test)) {
				best = i
			}
		}
		shares[best] = append(shares[best], test)
	}
	return shares
}

func longestFirst(a, b Test) int {
	return cmp.Or(cmp.Compare(b.Seconds, a.Seconds), strings.Compare(a.Name, b.Name))
}

// Takes is how many seconds run.sh takes for a share: first for all tests of one base, then for the others, and always for as many at
// a time as there may be VMs. The next ones wait for all of them. The tests are sorted, so that these take about as long.
func Takes(share []Test) (seconds int) {
	for _, base := range []string{"clean", "web"} {
		for batch := range slices.Chunk(Of(share, base), atOnce) {
			seconds += batch[0].Seconds + around
		}
	}
	return seconds
}

// Of returns the tests of a share with this base in the order in which they run.
func Of(share []Test, base string) []Test {
	return slices.SortedFunc(func(yield func(Test) bool) {
		for _, test := range share {
			if test.Base == base && !yield(test) {
				return
			}
		}
	}, longestFirst)
}
