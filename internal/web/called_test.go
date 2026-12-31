package web

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
)

// firstName is the one with which the site of a calmSite was created, and presentName what it is called after isCalledOtherwise.
const firstName, presentName = "shop.example", "called.test"

// isCalledOtherwise gives the site another name, as the agent and the panel have it afterwards.
func (p *calmSite) isCalledOtherwise() {
	p.t.Helper()
	name := domain(presentName)
	if _, err := p.Store.UpdateSite(p.t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(spec *api.SiteSpec) { spec.Main = name }, "Change", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	p.site = p.latest(p.site.ID)
	p.state.Applied, p.tls.Names = p.site.Spec.Fingerprint(), nil
	for _, name := range namesOfSite(p.site.Spec) {
		p.tls.Names = append(p.tls.Names, api.TLSName{Name: name, Covered: true})
	}
}

// ofTheServer is what goes by the first name for good, and what somebody who reads it needs as it is.
var ofTheServer = regexp.MustCompile(`(?:` + regexp.QuoteMeta(api.WebDir) + `|` + regexp.QuoteMeta(api.SiteLogDir) + `)/` + regexp.QuoteMeta(firstName) + `\b|(?i:called) ` + regexp.QuoteMeta(firstName) + ` then|"first_names":\{[^}]*\}`)

// saysFirstName finds it in a text, but not within other names such as www.shop.example and shop.example.com.
var saysFirstName = regexp.MustCompile(`(?:^|[^\w.-])` + regexp.QuoteMeta(firstName) + `(?:$|[^\w.-]|\.(?:$|\W))`)

// shownFirstName returns where a text says the first name, with what stands around it, or "".
func shownFirstName(text string) string {
	text = ofTheServer.ReplaceAllString(text, "")
	at := saysFirstName.FindStringIndex(text)
	if at == nil {
		return ""
	}
	return "..." + text[max(0, at[0]-120):min(len(text), at[1]+80)] + "..."
}

// Whatever is wrong with a site, each page and each report calls it by its present name.
func TestTheFirstNameOfASiteIsNotShown(t *testing.T) {
	all := map[string]func(p *calmSite){"nothing": func(*calmSite) {}}
	for name, change := range causes() {
		all["key "+name] = func(p *calmSite) { change(p.fullSitePanel) }
	}
	maps.Copy(all, troublesOfTabs())
	for name, change := range all {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newCalmSite(t)
			change(p)
			p.isCalledOtherwise()
			path, named := sitePath(p.site), 0
			look := func(where, text string) {
				t.Helper()
				if says := shownFirstName(text); says != "" {
					t.Errorf("%s says %s", where, says)
				}
				if strings.Contains(text, presentName) {
					named++
				}
			}
			pages := []string{"/", "/sites", "/sites/new", "/backups", "/server", "/server/disk", "/php", "/firewall", path + "/server"} // what was done before is told as it was then
			for _, tab := range siteTabs {
				pages = append(pages, path+tab.Path)
			}
			for _, page := range pages {
				look(page, p.get(page).text())
			}
			for about, report := range map[string]func() any{
				"the report about the server": func() any { return p.serverReport() },
				"the report about the site":   func() any { return p.siteReport(domain(presentName), false) },
				"the report for its user":     func() any { return p.siteReport(domain(firstName), true) },
			} {
				data, err := json.Marshal(report())
				if err != nil {
					t.Fatal(err)
				}
				look(about, string(data))
			}
			if named < len(siteTabs) {
				t.Errorf("only %d pages name the site", named)
			}
		})
	}
}

// Each form of the site asks about it by its present name, and so does the title of its job.
func TestQuestionsSayThePresentNameOfASite(t *testing.T) {
	type sent struct{ page, action string }
	var all []sent
	pages := []string{"/server"}
	first := newCalmSite(t)
	first.isCalledOtherwise()
	path := sitePath(first.site)
	for _, tab := range siteTabs {
		pages = append(pages, path+tab.Path)
	}
	action := regexp.MustCompile(`<form[^>]* method="post"[^>]* action="([^"]+)"`)
	for _, page := range pages {
		for _, m := range action.FindAllStringSubmatch(first.get(page).body, -1) {
			if one := (sent{page, m[1]}); !slices.Contains(all, one) && (strings.HasPrefix(one.action, path) || one.action == "/server/services/restart") {
				all = append(all, one)
			}
		}
	}
	named := 0
	for _, one := range all {
		p := newCalmSite(t)
		p.isCalledOtherwise()
		form := p.get(one.page).form(one.action)
		for name, value := range map[string]string{"confirm_domain": presentName, "confirm_name": "shop", "command": "true", "schedule": "* * * * *", "port": "25", "network": "10.0.0.1", "site": fmt.Sprint(p.site.ID), "service": api.ServicePHP} {
			if form.Has(name) {
				form.Set(name, value)
			}
		}
		text := p.submit(one.action, form).text()
		if jobs, err := p.Store.RecentJobs(t.Context(), 1); err != nil {
			t.Fatal(err)
		} else if len(jobs) > 0 {
			text += " " + jobs[0].Title
		}
		if says := shownFirstName(text); says != "" {
			t.Errorf("%s says %s", one.action, says)
		}
		if strings.Contains(text, presentName) {
			named++
		}
	}
	if len(all) < 20 || named < len(all)*3/4 {
		t.Errorf("%d of %d forms name the site", named, len(all))
	}
}

