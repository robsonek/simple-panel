// Package cloudflare knows the addresses of Cloudflare's proxies. A name that
// leads to one of them may lead to this server behind it, and requests from there
// say who the visitor is.
package cloudflare

import (
	_ "embed"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
)

// Ranges are networks, in ascending order.
type Ranges []netip.Prefix

//go:embed ranges.txt
var embedded string

var builtIn = parseBuiltIn()

// parseBuiltIn panics if a line is wrong, because they are part of the program.
func parseBuiltIn() Ranges {
	var ranges Ranges
	for line := range strings.Lines(embedded) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			ranges = append(ranges, netip.MustParsePrefix(line))
		}
	}
	slices.SortFunc(ranges, netip.Prefix.Compare)
	return ranges
}

// BuiltIn returns the ranges that Cloudflare had when this program was made.
func BuiltIn() Ranges { return slices.Clone(builtIn) }

// Contains reports whether an address belongs to Cloudflare.
func (r Ranges) Contains(address netip.Addr) bool {
	address = address.Unmap()
	return slices.ContainsFunc(r, func(network netip.Prefix) bool { return network.Contains(address) })
}

const (
	// Cloudflare has 15 ranges of IPv4 and 7 of IPv6.
	minRanges4, minRanges6 = 8, 4
	maxRanges              = 200

	// The broadest range that is credible. Those of Cloudflare have at least 13 and
	// 29 bits.
	minBits4, minBits6 = 12, 28
)

// internal are networks whose addresses programs on this server or its neighbours
// can have. If one of them counted as Cloudflare, they could pose as any visitor.
var internal = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("224.0.0.0/3"),
	netip.MustParsePrefix("::/8"), netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fe80::/9"), netip.MustParsePrefix("ff00::/8"),
}

// Parse reads the two lists that Cloudflare publishes, one range per line. It
// refuses both if there is anything in them that does not look right.
func Parse(v4, v6 string) (Ranges, error) {
	var ranges Ranges
	for _, list := range []struct {
		name    string
		text    string
		is4     bool
		minBits int
		least   int
	}{{"IPv4", v4, true, minBits4, minRanges4}, {"IPv6", v6, false, minBits6, minRanges6}} {
		found := map[netip.Prefix]bool{}
		for line := range strings.FieldsSeq(list.text) {
			network, err := netip.ParsePrefix(line)
			switch {
			case err != nil || network != network.Masked() || network.Addr().Is4() != list.is4 || network.Addr().Is4In6():
				return nil, fmt.Errorf("%.60q is not a range of the expected kind", line)
			case network.Bits() < list.minBits:
				return nil, fmt.Errorf("the range %s is too broad", network)
			case slices.ContainsFunc(internal, network.Overlaps):
				return nil, fmt.Errorf("the range %s has internal addresses", network)
			}
			found[network] = true
		}
		if len(found) < list.least {
			return nil, fmt.Errorf("there are only %d ranges of %s", len(found), list.name)
		}
		ranges = slices.AppendSeq(ranges, maps.Keys(found))
	}
	if len(ranges) > maxRanges {
		return nil, fmt.Errorf("there are %d ranges, too many", len(ranges))
	}
	slices.SortFunc(ranges, netip.Prefix.Compare)
	return ranges, nil
}
