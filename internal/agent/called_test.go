package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// firstNameIsRight are the functions in which a message, or a list, has the first name of a site, and why.
var firstNameIsRight = map[string]string{
	"named":            "beside the other one, because the commands take it",
	"readContents":     "restic takes the host of the backups",
	"redisRepoProblem": "the host of a repository, and no site",
	"commandFor":       "behind --first-name",
	"checkNames":       "it is about the first name",
	"checkState":       "it is about the creation with it",
	"notInRecord":      "the file that somebody has to correct has the site by it",
	"validate":         "a request that no panel sends",
	"validateCron":     "a request that no panel sends",
	"validatePrograms": "a request that no panel sends",
	"validateRedis":    "a request that no panel sends",
	"validateSSHKeys":  "a request that no panel sends",
	"usedNames":        "the parts of the disk that the panel asks for by name",
	"sitesUsing":       "whoever shows them takes calledAll",
	"panelNames":       "the domain of the panel",
}

// Whoever reads a message of the agent knows a site by its present name. The first one can be that of another site by now, and then he
// would change the wrong one. So a message takes the name from called, calledAll or SiteSpec.Name, and never says SiteSpec.Domain or the
// site of a request. An error that is no *rpc.Error is only in the log, where the first name is right.
func TestMessagesSayThePresentNameOfASite(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	set, messages := token.NewFileSet(), 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(set, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declared := range file.Decls {
			f, ok := declared.(*ast.FuncDecl)
			if !ok || f.Body == nil {
				continue
			}
			n, found := firstNamesIn(f.Body)
			messages += n
			for _, one := range found {
				if firstNameIsRight[f.Name.Name] == "" {
					t.Errorf("%s: %s says the first name of a site", set.Position(one), f.Name.Name)
				}
			}
		}
	}
	if messages < 200 {
		t.Errorf("only %d messages were found", messages)
	}
}

// This is what the test above finds.
func TestWhichMessagesSayAFirstName(t *testing.T) {
	for code, want := range map[string]int{
		`p("Setting up " + req.Site.String())`:                                    1,
		`work.p("Setting up " + req.Site.String())`:                               1,
		`return rpc.Conflict(fmt.Sprintf("there is no %s", domain))`:              1,
		`return rpc.Failed("no "+spec.Domain.String(), err)`:                      1,
		`problems = append(problems, domain.String()+": "+plain(err))`:            1,
		`names = append(names, spec.Domain.String())`:                             1,
		`name := ref.Domain.String(); return rpc.Conflict("there is no " + name)`: 1,
		`text := fmt.Sprintf("%s is off", site.spec.Domain)`:                      1,
		`p(host + ": stays away")`:                                                1,
		`failed = append(failed, host)`:                                           1,
		`p("Setting up " + a.called(req.Site))`:                                   0,
		`p("Setting up " + spec.Name().String())`:                                 0,
		`return rpc.Conflict(siteHome(spec.Domain) + " exists")`:                  0,
		`return fmt.Errorf("%s: %w", domain, err)`:                                0,
		`name := ref.Domain.String(); marker := a.unfinished(name)`:               0,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() {\n"+code+"\n}", 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, found := firstNamesIn(file.Decls[0].(*ast.FuncDecl).Body); len(found) != want {
			t.Errorf("%s: %d, want %d", code, len(found), want)
		}
	}
}

// firstNamesIn returns how many messages a function makes, and where they have the first name of a site.
func firstNamesIn(body *ast.BlockStmt) (messages int, found []token.Pos) {
	// isFirst reports whether an expression is such a name, by what it is called in the whole package.
	isFirst := func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.Ident:
			return slices.Contains([]string{"domain", "site", "host"}, e.Name)
		case *ast.SelectorExpr:
			return slices.Contains([]string{"Domain", "Site"}, e.Sel.Name)
		}
		return false
	}
	asText := func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		f, ok := call.Fun.(*ast.SelectorExpr)
		return ok && f.Sel.Name == "String" && isFirst(f.X)
	}
	variables := map[string]bool{} // that have one as text
	ast.Inspect(body, func(n ast.Node) bool {
		if is, ok := n.(*ast.AssignStmt); ok && len(is.Lhs) == len(is.Rhs) {
			for i, value := range is.Rhs {
				if name, ok := is.Lhs[i].(*ast.Ident); ok && asText(value) {
					variables[name.Name] = true
				}
			}
		}
		return true
	})
	// says looks at what stands in a message itself. What another function makes of a name is a path, a unit or what called returns.
	var says func(e ast.Expr)
	says = func(e ast.Expr) {
		switch e := e.(type) {
		case *ast.BinaryExpr:
			says(e.X)
			says(e.Y)
		case *ast.ParenExpr:
			says(e.X)
		case *ast.Ident:
			if variables[e.Name] || isFirst(e) {
				found = append(found, e.Pos())
			}
		case *ast.SelectorExpr:
			if isFirst(e) {
				found = append(found, e.Pos())
			}
		case *ast.CallExpr:
			if asText(e) {
				found = append(found, e.Pos())
			}
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			name, of := "", ""
			switch f := n.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name = f.Sel.Name
				if x, ok := f.X.(*ast.Ident); ok {
					of = x.Name
				}
			}
			switch {
			case name == "p", of == "rpc" && slices.Contains([]string{"Conflict", "Failed", "Invalid"}, name), of == "fmt" && name == "Sprintf", name == "append":
				messages++
				for _, arg := range n.Args {
					if is, ok := arg.(*ast.BinaryExpr); ok && hasWords(is) {
						continue // below
					}
					if is, ok := arg.(*ast.Ident); name == "append" && !asText(arg) && (!ok || is.Name != "host") {
						continue // names that are no text yet
					}
					says(arg)
				}
			}
		case *ast.BinaryExpr:
			if n.Op == token.ADD && hasWords(n) {
				says(n)
				return false
			}
		}
		return true
	})
	slices.Sort(found)
	return messages, slices.Compact(found)
}

// hasWords reports whether texts are put together of which one has a space, so that it is no path.
func hasWords(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.BinaryExpr:
		return e.Op == token.ADD && (hasWords(e.X) || hasWords(e.Y))
	case *ast.BasicLit:
		text, err := strconv.Unquote(e.Value)
		return e.Kind == token.STRING && err == nil && strings.Contains(text, " ")
	}
	return false
}
