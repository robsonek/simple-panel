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

// Shortest returns the same addresses in as few networks as there can be: none is within another one, and two halves are their whole, which
// can also be every address of a kind. They are in order.
func Shortest(networks []netip.Prefix) (short []netip.Prefix) {
	// In this order, whatever is within a network comes behind it, and one half behind the other.
	for _, network := range slices.SortedFunc(slices.Values(networks), netip.Prefix.Compare) {
		if n := len(short); n > 0 && short[n-1].Overlaps(network) {
			continue
		}
		short = append(short, network)
		for n := len(short); n > 1 && short[n-2].Bits() == short[n-1].Bits(); n-- {
			whole := netip.PrefixFrom(short[n-1].Addr(), short[n-1].Bits()-1).Masked()
			if !whole.Overlaps(short[n-2]) {
				break
			}
			short = append(short[:n-2], whole)
		}
	}
	return short
}

// Covers reports whether some networks have all addresses of another one. They have to be in their shortest form.
func Covers(networks []netip.Prefix, other netip.Prefix) bool {
	return slices.ContainsFunc(networks, func(network netip.Prefix) bool {
		return network.Bits() <= other.Bits() && network.Contains(other.Addr())
	})
}

// CoveredFamily returns "IPv4" or "IPv6" if networks together cover every address
// of that kind, and "" otherwise.
func CoveredFamily(networks []netip.Prefix) string {
	for _, network := range Shortest(networks) {
		if network.Bits() == 0 {
			return map[bool]string{true: "IPv4", false: "IPv6"}[network.Addr().Is4()]
		}
	}
	return ""
}
