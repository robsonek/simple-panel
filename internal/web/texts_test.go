package web

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"text/template/parse"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// textUse is a place that names a text.
type textUse struct {
	where, key string
	names      []string // of the values
	wrong      string   // why a test cannot read it
}

func newUse(where string, args []string, literal []bool) textUse {
	use := textUse{where: where}
	if len(args) == 0 || !literal[0] {
		use.wrong = "the key is not written out"
		return use
	}
	use.key = args[0]
	for i := 1; i < len(args); i += 2 {
		if !literal[i] || i+1 == len(args) {
			use.wrong = "the values are not pairs of a written name and a value"
		}
		use.names = append(use.names, args[i])
	}
	slices.Sort(use.names)
	return use
}

// eachNode calls look for a node of a template and all below it.
func eachNode(n parse.Node, look func(parse.Node)) {
	var below []parse.Node
	branch := func(b *parse.BranchNode) {
		below = append(below, b.Pipe, b.List)
		if b.ElseList != nil {
			below = append(below, b.ElseList)
		}
	}
	switch n := n.(type) {
	case *parse.ListNode:
		below = n.Nodes
	case *parse.IfNode:
		branch(&n.BranchNode)
	case *parse.RangeNode:
		branch(&n.BranchNode)
	case *parse.WithNode:
		branch(&n.BranchNode)
	case *parse.ActionNode:
		below = []parse.Node{n.Pipe}
	case *parse.TemplateNode:
		if n.Pipe != nil {
			below = []parse.Node{n.Pipe}
		}
	case *parse.PipeNode:
		for _, c := range n.Cmds {
			below = append(below, c)
		}
	case *parse.CommandNode:
		below = n.Args
	case *parse.ChainNode:
		below = []parse.Node{n.Node}
	}
	look(n)
	for _, one := range below {
		eachNode(one, look)
	}
}

func parseTemplate(t *testing.T, name, content string) (trees []*parse.Tree) {
	t.Helper()
	tree := parse.New(name + ".html") // no block has this name
	tree.Mode = parse.SkipFuncCheck
	set := map[string]*parse.Tree{}
	if _, err := tree.Parse(content, "", "", set); err != nil {
		t.Fatal(err)
	}
	for _, block := range slices.Sorted(maps.Keys(set)) {
		trees = append(trees, set[block])
	}
	return trees
}

func usesInTemplate(t *testing.T, name, content string) (uses []textUse) {
	for _, tree := range parseTemplate(t, name, content) {
		eachNode(tree.Root, func(n parse.Node) {
			c, ok := n.(*parse.CommandNode)
			if !ok {
				return
			}
			if f, ok := c.Args[0].(*parse.IdentifierNode); !ok || f.Ident != "text" {
				return
			}
			var args []string
			var literal []bool
			for _, arg := range c.Args[1:] {
				s, ok := arg.(*parse.StringNode)
				if ok {
					args = append(args, s.Text)
				} else {
					args = append(args, "")
				}
				literal = append(literal, ok)
			}
			uses = append(uses, newUse(name+": "+c.String(), args, literal))
		})
	}
	return uses
}

func usesInGo(t *testing.T, path string, content []byte) (uses []textUse) {
	t.Helper()
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, path, content, 0)
	if err != nil {
		t.Fatal(err)
	}
	isOf := func(n ast.Node) bool {
		s, ok := n.(*ast.SelectorExpr)
		if !ok || s.Sel.Name != "Of" {
			return false
		}
		from, ok := s.X.(*ast.Ident)
		return ok && from.Name == "texts"
	}
	called := map[ast.Node]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isOf(call.Fun) {
			if n != nil && isOf(n) && !called[n] {
				uses = append(uses, textUse{where: files.Position(n.Pos()).String(), wrong: "it is not called here"})
			}
			return true
		}
		called[call.Fun] = true
		var args []string
		var literal []bool
		for _, arg := range call.Args {
			s, ok := arg.(*ast.BasicLit)
			ok = ok && s.Kind == token.STRING
			value := ""
			if ok {
				value, _ = strconv.Unquote(s.Value)
			}
			args, literal = append(args, value), append(literal, ok)
		}
		use := newUse(files.Position(call.Pos()).String(), args, literal)
		if call.Ellipsis != token.NoPos {
			use.wrong = "the values are not written out"
		}
		uses = append(uses, use)
		return true
	})
	return uses
}

