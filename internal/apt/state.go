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

// UpstreamVersion returns the version of an installed package without what Debian adds to it, such as
// "8.12.2", or "" if it is not completely installed.
func UpstreamVersion(ctx context.Context, r sysrun.Runner, name string) (string, error) {
	res, err := r.Run(ctx, sysrun.Cmd{Path: dpkgQuery, Args: []string{"-W", "-f=${db:Status-Status} ${Version}\n", "--", name}})
	if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && exit.Code == 1 { // it knows no such package
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("query an installed package: %w", withStderr(err))
	}
	version, ok := strings.CutPrefix(strings.TrimSpace(res.Stdout), "installed ")
	if !ok {
		return "", nil
	}
	return upstream(version), nil
}

// upstream takes from a version what Debian adds to it, or returns "" for something else.
func upstream(version string) string {
	if !packageVersion.MatchString(version) {
		return ""
	}
	if _, rest, ok := strings.Cut(version, ":"); ok {
		version = rest
	}
	if i := strings.LastIndexByte(version, '-'); i > 0 {
		version = version[:i]
	}
	return version
}

// UpstreamVersions is UpstreamVersion for all installed packages that match one of the patterns, by name.
func UpstreamVersions(ctx context.Context, r sysrun.Runner, patterns ...string) (map[string]string, error) {
	res, err := r.Run(ctx, sysrun.Cmd{Path: dpkgQuery, Args: append([]string{"-W", "-f=${db:Status-Status} ${Package} ${Version}\n", "--"}, patterns...)})
	// Status 1 means that a pattern matches nothing.
	if exit, ok := errors.AsType[*sysrun.ExitError](err); err != nil && (!ok || exit.Code != 1) {
		return nil, fmt.Errorf("query installed packages: %w", withStderr(err))
	}
	versions := map[string]string{}
	for line := range strings.Lines(res.Stdout) {
		if words := strings.Fields(line); len(words) == 3 && words[0] == "installed" && upstream(words[2]) != "" {
			versions[words[1]] = upstream(words[2])
		}
	}
	return versions, nil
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

var keepConfig = []string{"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}

// again are the arguments that install packages once more, or in the version that there is now.
func again(pkgs []string) []string {
	return append(append([]string{"install", "-y", "--reinstall", "-o", "APT::Cmd::Pattern-Only=true"}, keepConfig...), append([]string{"--"}, pkgs...)...)
}

// What an installation that was cut off leaves takes up to two steps:
//
//   - One package is there in the new version, and another one that it needs in the same version
//     in the old one, half installed or not. Then apt refuses everything with "Unmet
//     dependencies", also to install one of the two again. Only fixBroken without any name
//     brings the other one, and nothing else.
//   - A package was cut off while its files were being replaced, and nothing depends on that yet.
//     For apt all is well then, and fixBroken does nothing. It has to be installed again, which
//     brings what it needs in the same version.
//
// This was tried with every point at which two such packages can be cut off.
var fixBroken = append([]string{"--fix-broken", "install", "-y"}, keepConfig...)

// noRemove adds what aptGet adds to an installation.
func noRemove(args []string) []string {
	return slices.Insert(slices.Clone(args), slices.Index(args, "install")+1, "--no-remove")
}

// planRepair returns what the next step of Finish would install that is not there in the same
// version.
func planRepair(ctx context.Context, r sysrun.Runner, broken []string) (updates []Update, labels []string, err error) {
	plan, labels, err := planOf(ctx, r, noRemove(fixBroken))
	if err == nil && len(plan) == 0 && len(broken) > 0 {
		plan, labels, err = planOf(ctx, r, noRemove(again(broken)))
	}
	if err != nil {
		return nil, nil, err
	}
	var kept []string
	for i, u := range plan {
		if u.From != u.To {
			updates, kept = append(updates, u), append(kept, labels[i])
		}
	}
	return updates, kept, nil
}

// Finish finishes what an installation has left that was cut off: packages that dpkg has only
// partly, and versions that do not go together. It repairs and protects dpkg like Install, and never
// removes a package. It installs again what is there, and otherwise only what is listed with its
// version, also if a package is half installed or new. If that is not enough, it returns a
// MoreNeededError; what dpkg could do by itself is done then. p may be nil.
func Finish(ctx context.Context, r Runner, p rpc.Progress, listed []Update) error {
	w := newWaiter(p)
	return w.finish(ctx, r, &progressLines{p: w.p}, listed)
}

func (w *waiter) finish(ctx context.Context, r Runner, lines *progressLines, listed []Update) error {
	// It fails for those that need another version of others.
	configured := w.configurePending(ctx, r, lines)
	step := func(args []string) error {
		plan, _, err := planOf(ctx, r, noRemove(args))
		if err != nil {
			return err
		}
		if err := onlyThese(plan, listed); err != nil || len(plan) == 0 {
			return err
		}
		// Not with repairing, which would call this again.
		if err = w.guarded(allowance{Updates: listed}, args, func(args []string) error {
			_, err := w.aptGet(ctx, context.WithoutCancel(ctx), r, lines, args...)
			return err
		}); err != nil {
			err = lines.explain(err)
		}
		return err
	}
	if err := step(fixBroken); err != nil {
		return errors.Join(err, configured)
	}
	broken, err := Unfinished(ctx, r)
	if err != nil || len(broken) == 0 {
		return err
	}
	if err := step(again(broken)); err != nil {
		return errors.Join(err, configured)
	}
	if broken, err = Unfinished(ctx, r); err == nil && len(broken) > 0 {
		err = errors.Join(fmt.Errorf("still only half installed: %s", strings.Join(broken, ", ")), configured)
	}
	return err
}
