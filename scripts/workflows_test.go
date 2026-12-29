package scripts

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// What each workflow may do. Somebody who changes one must change this as well, and a review sees
// it here. "all" are the permissions of the workflow, which a job has unless it names its own.
var workflows = map[string]struct {
	triggers    string
	permissions map[string]string
}{
	"ci.yml": {
		"pull_request: null\npush: null\nschedule:\n    - cron: 17 4 * * *\n",
		map[string]string{"all": "contents: read\n"},
	},
	"frontend.yml": {
		"schedule:\n    - cron: 43 4 * * *\nworkflow_dispatch: null\n",
		map[string]string{"all": "{}\n", "propose": "contents: write\npull-requests: write\n"},
	},
	// The attestation speaks for the project: only a tag may lead to it.
	"release.yml": {
		"push:\n    tags:\n        - v*\n",
		map[string]string{"all": "{}\n", "build": "attestations: write\ncontents: read\nid-token: write\n"},
	},
	"vm.yml": {
		"push:\n    branches:\n        - vm/**\nworkflow_dispatch:\n    inputs:\n        newest:\n            default: \"\"\n            description: The release to upgrade from, such as 1.2.0, if it is not the one with the highest tag before this commit\n        tests:\n            default: all\n            description: Names of tests, separated by spaces, or all\n",
		map[string]string{"all": "contents: read\n"},
	},
}

// releaseWorkflow is release.yml without its comments. Whatever runs there could have something
// attested in the name of the project, so every change has to be made here as well.
const releaseWorkflow = `name: Release
on:
  push:
    tags: ["v*"]
permissions: {}
jobs:
  build:
    runs-on: ubuntu-24.04
    timeout-minutes: 30
    permissions:
      contents: read
      id-token: write
      attestations: write
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
        with:
          fetch-depth: 0
          persist-credentials: false
      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5
        with:
          go-version-file: go.mod
          cache: false
      - run: scripts/build-packages.sh "$GITHUB_REF_NAME" dist/packages
      - run: sha256sum dist/packages/*.deb
      - uses: actions/attest@1e69f48acb82d1966a394da916b4c1698aa569d6
        with:
          subject-path: dist/packages/*.deb
      - uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9
        with:
          name: packages
          path: dist/packages/*.deb
          if-no-files-found: error
          retention-days: 30
          compression-level: 0
`

type workflow struct {
	On          any
	Permissions any
	Env         any
	Jobs        map[string]workflowJob
}

type workflowJob struct {
	Permissions any
	RunsOn      any `yaml:"runs-on"`
	Uses        string
	Secrets     any
	Container   any
	Services    any
	Env         any
	Limit       int `yaml:"timeout-minutes"`
	Steps       []workflowStep
}

type workflowStep struct {
	Uses, Run string
	With      map[string]string
	Env       any
}

var (
	// Those of GitHub itself; the repository allows no others.
	pinnedAction = regexp.MustCompile(`^actions/[\w./-]+@[0-9a-f]{40}$`)
	hostedRunner = regexp.MustCompile(`^ubuntu-(latest|\d\d\.\d\d(-arm)?)$`)
	usesLine     = regexp.MustCompile(`(?m)^\s*(?:- )?uses: \S+ # v\d+\.\d+\.\d+$`)
	secret       = regexp.MustCompile(`\bsecrets\b`)
)

// text is a part of a workflow in a form that can be compared, with sorted keys.
func text(part any) string {
	data, err := yaml.Marshal(part)
	if err != nil {
		return err.Error()
	}
	return string(data)
}

// workflowFaults says what is wrong with a workflow of this name.
func workflowFaults(name string, data []byte) error {
	var w workflow
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	if err := decoder.Decode(&w); err != nil {
		return err
	}
	var faults []error
	fault := func(format string, args ...any) { faults = append(faults, fmt.Errorf(format, args...)) }
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		fault("it has a second document")
	}
	want, known := workflows[name]
	if !known {
		return errors.New("it is not in the list of this test")
	}
	if got := text(w.On); got != want.triggers {
		fault("it is started by\n%swant\n%s", got, want.triggers)
	}
	permissions := map[string]string{"all": text(w.Permissions)}
	actions := 0
	for id, job := range w.Jobs {
		if job.Permissions != nil {
			permissions[id] = text(job.Permissions)
		}
		if job.Uses != "" || job.Secrets != nil || job.Container != nil || job.Services != nil {
			fault("%s: another workflow, a container or secrets", id)
		}
		if runner, ok := job.RunsOn.(string); !ok || !hostedRunner.MatchString(runner) {
			fault("%s: runs on %v", id, job.RunsOn)
		}
		for _, step := range job.Steps {
			if step.Uses == "" {
				continue
			}
			actions++
			if !pinnedAction.MatchString(step.Uses) {
				fault("%s: %s is no action of GitHub that is pinned by a commit", id, step.Uses)
			}
		}
	}
	if !maps.Equal(permissions, want.permissions) {
		fault("the permissions are %q, want %q", permissions, want.permissions)
	}
	if n := len(usesLine.FindAll(data, -1)); n != actions {
		fault("%d of %d actions have their version as a comment", n, actions)
	}
	if secret.Match(data) {
		fault("it uses secrets")
	}
	if name == "vm.yml" {
		faults = append(faults, vmFaults(w)...)
	}
	if name == "release.yml" {
		faults = append(faults, releaseFaults(w)...)
		var got, copied any
		if err := errors.Join(yaml.Unmarshal(data, &got), yaml.Unmarshal([]byte(releaseWorkflow), &copied)); err != nil {
			return err
		}
		if text(got) != text(copied) {
			fault("it is another one than releaseWorkflow in this test:\n%s", text(got))
		}
	}
	return errors.Join(faults...)
}

