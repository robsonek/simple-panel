package auth

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// weakUses returns where a file mentions NewWeak other than to declare it.
func weakUses(fset *token.FileSet, file *ast.File) (uses []token.Position) {
	declared := map[*ast.Ident]bool{}
	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Recv == nil {
			declared[f.Name] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "NewWeak" && !declared[id] {
			uses = append(uses, fset.Position(id.Pos()))
		}
		return true
	})
	return uses
}

// Passwords hashed with NewWeak are easy to guess, so only tests may use it.
func TestOnlyTestsUseNewWeak(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	inTests := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || path == filepath.Join(root, "dist")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		uses := weakUses(fset, file)
		if strings.HasSuffix(path, "_test.go") {
			inTests += len(uses)
			return nil
		}
		for _, use := range uses {
			t.Errorf("%s: NewWeak is for tests only", use)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if inTests == 0 {
		t.Error("no use in any test was found, so this test looks in the wrong place")
	}
}

func TestWeakUses(t *testing.T) {
	for src, want := range map[string]int{
		"func NewWeak() {}":                   0,
		"var s = auth.NewWeak(nil, nil, nil)": 1,
		"var f = a.NewWeak":                   1,
		"func NewWeak() {}; var f = NewWeak":  1,
		"func New() { return NewWeak() }":     1,
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "x.go", "package x; "+src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(weakUses(fset, file)); got != want {
			t.Errorf("%s: %d uses, want %d", src, got, want)
		}
	}
}
