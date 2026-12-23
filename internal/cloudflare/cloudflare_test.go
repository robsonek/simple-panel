package cloudflare

import (
	"net/netip"
	"testing"
)

func TestContains(t *testing.T) {
	for address, want := range map[string]bool{
		"104.16.0.1": true, "172.71.255.255": true, "2606:4700::6810:1": true, "::ffff:104.16.0.1": true,
		"203.0.113.5": false, "172.80.0.1": false, "2001:db8::1": false, "104.28.0.0": false,
	} {
		if got := Contains(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: %v, want %v", address, got, want)
		}
	}
	if len(ranges) != 22 {
		t.Errorf("%d ranges", len(ranges))
	}
}
