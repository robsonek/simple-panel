package scripts

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// SimplePanel is the name of the product, wherever a person reads it. simple-panel is what a computer knows it by: the command, the
// package, units, users, paths, addresses. Whoever writes a sentence takes the first one, and this finds the other.
const technicalName = "simple-panel"

// staysTechnical has what looks like the name of the product and is none, or must not change, with the reason.
var staysTechnical = map[string]string{
	"Managed by simple-panel":              "the first line of files whose hash the agent knows: with other words it would write all files of all sites again, and start what reads them",
	"# As of the version of simple-panel.": "in such a file as well",
	"simple-panel rule":                    "the comment by which the agent knows its rules of ufw",
	"simple-panel recovery key ":           "goes into a hash",
	"simple-panel server ":                 "goes into a hash",
	"simple-panel test mail ":              "a certificate of the tests",
	"usage: simple-panel ":                 "the command",
	"journalctl -u simple-panel":           "a unit",
	"example.com:simple-panel":             "a directory",
	"\"make docs\" of simple-panel":        "the repository",
	"package of simple-panel":              "the package of Debian, in a message of the script that builds the repository",
	"package simple-panel":                 "the package of Debian",
	"Package: simple-panel":                "the package of Debian",
	"name: simple-panel":                   "the package of Debian",
	"$name != simple-panel":                "the package of Debian",
	"--no-remove simple-panel":             "the package of Debian",
	"command simple-panel":                 "the command",
	"user simple-panel":                    "the system user",
	"userdel simple-panel":                 "the system user",
	"passwd simple-panel":                  "the system user",
	"u simple-panel -":                     "the system user",
	"0700 simple-panel simple-panel -":     "the system user",
	"group simple-panel":                   "the group",
	"groupdel simple-panel":                "the group",
}

// technicalLiterals are the files with "simple-panel" alone as a text of the program, and what it is there.
var technicalLiterals = map[string]string{
	"cmd/simple-panel/program.go": "the command",
	"cmd/simple-panel/ownsite.go": "the command",
	"internal/agent/backup.go":    "the host in the repositories of the backups",
	"internal/api/api.go":         "the system user",
	"internal/apt/automatic.go":   "the origin of the repository, which apt compares",
}

var ownCommands = regexp.MustCompile(`(?m)(?:usage: | {3,})simple-panel ([a-z%][a-z-]*)`)

// nameFinder finds the technical name in texts where it is the name of the product.
type nameFinder struct {
	behind *regexp.Regexp // what follows it where it is technical
	used   map[string]bool
}

func newNameFinder(t *testing.T) *nameFinder {
	t.Helper()
	commands := []string{"commands?", "hook", "notify-send", "restore"}
	paths, err := filepath.Glob("../cmd/simple-panel/*.go")
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	for _, path := range paths {
		for _, m := range ownCommands.FindAllStringSubmatch(read(t, path), -1) {
			if m[1][0] != '%' {
				commands = append(commands, m[1])
			}
		}
	}
	slices.Sort(commands)
	if commands = slices.Compact(commands); len(commands) < 20 {
		t.Fatalf("only these commands are known: %q", commands)
	}
	return &nameFinder{regexp.MustCompile(`^(?:[\w/@$=%:*\\\[-]|\.\w| %| (?:` + strings.Join(commands, "|") + `)\b| "\+)`), map[string]bool{}}
}

// in returns the places of a text in which the product has its technical name, with what stands around them.
func (f *nameFinder) in(text string) (found []string) {
	for fragment := range staysTechnical {
		if strings.Contains(text, fragment) {
			f.used[fragment] = true
			text = strings.ReplaceAll(text, fragment, "")
		}
	}
	for at := 0; ; {
		i := strings.Index(text[at:], technicalName)
		if i < 0 {
			return found
		}
		begin, end := at+i, at+i+len(technicalName)
		at = end
		if before := regexp.MustCompile(`[\w/.@$=%-]$`).MatchString(text[:begin]); before || f.behind.MatchString(text[end:]) {
			continue
		}
		found = append(found, strings.ToValidUTF8(text[max(0, begin-40):min(len(text), end+40)], ""))
	}
}

