package sysrun

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mayStayUnlooked lists the functions that open a file for writing and need not look at whether it
// could be closed, because they write nothing that has to last.
var mayStayUnlooked = map[string]string{
	"backup.go: open":          "questions on the terminal",
	"socket.go: lockSocket":    "a lock",
	"lock.go: acquireAs":       "a lock",
	"upgrade.go: lockOpenFile": "a lock",
	"setup.go: Lock":           "a lock, which the process keeps",
	"store.go: open":           "an empty file, which SQLite opens again",
	"setup.go: openTerminal":   "questions on the terminal",
}

// TestWrittenFilesAreClosedWithCare finds files that are written and closed without a look at the
// error, which can be the first and only word about a full or broken disk. The linter errcheck
// cannot tell them from files that are read, so .golangci.yml leaves out all of them.
//
// It knows a file by the variable that os.OpenFile and the like return it in, and wants one look
// at what Close returns in the same function.
func TestWrittenFilesAreClosedWithCare(t *testing.T) {
	unused := map[string]bool{}
	for name := range mayStayUnlooked {
		unused[name] = true
	}
	files := 0
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join("..", "..", dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			files++
			for _, name := range closedBlindly(file) {
				name = filepath.Base(path) + ": " + name
				if delete(unused, name); mayStayUnlooked[name] == "" {
					t.Errorf("%s writes a file and does not look at what Close returns", name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 100 {
		t.Errorf("only %d files were looked at", files)
	}
	for name := range unused {
		t.Errorf("%s is not needed in mayStayUnlooked", name)
	}
}

// closedBlindly returns the functions of a file that open one for writing, and never use what its
// Close returns.
func closedBlindly(file *ast.File) (names []string) {
	for _, decl := range file.Decls {
		f, ok := decl.(*ast.FuncDecl)
		if !ok || f.Body == nil {
			continue
		}
		opened, closed := []string{}, map[string]bool{}
		blind := map[ast.Node]bool{}
		ast.Inspect(f.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ExprStmt:
				blind[n.X] = true
			case *ast.DeferStmt:
				blind[n.Call] = true
			case *ast.ReturnStmt:
				if slices.ContainsFunc(n.Results, opensForWriting) {
					opened = append(opened, "")
				}
			case *ast.AssignStmt:
				if len(n.Rhs) == 1 && opensForWriting(n.Rhs[0]) {
					opened = append(opened, nameOf(n.Lhs[0]))
				}
				if slices.ContainsFunc(n.Lhs, func(e ast.Expr) bool { return nameOf(e) != "_" }) {
					return true
				}
				for _, e := range n.Rhs {
					blind[e] = true
				}
			case *ast.CallExpr:
				if s, ok := n.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Close" && !blind[n] {
					closed[nameOf(s.X)] = true
				}
			}
			return true
		})
		if slices.ContainsFunc(opened, func(name string) bool { return !closed[name] }) {
			names = append(names, f.Name.Name)
		}
	}
	return names
}

// nameOf returns the name of a variable, or of a field without what it belongs to.
func nameOf(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// opensForWriting reports whether an expression opens a file for more than reading.
func opensForWriting(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	switch nameOf(call.Fun) {
	case "Create", "CreateTemp":
		return true
	case "OpenFile":
		reads := false
		ast.Inspect(call, func(n ast.Node) bool {
			name, ok := n.(*ast.SelectorExpr)
			reads = reads || ok && name.Sel.Name == "O_RDONLY"
			return true
		})
		return !reads
	}
	return false
}

func TestClosedBlindly(t *testing.T) {
	const open = `f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o600); `
	for body, want := range map[string]bool{
		open + `defer f.Close(); g(f)`:                                    true,
		open + `g(f); f.Close()`:                                          true,
		open + `g(f); _ = f.Close()`:                                      true,
		open + `g(f)`:                                                     true,
		open + `defer f.Close(); g(f); return f.Close()`:                  false,
		open + `if err := f.Close(); err != nil { return err }`:           false,
		open + `return errors.Join(g(f), f.Close())`:                      false,
		open + `defer func() { err = errors.Join(err, f.Close()) }()`:     false,
		open + `r := g(); return r.Close()`:                               true,
		`w.out, err = root.Create(p); w.out.Close()`:                      true,
		`return os.OpenFile(p, os.O_RDWR, 0)`:                             true,
		`f, err := os.OpenFile(p, os.O_RDONLY|os.O_CREATE, 0); f.Close()`: false,
		`f, err := os.Open(p); defer f.Close()`:                           false,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x; func f() error { "+body+" }", parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if got := closedBlindly(file); (len(got) > 0) != want {
			t.Errorf("%s: %q", body, got)
		}
	}
}
