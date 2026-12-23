package auth

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

var start = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

func addr4(i int) netip.Addr {
	return netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
}

func TestLimiterBlocksAnAccountFromAnyAddress(t *testing.T) {
	l := newLimiter(100)
	for i := range 5 {
		if !l.take("admin", addr4(i), start) {
			t.Fatalf("attempt %d is blocked", i+1)
		}
	}
	if l.take("admin", addr4(9), start.Add(pause-1)) {
		t.Error("the sixth attempt is allowed")
	}
	if !l.take("other", addr4(9), start) {
		t.Error("another account is blocked")
	}
	if !l.take("admin", addr4(9), start.Add(pause)) {
		t.Error("the account is still blocked after the pause")
	}
}

func TestLimiterBlocksAnAddressForAnyAccount(t *testing.T) {
	for name, addrs := range map[string][2]string{
		"IPv4":         {"192.0.2.1", "192.0.2.1"},
		"IPv4 in IPv6": {"192.0.2.1", "::ffff:192.0.2.1"},
		"IPv6 /64":     {"2001:db8:1:2::1", "2001:db8:1:2:ffff:ffff:ffff:ffff"},
		"IPv6 zone":    {"fe80::1%eth0", "fe80::2%eth1"},
	} {
		l := newLimiter(100)
		for i := range 5 {
			l.take(fmt.Sprint("user", i), netip.MustParseAddr(addrs[0]), start)
		}
		if l.take("admin", netip.MustParseAddr(addrs[1]), start) {
			t.Errorf("%s: %s is not blocked together with %s", name, addrs[1], addrs[0])
		}
		for _, other := range []string{"192.0.2.2", "2001:db8:1:3::1"} {
			if !l.take("admin", netip.MustParseAddr(other), start) {
				t.Errorf("%s: %s is blocked", name, other)
			}
		}
	}
}

// Blocked attempts neither prolong a pause nor count against the other key.
func TestLimiterIgnoresBlockedAttempts(t *testing.T) {
	l := newLimiter(100)
	for i := range 5 {
		l.take(fmt.Sprint("user", i), home, start)
	}
	for range 10 {
		l.take("admin", home, start.Add(pause/2))
	}
	if !l.take("admin", office, start.Add(pause/2)) {
		t.Error("a blocked address blocked an account")
	}
	if !l.take("user9", home, start.Add(pause)) {
		t.Error("blocked attempts prolonged the pause")
	}
}

func TestLimiterResetAndRefund(t *testing.T) {
	l := newLimiter(100)
	for i := range 4 {
		l.take("admin", addr4(i), start)
		l.take(fmt.Sprint("user", i), home, start)
		l.take("bystander", addr4(10+i), start)
	}
	l.take("admin", home, start)
	l.reset("admin", home)
	for range 5 {
		if !l.take("admin", home, start) {
			t.Fatal("blocked after a reset")
		}
	}
	l.take("bystander", addr4(20), start)
	if l.take("bystander", addr4(21), start) {
		t.Error("the reset cleared the counter of another account")
	}

	l.refund("admin", home)
	if !l.take("admin", home, start) {
		t.Error("blocked after a refund")
	}
	if l.take("admin", home, start) {
		t.Error("the refund gave back more than one attempt")
	}
}

func TestLimiterIsBoundedWithoutForgettingAnyone(t *testing.T) {
	const size = 50
	l := newLimiter(size)
	for i := range 4 {
		l.take("admin", addr4(i), start)
	}
	for i := range 10 * size {
		l.take(fmt.Sprint("flood", i), addr4(1000+i), start.Add(time.Minute))
	}
	if n := len(l.accounts.entries); n > size {
		t.Errorf("%d accounts are tracked, the bound is %d", n, size)
	}
	if n := len(l.addrs.entries); n > size {
		t.Errorf("%d addresses are tracked, the bound is %d", n, size)
	}
	// The account under attack still has one attempt left, and only one.
	if !l.take("admin", addr4(0), start.Add(time.Minute)) {
		t.Error("the fifth attempt is blocked")
	}
	if l.take("admin", addr4(1), start.Add(time.Minute)) {
		t.Error("the flood flushed the counter")
	}
	later := start.Add(time.Minute + pause)
	if !l.take("newcomer", addr4(1), later) {
		t.Error("the table is still full after the entries expired")
	}
	if n := len(l.accounts.entries); n != 1 {
		t.Errorf("%d accounts are tracked after the others expired", n)
	}
}
