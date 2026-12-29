package agent

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/mail"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
)

// The page PHP says from which day the package of each version is: one that PHP itself no longer supports can still be new.

// phpBuildsLimit is how long the repository may take to answer about all versions.
const phpBuildsLimit = 20 * time.Second

// commonPackage is that which all others of a version need.
func commonPackage(v ident.PHPVersion) string { return "php" + v.String() + "-common" }

// phpBuild is what the repository of PHP has of a version.
type phpBuild struct {
	Version string    // of Debian
	Built   time.Time // zero if that is not known
}

// noteBuilds remembers what of PHP apt would install, and since when that is there. It belongs to the look for updates, so that no
// page and no installation waits for the repository. Each package is only asked about once. What cannot be found out is no trouble
// of anybody.
func (a *Agent) noteBuilds(ctx context.Context) {
	if err := a.findBuilds(ctx); err != nil {
		slog.Info("it is not known when all packages of PHP were built", "error", err)
	}
}

func (a *Agent) findBuilds(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, phpBuildsLimit)
	defer cancel()
	record, err := a.loadUpdates()
	if err != nil {
		return err
	}
	var names []string
	for _, v := range ident.PHPVersions() {
		names = append(names, commonPackage(v))
	}
	found, err := a.packages.found(ctx, a.run, names...)
	if err != nil {
		return err
	}
	// Somebody who has left the repository, or has another one in its place, does not want it to be asked.
	altered, err := a.packages.altered(apt.Sury)
	if err != nil {
		return err
	}
	builds, failed := map[string]phpBuild{}, []error(nil)
	for _, v := range ident.PHPVersions() {
		c, ok := found[commonPackage(v)]
		if !ok {
			continue
		}
		build := record.PHP[v.String()]
		if build.Version != c.Version {
			build = phpBuild{Version: c.Version}
		}
		if build.Built.IsZero() && altered == "" && c.FromSury() {
			if build.Built, err = a.packages.built(ctx, c); err != nil {
				failed = append(failed, err)
			}
		}
		builds[v.String()] = build
	}
	return errors.Join(append(failed, a.changeUpdates(func(record *updatesRecord) { record.PHP = builds }))...)
}

// phpPackages says what is known about the package of each version: of one that is installed that of the server, and of another one
// what apt would install.
func (a *Agent) phpPackages(ctx context.Context, installed []ident.PHPVersion) map[string]api.PHPPackage {
	packages := map[string]api.PHPPackage{}
	record, err := a.loadUpdates()
	if err != nil {
		slog.Warn("cannot find out which packages of PHP there are", "error", err)
	}
	versions, err := apt.UpstreamVersions(ctx, a.run, "php[0-9].[0-9]-common")
	if err != nil {
		slog.Warn("cannot find out which packages of PHP are installed", "error", err)
	}
	for _, v := range ident.PHPVersions() {
		var p api.PHPPackage
		if build, name := record.PHP[v.String()], commonPackage(v); !slices.Contains(installed, v) {
			p = api.PHPPackage{Version: apt.Candidate{Version: build.Version}.Upstream(), Built: build.Built}
		} else if p.Version = versions[name]; p.Version != "" {
			if p.Built, err = a.lastEntry(name); err != nil {
				slog.Info("it is not known when a package was built", "package", name, "error", err)
			}
		}
		if p.Built.After(a.now()) {
			p.Built = time.Time{}
		}
		if p.Version != "" {
			packages[v.String()] = p
		}
	}
	return packages
}

// lastEntry returns the time of the newest entry of the changelog of an installed package. Somebody can have told dpkg to leave
// such files out.
func (a *Agent) lastEntry(name string) (time.Time, error) {
	f, err := os.Open(a.at("/usr/share/doc/" + name + "/changelog.Debian.gz"))
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	} else if err != nil {
		return time.Time{}, err
	}
	defer f.Close()
	text, err := gzip.NewReader(f)
	if err != nil {
		return time.Time{}, err
	}
	lines := bufio.NewScanner(io.LimitReader(text, 1<<20))
	for lines.Scan() {
		if signed, ok := strings.CutPrefix(lines.Text(), " -- "); ok { // NAME <ADDRESS>  DATE
			_, date, _ := strings.Cut(signed, ">  ")
			at, err := mail.ParseDate(date)
			return at.UTC(), err
		}
	}
	return time.Time{}, errors.Join(lines.Err(), fmt.Errorf("the changelog of %s has no entry", name))
}
