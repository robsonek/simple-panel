package apt

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Runner is what everything needs here that can run scripts of packages: to install, to remove and to
// repair them, and also to add a repository, which can install gnupg. A plain sysrun.Runner is none, so
// that nobody forgets what such a script can do: apt and dpkg first finish whatever is half installed,
// also if they are asked for something else, and packages of MariaDB restart it.
type Runner interface {
	sysrun.Runner

	// Change runs apt-get or dpkg for something that Changes. touched are packages that may be
	// worked on, besides those that are half installed.
	Change(ctx context.Context, c sysrun.Cmd, touched []string) (sysrun.Result, error)
}

// Changes reports whether a program of this package can change packages and run their scripts, and
// does not only look, download or read lists.
func Changes(c sysrun.Cmd) bool {
	return c.Path == dpkg || c.Path == aptGet && !slices.ContainsFunc(c.Args, func(arg string) bool {
		return slices.Contains([]string{"-s", "--download-only", "update", "indextargets"}, arg)
	})
}

// start runs a program of this package. It refuses to change packages with a runner that is not made
// for that.
func (w *waiter) start(ctx context.Context, r sysrun.Runner, c sysrun.Cmd) (sysrun.Result, error) {
	if !Changes(c) {
		return r.Run(ctx, c)
	}
	changer, ok := r.(Runner)
	if !ok {
		return sysrun.Result{}, fmt.Errorf("%T must not change packages", r)
	}
	return changer.Change(ctx, c, w.touched)
}

// names are those of updates, without the architecture.
func names(updates []Update) []string {
	var list []string
	for _, u := range updates {
		name, _, _ := strings.Cut(u.Name, ":")
		list = append(list, name)
	}
	return list
}
