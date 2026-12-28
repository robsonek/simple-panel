package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const textsPath = "github.com/robsonek/simple-panel/internal/web/texts"

// goPackage is what "go list" says about a package.
type goPackage struct {
	ImportPath, Export, Dir string
	GoFiles, Deps           []string
}

// A value that nobody can read as Go writes it is an error, which would only show when the text does: a duration, a
// pointer to a time, an error. So this looks at the types of all values in Go code. In a template they are not known
// before the page is made.
func TestTheValuesOfTextsAreWords(t *testing.T) {
	exports, all := usersOfTexts(t)
	links, values := addresses(t), 0
	for _, one := range all {
		found, wrong := one.wrongValues(links)
		values += found
		for _, what := range wrong {
			t.Error(what)
		}
	}
	if values < 5 || len(links) == 0 {
		t.Errorf("only %d values were found, and %d addresses in texts", values, len(links))
	}

	found, wrong := checkTypes(t, exports, map[string]any{"x.go": `package x
import ("net/netip"; "time"; "` + textsPath + `")
type name string
type two struct{ a, b string }
func f(err error, d time.Duration, at time.Time, p *time.Time, a netip.Addr, two two, unknown any, l []any) []texts.Text {
	return []texts.Text{
		texts.Of("good", "a", "x", "b", name("x"), "c", uint16(1), "d", at, "e", texts.Day(at), "f", a, "g", &a, "h", []name{"x"}, "i", []netip.Addr{a}, "j", texts.Of("x"), "k", []texts.Text{}, "l", l),
		texts.Of("bad", "x", err), texts.Of("bad", "x", d), texts.Of("bad", "x", at.Month()), texts.Of("bad", "x", p),
		texts.Of("bad", "x", 1.5), texts.Of("bad", "x", true), texts.Of("bad", "x", two), texts.Of("bad", "x", []byte("x")),
		texts.Of("bad", "x", []*time.Time{p}), texts.Of("bad", "x", []error{err}), texts.Of("bad", "x", nil), texts.Of("bad", "x", unknown),
		texts.Of("link", "to", name("/x")), texts.Of("link", "to", texts.Of("x")),
	}
}`}).wrongValues(map[string]bool{"good a": true, "link to": true})
	if found != 26 || len(wrong) != 14 || slices.ContainsFunc(wrong, func(s string) bool { return strings.Contains(s, "x.go:7:") }) {
		t.Errorf("%d of %d are wrong, want 14 of 26: %s", len(wrong), found, strings.Join(wrong, "\n"))
	}
}

// addresses returns the values that are the address of a link in a text, as its key, a space and the name.
func addresses(t *testing.T) map[string]bool {
	t.Helper()
	paths, err := filepath.Glob("texts/en/*.json")
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]bool{}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		page := map[string]any{}
		if err := json.Unmarshal(content, &page); err != nil {
			t.Fatal(err)
		}
		for name, text := range page {
			for _, link := range regexp.MustCompile(`\]\((\w+)\)`).FindAllStringSubmatch(fmt.Sprint(text), -1) {
				all[strings.TrimSuffix(filepath.Base(path), ".json")+"."+name+" "+link[1]] = true
			}
		}
	}
	return all
}

// usersOfTexts reads the types in all packages that use texts. exports is for checkTypes.
func usersOfTexts(t *testing.T) (exports map[string]string, all []typedFiles) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := (sysrun.Exec{}).Run(t.Context(), sysrun.Cmd{Path: programInPath("go"), Dir: root, Env: os.Environ(), Stdout: &out,
		Args: []string{"list", "-buildvcs=false", "-export", "-deps", "-json=ImportPath,Export,Dir,GoFiles,Deps", "./internal/...", "./cmd/..."}}); err != nil {
		t.Fatal(err)
	}
	exports = map[string]string{}
	var users []goPackage
	for in := json.NewDecoder(&out); in.More(); {
		var one goPackage
		if err := in.Decode(&one); err != nil {
			t.Fatal(err)
		}
		exports[one.ImportPath] = one.Export
		if slices.Contains(one.Deps, textsPath) {
			users = append(users, one)
		}
	}
	for _, user := range users {
		files := map[string]any{}
		for _, name := range user.GoFiles {
			files[filepath.Join(user.Dir, name)] = nil
		}
		all = append(all, checkTypes(t, exports, files))
	}
	return exports, all
}

