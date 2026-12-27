package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// reach is how a site is by the kernel: "open", or "closed" with its ports.
func (n *netKernel) reach(uid int) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	number := fmt.Sprint(uid)
	switch {
	case !strings.Contains(n.table, "meta skuid 20000-29999 goto site"), slices.Contains(n.elements["open"], number):
		return "open"
	}
	allowed := []string{"closed"}
	for _, element := range n.elements["ports"] {
		if port, ok := strings.CutPrefix(element, number+" . "); ok {
			allowed = append(allowed, port)
		}
	}
	slices.Sort(allowed[1:])
	return strings.Join(allowed, " ")
}

// reachOf is how a site is to be.
func reachOf(spec *api.SiteSpec) string {
	switch {
	case spec == nil:
		return ""
	case !spec.Network.Closed:
		return "open"
	}
	allowed := []string{"closed"}
	for _, port := range spec.Network.Ports {
		allowed = append(allowed, port.String())
	}
	slices.Sort(allowed[1:])
	return strings.Join(allowed, " ")
}

// copyTree copies what the agent has on the disk, as it is at a moment.
func copyTree(t *testing.T, from string) (to string) {
	t.Helper()
	to = t.TempDir()
	err := filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(to, strings.TrimPrefix(path, from))
		switch entry.Type() {
		case fs.ModeDir:
			return os.MkdirAll(target, 0o755)
		case fs.ModeSymlink:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case 0:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, 0o600)
		}
		return nil // a socket
	})
	if err != nil {
		t.Fatal(err)
	}
	return to
}

