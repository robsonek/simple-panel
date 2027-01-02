package texts

import (
	"reflect"
	"slices"
	"testing"
)

// The panel has the same texts packed as the commands of the translators have them in one piece, in every language of the program.
func TestPackedTextsAreTheSame(t *testing.T) {
	t.Parallel() // it takes long with the race detector
	whole, err := program()
	if err != nil {
		t.Fatal(err)
	}
	all, err := ChoicesIn(files)
	if err != nil || len(all) != len(whole) {
		t.Fatalf("%d languages, want %d: %v", len(all), len(whole), err)
	}
	for _, choice := range all[1:] {
		is, err := choice.Ready()
		if err != nil {
			t.Fatal(err)
		}
		want := whole[choice.Tag]
		if is.packed == nil || len(is.entries) != len(own) {
			t.Errorf("%s is not packed: %d texts", choice.Tag, len(is.entries))
		}
		samePacked(t, is, want)
	}
}

func samePacked(t *testing.T, is, want *Language) {
	t.Helper()
	if keys := is.keys(); len(keys) != len(want.entries) || is.Percent() != want.Percent() || !reflect.DeepEqual(is.Names(), want.Names()) || !reflect.DeepEqual(is.Words(), want.Words()) {
		t.Errorf("%s: %d texts of %d, or other ones", is.Tag, len(keys), len(want.entries))
	}
	for key, e := range want.entries {
		got := is.entry(key)
		if got == nil || !reflect.DeepEqual(got.forms, e.forms) || !slices.Equal(got.names, e.names) || (got.plural == nil) != (e.plural == nil) || got.language.Tag != e.language.Tag {
			t.Errorf("%s: %s is %+v, want %+v", is.Tag, key, got, e)
		}
	}
	if is.entry("p.nothing") != nil {
		t.Errorf("%s has a text that is not there", is.Tag)
	}
}

// What is English in a language, for whatever reason, is English when it is packed as well.
func TestPackedTextsThatAreEnglish(t *testing.T) {
	files := with(map[string]string{
		"en": `{"a": "One", "b": "Two", "c": {"one": "{n} file", "other": "{n} files"}, "d": "Of {what}", "f": {"one": "{n} site", "other": "{n} sites"}}`,
		"pl": `{"a": "Raz", "b": "Dwa", "c": {"one": "{n} plik", "few": "{n} pliki", "many": "{n} plików", "other": "{n} pliku"}, "f": {"one": "{n} witryna", "few": "{n} witryny", "many": "{n} witryn", "other": "{n} witryny"}}`,
	})
	files["en/p.json"].Data = []byte(`{"a": "One", "b": "Two and more", "c": {"one": "{n} file", "other": "{n} files"}, "d": "Of {what}", "e": "New", "f": {"one": "{n} old site", "other": "{n} old sites"}}`)
	whole, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	all, err := ChoicesIn(files)
	if err != nil {
		t.Fatal(err)
	}
	is, err := all[1].Ready()
	if err != nil {
		t.Fatal(err)
	}
	samePacked(t, is, whole["pl"])
	if words := is.Words(); is.aside != nil || !slices.Equal(words["p.b"], []string{"Dwa"}) || len(words["p.f"]) != 4 {
		t.Errorf("translations that are not shown: %q", words)
	}
	if !slices.Equal(is.Outdated(), []string{"p.b", "p.f"}) || !slices.Equal(is.Lacks(), []string{"p.d", "p.e"}) {
		t.Errorf("outdated %q, missing %q", is.Outdated(), is.Lacks())
	}
	for text, want := range map[Text]string{Of("p.a"): "Raz", Of("p.b"): "Two and more", Of("p.c", "n", 3): "3 pliki", Of("p.f", "n", 3): "3 old sites", Of("p.f", "n", 1): "1 old site", Of("p.d", "what", []string{"x", "y"}): "Of x and y"} {
		if got, err := is.Plain(text); got != want || err != nil {
			t.Errorf("%q, %v, want %q", got, err, want)
		}
	}
}
