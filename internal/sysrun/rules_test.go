package sysrun

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun/internal/disk"
)

// ruleExceptions lists the files that may break a rule of
// TestOnlySysrunStartsProcesses, by path from the root of the repo, with the
// reason. Keep it as short as possible.
var ruleExceptions = map[string]string{
	"cmd/simple-panel/cronrun.go": "runs the command of a cron job in bash, as the site user",
	"scripts/install_test.go":     `pipes install.sh into bash, as "curl | sudo bash" does; no -c`,
}

// TestOnlySysrunStartsProcesses enforces these rules for every Go file in the
// repo, whatever its build tags:
//
//   - only internal/sysrun starts processes; tests in test/vm may too,
//   - nothing passes -c to a shell;
//   - nothing but tests imports the test helper of this package;
//   - tests write programs with sysruntest.WriteProgram, or a start of them
//     fails now and then.
//
// It is a safety net against mistakes and not a proof. It knows string literals
// and names that are set to one within the same package. A shell goes unnoticed
// if its path is computed, comes from another package or a struct field, or if
// it is passed apart from the -c, unless it becomes the Path of a Cmd.
func TestOnlySysrunStartsProcesses(t *testing.T) {
	root := filepath.Join("..", "..")
	packages := map[string]map[string]*ast.File{} // directory -> file -> syntax
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || rel == "dist") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := path.Dir(rel)
		if packages[dir] == nil {
			packages[dir] = map[string]*ast.File{}
		}
		packages[dir][rel] = file
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if packages["internal/sysrun"]["internal/sysrun/run.go"] == nil {
		t.Fatal("the walk did not find internal/sysrun/run.go")
	}
	for _, files := range packages {
		names := stringValues(files)
		for rel, file := range files {
			if _, ok := ruleExceptions[rel]; ok {
				continue
			}
			var found []violation
			if !mayStartProcesses(rel) {
				found = processStarts(file)
			}
			found = append(found, testHelpers(rel, file)...)
			if strings.HasSuffix(rel, "_test.go") {
				found = append(found, programWrites(file)...)
			}
			for _, v := range append(found, shellCommands(file, names)...) {
				t.Errorf("%s: %s", fset.Position(v.pos), v.what)
			}
		}
	}
}

// testHelpers finds imports that only tests may have: sysruntest can stop package sysrun from
// writing files to the disk for certain.
func testHelpers(rel string, file *ast.File) (found []violation) {
	if strings.HasSuffix(rel, "_test.go") || strings.HasPrefix(rel, "internal/sysrun/") {
		return nil
	}
	for _, i := range file.Imports {
		if strings.HasPrefix(i.Path.Value, `"github.com/robsonek/simple-panel/internal/sysrun/`) {
			found = append(found, violation{i.Pos(), "imports " + i.Path.Value + ", which is for tests"})
		}
	}
	return found
}

// programWrites finds calls of os.WriteFile that make a file executable. It goes by the mode, so one that comes from a
// variable is not found.
func programWrites(file *ast.File) (found []violation) {
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 3 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "WriteFile" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "os" {
			return true
		}
		if mode, ok := call.Args[2].(*ast.BasicLit); ok {
			if bits, err := strconv.ParseUint(mode.Value, 0, 32); err == nil && bits&0o111 != 0 {
				found = append(found, violation{call.Pos(), "os.WriteFile writes a program, which has to be sysruntest.WriteProgram"})
			}
		}
		return true
	})
	return found
}

func mayStartProcesses(rel string) bool {
	return path.Dir(rel) == "internal/sysrun" ||
		path.Dir(rel) == "test/vm" && strings.HasSuffix(rel, "_test.go")
}

type violation struct {
	pos  token.Pos
	what string
}

// forbiddenImports exist to start processes, or allow it out of sight ("C").
var forbiddenImports = []string{"os/exec", "golang.org/x/sys/execabs", "C"}

// forbiddenNames start a process, or are the numbers of system calls that do.
var forbiddenNames = map[string]*regexp.Regexp{
	"os":                       regexp.MustCompile(`^StartProcess$`),
	"syscall":                  startsProcess,
	"golang.org/x/sys/unix":    startsProcess,
	"golang.org/x/sys/windows": startsProcess,
}

var startsProcess = regexp.MustCompile(`^(Exec|ForkExec|StartProcess|CreateProcess\w*|SYS_(EXECVE|EXECVEAT|FORK|VFORK|CLONE|CLONE3|POSIX_SPAWN))$`)

func processStarts(file *ast.File) []violation {
	var found []violation
	imported := map[string]string{} // local name -> import path
	for _, spec := range file.Imports {
		p, _ := strconv.Unquote(spec.Path.Value)
		if slices.Contains(forbiddenImports, p) {
			found = append(found, violation{spec.Pos(), "import of " + p + " outside internal/sysrun"})
		}
		if forbiddenNames[p] == nil {
			continue
		}
		name := path.Base(p)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "." {
			found = append(found, violation{spec.Pos(), "dot import of " + p + " hides calls that start processes"})
		}
		imported[name] = p
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok {
			if p := imported[pkg.Name]; p != "" && forbiddenNames[p].MatchString(sel.Sel.Name) {
				found = append(found, violation{sel.Pos(), p + "." + sel.Sel.Name + " outside internal/sysrun"})
			}
		}
		return true
	})
	return found
}

