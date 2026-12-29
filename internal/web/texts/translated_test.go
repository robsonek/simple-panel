package texts

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// A translation of a text that says something else in English by now is not shown, and stops nothing.
func TestAnEnglishTextThatHasChanged(t *testing.T) {
	pages := map[string]string{
		"en": `{"a": "It deletes {what}.", "b": "Save", "c": {"one": "{n} file", "other": "{n} files"}, "d": "New"}`,
		"pl": `{"a": "To usuwa {what}.", "b": "Zapisz", "c": {"one": "{n} plik", "few": "{n} pliki", "many": "{n} plików", "other": "{n} pliku"}}`,
	}
	files := with(pages)
	look := func(what string, change func(string) string, outdated, unnoted []string, wants ...string) {
		t.Helper()
		files["en/p.json"] = &fstest.MapFile{Data: []byte(change(pages["en"]))}
		languages, err := Load(files)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		pl := languages["pl"]
		if !slices.Equal(pl.Outdated(), outdated) || !slices.Equal(pl.Unnoted(), unnoted) || !slices.Equal(pl.Lacks(), []string{"p.d"}) {
			t.Errorf("%s: outdated are %q and without a note %q, and it lacks %q", what, pl.Outdated(), pl.Unnoted(), pl.Lacks())
		}
		for i, text := range []Text{Of("p.a", "what", "x"), Of("p.b"), Of("p.c", "n", 2)} {
			if got, err := pl.HTML(text); string(got) != wants[i] || err != nil {
				t.Errorf("%s: %s, %v, want %s", what, got, err, wants[i])
			}
		}
	}
	same := func(s string) string { return s }
	replaced := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	look("nothing", same, nil, nil, "To usuwa x.", "Zapisz", "2 pliki")
	look("a sentence more", replaced("{what}.", "{what}. The backups go as well."), []string{"p.a"}, nil,
		`<span lang="en" dir="ltr">It deletes x. The backups go as well.</span>`, "Zapisz", "2 pliki")
	look("one form", replaced("{n} files", "{n} backups"), []string{"p.c"}, nil, "To usuwa x.", "Zapisz", `<span lang="en" dir="ltr">2 backups</span>`)
	// The translation does not even fit any more. That is no error of the language, which would be gone from the panel.
	look("a link more", replaced("Save", "`sudo` Save"), []string{"p.b"}, nil, "To usuwa x.", `<span lang="en" dir="ltr"><code>sudo</code> Save</span>`, "2 pliki")

	english := func(what string) string { return `<span lang="en" dir="ltr">` + what + "</span>" }
	delete(files, "pl/"+notesFile)
	look("no notes", same, nil, []string{"p.a", "p.b", "p.c"}, english("It deletes x."), english("Save"), english("2 files"))

	// Some are noted, and the others stay as they are.
	noted, err := Translated(files, "pl", func(key string, _ bool) bool { return key == "p.b" })
	if err != nil {
		t.Fatal(err)
	}
	files["pl/"+notesFile] = &fstest.MapFile{Data: noted}
	look("one is noted", same, nil, []string{"p.a", "p.c"}, english("It deletes x."), "Zapisz", english("2 files"))
	files["en/p.json"] = &fstest.MapFile{Data: []byte(strings.Replace(pages["en"], "Save", "Store", 1))}
	if noted, err = Translated(files, "pl", func(key string, _ bool) bool { return key == "p.a" }); err != nil {
		t.Fatal(err)
	}
	files["pl/"+notesFile] = &fstest.MapFile{Data: noted}
	look("another one", replaced("Save", "Store"), []string{"p.b"}, []string{"p.c"}, "To usuwa x.", english("Store"), english("2 files"))

	files["en/p.json"] = &fstest.MapFile{Data: []byte(strings.Replace(pages["en"], "{what}", "{all}", 1))}
	if _, err := Translated(files, "pl", func(string, bool) bool { return true }); err == nil || !strings.Contains(err.Error(), "pl: p.a has") {
		t.Errorf("what does not fit is noted: %v", err)
	}
	files["pl/"+notesFile] = &fstest.MapFile{Data: []byte("{")}
	if _, err := Load(files); err == nil || !strings.Contains(err.Error(), "pl/translated.json") {
		t.Errorf("notes that cannot be read: %v", err)
	}
}

