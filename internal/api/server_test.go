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
	for _, name := range []string{ServicePHP, ServicePostgreSQL} {
		if err := (ServiceRef{Name: name, Site: &site}).Check(); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{ServicePHP, ServicePostgreSQL, "", "ssh", "sshd", "ufw", "simple-panel", "nginx.service", "--all"} {
		if err := (ServiceRef{Name: name}).Check(); err == nil {
			t.Errorf("%q: no error", name)
		}
	}
}

// The security updates of Debian stay on, whatever somebody sends.
func TestWhichUpdatesCanWait(t *testing.T) {
	for _, source := range []string{SourceSury, SourceNginx, SourceMariaDB, SourceRedis, SourcePanel} {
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
	listed := []Update{{Name: "nginx", From: "1", To: "2", Source: SourceNginx}}
	for _, r := range []UpdatesInstall{{id, []string{SourceSecurity, SourceNginx}, listed}, {ID: id}, {ID: id, Listed: listed}} {
		if err := r.Check(); err != nil {
			t.Error(err)
		}
	}
	for name, r := range map[string]UpdatesInstall{
		"no ID":           {"", []string{SourceNginx}, listed},
		"a path as ID":    {"../../../../etc/passwd", []string{SourceNginx}, listed},
		"a long ID":       {strings.Repeat("A", 65), []string{SourceNginx}, listed},
		"no list":         {id, []string{SourceNginx}, nil},
		"unknown":         {id, []string{"--force-yes"}, listed},
		"twice":           {id, []string{SourceNginx, SourceNginx}, listed},
		"one of them bad": {id, slices.Concat(ManualSources, []string{"x"}), listed},
	} {
		if err := r.Check(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
