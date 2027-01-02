package texts_test

import (
	"cmp"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/web/texts"
)

// agentCode is the source of what the agent says. It finds out which sentences an expression can be, as far as that can be read:
// constants, what fmt.Sprintf and + put together, the variables of a function with all that it ever writes into them, and the
// functions that it calls. What else there is in a sentence, such as a name, is a gap.
type agentCode struct {
	files    *token.FileSet
	consts   map[string]string // by package and name
	vars     map[string]ast.Expr
	literals map[string]bool // all strings
	funcs    map[string][]*ast.FuncDecl
	of       map[*ast.FuncDecl]string // its package
}

// gap stands for a value, cause for one that is the words of an error, which can only be a reason, and nothing for one that is not there in
// some cases.
const (
	gap     = "\x00"
	cause   = "\x01"
	nothing = "\x02"
)

// mostWays is how many sentences an expression can be, and mostCalls how many functions deep it is looked for.
const (
	mostWays  = 400
	mostCalls = 6
)

func readAgentCode(t *testing.T, packages ...string) *agentCode {
	t.Helper()
	c := &agentCode{token.NewFileSet(), map[string]string{}, map[string]ast.Expr{}, map[string]bool{}, map[string][]*ast.FuncDecl{}, map[*ast.FuncDecl]string{}}
	var consts []func() bool
	for _, name := range packages {
		paths, err := filepath.Glob("../../" + name + "/*.go")
		if err != nil || len(paths) == 0 {
			t.Fatal(name, err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(c.files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if words, ok := n.(*ast.BasicLit); ok && words.Kind == token.STRING {
					c.literals[c.says(reading{}, words)[0]] = true
				}
				return true
			})
			for _, d := range file.Decls {
				switch d := d.(type) {
				case *ast.FuncDecl:
					c.funcs[name+"."+d.Name.Name] = append(c.funcs[name+"."+d.Name.Name], d)
					c.of[d] = name
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						v, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for i, value := range v.Values {
							if c.vars[name+"."+v.Names[i].Name] = value; d.Tok != token.CONST {
								continue
							}
							consts = append(consts, func() bool {
								key, said := name+"."+v.Names[i].Name, c.says(reading{pkg: name}, value)
								if c.consts[key] != "" || len(said) != 1 || said[0] == "" || strings.Contains(said[0], gap) {
									return false
								}
								c.consts[key] = said[0]
								return true
							})
						}
					}
				}
			}
		}
	}
	for more := true; more; { // one can name another that comes later
		more = false
		for _, read := range consts {
			more = read() || more
		}
	}
	return c
}

// reading is where an expression is: in which function, and with what for its parameters.
type reading struct {
	pkg   string
	in    *ast.FuncDecl
	given map[string][]string
	depth int
	busy  []string // the variables that are being looked at
}

var unknown = []string{gap}

// says returns what an expression can be.
func (c *agentCode) says(r reading, e ast.Expr) []string {
	switch e := e.(type) {
	case *ast.BasicLit:
		if words, err := strconv.Unquote(e.Value); err == nil && e.Kind == token.STRING {
			return []string{words}
		}
	case *ast.ParenExpr:
		return c.says(r, e.X)
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			return both(c.inline(r, e.X), c.inline(r, e.Y))
		}
	case *ast.SelectorExpr:
		if from, ok := e.X.(*ast.Ident); ok && c.consts[from.Name+"."+e.Sel.Name] != "" {
			return []string{c.consts[from.Name+"."+e.Sel.Name]}
		}
	case *ast.IndexExpr: // of a map that is written out
		if list, ok := ast.Unparen(c.only(r, e.X)).(*ast.CompositeLit); ok {
			var all []string
			for _, one := range list.Elts {
				if pair, ok := one.(*ast.KeyValueExpr); ok {
					all = append(all, c.says(r, pair.Value)...)
				}
			}
			return orUnknown(all)
		}
	case *ast.Ident:
		return c.named(r, e)
	case *ast.CompositeLit: // a list of sentences
		var all []string
		for _, one := range e.Elts {
			all = append(all, c.says(r, one)...)
		}
		return orUnknown(all)
	case *ast.CallExpr:
		return c.called(r, e, 0)
	}
	return unknown
}

// inline is says for a part of a sentence. Whoever calls a function there takes what it returns, also if that is nothing.
func (c *agentCode) inline(r reading, e ast.Expr) []string {
	if call, ok := ast.Unparen(e).(*ast.CallExpr); ok {
		return c.calledInline(r, call, 0)
	}
	return c.says(r, e)
}

func orUnknown(all []string) []string {
	slices.Sort(all)
	if all = slices.Compact(all); len(all) == 0 || len(all) > mostWays {
		return unknown
	}
	return all
}

// both puts each of the first before each of the second.
func both(first, second []string) []string {
	if len(first)*len(second) > mostWays {
		return unknown
	}
	var all []string
	for _, a := range first {
		for _, b := range second {
			all = append(all, a+b)
		}
	}
	return orUnknown(all)
}

// only returns what a variable is if it is written once, and otherwise the expression itself.
func (c *agentCode) only(r reading, e ast.Expr) ast.Expr {
	if name, ok := e.(*ast.Ident); ok && r.in != nil {
		if all := written(r.in, name); len(all) == 1 && all[0].expr != nil && all[0].nth == 0 {
			return all[0].expr
		}
	}
	return e
}

