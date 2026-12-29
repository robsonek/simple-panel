package scripts

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// testRun is a run of a workflow as GitHub lists it.
type testRun struct {
	ID         int    `json:"id"`
	Path       string `json:"path"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Attempt    int    `json:"run_attempt"`
	Branch     string `json:"head_branch"`
	Commit     string `json:"head_sha"`
	Repository struct {
		ID int `json:"id"`
	} `json:"repository"`
	Head struct {
		ID int `json:"id"`
	} `json:"head_repository"`
}

var (
	ciRun = testRun{ID: 21, Path: ".github/workflows/ci.yml", Event: "push", Status: "completed", Conclusion: "success", Attempt: 1, Branch: "vm/1.2.0"}
	vmRun = testRun{ID: 22, Path: ".github/workflows/vm.yml", Event: "workflow_dispatch", Status: "completed", Conclusion: "success", Attempt: 1, Branch: "vm/1.2.0"}
)

// but returns a run with something else.
func (r testRun) but(change func(*testRun)) testRun {
	change(&r)
	return r
}

// tested sets the runs for a commit, the newest first.
func (g github) tested(commit string, runs ...testRun) {
	runs = append([]testRun{}, runs...) // and no "null"
	for i := range runs {
		if runs[i].Commit == "" {
			runs[i].Commit = commit
		}
		runs[i].Repository.ID = 1
		if runs[i].Head.ID == 0 {
			runs[i].Head.ID = 1
		}
	}
	g["tests"] = asJSON(map[string]any{"workflow_runs": runs})
}

// jobs sets the jobs of a run that was started once. After a colon is how one has ended, if not well.
func (g github) jobs(run string, names ...string) {
	g["jobs-"+run] = asJSON(map[string]any{"jobs": jobsOf(names...)})
}

func jobsOf(names ...string) []map[string]any {
	jobs := []map[string]any{}
	for i, name := range names {
		name, conclusion, other := strings.Cut(name, ": ")
		if !other {
			conclusion = "success"
		}
		job := map[string]any{"name": name, "conclusion": conclusion, "run_attempt": 1, "started_at": "2026-12-29T15:10:05Z", "runner_id": 100 + i, "runner_group_id": 0, "runner_group_name": "GitHub Actions"}
		if conclusion == "skipped" {
			job["runner_id"], job["runner_group_id"], job["runner_group_name"] = nil, nil, nil
		}
		jobs = append(jobs, job)
	}
	return jobs
}

// repeated sets the jobs of CI after "gh run rerun --failed", as GitHub has them: on arm64 it has failed at first, and
// the others are copied without the group of their computer. The change gets one of them, as it was and as a copy.
func (g github) repeated(change func(first, again map[string]any)) {
	names := []string{"check", "arm64: failure", "race (agent)", "race (web-1)", "vulncheck: skipped"}
	first, again := jobsOf(names...), jobsOf(names...)
	for _, job := range again {
		job["run_attempt"], job["runner_group_id"] = 2, nil
	}
	maps.Copy(again[1], map[string]any{"conclusion": "success", "started_at": "2026-12-29T15:38:56Z", "runner_id": 200, "runner_group_id": 0})
	change(first[0], again[0])
	g["jobs-21"] = asJSON(map[string]any{"jobs": slices.Concat(first, again)})
}

func asJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func TestReleaseWithTheTestsOfGitHub(t *testing.T) {
	c, g := tagged(t)
	c.github(g)
	out, err := c.run("release.sh", "1.2.0")
	if err != nil || !c.signed() {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"/actions/runs/21", "/actions/runs/22"} {
		if !strings.Contains(out, want) {
			t.Errorf("it does not say %s:\n%s", want, out)
		}
	}
	// This computer builds and signs. Only the list of known vulnerabilities is asked again, because it changes every day.
	log := c.log()
	if strings.Contains(log, "make check") || strings.Contains(log, "make vm-") || !strings.Contains(log, "make vulncheck") {
		t.Errorf("the calls:\n%s", log)
	}
	if strings.Index(log, "make vulncheck") > strings.Index(log, "make deb") {
		t.Errorf("it builds first:\n%s", log)
	}
}

func TestReleaseStopsUnlessGitHubHasTestedTheCommit(t *testing.T) {
	other := strings.Repeat("ab", 20)
	runs := func(change func(ci, vm *testRun) []testRun) func(*checkout, github) {
		return func(c *checkout, g github) {
			ci, vm := ciRun, vmRun
			extra := change(&ci, &vm)
			g.tested(c.head(), append([]testRun{ci, vm}, extra...)...)
		}
	}
	const noVM, noCI = "GitHub has not run all tests on virtual machines", `GitHub has not run "make check"`
	push := "\n  git push origin HEAD:refs/heads/vm/1.2.0\n" // with the commit in place of HEAD
	again := func(id string) string { return "\n  gh run rerun " + id + " --repo " + testRepo + " --failed\n" }
	const anew = "\n  gh workflow run vm.yml --repo " + testRepo + " --ref vm/1.2.0 -f newest=1.1.0\n"
	for name, r := range map[string]struct {
		broken func(*checkout, github)
		want   string
	}{
		"GitHub does not answer":   {func(c *checkout, _ github) { c.fail("gh", "actions/runs?head_sha") }, "--without-github"},
		"it does not say the jobs": {func(c *checkout, _ github) { c.fail("gh", "/jobs?") }, "GitHub does not answer"},
		"it does not give the results": {func(c *checkout, g github) {
			delete(g, "shares-22/share-1/results-1.txt")
			delete(g, "shares-22/share-1/upgraded-from-1.txt")
			delete(g, "shares-22/share-2/results-2.txt")
			delete(g, "shares-22/share-2/upgraded-from-2.txt")
		}, "GitHub does not answer"},
		"no run at all": {func(c *checkout, g github) { g.tested(c.head()) }, push},
		"no VM tests":   {func(c *checkout, g github) { g.tested(c.head(), ciRun) }, push},
		"no VM tests, and CI goes on": {func(c *checkout, g github) {
			g.tested(c.head(), ciRun.but(func(r *testRun) { r.Status, r.Conclusion = "in_progress", "" }))
		}, noVM},
		"no VM tests, and a version was given up": {func(c *checkout, g github) {
			g.tested(c.head(), ciRun)
			c.write("dist/repo/pool/main/s/simple-panel/simple-panel_1.0.0_amd64.deb", "x", 0o644)
			c.git("tag", "v1.0.0", "v1.1.0")
		}, push[:len(push)-1] + strings.ReplaceAll(anew, "1.1.0", "1.0.0")},
		// A merge ends the CI of the commit before it on main, where a repeated one would end the next.
		"CI on main was cancelled":       {runs(func(ci, _ *testRun) []testRun { ci.Conclusion, ci.Branch = "cancelled", "main"; return nil }), push},
		"CI of the branch was cancelled": {runs(func(ci, _ *testRun) []testRun { ci.Conclusion = "cancelled"; return nil }), again("21")},
		"the VM tests of the branch have failed twice": {runs(func(_, vm *testRun) []testRun {
			vm.Conclusion = "failure"
			return []testRun{vm.but(func(r *testRun) { r.ID = 20 })}
		}), again("22")},
		"few tests": {func(_ *checkout, g github) { delete(g, "shares-22/share-2/results-2.txt") }, anew},
		"no CI":     {func(c *checkout, g github) { g.tested(c.head(), vmRun) }, noCI},
		// GitHub filters by itself, but nothing else may count if it did not.
		"another commit": {runs(func(_, vm *testRun) []testRun { vm.Commit = other; return nil }), noVM},
		"a copy of a job elsewhere": {func(_ *checkout, g github) {
			g.repeated(func(first, _ map[string]any) { first["runner_group_id"], first["runner_group_name"] = 1, "Default" })
		}, `"check" was not green`},
		"a copy of a job in a group with the name": {func(_ *checkout, g github) {
			g.repeated(func(first, _ map[string]any) { first["runner_group_id"] = 1 })
		}, `"check" was not green`},
		"a copy of a job that had failed": {func(_ *checkout, g github) {
			g.repeated(func(first, _ map[string]any) { first["conclusion"] = "failure" })
		}, `"check" was not green`},
		"a job without a group that is no copy": {func(_ *checkout, g github) {
			g.repeated(func(_, again map[string]any) { again["started_at"] = "2026-12-29T15:38:57Z" })
		}, `"check" was not green`},
		"a job without a group on another computer": {func(_ *checkout, g github) {
			g.repeated(func(_, again map[string]any) { again["runner_id"] = 300 })
		}, `"check" was not green`},
		"repeated elsewhere": {func(_ *checkout, g github) {
			g.repeated(func(_, again map[string]any) { again["runner_group_id"], again["runner_group_name"] = 1, "Default" })
		}, `"check" was not green`},
		"it was green only at first": {func(_ *checkout, g github) {
			g.repeated(func(_, again map[string]any) { again["conclusion"] = "failure" })
		}, `"check" was not green`},
		"a job that is gone the second time": {func(_ *checkout, g github) {
			g.repeated(func(_, again map[string]any) { again["name"] = "nothing" })
		}, `"check" was not green`},
		"another workflow of this name":    {runs(func(_, vm *testRun) []testRun { vm.Path = ".github/workflows/vm2.yml"; return nil }), noVM},
		"a fork":                           {runs(func(_, vm *testRun) []testRun { vm.Head.ID = 2; return nil }), noVM},
		"a pull request":                   {runs(func(ci, _ *testRun) []testRun { ci.Event = "pull_request"; return nil }), noCI},
		"the daily run":                    {runs(func(ci, _ *testRun) []testRun { ci.Event = "schedule"; return nil }), noCI},
		"CI has failed":                    {runs(func(ci, _ *testRun) []testRun { ci.Conclusion = "failure"; return nil }), "runs/21 has ended with: failure"},
		"the VM tests have failed":         {runs(func(_, vm *testRun) []testRun { vm.Conclusion = "failure"; return nil }), "runs/22 has ended with: failure"},
		"they were cancelled":              {runs(func(_, vm *testRun) []testRun { vm.Conclusion = "cancelled"; return nil }), "cancelled"},
		"they go on for ever":              {runs(func(_, vm *testRun) []testRun { vm.Status, vm.Conclusion = "in_progress", ""; return nil }), "still runs after 2 hours"},
		"a job of CI was left out":         {func(_ *checkout, g github) { g.jobs("21", "check: skipped", "arm64", "race (agent)", "race (web-1)") }, `"check" was not green`},
		"a part of the race tests is gone": {func(_ *checkout, g github) { g.jobs("21", "check", "arm64", "race (agent)") }, `"race (web-1)" was not green`},
		"nothing on arm64":                 {func(_ *checkout, g github) { g.jobs("21", "check", "race (agent)", "race (web-1)") }, `"arm64" was not green`},
		"a job of another name":            {func(_ *checkout, g github) { g.jobs("21", "check", "arm64", "race (agent)", "race (web-1) not") }, `"race (web-1)" was not green`},
		"a VM job was left out":            {func(_ *checkout, g github) { g.jobs("22", "base", "test (1)", "result: skipped") }, "a job was not green"},
		"no VM job":                        {func(_ *checkout, g github) { g.jobs("22") }, "a job was not green"},
		"another computer for the VMs": {func(_ *checkout, g github) {
			g["jobs-22"] = strings.Replace(g["jobs-22"], `"runner_group_id":0`, `"runner_group_id":1`, 1)
		}, "on a computer of GitHub"},
		"another computer for CI": {func(_ *checkout, g github) {
			g["jobs-21"] = strings.ReplaceAll(g["jobs-21"], "GitHub Actions", "Default")
		}, "on a computer of GitHub"},
		"only some tests":         {func(_ *checkout, g github) { delete(g, "shares-22/share-2/results-2.txt") }, "have not passed: TestB"},
		"a test that has failed":  {func(_ *checkout, g github) { g["shares-22/share-2/results-2.txt"] = "TestB FAIL 3\n" }, "have not passed: TestB"},
		"a test with two results": {func(_ *checkout, g github) { g["shares-22/share-2/results-2.txt"] = "TestB FAIL 3\nTestB ok 3\n" }, "have not passed: TestB"},
		"no results any more": {func(_ *checkout, g github) {
			maps.DeleteFunc(g, func(name, _ string) bool { return strings.HasPrefix(name, "shares-") })
			g["artifacts"] = strings.ReplaceAll(g["artifacts"], "false", "true")
		}, "GitHub does not have its results any more"},
		"an upgrade from another release": {func(_ *checkout, g github) { g["shares-22/share-2/upgraded-from-2.txt"] = "1.0.0\n" }, "servers have 1.1.0"},
		"an upgrade from a tag that was moved": {func(c *checkout, g github) {
			g["shares-22/share-2/upgraded-from-2.txt"] = "1.1.0 " + c.head() + "\n"
		}, "servers have 1.1.0"},
		"nobody knows from which": {func(_ *checkout, g github) {
			delete(g, "shares-22/share-1/upgraded-from-1.txt")
			delete(g, "shares-22/share-2/upgraded-from-2.txt")
		}, "an unknown version"},
		"the first release":   {func(c *checkout, _ github) { c.git("tag", "-d", "v1.1.0") }, "--tests-here"},
		"a new vulnerability": {func(c *checkout, _ github) { c.fail("make", "vulncheck") }, "make vulncheck failed"},
	} {
		t.Run(name, func(t *testing.T) {
			c, g := tagged(t)
			r.broken(c, g)
			c.github(g)
			for _, args := range [][]string{{"1.2.0"}, {"--check", "1.2.0"}} {
				out, err := c.run("release.sh", args...)
				if err == nil || !strings.Contains(out, strings.ReplaceAll(r.want, "HEAD", c.head())) || strings.Contains(out, "could become") {
					t.Errorf("%v: %v, want %q:\n%s", args, err, r.want, out)
				}
			}
			if log := c.log(); c.signed() || strings.Contains(log, "make deb") {
				t.Errorf("it went on:\n%s", log)
			}
		})
	}
}

// The names of the jobs are written in github-tests.sh, and those of the race tests come from the Makefile.
func TestTheJobsThatAReleaseWantsAreInCI(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("github-tests.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`for name in ([a-z0-9 ]+) \$\(sed`).FindStringSubmatch(string(script))
	if m == nil {
		t.Fatal("the script names the jobs in another way")
	}
	// The daily run has the other one.
	if got, want := slices.Sorted(slices.Values(append(strings.Fields(m[1]), "race", "vulncheck"))), slices.Sorted(maps.Keys(w.Jobs)); !slices.Equal(got, want) {
		t.Errorf("a release wants the jobs %q, and CI has %q", got, want)
	}
}

// Each commit can have several runs: the tag has one of its own, and somebody starts what has failed again.
func TestReleaseTakesOneRunThatIsWhole(t *testing.T) {
	failed := vmRun.but(func(r *testRun) { r.ID, r.Conclusion = 23, "failure" })
	before := vmRun.but(func(r *testRun) { r.ID, r.Conclusion = 20, "failure" })
	few := vmRun.but(func(r *testRun) { r.ID = 24 })
	tagRun := ciRun.but(func(r *testRun) { r.ID, r.Status, r.Conclusion = 25, "in_progress", "" })
	c, g := tagged(t)
	g.tested(c.head(), tagRun, few, failed, vmRun, ciRun, before)
	g.jobs("24", "base", "test (1)", "result")
	g["shares-24/share-1/results-1.txt"] = "TestA ok 12\n"
	c.github(g)
	out, err := c.run("release.sh", "1.2.0")
	if err != nil || !c.signed() {
		t.Fatalf("%v\n%s", err, out)
	}
	// Whoever signs should know of the others.
	for _, want := range []string{"GitHub has tested " + c.head(), "/actions/runs/22\n", "WARNING: not everything was green at once", "runs/23 has ended with: failure", "runs/24: not all tests", "runs/20 has ended with: failure"} {
		if !strings.Contains(out, want) {
			t.Errorf("it does not say %q:\n%s", want, out)
		}
	}
	// It knows the tests from the source, so that has to be the one of the commit.
	if out, err := c.run("github-tests.sh", strings.Repeat("ab", 20), "1.1.0", "1.2.0"); err == nil || !strings.Contains(out, "this is not abab") {
		t.Errorf("another source: %v\n%s", err, out)
	}
	c.write("code", "changed", 0o644)
	if out, err := c.run("github-tests.sh", c.head(), "1.1.0", "1.2.0"); err == nil || !strings.Contains(out, "something is changed") {
		t.Errorf("a changed source: %v\n%s", err, out)
	}
	if strings.Contains(c.log(), "sleep") {
		t.Error("it waits, although one run has everything")
	}

	c, g = tagged(t)
	g.tested(c.head(), ciRun.but(func(r *testRun) { r.Attempt = 2 }), vmRun.but(func(r *testRun) { r.Attempt = 3 }))
	g.repeated(func(_, _ map[string]any) {})
	c.github(g)
	if out, err := c.run("release.sh", "1.2.0"); err != nil || !strings.Contains(out, "/actions/runs/21/attempts/1 was not green") || !strings.Contains(out, "/actions/runs/22/attempts/1 was not green") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestReleaseWaitsForTheTestsOfGitHub(t *testing.T) {
	c, g := tagged(t)
	head := c.head()
	done := g["tests"]
	g.tested(head, ciRun, vmRun.but(func(r *testRun) { r.Status, r.Conclusion = "in_progress", "" }))
	c.github(g)
	if err := os.WriteFile(filepath.Join(c.bin, "done"), []byte(done), 0o644); err != nil {
		t.Fatal(err)
	}
	// GitHub does not answer once meanwhile, and the run has ended after the third minute.
	c.write("../"+filepath.Base(c.bin)+"/after-sleep", `cd "`+c.bin+`"
echo x >>slept
case $(wc -l <slept | tr -d ' ') in
1) echo "actions/runs?head_sha" >fail-gh ;;
2) rm fail-gh ;;
3) cp done github/tests ;;
esac
`, 0o644)
	out, err := c.run("release.sh", "1.2.0")
	if err != nil || !c.signed() || strings.Count(out, "Waiting for") != 1 {
		t.Errorf("%v\n%s", err, out)
	}
	if n := strings.Count(c.log(), "sleep 60"); n != 3 {
		t.Errorf("it has waited %d minutes, want 3", n)
	}
}

// Before the tag, one can ask whether anything else is missing. It changes nothing.
func TestReleaseCheckBeforeTheTag(t *testing.T) {
	c, g := tagged(t)
	c.git("tag", "-d", "v1.2.0")
	c.github(g)
	before := c.files(".")
	// Somebody uploads meanwhile.
	if err := os.MkdirAll(filepath.Join(c.dir, "dist/repo.lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := c.run("release.sh", "--check", "1.2.0")
	if err := os.Remove(filepath.Join(c.dir, "dist/repo.lock")); err != nil {
		t.Error(err)
	}
	if err != nil || !strings.Contains(out, "could become 1.2.0") || !strings.Contains(out, "git tag -a v1.2.0") {
		t.Errorf("%v\n%s", err, out)
	}
	if log := c.log(); c.signed() || strings.Contains(log, "make deb") || strings.Contains(log, "make docs") || !maps.Equal(before, c.files(".")) {
		t.Errorf("it has done something:\n%s", log)
	}
	if out, err := c.run("release.sh", "1.2.0"); err == nil || !strings.Contains(out, "release.sh --check 1.2.0") || c.signed() {
		t.Errorf("without the tag: %v\n%s", err, out)
	}
	// With the tag it says the same, without the way to make it.
	c.git("tag", "v1.2.0")
	if out, err := c.run("release.sh", "--check", "1.2.0"); err != nil || !strings.Contains(out, "could become 1.2.0") || strings.Contains(out, "git tag") {
		t.Errorf("%v\n%s", err, out)
	}
}

// For the tests on this computer, nobody asks GitHub for its own, but still for its packages.
func TestReleaseWithTheTestsHere(t *testing.T) {
	c, g := tagged(t)
	g.tested(c.head())
	c.github(g)
	out, err := c.run("release.sh", "--tests-here", "1.2.0")
	log := c.log()
	if err != nil || !c.signed() || !strings.Contains(log, "make check\n") || !strings.Contains(log, "make vm-release-security JOBS=2") || !strings.Contains(log, "gh attestation verify") {
		t.Errorf("%v\n%s\n%s", err, out, log)
	}

	c, _ = tagged(t)
	out, err = c.run("release.sh", "--without-github", "1.2.0")
	log = c.log()
	if err != nil || !c.signed() || !strings.Contains(log, "make check\n") || !strings.Contains(log, "make vm-release-security JOBS=2") || strings.Contains(log, "gh ") {
		t.Errorf("%v\n%s\n%s", err, out, log)
	}
}
