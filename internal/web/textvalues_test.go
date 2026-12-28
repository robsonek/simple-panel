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
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const textsPath = "github.com/robsonek/simple-panel/internal/web/texts"

// goPackage is what "go list" says about a package.
type goPackage struct {
	ImportPath, Export, Dir string
	GoFiles, Imports        []string
}

// A value that nobody can read as Go writes it is an error, which would only show when the text does: a duration, a
// pointer to a time, an error. So this looks at the types of all values in Go code. In a template they are not known
// before the page is made.
func TestTheValuesOfTextsAreWords(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := (sysrun.Exec{}).Run(t.Context(), sysrun.Cmd{Path: programInPath("go"), Dir: root, Env: os.Environ(), Stdout: &out,
		Args: []string{"list", "-buildvcs=false", "-export", "-deps", "-json=ImportPath,Export,Dir,GoFiles,Imports", "./internal/...", "./cmd/..."}}); err != nil {
		t.Fatal(err)
	}
	exports := map[string]string{}
	var users []goPackage
	for in := json.NewDecoder(&out); in.More(); {
		var one goPackage
		if err := in.Decode(&one); err != nil {
			t.Fatal(err)
		}
		exports[one.ImportPath] = one.Export
		if slices.Contains(one.Imports, textsPath) {
			users = append(users, one)
		}
	}
	values := 0
	for _, user := range users {
		files := map[string]any{}
		for _, name := range user.GoFiles {
			files[filepath.Join(user.Dir, name)] = nil
		}
		found, wrong := wrongValues(t, exports, files)
		values += found
		for _, one := range wrong {
			t.Error(one)
		}
	}
	if values < 5 {
		t.Errorf("only %d values were found", values)
	}

	found, wrong := wrongValues(t, exports, map[string]any{"x.go": `package x
import ("net/netip"; "time"; "` + textsPath + `")
type name string
type two struct{ a, b string }
func f(err error, d time.Duration, at time.Time, p *time.Time, a netip.Addr, two two, unknown any, l []any) []texts.Text {
	return []texts.Text{
		texts.Of("good", "a", "x", "b", name("x"), "c", uint16(1), "d", at, "e", texts.Day(at), "f", a, "g", &a, "h", []name{"x"}, "i", []netip.Addr{a}, "j", texts.Of("x"), "k", []texts.Text{}, "l", l),
		texts.Of("bad", "x", err), texts.Of("bad", "x", d), texts.Of("bad", "x", at.Month()), texts.Of("bad", "x", p),
		texts.Of("bad", "x", 1.5), texts.Of("bad", "x", true), texts.Of("bad", "x", two), texts.Of("bad", "x", []byte("x")),
		texts.Of("bad", "x", []*time.Time{p}), texts.Of("bad", "x", []error{err}), texts.Of("bad", "x", nil), texts.Of("bad", "x", unknown),
	}
}`})
	if found != 24 || len(wrong) != 12 || slices.ContainsFunc(wrong, func(s string) bool { return strings.Contains(s, "x.go:7:") }) {
		t.Errorf("%d of %d are wrong, want 12 of 24: %s", len(wrong), found, strings.Join(wrong, "\n"))
	}
}

// wrongValues looks at the types of the values in the files of a package. A file is read if its content is nil.
func wrongValues(t *testing.T, exports map[string]string, contents map[string]any) (values int, wrong []string) {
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
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	pkg, err := from.Check("x", set, files, info)
	if err != nil {
		t.Fatal(err)
	}
	of := kindsOfValues{error: types.Universe.Lookup("error").Type().Underlying().(*types.Interface)}
	for _, one := range pkg.Imports() {
		if one.Path() == textsPath {
			of.text = one.Scope().Lookup("Text").Type().Underlying().(*types.Interface)
		}
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || types.ExprString(call.Fun) != "texts.Of" {
				return true
			}
			for i := 2; i < len(call.Args); i += 2 {
				values++
				if kind := info.Types[call.Args[i]].Type; !of.words(kind) {
					wrong = append(wrong, fmt.Sprintf("%s: %s is a %s, which no text can show", set.Position(call.Args[i].Pos()), types.ExprString(call.Args[i]), kind))
				}
			}
			return true
		})
	}
	return values, wrong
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
