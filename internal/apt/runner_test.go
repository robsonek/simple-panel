package apt

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// changers are all places in the program that are about changing packages, and why each is right.
// Everything that can run scripts of packages needs a Runner, which a plain one is not, so what is
// left to look for is who makes one, and who starts the programs without this package. Before you add
// one: does it hold off a restart of MariaDB while a dump or a restore needs it?
var changers = map[string]string{
	"internal/agent/databaselock.go: a Runner": "holds databaseLock",

	"internal/agent/updates.go: /usr/bin/unattended-upgrade": "only looks whether it is there",
	"internal/setup/result.go: /usr/bin/apt-get":             "asks which sources it uses",
	"internal/setup/preflight.go: /usr/bin/dpkg":             "asks for the architecture",
	"internal/sysrun/sysruntest/fake.go: a Runner":           "for tests, and nothing else may import it",
	"internal/apt/install.go: /usr/bin/dpkg":                 "the constant, for configurePending and Changes",
	"internal/apt/install.go: /usr/bin/apt-get":              "the constant",
	"internal/apt/install.go: runs dpkg in configurePending": "through run",
	"internal/apt/install.go: runs aptGet in aptGet":         "through run",
	"internal/apt/pending.go: runs aptGet in simulate":       "with -s",
	"internal/apt/repo.go: runs aptGet in checkSources":      "indextargets, which prints a list",
}

func takesCmd(f *ast.FuncDecl) bool {
	return slices.ContainsFunc(f.Type.Params.List, func(p *ast.Field) bool {
		s, ok := p.Type.(*ast.SelectorExpr)
		return ok && s.Sel.Name == "Cmd"
	})
}

func TestWhoCanChangePackages(t *testing.T) {
	programs := []string{"/usr/bin/apt", "/usr/bin/apt-get", "/usr/bin/aptitude", "/usr/bin/dpkg", "/usr/bin/unattended-upgrade", "/usr/sbin/dpkg-reconfigure", "/usr/bin/dpkg-reconfigure"}
	found := map[string]bool{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join("../..", dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel("../..", path)
			if err != nil {
				return err
			}
			for _, decl := range file.Decls {
				in := ""
				if f, ok := decl.(*ast.FuncDecl); ok {
					if in = f.Name.Name; in == "Change" && f.Recv != nil && takesCmd(f) {
						found[rel+": a Runner"] = true
					}
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.BasicLit:
						if text, err := strconv.Unquote(n.Value); err == nil && slices.Contains(programs, text) {
							found[rel+": "+text] = true
						}
					case *ast.KeyValueExpr:
						key, _ := n.Key.(*ast.Ident)
						value, _ := n.Value.(*ast.Ident)
						if key != nil && value != nil && key.Name == "Path" && (value.Name == "aptGet" || value.Name == "dpkg") {
							found[rel+": runs "+value.Name+" in "+in] = true
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, what := range slices.Sorted(maps.Keys(found)) {
		if changers[what] == "" {
			t.Errorf("%s is new: packages could be changed without sparing MariaDB, see changers", what)
		}
	}
	for what := range changers {
		if !found[what] {
			t.Errorf("%s is gone, take it out of the list", what)
		}
	}
}
