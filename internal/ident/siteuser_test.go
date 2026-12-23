package ident

import (
	"regexp"
	"strings"
	"testing"
)

func TestParseSiteUser(t *testing.T) {
	long := "sp_" + strings.Repeat("a", 20) + "_0123ab"
	runParse(t, ParseSiteUser, []parseCase{
		{"sp_example_com_0123ab", "sp_example_com_0123ab", true},
		{"sp_a_ffffff", "sp_a_ffffff", true},
		{long, long, true},
		{"sp_" + strings.Repeat("a", 21) + "_0123ab", "", false},
		{"sp__0123ab", "", false},
		{"sp_a_0123a", "", false},
		{"sp_a_0123abc", "", false},
		{"sp_a_0123AB", "", false},
		{"sp_A_0123ab", "", false},
		{"sp_a-b_0123ab", "", false},
		{"root", "", false},
		{"sp_a_0123ab\n", "", false},
		{" sp_a_0123ab", "", false},
		{"", "", false},
	})
}

func TestDeriveSiteUser(t *testing.T) {
	pattern := regexp.MustCompile(`^sp_[a-z0-9_]{1,20}_[0-9a-f]{6}$`)
	prefix := strings.Repeat("long-name-", 5)
	seen := map[SiteUser]string{}
	for _, name := range []string{
		"a.pl", "example.com", "a-b.com", "a.b.com", "Żółw.pl",
		prefix + "one.com", prefix + "two.com",
	} {
		d, err := ParseDomain(name)
		if err != nil {
			t.Fatal(err)
		}
		u := DeriveSiteUser(d)
		if !pattern.MatchString(u.String()) || len(u.String()) > 32 {
			t.Errorf("DeriveSiteUser(%q) = %q", name, u)
		}
		if other, dup := seen[u]; dup {
			t.Errorf("%q and %q both give %q", name, other, u)
		}
		seen[u] = name
		if DeriveSiteUser(d) != u {
			t.Errorf("DeriveSiteUser(%q) is not stable", name)
		}
		if parsed, err := ParseSiteUser(u.String()); err != nil || parsed != u {
			t.Errorf("ParseSiteUser(%q) = %q, %v", u, parsed, err)
		}
	}
	if u := DeriveSiteUser(Domain{}); u != (SiteUser{}) {
		t.Errorf("DeriveSiteUser of the zero domain = %q, want zero", u)
	}
}
