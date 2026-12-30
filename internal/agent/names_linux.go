package agent

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A name that nobody may listen at is held by a socket that is bound and does not listen. Whoever connects gets
// "Connection refused", just as if the name were free, and there is nothing that somebody would have to read. Only
// systemd holds it, in the store of simple-panel-guard.service: a process would have to stay for it, and each of its
// restarts would give the name to a site that waits. systemd passes the socket to the next run of the unit and keeps it
// meanwhile, so there is no such moment either when the unit is started again.
//
// If Plymouth is installed, it listens there before the unit runs, and ends a little later. The unit then takes a copy of
// its socket, so the name never becomes free, and shuts it once nobody but systemd has it.

const nameTag = "names" // of the sockets in the store

// nameHolder is a process that has a socket with a name.
type nameHolder struct {
	pid, fd int
	uid     uint32
}

// String has no number of the process: a program that is started anew would be another problem each time, and none of them would
// be there for long enough to be in a mail.
func (h nameHolder) String() string {
	who := strconv.Itoa(int(h.uid))
	if u, err := user.LookupId(who); err == nil {
		who = u.Username
	}
	return fmt.Sprintf("a program of the user %s has the name", who)
}

// holdersOf returns who has a stream socket with this name. systemd connects to no other kind.
func holdersOf(name string) (holders []nameHolder, err error) {
	table, err := os.ReadFile("/proc/net/unix")
	if err != nil {
		return nil, err
	}
	sockets := map[string]bool{}
	for line := range strings.Lines(string(table)) {
		// Num RefCount Protocol Flags Type St Inode Path
		if fields := strings.Fields(line); len(fields) == 8 && fields[4] == "0001" && fields[7] == "@"+name {
			sockets["socket:["+fields[6]+"]"] = true
		}
	}
	if len(sockets) == 0 {
		return nil, nil
	}
	processes, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		return nil, err
	}
	for _, process := range processes {
		files, err := os.ReadDir(process + "/fd")
		if err != nil {
			continue // it has ended
		}
		for _, f := range files {
			if to, err := os.Readlink(process + "/fd/" + f.Name()); err != nil || !sockets[to] {
				continue
			}
			info, err := os.Stat(process)
			if err != nil {
				break
			}
			h := nameHolder{uid: info.Sys().(*syscall.Stat_t).Uid}
			if h.pid, err = strconv.Atoi(filepath.Base(process)); err != nil {
				return nil, err
			}
			if h.fd, err = strconv.Atoi(f.Name()); err != nil {
				return nil, err
			}
			holders = append(holders, h)
			break
		}
	}
	return holders, nil
}

// others leaves out systemd, which only keeps a socket, and this process.
func others(holders []nameHolder) (rest []nameHolder) {
	for _, h := range holders {
		if h.pid != 1 && h.pid != os.Getpid() {
			rest = append(rest, h)
		}
	}
	return rest
}

// heard reports whether what systemd tells the name goes anywhere.
func heard(name string) (bool, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	switch err := unix.Connect(fd, &unix.SockaddrUnix{Name: "@" + name}); {
	case errors.Is(err, unix.ECONNREFUSED):
		return false, nil
	case err == nil, errors.Is(err, unix.EAGAIN): // or too many wait there already
		return true, nil
	default:
		return false, err
	}
}

// lookAtNames says how it is with the names, for the agent, which holds none of them.
func lookAtNames() (state nameState, err error) {
	for _, name := range spokenNames {
		hears, err := heard(name)
		if err != nil {
			return state, fmt.Errorf("@%s: %w", name, err)
		}
		holders, err := holdersOf(name)
		if err != nil {
			return state, fmt.Errorf("@%s: %w", name, err)
		}
		rest := others(holders)
		state.loose = state.loose || hears && len(rest) == 0
		state.ending = state.ending || hears && len(rest) > 0
		for _, h := range rest {
			if h.uid != 0 {
				state.stranger, state.process = "@"+name+": "+h.String(), h.pid
			}
		}
	}
	return state, nil
}