// wrongUses compares the texts of the files with the places that name them.
func wrongUses(names map[string][]string, uses []textUse) (wrong []string) {
	used := map[string]bool{}
	for _, use := range uses {
		has, there := names[use.key]
		used[use.key] = true
		switch {
		case use.wrong != "":
			wrong = append(wrong, use.where+": "+use.wrong)
		case !there:
			wrong = append(wrong, use.where+": no file has the text "+use.key)
		case !slices.Equal(has, use.names):
			wrong = append(wrong, fmt.Sprintf("%s: %s takes the values %q and gets %q", use.where, use.key, has, use.names))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(names)) {
		if !used[key] && !texts.Own(key) && !strings.HasPrefix(key, "agent.") { // which FromAgent finds, see TestEveryMessageOfTheAgentHasAText
			wrong = append(wrong, "nothing shows the text "+key)
		}
	}
	return wrong
}

func templateFiles(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("templates/*.html")
	if err != nil || len(paths) < 30 {
		t.Fatal(paths, err)
	}
	return readTemplates(t, paths...)
}

// siteTemplates are those of the site of the documentation and of the demo there, which has the same texts. Its home page is only in English.
func siteTemplates(t *testing.T) map[string]string {
	t.Helper()
	return readTemplates(t, "../docs/site/page.html", "../docs/site/header.html", "../docs/demo/frame.html")
}

func readTemplates(t *testing.T, paths ...string) map[string]string {
	t.Helper()
	all := map[string]string{}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		all[strings.TrimSuffix(filepath.Base(path), ".html")] = string(content)
	}
	return all
}

