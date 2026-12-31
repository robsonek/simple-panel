package ident

import (
	"errors"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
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

func TestShortest(t *testing.T) {
	list := func(texts string) (all []netip.Prefix) {
		for _, text := range strings.Fields(texts) {
			all = append(all, netip.MustParsePrefix(text))
		}
		return all
	}
	for given, want := range map[string]string{
		"":                            "",
		"192.0.2.7/32 192.0.2.7/32":   "192.0.2.7/32",
		"192.0.2.0/25 192.0.2.128/25": "192.0.2.0/24",
		"192.0.2.128/25 192.0.3.0/25": "192.0.2.128/25 192.0.3.0/25", // side by side, but no halves of anything
		"192.0.2.7/32 192.0.2.0/24":   "192.0.2.0/24",
		"2001:db8::/32 192.0.2.0/24":  "192.0.2.0/24 2001:db8::/32",
		"0.0.0.0/1 128.0.0.0/1 ::/1":  "0.0.0.0/0 ::/1",
		"0.0.0.0/0 ::/0":              "0.0.0.0/0 ::/0",
		"192.0.2.0/26 192.0.2.128/25 192.0.2.64/27 192.0.2.96/27 192.0.2.200/32": "192.0.2.0/24",
	} {
		if got := Shortest(list(given)); !slices.Equal(got, list(want)) {
			t.Errorf("%s: %v, want %s", given, got, want)
		}
	}
	// By what is in it, in the smallest space that has everything: 16 addresses.
	random := rand.New(rand.NewPCG(1, 176))
	for range 3000 {
		var networks []netip.Prefix
		var in [16]bool
		for range random.IntN(9) {
			network := netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(random.IntN(16))}), 28+random.IntN(5)).Masked()
			networks = append(networks, network)
			for i := range in {
				in[i] = in[i] || network.Contains(netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}))
			}
		}
		short := Shortest(networks)
		for bits := range 5 {
			for i := 0; i < 16; i += 1 << bits {
				network, all := netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}), 32-bits), true
				for j := i; j < i+1<<bits; j++ {
					all = all && in[j]
				}
				if Covers(short, network) != all {
					t.Fatalf("%v: %v has all of %s: %t", networks, short, network, !all)
				}
			}
		}
		if !slices.Equal(Shortest(short), short) {
			t.Fatalf("%v: %v is not the end", networks, short)
		}
	}
}
