package firewall

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ufw deletes a rule although the kernel has none of those that are to stay, and then nobody gets in. So Server.Remove asks the kernel
// first, and there is no other way to delete one. This finds everybody who names "delete" or "reset" as a word of its own in the
// packages that work with ufw, whoever runs ufw, and whoever takes the arguments of a deletion.
func TestWhoMayDeleteARuleOfTheFirewall(t *testing.T) {
	want := map[string]string{
		"agent: ufw":                 "runs ufw, for all of the agent",
		"agent: changeUfw":           "refuses a deletion",
		"agent: firewallServer":      "runs the deletions of Remove",
		"agent: firewallMode":        "reads",
		"agent: ufwRules":            "reads",
		"agent: reloadFirewall":      "loads the rules again",
		"agent: turnOnAgain":         "turns the firewall on",
		"agent: firewallStatus":      "looks whether ufw is there",
		"agent: firewallToChange":    "looks whether ufw is there",
		"agent: deleteLineage":       "a certificate",
		"agent: forgetNetwork":       "a table of nftables",
		"agent: reserveOwn":          "looks whether ufw is there, and reads",
		"firewall: IsDeletion":       "finds one, so that all other ways refuse it",
		"firewall: Remove":           "the way",
		"setup: checkFirewall":       "looks whether ufw is there",
		"setup: checkOtherFirewalls": "looks whether ufw is there",
		"setup: checkSSHLimits":      "reads",
		"setup: closePorts":          "reads",
		"setup: firewallOn":          "reads",
		"setup: resultFirewall":      "reads",
		"setup: rules":               "reads",
		"setup: runUfw":              "runs ufw, for changeFirewall and firewallServer",
		"setup: changeFirewall":      "refuses a deletion",
		"setup: firewallServer":      "runs the deletions of Remove",
	}
	found := map[string]bool{}
	for _, dir := range []string{"../agent", "../setup", "."} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.Name() == "firewalltest" {
				return fs.SkipDir
			}
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range file.Decls {
				f, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				ast.Inspect(f, func(n ast.Node) bool {
					hit := false
					switch n := n.(type) {
					case *ast.BasicLit:
						hit = n.Value == `"delete"` || n.Value == `"reset"` || n.Value == `"/usr/sbin/ufw"`
					case *ast.Ident:
						hit = n.Name == "ufwProgram" || n.Name == "runUfw" || n.Name == "IsDeletion" || n.Name == "ufw" && file.Name.Name == "setup"
					case *ast.SelectorExpr:
						hit = n.Sel.Name == "ufw"
					}
					if hit {
						found[file.Name.Name+": "+f.Name.Name] = true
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
	if got, expected := slices.Sorted(maps.Keys(found)), slices.Sorted(maps.Keys(want)); !slices.Equal(got, expected) {
		t.Errorf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(expected, "\n"))
	}
}
