package apt

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const debianDump = `APT "";
APT::Periodic "";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
Unattended-Upgrade "";
Unattended-Upgrade::Origins-Pattern "";
Unattended-Upgrade::Origins-Pattern:: "origin=Debian,codename=${distro_codename},label=Debian";
Unattended-Upgrade::Origins-Pattern:: "origin=Debian,codename=${distro_codename},label=Debian-Security";
Unattended-Upgrade::Origins-Pattern:: "origin=Debian,codename=${distro_codename}-security,label=Debian-Security";
`

func TestWhatIsUpdatedByItself(t *testing.T) {
	newSystem(t)
	pattern := func(text string) string { return `Unattended-Upgrade::Origins-Pattern:: "` + text + `";` + "\n" }
	ours := pattern("origin=nginx,codename=trixie,site=nginx.org")
	for _, tt := range []struct {
		name, dump      string
		nginx, security bool
	}{
		{"Debian alone", debianDump, false, true},
		{"the panel", debianDump + ours, true, true},
		{"a pattern of the owner", debianDump + pattern("site=nginx.*"), true, true},
		{"everything", debianDump + pattern("origin=*"), true, true},
		{"several values", debianDump + pattern("o=nginx, n=${distro_codename}, c=nginx"), true, true},
		{"another component", debianDump + pattern("o=nginx,c=main"), false, true},
		{"a set of characters", debianDump + pattern("o=[mn]ginx"), true, true},
		{"not a set of characters", debianDump + pattern("o=[!mn]ginx"), false, true},
		{"the old name", debianDump + `Unattended-Upgrade::Allowed-Origins:: "nginx:*";` + "\n", true, true},
		{"the old name with a space", `Unattended-Upgrade::Allowed-Origins:: "nginx *";` + "\n", true, false},
		{"what unattended-upgrades does not know", debianDump + pattern("origin=nginx,color=red"), false, true},
		{"an empty one", debianDump + pattern(""), false, true},
		{"cleared", "Unattended-Upgrade::Origins-Pattern \"\";\n" + ours, true, false},
	} {
		a := parseAutomatic(tt.dump)
		if got := a.Covers(Nginx) != ""; got != tt.nginx {
			t.Errorf("%s: nginx %v, want %v", tt.name, got, tt.nginx)
		}
		if got := a.CoversSecurity(); got != tt.security {
			t.Errorf("%s: security %v, want %v", tt.name, got, tt.security)
		}
	}

	// The label and the archive are only known from the repository.
	a := parseAutomatic(pattern("origin=nginx,label=nginx,archive=stable"))
	if a.Covers(Nginx) != "" {
		t.Error("it is not known yet")
	}
	writeFile(t, filepath.Join(listsDir, "nginx.org_packages_mainline_debian_dists_trixie_InRelease"),
		"-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\nOrigin: nginx\nLabel: nginx\nSuite: stable\nCodename: trixie\nSHA256:\n 00 1 Origin: x\n")
	if a.Covers(Nginx) == "" {
		t.Error("the label counts")
	}
}

func TestSettingsThatTurnUpdatesOff(t *testing.T) {
	for dump, want := range map[string][]string{
		debianDump: nil,
		debianDump + `APT::Periodic::Enable "0";` + "\n":                                                                        {"APT::Periodic::Enable"},
		strings.Replace(debianDump, `Unattended-Upgrade "1"`, `Unattended-Upgrade "0"`, 1):                                      {"APT::Periodic::Unattended-Upgrade"},
		strings.Replace(debianDump, `Unattended-Upgrade "1"`, `Unattended-Upgrade "always"`, 1):                                 nil,
		`APT::Periodic::Update-Package-Lists "";` + "\n":                                                                        {"APT::Periodic::Update-Package-Lists", "APT::Periodic::Unattended-Upgrade"},
		`APT::Periodic::Update-Package-Lists "1d";` + "\n" + `APT::Periodic::Unattended-Upgrade "12h";` + "\n" + "Dir \"/\";\n": nil,
	} {
		if got := parseAutomatic(dump).Off(); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", dump, got, want)
		}
	}
}

