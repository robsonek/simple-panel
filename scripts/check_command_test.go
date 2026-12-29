package scripts

import (
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The command with which users check a package, as it stands in the documentation. gh takes an
// empty option for none, so without the commit it would accept what any workflow of that name has
// attested for any tag of that name.
func TestTheCommandForUsersNamesTheCommit(t *testing.T) {
	page, err := os.ReadFile("../docs/installation.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(page), "### Where a package comes from\n")
	_, section, _ = strings.Cut(section, "```sh\n")
	command, _, found := strings.Cut(section, "```\n")
	if !found || strings.Count(command, "version=VERSION ") != 1 {
		t.Fatalf("no command for a version: %s", command)
	}
	command = strings.Replace(command, "VERSION", "1.2.0", 1)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	other := strings.Repeat("ab", 20) // the tag itself, if it has a message
	for name, there := range map[string]string{
		"a tag":                commit + "\trefs/tags/v1.2.0\n",
		"a tag with a message": other + "\trefs/tags/v1.2.0\n" + commit + "\trefs/tags/v1.2.0^{}\n",
		"no tag":               "",
	} {
		c := newCheckout(t)
		c.program("curl", stub)
		c.program("git", stub+"printf '%s' '"+there+"'\n")
		c.program("gh", stub)
		result, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{
			Path: "/usr/bin/env", Args: []string{"bash", "-s"}, Env: []string{"PATH=" + c.bin + ":" + os.Getenv("PATH")},
			Dir: c.dir, Stdin: strings.NewReader(command),
		})
		log := c.log()
		if there == "" {
			if err == nil || strings.Contains(log, "gh ") {
				t.Errorf("%s: it went on: %v\n%s", name, err, log)
			}
			continue
		}
		if err != nil || !strings.Contains(result.Stdout, "/tree/"+commit) {
			t.Errorf("%s: %v\n%s%s", name, err, result.Stdout, result.Stderr)
		}
		for _, want := range []string{
			"git ls-remote https://github.com/robsonek/simple-panel refs/tags/v1.2.0 refs/tags/v1.2.0^{}\n",
			"gh attestation verify simple-panel_1.2.0_amd64.deb --repo robsonek/simple-panel --limit 1000 --signer-workflow robsonek/simple-panel/.github/workflows/release.yml --source-ref refs/tags/v1.2.0 --source-digest " + commit + " --signer-digest " + commit + " --deny-self-hosted-runners\n",
		} {
			if !strings.Contains(log, want) {
				t.Errorf("%s: no %q in\n%s", name, want, log)
			}
		}
	}
}