const shellNames = `(ba|da|k|mk|z|c|tc|a|fi)?sh`

var (
	shellPattern       = regexp.MustCompile(`^(/\S*/)?` + shellNames + `$`)
	commandFlagPattern = regexp.MustCompile(`^-[a-zA-Z]*c[a-zA-Z]*$`)
	commandLinePattern = regexp.MustCompile(`(^|[\s/])` + shellNames + `\s+(-\S+\s+)*-[a-zA-Z]*c\b`)
)

// shellCommands finds shells that are given a command:
//
//	f("/bin/sh", "-c", x), f("sh", []string{"-c", x})   arguments in a row
//	Cmd{Path: "/bin/sh"}, c.Path = "/bin/sh"            any Cmd that runs a shell
//	"sh -c ..."                                         one string
//
// A Cmd is reported whatever its Args are, because they may be set elsewhere.
// Constants and variables count as their value if names has it.
func shellCommands(file *ast.File, names map[string][]string) []violation {
	var found []violation
	matches := func(e ast.Expr, p *regexp.Regexp) bool {
		return slices.ContainsFunc(values(e, names), p.MatchString)
	}
	checkPath := func(e ast.Expr) {
		if matches(e, shellPattern) {
			found = append(found, violation{e.Pos(), "a Cmd runs a shell"})
		}
	}
	// checkRow looks for a shell with -c anywhere after it.
	checkRow := func(row []ast.Expr) {
		row = flatten(row)
		for i, e := range row {
			if !matches(e, shellPattern) {
				continue
			}
			// useradd --shell /bin/bash -c comment
			if i > 0 && slices.ContainsFunc(values(row[i-1], names), func(s string) bool { return s == "-s" || s == "--shell" }) {
				continue
			}
			if slices.ContainsFunc(row[i+1:], func(arg ast.Expr) bool { return matches(arg, commandFlagPattern) }) {
				found = append(found, violation{e.Pos(), "a shell is given a command with -c"})
				return
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			checkRow(n.Args)
		case *ast.CompositeLit:
			checkRow(n.Elts)
			for i, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Path" {
						checkPath(kv.Value)
					}
				} else if i == 0 && isCmd(n.Type) {
					checkPath(e)
				}
			}
		case *ast.AssignStmt:
			for i, left := range n.Lhs {
				if sel, ok := left.(*ast.SelectorExpr); ok && sel.Sel.Name == "Path" && len(n.Lhs) == len(n.Rhs) {
					checkPath(n.Rhs[i])
				}
			}
		case *ast.BasicLit:
			if slices.ContainsFunc(values(n, nil), commandLinePattern.MatchString) {
				found = append(found, violation{n.Pos(), "a command line runs a shell with -c"})
			}
		}
		return true
	})
	return found
}

// isCmd reports whether a type is written as Cmd or pkg.Cmd.
func isCmd(typ ast.Expr) bool {
	if sel, ok := typ.(*ast.SelectorExpr); ok {
		typ = sel.Sel
	}
	id, ok := typ.(*ast.Ident)
	return ok && id.Name == "Cmd"
}

// flatten replaces every []string literal in row by its elements.
func flatten(row []ast.Expr) []ast.Expr {
	var flat []ast.Expr
	for _, e := range row {
		if list, ok := e.(*ast.CompositeLit); ok {
			if array, ok := list.Type.(*ast.ArrayType); ok {
				if elem, ok := array.Elt.(*ast.Ident); ok && elem.Name == "string" {
					flat = append(flat, list.Elts...)
					continue
				}
			}
		}
		flat = append(flat, e)
	}
	return flat
}

// values returns the strings that e is known to stand for.
func values(e ast.Expr, names map[string][]string) []string {
	switch e := e.(type) {
	case *ast.BasicLit:
		if s, err := strconv.Unquote(e.Value); err == nil && e.Kind == token.STRING {
			return []string{s}
		}
	case *ast.Ident:
		return names[e.Name]
	}
	return nil
}

// stringValues collects every name in a package that is set to a string
// literal, regardless of scope.
func stringValues(files map[string]*ast.File) map[string][]string {
	names := map[string][]string{}
	add := func(name, value ast.Expr) {
		if id, ok := name.(*ast.Ident); ok {
			names[id.Name] = append(names[id.Name], values(value, nil)...)
		}
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, v := range n.Values {
					add(n.Names[i], v)
				}
			case *ast.AssignStmt:
				if len(n.Lhs) == len(n.Rhs) {
					for i, v := range n.Rhs {
						add(n.Lhs[i], v)
					}
				}
			}
			return true
		})
	}
	return names
}

