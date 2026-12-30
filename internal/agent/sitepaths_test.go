package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// maySeeSites are all functions that name a directory of a site or the one that they are all in, and what
// they do with it. Root never opens a path in there: the site can put a link in its place at any moment, and root
// would read, change or delete a file from elsewhere. sysrun.SiteFS does that with the rights of the site.
// Before you add one: root may only work with the directory itself, whose parent belongs to root, or with
// what is in it once no process of the site is left.
var maySeeSites = map[string]string{
	"agent.a variable: names": "the constants, the directory of all sites itself, which belongs to root, and the disk that it is on",
	"agent.siteHome: names":   "this is the path",
	"agent.newFiles: names":   "this is the path for the files of a backup until they take the place of the others",

	// With the rights of the site.
	"agent.siteFS: names":      "a SiteFS",
	"agent.prepareHome: names": "a SiteFS",

	// The directory itself, whose parent belongs to root.
	"agent.ensureSiteDirs: names, ensureDir": "creates it, or corrects its owner and mode; the others are not of the site",
	"agent.checkState: names":                "whether it is there, before a site is created",
	"agent.keepsNumber: names":               "whether it is there: then its files have the number of the site",
	"agent.wasMade: names":                   "whether it is there: then something of the site may have run",
	"agent.numbersOfSites: names":            "the owner of each directory in the one of all sites, which belongs to root, without following a link",
	"agent.numbersOf: names":                 "the owner of the files of a restore, whose parent belongs to root, without following a link",
	"agent.filesGone: names":                 "whether it is there",
	"agent.settledState: names":              "whether it is there",
	"agent.drift: names":                     "its owner and mode, and whether the directory of all sites is a link",
	"agent.deletable: names":                 "asks the kernel for what is mounted in it, and opens nothing",
	"agent.checkRestorable: names":           "the same",
	"agent.fetchFiles: names, ensureDir":     "creates the new one, and a SiteFS fills it",
	"agent.exchangeFiles: names, exchange":   "the new one and the present one change their names",
	"agent.putBackFiles: names, os.Rename":   "gives the new one its name",

	// All that is in it, with rm, which follows no link.
	"agent.removeSite: names, os.RemoveAll, remove, removeTree": "removeTree, after the last process of the site has ended; the others are for logs, certificates and records, which belong to root",
	"agent.removeNewFiles: names, os.Chmod, removeTree":         "removeTree, after the directory around it, which belongs to root, was closed to the site",

	"agent.backUpSite: names, os.RemoveAll": "restic reads it in a sandbox that has nothing else of the server; what is deleted is the directory for the databases",

	"agent.countIn: names, os.ReadDir": "a service with the rights of the site counts them, and has nothing else of the server; and only root makes names in the directory of Redis",

	// A path in a configuration or an argument. Whoever opens it has the rights of the site or of nginx.
	"agent.vhostFile: names":       "the root of the virtual host",
	"agent.fpmFiles: names":        "for the sandbox and the pool",
	"agent.cronFiles: names":       "for the sandbox",
	"agent.programUnitFile: names": "for the sandbox",
	"agent.createAccount: names":   "the home directory of the account, which useradd does not create",
	"agent.ensureAccount: names":   "whether it is there: then its files have the number of the site",

	// Where nginx or the owner must not lead root.
	"agent.mayBeOfSite: names":  "compares paths",
	"agent.outsideSites: names": "leaves out files for nginx that are in there",
	"agent.otherWay: names":     "compares it with what is mounted",
	"setup.checkLinks: names":   "whether the directory of all sites is a link",

	// The disk.
	"agent.needForRestore: names":                "its free space",
	"agent.roomForCopy: names":                   "its free space",
	"agent.syncFiles: names, runs /usr/bin/sync": "writes all of the file system to the disk",
}

