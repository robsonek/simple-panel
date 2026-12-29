package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestTranslatingTheDocumentation(t *testing.T) {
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
	for from, to := range map[string]string{"../../../docs/*.md": "docs", "../../web/texts/en/*.json": "texts/en"} {
		files, err := filepath.Glob(from)
		if err != nil || len(files) == 0 {
			t.Fatal(files, err)
		}
		for _, file := range files {
			content, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			write(to+"/"+filepath.Base(file), string(content))
		}
	}
	run := func(tag, done, wrong string, wants ...string) string {
		t.Helper()
		var out strings.Builder
		c := command{docs: filepath.Join(dir, "docs"), texts: filepath.Join(dir, "texts"), done: done, out: &out}
		if err := c.run(tag); (err == nil) != (wrong == "") || err != nil && !strings.Contains(err.Error(), wrong) {
			t.Errorf("%s %q: %v, want %q", tag, done, err, wrong)
		}
		c.behind, c.done, c.out = true, "", &out
		out.WriteString("behind:\n")
		_ = c.run(tag) // the same error
		for _, want := range wants {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s %q: %q, want %q", tag, done, out.String(), want)
			}
		}
		return out.String()
	}
	notes := filepath.Join(dir, "docs/pl/translated.json")
	run("en", "", "cannot be translated to")
	run("../pl", "", "cannot be translated to")
	run("zh-TW", "", "take TAG=zh-Hant")
	run("pl", "", "the panel needs this language first")

	own, err := os.ReadFile("../../web/texts/en/language.json")
	if err != nil {
		t.Fatal(err)
	}
	write("texts/pl/language.json", string(own))
	run("pl", "", "", "These pages are missing: README.md, installation.md", "has 0 of ")
	run("pl", "logs", "logs.md")

	english, err := os.ReadFile(filepath.Join(dir, "docs/logs.md"))
	if err != nil {
		t.Fatal(err)
	}
	write("docs/pl/logs.md", string(english))
	run("pl", "", "", "These are not noted yet: logs.md\n", "has 1 of ", "and 0 of them fit")
	run("pl", "../logs", "logs.md")
	run("pl", "logs", "", "and 1 of them fit")
	if content, err := os.ReadFile(notes); err != nil || !strings.HasPrefix(string(content), "{\n  \"logs.md\": {\n    \"english\": \"") {
		t.Errorf("%v: %s", err, content)
	}
	run("pl", "all", "", "and 1 of them fit")

	// Notes that lack something that follows from the English page get it.
	full, err := os.ReadFile(notes)
	if err != nil {
		t.Fatal(err)
	}
	write("docs/pl/translated.json", regexp.MustCompile(`,\s*"links": "[^"]*"`).ReplaceAllString(string(full), ""))
	run("pl", "", "something is wrong", "which DONE=all repairs")
	run("pl", "all", "", "and 1 of them fit")
	if again, err := os.ReadFile(notes); err != nil || string(again) != string(full) || !strings.Contains(string(full), `"links": "`) {
		t.Errorf("%v: %s", err, again)
	}

	// What is wrong stays as it was noted.
	write("docs/logs.md", string(english)+"\n## More\n")
	if out := run("pl", "", "", "These have changed in English since you translated them: logs.md", "note it by its name", "and 0 of them fit"); !strings.Contains(out, "behind:\n") || !strings.HasSuffix(out, " logs.md\n") {
		t.Errorf("the script gets %q", out)
	}
	before, err := os.ReadFile(notes)
	if err != nil {
		t.Fatal(err)
	}
	run("pl", "all", "", "and 0 of them fit") // it is behind, so nobody has noted it by saying "all"
	run("pl", "logs.md", "nothing was noted", "pl/logs.md: it has ")
	if after, err := os.ReadFile(notes); err != nil || string(after) != string(before) {
		t.Errorf("%v: %s", err, after)
	}
	write("docs/pl/logs.md", string(english)+"\n## Więcej\n")
	// The notes from before are not written over, or a full disk would leave neither them nor the new ones.
	link := filepath.Join(dir, "before")
	if err := os.Link(notes, link); err != nil {
		t.Fatal(err)
	}
	run("pl", "logs", "", "and 1 of them fit")
	if kept, err := os.ReadFile(link); err != nil || string(kept) != string(before) {
		t.Errorf("the notes were written over: %v", err)
	}
	if after, err := os.ReadFile(notes); err != nil || string(after) == string(before) {
		t.Errorf("the notes are those from before: %v", err)
	}
	write("docs/pl/logs.md", string(english)+"\n## Więcej\n\nJedno.\n\nDrugie.\n")
	run("pl", "", "", "This can be right, but look at it once more:\n  pl/logs.md: below \"Więcej\" (\"More\"): 2 paragraphs, and in English 0")
}
