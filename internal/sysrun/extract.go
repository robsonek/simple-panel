package sysrun

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"
)

// Extract fills the site directory, which must be new and empty, with the files of a
// tar archive. It takes as long as in needs, and fails if in does.
func (s SiteFS) Extract(ctx context.Context, in io.Reader) error {
	return s.run(ctx, "extract", ".", Cmd{Stdin: in})
}

// ExtractTar writes directories, regular files and symbolic links of an archive into
// dir and gives them their modes and times. Everything belongs to the calling process,
// whatever the archive says. There are no other kinds of files in the directory of a
// site that would be worth keeping.
//
// Nothing is written outside of dir, whatever links and names the archive has, and
// nothing is overwritten. A link itself may lead anywhere, as it did before.
func ExtractTar(dir *os.Root, in io.Reader) error {
	archive := tar.NewReader(in)
	// A directory gets its mode and time last: it may be read-only, and every file in
	// it changes its time.
	type directory struct {
		name string
		mode fs.FileMode
		time time.Time
	}
	var directories []directory
	for {
		h, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if name == "." {
			continue // it exists, and its owner has set it up
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("%q is not a path within the directory", h.Name)
		}
		if parent := path.Dir(name); parent != "." {
			// An archive has them first, but does not have to.
			if err := dir.MkdirAll(parent, 0o755); err != nil {
				return err
			}
		}
		mode := fs.FileMode(h.Mode).Perm()
		switch h.Typeflag {
		case tar.TypeDir:
			if err := dir.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			directories = append(directories, directory{name, mode | h.FileInfo().Mode()&fs.ModeSetgid, h.ModTime})
		case tar.TypeSymlink:
			if err := dir.Symlink(h.Linkname, name); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := extractFile(dir, name, mode, h.ModTime, archive); err != nil {
				return err
			}
		}
	}
	// What follows the archive must be read too, or whoever writes it fails.
	if _, err := io.Copy(io.Discard, in); err != nil {
		return err
	}
	for _, d := range slices.Backward(directories) {
		if err := dir.Chtimes(d.name, d.time, d.time); err != nil {
			return err
		}
		if err := dir.Chmod(d.name, d.mode); err != nil {
			return err
		}
	}
	return nil
}

func extractFile(dir *os.Root, name string, mode fs.FileMode, modified time.Time, content io.Reader) error {
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, content); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return dir.Chtimes(name, modified, modified)
}