func TestEveryTextIsThereAndShown(t *testing.T) {
	var uses []textUse
	for name, content := range templateFiles(t) {
		uses = append(uses, usesInTemplate(t, name, content)...)
	}
	for name, content := range siteTemplates(t) {
		uses = append(uses, usesInTemplate(t, name, content)...)
	}
	inGo := 0
	for _, dir := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			content, err := os.ReadFile(path)
			if err == nil && strings.Contains(string(content), `internal/web/texts"`) {
				found := usesInGo(t, path, content)
				uses, inGo = append(uses, found...), inGo+len(found)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, wrong := range wrongUses(texts.English().Names(), uses) {
		t.Error(wrong)
	}
	if inGo < 10 || len(uses) < inGo+10 {
		t.Errorf("only %d texts were found in the templates and %d in Go", len(uses)-inGo, inGo)
	}
}

func TestWrongUsesOfTextsAreFound(t *testing.T) {
	names := map[string][]string{"p.a": nil, "p.b": {"n", "site"}, "language.day": {"day"}}
	const good = `{{define "x"}}{{text "p.a"}}{{if .X}}{{template "y" (args "label" (text "p.b" "site" .Site "n" (len .All)))}}{{end}}{{end}}`
	const goodGo = `var x = map[string]any{"x": texts.Of("p.a"), "y": texts.Of("p.b", "n", 1, "site", texts.Of("p.a"))}`
	for want, tt := range map[string]struct{ template, code string }{
		"":                           {good, goodGo},
		"nothing shows the text p.b": {`{{text "p.a"}}`, ""},
		"no file has the text p.c":   {good + `{{range .X}}{{else}}{{text "p.c"}}{{end}}`, ""},
		"no file has the text p.d":   {good, `var x = f(texts.Of("p.d"))`},
		`p.b takes the values ["n" "site"] and gets ["n"]`:         {good + `{{text "p.b" "n" 1}}`, ""},
		`p.b takes the values ["n" "site"] and gets ["n" "sites"]`: {good, `var x = texts.Of("p.b", "n", 1, "sites", 2)`},
		`p.a takes the values [] and gets ["n"]`:                   {good + `{{with .X}}{{text "p.a" "n" 1}}{{end}}`, ""},
		"text: the key is not written out":                         {good + `{{.X | text}}`, ""},
		"text .Key: the key is not written out":                    {good + `{{$x := text .Key}}`, ""},
		"the values are not pairs of a written name and a value":   {good + `{{text "p.b" "n" 1 "site"}}`, ""},
		"x.go:2:9: the key is not written out":                     {good, `var x = texts.Of(key)`},
		"x.go:2:9: the values are not written out":                 {good, `var x = texts.Of("p.a", all...)`},
		"x.go:2:9: it is not called here":                          {good, `var x = texts.Of`},
	} {
		wrong := wrongUses(names, append(usesInTemplate(t, "x", tt.template), usesInGo(t, "x.go", []byte("package x\n"+tt.code))...))
		if want == "" && len(wrong) > 0 || want != "" && !slices.ContainsFunc(wrong, func(s string) bool { return strings.Contains(s, want) }) {
			t.Errorf("%q, want %q", wrong, want)
		}
	}
}

// seenAttributes are those that people read or hear.
var seenAttributes = []string{"aria-label", "aria-description", "aria-placeholder", "aria-roledescription", "aria-valuetext", "title", "alt", "placeholder", "label"}

// seenArguments are the names under which args gives a block what it shows.
var seenArguments = []string{"label", "hint", "text", "title", "error", "placeholder"}

// unseenWords are the functions whose strings nobody sees: names, addresses, and what something is compared with. Any
// other string in a template counts as English, but for noWords. If one is a name that nobody sees, such as "success"
// for a class, write it into the attribute with {{if}}, or let Go code choose it.
var unseenWords = []string{"eq", "ne", "lt", "le", "gt", "ge", "index", "static", "docs", "current"}

var letters = regexp.MustCompile(`\pL{2,}`)

// englishIn returns what somebody can read that a template has itself. Code is the same in every language.
func englishIn(t *testing.T, name, content string) (found []string) {
	t.Helper()
	for _, tree := range parseTemplate(t, name, content) {
		var written strings.Builder
		eachNode(tree.Root, func(n parse.Node) {
			switch n := n.(type) {
			case *parse.TextNode:
				written.Write(n.Text)
			case *parse.CommandNode:
				function := ""
				if f, ok := n.Args[0].(*parse.IdentifierNode); ok {
					function = f.Ident
				}
				for i, arg := range n.Args {
					s, ok := arg.(*parse.StringNode)
					if !ok || !letters.MatchString(s.Text) || slices.Contains(unseenWords, function) {
						continue
					}
					if noWords(s.Text) || function == "text" && (i == 1 || i%2 == 0) { // its key, and the names of the values
						continue
					}
					if function == "args" {
						if i%2 == 1 {
							continue // a name
						}
						name := strings.ToLower(strings.Trim(n.Args[i-1].String(), `"`))
						if name == "class" || !slices.Contains(seenArguments, name) && !likeWords(s.Text) {
							continue
						}
					}
					found = append(found, s.Text)
				}
			}
		})
		html := written.String()
		if strings.HasSuffix(tree.Name, "-attributes") { // a block for within an element
			html = "<input " + html + ">"
		}
		for _, text := range seen(html) {
			if letters.MatchString(strings.ReplaceAll(text, "SimplePanel", "")) { // the name of the panel is the same everywhere
				found = append(found, text)
			}
		}
	}
	return found
}

var (
	address = regexp.MustCompile(`^(/|#|https?://)\S*$`)
	// layout is what stands for a part of a time in Go.
	layout = regexp.MustCompile(`\b(January|Jan|Monday|Mon|MST|UTC|PM)\b`)
	// classes are those of the style sheets.
	classes = sync.OnceValue(func() map[string]bool {
		all := map[string]bool{}
		for _, path := range []string{"static/app.css", "static/vendor/tabler/tabler.min.css"} {
			content, err := files.ReadFile(path)
			if err != nil {
				panic(err)
			}
			for _, class := range regexp.MustCompile(`\.[a-z][a-z0-9-]*`).FindAllString(string(content), -1) {
				all[class[1:]] = true
			}
		}
		return all
	})
)

// noWords reports whether a string is plainly nothing for people: an address, the classes of an element, of which one
// has a hyphen, or the layout of a time.
func noWords(text string) bool {
	if address.MatchString(text) {
		return true
	}
	if strings.Contains(text, "2006") || strings.Contains(text, "15:04") {
		return !letters.MatchString(layout.ReplaceAllString(text, ""))
	}
	return strings.Contains(text, "-") && !slices.ContainsFunc(strings.Fields(text), func(one string) bool { return !classes()[one] })
}

// namesInData are the attributes whose words are names that a script compares.
var namesInData = []string{"data-kinds"}

// likeWords tells words from a name such as status-red.
func likeWords(text string) bool {
	return letters.MatchString(text) && (strings.Contains(strings.TrimSpace(text), " ") || strings.ToLower(text) != text)
}

// seen returns the words in HTML, also in a part of a page, but not those of code. If the branches of a template begin
// code more often than they end it, nobody can tell what is seen after it, and that is found as well.
func seen(content string) (found []string) {
	in := html.NewTokenizer(strings.NewReader(content))
	unseen := 0
	for {
		kind := in.Next()
		token := in.Token()
		hides := slices.Contains([]string{"code", "pre", "script", "style"}, token.Data)
		switch {
		case kind == html.ErrorToken && unseen != 0:
			return append(found, "code has not as many ends as beginnings: give each branch both")
		case kind == html.ErrorToken:
			return found
		case kind == html.StartTagToken && token.Data == "noscript":
			in.NextIsNotRawText() // it has tags as well
		case kind == html.StartTagToken && hides:
			unseen++
		case kind == html.EndTagToken && hides:
			if unseen--; unseen < 0 {
				return append(found, "code ends before it begins")
			}
		case kind == html.TextToken && unseen == 0 && letters.MatchString(token.Data):
			found = append(found, strings.TrimSpace(token.Data))
		}
		isButton := token.Data == "input" && slices.ContainsFunc(token.Attr, func(a html.Attribute) bool {
			return a.Key == "type" && slices.Contains([]string{"submit", "reset", "button"}, a.Val)
		})
		for _, a := range token.Attr {
			shown := slices.Contains(seenAttributes, a.Key) || a.Key == "value" && isButton
			if shown && letters.MatchString(a.Val) || strings.HasPrefix(a.Key, "data-") && !slices.Contains(namesInData, a.Key) && likeWords(a.Val) {
				found = append(found, a.Val)
			}
		}
	}
}

func TestNoTemplateHasEnglish(t *testing.T) {
	all := templateFiles(t)
	maps.Copy(all, siteTemplates(t))
	for name, content := range all {
		if found := englishIn(t, name, content); len(found) > 0 {
			t.Errorf("%s.html has texts of its own, which belong into texts/en/%s.json: %q", name, name, found)
		}
	}
}

// French has a space before a colon, and Chinese has signs of its own: common.label and common.title write them, and lists are values
// or have {{comma}} between their links. What only a screen reader gets may have a colon, because nobody hears it.
func TestNoTemplateWritesSignsBehindAText(t *testing.T) {
	hidden := regexp.MustCompile(`(?s)<span class="visually-hidden">.*?</span>`)
	signs := regexp.MustCompile(`\}\}(?:</[a-z]+>)?[:;.,!?](?:[ <{]|$)`)
	all := templateFiles(t)
	maps.Copy(all, siteTemplates(t))
	for name, content := range all {
		for line := range strings.Lines(hidden.ReplaceAllString(content, "")) {
			if signs.MatchString(strings.TrimSpace(line)) {
				t.Errorf("%s.html writes a sign behind a text: %s", name, strings.TrimSpace(line))
			}
		}
	}
}

func TestEnglishInATemplateIsFound(t *testing.T) {
	for content, want := range map[string]string{
		`<p class="a{{if .X}} b{{end}}">{{text "p.a"}} · <code>sudo reboot</code> {{.Name}}:</p>`:        "",
		`{{template "field" (args "name" "a_b" "label" (text "p.a") "Class" "btn primary" "Label" .X)}}`: "",
		`<p>{{if .X}}{{else}}Left{{end}}</p>`:                                   "Left",
		`<pre>x</pre><p>Left</p>`:                                               "Left",
		`<a aria-label="Left {{.X}}">{{.X}}</a>`:                                "Left ",
		`<img alt="Left">`:                                                      "Left",
		`{{template "field" (args "label" "Left")}}`:                            "Left",
		`{{template "field" (args "hint" "left over")}}`:                        "left over",
		`{{with .X}}{{$x := " (left)"}}{{end}}`:                                 " (left)",
		`{{printf "%d left" 1}}`:                                                "%d left",
		`<title>{{plain .X}} · SimplePanel</title><b>simple-panel left</b>`:     "simple-panel left",
		`{{define "other"}}Left{{end}}`:                                         "Left",
		`{{define "x-attributes"}}id="{{.}}" required{{end}}`:                   "",
		`{{define "x-attributes"}}title="Left"{{end}}`:                          "Left",
		`{{template "field" (args "label" "left" "name" "right")}}`:             "left",
		`<b>{{"left"}}</b>{{if eq .X "right"}}{{end}}`:                          "left",
		`{{or .X "left"}}`:                                                      "left",
		`<input type="submit" value="Left"><input type="hidden" value="right">`: "Left",
		`<button value="right" type="button">{{.X}}</button>`:                   "",
		`<optgroup label="Left">`:                                               "Left",
		`<p data-said="Left" data-copy="the-right" data-zone="left over">`:      "Left|left over",
		`{{if .X}}<code>{{else}}<code class="b">{{end}}x</code><p>Left</p>`:     "code has not as many ends as beginnings: give each branch both",
		`{{text "p.a" "what" "left" "to" "/server/disk"}}`:                      "left",
		`{{text "p.a" "what" "Left over"}}`:                                     "Left over",
		`{{text "p.a" "what" (or .X "left") "to" (printf "/sites/%d" .ID)}}`:    "left",
		`{{$class := "status-red"}}{{$button := "btn btn-primary"}}{{.At.Format "2 Jan 2006, 15:04 UTC"}}{{printf "%.2f" .X}}`: "",
		`{{$x := "read-only"}}`:                        "read-only",
		`{{$x := "alert-red card is-left"}}`:           "alert-red card is-left",
		`{{$x := "danger"}}`:                           "danger",
		`{{.At.Format "left 2006"}}`:                   "left 2006",
		`{{printf "/sites/%d is left" .ID}}`:           "/sites/%d is left",
		`<p data-kinds="php wordpress laravel">`:       "",
		`<noscript><p class="x">{{.X}}</p></noscript>`: "",
		`<noscript><p class="x">Left</p></noscript>`:   "Left",
		`x</code><p>Left</p>`:                          "code ends before it begins",
	} {
		if got := strings.Join(englishIn(t, "x", content), "|"); got != want {
			t.Errorf("%s: %q, want %q", content, got, want)
		}
	}
}

// anotherLanguage makes a language that is not in the program, of files alone: every English letter of the texts is a
// wide one, and there are the four forms of Polish. So whatever stays in usual letters on a page is not from the files.
func anotherLanguage(t *testing.T) *texts.Language {
	t.Helper()
	language, err := madeUpLanguage()
	if err != nil {
		t.Fatal(err)
	}
	return language
}

// madeUpLanguage makes it once: hundreds of states are looked at in it, some of them at the same time.
var madeUpLanguage = sync.OnceValues(func() (*texts.Language, error) { return makeUpLanguage("ltr") })

func makeUpLanguage(direction string) (*texts.Language, error) {
	outside := regexp.MustCompile("\\{[^}]*\\}|`[^`]*`|\\]\\([^)]*\\)|[A-Za-z]+")
	title := regexp.MustCompile(`:\*\*`)
	wide := func(text string) string {
		text = title.ReplaceAllString(text, "\u00a0:**") // as French writes it
		return outside.ReplaceAllStringFunc(text, func(found string) string {
			if strings.ContainsAny(found[:1], "{`]") || found == "UTC" { // in place of which a browser writes its own time zone
				return found
			}
			return strings.Map(func(r rune) rune { return r + 'Ａ' - 'A' }, found)
		})
	}
	files := fstest.MapFS{}
	paths, err := filepath.Glob("texts/en/*.json")
	if err != nil || len(paths) == 0 {
		return nil, fmt.Errorf("%q: %w", paths, err)
	}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		files["en/"+filepath.Base(path)] = &fstest.MapFile{Data: content}
		page := map[string]any{}
		if err := json.Unmarshal(content, &page); err != nil {
			return nil, err
		}
		for name, text := range page {
			if forms, ok := text.(map[string]any); ok {
				other := wide(forms["other"].(string))
				page[name] = map[string]string{"one": wide(forms["one"].(string)), "few": other + " (2–4)", "many": other + " (5…)", "other": other + " (½)"}
			} else {
				page[name] = wide(text.(string))
			}
		}
		if filepath.Base(path) == "language.json" { // whatever is written past the files looks as in English
			page["direction"], page["finished"] = direction, "no" // which are no words
			for name, text := range map[string]string{"thousands": "\u00a0", "thousands_from": "10000", "decimal": ",", "size": "{number}\u00a0{unit}", "percent": "{number}\u00a0%", "quoted": "„{words}”"} {
				page[name] = text
			}
		}
		made, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		files["pl-test/"+filepath.Base(path)] = &fstest.MapFile{Data: made}
	}
	notes, err := texts.Translated(files, "pl-test", func(string, bool) bool { return true })
	if err != nil {
		return nil, err
	}
	files["pl-test/translated.json"] = &fstest.MapFile{Data: notes}
	languages, err := texts.Load(files)
	if err != nil {
		return nil, err
	}
	return languages["pl-test"], nil
}

