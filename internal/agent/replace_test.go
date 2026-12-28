package agent

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mayReplace are all functions that get around the rule that what somebody has changed by hand
// stays, or that could, and why each may. Before you add one: is the file what somebody has just
// asked to replace, and has a page or a command said so? If not, use newChange or mustWrite with
// the context as it is, which leave his file alone.
var mayReplace = map[string]string{
	// overwriting: his work is replaced.
	"agent.applyCertified: overwriting":    "the page of the site shows what was changed and offers to apply the site again",
	"agent.restoreSite: overwriting":       "only for a restore of the files and the databases together, whose question says so",
	"agent.recreateSite: overwriting":      "the site is not on this server, so nothing of it belongs to somebody",
	"agent.applyCron: overwriting":         "the units and the table are the jobs that somebody has just chosen; the slice and the script of all sites are left out",
	"agent.setPrograms: overwriting":       "the units are the programs that somebody has just chosen; the slice and the scripts of all programs are left out",
	"agent.setRedis: overwriting":          "the files of the instances are what somebody has just chosen; the slice of the site is left out",
	"agent.overwriting: overwriting":       "this is the context",
	"agent.dropFormerCommand: overwriting": "asks whether it is one, before it deletes a command that is no more",
	"agent.mustWrite: overwriting":         "asks whether it is one",
	"agent.replace: overwriting":           "asks whether it is one, for the table of cron",
	"agent.ensureNginxBase: overwriting":   "a command of root, whose files say that the setup overwrites them",
	"agent.scheduleBackups: overwriting":   "the file is nothing but the schedule, which somebody has just chosen",

	// replaces: the same for one content that somebody has seen.
	"agent.mustWrite: replaces": "with overwriting, or for the content that somebody has confirmed on the page of the server",

	// byHand: the content is his, with something changed that the panel has to change.
	"agent.derived: byHand":       "only if the present content is not one of the panel",
	"agent.staleHosts: byHand":    "the limits for a virtual host from before there were records",
	"agent.startSite: byHand":     "the table of cron as somebody has left it, which a restore takes away for a while",
	"agent.automaticFile: byHand": "the present content, which is not written",

	// recordWritten and recordAs: without the check of recordFile.
	"agent.recordFile: recordAs":     "this is the check",
	"agent.recordWritten: recordAs":  "those who call it are here",
	"agent.vhostWith: recordWritten": "the present content, which is just what the panel writes",
	"agent.RecordWritten: recordAs":  "for the setup, as ensureNginxBase",
	"setup.wrote: RecordWritten":     "for the setup, as ensureNginxBase",

	// Writers of files. What they get for a place of templates has been through recordFile or wrote.
	"agent.writeFile: writes":         "calls recordFile",
	"agent.write: writes":             "calls recordFile, for a change",
	"agent.renewAutomatic: writes":    "calls recordFile",
	"agent.scheduleBackups: writes":   "calls recordFile",
	"agent.setUpdatesMode: writes":    "calls recordFile, and refuses before if somebody has changed the file",
	"agent.writeHosts: writes":        "the line about the reports of PHP; everything else in the file stays",
	"agent.atTheStart: writes":        "a record below /run, which nobody else has",
	"agent.recordStart: writes":       "the same",
	"agent.recordAs: writes":          "the records themselves",
	"agent.giveCronTimes: writes":     "a number of its own; the tables of cron only get another time",
	"agent.isThere: writes":           "the records themselves",
	"agent.ensureLink: writes":        "the php of a site, and the mask that keeps systemd from running programs of a site outside of its sandbox",
	"agent.SetUpRemote: writes":       "keys and addresses of the remote backups",
	"agent.acquireAs: writes":         "a lock",
	"agent.lockOpenFile: writes":      "the locks of apt, dpkg and certbot",
	"agent.backUpPanel: writes":       "a copy for a backup",
	"agent.dumpDatabase: writes":      "a copy for a backup",
	"agent.exchangePaths: writes":     "the directories of a site, during a restore",
	"agent.emptyRedis: writes":        "the data of Redis, during a restore",
	"agent.returnRedis: writes":       "the data that Redis had before a restore",
	"agent.putBackFiles: writes":      "the directory that a site had before a restore",
	"agent.hardenKernel: writes":      "the running kernel, in /proc/sys",
	"agent.readForeign: writes":       "only reads",
	"agent.reserve: writes":           "the running kernel, in /proc/sys",
	"agent.limitSwap: writes":         "the running kernel, in /sys/fs/cgroup: what systemd has read from its files",
	"agent.MakeSwap: writes":          "fstab with one more line, by a command of root",
	"agent.useSwapFile: writes":       "the file for the swap, by a command of root, which puts back what was there if it fails",
	"agent.SetDatabaseMemory: writes": "a file of the owner, by a command of root about just that setting; what else is in it stays",
	"agent.SetUserNumbers: writes":    "the same for the numbers of new accounts, also by the setup if they are those of Debian; everything else in the file stays",
	"agent.SetOvercommit: writes":     "the same for a setting of the kernel, and the running one in /proc/sys",
	"agent.sayUpdates: writes":        "a log",
	"agent.writeDefinitions: writes":  "a copy during a restore",
	"setup.ensure: writes":            "calls wrote",
	"setup.changeDomain: writes":      "calls wrote for the virtual host of the panel; the others are data",
	"setup.panel: writes":             "calls wrote",
	"setup.AllowAccess: writes":       "the addresses that root has just given",
	"setup.newGatePassword: writes":   "a password",
	"setup.changeSSH: writes":         "SSH, by a command of root, with a test that he still gets in",
	"setup.Lock: writes":              "a lock",
	"apt.guarded: writes":             "what apt may do, for the hook",
	"apt.CheckPlan: writes":           "what apt wanted besides, for whoever has started it",
	"apt.ensureRepo: writes":          "the key and the source of a repository, by the setup and before PHP is installed. There is no record of them; the page Server says if one is not as the panel writes it, and that the setup puts it back",
	"main.lockSocket: writes":         "a lock",
	"main.open: writes":               "a terminal",
	"main.openTerminal: writes":       "a terminal",
	"main.changePause: writes":        "the pause of a program, a file of the site",
}

