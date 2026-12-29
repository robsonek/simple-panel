package apt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Candidate is a package as apt would install it.
type Candidate struct {
	Version string
	File    string // where it is in its repository
}

// Upstream is the version without what Debian adds to it, or "".
func (c Candidate) Upstream() string { return upstream(c.Version) }

// FromSury reports whether it is a package of packages.sury.org, which says so in each version. Debian has one of the same name, of
// which that repository has no file.
func (c Candidate) FromSury() bool { return strings.Contains(c.Version, "+debsuryorg") }

// Candidates returns those of these packages that apt knows, by name.
func Candidates(ctx context.Context, r sysrun.Runner, pkgs ...string) (map[string]Candidate, error) {
	if err := checkPackageNames(pkgs); err != nil {
		return nil, err
	}
	res, err := r.Run(ctx, sysrun.Cmd{Path: aptCache, Args: append([]string{"show", "--no-all-versions", "--"}, pkgs...)})
	if err != nil {
		return nil, fmt.Errorf("ask apt about packages: %w", withStderr(err))
	}
	found := map[string]Candidate{}
	for record := range strings.SplitSeq(res.Stdout, "\n\n") {
		fields := map[string]string{}
		for line := range strings.Lines(record) {
			if name, value, ok := strings.Cut(line, ": "); ok && line[0] != ' ' { // others go on with a field
				fields[name] = strings.TrimSpace(value)
			}
		}
		if c := (Candidate{fields["Version"], fields["Filename"]}); c.Upstream() != "" && c.File != "" {
			found[fields["Package"]] = c
		}
	}
	return found, nil
}

// A package is an archive of ar: its name and then the header of the first file, which has the time of the build. That is the time
// of the first entry of the changelog, which a package has once it is installed.
const (
	arMagic  = "!<arch>\ndebian-binary   "
	arHeader = 68
)

// fetchStart returns no more than the first bytes of a file. Replaced by tests.
var fetchStart = func(ctx context.Context, url string) ([]byte, error) {
	return downloadStart(ctx, &http.Client{CheckRedirect: httpsOnly}, url, arHeader)
}

// Built asks the repository when a package was built. Nobody has signed the answer, so it is only good for people to read.
func (r Repo) Built(ctx context.Context, c Candidate) (time.Time, error) {
	address, err := url.JoinPath(r.URI, c.File)
	if err != nil || !strings.HasPrefix(address, r.URI) {
		return time.Time{}, errors.Join(err, fmt.Errorf("%s has no file %q", r.URI, c.File))
	}
	start, err := fetchStart(ctx, address)
	if err != nil {
		return time.Time{}, err
	}
	rest, ok := strings.CutPrefix(string(start), arMagic)
	if !ok || len(rest) < 12 {
		return time.Time{}, fmt.Errorf("%s is no package", address)
	}
	seconds, err := strconv.ParseInt(strings.TrimSpace(rest[:12]), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s does not say when it was built: %w", address, err)
	}
	return time.Unix(seconds, 0).UTC(), nil
}
