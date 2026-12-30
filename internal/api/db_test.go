package api

import (
	"net/netip"
	"strings"
	"testing"
)

func TestWhoCanReachADatabase(t *testing.T) {
	many := make([]string, MaxRemoteAddresses+1)
	for i := range many {
		many[i] = netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}).String() + "/32"
	}
	for _, test := range []struct {
		off  bool
		from []string
		want string // "" if it is right
	}{
		{true, nil, ""},
		{false, []string{"192.0.2.7/32", "198.51.100.0/24", "2001:db8:1:2::/64"}, ""},
		{false, many[:MaxRemoteAddresses], ""},
		{false, nil, "it is missing who"},
		{true, []string{"192.0.2.7/32"}, "it is missing who"},
		{false, many, "at most 32"},
		{false, []string{"192.0.2.7/32", "192.0.2.7/32"}, "twice"},
		{false, []string{"192.0.2.7/24"}, "not a network"},
		{false, []string{"0.0.0.0/0"}, "every address"},
		{false, []string{"128.0.0.0/1", "0.0.0.0/2", "64.0.0.0/2"}, "this server itself"},
		{false, []string{"127.0.0.1/32"}, "this server itself"},
		{false, []string{"::1/128"}, "this server itself"},
		{false, []string{"2000::/3"}, "several networks with the length 48"},
		{false, []string{"2001:db8::/31"}, "several networks with the length 48"},
		{false, []string{"2001:db8::/47"}, "several networks with the length 48"},
		{false, []string{"2001:db8::/32", "2a00::/16", "2001:db9:1::/48", "2001:db9:2::/49", "2001:db9:3::/56", "2001:db9:4::5/128"}, ""},
	} {
		req := DBRemote{Off: test.off}
		for _, network := range test.from {
			req.From = append(req.From, netip.MustParsePrefix(network))
		}
		if err := req.Check(); (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
			t.Errorf("%v: %v, want %q", test.from, err, test.want)
		}
	}
}
