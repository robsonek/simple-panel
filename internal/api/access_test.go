package api

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
)

func names(t *testing.T, list ...string) []ident.Domain {
	t.Helper()
	var names []ident.Domain
	for _, s := range list {
		name, err := ident.ParseDomain(s)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

func TestRedirects(t *testing.T) {
	own := names(t, "a.test", "www.a.test")
	for _, r := range []Redirect{
		{"/old", "/new", 301},
		{"/", "/start", 302},
		{"/old.php", "https://example.com", 301},
		{"/a_b-c~d.e,f+g=h:i@j!k*l(m)&n", "/x?a=1&b=%20#part", 301},
		{"/a", "http://example.com:8080/a", 301},
		{"/a", "https://[2001:db8::1]/a", 301},
		{"/a", "/a/", 301},
		{"/A", "/a", 301},
		{"/a", "https://a.test:8443/a", 301}, // not this site
		{"/.well-known/security.txt", "/security.txt", 301},
	} {
		if err := (AccessSpec{Redirects: []Redirect{r}}).Check(own); err != nil {
			t.Errorf("%v: %v", r, err)
		}
	}
	long := "/" + strings.Repeat("x", 600)
	for _, r := range []Redirect{
		{"", "/x", 301}, {"old", "/x", 301}, {"/old", "", 301}, {"/old", "new", 301}, {long, "/x", 301}, {"/old", long, 301},
		{"/old", "/x", 0}, {"/old", "/x", 303}, {"/old", "/x", 200},
		{"/old?x=1", "/x", 301}, {"/old#x", "/x", 301}, {"/o%20ld", "/x", 301}, {"/żółw", "/x", 301},
		// nginx compares what is left after tidying up the path.
		{"//old", "/x", 301}, {"/a//b", "/x", 301}, {"/a/../b", "/x", 301}, {"/a/./b", "/x", 301}, {"/a/..", "/x", 301},
		{"/old", "//example.com", 301}, {"/old", "/%zz", 301}, {"/old", "/%2", 301},
		{"/old", "ftp://example.com/", 301}, {"/old", "javascript:alert(1)", 301}, {"/old", "https://", 301}, {"/old", "https:///x", 301},
		{"/old", "https://user:secret@example.com/", 301}, {"/old", "https://ex_ample.com/", 301}, {"/old", "https://example.com:0/", 301}, {"/old", "HTTPS:/x", 301},
		// To itself, however it is written.
		{"/a", "/a", 301}, {"/a", "/a?x=1", 301}, {"/a", "/%61", 302}, {"/a", "/b/../a", 301}, {"/a", "/.//a#x", 301}, {"/", "https://a.test", 301},
		{"/a", "https://a.test/a", 301}, {"/a", "http://WWW.a.test:80/a", 301},
		// The certificates.
		{"/.well-known/acme-challenge/x", "/x", 301}, {"/.well-known/acme-challenge/", "/x", 301}, {"/.well-known/acme-challenge", "/x", 301},
	} {
		if err := (AccessSpec{Redirects: []Redirect{{"/fine", "/x", 301}, r}}).Check(own); err == nil || err.Field != FieldRedirects || err.Index != 1 {
			t.Errorf("%v: %+v", r, err)
		}
	}
	for _, bad := range []string{"$host", ";", "{", "}", " ", "\t", "\n", "\r", `"`, "'", `\`, "\x00", "\u00a0", "|", "<", "^", "`"} {
		for _, r := range []Redirect{{"/a" + bad, "/x", 301}, {"/a", "/x" + bad, 301}, {"/a", "https://example.com/" + bad, 301}, {"/a", "https://example.com" + bad, 301}} {
			if err := (AccessSpec{Redirects: []Redirect{r}}).Check(own); err == nil {
				t.Errorf("%#v is accepted", r)
			}
		}
	}

	twice := AccessSpec{Redirects: []Redirect{{"/a", "/b", 301}, {"/c", "/b", 301}, {"/a", "/d", 302}}}
	if err := twice.Check(own); err == nil || err.Index != 2 || err.Error() != "redirect 3: /a is redirected twice" {
		t.Errorf("twice: %v", err)
	}
	// In a circle, which closes at the last of its lines.
	for _, tt := range []struct {
		redirects []Redirect
		index     int
		want      string // "" for no circle
	}{
		{[]Redirect{{"/a", "/b", 301}, {"/b", "/a", 301}}, 1, "redirect 2: it closes a circle: /b, /a, /b"},
		{[]Redirect{{"/x", "/a", 301}, {"/a", "/b", 301}, {"/b", "/a?x=1", 302}, {"/c", "/a", 301}}, 2, "redirect 3: it closes a circle: /b, /a, /b"},
		{[]Redirect{{"/a", "https://www.a.test/b", 301}, {"/y", "/z", 301}, {"/b", "/c/", 301}, {"/c/", "http://A.test:80/%61#x", 301}}, 3, "redirect 4: it closes a circle: /c/, /a, /b, /c/"},
		{[]Redirect{{"/", "/start", 301}, {"/start", "https://a.test", 301}}, 1, "redirect 2: it closes a circle: /start, /, /start"},
		{[]Redirect{{"/a", "/b", 301}, {"/b", "/c", 301}, {"/c", "/b/", 301}}, 0, ""},
		{[]Redirect{{"/a", "/b", 301}, {"/b", "https://example.com/a", 301}}, 0, ""},
		{[]Redirect{{"/a", "/b", 301}, {"/b", "https://a.test:8443/a", 301}}, 0, ""},
	} {
		err := AccessSpec{Redirects: tt.redirects}.Check(own)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || err.Index != tt.index || err.Error() != tt.want) {
			t.Errorf("%v: %v", tt.redirects, err)
		}
	}
	var many AccessSpec
	for i := range MaxRedirects + 1 {
		many.Redirects = append(many.Redirects, Redirect{fmt.Sprintf("/%d", i), "/x", 301})
	}
	if err := many.Check(own); err == nil || err.Field != FieldRedirects {
		t.Errorf("too many: %v", err)
	}
	many.Redirects = many.Redirects[1:]
	if err := many.Check(own); err != nil {
		t.Errorf("the most: %v", err)
	}
}

func TestBlockedIPs(t *testing.T) {
	check := func(list ...string) *AccessError {
		var spec AccessSpec
		for _, s := range list {
			spec.BlockedIPs = append(spec.BlockedIPs, netip.MustParsePrefix(s))
		}
		return spec.Check(nil)
	}
	if err := check("192.0.2.1/32", "192.0.2.0/24", "2001:db8::/32"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"0.0.0.0/0", "::/0", "192.0.2.1/24", "::ffff:192.0.2.1/128"} {
		if err := check("192.0.2.1/32", bad); err == nil || err.Field != FieldBlocked || err.Index != 1 {
			t.Errorf("%s: %+v", bad, err)
		}
	}
	if err := check("192.0.2.1/32", "192.0.2.1/32"); err == nil {
		t.Error("an address twice is accepted")
	}
	if err := check("0.0.0.0/1", "192.0.2.1/32", "128.0.0.0/1"); err == nil || err.Field != FieldBlocked {
		t.Errorf("everybody in two parts: %v", err)
	}
	if err := (AccessSpec{BlockedIPs: make([]netip.Prefix, 1)}).Check(nil); err == nil {
		t.Error("an unset range is accepted")
	}
	var many AccessSpec
	for i := range MaxBlockedIPs + 1 {
		many.BlockedIPs = append(many.BlockedIPs, netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, byte(i / 256), byte(i)}), 32))
	}
	if many.Check(nil) == nil {
		t.Error("too many are accepted")
	}
	many.BlockedIPs = many.BlockedIPs[1:]
	if err := many.Check(nil); err != nil {
		t.Error(err)
	}
}

