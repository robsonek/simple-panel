package web

import (
	"strings"
	"testing"
)

func TestTheDocumentationFitsTheVersion(t *testing.T) {
	const at = "https://github.com/robsonek/simple-panel/blob/"
	for version, want := range map[string]string{
		"0.1.2": "v0.1.2", "10.20.30": "v10.20.30",
		"0.1.2~rc1": "v0.1.2-rc1", // the tag of a pre-release, see scripts/build-deb.sh
		// Without a tag of its own.
		"0.1.2+git20261225131146.f689662": "main", "0.1.2~rc1+git20261225131146.f689662": "main",
		"0.0.0~git20261225131146.f689662": "main", "0.0.0~git20261225131146.f689662.dirty": "main",
		"v0.1.1-12-gf689662": "main", "f689662": "main", "dev": "main", "": "main",
		"0.1.2/../../evil": "main", "0.1.2~rc1\n": "main", "0.1": "main",
	} {
		if got := documentationOf(version).page("README.md#documentation"); got != at+want+"/README.md#documentation" {
			t.Errorf("%q: %s", version, got)
		}
	}
}

// Before the sign-in nobody may learn which version this is, and so for which holes to look. See
// TestMarkup, which looks at every page.
func checkDocumentation(t *testing.T, name string, res response) {
	t.Helper()
	const link = `<a class="footer-link" href="https://github.com/robsonek/simple-panel/blob/v` + testVersion + `/README.md#documentation">Documentation</a>`
	if strings.Contains(res.body, `action="/logout"`) {
		if strings.Count(res.body, link) != 1 {
			t.Errorf("%s: no link to the documentation: %s", name, res.body)
		}
	} else if strings.Contains(res.body, testVersion) || strings.Contains(res.body, "github.com") {
		t.Errorf("%s: tells the version without a session: %s", name, res.body)
	}
}

func TestOnlyWhoIsSignedInSeesTheVersion(t *testing.T) {
	p := signedIn(t)
	for _, path := range []string{"/", "/server", "/nothing"} {
		checkDocumentation(t, path, p.get(path))
	}
	p.cookie = nil
	for _, path := range []string{"/login", "/", "/server", "/nothing", "/setup/x"} {
		res := p.get(path)
		checkDocumentation(t, path+" signed out", res)
		for name, values := range res.Header {
			if strings.Contains(strings.Join(values, " "), testVersion) {
				t.Errorf("%s: the header %s tells the version", path, name)
			}
		}
		checkDocumentation(t, path+" from elsewhere", p.get(path, "Sec-Fetch-Site", "none", "Sec-Fetch-Mode", "navigate"))
	}
}
