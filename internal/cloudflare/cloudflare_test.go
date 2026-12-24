package cloudflare

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestBuiltIn(t *testing.T) {
	ranges := BuiltIn()
	for address, want := range map[string]bool{
		"104.16.0.1": true, "172.71.255.255": true, "2606:4700::6810:1": true, "::ffff:104.16.0.1": true,
		"203.0.113.5": false, "172.80.0.1": false, "2001:db8::1": false, "104.28.0.0": false,
	} {
		if got := ranges.Contains(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: %v, want %v", address, got, want)
		}
	}
	if len(ranges) != 22 {
		t.Errorf("%d ranges", len(ranges))
	}
}

// lists returns what the two addresses answer.
func lists() (v4, v6 string) {
	for _, r := range BuiltIn() {
		if r.Addr().Is4() {
			v4 += r.String() + "\n"
		} else {
			v6 += r.String() + "\n"
		}
	}
	return strings.TrimSuffix(v4, "\n"), v6 // the real one ends without a line break
}

func TestParse(t *testing.T) {
	v4, v6 := lists()
	got, err := Parse(v4, v6)
	if err != nil || !slices.Equal(got, BuiltIn()) {
		t.Errorf("%v, %v", got, err)
	}
	// The order is no news.
	lines := strings.Split(v4, "\n")
	slices.Reverse(lines)
	if again, err := Parse(strings.Join(lines, "\r\n"), v6); err != nil || !slices.Equal(again, got) {
		t.Errorf("in another order: %v, %v", again, err)
	}

	many := ""
	for i := range 200 {
		many += fmt.Sprintf("\n198.51.%d.0/24", i)
	}
	for name, lists := range map[string][2]string{
		"empty":                {"", ""},
		"no IPv4":              {"", v6},
		"no IPv6":              {v4, ""},
		"swapped":              {v6, v4},
		"an error page":        {"<html>\n", v6},
		"one bad line":         {v4 + "\nx", v6},
		"an address":           {v4 + "\n198.51.100.1", v6},
		"a comment":            {"# ranges\n" + v4, v6},
		"another directive":    {v4 + "\n198.51.100.0/24 1; }", v6},
		"bits of a host":       {v4 + "\n198.51.100.1/24", v6},
		"IPv4 in IPv6":         {v4, v6 + "::ffff:198.51.100.0/120\n"},
		"everybody":            {v4 + "\n0.0.0.0/0", v6},
		"half of everybody":    {v4 + "\n128.0.0.0/1", v6},
		"a large part":         {v4 + "\n16.0.0.0/8", v6},
		"everybody with IPv6":  {v4, v6 + "::/0\n"},
		"a large part of IPv6": {v4, v6 + "2000::/12\n"},
		"this server":          {v4 + "\n127.0.0.0/16", v6},
		"internal addresses":   {v4 + "\n10.1.0.0/16", v6},
		"internal ones inside": {v4 + "\n192.160.0.0/11", v6},
		"internal IPv6":        {v4, v6 + "fd00::/32\n"},
		"too few of IPv4":      {strings.Join(strings.Split(v4, "\n")[:7], "\n"), v6},
		"too few of IPv6":      {v4, strings.Join(strings.Split(v6, "\n")[:3], "\n")},
		"too many":             {v4 + many, v6},
	} {
		if got, err := Parse(lists[0], lists[1]); err == nil {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got, err := Parse(v4+"\n"+lines[0], v6); err != nil || len(got) != 22 {
		t.Errorf("one twice: %v, %v", got, err)
	}
}