func TestWhoMayReplaceAFile(t *testing.T) {
	found := map[string]bool{}
	for name, dir := range map[string]string{"agent": ".", "setup": "../setup", "apt": "../apt", "main": "../../cmd/simple-panel"} {
		fset := token.NewFileSet()
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(paths) == 0 {
			t.Fatal(dir, err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range parsed.Decls {
				in := "a variable"
				if f, ok := decl.(*ast.FuncDecl); ok {
					in = f.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					if what := replaces(n); what != "" {
						found[name+"."+in+": "+what] = true
					}
					return true
				})
			}
		}
	}
	for _, what := range slices.Sorted(maps.Keys(found)) {
		if mayReplace[what] == "" {
			t.Errorf("%s is new: it could replace what somebody has changed by hand, see mayReplace", what)
		}
	}
	for what := range mayReplace {
		if !found[what] {
			t.Errorf("%s is gone, take it out of the list", what)
		}
	}
}

// replaces says what a piece of code does that needs a place in mayReplace, or returns "".
func replaces(n ast.Node) string {
	field := func(e ast.Expr) string {
		name := ""
		switch e := e.(type) {
		case *ast.Ident:
			name = e.Name
		case *ast.SelectorExpr:
			name = e.Sel.Name
		}
		if name == "byHand" || name == "replaces" {
			return name
		}
		return ""
	}
	switch n := n.(type) {
	case *ast.CompositeLit:
		if key, ok := n.Type.(*ast.Ident); ok && key.Name == "overwriteKey" {
			return "overwriting" // around the function of that name
		}
	case *ast.KeyValueExpr:
		return field(n.Key)
	case *ast.AssignStmt:
		for _, left := range n.Lhs {
			if s, ok := left.(*ast.SelectorExpr); ok && field(s) != "" {
				return field(s)
			}
		}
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
		case name == "overwriting", name == "recordWritten", name == "RecordWritten", name == "recordAs":
			return name
		case name == "WriteOwned", name == "WriteFile" && (of == "sysrun" || of == "os"),
			name == "Write" && len(n.Args) == 3, // of a sysrun.Txn
			name == "write" && len(n.Args) == 5, // of an Agent
			of == "os" && (name == "Create" || name == "OpenFile"),
			strings.HasPrefix(name, "Rename"): // of any package
			return "writes"
		}
	}
	return ""
}

