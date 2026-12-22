package auth

import (
	"crypto/rand"
	"regexp"
	"strings"
	"testing"
)

func TestRecoveryCodes(t *testing.T) {
	codes, hashes, err := newRecoveryCodes(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != 10 || len(hashes) != 10 {
		t.Fatalf("%d codes, %d hashes", len(codes), len(hashes))
	}
	// 16 characters of 5 bits are 80 bits.
	format := regexp.MustCompile(`^([A-Z2-7]{4}-){3}[A-Z2-7]{4}$`)
	seen := map[string]bool{}
	for i, code := range codes {
		if !format.MatchString(code) || seen[code] {
			t.Errorf("code %q", code)
		}
		seen[code] = true
		for _, typed := range []string{
			code, strings.ToLower(code), strings.ReplaceAll(code, "-", ""), " " + strings.ReplaceAll(code, "-", " - ") + "\t",
		} {
			hash, ok := recoveryHash(normalizeCode(typed))
			if !ok || string(hash) != string(hashes[i]) {
				t.Errorf("%q is not accepted as %q", typed, code)
			}
		}
	}
	for _, code := range []string{"", "123456", codes[0][:18], codes[0] + "A"} {
		if _, ok := recoveryHash(normalizeCode(code)); ok {
			t.Errorf("%q has the form of a recovery code", code)
		}
	}
}
