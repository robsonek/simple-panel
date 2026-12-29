// Command translate is for whoever translates the panel. "make language TAG=de" runs it:
//
//	go run ./internal/web/texts/translate -dir internal/web/texts de
//
// If there is no such language, it makes the directory with a language.json to fill in. Otherwise it says what is wrong with the
// texts, which ones are missing, and how much of them is there.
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
	flag.Parse()
	if flag.NArg() != 1 || flag.Arg(0) == "" {
		fmt.Fprintln(os.Stderr, "usage: make language TAG=de")
		os.Exit(2)
	}
	if err := run(*dir, flag.Arg(0), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(dir, tag string, out io.Writer) error {
	forms := texts.Forms(tag)
	if tag == texts.English().Tag || forms == nil {
		return fmt.Errorf("%q cannot be translated to: it is English, or no tag such as de or pt-BR, or its language has no rule in internal/web/texts/plurals.go yet", tag)
	}
	if _, err := os.Stat(filepath.Join(dir, tag)); errors.Is(err, fs.ErrNotExist) {
		return begin(dir, tag, forms, out)
	} else if err != nil {
		return err
	}
	l, wrong := texts.Open(os.DirFS(dir), tag)
	if l == nil {
		return wrong
	}
	report(l, out)
	return wrong
}

// begin makes the directory of a language with the only file that has to be complete.
func begin(dir, tag string, forms []string, out io.Writer) error {
	english, err := os.ReadFile(filepath.Join(dir, "en", "language.json"))
	if err != nil {
		return err
	}
	own := strings.NewReplacer(`"name": "English"`, `"name": "`+tag+`"`, `"finished": "yes"`, `"finished": "no"`).Replace(string(english))
	if err := os.Mkdir(filepath.Join(dir, tag), 0o755); err != nil {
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

// mostNamed is how many missing texts of a file are named.
const mostNamed = 20

func report(l *texts.Language, out io.Writer) {
	all, lacks := map[string]int{}, map[string][]string{}
	for key := range l.Names() {
		file, _, _ := strings.Cut(key, ".")
		all[file]++
	}
	for _, key := range l.Lacks() {
		file, name, _ := strings.Cut(key, ".")
		lacks[file] = append(lacks[file], name)
	}
	for _, file := range slices.Sorted(maps.Keys(lacks)) {
		names := lacks[file]
		switch {
		case len(names) == all[file]:
			fmt.Fprintf(out, "%s.json: all %d are missing\n", file, all[file])
		case len(names) > mostNamed:
			fmt.Fprintf(out, "%s.json: %d of %d are missing: %s and %d more\n", file, len(names), all[file], strings.Join(names[:mostNamed], ", "), len(names)-mostNamed)
		default:
			fmt.Fprintf(out, "%s.json: %d of %d are missing: %s\n", file, len(names), all[file], strings.Join(names, ", "))
		}
	}
	fmt.Fprintf(out, "%s (%s) has %d%% of the texts.", l.Name, l.Tag, l.Percent())
	switch {
	case l.Finished && len(l.Lacks()) > 0:
		fmt.Fprint(out, " It says that it is finished, so a test will fail until the rest is there.")
	case !l.Finished && len(l.Lacks()) == 0:
		fmt.Fprint(out, ` Once somebody has looked at it in the panel, set "finished" in its language.json to "yes".`)
	}
	fmt.Fprintln(out)
}
