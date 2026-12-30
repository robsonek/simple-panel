package api

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
)

func TestFingerprint(t *testing.T) {
	domain, err := ident.ParseDomain("a.example")
	if err != nil {
		t.Fatal(err)
	}
	version, err := ident.ParsePHPVersion("8.4")
	if err != nil {
		t.Fatal(err)
	}
	spec := SiteSpec{Domain: domain, User: ident.DeriveSiteUser(domain), Kind: KindPHP, Enabled: true, PHP: &PHPSpec{Version: version, MemoryMB: 128}}
	same := spec
	same.Aliases = []ident.Domain{}
	if spec.Fingerprint() == "" || spec.Fingerprint() != same.Fingerprint() {
		t.Error("an empty list makes a difference")
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var stored SiteSpec
	if err := json.Unmarshal(data, &stored); err != nil || stored.Fingerprint() != spec.Fingerprint() {
		t.Errorf("it makes a difference to store it: %v", err)
	}
	other := spec
	other.Enabled = false
	php := *spec.PHP
	php.MemoryMB = 256
	memory := spec
	memory.PHP = &php
	if other.Fingerprint() == spec.Fingerprint() || memory.Fingerprint() == spec.Fingerprint() {
		t.Error("another setting makes no difference")
	}
}

// The fields that every record of a site has. Each other one has to be left out while it is empty, or all sites would show
// their record as changed by hand after an update.
func TestTheRecordOfASiteStaysAsItIs(t *testing.T) {
	domain, err := ident.ParseDomain("a.example")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(SiteSpec{Domain: domain, User: ident.DeriveSiteUser(domain), Kind: KindStatic})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{"Access", "Aliases", "AnyCertificate", "Domain", "Enabled", "Kind", "PHP", "Proxy", "PublicDir", "TLS", "User"}
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, want) {
		t.Errorf("%q, and not %q", got, want)
	}
}
