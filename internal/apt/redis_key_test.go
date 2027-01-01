package apt

import (
	"strings"
	"testing"
)

// leakedRedisKey signed packages.redis.io until December 2026 and was exposed in a
// break-in (see redis.go). It must never sign the repository that this server trusts
// again: a mirror or a changed repository that still presents the old, leaked key is
// "a repository that is not ours". The panel pins a fingerprint, so the leaked one is
// refused and nothing of such a repository is installed or left behind.
const leakedRedisKey = "54318FA4052D1E61A6B6F7BB5F4349D6BF53AA0C"

func TestRedisLeakedKeyIsNeverPinned(t *testing.T) {
	for _, fpr := range Redis.Fingerprints {
		if fpr == leakedRedisKey {
			t.Fatalf("the leaked Redis key %s is pinned again", leakedRedisKey)
		}
	}
	for name, keys := range map[string][]string{
		"the leaked key alone":   {leakedRedisKey},
		"beside the good key":    {leakedRedisKey, Redis.Fingerprints[0]},
		"the good key alone":     {Redis.Fingerprints[0]},
		"the good key, then bad": {Redis.Fingerprints[0], leakedRedisKey},
	} {
		want := name == "the good key alone"
		if got := onlyPinned(keys, Redis); got != want {
			t.Errorf("onlyPinned(%s) = %v, want %v", name, got, want)
		}
	}
}

// A Redis repository that presents only the leaked key is refused clearly, and nothing
// of it is installed or written.
func TestRedisLeakedKeyIsRefused(t *testing.T) {
	s := newSystem(t)
	s.downloads[Redis.KeyURL] = "KEYS " + leakedRedisKey
	err := EnsureRepo(t.Context(), s.fake, Redis, nil)
	if err == nil || !strings.Contains(err.Error(), leakedRedisKey) {
		t.Fatalf("a Redis repo with the leaked key was not clearly refused: %v", err)
	}
	if read(t, source(Redis)) != "" || read(t, keyring(Redis)) != "" || len(s.calls(aptGet)) != 0 {
		t.Error("something of the rejected Redis repo was installed")
	}
}

// If the leaked key is in the downloaded key file beside the good one, only the good one
// reaches the keyring.
func TestRedisKeepsOnlyThePinnedKey(t *testing.T) {
	s := newSystem(t)
	s.downloads[Redis.KeyURL] = "KEYS " + leakedRedisKey + " " + Redis.Fingerprints[0]
	if err := EnsureRepo(t.Context(), s.fake, Redis, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, keyring(Redis)); got != "KEYS "+Redis.Fingerprints[0] {
		t.Errorf("keyring = %q, want only the pinned key", got)
	}
}
