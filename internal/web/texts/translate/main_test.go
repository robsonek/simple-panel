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
	look := func(tag, wrong string, wants ...string) {
		t.Helper()
		var out strings.Builder
		err := run(dir, tag, &out)
		if (err == nil) != (wrong == "") || err != nil && !strings.Contains(err.Error(), wrong) {
			t.Errorf("%s: %v, want %q", tag, err, wrong)
		}
		for _, want := range wants {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: %q, want %q", tag, out.String(), want)
			}
		}
	}
	for _, tag := range []string{"en", "xx", "../ru", "ru/..", "ru_RU", "RU"} {
		look(tag, "cannot be translated to")
	}
	look("ru", "", "Made "+filepath.Join(dir, "ru", "language.json"), "the forms one, few, many, other")
	if made, err := os.ReadFile(filepath.Join(dir, "ru", "language.json")); err != nil || !strings.Contains(string(made), `"name": "ru"`) || !strings.Contains(string(made), `"finished": "no"`) {
		t.Errorf("%s, %v", made, err)
	}
	look("ru", "", "a.json: all 2 are missing", "b.json: all 1 are missing", "ru (ru) has 8")
	write("ru/a.json", `{"x": "Odin {y}"}`)
	look("ru", "", "a.json: 1 of 2 are missing: z")
	write("ru/a.json", `{"x": "Odin", "z": {"one": "{n} f"}}`)
	look("ru", "ru/a.json: z: it lacks the form few")
	write("ru/a.json", `{"x": "Odin"}`)
	look("ru", `ru: a.x has [], and the English text ["{y}"]`, "a.json: 1 of 2")
	write("ru/a.json", `{"x": "Odin {y}", "z": {"one": "{n} f", "few": "{n} f", "many": "{n} f", "other": "{n} f"}}`)
	write("ru/b.json", `{"x": "Dva"}`)
	look("ru", "", "ru (ru) has 100% of the texts.", `set "finished"`)
}
