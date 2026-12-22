package ident

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseDomain(t *testing.T) {
	l63 := strings.Repeat("a", 63)
	max253 := l63 + "." + l63 + "." + l63 + "." + strings.Repeat("b", 61)
	runParse(t, ParseDomain, []parseCase{
		{"Żółw.PL.", "xn--w-uga1v8h.pl", true},
		{"example.com", "example.com", true},
		{"  example.com  ", "example.com", true},
		{"a-b.c1.example.com", "a-b.c1.example.com", true},
		{"xn--w-uga1v8h.pl", "xn--w-uga1v8h.pl", true},
		{"123.example.com", "123.example.com", true},
		{l63 + ".com", l63 + ".com", true},
		{max253, max253, true},
		{max253 + ".", max253, true},
		{max253 + "b", "", false},
		{"a" + l63 + ".com", "", false},
		{"", "", false},
		{".", "", false},
		{"https://example.com", "", false},
		{"example.com/path", "", false},
		{"example.com:80", "", false},
		{"a..b", "", false},
		{".example.com", "", false},
		{"example.com..", "", false},
		{"localhost", "", false},
		{"com.", "", false},
		{"ex ample.com", "", false},
		{"example.com\nserver_name x", "", false},
		{"example.com\n", "", false},
		{"\texample.com", "", false},
		{"example.com\x00", "", false},
		{"exa\u00a0mple.com", "", false},
		{"../etc", "", false},
		{"under_score.com", "", false},
		{"-a.com", "", false},
		{"a-.com", "", false},
		{"*.example.com", "", false},
		{"a;b.com", "", false},
		{"$host.com", "", false},
		{"127.0.0.1", "", false},
		{"2852039166", "", false},
		{"::1", "", false},
		{"example.123", "", false},
		{"0xa9.0xfe.0xa9.0xfe", "", false},
		{"１２７.０.０.１", "", false},
		{"xn--a.com", "", false},
		{"ex\xffample.com", "", false},
	})
}

func TestDomainJSONDoesNotTrim(t *testing.T) {
	checkRejectsJSON[Domain](t, `" example.com"`, `"example.com "`, `"example.com\n"`, `""`)
}

func TestDomainIsComparable(t *testing.T) {
	a, _ := ParseDomain("EXAMPLE.com")
	b, _ := ParseDomain("example.com.")
	if a != b || !map[Domain]bool{a: true}[b] {
		t.Errorf("%q and %q should be the same map key", a, b)
	}
}

func FuzzDomainJSON(f *testing.F) {
	for _, s := range []string{`"example.com"`, `"Żółw.PL."`, `"a..b"`, `"a b.com"`, `"ａ。com"`, `null`, `"xn--w-uga1v8h.pl"`, `"a.com\u0000"`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var d Domain
		if err := json.Unmarshal(data, &d); err != nil {
			return
		}
		s := d.String()
		if s == "" || len(s) > 253 || !strings.Contains(s, ".") {
			t.Fatalf("accepted %q as %q", data, s)
		}
		if i := strings.IndexFunc(s, func(r rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789.-", r)
		}); i >= 0 {
			t.Fatalf("accepted %q as %q", data, s)
		}
		if again, err := ParseDomain(s); err != nil || again != d {
			t.Fatalf("%q is not canonical: %q, %v", s, again, err)
		}
	})
}
