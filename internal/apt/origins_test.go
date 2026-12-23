package apt

import "testing"

func TestRenderOrigins(t *testing.T) {
	want := `// Managed by simple-panel; changes are overwritten.
// Debian's own updates are configured in 50unattended-upgrades.
Unattended-Upgrade::Origins-Pattern {
	"origin=deb.sury.org,codename=trixie,site=packages.sury.org";
	"origin=nginx,codename=trixie,site=nginx.org";
	"origin=MariaDB,codename=trixie,site=dlm.mariadb.com";
};
Unattended-Upgrade::Package-Blacklist {
	"php(?![0-9])(?!.*common)(-.+)?$";
	"libapache2-mod-php$";
	"libphp-embed$";
};
DPkg::Options {
	"--force-confdef";
	"--force-confold";
};
`
	if got := string(RenderOrigins([]Repo{Sury, Nginx, MariaDB})); got != want {
		t.Errorf("RenderOrigins:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderOriginsOfSomeRepos(t *testing.T) {
	want := `// Managed by simple-panel; changes are overwritten.
// Debian's own updates are configured in 50unattended-upgrades.
Unattended-Upgrade::Origins-Pattern {
	"origin=nginx,codename=trixie,site=nginx.org";
};
DPkg::Options {
	"--force-confdef";
	"--force-confold";
};
`
	if got := string(RenderOrigins([]Repo{Nginx})); got != want {
		t.Errorf("RenderOrigins:\n%s\nwant:\n%s", got, want)
	}
}
