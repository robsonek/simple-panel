package ident

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEmail(t *testing.T) {
	for _, ok := range []string{"a@example.com", " first.last+tag@Example.com ", "a-b@example.com"} {
		if e, err := ParseEmail(ok); err != nil || e.String() != strings.TrimSpace(ok) {
			t.Errorf("%q: %q, %v", ok, e, err)
		}
	}
	for _, bad := range []string{"", "a", "@example.com", "a@", "a b@example.com", "a@example.com\nb", "a@b@example.com", "-a..b@example.com", `"a"@example.com`, "a@192.0.2.1", "-x@example.com", "--config=/tmp/x@example.com", strings.Repeat("a", 65) + "@example.com"} {
		if e, err := ParseEmail(bad); err == nil {
			t.Errorf("%q was accepted as %q", bad, e)
		}
	}
	var got struct{ Email Email }
	if err := json.Unmarshal([]byte(`{"Email":"a@example.com"}`), &got); err != nil || RequireSet(got) != nil {
		t.Errorf("%v", err)
	}
	if json.Unmarshal([]byte(`{"Email":"x"}`), &got) == nil {
		t.Error("JSON with a bad address was accepted")
	}
	if RequireSet(struct{ Email Email }{}) == nil {
		t.Error("it may be missing")
	}
}
