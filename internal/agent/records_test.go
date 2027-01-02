package agent

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
)

// The files in testdata/0.8.0 are as version 0.8.0 has written them, and never change: servers have such files. Whoever renames
// a field or takes one away does not get past this test, and has to read the old name as well. A new field is missing in them:
// one with a type of internal/ident needs omitzero, or loadSpec refuses every site from before.
func TestTheRecordsOfVersion080AreRead(t *testing.T) {
	a := &Agent{root: "testdata/0.8.0"}
	parsed := func(into any, text string) { // as the types of ident are made in a file
		t.Helper()
		if err := into.(interface{ UnmarshalJSON([]byte) error }).UnmarshalJSON([]byte(`"` + text + `"`)); err != nil {
			t.Fatal(err)
		}
	}
	same := func(what string, got, want any, err error) {
		t.Helper()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v\n%+v, want\n%+v", what, err, got, want)
		}
	}
	shop, app, old := domain(t, "shop.example.com"), domain(t, "app.example.com"), domain(t, "old.example.com")
	office, home := netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::1/128")
	hash := "$6$salt$" + strings.Repeat("a", 86)

	accts, err := a.loadAccounts()
	same("accounts", accts, accounts{NextUID: 20004, Users: map[string]account{
		ident.DeriveSiteUser(shop).String(): {shop, 20000},
		ident.DeriveSiteUser(app).String():  {app, 20001},
		ident.DeriveSiteUser(old).String():  {old, 20003},
	}}, err)

	var shopDB, blogDB ident.DBName
	parsed(&shopDB, "shop")
	parsed(&blogDB, "blog_user")
	dbs, err := a.loadDatabases()
	same("databases", dbs, databases{Databases: map[string]database{
		"shop": {Site: shop, User: shopDB, ID: "AAAAAAAAAAAAAAAAAAAAAAAAAA", Complete: true, Passwords: 3,
			Remote: &remoteAccess{From: []netip.Prefix{office}, ReadOnly: true, Hash: "*" + strings.Repeat("A", 40), Passwords: 2}},
		"blog": {Site: shop, User: blogDB, ID: "BBBBBBBBBBBBBBBBBBBBBBBBBB"},
	}}, err)

	var web, ssh, mail, dns ident.Port
	parsed(&web, "3000")
	parsed(&ssh, "22")
	parsed(&mail, "25")
	parsed(&dns, "53")
	wanted, _, err := firewall.Server{Root: a.root}.Read()
	same("the firewall", wanted, firewall.Wanted{
		SSH:       []netip.Prefix{office},
		Rules:     []api.FirewallRule{{Port: mail, Proto: "tcp", Note: "mail"}, {Port: dns, Proto: "udp", From: &home}},
		Databases: []netip.Prefix{office},
	}, err)

	setup, err := a.panelSetup()
	same("the setup", setup, panelSetup{Domain: domain(t, "panel.example.com"), NoGate: true, Ungated: Ungated{office}, Finished: true}, err)

	php := api.PHPSpec{Preset: api.PresetLaravel, MemoryMB: 256, UploadMB: 64, MaxExecSec: 60, MaxInputVars: 3000, MaxChildren: 10}
	parsed(&php.Version, "8.5")
	var public ident.PublicDir
	parsed(&public, "current/public")
	var proxy ident.ProxyTarget
	parsed(&proxy, "https://10.0.0.5:8443")
	for _, want := range []api.SiteSpec{
		{Domain: shop, User: ident.DeriveSiteUser(shop), Kind: api.KindPHP, Aliases: []ident.Domain{domain(t, "www.shop.example.com")},
			PublicDir: public, Enabled: true, PHP: &php, TLS: api.TLSSpec{Mode: api.TLSLetsEncrypt},
			Access: api.AccessSpec{Redirects: []api.Redirect{{From: "/old", To: "/new", Code: 301}}, MainDomainOnly: true, HTTP3: true, CloudflareOnly: true,
				BasicAuth: &api.BasicAuth{User: "bob", Hash: hash}, BlockedIPs: []netip.Prefix{home}},
			Network: api.NetworkSpec{Ports: []ident.Port{web}, Networks: []api.NetworkAccess{{Network: netip.MustParsePrefix("10.0.0.0/8")}, {Network: netip.MustParsePrefix("192.168.1.5/32"), Port: &ssh}}}},
		{Domain: app, User: ident.DeriveSiteUser(app), Kind: api.KindProxy, Enabled: true, Proxy: &proxy, AnyCertificate: true,
			TLS: api.TLSSpec{Mode: api.TLSCustom}, Network: api.NetworkSpec{NoTarget: true}},
		{Domain: old, User: ident.DeriveSiteUser(old), Kind: api.KindStatic},
	} {
		spec, err := a.loadSpec(specPath(want.Domain))
		same(want.Domain.String(), spec, &want, err)
		if err := validate(want); err != nil {
			t.Errorf("%s cannot be applied again: %v", want.Domain, err)
		}
	}
}
