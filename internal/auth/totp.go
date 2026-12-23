package auth

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	totpPeriod     = 30 * time.Second
	totpDigits     = 6
	totpSecretSize = 20
)

// TOTP generates and checks the time-based one-time codes of RFC 6238: SHA-1,
// six digits, 30 seconds. Authenticator apps support no other parameters
// reliably.
type TOTP struct{ Secret []byte }

func totpStep(t time.Time) int64 { return t.Unix() / int64(totpPeriod/time.Second) }

// Code returns the code for the given time.
func (t TOTP) Code(now time.Time) string { return t.code(totpStep(now)) }

func (t TOTP) code(step int64) string {
	mac := hmac.New(sha1.New, t.Secret)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step)))
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, value%1_000_000)
}

// Verify checks a code against the current time step and its neighbours, but
// only those after lastStep, the step of the last code that was accepted. The
// caller must store the step it returns before acting on the code.
func (t TOTP) Verify(code string, now time.Time, lastStep int64) (step int64, ok bool) {
	current := totpStep(now)
	// All steps are compared, and the latest match wins: should two steps share
	// a code, it must not work again for the later one.
	for candidate := current - 1; candidate <= current+1; candidate++ {
		match := subtle.ConstantTimeCompare([]byte(t.code(candidate)), []byte(code)) == 1
		if match && candidate > lastStep {
			step, ok = candidate, true
		}
	}
	return step, ok
}

// Text returns the secret in the form that people type into an app.
func (t TOTP) Text() string {
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(t.Secret)
}

// URI returns the otpauth:// address that authenticator apps read from a QR
// code. The account may be empty.
func (t TOTP) URI(issuer, account string) string {
	// Not every app reads "+" as a space.
	escape := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	label := escape(issuer)
	if account != "" {
		label += ":" + escape(account)
	}
	return fmt.Sprintf("otpauth://totp/%s?secret=%s&issuer=%s&algorithm=SHA1&digits=%d&period=%d",
		label, t.Text(), escape(issuer), totpDigits, totpPeriod/time.Second)
}