// writing is a place where a function writes into a variable: an expression, or the nth result of a call.
type writing struct {
	expr ast.Expr
	nth  int
	adds bool // +=
}

// written returns where the variable of this name is written that counts at this place.
func written(in *ast.FuncDecl, at *ast.Ident) (all []writing) {
	is := func(e ast.Expr) bool { found, ok := e.(*ast.Ident); return ok && found.Name == at.Name }
	makes := func(s ast.Stmt) bool {
		switch s := s.(type) {
		case *ast.AssignStmt:
			return s.Tok == token.DEFINE && slices.ContainsFunc(s.Lhs, is)
		case *ast.DeclStmt:
			d, ok := s.Decl.(*ast.GenDecl)
			return ok && slices.ContainsFunc(d.Specs, func(spec ast.Spec) bool {
				v, ok := spec.(*ast.ValueSpec)
				return ok && slices.ContainsFunc(v.Names, func(name *ast.Ident) bool { return name.Name == at.Name })
			})
		}
		return false
	}
	var scope ast.Node = in // the innermost one around the place that has such a variable
	ast.Inspect(in, func(n ast.Node) bool {
		if n == nil || at.Pos() < n.Pos() || at.Pos() >= n.End() {
			return false
		}
		var own []ast.Stmt
		switch n := n.(type) {
		case *ast.IfStmt:
			own = []ast.Stmt{n.Init}
		case *ast.SwitchStmt:
			own = []ast.Stmt{n.Init}
		case *ast.BlockStmt:
			own = n.List
		case *ast.CaseClause:
			own = n.Body
		case *ast.RangeStmt:
			if n.Value != nil && is(n.Value) {
				scope = n
			}
		}
		if slices.ContainsFunc(own, makes) {
			scope = n
		}
		return true
	})
	ast.Inspect(scope, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, left := range n.Lhs {
				switch {
				case !is(left):
				case len(n.Lhs) == len(n.Rhs):
					all = append(all, writing{n.Rhs[i], 0, n.Tok == token.ADD_ASSIGN})
				default:
					all = append(all, writing{n.Rhs[0], i, false})
				}
			}
		case *ast.RangeStmt:
			if n.Value != nil && is(n.Value) {
				all = append(all, writing{})
			}
		case *ast.ValueSpec:
			for i, left := range n.Names {
				if is(left) && len(n.Values) == len(n.Names) {
					all = append(all, writing{n.Values[i], 0, false})
				}
			}
		}
		return true
	})
	return all
}

// named returns what a name stands for. A variable to which something is added can be there with it and without it.
func (c *agentCode) named(r reading, at *ast.Ident) []string {
	name, given := at.Name, r.given[at.Name]
	if name == "nil" {
		return []string{""}
	}
	if name == "err" {
		return []string{cause}
	}
	if r.in != nil && !slices.Contains(r.busy, name) {
		r.busy = append(slices.Clone(r.busy), name)
		all := append(slices.Clone(given), c.handed(r, at)...)
		for _, w := range written(r.in, at) {
			said := unknown
			if call, ok := w.expr.(*ast.CallExpr); ok {
				said = c.called(r, call, w.nth)
			} else if w.expr != nil && w.nth == 0 {
				said = c.says(r, w.expr)
			}
			if w.adds {
				said = append(both(all, said), all...)
			} else {
				said = append(said, all...)
			}
			all = orUnknown(said)
		}
		if len(all) > 0 {
			return all
		}
	}
	if given != nil {
		return given
	}
	if words := c.consts[r.pkg+"."+name]; words != "" {
		return []string{words}
	}
	if value := c.vars[r.pkg+"."+name]; value != nil {
		return c.says(reading{pkg: r.pkg, depth: r.depth}, value)
	}
	return unknown
}

// handed returns what the calls of a function within another one give for a parameter of it, or nil if the name is none.
func (c *agentCode) handed(r reading, at *ast.Ident) (all []string) {
	var within *ast.FuncLit
	called := ""
	ast.Inspect(r.in, func(n ast.Node) bool {
		if s, ok := n.(*ast.AssignStmt); ok && len(s.Lhs) == len(s.Rhs) {
			for i, e := range s.Rhs {
				if f, ok := e.(*ast.FuncLit); ok && f.Pos() < at.Pos() && at.Pos() < f.End() && parameter(f.Type, at.Name) >= 0 {
					within, called = f, c.print(s.Lhs[i])
				}
			}
		}
		return true
	})
	if within == nil {
		return nil
	}
	i := parameter(within.Type, at.Name)
	ast.Inspect(r.in, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && i < len(call.Args) && c.print(call.Fun) == called {
			all = append(all, c.says(r, call.Args[i])...)
		}
		return true
	})
	return orUnknown(all)
}

// parameter returns the number of a parameter, or -1.
func parameter(of *ast.FuncType, name string) int {
	i := 0
	for _, field := range of.Params.List {
		for _, one := range field.Names {
			if one.Name == name {
				return i
			}
			i++
		}
	}
	return -1
}

