package apt

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	aptCache = "/usr/bin/apt-cache"
	aptMark  = "/usr/bin/apt-mark"

	// maxProblem is how much of a message of apt about a source is kept.
	maxProblem = 400
)

// Update is a package that an upgrade of everything would install now.
type Update struct {
	Name string // with ":ARCHITECTURE" if that is not the one of the server
	From string // the version that is installed; empty for a package that others newly need
	To   string
	// Source is the Name of a repository of the panel, or one of those below.
	Source string
}

// Values of Update.Source besides the names of repositories.
const (
	SourceSecurity = "security" // the security updates of Debian
	SourceDebian   = "debian"   // everything else from Debian
	SourceOther    = "other"    // a repository that the owner has added
)

// Pending is what an upgrade of everything would do now.
type Pending struct {
	Updates []Update
	// Kept are packages with an update that apt does not install, because somebody holds the
	// package or because others would have to be removed for it.
	Kept []string
	// Held are those of Kept that somebody holds on purpose, with "apt-mark hold".
	Held []string

	// Unmet: the versions of installed packages do not go together, because an installation was
	// cut off between them. Apt tells nothing else until that is finished.
	Unmet bool
	// Repair are the updates and new packages that Finish needs, besides installing again what is
	// there.
	Repair []Update
	// RepairProblem is why that is not known, or "".
	RepairProblem string
}

// HeldBack are those of Kept that nobody holds on purpose.
func (p Pending) HeldBack() []string {
	return slices.DeleteFunc(slices.Clone(p.Kept), func(name string) bool { return slices.Contains(p.Held, name) })
}

