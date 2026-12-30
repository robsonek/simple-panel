package web

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// notOnPages are the rules that nobody can break in a form: the panel makes these values, or the form has its own words.
var notOnPages = []string{
	"the panel can add %s", // the page offers those, and refuses others itself
	"use up to 31 lower-case letters from a to z, digits or -, starting with a letter and not ending with -", // sites_programs.bad_name
	"expected %s",                            // Redis has two names to choose from
	"expected the form sp_name_1a2b3c",       // made of the domain
	"the password is not hashed as expected", // by the agent
}

// rulesIn returns the first text in each call of these functions in the files of a package.
func rulesIn(t *testing.T, dir string, functions ...string) (rules []string) {
	t.Helper()
	paths, err := filepath.Glob(dir + "/*.go")
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name, at := "", 0
			switch f := call.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name = f.Sel.Name
			}
			if !slices.Contains(functions, name) {
				return true
			}
			if name == "invalid" { // what and input come first
				at = 2
			}
			if literal, ok := call.Args[at].(*ast.BasicLit); ok {
				rule, _ := strconv.Unquote(literal.Value)
				rules = append(rules, rule)
			} else if as, ok := call.Args[at].(*ast.Ident); !ok || as.Name != "reason" { // which fail hands on
				t.Errorf("%s: a rule is not written out, so no page can say it in another language", path)
			}
			return true
		})
	}
	return rules
}

// A rule without a text would be English on every page.
func TestEveryRuleHasAText(t *testing.T) {
	rules := append(rulesIn(t, "../ident", "Rule", "fail", "invalid"), rulesIn(t, "../api", "Rule")...)
	if len(rules) < 80 {
		t.Fatalf("only %d rules were found", len(rules))
	}
	for _, rule := range rules {
		sentence, clause := brokenRules[rule], reasons[rule]
		if has := sentence != nil || clause != nil; has == slices.Contains(notOnPages, rule) {
			t.Errorf("the rule %q: a text: %t", rule, has)
		}
	}
	for _, table := range []map[string]func([]any) texts.Text{reasons, brokenRules} {
		for rule := range table {
			if !slices.Contains(rules, rule) {
				t.Errorf("nothing breaks the rule %q any more", rule)
			}
		}
	}
	// In English a page says what the error does, but for the sign between thousands, which only pages have.
	page := func(err error) string {
		return strings.ReplaceAll(texts.InEnglish(ruleText(err)), "4,09", "409")
	}
	values := func(rule string) (all []any) {
		for at := 0; ; at++ {
			i := strings.IndexByte(rule, '%')
			if i < 0 || i+1 == len(rule) {
				return all
			}
			switch rule[i+1] {
			case 'd':
				all = append(all, 4096+at)
			case 's':
				all = append(all, "x")
			}
			rule = rule[i+1:]
		}
	}
	for rule := range brokenRules {
		err := ident.Rule(rule, values(rule)...)
		if got, want := page(err), sentence(err); !strings.EqualFold(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
	}
	for what := range invalidInputs {
		for rule := range reasons {
			err := &ident.Invalid{What: what, Input: `"y"`, Reason: &ident.Broken{Rule: rule, Values: values(rule)}}
			if got, want := page(err), sentence(err); got != want {
				t.Errorf("%q, want %q", got, want)
			}
		}
	}
}

// What a form shows next to a field is in the language of the page, whatever was typed.
func TestRulesInAnotherLanguage(t *testing.T) {
	other := anotherLanguage(t)
	for what, check := range map[string]func() error{
		"domain":   func() error { _, err := ident.ParseDomain("http://x"); return err },
		"schedule": func() error { _, err := ident.ParseCronExpr("61 * * * *"); return err },
		"key":      func() error { _, err := ident.ParseSSHKey("x"); return err },
		"name":     func() error { return ident.CheckSSHKeyName(strings.Repeat("7", 5000)) },
	} {
		words, err := other.Plain(ruleText(check()))
		if found := englishOn(response{body: words}, "http", "https"); err != nil || len(found) > 0 {
			t.Errorf("%s: %q, %v, in English: %q", what, words, err, found)
		}
	}
}