const someHash = "$6$abcdefgh$UkqJkAEhbiN4qKYtSM5e7rmLsIuiXrgpBrVsYb0bB1mDwCUuTqIYCMcQ91UiLTpPzXwqYV.mIN/BDIUo9oD3d1"

func TestBasicAuth(t *testing.T) {
	for _, user := range []string{"bob", "Bob.Smith_1@example-site"} {
		if err := (AccessSpec{BasicAuth: &BasicAuth{user, someHash}}).Check(nil); err != nil {
			t.Errorf("%s: %v", user, err)
		}
	}
	for _, b := range []BasicAuth{
		{"", someHash}, {"a:b", someHash}, {"a b", someHash}, {"a\nroot", someHash}, {"żółw", someHash}, {strings.Repeat("a", 65), someHash},
		{"bob", ""}, {"bob", "secret"}, {"bob", "{PLAIN}secret"}, {"bob", someHash + "\nroot:" + someHash}, {"bob", someHash + ":"}, {"bob", "$1" + someHash[2:]},
		{"bob", "$6$rounds=999999999$abc$" + someHash[12:]},
	} {
		if err := (AccessSpec{BasicAuth: &b}).Check(nil); err == nil || err.Field != FieldUser || strings.Contains(err.Error(), "$6$") {
			t.Errorf("%#v: %v", b, err)
		}
	}
	for _, password := range []string{"correct horse", `p"a$s'\w:{}`, strings.Repeat("x", 128)} {
		if err := CheckSitePassword(password); err != nil {
			t.Errorf("%q: %v", password, err)
		}
	}
	for _, password := range []string{"", "1234567", strings.Repeat("x", 129), "abcdefgh\n", "abcdefgh\x00", "zażółć gęślą"} {
		if err := CheckSitePassword(password); err == nil || password != "" && strings.Contains(err.Error(), password) {
			t.Errorf("%q: %v", password, err)
		}
	}
}