// takeNames has the names of a run of the unit: those that systemd has passed on, and in fresh those that it does not have
// yet.
func takeNames() (fresh []*os.File, err error) {
	kept, err := passedNames()
	errs := []error{err}
	for _, name := range spokenNames {
		file := kept[name]
		if file == nil {
			if file, err = takeName(name); errors.Is(err, unix.EADDRINUSE) {
				file, err = borrowName(name)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("@%s: %w", name, err))
				continue
			}
			fresh = append(fresh, file)
		}
		if err := settleName(name, file); err != nil {
			errs = append(errs, fmt.Errorf("@%s: %w", name, err))
		}
	}
	return fresh, errors.Join(errs...)
}

// firstPassed is the number that systemd gives to the first of the files that it passes on. In a process of the tests, that
// one belongs to Go.
var firstPassed = 3

// passedNames are the sockets that systemd has kept from the run before.
func passedNames() (map[string]*os.File, error) {
	kept := map[string]*os.File{}
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) {
		return kept, nil
	}
	n, err := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	if err != nil {
		return kept, fmt.Errorf("LISTEN_FDS: %w", err)
	}
	for fd := firstPassed; fd < firstPassed+n; fd++ {
		unix.CloseOnExec(fd)
		address, err := unix.Getsockname(fd)
		if err != nil {
			return kept, err
		}
		if a, ok := address.(*unix.SockaddrUnix); ok {
			kept[strings.TrimPrefix(a.Name, "@")] = os.NewFile(uintptr(fd), a.Name)
		}
	}
	return kept, nil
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

// borrowName returns the socket of a process of root that has the name, such as Plymouth. Of nobody else: whoever made a
// socket could go on listening at it.
func borrowName(name string) (*os.File, error) {
	holders, err := holdersOf(name)
	if err != nil {
		return nil, err
	}
	for _, h := range holders {
		if h.uid != 0 {
			return nil, errors.New(h.String())
		}
	}
	for _, h := range holders {
		process, err := unix.PidfdOpen(h.pid, 0)
		if err != nil {
			continue // it has ended
		}
		fd, err := unix.PidfdGetfd(process, h.fd, 0)
		unix.Close(process)
		if err != nil {
			continue
		}
		address, err := unix.Getsockname(fd)
		if a, ok := address.(*unix.SockaddrUnix); err != nil || !ok || a.Name != "@"+name {
			unix.Close(fd) // another file has this number by now
			continue
		}
		return os.NewFile(uintptr(fd), name), nil
	}
	return nil, errors.New("somebody has the name, and it cannot be told who")
}

// settleName makes sure that nobody listens with a socket that only we and systemd have.
func settleName(name string, file *os.File) error {
	hears, err := heard(name)
	if err != nil || !hears {
		return err
	}
	holders, err := holdersOf(name)
	if err != nil || len(others(holders)) > 0 {
		return err // Plymouth still runs. The agent has this done again once it has ended.
	}
	if err := unix.Shutdown(int(file.Fd()), unix.SHUT_RDWR); err != nil {
		return err
	}
	// Those that have come after its end wait there, and would take memory until the server restarts.
	if err := unix.SetNonblock(int(file.Fd()), true); err != nil {
		return err
	}
	for {
		waiting, _, err := unix.Accept4(int(file.Fd()), unix.SOCK_CLOEXEC)
		if err != nil {
			break // it was the last one
		}
		unix.Close(waiting)
	}
	if hears, err = heard(name); err == nil && hears {
		err = errors.New("the socket still takes what systemd tells it")
	}
	return err
}

// handOver leaves sockets to systemd, which keeps them for as long as the unit is active, although this process ends.
func handOver(fresh []*os.File) error {
	if len(fresh) == 0 {
		return nil
	}
	address := os.Getenv("NOTIFY_SOCKET")
	if !strings.HasPrefix(address, "/") {
		return errors.New("this only works in " + guardUnit)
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
	for _, file := range fresh {
		fds = append(fds, int(file.Fd()))
	}
	// systemd would take a socket that is not connected for one that has ended, if it looked.
	if err := tell("FDSTORE=1\nFDPOLL=0\nFDNAME="+nameTag, fds...); err != nil {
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
