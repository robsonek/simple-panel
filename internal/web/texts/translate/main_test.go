package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTranslating(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	own, err := os.ReadFile("../en/language.json")
	if err != nil {
		t.Fatal(err)
	}
	write("en/language.json", string(own))
	write("en/a.json", `{"x": "One {y}", "z": {"one": "{n} file", "other": "{n} files"}}`)
	write("en/b.json", `{"x": "Two"}`)
	noting := func(tag, done, wrong string, wants ...string) {
		t.Helper()
		var out strings.Builder
		err := run(dir, tag, done, &out)
		if (err == nil) != (wrong == "") || err != nil && !strings.Contains(err.Error(), wrong) {
			t.Errorf("%s: %v, want %q", tag, err, wrong)
		}
		for _, want := range wants {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: %q, want %q", tag, out.String(), want)
			}
		}
	}
	look := func(tag, wrong string, wants ...string) { t.Helper(); noting(tag, "", wrong, wants...) }
	for _, tag := range []string{"en", "xx", "../ru", "ru/..", "de-"} {
		look(tag, "cannot be translated to")
	}
	for tag, usual := range map[string]string{"RU": "ru", "pt_BR": "pt-BR", "pt-br": "pt-BR", "zh-CN": "zh-Hans", "zh-TW": "zh-Hant", "sr": "sr-Cyrl"} {
		look(tag, "take TAG="+usual)
	}
	if err := os.Mkdir(filepath.Join(dir, "ru"), 0o755); err != nil { // that is all that an earlier run has done
		t.Fatal(err)
	}
	look("ru", "", "Made "+filepath.Join(dir, "ru", "language.json"), "the forms one, few, many, other")
	if made, err := os.ReadFile(filepath.Join(dir, "ru", "language.json")); err != nil || !strings.Contains(string(made), `"name": "ru"`) || !strings.Contains(string(made), `"finished": "no"`) {
		t.Errorf("%s, %v", made, err)
	}
	look("ru", "", "a.json: all 2 are missing", "b.json: all 1 are missing", "ru has 8")
	write("ru/a.json", `{"x": "Odin {y}"}`)
	look("ru", "", "a.json: 1 of 2 are missing: z", "a.json: 1 of 2 are not noted yet: x", `DONE="a", or DONE=all`)
	write("ru/a.json", `{"x": "Odin", "z": {"one": "{n} f"}, "w": "x"}`)
	write("ru/language.json", strings.NewReplacer(`"ltr"`, `"left"`, " UTC", "").Replace(string(own)))
	// Everything at once, and what is missing beside it.
	for _, wrong := range []string{"ru/a.json: z: it lacks the form few", `ru: a.x has [], and the English text ["{y}"]`, "language.time does not say UTC", "language.direction"} {
		look("ru", wrong, "a.json: 1 of 2 are missing: z", "b.json: all 1", "nothing shows them: a.w")
	}
	write("ru/language.json", strings.Replace(string(own), `"yes"`, `"no"`, 1))
	write("ru/a.json", `{"x": "Odin"}`)
	noting("ru", "a", "nothing was noted, because this has to be right first")
	write("ru/a.json", `{"x": "Odin {y}", "z": {"one": "{n} f", "few": "{n} f", "many": "{n} f", "other": "{n} f"}}`)
	write("ru/b.json", `{"x": "Dva"}`)
	noting("ru", "a.x c", `has no text or file "c"`)
	noting("ru", "a.x b.json", "", "a.json: 1 of 2 are not noted yet: z")
	noting("ru", "all", "", "ru has 100% of the texts.", `set "finished"`)
	write("en/b.json", `{"x": "Three"}`)
	look("ru", "", "b.json: all 1 have changed in English since", `DONE="b.x"`)
	write("ru/language.json", string(own))
	for _, done := range []string{"all", "b", "b.json a"} { // nobody has looked at it
		noting("ru", done, "", "as they are here now: 0", "b.json: all 1 have changed in English since", "a test fails until")
	}
	noting("ru", "b.x", "", "as they are here now: 1", `b.x was behind. In English it is now: "Three"`, "ru has 100%")
}