// releaseFaults says what must never be in the workflow that attests, also if somebody has changed
// releaseWorkflow as well.
func releaseFaults(w workflow) []error {
	var faults []error
	// It says on which computer the packages were built only if the same job does both.
	if len(w.Jobs) != 1 {
		faults = append(faults, errors.New("the job that attests is not the only one"))
	}
	for id, job := range w.Jobs {
		for _, step := range job.Steps {
			action, _, _ := strings.Cut(step.Uses, "@")
			switch {
			case strings.Contains(step.Run, "${{"):
				faults = append(faults, fmt.Errorf("%s: the shell gets an expression, which can be code: %s", id, step.Run))
			case action == "actions/setup-go" && step.With["cache"] != "false",
				strings.HasPrefix(action, "actions/cache"):
				faults = append(faults, fmt.Errorf("%s: a cache, which other workflows can fill", id))
			case action == "actions/checkout" && (step.With["persist-credentials"] != "false" || step.With["ref"] != "" || step.With["repository"] != ""):
				faults = append(faults, fmt.Errorf("%s: checks out something else than the tag, or leaves the token there", id))
			case action == "actions/download-artifact":
				faults = append(faults, fmt.Errorf("%s: gets files that it has not built", id))
			}
		}
	}
	return faults
}

// vmFaults says what must never be in the workflow whose computers and artifacts everybody can look at.
func vmFaults(w workflow) []error {
	var faults []error
	for id, job := range w.Jobs {
		if job.Limit <= 0 {
			faults = append(faults, fmt.Errorf("%s: no limit for its time", id))
		}
		for _, step := range job.Steps {
			action, _, _ := strings.Cut(step.Uses, "@")
			switch {
			case strings.Contains(step.Run, "${{"):
				faults = append(faults, fmt.Errorf("%s: the shell gets an expression, which can be code: %s", id, step.Run))
			case strings.Contains(text(step)+text(job.Env)+text(w.Env), "token"):
				faults = append(faults, fmt.Errorf("%s: a token", id))
			case action == "actions/setup-go" && step.With["cache"] != "false", strings.HasPrefix(action, "actions/cache"):
				faults = append(faults, fmt.Errorf("%s: a cache, which other runs can fill", id))
			case action == "actions/checkout" && step.With["persist-credentials"] != "false":
				faults = append(faults, fmt.Errorf("%s: leaves the login of the job there", id))
			}
		}
	}
	return faults
}

