package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// agent runs the root agent until SIGTERM, SIGINT or the end of ctx.
func agent(ctx context.Context, args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("simple-panel agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	socket := flags.String("socket", api.SocketPath, "listen on the Unix socket `path`")
	userName := flags.String("user", api.PanelUser, "answer only processes of the user `name`")
	if err := flags.Parse(args); err != nil {
		return 2 // Parse has printed the reason
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := runAgent(ctx, *socket, *userName, slog.New(slog.NewTextHandler(stderr, nil))); err != nil {
		fmt.Fprintf(stderr, "simple-panel agent: %v\n", err)
		return 1
	}
	return 0
}

func runAgent(ctx context.Context, socket, userName string, log *slog.Logger) error {
	uid, gid, err := lookupUser(userName)
	if err != nil {
		return err
	}
	if uid == 0 {
		return fmt.Errorf("the user %s is root, which the agent never answers", userName)
	}
	ln, err := listenAgent(socket, gid)
	if err != nil {
		return err
	}
	server := rpc.NewServer(uint32(uid), log)
	log.Info("listening", "socket", socket, "user", userName)
	err = server.Serve(ctx, ln)
	log.Info("stopped")
	return err
}

func lookupUser(name string) (uid, gid int, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	if uid, err = strconv.Atoi(u.Uid); err != nil {
		return 0, 0, err
	}
	gid, err = strconv.Atoi(u.Gid)
	return uid, gid, err
}

// listenAgent creates the agent's socket, which the group gid may connect to.
// It creates the directory if needed and replaces a socket that a dead agent
// left behind. Nobody else may be able to change anything on the way there.
func listenAgent(path string, gid int) (net.Listener, error) {
	dir, err := makeTrustedDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if err := checkSocketDir(dir); err != nil {
		return nil, err
	}
	path = filepath.Join(dir, filepath.Base(path))
	unlock, err := lockSocket(path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	// The mode is 0600 from the start and is only widened for the right group.
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	err = os.Lchown(path, -1, gid)
	if err == nil {
		err = os.Chmod(path, 0o660)
	}
	if err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// makeTrustedDir creates dir if it is missing and returns its path without links.
// It refuses a directory that somebody else could replace, even through one far
// above it: they could put a link in place of the socket while its group and mode
// are changed, or their own socket later.
func makeTrustedDir(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	present, missing := dir, []string(nil)
	for {
		if _, err := os.Lstat(present); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		missing = append(missing, filepath.Base(present))
		present = filepath.Dir(present)
	}
	// Nothing is created before it is known where that would be. Links are resolved
	// once, and what counts is where they lead.
	if present, err = filepath.EvalSymlinks(present); err != nil {
		return "", err
	}
	if err := checkTrusted(present); err != nil {
		return "", err
	}
	for _, name := range slices.Backward(missing) {
		present = filepath.Join(present, name)
		if err := os.Mkdir(present, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return present, checkTrusted(present)
}

// checkTrusted makes sure that only root and the user of the agent can replace dir
// or a directory above it. dir is absolute and has no links in it.
func checkTrusted(dir string) error {
	// From the top: a directory cannot be replaced once those above it are fine.
	var dirs []string
	for d := dir; ; d = filepath.Dir(d) {
		dirs = append(dirs, d)
		if d == filepath.Dir(d) {
			break
		}
	}
	for _, d := range slices.Backward(dirs) {
		info, err := os.Lstat(d)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		// In a directory such as /tmp, only the owner can replace what is in it.
		writable := info.Mode()&0o022 != 0 && info.Mode()&fs.ModeSticky == 0
		if !ok || !info.IsDir() || writable || st.Uid != 0 && int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("%s cannot be trusted: %s must be a directory that is owned by root or the user of the agent and writable by nobody else", dir, d)
		}
	}
	return nil
}

// checkSocketDir makes sure that nobody else can create or remove a socket in dir.
func checkSocketDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || info.Mode()&0o022 != 0 {
		return fmt.Errorf("%s must be owned by the user of the agent and writable by nobody else", dir)
	}
	return nil
}

// lockSocket waits until no other agent is about to replace the socket at path.
// Otherwise two of them could find the same dead socket, and the slower one would
// remove the new socket of the other. The lock file stays: whoever waits for the
// lock has it open already.
func lockSocket(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return func() { f.Close() }, nil
}

// removeStaleSocket removes the socket at path if nobody listens on it. It is
// an error if anything else is there.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%s exists and is not a socket", path)
	}
	conn, err := net.Dial("unix", path)
	if err == nil {
		conn.Close()
		return fmt.Errorf("another process is listening on %s", path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("cannot tell whether %s is in use: %w", path, err)
	}
	return os.Remove(path)
}
