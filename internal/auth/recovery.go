package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"io"
	"strings"
	"unicode"
)

const (
	recoveryCount = 10
	recoveryBytes = 10 // 80 bits: too many to guess, so a plain hash is enough
)

// newRecoveryCodes returns codes like "ABCD-EFGH-IJKL-MNOP", and the hashes to
// store.
func newRecoveryCodes(random io.Reader) (codes []string, hashes [][]byte, err error) {
	for range recoveryCount {
		raw := make([]byte, recoveryBytes)
		if _, err := io.ReadFull(random, raw); err != nil {
			return nil, nil, err
		}
		code := base32.StdEncoding.EncodeToString(raw)
		hash, _ := recoveryHash(code)
		codes = append(codes, code[:4]+"-"+code[4:8]+"-"+code[8:12]+"-"+code[12:])
		hashes = append(hashes, hash)
	}
	return codes, hashes, nil
}

// normalizeCode undoes the ways people type a one-time code: lower case, and
// spaces or dashes between the groups.
func normalizeCode(typed string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, typed)
}

// recoveryHash returns the hash of a normalized recovery code, or false if the
// code does not have the form of one.
func recoveryHash(code string) ([]byte, bool) {
	if len(code) != base32.StdEncoding.EncodedLen(recoveryBytes) {
		return nil, false
	}
	hash := sha256.Sum256([]byte(code))
	return hash[:], true
}

// RecoveryCodes returns how many recovery codes the user of the session has left.
func (s *Service) RecoveryCodes(ctx context.Context, session *Session) (int, error) {
	return s.store.RecoveryCodes(ctx, session.UserID)
}
