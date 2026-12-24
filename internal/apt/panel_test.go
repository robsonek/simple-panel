package apt

import (
	"os"
	"strings"
	"testing"
)

// install.sh cannot call this package, but must pin the panel's repository as
// it would.
func TestInstallScriptPinsLikeThisPackage(t *testing.T) {
	data, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(data), "<<PREF\n")
	got, _, found := strings.Cut(rest, "\nPREF\n")
	if !found {
		t.Fatal("no preferences in install.sh")
	}
	repo := Repo{URI: "https://packages.example.com/", Packages: []string{"simple-panel"}}
	got = strings.ReplaceAll(got, "$host", "packages.example.com") + "\n"
	if want := string(repo.preferences()); got != want {
		t.Errorf("install.sh writes\n%s\nwant\n%s", got, want)
	}
}
