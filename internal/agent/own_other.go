//go:build !linux

package agent

import "net/netip"

// ownNetworks returns the addresses of the interfaces, for the tests on a developer's machine.
func ownNetworks() ([]netip.Prefix, error) {
	all, err := allAddresses()
	var own []netip.Prefix
	for _, address := range all {
		own = append(own, netip.PrefixFrom(address, address.BitLen()))
	}
	return own, err
}
