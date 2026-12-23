package ident

import "testing"

func TestParsePort(t *testing.T) {
	runParse(t, ParsePort, []parseCase{
		{"1", "1", true},
		{"22", "22", true},
		{"65535", "65535", true},
		{"0", "", false},
		{"65536", "", false},
		{"-1", "", false},
		{"+80", "", false},
		{"080", "", false},
		{"0x50", "", false},
		{"8 0", "", false},
		{" 80", "", false},
		{"80\n", "", false},
		{"80-90", "", false},
		{"", "", false},
	})
}