// A name that English does not have any more costs this one text and not the language.
func TestATextThatIsGone(t *testing.T) {
	files := with(map[string]string{"en": `{"a": "One", "b": "Two"}`, "pl": `{"a": "Raz", "b": "Dwa"}`})
	files["en/p.json"] = &fstest.MapFile{Data: []byte(`{"a": "One", "c": "Two"}`)}
	languages, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	pl := languages["pl"]
	if !slices.Equal(pl.Gone(), []string{"p.b"}) || !slices.Equal(pl.Lacks(), []string{"p.c"}) {
		t.Errorf("gone are %q, and it lacks %q", pl.Gone(), pl.Lacks())
	}
	for text, want := range map[Text]string{Of("p.a"): "Raz", Of("p.c"): "Two"} {
		if got, err := pl.Plain(text); got != want || err != nil {
			t.Errorf("%q, %v, want %q", got, err, want)
		}
	}
	// Only its key has changed, so whoever has written its name in the documentation was right. That ends with the English words.
	if words := pl.Words(); !slices.Equal(words["p.b"], []string{"Dwa"}) || !slices.Equal(words["p.c"], []string{"Two"}) {
		t.Errorf("the words are %q", words)
	}
	other := maps.Clone(files)
	other["en/p.json"] = &fstest.MapFile{Data: []byte(`{"a": "One", "c": "Three"}`)}
	if languages, err := Load(other); err != nil || languages["pl"].Words()["p.b"] != nil {
		t.Errorf("the words of a text that is gone: %v", err)
	}
	if notes, err := Translated(files, "pl", func(string, bool) bool { return false }); err != nil || strings.Contains(string(notes), "p.b") || !strings.Contains(string(notes), "p.a") {
		t.Errorf("the notes after that: %s, %v", notes, err)
	}
}

func TestUsualTags(t *testing.T) {
	for tag, want := range map[string]string{"de": "de", "DE": "de", "pt_BR": "pt-BR", "pt-br": "pt-BR", "pt-PT": "pt-PT", "pl-test": "pl-test", "zh": "zh-Hans", "zh-CN": "zh-Hans",
		"zh-TW": "zh-Hant", "zh-hk": "zh-Hant", "zh-Hant": "zh-Hant", "sr": "sr-Cyrl", "sr-Latn": "sr-Latn", "no": "nb", "iw": "he", "in-ID": "id-ID"} {
		if got := UsualTag(tag); got != want {
			t.Errorf("%s: %s, want %s", tag, got, want)
		}
	}
	for tag, want := range map[string]string{"zh-CN": "zh-Hans", "zh-TW": "zh-Hant", "pt-br": "pt-BR", "sr": "sr-Cyrl"} {
		files := with(map[string]string{"en": `{}`})
		files[tag+"/language.json"] = &fstest.MapFile{Data: []byte(polishTexts)}
		if _, err := Load(files); err == nil || !strings.Contains(err.Error(), "the tag for this is "+want) {
			t.Errorf("a directory %s: %v", tag, err)
		}
	}
}

// Persian and other languages cannot be written without these two.
func TestSignsThatJoinLetters(t *testing.T) {
	for words, want := range map[string]string{
		"می\u200cشود": "می\u200cشود", "x\u200dy": "x\u200dy", "{what}\u200cها": "A\u200cها", "`a`\u200cها": "<code>a</code>\u200cها",
		"**می**\u200cشود": "<strong>می</strong>\u200cشود", "می\u200c**شود**": "می\u200c<strong>شود</strong>", "[می](to)\u200cشود": `<a href="/">می</a>` + "\u200cشود", "क्\u200dष": "क्\u200dष",
	} {
		text := Of("p.a")
		switch {
		case strings.Contains(words, "{what}"):
			text = Of("p.a", "what", "A")
		case strings.Contains(words, "(to)"):
			text = Of("p.a", "to", "/")
		}
		if got, err := load(t, map[string]string{"en": `{"a": "` + words + `"}`})["en"].HTML(text); string(got) != want || err != nil {
			t.Errorf("%q: %q, %v", words, got, err)
		}
	}
}
