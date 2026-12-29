package texts

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
)

// notesFile says for each text of a translation from which English one it was made, by a hash of that. When somebody changes an
// English text, a translation of it can say something else than what happens, so it is English until somebody has looked at it, and
// so is one without a note. Nobody writes this file by hand: see Translated.
const notesFile = "translated.json"

func readNotes(files fs.FS, tag string) (map[string]string, error) {
	data, err := fs.ReadFile(files, tag+"/"+notesFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	notes := map[string]string{}
	if err := json.Unmarshal(data, &notes); err != nil {
		return nil, fmt.Errorf("%s/%s: %w", tag, notesFile, err)
	}
	return notes, nil
}

// hashOf is the hash of a text as its file has it, with all forms.
func hashOf(forms map[string]string) string {
	hash := sha256.New()
	for _, category := range slices.Sorted(maps.Keys(forms)) {
		fmt.Fprintf(hash, "%q %q\n", category, forms[category])
	}
	return fmt.Sprintf("%x", hash.Sum(nil)[:6])
}

// Outdated returns the keys of the texts that are English because the English text has changed since they were translated.
func (l *Language) Outdated() []string { return l.outdated }

// Gone returns the keys of the texts that nothing shows, because English does not have them, or not any more.
func (l *Language) Gone() []string { return l.gone }

// Unnoted returns the keys of the texts that are English because nothing says from which English text they were made.
func (l *Language) Unnoted() []string { return l.unnoted }

// Translated returns what translated.json of a language has to be once the texts for which done is true fit the present English
// ones. done also gets whether a text has a note already. The note of every other text stays. The error names those that cannot be
// right as they are.
func Translated(files fs.FS, tag string, done func(key string, noted bool) bool) ([]byte, error) {
	english, err := loadEnglish(files)
	if err != nil {
		return nil, err
	}
	l, err := loadLanguage(files, tag, "")
	if err != nil {
		return nil, err
	}
	notes := map[string]string{}
	var wrong []error
	for _, key := range slices.Sorted(maps.Keys(l.entries)) {
		want := english.entries[key]
		switch {
		case isOwn(key):
		case want != nil && done(key, l.notes[key] != ""):
			if err := l.entries[key].fits(want); err != nil {
				wrong = append(wrong, fmt.Errorf("%s: %s %w", tag, key, err))
			}
			notes[key] = want.hash
		case want != nil && l.notes[key] != "":
			notes[key] = l.notes[key]
		}
	}
	if len(wrong) > 0 {
		return nil, errors.Join(wrong...)
	}
	var b bytes.Buffer
	in := json.NewEncoder(&b)
	in.SetIndent("", "  ")
	err = in.Encode(notes) // sorted by their keys
	return b.Bytes(), err
}

// isOwn reports whether a text is of language.json, which each language has for itself and is translated from nothing.
func isOwn(key string) bool { return strings.HasPrefix(key, "language.") }
