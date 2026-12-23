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
		{"-rf", "", false},
		{"a/-x", "", false},
		{"a-/x-y", "a-/x-y", true},
		{"a..b", "", false},
		{"...", "", false},
		{"public/a..", "", false},
		{".git", "", false},
		{"public/.git", "", false},
		{".ssh/keys", "", false},
		{".sp", "", false}, // of the panel
		{".sp/sessions", "", false},
		{".spa", ".spa", true},
		{".github", ".github", true},
		{".output", ".output", true},
	})
}
