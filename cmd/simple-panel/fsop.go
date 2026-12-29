package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

const fsopUsage = `usage: simple-panel fsop mkdir-all  DIR PATH MODE
       simple-panel fsop write-file DIR PATH MODE SIZE  (content on stdin)
       simple-panel fsop read-tail  DIR PATH LIMIT      (content on stdout)
       simple-panel fsop read-tails DIR PATH LIMIT NAME...  (files in PATH; each as its size, "-" if there is none or "?" if it cannot be read, a newline and the content)
       simple-panel fsop remove     DIR PATH
       simple-panel fsop is-empty   DIR PATH            ("yes" or "no" on stdout)
       simple-panel fsop extract    DIR .               (tar archive on stdin)
       simple-panel fsop usage      DIR . SECONDS NAME...   (what the directories NAME need, see countUsage)`

// fsop is the child process behind sysrun.SiteFS. It performs one operation on
// PATH inside the site directory DIR and never leaves DIR, whatever symbolic
// links it meets. It must already run as the site user, whose ID is uid.
//
// Error messages never contain file content.
func fsop(uid int, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if uid == 0 {
		fmt.Fprintln(stderr, "fsop: refusing to run as root")
		return 1
	}
	op, ok := parseFsop(args)
	if !ok {
		fmt.Fprintln(stderr, fsopUsage)
		return 2
	}
	syscall.Umask(0) // the requested modes are exact

	// The trailing "/." makes opening anything but a directory fail; without it
	// opening a FIFO would block. The same goes for Root.OpenRoot below.
	root, err := os.OpenRoot(op.dir + "/.")
	if err == nil {
		defer root.Close()
		err = op.run(root, stdin, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "fsop: %v\n", err)
		if op.name == "read-tail" && errors.Is(err, fs.ErrNotExist) {
			return sysrun.NoSuchFile
		}
		return 1
	}
	return 0
}

type fsopArgs struct {
	name, dir, path string
	mode            fs.FileMode
	size            int64    // SIZE, LIMIT or SECONDS
	names           []string // NAME...
}

func parseFsop(args []string) (op fsopArgs, ok bool) {
	if len(args) < 3 || !filepath.IsAbs(args[1]) || !filepath.IsLocal(args[2]) {
		return op, false
	}
	op = fsopArgs{name: args[0], dir: args[1], path: filepath.Clean(args[2])}
	var mode, size string
	switch rest := args[3:]; {
	case op.name == "mkdir-all" && len(rest) == 1:
		mode, size = rest[0], "0"
	case op.name == "write-file" && len(rest) == 2:
		mode, size = rest[0], rest[1]
	case op.name == "read-tail" && len(rest) == 1:
		mode, size = "0", rest[0]
	case op.name == "read-tails" && len(rest) > 1 && !slices.ContainsFunc(rest[1:], func(name string) bool { return name != filepath.Base(name) || !filepath.IsLocal(name) }):
		mode, size, op.names = "0", rest[0], rest[1:]
	case op.name == "usage" && op.path == "." && len(rest) > 1 && !slices.ContainsFunc(rest[1:], func(name string) bool { return name != filepath.Base(name) || !filepath.IsLocal(name) }):
		mode, size, op.names = "0", rest[0], rest[1:]
	case (op.name == "remove" || op.name == "is-empty") && len(rest) == 0, op.name == "extract" && len(rest) == 0 && op.path == ".":
		mode, size = "0", "0"
	default:
		return op, false
	}
	m, err := strconv.ParseUint(mode, 8, 32)
	if err != nil || m > 0o777 {
		return op, false
	}
	op.mode = fs.FileMode(m)
	op.size, err = strconv.ParseInt(size, 10, 64)
	return op, err == nil && op.size >= 0
}

func (op fsopArgs) run(root *os.Root, stdin io.Reader, stdout io.Writer) error {
	if op.name == "mkdir-all" {
		return root.MkdirAll(op.path, op.mode)
	}
	if op.name == "extract" {
		return sysrun.ExtractTar(root, stdin)
	}
	if op.name == "is-empty" {
		return isEmpty(root, op.path, stdout)
	}
	if op.name == "usage" {
		return countUsage(root, op.names, time.Duration(min(op.size, maxUsageSeconds))*time.Second, stdout)
	}
	if op.name == "read-tails" {
		return readTails(root, op.path, op.names, op.size, stdout)
	}

	// Holding on to the parent keeps the steps of an operation in one directory
	// even if its path is changed meanwhile.
	parent, err := root.OpenRoot(filepath.Dir(op.path) + "/.")
	if op.name == "remove" && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(op.path)
	if op.name == "remove" {
		if err = parent.Remove(name); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else if op.name == "write-file" {
		err = writeFile(parent, name, op.mode, op.size, stdin)
	} else {
		err = readTail(parent, name, op.size, stdout)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", op.path, err)
	}
	return nil
}

// mostHidden is how many hidden files isEmpty looks at. A site could have so many that the answer
// takes too long.
const mostHidden = 1000

// isEmpty says whether a directory is missing or has nothing but some hidden files, such as those
// of the panel and of SSH.
func isEmpty(root *os.Root, path string, stdout io.Writer) error {
	dir, err := root.Open(path + "/.")
	if errors.Is(err, fs.ErrNotExist) {
		_, err = fmt.Fprintln(stdout, "yes")
		return err
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	for seen := 0; ; {
		names, err := dir.Readdirnames(100)
		seen += len(names)
		if seen > mostHidden || slices.ContainsFunc(names, func(name string) bool { return !strings.HasPrefix(name, ".") }) {
			_, err = fmt.Fprintln(stdout, "no")
			return err
		}
		if errors.Is(err, io.EOF) {
			_, err = fmt.Fprintln(stdout, "yes")
			return err
		}
		if err != nil {
			return err
		}
	}
}

func writeFile(dir *os.Root, name string, mode fs.FileMode, size int64, stdin io.Reader) error {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("content size is %d bytes, expected %d", len(data), size)
	}
	return sysrun.WriteIn(dir, name, data, mode, -1, -1)
}

// readTails is readTail for files of a directory. Each has a line with its size before it, or with
// "-" if there is no such file and "?" if it cannot be read.
func readTails(root *os.Root, path string, names []string, limit int64, stdout io.Writer) error {
	dir, err := root.OpenRoot(path + "/.")
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if !missing {
		defer dir.Close()
	}
	for _, name := range names {
		var content bytes.Buffer
		line := "-"
		if !missing {
			switch err := readTail(dir, name, limit, &content); {
			case err == nil:
				line = strconv.Itoa(content.Len())
			case errors.Is(err, fs.ErrNotExist):
			default:
				line = "?"
				content.Reset()
			}
		}
		if _, err := fmt.Fprintf(stdout, "%s\n%s", line, content.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

func readTail(dir *os.Root, name string, limit int64, stdout io.Writer) error {
	f, err := sysrun.OpenRegular(dir, name)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// The file may grow while it is read, so the limit is applied here as well.
	start := max(0, info.Size()-limit)
	_, err = io.Copy(stdout, io.NewSectionReader(f, start, limit))
	return err
}