var verb = regexp.MustCompile(`%(\[(\d+)\])?[-+# 0]*\d*(\.\d+)?[a-zA-Z%]`)

// causes are functions that return the words of an error: of another program, or of an operation.
var causes = []string{"plain", "tail", "complaint", "commandComplaint", "why", "quoted", "Error"}

// called returns what the nth result of a call can be, but for nothing: whoever keeps the result looks whether there is anything.
func (c *agentCode) called(r reading, call *ast.CallExpr, nth int) []string {
	all := slices.DeleteFunc(c.calledInline(r, call, nth), func(way string) bool { return way == nothing })
	if len(all) == 0 {
		return []string{""}
	}
	return all
}

func (c *agentCode) calledInline(r reading, call *ast.CallExpr, nth int) []string {
	name, from := "", r.pkg
	switch f := call.Fun.(type) {
	case *ast.Ident:
		name = f.Name
	case *ast.SelectorExpr:
		name = f.Sel.Name
		if x, ok := f.X.(*ast.Ident); ok && (slices.Contains([]string{"fmt", "strings", "cmp", "errors", "rpc"}, x.Name) || c.funcs[x.Name+"."+name] != nil) {
			from = x.Name
		}
	}
	if f, ok := call.Fun.(*ast.SelectorExpr); ok && name == "Error" { // of a fixed error
		if fixed, ok := f.X.(*ast.Ident); ok && c.vars[r.pkg+"."+fixed.Name] != nil {
			return c.says(reading{pkg: r.pkg}, c.vars[r.pkg+"."+fixed.Name])
		}
	}
	switch from + "." + name {
	case "fmt.Sprintf", "fmt.Errorf":
		return c.formatted(r, call)
	case "strings.Join":
		ways := c.says(r, call.Args[0]) // a list is each of its elements
		if between := c.says(r, call.Args[1]); slices.Equal(ways, unknown) && strings.Contains(between[0], "and") {
			ways = []string{gap, gap + between[0] + gap}
		}
		return ways
	case "agent.aptErrors":
		return []string{nothing, ": " + cause}
	case "strings.TrimSpace", "strings.TrimSuffix", "agent.capital", "errors.New", "rpc.Conflict", "rpc.Invalid", "rpc.Failed", "apt.shorten":
		return c.says(r, call.Args[0])
	case r.pkg + ".append":
		var all []string
		for i, arg := range call.Args {
			if ways := c.says(r, arg); i > 0 || ways[0] != gap {
				all = append(all, ways...)
			}
		}
		return orUnknown(all)
	case "cmp.Or":
		var all []string
		for _, arg := range call.Args {
			all = append(all, c.says(r, arg)...)
		}
		return orUnknown(all)
	}
	found := c.funcs[from+"."+name]
	if f, ok := call.Fun.(*ast.SelectorExpr); ok && len(found) > 1 { // methods of several types, which call themselves as here
		found = slices.DeleteFunc(slices.Clone(found), func(d *ast.FuncDecl) bool {
			return d.Recv == nil || len(d.Recv.List[0].Names) == 0 || d.Recv.List[0].Names[0].Name != c.print(f.X)
		})
	}
	if f, ok := call.Fun.(*ast.Ident); ok && r.in != nil && len(written(r.in, f)) > 0 { // a function within this one
		return unknown
	}
	if slices.Contains(causes, name) {
		return []string{cause}
	}
	if len(found) != 1 || r.depth == mostCalls {
		return unknown
	}
	into := reading{pkg: from, in: found[0], given: map[string][]string{}, depth: r.depth + 1}
	i := 0
	for _, field := range found[0].Type.Params.List {
		for _, param := range field.Names {
			if i < len(call.Args) && call.Ellipsis == token.NoPos {
				into.given[param.Name] = c.says(r, call.Args[i])
			}
			i++
		}
	}
	var all []string
	below(found[0].Body, func(back *ast.ReturnStmt) {
		switch {
		case nth < len(back.Results) && len(back.Results) > 1, nth == 0 && len(back.Results) == 1:
			if inner, ok := back.Results[nth].(*ast.CallExpr); ok {
				all = append(all, c.called(into, inner, 0)...)
			} else {
				all = append(all, c.says(into, back.Results[nth])...)
			}
		case len(back.Results) == 1: // all results of another function
			if inner, ok := back.Results[0].(*ast.CallExpr); ok {
				all = append(all, c.called(into, inner, nth)...)
			}
		case found[0].Type.Results != nil: // by their names
			at := 0
			for _, field := range found[0].Type.Results.List {
				for _, result := range field.Names {
					if at == nth {
						all = append(all, c.named(into, &ast.Ident{Name: result.Name, NamePos: back.Pos()})...)
					}
					at++
				}
			}
		}
	})
	for i, way := range all {
		if way == "" && len(all) > 1 {
			all[i] = nothing
		}
	}
	return orUnknown(all)
}

// below calls look for each return of a function, and not for those of the functions within it.
func below(body ast.Node, look func(*ast.ReturnStmt)) {
	ast.Inspect(body, func(n ast.Node) bool {
		if back, ok := n.(*ast.ReturnStmt); ok {
			look(back)
		}
		_, other := n.(*ast.FuncLit)
		return !other
	})
}