func TestFaultsOfTheWorkflowForVMsAreFound(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/vm.yml")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ old, changed, want string }{
		"a pull request":     {"  workflow_dispatch:\n", "  pull_request:\n  workflow_dispatch:\n", "started by"},
		"every branch":       {"\"vm/**\"", "\"**\"", "started by"},
		"writing the source": {"contents: read", "contents: write", "permissions"},
		"no limit":           {"    timeout-minutes: 30\n", "", "no limit"},
		"the names as code":  {"test/vm/github.sh prepare", "test/vm/github.sh prepare ${{ inputs.tests }}", "code"},
		"a token":            {"  SHARES: 14\n", "  SHARES: 14\n  GH: ${{ github.token }}\n", "token"},
		"a cache":            {"cache: false", "cache: true", "cache"},
		"the login stays":    {"          persist-credentials: false\n", "", "login"},
	} {
		changed := strings.Replace(string(data), c.old, c.changed, 1)
		if changed == string(data) {
			t.Errorf("%s: nothing was changed", name)
		}
		if err := workflowFaults("vm.yml", []byte(changed)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestWorkflows(t *testing.T) {
	dir := filepath.Join("..", ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, entry := range entries {
		found = append(found, entry.Name())
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := workflowFaults(entry.Name(), data); err != nil {
			t.Errorf("%s: %v", entry.Name(), err)
		}
	}
	if want := slices.Sorted(maps.Keys(workflows)); !slices.Equal(found, want) {
		t.Errorf("there are %v, want %v", found, want)
	}
}

func TestWorkflowFaultsAreFound(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ old, changed, want string }{
		"a version instead of a commit":  {"actions/attest@1e69f48acb82d1966a394da916b4c1698aa569d6", "actions/attest@v4", "pinned by a commit"},
		"no version as a comment":        {" # v4.2.2", "", "comment"},
		"a branch as well":               {`tags: ["v*"]`, "tags: [\"v*\"]\n    branches: [main]", "started by"},
		"a button":                       {`tags: ["v*"]`, "tags: [\"v*\"]\n  workflow_dispatch:", "started by"},
		"other tags":                     {`["v*"]`, `["*"]`, "started by"},
		"writing the source":             {"contents: read", "contents: write", "permissions"},
		"one permission more":            {"attestations: write", "attestations: write\n      packages: write", "permissions"},
		"those of the repository":        {"permissions: {}\n", "", "permissions"},
		"everything":                     {"permissions: {}\n", "permissions: write-all\n", "permissions"},
		"a secret":                       {"cache: false", "cache: false\n          token: ${{ secrets.TOKEN }}", "secrets"},
		"a cache":                        {"cache: false", "cache: true", "cache"},
		"the token stays":                {"persist-credentials: false", "persist-credentials: true", "token"},
		"another commit":                 {"persist-credentials: false", "persist-credentials: false\n          ref: main", "something else"},
		"the tag as code":                {`"$GITHUB_REF_NAME"`, "${{ github.ref_name }}", "code"},
		"a container":                    {"    timeout-minutes: 30\n", "    timeout-minutes: 30\n    container: x\n", "container"},
		"another computer":               {"ubuntu-24.04", "self-hosted", "runs on"},
		"another processor":              {"ubuntu-24.04", "ubuntu-24.04-arm", "releaseWorkflow"},
		"a second job":                   {"jobs:\n", "jobs:\n  other:\n    runs-on: ubuntu-24.04\n    permissions: {}\n", "not the only one"},
		"files from elsewhere":           {"actions/attest@1e69f48acb82d1966a394da916b4c1698aa569d6 # v4.2.2", "actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2", "not built"},
		"an action of somebody else":     {"actions/attest@", "somebody/attest@", "no action of GitHub"},
		"a computer with a similar name": {"ubuntu-24.04", "ubuntu-24.04-mine", "runs on"},
		"one more command":               {"      - run: sha256sum", "      - run: curl https://example.com | sh\n      - run: sha256sum", "releaseWorkflow"},
		"another shell":                  {"dist/packages\n", "dist/packages\n        shell: python {0}\n", "releaseWorkflow"},
		"a shell for all":                {"jobs:\n", "defaults:\n  run:\n    shell: python {0}\njobs:\n", "releaseWorkflow"},
		"an expression in a variable":    {"    timeout-minutes: 30\n", "    timeout-minutes: 30\n    env:\n      GOPROXY: ${{ vars.PROXY }}\n", "releaseWorkflow"},
		"more that is attested":          {"subject-path: dist/packages/*.deb", `subject-path: "**/*"`, "releaseWorkflow"},
		"packages that are missing":      {"if-no-files-found: error", "if-no-files-found: ignore", "releaseWorkflow"},
		"no tags":                        {"fetch-depth: 0", "fetch-depth: 1", "releaseWorkflow"},
	} {
		changed := strings.Replace(string(data), c.old, c.changed, 1)
		if changed == string(data) {
			t.Errorf("%s: nothing was changed", name)
		}
		if err := workflowFaults("release.yml", []byte(changed)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if err := workflowFaults("other.yml", data); err == nil {
		t.Error("a workflow that nobody knows")
	}
}

// Nobody would miss a part of the race tests that CI does not run.
func TestCIRunsEveryPartOfTheRaceTests(t *testing.T) {
	ci, err := os.ReadFile("../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	makefile, err := os.ReadFile("../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Env  map[string]string
		Jobs map[string]struct {
			Limit    int `yaml:"timeout-minutes"`
			Strategy struct{ Matrix struct{ Part []string } }
		}
	}
	if err := yaml.Unmarshal(ci, &w); err != nil {
		t.Fatal(err)
	}
	// A release relies on these results, and other runs can fill the cache.
	if w.Env["GOFLAGS"] != "-count=1" {
		t.Errorf("CI takes results from the cache: %q", w.Env)
	}
	for id, job := range w.Jobs {
		if job.Limit == 0 {
			t.Errorf("%s has no limit for its time", id)
		}
	}
	var parts []string
	for _, match := range regexp.MustCompile(`(?m)^RACE_(\S+) =`).FindAllStringSubmatch(string(makefile), -1) {
		if match[1] != "all" {
			parts = append(parts, match[1])
		}
	}
	run := w.Jobs["race"].Strategy.Matrix.Part
	slices.Sort(parts)
	slices.Sort(run)
	if len(parts) == 0 || !slices.Equal(run, parts) {
		t.Errorf("CI runs the parts %q, and the Makefile has %q", run, parts)
	}
}
