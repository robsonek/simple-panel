package ident

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
)

// ErrEverybody means that a network covers every address of its kind.
var ErrEverybody = errors.New("this covers every address")

// ParseNetwork reads an address or a network such as 192.0.2.7, 192.0.2.0/24 or
// 2001:db8::/32, and returns it as a network without the bits of a host.
func ParseNetwork(s string) (netip.Prefix, error) {
	fail := func(reason string, values ...any) (netip.Prefix, error) {
		return netip.Prefix{}, invalid("address", s, reason, values...)
	}
	in := strings.Trim(s, " ")
	network, err := netip.ParsePrefix(in)
	if err != nil {
		address, err := netip.ParseAddr(in)
		if err != nil || address.Zone() != "" {
			return fail("enter an address or network such as 192.0.2.7, 192.0.2.0/24 or 2001:db8::/32")
		}
		network = netip.PrefixFrom(address, address.BitLen())
	}
	if network.Addr().Is4In6() {
		return fail("write it as an IPv4 address")
	}
	network = network.Masked()
	if err := CheckNetwork(network); err != nil {
		return netip.Prefix{}, err
	}
	return network, nil
}

// CheckNetwork makes sure that a network is as ParseNetwork returns it.
func CheckNetwork(network netip.Prefix) error {
	switch {
	case !network.IsValid() || network.Addr().Is4In6() || network != network.Masked():
		return invalid("address", network.String(), "this is not a network")
	case network.Bits() == 0:
		return ErrEverybody
	}
	return nil
}

// Covers reports whether one of some networks has all addresses of another one.
func Covers(networks []netip.Prefix, other netip.Prefix) bool {
	return slices.ContainsFunc(networks, func(network netip.Prefix) bool {
		return network.Bits() <= other.Bits() && network.Contains(other.Addr())
	})
}

// CoveredFamily returns "IPv4" or "IPv6" if networks together cover every address
// of that kind, and "" otherwise.
func CoveredFamily(networks []netip.Prefix) string {
	byBits := map[int][]netip.Prefix{}
	seen := map[netip.Prefix]bool{}
	add := func(network netip.Prefix) {
		if !seen[network] {
			seen[network] = true
			byBits[network.Bits()] = append(byBits[network.Bits()], network)
		}
	}
	for _, network := range networks {
		add(network)
	}
	// Two halves make a whole, from the smallest networks up.
	for bits := 128; bits > 0; bits-- {
		for _, half := range byBits[bits] {
			whole := netip.PrefixFrom(half.Addr(), bits-1).Masked()
			if !slices.ContainsFunc(byBits[bits], func(other netip.Prefix) bool { return other != half && whole.Contains(other.Addr()) }) {
				continue
			}
			add(whole)
		}
	}
	switch whole := byBits[0]; {
	case len(whole) == 0:
		return ""
	case whole[0].Addr().Is4():
		return "IPv4"
	}
	return "IPv6"
}