func (c *agentCode) formatted(r reading, call *ast.CallExpr) []string {
	var all []string
	for _, format := range c.says(r, call.Args[0]) {
		all = append(all, c.formattedAs(r, call, format)...)
	}
	return orUnknown(all)
}

func (c *agentCode) formattedAs(r reading, call *ast.CallExpr, format string) []string {
	all := []string{""}
	end, next := 0, 1
	for _, at := range verb.FindAllStringSubmatchIndex(format, -1) {
		one := format[at[0]:at[1]]
		all = both(all, []string{format[end:at[0]]})
		end = at[1]
		if one == "%%" {
			all = both(all, []string{"%"})
			continue
		}
		if at[4] >= 0 {
			next, _ = strconv.Atoi(format[at[4]:at[5]])
		}
		value := unknown
		if next < len(call.Args) && !strings.HasSuffix(one, "q") && call.Ellipsis == token.NoPos {
			if value = slices.DeleteFunc(c.inline(r, call.Args[next]), func(way string) bool { return way == "" }); len(value) == 0 {
				value = unknown
			}
		}
		all, next = both(all, value), next+1
	}
	return both(all, []string{format[end:]})
}

func (c *agentCode) print(e ast.Expr) string {
	switch e := e.(type) { // nearly all of them, and the printer is slow
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return c.print(e.X) + "." + e.Sel.Name
	case *ast.StarExpr:
		return "*" + c.print(e.X)
	}
	var b strings.Builder
	_ = printer.Fprint(&b, c.files, e) // into memory
	return strings.Join(strings.Fields(b.String()), " ")
}

// saying is a place where the agent says something for a page.
type saying struct {
	where, what string   // the function, and the expression
	ways        []string // what it can be
}

// stateFields are the fields of package api, and of the records of the agent from which they come, that have a state, a warning or a note in
// words.
var stateFields = []string{"Attention", "Warnings", "Warning", "Problem", "Advice", "Drift", "Shared", "OfServer", "NetworkProblem", "What", "Notes", "Unknown", "Off",
	"KeyProblem", "UploadsBlocked", "ExpiryError", "message", "Refusal"}

// wordsIn are types of the agent that have a message in these fields.
var wordsIn = map[string][]int{"notExpiring": {0}, "held": {0}, "incompleteError": {0}, "refusal": {1}, "restartOutcome": {0, 1}}

// writeErrors are functions that write into a record why something has failed, in words of their own.
var writeErrors = []string{"agent.cutOff", "agent.result", "agent.recordOutcome", "agent.startUpdates", "agent.order"}

// states returns all places where the agent says how something is.
func (c *agentCode) states() (all []saying) {
	for key, several := range c.funcs {
		if strings.HasPrefix(key, "api.") { // rules for what somebody types, which internal/web/rules.go has
			continue
		}
		for _, f := range several {
			r := reading{pkg: c.of[f], in: f}
			add := func(e ast.Expr, nth int) {
				ways := c.says(r, e)
				if call, ok := e.(*ast.CallExpr); ok {
					ways = c.called(r, call, nth)
				}
				all = append(all, saying{key, c.print(e), ways})
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for i, left := range n.Lhs {
						if !isState(key, left) {
							continue
						}
						if len(n.Lhs) != len(n.Rhs) {
							add(n.Rhs[0], i)
							continue
						}
						if call, ok := n.Rhs[i].(*ast.CallExpr); ok && c.print(call.Fun) == "append" {
							for _, arg := range call.Args[1:] {
								add(arg, 0)
							}
							continue
						}
						add(n.Rhs[i], 0)
					}
				case *ast.CompositeLit:
					if kind, ok := n.Type.(*ast.Ident); ok {
						for i, e := range n.Elts {
							if pair, ok := e.(*ast.KeyValueExpr); ok {
								e = pair.Value
							}
							if slices.Contains(wordsIn[kind.Name], i) && c.print(e) != "true" {
								add(e, 0)
							}
						}
					}
				case *ast.KeyValueExpr:
					if field, ok := n.Key.(*ast.Ident); ok && (slices.Contains(stateFields, field.Name) || field.Name == "Error" && slices.Contains(writeErrors, key)) {
						add(n.Value, 0)
					}
				case *ast.CallExpr:
					if fills(f.Name.Name, c.print(n.Fun)) {
						add(n.Args[0], 0)
					}
				}
				return true
			})
		}
	}
	slices.SortFunc(all, func(a, b saying) int {
		return cmp.Or(strings.Compare(a.where, b.where), strings.Compare(a.what, b.what))
	})
	return all
}

// isState reports whether a function writes a state into this.
func isState(function string, into ast.Expr) bool {
	switch into := into.(type) {
	case *ast.SelectorExpr:
		return slices.Contains(stateFields, into.Sel.Name) || into.Sel.Name == "Error" && slices.Contains(writeErrors, function) || function == "agent.restartWithVersion" && into.Sel.Name == "others"
	case *ast.IndexExpr: // of compareServer, for the notes of listFiles
		of, ok := into.X.(*ast.Ident)
		return ok && of.Name == "stale"
	}
	return false
}

// fills reports whether a function of the agent hands a state on with the first argument of a call.
func fills(function, called string) bool {
	switch called {
	case "add", "addServer", "about":
		return strings.HasSuffix(strings.ToLower(function), "drift")
	case "refused.add", "a.sayNetwork":
		return true
	}
	return false
}