func TestTheProductHasItsNameWhereverAPersonReadsIt(t *testing.T) {
	f := newNameFinder(t)
	look := func(path, text string) {
		t.Helper()
		for _, where := range f.in(text) {
			t.Errorf("%s has %s where a person reads the name of the product, which is SimplePanel: %q", strings.TrimPrefix(path, "../"), technicalName, where)
		}
	}
	checked := 0
	for _, path := range tracked(t) {
		content := func() string { checked++; return read(t, path) }
		switch name := strings.TrimPrefix(path, "../"); {
		case strings.HasPrefix(name, "test/") || strings.HasSuffix(name, "_test.go") || strings.Contains(name, "/testdata/") || strings.Contains(name, "/vendor/"):
		case strings.HasSuffix(name, ".md") && name != "AGENTS.md": // which explains both names
			look(path, prose(content()))
		case name == "internal/web/texts/notes.json" || strings.HasPrefix(name, "internal/web/texts/") && strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, "/translated.json"):
			var page map[string]any
			if err := json.Unmarshal([]byte(content()), &page); err != nil {
				t.Fatal(path, err)
			}
			for key, text := range page {
				words, err := json.Marshal(text)
				if err != nil {
					t.Fatal(err)
				}
				look(path+" "+key, code.ReplaceAllString(string(words), ""))
			}
		case strings.HasSuffix(name, ".html"):
			look(path, tags.ReplaceAllString(content(), " "))
		case strings.HasSuffix(name, ".go"):
			for _, literal := range literals(t, path) {
				if strings.TrimSpace(literal) == technicalName {
					if technicalLiterals[name] == "" {
						t.Errorf("%s has the text %q: is it the name of the product? If not, it belongs into technicalLiterals", name, literal)
					}
					continue
				}
				look(path, literal)
			}
		case strings.HasPrefix(name, ".github/ISSUE_TEMPLATE/"):
			look(path, prose(content()))
		case name == "install.sh" || strings.HasPrefix(name, "scripts/") && strings.HasSuffix(name, ".sh") || strings.HasPrefix(name, "packaging/") && !strings.HasSuffix(name, ".asc"):
			for line := range strings.Lines(content()) {
				if shown.MatchString(line) {
					t.Errorf("%s has the technical name in what systemd and browsers show: %s", name, strings.TrimSpace(line))
				} else if !strings.HasPrefix(strings.TrimSpace(line), "#") && !strings.HasPrefix(line, "//") {
					look(path, line)
				}
			}
		case strings.HasPrefix(name, "internal/agent/templates/"):
			for line := range strings.Lines(content()) {
				if shown.MatchString(line) {
					t.Errorf("%s has the technical name in what systemd and browsers show: %s", name, strings.TrimSpace(line))
				}
			}
		}
	}
	if checked < 300 {
		t.Errorf("only %d files were looked at", checked)
	}
	for fragment := range staysTechnical {
		if !f.used[fragment] {
			t.Errorf("nothing says %q any more: take it off the list", fragment)
		}
	}
	for name := range technicalLiterals {
		if !slices.ContainsFunc(literals(t, "../"+name), func(text string) bool { return strings.TrimSpace(text) == technicalName }) {
			t.Errorf("%s does not have the text %q any more: take it off the list", name, technicalName)
		}
	}
}

func TestTheNameIsFound(t *testing.T) {
	f := newNameFinder(t)
	for text, want := range map[string]int{
		"This is about simple-panel 0.7.0.": 1, "simple-panel, a panel": 1, "End of simple-panel.": 1, "\"simple-panel\"": 1, "simple-panel on x and simple-panel": 2,
		"sudo simple-panel setup": 0, "/etc/simple-panel is": 0, "simple-panel.service": 0, "simple-panel-agent": 0, "simple-panel: warning": 0,
		"https://robsonek.github.io/simple-panel/": 0, "# Managed by simple-panel; changes": 0, "the user simple-panel was": 0, "SimplePanel": 0, "": 0,
	} {
		if got := f.in(text); len(got) != want {
			t.Errorf("%q: found %q, want %d", text, got, want)
		}
	}
	for text, want := range map[string]int{
		"# simple-panel": 1, "Run `sudo simple-panel` now": 0, "[simple-panel](https://x/simple-panel/)": 1, "```sh\nsimple-panel\n```\nsimple-panel": 1, "- x\n\n   ```\n   simple-panel\n   ```": 0,
	} {
		if got := f.in(prose(text)); len(got) != want {
			t.Errorf("%q: found %q, want %d", text, got, want)
		}
	}
	if got := f.in(tags.ReplaceAllString(`<title>x · simple-panel</title><code>simple-panel</code><pre class="a">simple-panel</pre><a href="simple-panel">y</a>`, " ")); len(got) != 1 {
		t.Errorf("in HTML: %q", got)
	}
}

var (
	fences = regexp.MustCompile("(?ms)^ *```.*?^ *```")
	code   = regexp.MustCompile("`[^`\n]*`")
	links  = regexp.MustCompile(`\]\([^)\n]*\)|https?://\S+`)
	// shown are the description of a unit, and what a browser says when it asks for the password in front of the panel, which
	// stands in quotation marks in the settings of nginx.
	shown = regexp.MustCompile(`^\s*Description=(?:.* )?simple-panel(?:[ :]|$)|^[^#]*"simple-panel"`)
	tags  = regexp.MustCompile(`(?s)<(?:code|pre)\b[^>]*>.*?</(?:code|pre)>|<[^>]*>|\{\{.*?\}\}`)
)

// prose is a page of the documentation without code and without what its links lead to.
func prose(page string) string {
	return links.ReplaceAllString(code.ReplaceAllString(fences.ReplaceAllString(page, ""), ""), "]")
}

// tracked returns the files of the repository.
func tracked(t *testing.T) (paths []string) {
	t.Helper()
	root, err := filepath.Abs("..") // sysrun starts nothing in the directory of the test
	if err != nil {
		t.Fatal(err)
	}
	list, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{
		Path: "/usr/bin/env", Args: []string{"git", "-C", root, "ls-files", "--cached", "--others", "--exclude-standard"},
		Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range strings.FieldsSeq(list.Stdout) {
		if _, err := os.Stat("../" + name); err == nil { // it can have been deleted since the last commit
			paths = append(paths, "../"+name)
		}
	}
	return paths
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// literals returns the texts of a Go file, but for what it imports.
func literals(t *testing.T, path string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if _, ok := n.(*ast.ImportSpec); ok {
			return false
		}
		if literal, ok := n.(*ast.BasicLit); ok && literal.Kind == token.STRING {
			text, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatal(path, err)
			}
			all[text] = true
		}
		return true
	})
	return slices.Sorted(maps.Keys(all))
}