// Whichever command fails while a site is closed, opened or gets another exception, and wherever the agent is cut off: it is
// said, the site is as before or as asked, and at no moment does its record say that it is closed while it is open.
func TestEachStepOfAClosingCanFail(t *testing.T) {
	const uid = 20000
	open := func(t *testing.T) *api.SiteSpec { return new(phpSite(t, "a.test")) }
	closed := func(texts ...string) func(t *testing.T) *api.SiteSpec {
		return func(t *testing.T) *api.SiteSpec {
			return new(closedSpec(phpSite(t, "a.test"), ports(t, texts...), nil))
		}
	}
	for name, c := range map[string]struct {
		before, after func(t *testing.T) *api.SiteSpec
		other         bool // another site is closed all the time
	}{
		"the first one is closed":          {open, closed("3000"), false},
		"one more is closed":               {open, closed("3000"), true},
		"it gets another exception":        {closed("3000"), closed("3001"), false},
		"the last one is opened":           {closed("3000"), open, false},
		"it is opened next to a closed":    {closed("3000"), open, true},
		"a new one is closed":              {nil, closed("3000"), false},
		"a new one is open next to closed": {nil, open, true},
	} {
		// how is what goes wrong with the command of a number: it fails, it and all later ones fail, or the agent ends.
		for _, how := range []string{"fails", "all fail", "the agent ends"} {
			t.Run(name+", "+how, func(t *testing.T) {
				t.Parallel()
				step := 1
				if how != "fails" {
					step = 3 // or it takes too long
				}
				for at := 0; ; at += step {
					n := newNetKernel(t)
					n.t = t
					var before *api.SiteSpec
					if c.before != nil {
						before = c.before(t)
						n.mustRequest(*before)
					} else { // the number of the site is the same in all cases
						accts, err := n.loadAccounts()
						if err != nil {
							t.Fatal(err)
						}
						accts.NextUID = uid + 1
						if err := n.saveAccounts(accts); err != nil {
							t.Fatal(err)
						}
					}
					if c.other {
						n.mustRequest(closedSpec(phpSite(t, "other.test"), nil, nil))
					}
					if c.before == nil {
						accts, err := n.loadAccounts()
						if err != nil {
							t.Fatal(err)
						}
						accts.NextUID = uid
						if err := n.saveAccounts(accts); err != nil {
							t.Fatal(err)
						}
					}
					n.mustEnsure()
					after := c.after(t)
					after.Aliases = append(after.Aliases, domain(t, "alias.test")) // for which nginx has to be tested

					record := func() *api.SiteSpec {
						t.Helper()
						spec, err := n.loadSpec(specPath(after.Domain))
						if err != nil {
							t.Fatal(err)
						}
						return spec
					}
					number, line, tree := -1, "", ""
					var table string
					var elements map[string][]string
					n.run = sysrunFunc(func(ctx context.Context, cmd sysrun.Cmd) (sysrun.Result, error) {
						number++
						if spec := record(); spec != nil && spec.Network.Closed && n.reach(uid) == "open" {
							t.Errorf("%d %s %v: the record says that the site is closed, and it is open", at, cmd.Path, cmd.Args)
						}
						if number == at || how == "all fail" && number > at {
							if number == at {
								line = cmd.Path + " " + strings.Join(cmd.Args, " ")
							}
							if how != "the agent ends" {
								return sysrun.Result{Stderr: "injected"}, &sysrun.ExitError{Cmd: cmd.Path, Code: 1, Stderr: "injected"}
							}
							tree = copyTree(t, n.at("/"))
							n.mu.Lock()
							table, elements = n.table, maps.Clone(n.elements)
							n.mu.Unlock()
						}
						return n.Run(ctx, cmd)
					})
					said, err := n.request(*after)
					n.run = n
					if number < at { // there are no more commands
						if err != nil || at < 10 {
							t.Errorf("%d commands, %v", at, err)
						}
						return
					}
					now, reach := record(), n.reach(uid)
					was := fmt.Sprintf("command %d, %s: %v", at, line, err)
					switch {
					case how == "the agent ends":
						if err != nil {
							t.Fatal(was)
						}
						root, owner, clock := tree, n.owner, n.now
						n.Agent = New(n)
						n.root, n.owner, n.now = root, owner, clock
						n.table, n.elements = table, elements
					case err == nil:
						if reachOf(now) != reachOf(after) || reach != reachOf(after) || n.dropIns(*after) != map[bool]int{true: 3}[after.Network.Closed] {
							t.Errorf("%s: it is said to have worked, but the record is %q, the site %q, with %d files: %q", was, reachOf(now), reach, n.dropIns(*after), said)
						}
					default:
						if reachOf(now) != reachOf(before) && reachOf(now) != reachOf(after) {
							t.Errorf("%s: the record is %q", was, reachOf(now))
						}
						if now != nil && reach != reachOf(now) && !strings.Contains(err.Error(), "could not be set back at once") && !strings.Contains(err.Error(), "may still be closed") {
							t.Errorf("%s: the record is %q and the site %q, and nobody says so", was, reachOf(now), reach)
						}
					}
					// Whatever is left is made right by the loop of the agent.
					for range 2 {
						if err := n.renewNetwork(t.Context()); err != nil && !errors.Is(err, errSitesWait) {
							t.Errorf("%s, and later: %v", was, err)
						}
					}
					if now := record(); now != nil && (n.reach(uid) != reachOf(now) || n.dropIns(*now) != map[bool]int{true: 3}[now.Network.Closed]) {
						t.Errorf("%s: later, the record is %q and the site %q, with %d files", was, reachOf(now), n.reach(uid), n.dropIns(*now))
					}
					if t.Failed() {
						return
					}
				}
			})
		}
	}
}

// The table is removed again and again while a site is closed and opened, and its exceptions change.
func TestAClosingWhileTheTableIsRemoved(t *testing.T) {
	n := newNetKernel(t)
	n.now = time.Now
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { n.KeepNetwork(ctx); close(done) }()
	flushing := make(chan struct{})
	go func() {
		defer close(flushing)
		for ctx.Err() == nil {
			n.flush()
			time.Sleep(3 * time.Millisecond)
		}
	}()
	worked := 0
	for i := range 40 {
		want := spec
		if i%4 != 3 {
			want = closedSpec(spec, ports(t, fmt.Sprint(3000+i)), nil)
		}
		if _, err := n.request(want); err == nil {
			worked++
		}
	}
	cancel()
	<-flushing
	<-done
	n.networkContent = "" // the last look may have been cut off
	if err := n.renewNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	record, err := n.loadSpec(specPath(spec.Domain))
	if err != nil || n.reach(20000) != reachOf(record) {
		t.Errorf("the record is %q and the site %q, %v", reachOf(record), n.reach(20000), err)
	}
	if worked == 0 {
		t.Error("nothing has worked")
	}
}