func TestPackagesThatTheOwnerKeepsFromUpdates(t *testing.T) {
	limits := parseAutomatic(`Unattended-Upgrade::Package-Whitelist:: "nginx";` + "\n" + `Unattended-Upgrade::Update-Days:: "Mon";` + "\n" + `Unattended-Upgrade::Update-Days:: "5";` + "\n")
	if !slices.Equal(limits.Only, []string{"nginx"}) || !slices.Equal(limits.Days, []string{"Mon", "5"}) {
		t.Errorf("%+v", limits)
	}
	dump := `Unattended-Upgrade::Package-Blacklist:: "libphp-embed$";` + "\n" + `Unattended-Upgrade::Package-Blacklist:: "linux-";` + "\n"
	if got := parseAutomatic(dump).ForeignBlacklist(); !slices.Equal(got, []string{"linux-"}) {
		t.Errorf("%q", got)
	}
}

func TestWhatTheOwnerLeavesOut(t *testing.T) {
	own := Automatic{Blacklist: append(slices.Clone(Sury.Unversioned), "linux-", "(?!x)bad", "libc6$")}
	only := Automatic{Only: []string{"nginx"}}
	for name, want := range map[string][2]bool{
		"linux-image-6.12": {true, true}, "libc6:armhf": {true, true}, "libc6-dev": {false, true}, "own-linux-x": {false, true}, "nginx-module": {false, false}, "php": {false, true},
	} {
		if got := [2]bool{own.LeavesOut(name), only.LeavesOut(name)}; got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

func TestManualModeLeavesOneRepositoryOut(t *testing.T) {
	got := string(RenderAutomatic([]Repo{Sury, Nginx, MariaDB}, []string{"sury", "nginx"}))
	if strings.Contains(got, "origin=nginx") || strings.Contains(got, "origin=deb.sury.org") || !strings.Contains(got, "origin=MariaDB") {
		t.Errorf("%s", got)
	}
	// A pattern of the owner can cover Sury nevertheless.
	if !strings.Contains(got, `libphp-embed$`) || !strings.Contains(got, `APT::Periodic::Unattended-Upgrade "1";`) {
		t.Errorf("%s", got)
	}
}

func TestPanelRepository(t *testing.T) {
	path := filepath.Join(t.TempDir(), "simple-panel.sources")
	if repo, err := ReadPanelRepo(path); repo != nil || err != nil {
		t.Errorf("without a file: %+v, %v", repo, err)
	}
	writeFile(t, path, "Types: deb\nURIs: https://panel.example/apt/\nSuites: stable\n")
	if repo, err := ReadPanelRepo(path); err != nil || repo.Host() != "panel.example" || repo.Name != PanelName {
		t.Errorf("%+v, %v", repo, err)
	}
	for _, text := range []string{"types: deb\nuris: https://panel.example/apt/\n", "# URIs: https://old.example/\nURIs:\n https://panel.example/apt/\n https://second.example/\n", "URIS:https://panel.example/apt/"} {
		writeFile(t, path, text)
		if repo, err := ReadPanelRepo(path); err != nil || repo.URI != "https://panel.example/apt/" {
			t.Errorf("%q: %+v, %v", text, repo, err)
		}
	}
	for _, text := range []string{"Types: deb\n", "URIs:\nSuites: https://x.example/\n", ""} {
		writeFile(t, path, text)
		if _, err := ReadPanelRepo(path); !errors.Is(err, ErrNoAddress) {
			t.Errorf("%q: %v", text, err)
		}
	}
}

func TestAlteredFilesOfARepository(t *testing.T) {
	newSystem(t)
	want := func(step, path string) {
		t.Helper()
		if got, err := Nginx.Altered(); err != nil || got != path {
			t.Errorf("%s: %q, %v, want %q", step, got, err, path)
		}
	}
	want("nothing there", Nginx.sourcePath())
	writeFile(t, Nginx.sourcePath(), string(Nginx.source()))
	want("no preferences", Nginx.preferencesPath())
	writeFile(t, Nginx.preferencesPath(), string(Nginx.preferences()))
	want("as it should be", "")
	writeFile(t, Nginx.sourcePath(), "Enabled: no\n"+string(Nginx.source()))
	want("turned off", Nginx.sourcePath())
	if err := os.Remove(Nginx.sourcePath()); err != nil {
		t.Fatal(err)
	}
	want("removed", Nginx.sourcePath())
}
