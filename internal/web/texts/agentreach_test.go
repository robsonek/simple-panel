package texts_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// begun are the functions with which everything begins whose errors the panel gets to know, next to what the program of the agent calls:
// the operations, and the commands that the agent starts in a service of their own, which hand on what they say. Whatever only another
// command of root calls never reaches a page.
var begun = []string{"agent.Register", "agent.New", "agent.RunBackups", "agent.RunBackup", "agent.Restore", "agent.NetworkInBackup", "agent.RunUpdates"}

// reached returns all functions that these begin with call, or hand on.
func (c *agentCode) reached(t *testing.T, program string) map[*ast.FuncDecl]bool {
	t.Helper()
	all := map[*ast.FuncDecl]bool{}
	var next []*ast.FuncDecl
	take := func(found []*ast.FuncDecl) {
		for _, f := range found {
			if !all[f] {
				all[f] = true
				next = append(next, f)
			}
		}
	}
	file, err := parser.ParseFile(c.files, filepath.FromSlash(program), nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok && c.print(s.X) == "a" {
			take(c.funcs["agent."+s.Sel.Name])
		}
		return true
	})
	for name, found := range c.funcs { // the way of an answer to the panel, and what that makes of it
		if strings.HasPrefix(name, "rpc.") || strings.HasPrefix(name, "jobs.") {
			take(found)
		}
	}
	for _, name := range begun {
		if len(c.funcs[name]) == 0 {
			t.Errorf("there is no function %s", name)
		}
		take(c.funcs[name])
	}
	for len(next) > 0 {
		f := next[0]
		next = next[1:]
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if from, ok := n.X.(*ast.Ident); ok && len(c.funcs[from.Name+"."+n.Sel.Name]) > 0 {
					take(c.funcs[from.Name+"."+n.Sel.Name])
				} else {
					take(c.methods(c.of[f]+"."+n.Sel.Name, ""))
				}
			case *ast.Ident: // a function, or a type whose errors it makes
				take(slices.DeleteFunc(slices.Clone(c.funcs[c.of[f]+"."+n.Name]), func(d *ast.FuncDecl) bool { return d.Recv != nil }))
				take(c.methods(c.of[f]+".Error", n.Name))
			}
			return true
		})
	}
	return all
}

// givenTo returns what the calls of each function give for its parameters, by their names.
func (c *agentCode) givenTo(reached map[*ast.FuncDecl]bool) map[*ast.FuncDecl]map[string][]string {
	all := map[*ast.FuncDecl]map[string][]string{}
	for from := range reached {
		ast.Inspect(from, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := c.print(call.Fun)
			found := c.funcs[c.of[from]+"."+name[strings.LastIndex(name, ".")+1:]]
			if len(found) != 1 || call.Ellipsis != token.NoPos {
				return true
			}
			i := 0
			for _, field := range found[0].Type.Params.List {
				for _, param := range field.Names {
					if kind, ok := field.Type.(*ast.Ident); ok && kind.Name == "string" && i < len(call.Args) {
						if all[found[0]] == nil {
							all[found[0]] = map[string][]string{}
						}
						ways := all[found[0]][param.Name]
						for _, way := range c.says(reading{pkg: c.of[from], in: from}, call.Args[i]) {
							if way != cause && !strings.Contains(way, " ") { // a name, a path or a unit, of which it does not matter which one it is
								way = gap
							}
							ways = append(ways, way)
						}
						slices.Sort(ways)
						all[found[0]][param.Name] = slices.Compact(ways)
					}
					i++
				}
			}
			return true
		})
	}
	return all
}

// methods returns those with a name, of one type or of all.
func (c *agentCode) methods(name, of string) []*ast.FuncDecl {
	return slices.DeleteFunc(slices.Clone(c.funcs[name]), func(d *ast.FuncDecl) bool {
		return d.Recv == nil || of != "" && strings.TrimPrefix(c.print(d.Recv.List[0].Type), "*") != of
	})
}

// refusals returns what the errors say that the panel gets to know: of rpc.Conflict, rpc.Invalid, rpc.Failed and rpc.Error, and of the
// types of errors of the agent. Where a function hands on a parameter, it is what its callers give.
func (c *agentCode) refusals(t *testing.T, program string) (all []saying) {
	reached := c.reached(t, program)
	given := c.givenTo(reached)
	handsOn := map[string]int{"rpc.Conflict": 0, "rpc.Invalid": 0, "rpc.Failed": 0, "q.store.FinishJob": 3}
	type place struct {
		in *ast.FuncDecl
		at ast.Expr
	}
	for name, value := range c.vars { // errors that are always the same
		if !strings.HasPrefix(name, "rpc.") {
			if call, ok := value.(*ast.CallExpr); ok {
				if i, ok := handsOn[c.print(call.Fun)]; ok {
					pkg, _, _ := strings.Cut(name, ".")
					all = append(all, saying{name, c.print(call.Args[i]), c.says(reading{pkg: pkg}, call.Args[i])})
				}
			}
			continue
		}
		ast.Inspect(value, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if c.print(n.Key) == "Message" {
					all = append(all, saying{name, c.print(n.Value), c.says(reading{pkg: "rpc"}, n.Value)})
				}
			case *ast.CallExpr:
				if c.print(n.Fun) == "Invalid" {
					all = append(all, saying{name, c.print(n.Args[0]), c.says(reading{pkg: "rpc"}, n.Args[0])})
				}
			}
			return true
		})
	}
	seen := map[place]bool{}
	for more := true; more; {
		more = false
		for f := range reached {
			name := c.of[f] + "." + f.Name.Name
			r := reading{pkg: c.of[f], in: f, given: given[f]}
			add := func(e ast.Expr) {
				if seen[place{f, e}] {
					return
				}
				seen[place{f, e}] = true
				if given, ok := e.(*ast.Ident); ok {
					if i := parameter(f.Type, given.Name); i >= 0 && f.Recv == nil && len(written(f, given)) == 0 {
						handsOn[name], more = i, true
						return
					}
				}
				ways := c.says(r, e)
				all = append(all, saying{name, c.print(e), ways})
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					called := c.print(n.Fun)
					if i, ok := handsOn[called]; ok && i < len(n.Args) {
						add(n.Args[i])
					} else if i, ok := handsOn[c.of[f]+"."+called]; ok && i < len(n.Args) {
						add(n.Args[i])
					}
				case *ast.CompositeLit:
					if kind := c.print(n.Type); kind != "rpc.Error" && (kind != "Error" || c.of[f] != "rpc") {
						break
					}
					for _, e := range n.Elts {
						if pair, ok := e.(*ast.KeyValueExpr); ok && c.print(pair.Key) == "Message" {
							add(pair.Value)
						}
					}
				}
				return true
			})
			if f.Name.Name == "Error" && f.Recv != nil && !seen[place{f, nil}] {
				seen[place{f, nil}] = true
				below(f.Body, func(back *ast.ReturnStmt) { add(back.Results[0]) })
			}
		}
	}
	return all
}
