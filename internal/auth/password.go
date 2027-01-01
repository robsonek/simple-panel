package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/argon2"
)

// MinPassword is the length of the shortest password allowed, in bytes.
const MinPassword = 12

const (
	maxPassword = 1024

	// maxCode is how much somebody can type as a code, in bytes. The longest one that the panel makes has 19, and people add spaces.
	maxCode = 64

	saltSize = 16
	keySize  = 32
)

// TooLong reports whether nobody can have such a password or such a code. It is refused like a wrong one, but before the request
// waits for anything, so it is never checked nor counted.
func TooLong(password, code string) bool { return len(password) > maxPassword || len(code) > maxCode }

// ErrPasswordLength means that a new password is too short or too long.
var ErrPasswordLength = fmt.Errorf("the password must have %d to %d characters", MinPassword, maxPassword)

// argonParams are the costs of Argon2id.
type argonParams struct {
	memory  uint32 // KiB
	time    uint32
	threads uint8
}

// productionParams apply to new hashes. Every hash carries its own, so raising
// these leaves existing passwords valid.
var productionParams = argonParams{memory: 64 * 1024, time: 3, threads: 2}

// maxParams bounds what a stored hash can ask for.
var maxParams = argonParams{memory: 1024 * 1024, time: 16, threads: 16}

// hashSlots limits the computations that run at once, each of which takes
// 64 MiB. It is global because the memory of the server is.
var hashSlots = make(chan struct{}, 2)

// argon2id waits for a slot and computes a key. The only error is that of a
// context that ends while waiting.
func argon2id(ctx context.Context, p argonParams, password string, salt []byte, size int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case hashSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-hashSlots }()
	return argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, uint32(size)), nil
}

// HashPassword checks the length of a new password and returns its Argon2id
// hash in the PHC string format.
func HashPassword(password string) (string, error) {
	return hashPassword(context.Background(), rand.Reader, productionParams, password)
}

func hashPassword(ctx context.Context, random io.Reader, p argonParams, password string) (string, error) {
	if len(password) < MinPassword || len(password) > maxPassword {
		return "", ErrPasswordLength
	}
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(random, salt); err != nil {
		return "", err
	}
	key, err := argon2id(ctx, p, password, salt, keySize)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return formatHash(p, salt, key), nil
}

// VerifyPassword reports whether pw is the password that hash was made from.
// A malformed hash matches nothing.
func VerifyPassword(hash, pw string) bool {
	ok, _ := verifyPassword(context.Background(), hash, pw)
	return ok
}

// verifyPassword returns an error exactly if it did not compute a hash.
func verifyPassword(ctx context.Context, hash, password string) (bool, error) {
	if len(password) > maxPassword {
		return false, ErrPasswordLength
	}
	p, salt, key, ok := parseHash(hash)
	if !ok {
		return false, errors.New("verify password: the stored hash is malformed")
	}
	got, err := argon2id(ctx, p, password, salt, len(key))
	if err != nil {
		return false, fmt.Errorf("verify password: %w", err)
	}
	return subtle.ConstantTimeCompare(got, key) == 1, nil
}

func formatHash(p argonParams, salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.memory, p.time, p.threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

func parseHash(hash string) (p argonParams, salt, key []byte, ok bool) {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		return p, nil, nil, false
	}
	_, err1 := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads)
	salt, err2 := base64.RawStdEncoding.DecodeString(parts[4])
	key, err3 := base64.RawStdEncoding.DecodeString(parts[5])
	ok = errors.Join(err1, err2, err3) == nil &&
		p.memory > 0 && p.memory <= maxParams.memory &&
		p.time > 0 && p.time <= maxParams.time &&
		p.threads > 0 && p.threads <= maxParams.threads &&
		len(salt) > 0 && len(key) >= 16 &&
		// Everything the parsing above is lenient about, or skipped.
		formatHash(p, salt, key) == hash
	return p, salt, key, ok
}
