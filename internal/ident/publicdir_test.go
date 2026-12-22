package ident

import (
	"strings"
	"testing"
)

func TestParsePublicDir(t *testing.T) {
	runParse(t, ParsePublicDir, []parseCase{
		{"", "", true},
		{"public", "public", true},
		{"current/public", "current/public", true},
		{"web_root-2/.output", "web_root-2/.output", true},
		{"/etc", "", false},
		{"..", "", false},
		{"../etc", "", false},
		{"public/../..", "", false},
		{"./public", "", false},
		{"public/", "", false},
		{"a//b", "", false},
		{"~", "", false},
		{"~root/x", "", false},
		{"my site", "", false},
		{"public\n", "", false},
		{"public;", "", false},
		{"a{b}", "", false},
		{"$document_root", "", false},
		{`a"b`, "", false},
		{`a\b`, "", false},
		{"a#b", "", false},
		{strings.Repeat("a", 256), "", false},
	})
}
