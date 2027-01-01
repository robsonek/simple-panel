package status

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// Plain and Line go around free text that a site or a place for backups has chosen
// before it reaches the terminal of root, a mail or the audit log. Nothing that a
// terminal obeys or that turns text around may survive them: no escape sequence, no
// control character, no direction mark, and no invalid byte. Line additionally puts
// everything on one line. A harmless multi-line message keeps its newlines in Plain.
func TestPlainNeutralisesTerminalTricks(t *testing.T) {
	dangerous := map[string]string{
		"clear screen":     "a\x1b[2Jb",
		"set title (OSC)":  "a\x1b]0;owned\x07b",
		"OSC ST":           "a\x1b]0;owned\x1b\\b",
		"colour":           "a\x1b[31mred\x1b[0mb",
		"BEL":              "a\x07b",
		"backspace":        "abc\x08\x08\x08xyz",
		"carriage return":  "visible line\rhidden overwrite",
		"NUL":              "a\x00b",
		"DEL":              "a\x7fb",
		"C1 CSI (0x9b)":    "a\u009b2Jb",
		"C1 NEL (0x85)":    "a\u0085b",
		"RLO U+202E":       "good\u202e)pmth(dab",
		"LRO U+202D":       "a\u202db",
		"RLI/PDI isolate":  "a\u2066evil\u2069b",
		"RLM U+200F":       "a\u200fb",
		"LRM U+200E":       "a\u200eb",
		"ZWSP U+200B":      "ev\u200bil",
		"BOM U+FEFF":       "\ufeffevil",
		"line sep U+2028":  "a\u2028b",
		"para sep U+2029":  "a\u2029b",
		"interlinear FFF9": "a\ufff9b\ufffbc",
		"invalid utf8":     "a\xffb",
		"tab":              "a\tb",
	}
	banned := func(r rune) bool {
		return r != '\n' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp))
	}
	for name, in := range dangerous {
		got := Plain(in)
		for _, r := range got {
			if banned(r) {
				t.Errorf("%s: Plain kept U+%04X in %q", name, r, got)
			}
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: Plain left invalid UTF-8: %q", name, got)
		}
		if strings.ContainsRune(got, 0xff) {
			t.Errorf("%s: Plain kept a raw 0xff byte: %q", name, got)
		}
		if strings.ContainsRune(got, 0x1b) {
			t.Errorf("%s: an ESC survived Plain, so a sequence can start", name)
		}
		// Line collapses every run of spaces and newlines, and keeps no structure.
		line := Line(in)
		if strings.ContainsAny(line, "\n\r\t") || strings.Contains(line, "  ") {
			t.Errorf("%s: Line kept whitespace structure: %q", name, line)
		}
		for _, r := range line {
			if banned(r) || r == '\n' {
				t.Errorf("%s: Line kept U+%04X in %q", name, r, line)
			}
		}
	}
	// A legitimate multi-line message keeps its newlines in Plain (an error says below
	// the reason what helps), while its letters are untouched.
	multi := "The repository is away.\nTry: sudo simple-panel backup run"
	if Plain(multi) != multi {
		t.Errorf("Plain changed a harmless multi-line message: %q", Plain(multi))
	}
}