// properNames are the same in every language.
var properNames = []string{"SimplePanel", "simple-panel", "UTC", "WordPress", "Laravel", "MariaDB", "PostgreSQL",
	"TablePlus", "DBeaver", "HeidiSQL", "MySQL Workbench", "pgAdmin"}

// englishOn returns the words of a page in anotherLanguage that are not from the files. values are what else may be
// there, such as the name of a site. The frame of the page is not looked at, and code never.
func englishOn(res response, values ...string) (found []string) {
	content := res.body
	if _, main, ok := strings.Cut(content, "<main"); ok {
		content, _, _ = strings.Cut("<main"+main, "</main>")
	}
	allowed := slices.Concat(values, properNames)
	slices.SortFunc(allowed, func(x, y string) int { return len(y) - len(x) })
	for _, text := range seen(content) {
		for _, one := range allowed {
			text = strings.ReplaceAll(text, one, "")
		}
		if regexp.MustCompile(`[A-Za-z]{2,}`).MatchString(text) {
			found = append(found, text)
		}
	}
	return found
}

// The list of sites in a language that has only files.
func TestAPageInAnotherLanguage(t *testing.T) {
	p := sitesPanel(t)
	p.speaks(anotherLanguage(t))
	look := func(path string, wants ...string) {
		t.Helper()
		page := p.get(path)
		if found := englishOn(page, "a.example", "b.example", "c.example", "d.example", "e.example", "f.example", "g.example"); len(found) > 0 || page.StatusCode != 200 {
			t.Errorf("%s: %d, in English: %q", path, page.StatusCode, found)
		}
		wantText(t, path, page, wants...)
	}
	look("/sites", "Ｎｏ ｓｉｔｅｓ ｙｅｔ.", "Ａｄｄ ｔｈｅ ｆｉｒｓｔ ｓｉｔｅ")
	for i, kind := range []string{"php", "wordpress", "laravel", "static"} {
		p.activeSite(string(rune('a'+i))+".example", "kind", kind, "php", "8.5")
	}
	p.activeSite("e.example", "kind", "proxy", "proxy", "http://127.0.0.1:3000")
	p.createSite("domain", "f.example", "kind", "php", "php", "8.5")
	look("/sites", "Ｗｏｒｋｉｎｇ", "Ａｃｔｉｖｅ", "Ｉｔ ｃｏｕｌｄ ｎｏｔ ｂｅ ｃｈｅｃｋｅｄ")
	p.finish(store.JobFailed, "no")

	state, unlisted := "", 0
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		sites, err := p.Store.Sites(t.Context())
		switch op {
		case api.OpSiteList:
			list := api.SiteList{}
			for i := range unlisted {
				list.Unsettled = append(list.Unsettled, domain(string(rune('b'+i))+"b.example"))
			}
			return list, err
		case api.OpSiteCheck:
			check := api.SiteCheck{Sites: []api.CheckedSite{}}
			for _, site := range sites[1:] { // the server has lost the first one
				check.Sites = append(check.Sites, api.CheckedSite{Domain: site.Spec.Domain, State: state})
			}
			return check, err
		case api.OpDiskUsage:
			long, parts := p.time.Add(-300*time.Hour), map[string]int64{api.UseFiles: 5 * gb}
			usage := api.DiskUsage{Uses: []api.DiskUse{{Time: p.time, Parts: parts}, {Time: long, Parts: parts}, {Time: p.time, Parts: parts, AtLeast: true}, {Time: long, Parts: parts, AtLeast: true}, {Failed: "x"}, {}}}
			for i := range usage.Uses {
				usage.Uses[i].Name = sites[i].Spec.Domain.String()
			}
			return usage, err
		}
		return nil, nil
	})
	look("/sites", "5,0 ＧＢ", "5,0 ＧＢ ｏｎ 10 Ｄｅｃ 2026", "ａｔ ｌｅａｓｔ 5,0 ＧＢ", "ａｔ ｌｅａｓｔ 5,0 ＧＢ ｏｎ 10 Ｄｅｃ 2026", "ｎｏｔ ｋｎｏｗｎ", "ｎｏｔ ｃｏｕｎｔｅｄ ｙｅｔ",
		"Ｎｏｔ ｏｎ ｔｈｅ ｓｅｒｖｅｒ", "8.5 (ｒｅｑｕｅｓｔｅｄ)", "Ｎｅｅｄｓ ａｔｔｅｎｔｉｏｎ")
	for state = range map[string]bool{api.SiteNoFiles: true, api.SiteNoUser: true, api.SiteIncomplete: true, api.SiteCutOff: true, api.SiteDeletion: true, api.SiteRestoring: true, api.SiteUnknown: true} {
		look("/sites")
	}
	for n, want := range map[int]string{1: "ａ ｓｉｔｅ ｔｈａｔ ｔｈｅ ｐａｎｅｌ", 2: "ｄｏｅｓ ｉｔ. (2–4)", 5: "ｄｏｅｓ ｉｔ. (5…)"} {
		unlisted = n
		look("/sites/unlisted", want)
	}
	if page := p.get("/sites").body; !strings.Contains(page, `<html lang="pl-test">`) || !strings.Contains(page, "<title>Ｓｉｔｅｓ · SimplePanel</title>") {
		t.Errorf("the head of the page: %.600s", page)
	}
}