// notRead are the places that the reader cannot follow, or not in every case, and where they have their words from. Those that only
// hand on an error need no line here, see hands.
var notRead = map[string]string{
	"agent.Error: e.err.Error()":                                      "an error",
	"agent.Error: e.message":                                          "what explainCertbot and runCertbot say",
	"agent.Error: e.reported.Error()":                                 "another refusal",
	"agent.Error: e.text":                                             "what incomplete says",
	"agent.Error: e.why":                                              "a notExpiring",
	"agent.applyRetention: why":                                       "a notExpiring",
	"agent.checkNginx: c.problem":                                     "the last answer of tryNginx",
	"agent.cloudflareNames: name":                                     "the name of a site",
	"agent.collectState: a.drift(ctx, *spec)":                         "what drift and the functions below it add",
	"agent.cronStatus: wrong":                                         "what cronDrift adds",
	"agent.cutOff: s.Error":                                           "the same as in the record",
	"agent.describePlace: s.ExpiryError":                              "the record, into which tendRepository writes",
	"agent.drift: a.portsProblem()":                                   "one of guardProblems",
	"agent.drift: wrong":                                              "what check says",
	"agent.installUpdates: run.Error":                                 "the record, into which startUpdates and RunUpdates write",
	"agent.issueTLS: message":                                         "what describe and order say",
	"agent.listBackups: expiryProblem(state, name, of, remote)":       "the record, into which tendRepository writes",
	"agent.listFiles: text":                                           "what compareServer says",
	"agent.listUpdates: key.Problem":                                  "the record, into which ensureRepo writes",
	"agent.listUpdates: tail(unknown.Error())":                        "the words of apt",
	"agent.machine: problem":                                          "what sayNetwork gets",
	"agent.notes: map[string]*repositoryNotes{}":                      "what is known about the places for backups",
	"agent.openSSH: problem":                                          "alsoSaid",
	"agent.order: last.Error":                                         "the record, as it was",
	"agent.order: strings.TrimSuffix(refused.Reason, \".\")":          "one of explainCertbot",
	"agent.order: words":                                              "what fails gets",
	"agent.readCertificate: fmt.Sprintf(reason, args...)":             "what refuse gets",
	"agent.readUpload: refused.reason":                                "what readCertificate says",
	"agent.recordOutcome: outcome":                                    "why the restore has failed",
	"agent.restartOutdated: hold.reason":                              "what waitForPackages says",
	"agent.restartWithVersion: reported.Message":                      "another refusal",
	"agent.result: all":                                               "the problems of all sites",
	"agent.result: summarize(problems)":                               "the problems of sites",
	"agent.siteNetwork: a.rulesFor(ctx, spec, uid)":                   "what sayNetwork gets",
	"agent.sshKeysStatus: a.sshProblem(ctx, spec.User.String(), uid)": "alsoSaid",
	"agent.startUpdates: run.Error":                                   "what stands in the line before",
	"agent.tendRepository: why":                                       "a notExpiring, or an error",
	"agent.tlsStatus: r.Names[i].Advice":                              "the record, into which order writes",
	"agent.tlsStatus: r.Names[i].Problem":                             "the record, into which order writes",
	"agent.tlsStatus: r.Names[i].Warning":                             "the record, into which order writes",
	"agent.tryNginx: text":                                            "the words of nginx",
	"jobs.run: message":                                               "what the agent says",
	"rpc.decode: strings.TrimPrefix(err.Error(), \"json: \")":         "the words of encoding/json",
	"rpc.report: status.Plain(e.Message)":                             "any refusal",
	"sshd.Admits: its result":                                         "an error of Lines",
}

// hands reports whether an expression is only the words of an error.
func hands(what string) bool {
	return slices.Contains([]string{"err.Error()", "damaged.Error()", "plain(err)", "shorten(err.Error())", "commandComplaint(err)"}, what)
}

// alsoSaid are functions whose results are states, and which the reader does not reach, with the number of the result.
var alsoSaid = map[string]int{
	"agent.missingSandbox": 0, // sshProblem calls these two in a loop
	"agent.keyDirProblem":  0,
	"agent.filesGone":      0, // collectState changes it, see shownAs
	"agent.putBack":        0, // restoreJournal.Missing
	"sshd.Admits":          1, // an error, of which sshAccess takes the words
}

// constsSaid are constants that come into a state by a field of something else, with what stands behind them.
var constsSaid = map[string]string{
	"agent.openPorts": ": " + gap, "agent.chosenPorts": ": " + gap, "agent.unusualSockets": ": " + gap, "agent.abstractNames": ": " + gap, // guardProblems
	"agent.unitMissed": "",                                                                                                        // atTheStart
	"agent.logPart":    ": " + gap, "agent.kernelPart": ": " + gap, "agent.swapPart": ": " + gap, "agent.updatesPart": ": " + gap, // renewal.add
	"agent.hookPart": ": " + gap, "agent.networkPart": ": " + gap, "agent.databasesPart": ": " + gap, "agent.sitesPart": ": " + gap,
}

