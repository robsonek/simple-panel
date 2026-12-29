package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func shares(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := run(append([]string{"-dir", ".."}, args...), &out)
	return out.String(), err
}

// What the jobs get from the list of numbers has to be all tests, and the last job wants a result for each.
func TestTheJobsRunEveryTest(t *testing.T) {
	out, err := shares(t, "-of", "14")
	var numbers []int
	if err != nil || json.Unmarshal([]byte(out), &numbers) != nil || len(numbers) != 14 {
		t.Fatalf("%q, %v", out, err)
	}
	dir := t.TempDir()
	names := map[string]bool{}
	for _, number := range numbers {
		out, err := shares(t, "-of", "14", "-number", strconv.Itoa(number))
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if err != nil || len(lines) != 2 || !strings.HasPrefix(lines[0], "clean") || !strings.HasPrefix(lines[1], "web") {
			t.Fatalf("%q, %v", out, err)
		}
		var results strings.Builder
		for _, field := range append(strings.Fields(lines[0])[1:], strings.Fields(lines[1])[1:]...) {
			name := strings.TrimSuffix(strings.TrimPrefix(field, "^"), "$")
			if names[name] {
				t.Errorf("%s is there twice", name)
			}
			names[name] = true
			results.WriteString(name + " ok 12\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "results-"+strconv.Itoa(number)+".txt"), []byte(results.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := shares(t, "-check", dir); err != nil || strings.Count(out, "| ok | 12 |") != len(names) {
		t.Errorf("%v\n%s", err, out)
	}
	// A job that has ended early.
	if err := os.Remove(filepath.Join(dir, "results-3.txt")); err != nil {
		t.Fatal(err)
	}
	if out, err := shares(t, "-check", dir); err == nil || !strings.Contains(out, "has 0 results") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestOnlySomeTests(t *testing.T) {
	const one, two = "TestSitesAreIsolated", "TestPackageInstall"
	if out, err := shares(t, "-of", "14", one, two); err != nil || out != "[1,2]\n" {
		t.Errorf("%q, %v", out, err)
	}
	if out, err := shares(t, "-of", "1", "-number", "1", one, two); err != nil || out != "clean\nweb ^"+two+"$ ^"+one+"$\n" && out != "clean\nweb ^"+one+"$ ^"+two+"$\n" {
		t.Errorf("%q, %v", out, err)
	}
	for _, args := range [][]string{{"TestThatIsNotThere"}, {"-of", "0"}, {"-of", "2", "-number", "3"}} {
		if out, err := shares(t, args...); err == nil {
			t.Errorf("%q: %s", args, out)
		}
	}
	for result, want := range map[string]string{
		one + " ok 5\n" + two + " ok 6\n":                      "",
		one + " ok 5\n" + two + " FAIL 6\n":                    two,
		one + " ok 5\n":                                        two,
		one + " ok 5\n" + one + " ok 5\n" + two + " ok 6\n":    one,
		one + " ok 5\n" + two + " ok 6\nTestAnotherOne ok 1\n": "TestAnotherOne",
		one + " ok 5\n" + two + " ok\n":                        two,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(result), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := shares(t, "-check", dir, one, two)
		if want == "" && err != nil || want != "" && (err == nil || !slices.Contains(strings.Fields(err.Error()), want)) {
			t.Errorf("%q: %v, want %q", result, err, want)
		}
	}
}
