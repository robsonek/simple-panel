// Package plan knows the tests for the VMs from their code: what each of them needs, and how to share all of them among several computers.
package plan

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
)

// Declared is a function, method, variable or constant of the tests for the VMs, with what it mentions.
type Declared struct {
	mentions []string // names of others; those of methods and fields begin with a dot
	texts    []string
}

func (d *Declared) add(node ast.Node, imports map[string]bool) {
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); !ok || !imports[x.Name] {
				d.mentions = append(d.mentions, "."+n.Sel.Name)
				ast.Inspect(n.X, func(x ast.Node) bool { return d.leaf(x, imports) })
			}
			return false
		default:
			return d.leaf(n, imports)
		}
	})
}

// leaf notes one name or text, and has a selector looked at by add.
func (d *Declared) leaf(n ast.Node, imports map[string]bool) bool {
	switch n := n.(type) {
	case *ast.SelectorExpr:
		d.add(n, imports)
		return false
	case *ast.Ident:
		d.mentions = append(d.mentions, n.Name)
	case *ast.BasicLit:
		if text, err := strconv.Unquote(n.Value); err == nil && n.Kind == token.STRING {
			d.texts = append(d.texts, text)
		}
	}
	return true
}

// Read reads the code of the tests for the VMs, which are in dir.
func Read(dir string) (map[string]*Declared, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	all := map[string]*Declared{}
	of := func(name string) *Declared {
		if all[name] == nil {
			all[name] = &Declared{}
		}
		return all[name]
	}
	for _, name := range files {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		if len(file.Comments) == 0 || file.Comments[0].List[0].Text != "//go:build vm" {
			continue
		}
		imports := map[string]bool{}
		for _, one := range file.Imports {
			path, _ := strconv.Unquote(one.Path.Value)
			imports[path[strings.LastIndex(path, "/")+1:]] = true
		}
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				name := decl.Name.Name
				if decl.Recv != nil {
					name = "." + name
				}
				of(name).add(decl.Body, imports)
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					values, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range values.Names {
						if i < len(values.Values) {
							of(name.Name).add(values.Values[i], imports)
						}
					}
				}
			}
		}
	}
	return all, nil
}

// Used returns the names of all that a test mentions, and all that these mention, and the texts in them.
func Used(all map[string]*Declared, test string) (names map[string]bool, texts []string) {
	names = map[string]bool{}
	for next := []string{test}; len(next) > 0; {
		name := next[0]
		next = next[1:]
		if names[name] || all[name] == nil {
			continue
		}
		names[name] = true
		next = append(next, all[name].mentions...)
		texts = append(texts, all[name].texts...)
	}
	return names, texts
}
