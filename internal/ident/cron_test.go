package ident

import (
	"strings"
	"testing"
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
