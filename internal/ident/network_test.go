package ident

import (
	"errors"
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