// shownAs is what the agent or a page makes of a sentence in one place, which says it as it is elsewhere.
var shownAs = []struct{ from, to string }{
	{"of the site is gone, and nothing was changed", "of the site is gone"}, // collectState
	{"It does not run. ", ""}, // redisWarning in internal/web, whose title says it
}

// pieces are what the agent puts together in a way that the reader cannot follow.
var pieces = [][]string{
	{"Let's Encrypt itself refuses this for now", ". Its words: " + gap}, // refusedByLimit
	{"Let's Encrypt itself refuses this for now", ", until " + gap, ". Its words: " + gap},
	{"a package manager still works", " and ", "dpkg has not finished " + gap}, // waitForPackages
	{"a package manager still works", " and ", "it is not known whether dpkg has finished"},
	{"a package manager still works"},
	{"it is not known whether dpkg has finished"},
	{"dpkg has not finished " + gap},
}

// gapsOf are gaps that the reader leaves and that can only be one of a few words.
var gapsOf = map[string][]string{
	"the " + gap + " repository":                     {"the remote repository"},               // title has no other one
	gap + " " + gap + " ago":                         {gap + " hours ago", gap + " days ago"}, // roughly
	"for " + gap + " " + gap + " and was given up":   {"for " + gap + " hours and was given up", "for " + gap + " days and was given up"},
	"after " + gap + " " + gap + " and was given up": {"after " + gap + " hours and was given up", "after " + gap + " days and was given up"},
	"PHP " + gap + " is used by " + gap:              {"PHP " + gap + " is used by " + gap, "PHP " + gap + " is used by " + gap + " and " + gap + " more"}, // listSites
	"PHP " + gap + " still runs for " + gap:          {"PHP " + gap + " still runs for " + gap, "PHP " + gap + " still runs for " + gap + " and " + gap + " more"},
	"- " + gap + ": not restarted":                   {"- " + gap + ": not restarted", "- " + gap + " and " + gap + " more: not restarted"},
	"It is for " + gap + ".":                         {"It is for " + gap + ".", "It is for " + gap + " and " + gap + " more.", "It is for no domain at all."}, // listNames
	gap + " is locked by others":                     {"the copy on this server is locked by others", "the remote repository is locked by others"},
	"the " + gap + " " + gap + " already exists":     {"the database " + gap + " already exists", "the user " + gap + " already exists"}, // existing
}

// inTables are words of the agent that stand in a list and not where they are said, and what they are there.
var inTables = map[string]string{
	"a backup of %s is running": "a backup of " + gap + " is running", "the last backup of %s is running": "the last backup of " + gap + " is running", // backupWork
	"the panel: ": "the panel: " + gap, // RunBackups
	"%s does not have the database %s any more": gap + " does not have the database " + gap + " any more, and " + gap + " does not have the database " + gap + " any more", // incomplete
}

func expanded(ways []string) (all []string) {
	for _, way := range ways {
		all = append(all, strings.TrimSpace(strings.ReplaceAll(way, nothing, "")))
	}
	for _, of := range slices.Sorted(maps.Keys(gapsOf)) {
		var more []string
		for _, way := range all {
			for _, one := range gapsOf[of] {
				more = append(more, strings.Replace(way, of, one, 1))
			}
		}
		slices.Sort(more)
		all = slices.Compact(more)
	}
	return all
}

// never are sentences that the code could make and does not, or that are no words of the agent.
var never = regexp.MustCompile(strings.ReplaceAll(`^(`+strings.Join([]string{
	"Change the A+ record of the name to GAP\\..*", // target has no address there, or has one in every case
	"Change the A+ record of the name to the public address of this server where .*",
	"The certificate is not for no domain at all.*",
	"1 backup .* have a time .*", "GAP backups .* has a time .*", // checkClock
	"nginx: .emerg. GAP",
	"GAP is GAP, so GAP", // kernelSettings has the rest
	"GAP: GAP",           // constsSaid
	"GAPGAP\\.",          // filesGone, with a large letter
	"\\. (Nothing of the site stays|The site is as it was|The files and tables).*", // recordOutcome without what comes first
	"nginx rejected the configuration:",                                            // testNginx has an error, so nginxRefusalOf says something
	"the server was not restarted, because \\. .*",                                 // starts has always a reason where comesBack says this
}, "|")+`)$`, "GAP", gap))

// sentenceOf is a text of agent.json as FromAgent compares it: without the full stop, and with a small letter.
type sentenceOf struct {
	key   string
	parts []string // the words, and between them the names of the values
	fixed int
}

var inText = regexp.MustCompile(`\{([a-z_0-9]+)\}`)

func small(words string) string {
	if words == "" {
		return words
	}
	return strings.ToLower(words[:1]) + strings.TrimSuffix(words[1:], ".")
}

func sentencesOfAgent() (all []sentenceOf) {
	for key, forms := range texts.English().Words() {
		if !strings.HasPrefix(key, "agent.") {
			continue
		}
		for _, form := range forms {
			s, end := sentenceOf{key: key}, 0
			form = small(form)
			for _, at := range inText.FindAllStringSubmatchIndex(form, -1) {
				s.parts = append(s.parts, form[end:at[0]], form[at[2]:at[3]])
				end = at[1]
			}
			s.parts = append(s.parts, form[end:])
			for i := 0; i < len(s.parts); i += 2 {
				s.fixed += len(s.parts[i])
			}
			all = append(all, s)
		}
	}
	slices.SortFunc(all, func(a, b sentenceOf) int { return cmp.Or(b.fixed-a.fixed, strings.Compare(a.key, b.key)) })
	return all
}

