package ident

import (
	"strings"
	"testing"
)

func TestParseDBName(t *testing.T) {
	max48 := strings.Repeat("a", MaxDBName)
	runParse(t, ParseDBName, []parseCase{
		{"a", "a", true},
		{"wp_site2", "wp_site2", true},
		{max48, max48, true},
		{max48 + "a", "", false},
		{"", "", false},
		{"1abc", "", false},
		{"_abc", "", false},
		{"Abc", "", false},
		{"a-b", "", false},
		{"a`b", "", false},
		{"a b", "", false},
		{"a;drop", "", false},
		{"abc\n", "", false},
		{"żółw", "", false},
		{"mysql", "", false},
		{"sys", "", false},
		{"information_schema", "", false},
		{"performance_schema", "", false},
		{"root", "", false},
		{"public", "", false},
		{"mariadb", "", false},
		{"debian_sys_maint", "", false},
		{"rooted", "rooted", true},
	})
}
