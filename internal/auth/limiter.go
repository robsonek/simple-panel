package auth

import (
	"container/list"
	"net/netip"
	"sync"
	"time"
)

const (
	maxFailures = 5
	pause       = 15 * time.Minute

	// maxTracked bounds the accounts and the addresses that are remembered.
	//
	// A failed login only leaves an entry if a password hash was computed for
	// it, and an entry expires after pause. So a table cannot fill up as long as
	// the server checks fewer than maxTracked/pause, about 73, passwords of
	// strangers per second. One after the other, that means at least 14 ms per hash.
	// Passkeys only leave an entry for an address, see maxChallenges.
	maxTracked = 1 << 16
)

// limiter counts failed logins per account and per address. After
// maxFailures the account or address is blocked until pause has passed since
// the last attempt that was let through.
//
// Attempts are counted when they start, so that parallel ones cannot all pass
// before the first has failed.
type limiter struct {
	mu       sync.Mutex
	accounts counters[string]
	addrs    counters[netip.Prefix]
}

func newLimiter(size int) *limiter {
	return &limiter{accounts: newCounters[string](size), addrs: newCounters[netip.Prefix](size)}
}

// take counts an attempt as failed, or returns false if it is not allowed.
func (l *limiter) take(account string, addr netip.Addr, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	network := networkOf(addr)
	l.accounts.expire(now)
	l.addrs.expire(now)
	if !l.accounts.allow(account) || !l.addrs.allow(network) {
		return false
	}
	l.accounts.add(account, now)
	l.addrs.add(network, now)
	return true
}

// takeAddr is take for an attempt that cannot succeed by guessing. It only counts for the address: nobody
// can keep an account from its passkeys by wrong passwords.
func (l *limiter) takeAddr(addr netip.Addr, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	network := networkOf(addr)
	l.addrs.expire(now)
	if !l.addrs.allow(network) {
		return false
	}
	l.addrs.add(network, now)
	return true
}

// refund takes back one attempt that ended before anything was checked.
func (l *limiter) refund(account string, addr netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accounts.sub(account)
	l.addrs.sub(networkOf(addr))
}

// reset forgets the failures of an account and of an address.
func (l *limiter) reset(account string, addr netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accounts.remove(account)
	l.addrs.remove(networkOf(addr))
}

// resetAccount forgets the failures of an account.
func (l *limiter) resetAccount(account string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accounts.remove(account)
}

// networkOf returns what counts as one address: an IPv4 address, or the /64
// that a single IPv6 customer gets at least.
func networkOf(addr netip.Addr) netip.Prefix {
	addr = addr.Unmap()
	bits := 64
	if addr.Is4() {
		bits = 32
	}
	// Prefix drops the zone. An invalid address gives the zero Prefix, so all
	// requests without a known address share one counter.
	network, _ := addr.Prefix(bits)
	return network
}

// sessionLimiter counts, per account, the failed attempts of someone who is
// already logged in. It is separate from limiter, so that failed logins, which
// anyone can cause, do not block a user at work. It needs no addresses, and has
// at most one entry per existing account.
type sessionLimiter struct {
	mu       sync.Mutex
	accounts counters[string]
}

func newSessionLimiter() *sessionLimiter {
	return &sessionLimiter{accounts: newCounters[string](maxTracked)}
}

// take counts an attempt as failed, or returns false if it is not allowed.
func (l *sessionLimiter) take(account string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accounts.expire(now)
	if !l.accounts.allow(account) {
		return false
	}
	l.accounts.add(account, now)
	return true
}

// refund takes back one attempt that ended before anything was checked.
func (l *sessionLimiter) refund(account string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accounts.sub(account)
}

// reset forgets the failures of an account.
func (l *sessionLimiter) reset(account string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accounts.remove(account)
}

// counters is a table of failure counts with at most max entries.
//
// Entries only leave it by expiring, never to make room, because then a flood
// of made-up logins would erase the count of an account under attack. When the
// table is full, keys that are not in it are refused.
type counters[K comparable] struct {
	max     int
	entries map[K]*list.Element
	order   *list.List // of *counter[K], the one that expires first in front
}

type counter[K comparable] struct {
	key   K
	n     int
	until time.Time
}

func newCounters[K comparable](size int) counters[K] {
	return counters[K]{max: size, entries: make(map[K]*list.Element), order: list.New()}
}

func (c *counters[K]) expire(now time.Time) {
	for e := c.order.Front(); e != nil; e = c.order.Front() {
		entry := e.Value.(*counter[K])
		if now.Before(entry.until) {
			return
		}
		c.remove(entry.key)
	}
}

func (c *counters[K]) allow(key K) bool {
	if e, ok := c.entries[key]; ok {
		return e.Value.(*counter[K]).n < maxFailures
	}
	return len(c.entries) < c.max
}

func (c *counters[K]) add(key K, now time.Time) {
	e, ok := c.entries[key]
	if !ok {
		e = c.order.PushBack(&counter[K]{key: key})
		c.entries[key] = e
	}
	entry := e.Value.(*counter[K])
	entry.n++
	entry.until = now.Add(pause)
	c.order.MoveToBack(e)
}

func (c *counters[K]) sub(key K) {
	e, ok := c.entries[key]
	if !ok {
		return
	}
	entry := e.Value.(*counter[K])
	if entry.n--; entry.n == 0 {
		c.remove(key)
	}
}

func (c *counters[K]) remove(key K) {
	if e, ok := c.entries[key]; ok {
		c.order.Remove(e)
		delete(c.entries, key)
	}
}
