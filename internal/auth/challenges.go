package auth

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	// challengeLife is how long somebody has to answer, and the browser waits. A sensor takes a moment,
	// but a phone or a security key has to be fetched first. WebAuthn recommends 5 to 10 minutes if the
	// authenticator has to check who holds it. The shorter one is enough here, because a click makes
	// another challenge.
	challengeLife = 5 * time.Minute

	// creationLife is the same for a new passkey: the longest one, because another challenge needs
	// another code.
	creationLife = 10 * time.Minute

	// maxChallenges are open together, and maxOwnChallenges for one network or session. A used one
	// counts until its time is over. So at most maxChallenges/challengeLife, about 14, sign-ins with a
	// passkey fail per second for networks that the limiter did not know. With the passwords that the
	// server can check, that is less than the 73 which fill its table, see maxTracked.
	maxChallenges    = 4096
	maxOwnChallenges = 8
)

// purpose is what a signature is for. One for something else is worth nothing.
type purpose int

const (
	forLogin purpose = iota
	forCreation
	forConfirmation
)

// challenge is what an authenticator has to sign. It is only in memory: a restart of the panel forgets
// it, and somebody has to click again.
type challenge struct {
	purpose  purpose
	owner    string               // the network or the session that has asked for it
	ceremony webauthn.SessionData // with the challenge itself
	about    [sha256.Size]byte    // what is confirmed, see requestHash
	name     string               // of the passkey that is to be created
	until    time.Time
	used     bool
}

// challenges are those that were given out, the oldest first.
type challenges struct {
	mu   sync.Mutex
	list []*challenge
}

// life returns how long a challenge can be answered.
func (p purpose) life() time.Duration {
	if p == forCreation {
		return creationLife
	}
	return challengeLife
}

// add keeps a challenge, or returns false if there are too many. If the owner has too many, his
// oldest one goes: he has clicked again, and nobody else loses anything by it.
func (c *challenges) add(next challenge, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	oldest, ok := c.room(next.owner, now)
	if !ok {
		return false
	}
	if oldest >= 0 {
		c.list = slices.Delete(c.list, oldest, oldest+1)
	}
	next.until = now.Add(next.purpose.life())
	c.list = append(c.list, &next)
	return true
}

// reserve keeps a place for a challenge of this owner that settle fills later, so that nobody else takes
// it meanwhile. It returns false if there is none. The place has to be released on every way out. It is
// nil if the owner has so many that one of his own goes for the next.
func (c *challenges) reserve(owner string, p purpose, now time.Time) (place *challenge, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	oldest, ok := c.room(owner, now)
	if !ok || oldest >= 0 {
		return nil, ok
	}
	place = &challenge{purpose: p, owner: owner, until: now.Add(p.life()), used: true} // nothing can be taken here
	c.list = append(c.list, place)
	return place, true
}

// settle keeps a challenge in a place that was reserved for it. That always works: if the owner has
// pushed the place out himself meanwhile, there is one more for a while.
func (c *challenges) settle(place *challenge, next challenge, now time.Time) {
	c.release(place)
	c.mu.Lock()
	defer c.mu.Unlock()
	if oldest, _ := c.room(next.owner, now); oldest >= 0 {
		c.list = slices.Delete(c.list, oldest, oldest+1)
	}
	next.until = now.Add(next.purpose.life())
	c.list = append(c.list, &next)
}

// release gives a place back. It does nothing if that is settled already.
func (c *challenges) release(place *challenge) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = slices.DeleteFunc(c.list, func(known *challenge) bool { return known == place })
}

// room forgets what is too old and reports whether there is a place for one more of this owner. If
// oldest is not negative, that is the one that has to go for it.
func (c *challenges) room(owner string, now time.Time) (oldest int, ok bool) {
	c.list = slices.DeleteFunc(c.list, func(old *challenge) bool { return !now.Before(old.until) })
	own, oldest := 0, -1
	for i, old := range c.list {
		if old.owner == owner {
			if own++; oldest < 0 {
				oldest = i
			}
		}
	}
	if own >= maxOwnChallenges {
		return oldest, true
	}
	return -1, len(c.list) < maxChallenges
}

// take uses a challenge up, whatever becomes of its signature: of two requests with the same one, only
// the first gets it. It returns false if there is none for this purpose and owner that can still be
// used. An empty owner is anybody.
func (c *challenges) take(id string, p purpose, owner string, now time.Time) (challenge, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, known := range c.list {
		if known.ceremony.Challenge != id || known.purpose != p || owner != "" && known.owner != owner {
			continue
		}
		if known.used || !now.Before(known.until) {
			return challenge{}, false
		}
		known.used = true
		return *known, true
	}
	return challenge{}, false
}

// requestHash stands for what somebody confirms. The challenge in it is a salt, because the parts can
// have a password.
func requestHash(challenge string, parts []string) (sum [sha256.Size]byte) {
	hash := sha256.New()
	for _, part := range append([]string{challenge}, parts...) {
		// With its length, or two different lists could look the same.
		hash.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		hash.Write([]byte(part))
	}
	hash.Sum(sum[:0])
	return sum
}