// A text that is printed without its language has the secret mark of FindUnwritten in it. On a page that is an error, but
// a mail, the audit log, the title of a job or the log would carry it away.
func TestNobodyPrintsATextWithoutItsLanguage(t *testing.T) {
	exports, all := usersOfTexts(t)
	printed := 0
	for _, one := range all {
		calls, leaks := one.printedTexts()
		printed += calls
		for _, what := range leaks {
			t.Error(what)
		}
	}
	if printed < 200 {
		t.Errorf("only %d calls that print something were found", printed)
	}

	calls, leaks := checkTypes(t, exports, map[string]any{"x.go": `package x
import ("fmt"; "io"; "log"; "log/slog"; "` + textsPath + `")
type label struct{ Label texts.Text; more *label }
type job struct{ title string }
func f(w io.Writer, l *slog.Logger, one texts.Text, many []texts.Text, in label, all map[string]*label, j job) {
	fmt.Sprintf("%s %v", texts.InEnglish(one), j); fmt.Fprint(w, len(many), one == nil); l.Info("x", "y", in.more != nil)
	_ = fmt.Sprintf("%s", one)
	_ = fmt.Sprint(many)
	_ = fmt.Errorf("x: %v", in)
	fmt.Fprintln(w, all)
	l.Error("x", "y", texts.Of("a.b"))
	slog.Info("x", slog.Any("y", one))
	log.Print(&in)
	_ = one.String()
}`}).printedTexts()
	if calls != 12 || len(leaks) != 8 || slices.ContainsFunc(leaks, func(s string) bool { return strings.Contains(s, "x.go:6:") }) {
		t.Errorf("%d of %d calls print a text, want 8 of 12: %s", len(leaks), calls, strings.Join(leaks, "\n"))
	}
}

// typedFiles are the files of a package with the types of what is in them.
type typedFiles struct {
	*types.Info
	set   *token.FileSet
	files []*ast.File
	of    kindsOfValues
}

// checkTypes reads the files of a package. One is read from the disk if its content is nil.
func checkTypes(t *testing.T, exports map[string]string, contents map[string]any) typedFiles {
	t.Helper()
	set := token.NewFileSet()
	var files []*ast.File
	for _, path := range slices.Sorted(maps.Keys(contents)) {
		file, err := parser.ParseFile(set, path, contents[path], 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	from := types.Config{Importer: importer.ForCompiler(set, "gc", func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) })}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	if _, err := from.Check("x", set, files, info); err != nil {
		t.Fatal(err)
	}
	texts, err := from.Importer.Import(textsPath)
	if err != nil {
		t.Fatal(err)
	}
	return typedFiles{info, set, files, kindsOfValues{texts.Scope().Lookup("Text").Type().Underlying().(*types.Interface), types.Universe.Lookup("error").Type().Underlying().(*types.Interface)}}
}

// wrongValues looks at the types of the values that texts get. links are those that are an address, which is a string.
func (all typedFiles) wrongValues(links map[string]bool) (values int, wrong []string) {
	for _, file := range all.files {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || types.ExprString(call.Fun) != "texts.Of" {
				return true
			}
			for i := 2; i < len(call.Args); i += 2 {
				values++
				kind := all.Types[call.Args[i]].Type
				named := strings.ReplaceAll(types.ExprString(call.Args[0])+" "+types.ExprString(call.Args[i-1]), `"`, "")
				if links[named] && kind.String() != "string" {
					wrong = append(wrong, fmt.Sprintf("%s: %s is a %s, and the address of a link has to be a string", all.set.Position(call.Args[i].Pos()), types.ExprString(call.Args[i]), kind))
				} else if !all.of.words(kind) {
					wrong = append(wrong, fmt.Sprintf("%s: %s is a %s, which no text can show", all.set.Position(call.Args[i].Pos()), types.ExprString(call.Args[i]), kind))
				}
			}
			return true
		})
	}
	return values, wrong
}

// printedTexts finds the calls that print a text without a language: by package fmt or a log, or with String. They take
// texts.InEnglish. A text within an any is not found.
func (all typedFiles) printedTexts() (calls int, wrong []string) {
	for _, file := range all.files {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			printed := call.Args
			var called *ast.Ident
			switch f := call.Fun.(type) {
			case *ast.Ident:
				called = f
			case *ast.SelectorExpr:
				if called = f.Sel; called.Name == "String" && len(call.Args) == 0 {
					printed = []ast.Expr{f.X}
				}
			}
			f, ok := all.Uses[called].(*types.Func)
			if !ok || f.Pkg() == nil || !slices.Contains([]string{"fmt", "log", "log/slog"}, f.Pkg().Path()) && f.Name() != "String" {
				return true
			}
			calls++
			for _, one := range printed {
				if kind := all.Types[one].Type; kind != nil && all.of.carries(kind, map[types.Type]bool{}) {
					wrong = append(wrong, fmt.Sprintf("%s: %s prints a text without a language: take texts.InEnglish", all.set.Position(call.Pos()), types.ExprString(call)))
					break
				}
			}
			return true
		})
	}
	return calls, wrong
}

