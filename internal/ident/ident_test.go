package ident

import (
	"encoding/json"
	"strings"
	"testing"
)

type parseCase struct {
	in   string
	want string
	ok   bool
}

// runParse checks ParseX and String against a table, and that every accepted
// value survives a JSON round trip unchanged.
func runParse[T interface {
	comparable
	String() string
}](t *testing.T, parse func(string) (T, error), cases []parseCase) {
	t.Helper()
	for _, c := range cases {
		got, err := parse(c.in)
		if (err == nil) != c.ok {
			t.Errorf("parse(%q): error = %v, want ok = %v", c.in, err, c.ok)
			continue
		}
		var zero T
		if !c.ok {
			if got != zero {
				t.Errorf("parse(%q): got non-zero value %q with an error", c.in, got)
			}
			continue
		}
		if got.String() != c.want {
			t.Errorf("parse(%q) = %q, want %q", c.in, got, c.want)
		}
		data, err := json.Marshal(got)
		if err != nil {
			t.Errorf("marshal %q: %v", c.in, err)
			continue
		}
		var back T
		if err := json.Unmarshal(data, &back); err != nil || back != got {
			t.Errorf("round trip of %q: got %q, error %v", c.in, back, err)
		}
	}
}

func checkRejectsJSON[T comparable](t *testing.T, inputs ...string) {
	t.Helper()
	for _, in := range inputs {
		var v, zero T
		if err := json.Unmarshal([]byte(in), &v); err == nil || v != zero {
			t.Errorf("%T: unmarshal %s: error = %v, value = %v, want rejection", v, in, err, v)
		}
	}
}

func checkZero[T interface {
	comparable
	String() string
}](t *testing.T) {
	t.Helper()
	var v T
	if v.String() != "" {
		t.Errorf("%T: zero String() = %q, want empty", v, v.String())
	}
	if data, err := json.Marshal(v); err == nil {
		t.Errorf("%T: zero value marshalled to %s, want error", v, data)
	}
}

func TestZeroValues(t *testing.T) {
	checkZero[Domain](t)
	checkZero[SiteUser](t)
	checkZero[DBName](t)
	checkZero[PHPVersion](t)
	checkZero[PHPExtension](t)
	checkZero[RedisName](t)
	checkZero[ProgramName](t)
	checkZero[Email](t)
	checkZero[Port](t)
	checkZero[CronExpr](t)
	checkZero[ProxyTarget](t)
	checkZero[SSHKey](t)

	data, err := json.Marshal(PublicDir{})
	if err != nil || string(data) != `""` || (PublicDir{}).String() != "" {
		t.Errorf("zero PublicDir: %s, %v", data, err)
	}
}

func TestJSONRejectsNullAndWrongTypes(t *testing.T) {
	bad := []string{`null`, `1`, `true`, `{}`, `[]`}
	checkRejectsJSON[Domain](t, bad...)
	checkRejectsJSON[SiteUser](t, bad...)
	checkRejectsJSON[DBName](t, bad...)
	checkRejectsJSON[PHPVersion](t, bad...)
	checkRejectsJSON[PHPExtension](t, bad...)
	checkRejectsJSON[RedisName](t, bad...)
	checkRejectsJSON[ProgramName](t, bad...)
	checkRejectsJSON[Email](t, bad...)
	checkRejectsJSON[Port](t, bad...)
	checkRejectsJSON[CronExpr](t, bad...)
	checkRejectsJSON[PublicDir](t, bad...)
	checkRejectsJSON[ProxyTarget](t, bad...)
	checkRejectsJSON[SSHKey](t, bad...)
}

func TestErrorsAreShortAndQuoted(t *testing.T) {
	long := "bad\n" + strings.Repeat("ż", 5000)
	errs := map[string]error{}
	_, errs["domain"] = ParseDomain(long)
	_, errs["siteuser"] = ParseSiteUser(long)
	_, errs["dbname"] = ParseDBName(long)
	_, errs["php"] = ParsePHPVersion(long)
	_, errs["extension"] = ParsePHPExtension(long)
	_, errs["redis"] = ParseRedisName(long)
	_, errs["program"] = ParseProgramName(long)
	_, errs["email"] = ParseEmail(long)
	_, errs["port"] = ParsePort(long)
	_, errs["cron"] = ParseCronExpr(long)
	_, errs["publicdir"] = ParsePublicDir(long)
	_, errs["proxy"] = ParseProxyTarget(long)
	_, errs["sshkey"] = ParseSSHKey(long)
	for name, err := range errs {
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		msg := err.Error()
		if len(msg) > 250 || strings.Contains(msg, "\n") || !strings.Contains(msg, `"bad\n`) {
			t.Errorf("%s: unsuitable message (%d bytes): %s", name, len(msg), msg)
		}
	}
}
