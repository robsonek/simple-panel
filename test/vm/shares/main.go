// Command shares says which tests for the VMs each of several computers runs, for .github/workflows/vm.yml:
//
//	shares -of 14                  prints the numbers of the shares as JSON; fewer if there are not so many tests
//	shares -of 14 -number 3        prints the names of the tests in one share, for run.sh, first those with BASE=clean and then those with BASE=web
//	shares -of 14 -check DIR       looks whether the results in DIR, one file for each share, have every test once, and prints all of them
//
// Names of tests after that are those that count; all by default.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/robsonek/simple-panel/test/vm/plan"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "shares:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("shares", flag.ContinueOnError)
	dir := flags.String("dir", "test/vm", "where the tests are")
	of := flags.Int("of", 1, "how many computers there are")
	number := flags.Int("number", 0, "the share to print, from 1")
	results := flags.String("check", "", "the directory with the results")
	if err := flags.Parse(args); err != nil {
		return err
	}
	tests, err := chosen(*dir, flags.Args())
	if err != nil {
		return err
	}
	if *of < 1 {
		return errors.New("there is nobody to share with")
	}
	shares := plan.Shares(tests, min(*of, len(tests)))
	switch {
	case *results != "":
		return check(tests, *results, out)
	case *number == 0:
		numbers := make([]int, len(shares))
		for i := range numbers {
			numbers[i] = i + 1
		}
		return json.NewEncoder(out).Encode(numbers)
	case *number < 1 || *number > len(shares):
		return fmt.Errorf("there is no share %d of %d", *number, len(shares))
	}
	for _, base := range []string{"clean", "web"} {
		names := []string{base}
		for _, test := range plan.Of(shares[*number-1], base) {
			names = append(names, "^"+test.Name+"$") // run.sh takes them for patterns
		}
		fmt.Fprintln(out, strings.Join(names, " "))
	}
	return nil
}

// chosen returns the tests with these names, or all.
func chosen(dir string, names []string) ([]plan.Test, error) {
	tests, err := plan.Tests(dir)
	if err != nil {
		return nil, err
	}
	if len(names) > 0 {
		for _, name := range names {
			if !slices.ContainsFunc(tests, func(test plan.Test) bool { return test.Name == name }) {
				return nil, fmt.Errorf("there is no test %q", name)
			}
		}
		tests = slices.DeleteFunc(tests, func(test plan.Test) bool { return !slices.Contains(names, test.Name) })
	}
	if len(tests) == 0 {
		return nil, errors.New("there are no tests")
	}
	return tests, nil
}

// check reads lines of run.sh: the name of a test, ok or FAIL, and its seconds. It prints them as a table for the page of the run.
func check(tests []plan.Test, dir string, out io.Writer) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.txt"))
	if err != nil {
		return err
	}
	got := map[string][]string{}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(data)) {
			name, result, _ := strings.Cut(strings.TrimSpace(line), " ")
			got[name] = append(got[name], result)
		}
	}
	var bad, good, wrong []string
	for _, test := range tests {
		results := got[test.Name]
		delete(got, test.Name)
		if len(results) != 1 {
			wrong = append(wrong, test.Name)
			bad = append(bad, fmt.Sprintf("| %s | has %d results %q | |", test.Name, len(results), results))
			continue
		}
		result, seconds, _ := strings.Cut(results[0], " ")
		if _, err := strconv.Atoi(seconds); err != nil || result != "ok" {
			wrong = append(wrong, test.Name)
			bad = append(bad, fmt.Sprintf("| **%s** | **%s** | %s |", test.Name, result, seconds))
			continue
		}
		good = append(good, fmt.Sprintf("| %s | ok | %s |", test.Name, seconds))
	}
	for name := range got {
		wrong = append(wrong, name)
		bad = append(bad, fmt.Sprintf("| %s | nobody has asked for it | |", name))
	}
	fmt.Fprintf(out, "%d of %d tests have passed.\n\n| Test | Result | Seconds |\n| --- | --- | --- |\n%s\n", len(good), len(tests), strings.Join(append(bad, good...), "\n"))
	if len(wrong) > 0 {
		return fmt.Errorf("%d of %d tests have not passed: %s", len(wrong), len(tests), strings.Join(wrong, " "))
	}
	return nil
}