// variablesWithTheFirstName reports for a file whether a variable has the first name of a site, as itself or as text, in its function.
func variablesWithTheFirstName(file *ast.File) func(*ast.Ident) bool {
	type variable struct {
		name     string
		from, to token.Pos
	}
	var all []variable
	for _, declared := range file.Decls {
		f, ok := declared.(*ast.FuncDecl)
		if !ok || f.Body == nil {
			continue
		}
		ast.Inspect(f.Body, func(n ast.Node) bool {
			is, ok := n.(*ast.AssignStmt)
			if !ok || len(is.Lhs) != len(is.Rhs) {
				return true
			}
			for i, value := range is.Rhs {
				if call, ok := value.(*ast.CallExpr); ok && len(call.Args) == 0 {
					if text, ok := call.Fun.(*ast.SelectorExpr); ok && text.Sel.Name == "String" {
						value = text.X
					}
				}
				name, isName := is.Lhs[i].(*ast.Ident)
				if first, ok := value.(*ast.SelectorExpr); ok && isName && first.Sel.Name == "Domain" {
					if spec, ok := first.X.(*ast.SelectorExpr); ok && spec.Sel.Name == "Spec" {
						all = append(all, variable{name.Name, is.Pos(), f.End()})
					}
				}
			}
			return true
		})
	}
	return func(is *ast.Ident) bool {
		return slices.ContainsFunc(all, func(v variable) bool { return v.name == is.Name && v.from < is.Pos() && is.Pos() < v.to })
	}
}

// What only happens rarely is found in the code: a text gets the present name, and the first one only as a part of a path.
func TestNoTextGetsTheFirstNameOfASite(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	set := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		firsts := variablesWithTheFirstName(file)
		var look func(n ast.Node, within string)
		look = func(n ast.Node, within string) {
			ast.Inspect(n, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if f, ok := call.Fun.(*ast.SelectorExpr); ok {
						of, _ := f.X.(*ast.Ident)
						switch {
						case of != nil && of.Name == "path" && f.Sel.Name == "Join":
							return false
						case of != nil && of.Name == "texts" && within == "":
							look(call, "texts."+f.Sel.Name)
							return false
						case within != "" && (of == nil || of.Name != "texts"):
							look(call, "")
							return false
						}
					}
				}
				if is, ok := n.(*ast.Ident); ok && within != "" && firsts(is) {
					t.Errorf("%s: %s gets %s, which is the Spec.Domain of a site: use Spec.Name()", set.Position(is.Pos()), within, is.Name)
				}
				if is, ok := n.(*ast.SelectorExpr); ok && within != "" && is.Sel.Name == "Domain" {
					if x, ok := is.X.(*ast.SelectorExpr); ok && x.Sel.Name == "Spec" {
						t.Errorf("%s: %s gets Spec.Domain, which nobody calls the site: use Spec.Name()", set.Position(is.Pos()), within)
					}
				}
				return true
			})
		}
		look(file, "")
	}
	err = filepath.WalkDir("templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if text := strings.ReplaceAll(string(data), "{{if ne .Spec.Name .Spec.Domain}}", ""); strings.Contains(text, "Spec.Domain") {
			t.Errorf("%s shows Spec.Domain", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The overview says once why the directory has another name, and which earlier names still lead to the site.
func TestTheOverviewOfASiteWithAnotherName(t *testing.T) {
	const why, leads = "the site keeps its first name", "shop.example leads here"
	p := newCalmSite(t)
	path := sitePath(p.site)
	if text := p.get(path).text(); strings.Contains(text, why) || strings.Contains(text, "leads here") {
		t.Errorf("a site with its first name: %s", text)
	}
	p.isCalledOtherwise()
	if text := p.get(path).text(); !strings.Contains(text, why) || strings.Contains(text, leads) || !strings.Contains(text, "Directory "+api.WebDir+"/"+firstName) {
		t.Errorf("with another one: %s", text)
	}
	if _, err := p.Store.UpdateSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(spec *api.SiteSpec) { spec.Former = []ident.Domain{spec.Domain} }, "Change", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	if text := p.get(path).text(); !strings.Contains(text, leads) {
		t.Errorf("without the earlier name: %s", text)
	}
}

// A backup from before is marked with the name that the site had then, and one of a site that is gone is found by its last one.
func TestTheNameInABackup(t *testing.T) {
	p := newCalmSite(t)
	p.isCalledOtherwise()
	id := func(c string) string { return strings.Repeat(c, 64) }
	p.snapshots = []api.BackupSnapshot{
		{Place: api.BackupLocal, ID: id("c"), Time: p.time.Add(-time.Hour), Name: presentName},
		{Place: api.BackupLocal, ID: id("b"), Time: p.time.Add(-2 * time.Hour), Name: "middle.test"},
		{Place: api.BackupLocal, ID: id("a"), Time: p.time.Add(-3 * time.Hour)},
	}
	text := p.get(sitePath(p.site) + "/backups").text()
	if strings.Count(text, "Called middle.test then") != 1 || strings.Count(text, "Called "+firstName+" then") != 1 || strings.Contains(text, "Called "+presentName) {
		t.Errorf("the tab: %s", text)
	}
	if name := calledLast(p.snapshots, domain(firstName)); name != presentName {
		t.Errorf("it was called %s at last", name)
	}
	slices.Reverse(p.snapshots)
	if name := calledLast(p.snapshots[:1], domain(firstName)); name != firstName {
		t.Errorf("a backup without a name: %s", name)
	}
}
