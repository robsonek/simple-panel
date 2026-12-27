package agent

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// spokenNames are abstract names at which nobody listens on a server, but to which root tells something nevertheless. A
// site could listen there. systemd tells Plymouth, the picture at the start of a desktop, the name of each unit that
// it starts, and with it which sites there are, what programs they have and when they start.
//
// So the name is taken before a site can take it: with a socket that is bound and never listens. Whoever connects gets
// "Connection refused", just as if the name were free, and there is nothing that somebody would have to read.
var spokenNames = []string{"/org/freedesktop/plymouthd"}

const listensToSystemd = "systemd tells somebody the name of each unit that it starts, and so which sites there are and what they run"

// heldNames are the sockets of this process with one of these names. At the start of the server, "simple-panel guard"
// takes them and leaves them to systemd, see HandOver. The agent only takes what is free, for a server without that unit.
var heldNames = struct {
	sync.Mutex
	files map[string]*os.File
}{files: map[string]*os.File{}}

// holdNames takes all names that are free, and says who else has one.
func holdNames() error {
	heldNames.Lock()
	defer heldNames.Unlock()
	var errs []error
	for _, name := range spokenNames {
		if heldNames.files[name] != nil {
			continue
		}
		file, err := takeName(name)
		if errors.Is(err, unix.EADDRINUSE) {
			err = checkHolder(name)
		} else if err == nil {
			heldNames.files[name] = file
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("@%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func takeName(name string) (*os.File, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: "@" + name}); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// checkHolder returns nil if a process of root has the name: systemd, which got it from us, or Plymouth itself.
func checkHolder(name string) error {
	table, err := os.ReadFile("/proc/net/unix")
	if err != nil {
		return err
	}
	inodes := map[string]bool{}
	for line := range strings.Lines(string(table)) {
		// Num RefCount Protocol Flags Type St Inode Path
		if fields := strings.Fields(line); len(fields) == 8 && fields[4] == "0001" && fields[7] == "@"+name {
			inodes["socket:["+fields[6]+"]"] = true
		}
	}
	processes, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		return err
	}
	for _, process := range processes { // systemd is the first one
		files, err := os.ReadDir(process + "/fd")
		if err != nil {
			continue // it has ended
		}
		for _, f := range files {
			if to, err := os.Readlink(process + "/fd/" + f.Name()); err != nil || !inodes[to] {
				continue
			}
			info, err := os.Stat(process)
			if err != nil {
				return err
			}
			uid := info.Sys().(*syscall.Stat_t).Uid
			if uid == 0 {
				return nil
			}
			who := strconv.Itoa(int(uid))
			if u, err := user.LookupId(who); err == nil {
				who = u.Username
			}
			return fmt.Errorf("a program of the user %s has this name (process %s)", who, filepath.Base(process))
		}
	}
	return errors.New("somebody has this name, and it is not known who")
}

// HandOver leaves the names to systemd, which keeps them for as long as its unit is active, although this process ends.
// Without that, a process would have to run all the time only to have them.
func HandOver() error {
	address := os.Getenv("NOTIFY_SOCKET")
	if address == "" {
		return errors.New("this is only for simple-panel-guard.service")
	}
	heldNames.Lock()
	defer heldNames.Unlock()
	if len(heldNames.files) == 0 {
		return nil
	}
	if strings.HasPrefix(address, "@") {
		return fmt.Errorf("systemd listens at %s, which is not expected", address)
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	tell := func(what string, files ...int) error {
		return unix.Sendmsg(fd, []byte(what), unix.UnixRights(files...), &unix.SockaddrUnix{Name: address}, unix.MSG_NOSIGNAL)
	}
	var fds []int
	for _, file := range heldNames.files {
		fds = append(fds, int(file.Fd()))
	}
	// systemd would take a socket that is not connected for one that has ended, if it looked.
	if err := tell("FDSTORE=1\nFDPOLL=0\nFDNAME=names", fds...); err != nil {
		return err
	}
	// Once this pipe is closed at the other end, systemd has read what came before. If this process ended earlier,
	// systemd would not know from whom it was, and throw it away.
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	if err := errors.Join(tell("BARRIER=1", int(write.Fd())), write.Close()); err != nil {
		return err
	}
	if err := read.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := read.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
		return errors.New("systemd has not taken the names")
	}
	return nil
}