// What is around the text of the documentation is a page of the panel like any other.
func TestTheDocumentationInAnotherLanguage(t *testing.T) {
	p := signedIn(t)
	p.speaks(anotherLanguage(t))
	page := p.get("/docs")
	if page.StatusCode != 200 {
		t.Fatalf("%d", page.StatusCode)
	}
	wantText(t, "the frame", page, "Ａｌｌ ｐａｇｅｓ ｏｆ ｔｈｅ ｄｏｃｕｍｅｎｔａｔｉｏｎ", "Ｆｏｒ ＳｉｍｐｌｅＰａｎｅｌ "+testVersion)
	if !strings.Contains(page.body, `aria-label="Ｄｏｃｕｍｅｎｔａｔｉｏｎ"`) || strings.Contains(page.text(), "All pages of") {
		t.Errorf("%s", page.text())
	}
}

// A name that somebody else has chosen comes through every way into a page and is never HTML there.
func TestValuesInTextsAreEscaped(t *testing.T) {
	p := signedIn(t)
	const evil = `"><img src=x onerror=alert(1)>`
	for name, data := range map[string]any{
		"status-label": statusLabel{texts.Verbatim(evil), "x"},
		"field":        map[string]any{"name": "x", "label": texts.Verbatim(evil), "title": evil, "hint": evil, "error": texts.Verbatim(evil)},
		"alert":        map[string]any{"kind": "info", "text": texts.Of("sites_list.requested", "setting", evil)},
	} {
		page, err := p.languages[0].ready().pages.get("sites_list")
		if err != nil {
			t.Fatal(err)
		}
		made, err := page.write(texts.English(), name, data)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if strings.Contains(string(made), "<img") || !strings.Contains(string(made), "&lt;img") {
			t.Errorf("%s: %s", name, made)
		}
	}
}

// A text that nobody has written in a language is no page.
func TestATextWithoutItsLanguageIsNotSent(t *testing.T) {
	p := signedIn(t)
	view := struct{ Kind, Title, Text, Command, Path string }{Kind: "info", Title: texts.Of("sites_list.title").String()}
	p.handle("GET /test/text", func(w http.ResponseWriter, r *http.Request) error {
		return p.renderBlock(w, r, "sites_list", "warnings", []any{view})
	})
	if res := p.get("/test/text"); res.StatusCode != http.StatusInternalServerError {
		t.Errorf("%d %s", res.StatusCode, res.body)
	}
}