func TestRuleChecksNoticeViolations(t *testing.T) {
	// Split so that this file does not break the rule itself.
	const c = "-" + "c"
	bad := []string{
		`import "os/exec"`,
		`import run "os/exec"`,
		`import _ "golang.org/x/sys/execabs"`,
		`import "C"`,
		`import "os"; var f = os.StartProcess`,
		`import "syscall"; func f() { syscall.Exec("/bin/true", nil, nil) }`,
		`import s "syscall"; var f = s.ForkExec`,
		`import . "syscall"`,
		`import "golang.org/x/sys/unix"; var f = unix.Exec`,
		`import "golang.org/x/sys/unix"; const n = unix.SYS_EXECVE`,
		`var x = f("/bin/sh", "` + c + `", cmd)`,
		`var x = f(ctx, "bash", "-l` + c[1:] + `", cmd)`,
		`var x = f("bash", "-o", "pipefail", "` + c + `", cmd)`,
		`var x = []string{"env", "A=1", "/usr/bin/zsh", "` + c + `", cmd}`,
		`var x = Cmd{Path: "/bin/sh", Args: []string{"` + c + `", cmd}}`,
		`const shell = "/bin/sh"; var x = Cmd{Path: shell, Args: []string{"` + c + `", cmd}}`,
		`const flag = "` + c + `"; var x = Cmd{Path: "/bin/sh", Args: []string{flag, cmd}}`,
		`func g() { shell := "/bin/dash"; f(shell, "` + c + `", cmd) }`,
		`var x = Cmd{Path: "/bin/sh", Args: args}`,
		`var x = Cmd{Path: "/bin/sh"}`,
		`var x = Cmd{Path: "/bin/sh", Args: []string{"script"}}`,
		`var x = Cmd{"/bin/sh", nil, nil, nil, nil, nil}`,
		`var x = Cmd{"/bin/sh", []string{"` + c + `", cmd}, nil, nil, nil, nil}`,
		`var x = run(ctx, "/bin/sh", []string{"` + c + `", cmd})`,
		`func g() { c := Cmd{Path: "/bin/sh"}; c.Args = []string{"` + c + `", cmd} }`,
		`func g() { var c Cmd; c.Path = "/bin/sh" }`,
		`var x = "ExecStart=/bin/sh ` + c + ` true"`,
		`var x = "sh -e ` + c + ` true"`,
		`import "os"; var x = os.WriteFile(p, []byte("#!/bin/true"), 0o755)`,
		`import "os"; var x = os.WriteFile(p, nil, 0700)`,
	}
	good := []string{
		`import "os"; var f = os.Getpid`,
		`import "syscall"; const n = syscall.SIGKILL`,
		`type T struct{}; func (T) Exec() {}; func f(syscall T) { syscall.Exec() }`,
		`var x = f("/usr/sbin/nginx", "-t", "` + c + `", conf)`,
		`var x = []string{"-s", "/bin/bash", "` + c + `", comment}`,
		`var x = []string{"` + c + `", comment, "/bin/bash"}`,
		`var x = Cmd{Path: "/usr/bin/tar", Args: args}`,
		`var x = run(ctx, "/usr/sbin/useradd", []string{"-s", "/bin/bash", "` + c + `", comment})`,
		`var x = "crash -course"`,
		`import "os"; var x = os.WriteFile(p, nil, 0o644)`,
		`var x = sysruntest.WriteProgram(p, nil, 0o755)`,
	}
	check := func(src string) string {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x; "+src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		found := append(processStarts(file), shellCommands(file, stringValues(map[string]*ast.File{"x.go": file}))...)
		found = append(found, programWrites(file)...)
		return fmt.Sprint(found)
	}
	for _, src := range bad {
		if check(src) == "[]" {
			t.Errorf("not noticed: %s", src)
		}
	}
	for _, src := range good {
		if got := check(src); got != "[]" {
			t.Errorf("wrongly reported: %s: %s", src, got)
		}
	}
	for rel, want := range map[string]bool{
		"internal/sysrun/run.go":             true,
		"internal/sysrun/sysruntest/fake.go": false,
		"internal/agent/site.go":             false,
		"test/vm/smoke_test.go":              true,
		"test/vm/helper.go":                  false,
	} {
		if mayStartProcesses(rel) != want {
			t.Errorf("mayStartProcesses(%q) = %v, want %v", rel, !want, want)
		}
	}
}

func TestTheProgramCannotLeaveOutSync(t *testing.T) {
	const text = `package x
import _ "github.com/robsonek/simple-panel/internal/sysrun/sysruntest"`
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", text, 0)
	if err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]int{"internal/agent/x.go": 1, "cmd/simple-panel/x.go": 1, "internal/agent/x_test.go": 0} {
		if got := testHelpers(rel, file); len(got) != want {
			t.Errorf("%s: %d violations", rel, len(got))
		}
	}
	// The tests of this package do not leave it out.
	if reflect.ValueOf(disk.Sync).Pointer() != reflect.ValueOf((*os.File).Sync).Pointer() {
		t.Error("files are not written to the disk for certain")
	}
}
