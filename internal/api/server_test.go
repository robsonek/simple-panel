package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
)

func TestWhichServicesCanBeRestarted(t *testing.T) {
	site, err := ident.ParseDomain("a.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{ServiceNginx, ServiceMariaDB, ServiceFail2ban, ServiceCron} {
		if err := (ServiceRef{Name: name}).Check(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := (ServiceRef{Name: name, Site: &site}).Check(); err == nil {
			t.Errorf("%s of a site: no error", name)
		}
	}
	if err := (ServiceRef{Name: ServicePHP, Site: &site}).Check(); err != nil {
		t.Error(err)
	}
	for _, name := range []string{ServicePHP, "", "ssh", "sshd", "ufw", "simple-panel", "nginx.service", "--all"} {
		if err := (ServiceRef{Name: name}).Check(); err == nil {
			t.Errorf("%q: no error", name)
		}
	}
}

// The security updates of Debian stay on, whatever somebody sends.
func TestWhichUpdatesCanWait(t *testing.T) {
	for _, source := range []string{SourceSury, SourceNginx, SourceMariaDB, SourcePanel} {
		if err := (UpdatesMode{Source: source}).Check(); err != nil {
			t.Errorf("%s: %v", source, err)
		}
	}
	for _, source := range []string{SourceSecurity, SourceDebian, SourceOther, "", "*", "nginx.org"} {
		if err := (UpdatesMode{Source: source}).Check(); err == nil {
			t.Errorf("%q: no error", source)
		}
	}
}

func TestUpdatesInstallCheck(t *testing.T) {
	const id = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	if err := (UpdatesInstall{id, []string{SourceSecurity, SourceNginx}}).Check(); err != nil {
		t.Error(err)
	}
	for name, r := range map[string]UpdatesInstall{
		"no ID":           {"", []string{SourceNginx}},
		"a path as ID":    {"../../../../etc/passwd", []string{SourceNginx}},
		"a long ID":       {strings.Repeat("A", 65), []string{SourceNginx}},
		"nothing":         {id, nil},
		"unknown":         {id, []string{"--force-yes"}},
		"twice":           {id, []string{SourceNginx, SourceNginx}},
		"one of them bad": {id, slices.Concat(ManualSources, []string{"x"})},
	} {
		if err := r.Check(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
