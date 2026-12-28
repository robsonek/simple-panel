//go:build !vm

package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// batch is one run of run.sh.
type batch struct {
	base  string
	tests []string
}

// listsOfTheMakefile returns what the targets of the Makefile run that have a list of tests. make says it itself.
func listsOfTheMakefile(t *testing.T) map[string][]batch {
	t.Helper()
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	lists := map[string][]batch{}
	for _, target := range regexp.MustCompile(`(?m)^(vm-[\w-]*security):`).FindAllStringSubmatch(string(makefile), -1) {
		cmd := exec.Command("make", "-n", "-C", "../..", target[1])
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")} // without what "make check" has set
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", target[1], err, out)
		}
		for _, run := range regexp.MustCompile(`(?m)^RUN='([^']*)' BASE='(\w+)' .*test/vm/run\.sh test$`).FindAllStringSubmatch(string(out), -1) {
			lists[target[1]] = append(lists[target[1]], batch{run[2], strings.Fields(run[1])})
		}
		if len(lists[target[1]]) == 0 {
			t.Errorf("%s runs nothing:\n%s", target[1], out)
		}
	}
	if len(lists) < 4 {
		t.Fatalf("only %d lists: %v", len(lists), slices.Collect(maps.Keys(lists)))
	}
	return lists
}

// declared is a function, method, variable or constant of the tests for the VMs, with what it mentions.
type declared struct {
	mentions []string // names of others; those of methods and fields begin with a dot
	texts    []string
}

func (d *declared) add(node ast.Node, imports map[string]bool) {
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
func (d *declared) leaf(n ast.Node, imports map[string]bool) bool {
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

// testsForVMs reads the code of the tests for the VMs.
func testsForVMs(t *testing.T) map[string]*declared {
	t.Helper()
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]*declared{}
	of := func(name string) *declared {
		if all[name] == nil {
			all[name] = &declared{}
		}
		return all[name]
	}
	for _, name := range files {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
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
	return all
}

// used returns the names of all that a test mentions, and all that these mention, and the texts in them.
func used(all map[string]*declared, test string) (names map[string]bool, texts []string) {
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

// sent has the files that run.sh only gives to tests with certain words in their names.
var sent = []string{"simple-panel_old.deb", "simple-panel_new.deb", "simple-panel_released-", "repos.tar", "pebble", "versitygw"}

// A name that is wrong, or a test that does not get what it needs, would otherwise only be found by a run that takes most of an hour,
// for the release after its tag was pushed.
func TestTheListsOfTheMakefile(t *testing.T) {
	all := testsForVMs(t)
	var tests []string
	for name := range all {
		if strings.HasPrefix(name, "Test") {
			tests = append(tests, name)
		}
	}
	base := map[string]string{}
	for target, batches := range listsOfTheMakefile(t) {
		seen := map[string]bool{}
		for _, batch := range batches {
			for _, name := range batch.tests {
				if seen[name] {
					t.Errorf("%s has %s twice", target, name)
				}
				seen[name] = true
				// run.sh takes it for a pattern.
				pattern, err := regexp.Compile(name)
				if err != nil {
					t.Fatal(err)
				}
				if found := slices.DeleteFunc(slices.Clone(tests), func(test string) bool { return !pattern.MatchString(test) }); len(found) != 1 || found[0] != name {
					t.Errorf("%s has %s, which are the tests %q", target, name, found)
					continue
				}
				if former := base[name]; former != "" && former != batch.base {
					t.Errorf("%s has BASE=%s for %s, and another list BASE=%s", target, batch.base, name, former)
				}
				base[name] = batch.base
			}
		}
	}
	for name, base := range base {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			names, texts := used(all, name)
			if names["needWebBase"] && base != "web" || names["needCleanBase"] && base != "clean" {
				t.Errorf("BASE=%s is the wrong one", base)
			}
			out, status, calls := runScript(t, "1", name, false)
			if status != 0 {
				t.Fatalf("status %d, output:\n%s", status, out)
			}
			for _, file := range sent {
				needs := slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, "/tmp/"+file) })
				if needs && !strings.Contains(calls, "/"+file) {
					t.Errorf("it uses /tmp/%s, and run.sh does not give it that: see needs_packages and those after it", file)
				}
			}
		})
	}
}
