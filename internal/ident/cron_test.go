package ident

import (
	"strings"
	"testing"
	"time"
)

func TestParseCronExpr(t *testing.T) {
	runParse(t, ParseCronExpr, []parseCase{
		{"* * * * *", "* * * * *", true},
		{"*/5 0-23/2 1,15 1-12 0-7", "*/5 0-23/2 1,15 1-12 0-7", true},
		{"59 23 31 12 7", "59 23 31 12 7", true},
		{"  0   4 * * * ", "0 4 * * *", true},
		{"@hourly", "@hourly", true},
		{"@daily", "@daily", true},
		{"@weekly", "@weekly", true},
		{"@monthly", "@monthly", true},
		{"@reboot", "", false},
		{"@yearly", "", false},
		{"@daily *", "", false},
		{"", "", false},
		{"* * * *", "", false},
		{"* * * * * *", "", false},
		{"* * * * * root", "", false},
		{"60 * * * *", "", false},
		{"* 24 * * *", "", false},
		{"* * 0 * *", "", false},
		{"* * 32 * *", "", false},
		{"* * * 0 *", "", false},
		{"* * * 13 *", "", false},
		{"* * * * 8", "", false},
		{"5-1 * * * *", "", false},
		{"*/0 * * * *", "", false},
		{"5/10 * * * *", "", false},
		{"1, * * * *", "", false},
		{"1-2-3 * * * *", "", false},
		{"-1 * * * *", "", false},
		{"001 * * * *", "", false},
		{"% * * * *", "", false},
		{"* * * * *\n* * * * * root id", "", false},
		{"*\t* * * *", "", false},
		{"* * * * *\x00", "", false},
		{"*\u00a0* * * *", "", false},
		{"* * * * *" + strings.Repeat(" ", 247), "* * * * *", true},
		{"* * * * *" + strings.Repeat(" ", 248), "", false},
		{strings.Repeat("1,", 500_000) + "1 * * * *", "", false},
	})
}

func TestCheckCronCommand(t *testing.T) {
	for _, ok := range []string{"true", `date +%Y >> "a b"; echo $(id -u) '%'`, "php current/artisan schedule:run", "echo żółw", strings.Repeat("x", MaxCronCommand)} {
		if err := CheckCronCommand(ok); err != nil {
			t.Errorf("%.40q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "   ", "a\nb", "a\r", "a\tb", "a\x00", "a\x1b[2J", "a\u0085b", "a\xff", strings.Repeat("x", MaxCronCommand+1)} {
		if err := CheckCronCommand(bad); err == nil {
			t.Errorf("%.40q was accepted", bad)
		}
	}
}

func TestCronNext(t *testing.T) {
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	// A Wednesday.
	now := time.Date(2026, 12, 23, 10, 7, 30, 0, warsaw)
	at := func(year int, month time.Month, day, hour, minute int) time.Time {
		return time.Date(year, month, day, hour, minute, 0, 0, warsaw)
	}
	for expr, want := range map[string]time.Time{
		"* * * * *":      at(2026, 12, 23, 10, 8),
		"*/5 * * * *":    at(2026, 12, 23, 10, 10),
		"7 * * * *":      at(2026, 12, 23, 11, 7),
		"@hourly":        at(2026, 12, 23, 11, 0),
		"@daily":         at(2026, 12, 24, 0, 0),
		"@weekly":        at(2026, 12, 27, 0, 0), // Sunday
		"@monthly":       at(2027, 1, 1, 0, 0),
		"30 2 * * *":     at(2026, 12, 24, 2, 30),
		"0 12 * * 1-5":   at(2026, 12, 23, 12, 0),
		"0 0 * * 7":      at(2026, 12, 27, 0, 0),
		"0 0 29 2 *":     at(2028, 2, 29, 0, 0),
		"0 0 1 * 1":      at(2026, 12, 28, 0, 0), // either day, as cron does it
		"0 0 */2 * 1":    at(2027, 1, 11, 0, 0),  // both, because one begins with *
		"5,35 8-9 * * *": at(2026, 12, 24, 8, 5),
	} {
		c, err := ParseCronExpr(expr)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := c.Next(now); !ok || !got.Equal(want) {
			t.Errorf("%s: %v %v, want %v", expr, got, ok, want)
		}
	}
	never, _ := ParseCronExpr("0 0 30 2 *")
	if got, ok := never.Next(now); ok {
		t.Errorf("February 30: %v", got)
	}
}
