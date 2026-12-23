package ident

import (
	"errors"
	"net/netip"
	"testing"
)

func TestParseNetwork(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.7": "192.0.2.7/32", " 192.0.2.7 ": "192.0.2.7/32", "198.51.100.9/24": "198.51.100.0/24",
		"2001:DB8::1": "2001:db8::1/128", "2001:db8:1::1/48": "2001:db8:1::/48",
	} {
		if got, err := ParseNetwork(in); err != nil || got.String() != want {
			t.Errorf("%q: %v, %v, want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "x", "192.0.2.0/33", "192.0.2.0/24;", "192.0.2.1 192.0.2.2", "fe80::1%eth0", "::ffff:192.0.2.1", "::ffff:192.0.2.0/120", "all", "192.0.2.1\nx", "192.0.2.01", "/24"} {
		if got, err := ParseNetwork(in); err == nil || errors.Is(err, ErrEverybody) {
			t.Errorf("%q: %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"0.0.0.0/0", "::/0", "192.0.2.1/0"} {
		if _, err := ParseNetwork(in); !errors.Is(err, ErrEverybody) {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestCoversFamily(t *testing.T) {
	for _, tt := range []struct {
		want     string
		networks []string
	}{
		{"", nil},
		{"", []string{"0.0.0.0/1"}},
		{"", []string{"0.0.0.0/1", "128.0.0.0/2", "192.0.0.0/3"}},
		{"", []string{"0.0.0.0/1", "::/1", "0.0.0.0/2"}},
		{"", []string{"192.0.2.0/25", "192.0.2.128/25"}},
		{"IPv4", []string{"0.0.0.0/1", "128.0.0.0/1"}},
		{"IPv4", []string{"192.0.2.7/32", "128.0.0.0/2", "0.0.0.0/2", "192.0.0.0/2", "64.0.0.0/2"}},
		{"IPv4", []string{"0.0.0.0/2", "64.0.0.0/3", "96.0.0.0/3", "128.0.0.0/1"}},
		{"IPv6", []string{"0.0.0.0/1", "8000::/1", "::/2", "4000::/2"}},
	} {
		var networks []netip.Prefix
		for _, s := range tt.networks {
			networks = append(networks, netip.MustParsePrefix(s))
		}
		if got := CoveredFamily(networks); got != tt.want {
			t.Errorf("%v: %q, want %q", tt.networks, got, tt.want)
		}
	}
}
