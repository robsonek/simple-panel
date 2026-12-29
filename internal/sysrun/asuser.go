package sysrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// During an upgrade the old agent may start the fsop of the new program, so
	// the arguments of fsop must stay compatible between neighbouring versions.
	fsopProgram = "/usr/bin/simple-panel"

	// fsopTimeout bounds one operation. The site user can stop the child with a
	// signal, and that must not block the agent for good.
	fsopTimeout = time.Minute

	// maxReason is how much of the child's stderr an error repeats.
	maxReason = 300
)

// SiteFS accesses the files of one site. It is the only way into a site
// directory: the site user can swap any path in there for a symbolic link, a
// FIFO or another directory at any time, so root must not open anything in it.
// Every operation runs "simple-panel fsop" with the site's UID and GID and no
// other groups, and that child cannot leave the site directory either.
//
// Paths are relative to the site directory. The child belongs to the site user,
// so whatever it returns is untrusted.
type SiteFS struct {
	runner Runner
	base   string
	cred   Cred
}

// NewSiteFS returns a SiteFS for the site directory base, an absolute path
// whose parent directory only root can change.
func NewSiteFS(r Runner, base string, cred Cred) (SiteFS, error) {
	if !filepath.IsAbs(base) || filepath.Clean(base) != base || base == "/" {
		return SiteFS{}, fmt.Errorf("site directory %q is not a clean absolute path", base)
	}
	if err := cred.validate(); err != nil {
		return SiteFS{}, fmt.Errorf("site directory %s: %w", base, err)
	}
	return SiteFS{runner: r, base: base, cred: cred}, nil
}

// MkdirAll creates a directory and its missing parents, all with exactly the
// given mode. Directories that exist already keep theirs.
func (s SiteFS) MkdirAll(ctx context.Context, rel string, mode fs.FileMode) error {
	if err := checkMode(mode); err != nil {
		return fmt.Errorf("mkdir-all %q in %s: %w", rel, s.base, err)
	}
	return s.fsop(ctx, "mkdir-all", rel, Cmd{Args: []string{formatMode(mode)}})
}

// WriteFile atomically creates or replaces a regular file with exactly the
// given mode. The directory must exist.
func (s SiteFS) WriteFile(ctx context.Context, rel string, data []byte, mode fs.FileMode) error {
	if err := checkMode(mode); err != nil {
		return fmt.Errorf("write-file %q in %s: %w", rel, s.base, err)
	}
	// With the size the child can tell the end of the content from the end of
	// the agent, and does not put half a file in place.
	return s.fsop(ctx, "write-file", rel, Cmd{
		Args:  []string{formatMode(mode), strconv.Itoa(len(data))},
		Stdin: bytes.NewReader(data),
	})
}

// Remove deletes a file, a link or an empty directory. It is not an error if
// there is nothing.
func (s SiteFS) Remove(ctx context.Context, rel string) error {
	return s.fsop(ctx, "remove", rel, Cmd{})
}

// NoSuchFile is the exit status of a child that was to read a file which is not there. It tells that from a file that the
// site has made unreadable.
const NoSuchFile = 3

// ReadTail returns the last maxBytes bytes of a regular file, or all of it if
// it is shorter. The error is an fs.ErrNotExist if there is no such file, and only then.
func (s SiteFS) ReadTail(ctx context.Context, rel string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("read-tail %q in %s: negative limit", rel, s.base)
	}
	out := &headBuffer{limit: maxBytes}
	err := s.fsop(ctx, "read-tail", rel, Cmd{
		Args:   []string{strconv.FormatInt(maxBytes, 10)},
		Stdout: out,
	})
	if err != nil {
		return nil, err
	}
	if out.truncated {
		return nil, fmt.Errorf("read-tail %q in %s: child returned more than %d bytes", rel, s.base, maxBytes)
	}
	return out.buf.Bytes(), nil
}

// ReadTails is ReadTail for several files of a directory, with one child for all of them. What
// cannot be read is nil in the result, and so is everything if there is no such directory. unread
// tells those that are there from those that are not.
func (s SiteFS) ReadTails(ctx context.Context, dir string, names []string, maxBytes int64) (contents [][]byte, unread []bool, err error) {
	if maxBytes < 0 {
		return nil, nil, fmt.Errorf("read-tails %q in %s: negative limit", dir, s.base)
	}
	const frame = 20 // is more than the line before the content takes
	out := &headBuffer{limit: int64(len(names)) * (maxBytes + frame)}
	err = s.fsop(ctx, "read-tails", dir, Cmd{
		Args:   append([]string{strconv.FormatInt(maxBytes, 10)}, names...),
		Stdout: out,
	})
	if err != nil {
		return nil, nil, err
	}
	odd := fmt.Errorf("read-tails %q in %s: the answer of the child makes no sense", dir, s.base)
	contents, unread = make([][]byte, len(names)), make([]bool, len(names))
	rest := out.buf.Bytes()
	for i := range names {
		line, after, ok := bytes.Cut(rest, []byte("\n"))
		if !ok {
			return nil, nil, odd
		}
		rest = after
		if string(line) == "-" || string(line) == "?" {
			unread[i] = string(line) == "?"
			continue
		}
		size, err := strconv.ParseInt(string(line), 10, 64)
		if err != nil || size < 0 || size > maxBytes || size > int64(len(rest)) {
			return nil, nil, odd
		}
		contents[i], rest = rest[:size:size], rest[size:]
	}
	if len(rest) > 0 || out.truncated {
		return nil, nil, odd
	}
	return contents, unread, nil
}

// Empty reports whether a directory is missing or has nothing but hidden files.
func (s SiteFS) Empty(ctx context.Context, rel string) (bool, error) {
	out := &headBuffer{limit: 10}
	if err := s.fsop(ctx, "is-empty", rel, Cmd{Stdout: out}); err != nil {
		return false, err
	}
	switch out.buf.String() {
	case "yes\n":
		return true, nil
	case "no\n":
		return false, nil
	}
	return false, fmt.Errorf("is-empty %q in %s: the child gave no answer", rel, s.base)
}

// fsop completes c, whose Args are those of the operation, and runs it.
func (s SiteFS) fsop(ctx context.Context, op, rel string, c Cmd) error {
	// The child checks this too; here it only gives a better error.
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%s in %s: path %q is not inside the site directory", op, s.base, rel)
	}
	ctx, cancel := context.WithTimeout(ctx, fsopTimeout)
	defer cancel()
	return s.run(ctx, op, rel, c)
}

// run is fsop without its limit.
func (s SiteFS) run(ctx context.Context, op, rel string, c Cmd) error {
	c.Path = fsopProgram
	c.Args = append([]string{"fsop", op, s.base, rel}, c.Args...)
	c.As = &s.cred
	_, err := s.runner.Run(ctx, c)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("%s %q in %s: %w", op, rel, s.base, err)
	var exit *ExitError
	if op == "read-tail" && errors.As(err, &exit) && exit.Code == NoSuchFile {
		err = fmt.Errorf("%w: %w", err, fs.ErrNotExist)
	}
	if errors.As(err, &exit) && exit.Stderr != "" {
		// fsop never repeats file content, so its reason is safe to show, but
		// only quoted, because the site user may have written it.
		reason := strings.TrimSpace(exit.Stderr)
		reason = reason[:min(len(reason), maxReason)]
		err = fmt.Errorf("%w: %q", err, reason)
	}
	return err
}

func formatMode(mode fs.FileMode) string { return fmt.Sprintf("%04o", uint32(mode)) }