func TestFirewallRules(t *testing.T) {
	port := func(s string) ident.Port {
		p, err := ident.ParsePort(s)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	from := func(s string) *netip.Prefix { p := netip.MustParsePrefix(s); return &p }
	fine := FirewallRule{Port: port("3000"), Proto: "tcp", Note: "Żółw's app"}
	for _, r := range []FirewallRule{fine, {Port: port("1"), Proto: "udp", From: from("192.0.2.0/24")}, {Port: port("65535"), Proto: "tcp", From: from("2001:db8::1/128")}} {
		if err := r.Check(); err != nil {
			t.Errorf("%v: %v", r, err)
		}
	}
	for _, r := range []FirewallRule{
		{Port: port("3000")}, {Port: port("3000"), Proto: "TCP"}, {Port: port("3000"), Proto: "any"},
		{Port: port("3000"), Proto: "tcp", From: from("0.0.0.0/0")}, {Port: port("3000"), Proto: "tcp", From: from("192.0.2.1/24")}, {Port: port("3000"), Proto: "tcp", From: new(netip.Prefix)},
		{Port: port("3000"), Proto: "tcp", Note: "a\nb"}, {Port: port("3000"), Proto: "tcp", Note: " a"}, {Port: port("3000"), Proto: "tcp", Note: strings.Repeat("ż", MaxFirewallNote+1)},
	} {
		if err := r.Check(); err == nil {
			t.Errorf("%v is accepted", r)
		}
	}
	if a, b := fine, (FirewallRule{Port: port("3000"), Proto: "tcp", From: from("192.0.2.0/24")}); a.Same(b) || !a.Same(FirewallRule{Port: port("3000"), Proto: "tcp"}) || !b.Same(FirewallRule{Port: port("3000"), Proto: "tcp", From: from("192.0.2.0/24"), Note: "x"}) {
		t.Error("Same compares wrongly")
	}
}

func TestRedirectsThatLeadElsewhere(t *testing.T) {
	own := names(t, "a.example")[0]
	for to, want := range map[string]bool{
		"/new": false, "https://a.example/new": false, "http://A.example:443/": false, "https://www.a.example/": true, // a name that may lead to any server

		"https://b.example/": true, "https://a.example:8443/": true, "https://192.0.2.1/": true, "//b.example/": true,
	} {
		if got := (Redirect{From: "/old", To: to, Code: 301}).LeadsElsewhere(own); got != want {
			t.Errorf("%s: %v, want %v", to, got, want)
		}
	}
}
