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

	// maxChallenges are open together in each of the two tables, and maxOwnChallenges for one network or
	// session. A used one counts until its time is over. So at most maxChallenges/challengeLife, about 14,
	// sign-ins with a passkey fail per second for networks that the limiter did not know. With the passwords
	// that the server can check, that is less than the 73 which fill its table, see maxTracked.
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
	reserved bool // a place for one that is still to come, see reserve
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
	place := c.reserve(next.owner, now)
	if place == nil {
		return false
	}
	c.settle(place, next, now)
	return true
}

// reserve takes a place for a challenge of this owner that settle fills later, so that nobody else has
// it meanwhile. It returns nil if there is none, see add. The place has to be released on every way out.
func (c *challenges) reserve(owner string, now time.Time) *challenge {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = slices.DeleteFunc(c.list, func(old *challenge) bool { return !old.reserved && !now.Before(old.until) })
	own, oldest := 0, -1
	for i, old := range c.list {
		if old.owner == owner {
			if own++; oldest < 0 && !old.reserved {
				oldest = i
			}
		}
	}
	switch {
	case own < maxOwnChallenges:
		if len(c.list) >= maxChallenges {
			return nil
		}
	case oldest < 0: // somebody still waits for each of them
		return nil
	default:
		c.list = slices.Delete(c.list, oldest, oldest+1)
	}
	place := &challenge{owner: owner, reserved: true, used: true} // nothing can be taken here
	c.list = append(c.list, place)
	return place
}

// settle puts a challenge into the place that was reserved for it, so there are never more of them.
func (c *challenges) settle(place *challenge, next challenge, now time.Time) {
	next.until = now.Add(next.purpose.life())
	c.mu.Lock()
	defer c.mu.Unlock()
	*place = next
}

// release gives a place back. It does nothing if there is a challenge in it.
func (c *challenges) release(place *challenge) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if place.reserved {
		c.list = slices.DeleteFunc(c.list, func(known *challenge) bool { return known == place })
	}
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
