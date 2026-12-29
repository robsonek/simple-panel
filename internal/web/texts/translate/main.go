// Command translate is for whoever translates the panel. "make language TAG=de" runs it:
//
//	go run ./internal/web/texts/translate -dir internal/web/texts -done "login backups.next" de
//
// If there is no such language, it makes the directory with a language.json to fill in. Otherwise it says what is wrong with the
// texts, which ones are missing, which have changed in English since, and how much of them is there. With -done, it notes first that
// some of them fit the present English ones, in translated.json.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/web/texts"
)

func main() {
	dir := flag.String("dir", "internal/web/texts", "the `directory` with a directory for each language")
	done := flag.String("done", "", "note that these `texts` fit the English ones: names of files, or of texts such as login.title, or all that have no note yet")
	flag.Parse()
	if flag.NArg() != 1 || flag.Arg(0) == "" {
		fmt.Fprintln(os.Stderr, "usage: make language TAG=de [DONE=\"login backups.next\"]")
		os.Exit(2)
	}
	if err := run(*dir, flag.Arg(0), *done, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(dir, tag, done string, out io.Writer) error {
	if usual := texts.UsualTag(tag); usual != tag && texts.Forms(usual) != nil {
		return fmt.Errorf("%q is not how a browser asks for this language: take TAG=%s", tag, usual)
	}
	forms := texts.Forms(tag)
	if tag == texts.English().Tag || forms == nil {
		return fmt.Errorf("%q cannot be translated to: it is English, or no tag such as de or pt-BR, or its language has no rule in internal/web/texts/plurals.go yet", tag)
	}
	if _, err := os.Stat(filepath.Join(dir, tag, "language.json")); errors.Is(err, fs.ErrNotExist) {
		return begin(dir, tag, forms, out)
	} else if err != nil {
		return err
	}
	if done != "" {
		if err := note(dir, tag, strings.Fields(done)); err != nil {
			return err
		}
	}
	l, wrong := texts.Open(os.DirFS(dir), tag)
	if l != nil {
		report(l, out)
	}
	return wrong
}

// note writes that texts of a language fit the present English ones: some of a file, whole files, or all that have no note yet. Those
// that have changed in English since have to be named, or "all" would hide them from everybody.
func note(dir, tag string, names []string) error {
	found := map[string]bool{}
	notes, err := texts.Translated(os.DirFS(dir), tag, func(key string, noted bool) bool {
		file, _, _ := strings.Cut(key, ".")
		is := false
		for _, name := range names {
			switch {
			case name == "all":
				is, found[name] = is || !noted, true
			case name == key || strings.TrimSuffix(name, ".json") == file:
				is, found[name] = true, true
			}
		}
		return is
	})
	if err != nil {
		return fmt.Errorf("nothing was noted, because this has to be right first:\n%w", err)
	}
	for _, name := range names {
		if !found[name] {
			return fmt.Errorf("nothing was noted, because %s has no text or file %q", tag, name)
		}
	}
	return os.WriteFile(filepath.Join(dir, tag, "translated.json"), notes, 0o644)
}

// begin makes the directory of a language with the only file that has to be complete.
func begin(dir, tag string, forms []string, out io.Writer) error {
	english, err := os.ReadFile(filepath.Join(dir, "en", "language.json"))
	if err != nil {
		return err
	}
	own := strings.NewReplacer(`"name": "English"`, `"name": "`+tag+`"`, `"finished": "yes"`, `"finished": "no"`).Replace(string(english))
	if err := os.MkdirAll(filepath.Join(dir, tag), 0o755); err != nil {
		return err
	}
	file := filepath.Join(dir, tag, "language.json")
	if err := os.WriteFile(file, []byte(own), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "Made %s. It has the English words: change its name, the months, the forms of a date and the rest.\n", file)
	fmt.Fprintf(out, "Then translate the other files of %s one by one, under the same names. A text with a number has the forms %s.\n",
		filepath.Join(dir, "en"), strings.Join(forms, ", "))
	fmt.Fprintln(out, "How to do that is in docs/translating.md.")
	return nil
}

// mostNamed is how many texts of a file are named.
const mostNamed = 20

func report(l *texts.Language, out io.Writer) {
	all := map[string]int{}
	for key := range l.Names() {
		file, _, _ := strings.Cut(key, ".")
		all[file]++
	}
	list := func(keys []string, one, whole string) {
		byFile := map[string][]string{}
		for _, key := range keys {
			file, name, _ := strings.Cut(key, ".")
			byFile[file] = append(byFile[file], name)
		}
		for _, file := range slices.Sorted(maps.Keys(byFile)) {
			names := byFile[file]
			if len(names) == all[file] {
				fmt.Fprintf(out, "%s.json: all %d %s\n", file, all[file], whole)
				continue
			}
			more := ""
			if len(names) > mostNamed {
				more = fmt.Sprintf(" and %d more", len(names)-mostNamed)
				names = names[:mostNamed]
			}
			fmt.Fprintf(out, "%s.json: %d of %d %s: %s%s\n", file, len(byFile[file]), all[file], one, strings.Join(names, ", "), more)
		}
	}
	list(l.Lacks(), "are missing", "are missing")
	list(l.Outdated(), "have changed in English since you translated them", "have changed in English since you translated them")
	list(l.Unnoted(), "are not noted yet", "are not noted yet")
	fmt.Fprintf(out, "%s has %d%% of the texts. The panel shows the rest in English.\n", l.Tag, l.Percent())
	if len(l.Outdated()) > 0 {
		fmt.Fprintf(out, "Compare what has changed with the English files, change it if it says something else now, and note it: make language TAG=%s DONE=\"%s\"\n", l.Tag, l.Outdated()[0])
	}
	if len(l.Unnoted()) > 0 {
		fmt.Fprintf(out, "Note what you have translated, by the names of the files: make language TAG=%s DONE=\"%s\", or DONE=all, which notes only what has no note yet.\n", l.Tag, strings.SplitN(l.Unnoted()[0], ".", 2)[0])
	}
	switch whole := l.Percent() == 100; {
	case l.Finished && !whole:
		fmt.Fprintln(out, "It says that it is finished, so a test fails until the rest is there.")
	case !l.Finished && whole:
		fmt.Fprintln(out, `Once somebody has looked at it in the panel, set "finished" in its language.json to "yes".`)
	}
}