// What the test looks for, in ways to write it that are easy to miss.
func TestWhatCountsAsReplacing(t *testing.T) {
	for code, want := range map[string]string{
		`context.WithValue(ctx, overwriteKey{}, say)`: "overwriting",
		`overwriting(ctx, p)`:                         "overwriting",
		`syscall.Rename(tmp, path)`:                   "writes",
		`unix.Renameat2(a, tmp, a, path, 0)`:          "writes",
		`root.Rename(tmp, path)`:                      "writes",
		`os.Remove(path)`:                             "",
	} {
		parsed, err := parser.ParseExpr(code)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		ast.Inspect(parsed, func(n ast.Node) bool {
			if what := replaces(n); what != "" {
				got = what
			}
			return true
		})
		if got != want {
			t.Errorf("%s: %q, want %q", code, got, want)
		}
	}
}

// Whoever writes without asking first gets an error, and nothing is lost.
func TestAWriterThatDoesNotAskFails(t *testing.T) {
	s := installed(t)
	const path = unitDir + "/x.service"
	wanted := file{path: path, data: []byte("of the panel\n"), mode: 0o644}
	if err := s.writeFile(wanted); err != nil {
		t.Fatal(err)
	}
	next := wanted
	next.data = []byte("of the next version\n")
	s.write(path, "mine\n")
	if err := s.writeFile(next); err == nil || s.read(path) != "mine\n" {
		t.Errorf("writeFile: %v, %q", err, s.read(path))
	}
	c, err := s.newChange(t.Context(), "x", next)
	if err != nil || c.pending() {
		t.Errorf("newChange: %v", err)
	}
	// Even one that says it is due.
	c.differ[path] = true
	quietly := func() error { return nil }
	if err := c.commit(quietly, quietly, func(_ context.Context, restore func() error) error { return restore() }); err == nil || s.read(path) != "mine\n" {
		t.Errorf("commit: %v, %q", err, s.read(path))
	}
	// Permission is for one content.
	if due, err := s.mustWrite(overwriting(t.Context(), nil), &next); !due || err != nil {
		t.Fatalf("%v, %v", due, err)
	}
	s.write(path, "mine, and more\n")
	if err := s.writeFile(next); err == nil || s.read(path) != "mine, and more\n" {
		t.Errorf("changed since: %v, %q", err, s.read(path))
	}
	if due, err := s.mustWrite(overwriting(t.Context(), nil), &next); !due || err != nil {
		t.Fatalf("%v, %v", due, err)
	}
	if err := s.writeFile(next); err != nil || s.read(path) != string(next.data) {
		t.Errorf("asked for: %v, %q", err, s.read(path))
	}
	// What is gone is written, but not by a renewal.
	if err := os.Remove(s.at(path)); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		ctx context.Context
		due bool
	}{{t.Context(), true}, {overwriting(t.Context(), nil), true}, {gently(t.Context()), false}, {overwriting(gently(t.Context()), nil), false}} {
		if due, err := s.mustWrite(tt.ctx, &next); due != tt.due || err != nil {
			t.Errorf("gone: %v, want %v, %v", due, tt.due, err)
		}
	}
}