// fits reports whether what the agent says is this sentence, whatever is in its gaps.
func (s sentenceOf) fits(way string, used map[string]bool, all []sentenceOf) bool {
	for i := 0; i < len(s.parts); i += 2 {
		at := strings.Index(way, s.parts[i])
		if i == len(s.parts)-1 {
			at = len(way) - len(s.parts[i])
			if !strings.HasSuffix(way, s.parts[i]) || s.parts[i] == "" {
				at = map[bool]int{true: len(way), false: -1}[s.parts[i] == ""]
			}
		}
		if at < 0 || (i == 0) != (at == 0) {
			return false
		}
		if i > 0 {
			if !isValue(s.parts[i-1], way[:at], used, all) {
				return false
			}
		}
		way = way[at+len(s.parts[i]):]
	}
	return way == ""
}

// isValue reports whether what the agent says can be a value with this name, see agentValue.
func isValue(name, value string, used map[string]bool, all []sentenceOf) bool {
	if !strings.HasPrefix(name, "reason") && strings.Contains(value, cause) {
		return false
	}
	spaces := strings.Contains(strings.ReplaceAll(value, ", ", ""), " ")
	switch kind, _, _ := strings.Cut(name, "_"); kind {
	case "reason":
		value = strings.TrimPrefix(value, "nginx: [emerg] ") // its own words
		return value == gap+" and "+gap || !hasWords.MatchString(value) || isThere(value, used, all)
	case "thing", "span":
		return !hasWords.MatchString(value) || !spaces || isThere(value, used, all)
	case "command":
		return strings.HasPrefix(value, "sudo ") || value == gap
	case "size", "packages":
		return !spaces || value == gap+" "+gap
	}
	return !spaces
}

// hasWords is for a cause that is more than gaps with signs between them.
var hasWords = regexp.MustCompile(`\pL`)

// isThere reports whether agent.json has what the agent says: as one sentence, or as several with a space between them.
func isThere(way string, used map[string]bool, all []sentenceOf) bool {
	if way = small(way); way == gap || way == cause {
		return true // the rest of several sentences
	}
	for _, s := range all {
		if s.fits(way, used, all) {
			used[s.key] = true
			return true
		}
	}
	for _, between := range []string{". ", "\n"} {
		for end := len(way); end > 0; end = strings.LastIndex(way[:end], between) {
			if end < len(way) && isThere(way[:end], used, all) && isThere(way[end+len(between):], used, all) {
				return true
			}
		}
	}
	return false
}

// What the agent says is in agent.json word for word, or a page in another language has it in English and nobody notices: how something is,
// and why it has refused something or has failed.
func TestEveryMessageOfTheAgentHasAText(t *testing.T) {
	c := readAgentCode(t, "api", "sshd", "apt", "firewall", "rpc", "jobs", "agent")
	said := append(c.states(), c.refusals(t, "../../../cmd/simple-panel/agent.go")...)
	for name, nth := range alsoSaid {
		f := c.funcs[name]
		if len(f) != 1 {
			t.Errorf("there is no function %s", name)
			continue
		}
		call := &ast.CallExpr{Fun: &ast.Ident{Name: f[0].Name.Name}}
		said = append(said, saying{name, "its result", c.called(reading{pkg: c.of[f[0]]}, call, nth)})
	}
	for name, behind := range constsSaid {
		said = append(said, saying{name, "the constant", []string{c.consts[name] + behind}})
	}
	for words, way := range inTables {
		if !c.literals[words] {
			t.Errorf("the agent does not have %q any more", words)
		}
		said = append(said, saying{"a list of the agent", words, []string{way}})
	}
	said = append(said, saying{"agent.kernelProblems", "kernelSettings", c.kernelRisks()})
	all, used, unread, piece := sentencesOfAgent(), map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, one := range pieces {
		said = append(said, saying{"the test", "pieces", []string{strings.Join(one, "") + "."}})
		for _, words := range one {
			if words != " and " {
				piece[words] = false
			}
		}
	}
	for _, s := range said {
		for _, way := range expanded(s.ways) {
			plain := strings.ReplaceAll(way, cause, gap)
			place, wants := s.where+": "+s.what, []string{way}
			for _, shown := range shownAs {
				if cut := strings.Replace(way, shown.from, shown.to, 1); cut != way {
					wants = append(wants, cut)
				}
			}
			_, isPiece := piece[plain]
			switch {
			case way == "" || never.MatchString(plain):
			case isPiece:
				piece[plain] = true
			case plain == gap:
				unread[place] = true
				if notRead[place] == "" && !hands(s.what) {
					t.Errorf("nobody can read what it says: %s", place)
				}
			default:
				for _, want := range wants {
					if !isThere(want, used, all) && !isThere(strings.TrimPrefix(want, gap+" "), used, all) {
						t.Errorf("%s says what agent.json has not: %s", s.where, strings.NewReplacer(gap, "{}", cause, "{error}").Replace(want))
					}
				}
			}
		}
	}
	for words, found := range piece {
		if !found {
			t.Errorf("the agent does not say %q any more", words)
		}
	}
	for _, s := range all {
		if !used[s.key] {
			t.Errorf("the agent does not say %s any more", s.key)
			used[s.key] = true
		}
	}
	for place := range notRead {
		if !unread[place] {
			t.Errorf("this can be read now, or is gone: %s", place)
		}
	}
}

