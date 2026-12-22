package auth

import (
	"net/url"
	"testing"
	"time"
)

var rfcTOTP = TOTP{Secret: []byte("12345678901234567890")}

// RFC 6238, appendix B, SHA-1. The RFC prints eight digits; six are the last six.
func TestTOTPVectors(t *testing.T) {
	for unix, want := range map[int64]string{
		59:          "287082",
		1111111109:  "081804",
		1111111111:  "050471",
		1234567890:  "005924",
		2000000000:  "279037",
		20000000000: "353130",
	} {
		now := time.Unix(unix, 0)
		if got := rfcTOTP.Code(now); got != want {
			t.Errorf("%d: code %s, want %s", unix, got, want)
		}
		if step, ok := rfcTOTP.Verify(want, now, 0); !ok || step != unix/30 {
			t.Errorf("%d: Verify gives %d, %v", unix, step, ok)
		}
	}
}

func TestTOTPToleratesOneStep(t *testing.T) {
	now := time.Unix(1234567890, 0)
	for offset, want := range map[int]bool{-2: false, -1: true, 0: true, 1: true, 2: false} {
		at := now.Add(time.Duration(offset) * totpPeriod)
		step, ok := rfcTOTP.Verify(rfcTOTP.Code(at), now, 0)
		if ok != want || ok && step != at.Unix()/30 {
			t.Errorf("offset %d: step %d, %v", offset, step, ok)
		}
	}
}

func TestTOTPRejectsUsedSteps(t *testing.T) {
	now := time.Unix(1234567890, 0)
	code := rfcTOTP.Code(now)
	step, ok := rfcTOTP.Verify(code, now, 0)
	if !ok {
		t.Fatal("a fresh code does not match")
	}
	if _, ok := rfcTOTP.Verify(code, now, step); ok {
		t.Error("the same code matches twice")
	}
	if _, ok := rfcTOTP.Verify(rfcTOTP.Code(now.Add(-totpPeriod)), now, step); ok {
		t.Error("an older code matches after a newer one")
	}
	if _, ok := rfcTOTP.Verify(rfcTOTP.Code(now.Add(totpPeriod)), now, step); !ok {
		t.Error("the next code does not match")
	}
}

func TestTOTPRejectsMalformedCodes(t *testing.T) {
	now := time.Unix(59, 0)
	for _, code := range []string{"", "28708", "2870820", "94287082", " 287082", "28708a", "+87082", "２87082"} {
		if _, ok := rfcTOTP.Verify(code, now, 0); ok {
			t.Errorf("%q matches", code)
		}
	}
}

func TestTOTPURI(t *testing.T) {
	const secret = "secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&issuer="
	const rest = "&algorithm=SHA1&digits=6&period=30"
	for _, test := range []struct{ issuer, account, want string }{
		{"simple-panel", "admin", "otpauth://totp/simple-panel:admin?" + secret + "simple-panel" + rest},
		{"simple-panel", "", "otpauth://totp/simple-panel?" + secret + "simple-panel" + rest},
		{"My panel: [::1]", "a@b", "otpauth://totp/My%20panel%3A%20%5B%3A%3A1%5D:a%40b?" + secret + "My%20panel%3A%20%5B%3A%3A1%5D" + rest},
	} {
		got := rfcTOTP.URI(test.issuer, test.account)
		if got != test.want {
			t.Errorf("got  %s\nwant %s", got, test.want)
		}
		if u, err := url.Parse(got); err != nil || u.Query().Get("issuer") != test.issuer {
			t.Errorf("%s does not parse back: %v", got, err)
		}
	}
}