var (
	// upgradeName is a package name as apt prints it, with the architecture if it is a foreign one.
	upgradeName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]*[a-z0-9+.](:[a-z0-9-]+)?$`)

	// packageVersion is Debian's format.
	packageVersion = regexp.MustCompile(`^[0-9][A-Za-z0-9.+~:-]*$`)

	// "Inst NAME [OLD] (NEW LABEL:VERSION/ARCHIVE, ... [ARCHITECTURE])". A new package has no old
	// version.
	instLine = regexp.MustCompile(`^Inst (\S+)(?: \[([^\]]*)\])? \((\S+) ?([^)]*)\)`)
)

// FindPending asks apt what it would upgrade, without changing anything and without waiting for
// other package operations. repos are those that Update.Source can name. The answer is as old as
// the package lists, see Refresh.
func FindPending(ctx context.Context, r sysrun.Runner, repos []Repo) (Pending, error) {
	broken, err := Unfinished(ctx, r)
	if err != nil {
		return Pending{}, err
	}
	var p Pending
	res, err := simulate(ctx, r, "upgrade", "--with-new-pkgs")
	if p.Unmet = isUnmet(err); err != nil && !p.Unmet {
		return Pending{}, fmt.Errorf("ask apt for updates: %w", withStderr(err))
	}
	if !p.Unmet {
		var labels []string
		p, labels = parseUpgrade(res.Stdout)
		if err := findSources(ctx, r, p.Updates, labels, repos); err != nil {
			return Pending{}, err
		}
	}
	if len(p.Kept) > 0 {
		res, err := r.Run(ctx, sysrun.Cmd{Path: aptMark, Args: []string{"showhold"}})
		if err != nil {
			return Pending{}, fmt.Errorf("ask apt which packages somebody holds: %w", withStderr(err))
		}
		held := strings.Fields(res.Stdout)
		for _, name := range p.Kept {
			if slices.Contains(held, name) {
				p.Held = append(p.Held, name)
			}
		}
	}
	if len(broken) == 0 && !p.Unmet {
		return p, nil
	}
	plan, labels, err := planRepair(ctx, r, broken)
	if err == nil {
		err = findSources(ctx, r, plan, labels, repos)
	}
	if err != nil && p.Unmet {
		return Pending{}, fmt.Errorf("the versions of installed packages do not go together, and apt cannot put that right by itself: %w", err)
	}
	if err != nil {
		p.RepairProblem = shorten(err.Error())
		return p, nil
	}
	p.Repair = plan
	return p, nil
}

// simulate has apt-get only say what it would do.
func simulate(ctx context.Context, r sysrun.Runner, args ...string) (sysrun.Result, error) {
	return r.Run(ctx, sysrun.Cmd{
		Path: aptGet,
		// As root, apt would also lock what it only looks at.
		Args: append([]string{"-s", "-o", "Debug::NoLocking=true"}, args...),
		Env:  []string{noninteractive},
	})
}

// unmet matches what apt says if the versions of installed packages do not go together.
var unmet = regexp.MustCompile(`(?m)^E: Unmet dependencies`)

func isUnmet(err error) bool {
	var exit *sysrun.ExitError
	return errors.As(err, &exit) && unmet.MatchString(exit.Stderr)
}

// Unmet reports whether the versions of installed packages do not go together, see Pending.
func Unmet(ctx context.Context, r sysrun.Runner) (bool, error) {
	_, err := simulate(ctx, r, "check")
	if err != nil && !isUnmet(err) {
		return false, fmt.Errorf("ask apt whether packages go together: %w", withStderr(err))
	}
	return err != nil, nil
}

// findSources sets the Source of updates, given what apt says about their origin, and sorts them.
func findSources(ctx context.Context, r sysrun.Runner, updates []Update, labels []string, repos []Repo) error {
	if len(updates) == 0 {
		return nil
	}
	names := make([]string, len(updates))
	for i, u := range updates {
		if !upgradeName.MatchString(u.Name) || !packageVersion.MatchString(u.To) {
			return fmt.Errorf("apt has answered %q in version %q", u.Name, u.To)
		}
		names[i] = u.Name
	}
	res, err := r.Run(ctx, sysrun.Cmd{Path: aptCache, Args: append([]string{"policy", "--"}, names...)})
	if err != nil {
		return fmt.Errorf("ask apt where updates come from: %w", withStderr(err))
	}
	from := parsePolicy(res.Stdout)
	for i, u := range updates {
		updates[i].Source = sourceOf(from[u.Name][u.To], labels[i], repos)
	}
	slices.SortFunc(updates, func(x, y Update) int { return strings.Compare(x.Name, y.Name) })
	return nil
}

// parseUpgrade reads the output of a simulated upgrade. labels are what apt says about the
// origin of each update.
func parseUpgrade(out string) (p Pending, labels []string) {
	keeping := false
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\n")
		if m := instLine.FindStringSubmatch(line); m != nil {
			p.Updates = append(p.Updates, Update{Name: m[1], From: m[2], To: m[3]})
			labels = append(labels, m[4])
			continue
		}
		if keeping = keeping && strings.HasPrefix(line, " "); keeping {
			p.Kept = append(p.Kept, strings.Fields(line)...)
		}
		if strings.HasSuffix(line, " have been kept back:") || strings.HasPrefix(line, "The following upgrades have been deferred") {
			keeping = true
		}
	}
	slices.Sort(p.Kept)
	return p, labels
}

// parsePolicy reads the output of "apt-cache policy" and returns the sources, as "URI
// SUITE/COMPONENT", by package and version.
func parsePolicy(out string) map[string]map[string][]string {
	all := map[string]map[string][]string{}
	var versions map[string][]string
	version, table := "", false
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\n")
		switch fields := strings.Fields(line); {
		case line != "" && line[0] != ' ':
			versions, version, table = map[string][]string{}, "", false
			all[strings.TrimSuffix(line, ":")] = versions
		case line == "  Version table:":
			table = true
		case !table || versions == nil:
		case strings.HasPrefix(line, "     ") && !strings.HasPrefix(line, "      ") && len(fields) >= 2:
			version = fields[0]
		case strings.HasPrefix(line, " *** ") && len(fields) >= 3:
			version = fields[1]
		case len(fields) >= 3:
			versions[version] = append(versions[version], fields[1]+" "+fields[2])
		}
	}
	return all
}

func sourceOf(sources []string, label string, repos []Repo) string {
	for _, source := range sources {
		uri, _, _ := strings.Cut(source, " ")
		for _, repo := range repos {
			if strings.TrimSuffix(uri, "/") == strings.TrimSuffix(repo.URI, "/") {
				return repo.Name
			}
		}
	}
	switch {
	case strings.Contains(label, "Debian-Security:"):
		return SourceSecurity
	case strings.HasPrefix(label, "Debian:"), strings.HasPrefix(label, "Debian Backports:"):
		return SourceDebian
	}
	return SourceOther
}

// Problem is what is wrong with a source.
type Problem struct {
	// Source is the Name of a repository, the host of another one, or "" if apt does not say.
	Source  string
	Message string
}

var urlHost = regexp.MustCompile(`(?:https?|ftp)://([^/\s]+)`)