// The list also has what each of them does with files, so that nothing is added to one unseen.
func TestWhoMaySeeTheFilesOfSites(t *testing.T) {
	found := map[string]bool{}
	for name, dir := range map[string]string{"agent": ".", "setup": "../setup", "apt": "../apt", "sshd": "../sshd", "main": "../../cmd/simple-panel"} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(paths) == 0 {
			t.Fatal(dir, err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range parsed.Decls {
				in := "a variable"
				if f, ok := decl.(*ast.FuncDecl); ok {
					in = f.Name.Name
				}
				if what := withSites(decl); what != "" {
					found[name+"."+in+": "+what] = true
				}
			}
		}
	}
	for _, what := range slices.Sorted(maps.Keys(found)) {
		if maySeeSites[what] == "" {
			t.Errorf("%s is new: root must not open what a site can replace, see maySeeSites", what)
		}
	}
	for what := range maySeeSites {
		if !found[what] {
			t.Errorf("%s is gone, take it out of the list", what)
		}
	}
}

// withSites returns "names" if a piece of code names a directory of sites, and then also all that it does with
// files and which programs it runs.
func withSites(decl ast.Node) string {
	names, does := false, map[string]bool{}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			switch n.Name {
			case "siteHome", "newFiles", "filesParent", "webDir", "WebDir":
				names = true
			}
		case *ast.BasicLit:
			if text, err := strconv.Unquote(n.Value); err == nil && n.Kind == token.STRING && strings.HasPrefix(text, "/var/www") {
				names = true
			}
		case *ast.SelectorExpr:
			of, _ := n.X.(*ast.Ident)
			switch {
			case of != nil && of.Name == "os" && ofFiles[n.Sel.Name], of != nil && of.Name == "sysrun" && ofFiles[n.Sel.Name]:
				does[of.Name+"."+n.Sel.Name] = true
			case ofAgent[n.Sel.Name]:
				does[n.Sel.Name] = true
			}
		case *ast.KeyValueExpr: // of a sysrun.Cmd
			if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Path" {
				if path, ok := n.Value.(*ast.BasicLit); ok {
					does["runs "+strings.Trim(path.Value, `"`)] = true
				}
			}
		}
		return true
	})
	if !names {
		return ""
	}
	return strings.Join(append([]string{"names"}, slices.Sorted(maps.Keys(does))...), ", ")
}

var (
	ofFiles = set("Open OpenFile OpenRoot OpenInRoot Create ReadFile WriteFile ReadDir DirFS CopyFS Remove RemoveAll Rename Mkdir MkdirAll" +
		" Chmod Chown Lchown Chtimes Truncate Link Symlink Stat WriteIn OpenRegular ExtractTar")
	// The same by methods of the agent.
	ofAgent = set("ensureDir setOwner writeFile remove removeTree exchange")
)

func set(words string) map[string]bool {
	all := map[string]bool{}
	for _, word := range strings.Fields(words) {
		all[word] = true
	}
	return all
}

// What the test looks for, in ways to write it that are easy to miss.
func TestWhatCountsAsSeeingSites(t *testing.T) {
	for code, want := range map[string]string{
		`func f() { data, _ := os.ReadFile(filepath.Join(siteHome(d), ".env")) }`:                 "names, os.ReadFile",
		`func f() { home := siteHome(d); a.removeTree(ctx, home) }`:                               "names, removeTree",
		`func f() { open := os.Open; open("/var/www/a.test/x") }`:                                 "names, os.Open",
		`func f() { a.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/chown", Args: []string{webDir}}) }`: "names, runs /usr/bin/chown",
		`func f() { return api.WebDir }`:                                                          "names",
		`func f() { os.ReadFile("/etc/passwd") }`:                                                 "",
	} {
		parsed, err := parser.ParseFile(token.NewFileSet(), "", "package p\n"+code, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if got := withSites(parsed.Decls[0]); got != want {
			t.Errorf("%s: %q, want %q", code, got, want)
		}
	}
}
