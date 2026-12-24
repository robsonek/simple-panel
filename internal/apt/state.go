package apt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// States returns the state dpkg has each package in that matches one of the
// patterns, or every package if there are none.
func States(ctx context.Context, r sysrun.Runner, patterns ...string) (map[string]string, error) {
	res, err := r.Run(ctx, sysrun.Cmd{
		Path: dpkgQuery,
		Args: append([]string{"-W", "-f=${db:Status-Status} ${Package}\n", "--"}, patterns...),
	})
	// Status 1 means that a pattern matches nothing.
	var exit *sysrun.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.Code == 1 && len(patterns) > 0) {
		return nil, fmt.Errorf("query installed packages: %w", withStderr(err))
	}
	states := map[string]string{}
	for line := range strings.Lines(res.Stdout) {
		if state, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			states[name] = state
		}
	}
	return states, nil
}

// Broken reports whether a finished installation or removal does not leave a
// package in this state.
func Broken(state string) bool {
	switch state {
	case "", "installed", "config-files", "not-installed":
		return false
	}
	return true
}

// Present reports whether a package in this state has files on the server, other than
// its configuration.
func Present(state string) bool { return state == "installed" || Broken(state) }

// Repair finishes the installation of packages that dpkg has only partly: it
// lets dpkg configure what is left, and installs again what that does not mend.
// It waits and protects dpkg like Install. p may be nil.
func Repair(ctx context.Context, r sysrun.Runner, p rpc.Progress, pkgs ...string) error {
	return repair(ctx, r, p, false, pkgs)
}

// Finish is Repair for a caller who was told that nothing else is updated. If apt would have to do
// that to install one of them again, it returns a MoreNeededError.
func Finish(ctx context.Context, r sysrun.Runner, p rpc.Progress, pkgs ...string) error {
	return repair(ctx, r, p, true, pkgs)
}

func repair(ctx context.Context, r sysrun.Runner, p rpc.Progress, alone bool, pkgs []string) error {
	if err := checkPackageNames(pkgs); err != nil || len(pkgs) == 0 {
		return err
	}
	w := newWaiter(p)
	lines := &progressLines{p: w.p}
	// A failure may concern a package that is to be installed again, or another
	// one altogether.
	configured := w.configurePending(ctx, r, lines)
	broken, err := notInstalled(ctx, r, pkgs)
	if err != nil || len(broken) == 0 {
		return errors.Join(err, ctx.Err())
	}
	args := append([]string{"install", "-y", "--reinstall",
		"-o", "APT::Cmd::Pattern-Only=true",
		"-o", "Dpkg::Options::=--force-confdef",
		"-o", "Dpkg::Options::=--force-confold",
		"--"}, broken...)
	if alone {
		if err := onlyThese(ctx, r, slices.Insert(slices.Clone(args), 1, "--no-remove"), func(u Update) bool {
			name, _, _ := strings.Cut(u.Name, ":")
			return u.From == "" || slices.Contains(broken, name)
		}); err != nil {
			return errors.Join(err, configured)
		}
	}
	if _, err := w.aptGet(ctx, context.WithoutCancel(ctx), r, lines, args...); err != nil {
		return fmt.Errorf("repair %s: %w", strings.Join(broken, ", "), errors.Join(lines.explain(err), configured))
	}
	return nil
}
