package plan

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// A test that is in no share would never run, and nobody would miss it.
func TestEveryTestIsInExactlyOneShare(t *testing.T) {
	tests, err := Tests("..")
	if err != nil {
		t.Fatal(err)
	}
	// As a second way to find them, without the parser.
	files, err := filepath.Glob("../*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), "//go:build vm\n") {
			continue
		}
		for _, m := range regexp.MustCompile(`(?m)^func (Test\w*)\(\w+ \*testing\.T\)`).FindAllStringSubmatch(string(data), -1) {
			names = append(names, m[1])
		}
	}
	slices.Sort(names)
	if len(names) < 100 {
		t.Fatalf("only %d tests", len(names))
	}
	for _, n := range []int{1, 2, 14, 40} {
		var got []string
		longest, all := 0, 0
		for _, share := range Shares(tests, n) {
			takes := Takes(share)
			longest, all = max(longest, takes), all+takes
			for _, base := range []string{"clean", "web"} {
				for _, test := range Of(share, base) {
					got = append(got, test.Name)
				}
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, names) {
			t.Errorf("%d shares have\n%q\nwant\n%q", n, got, names)
		}
		// Nobody waits long for the last one, unless a single test takes that long.
		if most := max(all*5/4/n, tests[0].Seconds); longest > max(most, Takes([]Test{slices.MaxFunc(tests, func(a, b Test) int { return a.Seconds - b.Seconds })})) {
			t.Errorf("of %d shares one takes %d s, and all together %d s", n, longest, all)
		}
	}
	// What is no test any more must not stay in the table.
	seconds, err := durations("../durations.txt")
	if err != nil {
		t.Fatal(err)
	}
	for name := range seconds {
		if !slices.Contains(names, name) {
			t.Errorf("durations.txt has %s, which is no test", name)
		}
	}
}

func TestANewTestHasAShare(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a_test.go", "//go:build vm\n\npackage vm\n\nfunc TestMain(m *testing.M) {}\nfunc TestOld(t *testing.T) { needCleanBase(t) }\nfunc TestNew(t *testing.T) { server(t) }\nfunc server(t *testing.T) { needWebBase(t) }\nfunc needWebBase(t *testing.T) {}\nfunc needCleanBase(t *testing.T) {}\n")
	write("b_test.go", "//go:build !vm\n\npackage vm\n\nfunc TestOnTheHost(t *testing.T) {}\n")
	write("durations.txt", "# comment\nTestOld 17\n")
	tests, err := Tests(dir)
	want := []Test{{"TestNew", "web", unknown, false}, {"TestOld", "clean", 17, true}}
	if err != nil || !slices.Equal(tests, want) {
		t.Errorf("%+v, %v, want %+v", tests, err, want)
	}
	for _, wrong := range []string{"TestOld", "TestOld x", "TestOld 0", "TestOld 1 2", "TestOld 1\nTestOld 2"} {
		write("durations.txt", wrong+"\n")
		if tests, err := Tests(dir); err == nil {
			t.Errorf("%q: %+v", wrong, tests)
		}
	}
}

func TestSharesOfAnyTests(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var tests []Test
		for i := range rnd.IntN(60) {
			tests = append(tests, Test{Name: "Test" + string(rune('A'+i)), Base: []string{"clean", "web"}[rnd.IntN(2)], Seconds: 1 + rnd.IntN(900)})
		}
		n := 1 + rnd.IntN(20)
		var got []Test
		for _, share := range Shares(tests, n) {
			got = append(got, share...)
		}
		byName := func(a, b Test) int { return strings.Compare(a.Name, b.Name) }
		slices.SortFunc(tests, byName)
		if slices.SortFunc(got, byName); !slices.Equal(got, tests) {
			t.Fatalf("%d shares of %v have %v", n, tests, got)
		}
	}
}
