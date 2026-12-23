// Package cloudflare knows the addresses of Cloudflare's proxies. A name that
// leads to one of them may lead to this server behind it.
package cloudflare

import (
	_ "embed"
	"net/netip"
	"slices"
	"strings"
)

//go:embed ranges.txt
var embedded string

var ranges = parse(embedded)

// parse reads one network per line. It panics if one is wrong, because they are
// part of the program.
func parse(text string) []netip.Prefix {
	var networks []netip.Prefix
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			networks = append(networks, netip.MustParsePrefix(line))
		}
	}
	return networks
}

// Contains reports whether an address belongs to Cloudflare.
func Contains(address netip.Addr) bool {
	address = address.Unmap()
	return slices.ContainsFunc(ranges, func(network netip.Prefix) bool { return network.Contains(address) })
}