// Refresh downloads the lists of all sources. problems are those of the sources that could not
// be read or verified; the others are up to date then. It waits like Install for others that
// download lists, but not for installations.
func Refresh(ctx context.Context, r sysrun.Runner, repos []Repo) (problems []Problem, err error) {
	res, err := newWaiter(nil).aptGet(ctx, ctx, r, nil, "update", "-o", "APT::Update::Error-Mode=any")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var exit *sysrun.ExitError
	if err != nil && (errors.Is(err, ErrLocked) || !errors.As(err, &exit)) {
		return nil, fmt.Errorf("update the package lists: %w", err)
	}
	if err == nil {
		return nil, nil // whatever apt advises, it has read all of them
	}
	if problems = sourceProblems(res.Stderr, repos); len(problems) == 0 {
		problems = []Problem{{Message: shorten(err.Error())}}
	}
	return problems, nil
}

// sourceProblems finds the sources that apt has failed to read, each once.
func sourceProblems(stderr string, repos []Repo) []Problem {
	var problems []Problem
	var general []string
	for line := range strings.Lines(stderr) {
		message, ok := strings.CutPrefix(strings.TrimSpace(line), "E: ")
		if !ok || strings.HasPrefix(message, "Some index files failed to download") { // the lines before it say which
			continue
		}
		m := urlHost.FindStringSubmatch(message)
		if m == nil {
			general = append(general, message)
			continue
		}
		source := m[1]
		for _, repo := range repos {
			if repo.Host() == hostOnly(m[1]) {
				source = repo.Name
			}
		}
		if !slices.ContainsFunc(problems, func(p Problem) bool { return p.Source == source }) {
			problems = append(problems, Problem{source, shorten(message)})
		}
	}
	if len(problems) == 0 && len(general) > 0 {
		problems = append(problems, Problem{Message: shorten(strings.Join(general, "\n"))})
	}
	return problems
}

func hostOnly(host string) string {
	name, _, _ := strings.Cut(host, ":")
	return name
}

func shorten(message string) string {
	message = strings.ToValidUTF8(message, "")
	if len(message) > maxProblem {
		message = strings.ToValidUTF8(message[:maxProblem], "") + "..."
	}
	return message
}

// MoreNeededError means that apt would have to update packages that nobody has chosen. Nothing was
// installed then.
type MoreNeededError struct{ Updates []Update }

func (e *MoreNeededError) Error() string {
	var names []string
	for _, u := range e.Updates {
		names = append(names, u.Name+" "+u.To)
	}
	return "apt would also have to install " + strings.Join(names, ", ")
}

// planOf asks apt what an installation with these arguments would do.
func planOf(ctx context.Context, r sysrun.Runner, args []string) (updates []Update, labels []string, err error) {
	if len(args) == 0 || !slices.Contains(args, "--no-remove") {
		return nil, nil, errors.New("this could remove packages")
	}
	res, err := simulate(ctx, r, args...)
	if err != nil {
		lines := &progressLines{p: func(string) {}}
		_, _ = lines.Write([]byte(res.Stdout)) // which never fails
		return nil, nil, fmt.Errorf("ask apt what it would install: %w", lines.explain(withStderr(err)))
	}
	plan, labels := parseUpgrade(res.Stdout)
	return plan.Updates, labels, nil
}

// onlyThese returns a MoreNeededError if a plan has something that is not listed with this version.
// What is there already in the same version may be installed again.
func onlyThese(plan, listed []Update) error {
	more := slices.DeleteFunc(slices.Clone(plan), func(u Update) bool {
		return u.From == u.To || slices.ContainsFunc(listed, func(l Update) bool { return l.Name == u.Name && l.To == u.To })
	})
	if len(more) > 0 {
		return &MoreNeededError{more}
	}
	return nil
}