// Whatever the agent can say, a word of it is never taken for a name, or a page could say that something called Nothing was changed. This
// takes all words that stand in the source, also those that no page has a sentence for, each sentence and each clause of them alone. Those
// that would be a sentence of agent.json if their first or last word were a name also stand next to each sentence that has a value there.
func TestNoWordOfTheAgentIsTakenForAName(t *testing.T) {
	t.Parallel()          // it takes long with the race detector
	const name = "/a/b.1" // in each gap
	polish := finished(t, "pl")
	found := map[string]bool{}
	for words := range readAgentCode(t, "api", "sshd", "apt", "firewall", "redis", "ident", "rpc", "agent").literals {
		words = verb.ReplaceAllString(words, name)
		for _, sentence := range strings.FieldsFunc(strings.ReplaceAll(words, ". ", "\n"), func(r rune) bool { return r == '\n' }) {
			found[strings.TrimSpace(sentence)] = true
			for _, clause := range clauses.Split(sentence, -1) {
				found[strings.TrimSpace(clause)] = true
			}
		}
	}
	var all, first, last []string
	for words := range found {
		if strings.Contains(words, " ") && beginsSentence.MatchString(words) {
			all = append(all, strings.TrimSuffix(words, "."))
		}
	}
	for _, s := range sentencesOfAgent() {
		if s.parts[0] == "" {
			last = append(last, s.with(name))
		}
		if s.parts[len(s.parts)-1] == "" {
			first = append(first, s.with(name))
		}
	}
	if len(all) < 2000 || len(first) < 30 || len(last) < 30 {
		t.Fatalf("there are only %d, %d and %d", len(all), len(first), len(last))
	}
	slices.Sort(all)
	look := func(message string) {
		names := polish.NamesIn(message)
		for _, one := range names {
			if plainWord.MatchString(one) && !slices.Contains([]string{"Redis", "nginx", "cron", "certbot", "MariaDB", "PostgreSQL", "unattended-upgrades", "nftables", "PHP"}, one) {
				t.Errorf("%q is a name in: %s", one, message)
			}
		}
	}
	var near []string
	for _, words := range all {
		look(words)
		if len(polish.NamesIn(name+words[strings.Index(words, " "):])) > 0 || len(polish.NamesIn(words[:strings.LastIndex(words, " ")+1]+name)) > 0 {
			near = append(near, words)
			look(words + ".")
		}
	}
	if !slices.Contains(near, "nothing was changed") {
		t.Errorf("only these could be taken for another sentence: %q", near)
	}
	// A name has no spaces, so only a cause reaches over to the next sentence, whichever that is: of those that are in the file already,
	// each meets some of the others.
	const apart = 40
	source := len(near)
	for _, s := range sentencesOfAgent() {
		near = append(near, s.with(name))
	}
	for i, words := range near {
		for j, edge := range first {
			if i < source || (i+j)%apart == 0 {
				look(edge + ". " + words + ".")
			}
		}
		for j, edge := range last {
			if i < source || (i+j)%apart == 0 {
				look(words + ". " + edge + ".")
			}
		}
	}
}

var (
	clauses        = regexp.MustCompile(`, (and |but |so |or )?(because )?|: |; `)
	beginsSentence = regexp.MustCompile(`^[\pL/"]`)
	plainWord      = regexp.MustCompile(`^\pL[\pL'’-]*$`)
)

// with returns the sentence with a name in each gap.
func (s sentenceOf) with(name string) string {
	words := ""
	for i, part := range s.parts {
		switch kind, _, _ := strings.Cut(part, "_"); {
		case i%2 == 0:
			words += part
		case part == "n":
			words += "7"
		case kind == "time":
			words += "2 Jan 2027, 15:04 UTC"
		case kind == "size":
			words += "1.5 GB"
		case kind == "span":
			words += "5 minutes"
		case kind == "server":
			words += "MariaDB"
		case kind == "command":
			words += "sudo " + name
		default:
			words += name
		}
	}
	return words
}

// finished returns a language of the program.
func finished(t *testing.T, tag string) *texts.Language {
	t.Helper()
	choices, err := texts.Choices()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(choices, func(c texts.Choice) bool { return c.Tag == tag })
	language, err := choices[i].Ready()
	if err != nil {
		t.Fatal(err)
	}
	return language
}

// kernelRisks returns what kernelProblems says about each of kernelSettings.
func (c *agentCode) kernelRisks() (all []string) {
	for _, e := range c.vars["agent.kernelSettings"].(*ast.CompositeLit).Elts {
		if setting, ok := e.(*ast.CompositeLit); ok && len(setting.Elts) == 3 {
			for _, risk := range c.says(reading{pkg: "agent"}, setting.Elts[2]) {
				all = append(all, gap+" is "+gap+", so "+risk)
			}
		}
	}
	return all
}
