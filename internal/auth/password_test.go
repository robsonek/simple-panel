package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
)

func TestHashPasswordUsesTheProductionParameters(t *testing.T) {
	hash, err := HashPassword(goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Errorf("hash %s", hash)
	}
	if !VerifyPassword(hash, goodPassword) || VerifyPassword(hash, goodPassword+"x") {
		t.Error("the hash does not tell the password from another one")
	}
	// The service hashes with the same parameters, for unknown accounts too.
	if s := New(nil, nil, rand.Reader); s.params != productionParams || !strings.HasPrefix(s.dummy.PasswordHash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Errorf("service parameters %+v, dummy %s", s.params, s.dummy.PasswordHash)
	}
}

func hashCheaply(t *testing.T, password string) string {
	t.Helper()
	hash, err := hashPassword(t.Context(), rand.Reader, cheap, password)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func TestPasswordHashesAreSalted(t *testing.T) {
	if hashCheaply(t, goodPassword) == hashCheaply(t, goodPassword) { //nolint:staticcheck // each has its own salt
		t.Error("equal passwords have equal hashes")
	}
}

func TestPasswordLength(t *testing.T) {
	for length, want := range map[int]error{0: ErrPasswordLength, 11: ErrPasswordLength, 12: nil, 1024: nil, 1025: ErrPasswordLength} {
		password := strings.Repeat("p", length)
		if _, err := hashPassword(t.Context(), rand.Reader, cheap, password); !errors.Is(err, want) {
			t.Errorf("%d bytes: got %v, want %v", length, err, want)
		}
	}
	if _, err := HashPassword("short"); !errors.Is(err, ErrPasswordLength) {
		t.Errorf("HashPassword: %v", err)
	}
}

// The vector comes from the reference implementation.
func TestVerifyPasswordReadsParametersFromTheHash(t *testing.T) {
	const reference = "$argon2id$v=19$m=64,t=1,p=1$c29tZXNhbHQ$ZVrRXqxlLcWfcXCnMyv0m4Rpvh/bnCi7"
	if !VerifyPassword(reference, "password") {
		t.Error("the reference hash does not match")
	}
	if VerifyPassword(reference, "Password") {
		t.Error("another password matches the reference hash")
	}
}

func TestVerifyPasswordRejectsMalformedHashes(t *testing.T) {
	good := hashCheaply(t, goodPassword)
	if !VerifyPassword(good, goodPassword) {
		t.Fatal("the unmodified hash does not match")
	}
	for name, hash := range map[string]string{
		"empty":           "",
		"other algorithm": strings.Replace(good, "argon2id", "argon2i", 1),
		"other version":   strings.Replace(good, "v=19", "v=16", 1),
		"no memory":       strings.Replace(good, "m=8", "m=0", 1),
		"huge memory":     strings.Replace(good, "m=8", "m=4294967295", 1),
		"no iterations":   strings.Replace(good, "t=1", "t=0", 1),
		"many iterations": strings.Replace(good, "t=1", "t=4294967295", 1),
		"no threads":      strings.Replace(good, "p=1", "p=0", 1),
		"extra parameter": strings.Replace(good, "p=1", "p=1,x=1", 1),
		"trailing data":   good + "$",
		"no key":          good[:strings.LastIndex(good, "$")+1],
		"padded key":      good + "=",
	} {
		if VerifyPassword(hash, goodPassword) {
			t.Errorf("%s: %q matches", name, hash)
		}
	}
}

func TestHashingWaitsForASlotAndHonoursTheContext(t *testing.T) {
	hash := hashCheaply(t, goodPassword)
	release := occupyHashSlots(t)
	if _, err := hashPassword(impatient(t), rand.Reader, cheap, goodPassword); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("hash: %v", err)
	}
	if _, err := verifyPassword(impatient(t), hash, goodPassword); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("verify: %v", err)
	}
	release()
	if ok, err := verifyPassword(t.Context(), hash, goodPassword); !ok || err != nil {
		t.Errorf("after the slots are free: %v, %v", ok, err)
	}
	if len(hashSlots) != 0 {
		t.Errorf("%d slots leaked", len(hashSlots))
	}
}