// Upgrade installs exactly these updates, and what they newly need. If apt would also have to
// install something that is not in listed, it returns a MoreNeededError. It keeps changed
// configuration files, never removes a package, and leaves alone which packages apt takes for
// installed by hand. It repairs and protects dpkg like Install, and waits up
// to half an hour for other package operations. p may be nil.
//
// remember is called with the packages that apt has installed for others before that changes. If
// this program is ended before it has put that right, MarkAutomatic does it later.
//
// An error tells which updates are not installed. Nothing else may be the reason why a caller
// takes them for installed.
func Upgrade(ctx context.Context, r Runner, p rpc.Progress, updates, listed []Update, remember func(automatic []string) error) error {
	w := newWaiter(p)
	w.retries = 3 * lockRetries // unattended-upgrades can have a lot to do
	var named, install []string
	for _, u := range updates {
		if !upgradeName.MatchString(u.Name) || !packageVersion.MatchString(u.To) {
			return fmt.Errorf("%q in version %q is no update", u.Name, u.To)
		}
		if u.From != "" { // what others need comes by itself
			named = append(named, u.Name)
			install = append(install, u.Name+"="+u.To)
		}
	}
	if len(install) == 0 {
		return nil
	}
	lines := &progressLines{p: w.p}
	args := func(extra ...string) []string {
		args := append([]string{"install", "-y", "--only-upgrade",
			"-o", "APT::Cmd::Pattern-Only=true",
			"-o", "Dpkg::Options::=--force-confdef",
			"-o", "Dpkg::Options::=--force-confold",
		}, extra...)
		return append(append(args, "--"), install...)
	}
	w.p("Downloading packages")
	if err := w.repairing(ctx, ctx, r, lines, args("--download-only")); err != nil {
		if len(lines.removals) > 0 {
			return lines.explain(err)
		}
		return fmt.Errorf("download the updates: %w", err)
	}
	plan, _, err := planOf(ctx, r, args("--no-remove"))
	if err != nil {
		return err
	}
	if err := onlyThese(plan, listed); err != nil {
		return err
	}
	// To name a package makes it one that was installed by hand, which would then stay for ever.
	res, err := r.Run(ctx, sysrun.Cmd{Path: aptMark, Args: append([]string{"showauto", "--"}, named...)})
	if err != nil {
		return fmt.Errorf("ask apt which packages were installed for others: %w", withStderr(err))
	}
	automatic := strings.Fields(res.Stdout)
	if err := remember(automatic); err != nil {
		return err
	}
	failed := w.guarded(allowance{Updates: listed}, args(), func(args []string) error { return w.repairing(ctx, context.WithoutCancel(ctx), r, lines, args) })
	done := context.WithoutCancel(ctx)
	marked := MarkAutomatic(done, r, automatic)
	if _, ok := errors.AsType[*MoreNeededError](failed); ok {
		return errors.Join(failed, marked)
	}
	left, err := notUpgraded(done, r, updates)
	switch {
	case err != nil:
		return errors.Join(failed, err, marked)
	case len(left) > 0:
		return errors.Join(fmt.Errorf("not installed: %s", strings.Join(left, ", ")), failed, marked)
	case failed != nil:
		return fmt.Errorf("all updates are installed, but apt has reported an error: %w", errors.Join(failed, marked))
	}
	return marked
}

// MarkAutomatic tells apt that packages were installed for others.
func MarkAutomatic(ctx context.Context, r sysrun.Runner, names []string) error {
	for _, name := range names {
		if !upgradeName.MatchString(name) {
			return fmt.Errorf("%q is not a package name", name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	w := newWaiter(nil)
	_, err := w.run(ctx, ctx, r, sysrun.Cmd{Path: aptMark, Args: append([]string{"auto", "--"}, names...)})
	if err != nil {
		return fmt.Errorf("tell apt which packages were installed for others: %w", err)
	}
	return nil
}

// notUpgraded returns those of the updates that dpkg does not have completely, or still has in
// the version from before.
func notUpgraded(ctx context.Context, r sysrun.Runner, updates []Update) ([]string, error) {
	names := make([]string, len(updates))
	for i, u := range updates {
		names[i] = u.Name
	}
	res, err := r.Run(ctx, sysrun.Cmd{
		Path: dpkgQuery,
		Args: append([]string{"-W", "-f=${Package} ${Architecture} ${db:Status-Status} ${Version}\n", "--"}, names...),
	})
	var exit *sysrun.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.Code == 1) { // 1: it does not know some of them
		return nil, fmt.Errorf("query installed packages: %w", withStderr(err))
	}
	has := map[string]string{}
	for line := range strings.Lines(res.Stdout) {
		if f := strings.Fields(line); len(f) == 4 && f[2] == "installed" {
			has[f[0]], has[f[0]+":"+f[1]] = f[3], f[3]
		}
	}
	var left []string
	for _, u := range updates {
		if version := has[u.Name]; version == "" || version == u.From {
			left = append(left, u.Name)
		}
	}
	return left, nil
}

// Unfinished returns the packages that dpkg has only partly.
func Unfinished(ctx context.Context, r sysrun.Runner) ([]string, error) {
	states, err := States(ctx, r)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(states, func(_, state string) bool { return !Broken(state) })
	return slices.Sorted(maps.Keys(states)), nil
}