// carries reports whether whoever prints a value of this type prints a text, also one that is deeper in it.
func (k kindsOfValues) carries(of types.Type, seen map[types.Type]bool) bool {
	if of == nil || seen[of] {
		return false
	}
	seen[of] = true
	if types.Implements(of, k.text) {
		return true
	}
	switch of := of.Underlying().(type) {
	case *types.Pointer:
		return k.carries(of.Elem(), seen)
	case *types.Slice:
		return k.carries(of.Elem(), seen)
	case *types.Array:
		return k.carries(of.Elem(), seen)
	case *types.Map:
		return k.carries(of.Key(), seen) || k.carries(of.Elem(), seen)
	case *types.Struct:
		for field := range of.Fields() {
			if k.carries(field.Type(), seen) {
				return true
			}
		}
	}
	return false
}

type kindsOfValues struct{ text, error *types.Interface }

// words reports whether package texts writes a value of this type.
func (k kindsOfValues) words(of types.Type) bool {
	switch of.String() {
	case "time.Time", textsPath + ".Day":
		return true
	case "time.Duration", "time.Month", "time.Weekday", "*time.Time":
		return false
	}
	if types.Implements(of, k.error) {
		return false
	}
	named, _, _ := types.LookupFieldOrMethod(of, false, nil, "String")
	if f, ok := named.(*types.Func); types.Implements(of, k.text) || ok && f.Signature().String() == "func() string" {
		return true
	}
	switch of := of.Underlying().(type) {
	case *types.Basic:
		return of.Info()&(types.IsString|types.IsInteger) != 0
	case *types.Slice:
		if one, ok := of.Elem().Underlying().(*types.Interface); ok && one.Empty() {
			return true // a mixed list, written out by somebody
		}
		b, isBasic := of.Elem().Underlying().(*types.Basic)
		return (!isBasic || b.Kind() != types.Uint8) && k.words(of.Elem())
	}
	return false
}

// htmlIsMade are the declarations that call something HTML, or an address or a script, that is right as it stands, and
// why they may. A text with a value in it never belongs here: the files have marks for that.
var htmlIsMade = map[string]string{
	"presets.go cronJobPreset": "written there, without a value, until the page Cron moves",
	"presets.go programPreset": "written there, without a value, until the page Programs moves",
	"redis.go laravelLines":    "the name of an instance is escaped by hand, until the page Redis moves",
	"redis.go readyLine":       "written there, until the page Redis moves",
	"redis.go readyLines":      "written there, until the page Redis moves",
	"redis.go readyLinesOf":    "written there, without a value, until the page Redis moves",
	"redis.go wordPressLines":  "written there, without a value, until the page Redis moves",
	"setup.go renderSetup":     "a picture that the panel makes itself",
	"setup.go setupForm":       "a picture that the panel makes itself",
}

func TestWhoMakesHTML(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	made := map[string]bool{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, where := range makesHTML(file) {
			made[path+" "+where] = true
		}
	}
	for where := range made {
		if htmlIsMade[where] == "" {
			t.Errorf("%s makes HTML, in which no value is escaped: a text of the files has marks, and is safe", where)
		}
	}
	for where := range htmlIsMade {
		if !made[where] {
			t.Errorf("%s makes no HTML any more: take it off the list", where)
		}
	}
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", `package x
func f(s string) any { return template.HTML(s) }
var g = map[string]any{"x": func() { h(template.JS("x")) }}
type i struct { j []template.URL }
func (k *l) m() { template.HTMLEscapeString("x"); html.HTML() }`, 0)
	if got := makesHTML(file); err != nil || strings.Join(got, " ") != "f g i" {
		t.Errorf("found %q, %v", got, err)
	}
}

// makesHTML returns the declarations of a file that name a type of html/template for what is not escaped.
func makesHTML(file *ast.File) (where []string) {
	find := func(name string, in ast.Node) {
		ast.Inspect(in, func(n ast.Node) bool {
			s, ok := n.(*ast.SelectorExpr)
			if ok && types.ExprString(s.X) == "template" && slices.Contains([]string{"HTML", "HTMLAttr", "JS", "JSStr", "CSS", "URL", "Srcset"}, s.Sel.Name) && !slices.Contains(where, name) {
				where = append(where, name)
			}
			return true
		})
	}
	for _, d := range file.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			find(d.Name.Name, d)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					find(spec.Name.Name, spec)
				case *ast.ValueSpec:
					find(spec.Names[0].Name, spec)
				}
			}
		}
	}
	return where
}
