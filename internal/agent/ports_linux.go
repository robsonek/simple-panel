package agent

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// These are what the kernel reads in bpf(2) on machines with 64 bits. unsafe.Pointer lets
// Go know about the pointers in them.
type (
	bpfInsn struct {
		code uint8
		regs uint8 // the target, and the source in the upper half
		off  int16
		imm  int32
	}
	bpfLoad struct {
		kind, count         uint32
		insns, license      unsafe.Pointer
		logLevel, logSize   uint32
		log                 unsafe.Pointer
		kernel, flags       uint32
		name                [16]byte
		ifindex, attachType uint32
	}
	bpfPath struct {
		path      unsafe.Pointer
		fd, flags uint32
	}
	bpfAttach struct {
		target, prog, kind, flags uint32
	}
	bpfMap struct {
		kind, keySize, valueSize, entries, flags, inner, node uint32
		name                                                  [16]byte
	}
	// Since 6.17 the kernel also writes the revision, however long it is told that this is. So all of what Linux 6.19 has for the
	// query has to be here. Of the other commands below, none writes behind the length that it is given (looked at in 6.18 and 6.19).
	bpfQuery struct {
		target, kind, flags, attachFlags uint32
		ids                              unsafe.Pointer
		count, _                         uint32
		_                                [3]uint64
		revision                         uint64
	}
	bpfID struct {
		id, next, flags uint32
	}
	bpfInfo struct {
		fd, size uint32
		info     unsafe.Pointer
	}
	// bpfProgInfo is the beginning of what the kernel says about a program.
	bpfProgInfo struct {
		kind, id       uint32
		tag            [unix.BPF_TAG_SIZE]byte // the same for the same instructions, whatever the map is
		_              [2]uint32
		_              [3]uint64
		_, countOfMaps uint32
		maps           unsafe.Pointer
		name           [16]byte
	}
	bpfElement struct {
		fd         uint32
		_          uint32
		key, value unsafe.Pointer
		flags      uint64
	}
)

func bpf(command int, attr unsafe.Pointer, size uintptr) (int, error) {
	fd, _, errno := unix.Syscall(unix.SYS_BPF, uintptr(command), uintptr(attr), size)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// loadTries and loadTime are how often and how long loadAgain tries it. The start of the server waits for all programs
// together, see simple-panel-guard.service.
const (
	loadTries = 20
	loadTime  = time.Second
)

// loadAgain calls load until the kernel has checked the program to its end. While it does so, it looks at each
// instruction whether a signal waits for the thread, and gives up with EAGAIN then (do_check in kernel/bpf/verifier.c), so
// that nobody has to wait for the check of a large program. That says nothing about the program. Go sends signals to its
// own threads, to have them pause, and does so above all on a busy server. The signal has arrived once the call returns, so
// the next one can begin at once. libbpf does the same, five times (sys_bpf_prog_load). No other command of bpf(2) that is
// used here looks for signals.
func loadAgain(load func() (int, error)) (fd int, err error) {
	began := time.Now()
	for range loadTries {
		if fd, err = load(); !errors.Is(err, unix.EAGAIN) || time.Since(began) >= loadTime {
			break
		}
	}
	return fd, err
}

// guarded says about whom a program is.
type guarded struct {
	first, last int32 // the users of sites
	people      int   // a map with those among them who are no sites, or below 0: then there are none
}

// refuse makes a program that goes through body for a site, with what the call is about in r6, and that lets everybody else
// pass. body refuses, or jumps behind its own end. There, passes comes for all.
//
// Whom people names is asked in a map with a single entry, which has a byte for each user. So it is never full, and all of it
// changes with one call. Without an answer the user is a site.
func (g guarded) refuse(body, passes []bpfInsn) []bpfInsn {
	const (
		lookup, uidGid = 1, 15 // bpf_map_lookup_elem and bpf_get_current_uid_gid
		key            = -4    // its place on the stack
		allow          = -1    // is replaced below
	)
	program := []bpfInsn{
		{code: 0xbf, regs: 0x16},                           // r6 = r1, what the call is about
		{code: 0x85, imm: uidGid},                          // r0 = the numbers of the user and the group
		{code: 0xbc, regs: 0x00},                           // w0 = w0, that of the user
		{code: 0xa5, regs: 0x00, off: allow, imm: g.first}, // if r0 < first: allow
		{code: 0x25, regs: 0x00, off: allow, imm: g.last},  // if r0 > last: allow
	}
	if g.people >= 0 {
		program = append(program, []bpfInsn{
			{code: 0xbf, regs: 0x07},                       // r7 = r0
			{code: 0x07, regs: 0x07, imm: -g.first},        // r7 -= first, the place of the user
			{code: 0x62, regs: 0x0a, off: key},             // *key = 0
			{code: 0xbf, regs: 0xa2},                       // r2 = the stack
			{code: 0x07, regs: 0x02, imm: key},             // r2 += key
			{code: 0x18, regs: 0x11, imm: int32(g.people)}, // r1 = the map, which takes two instructions
			{},
			{code: 0x85, imm: lookup},            // r0 = the entry
			{code: 0x15, regs: 0x00, off: 3},     // if there is none: it is a site
			{code: 0x0f, regs: 0x70},             // r0 += r7
			{code: 0x71, regs: 0x01},             // r1 = *r0
			{code: 0x55, regs: 0x01, off: allow}, // if r1 != 0: allow
		}...)
	}
	for i := range program {
		if program[i].off == allow {
			program[i].off = int16(len(program) - i - 1 + len(body))
		}
	}
	return slices.Concat(program, body, passes)
}

// allowed is the end of a program that only has to let the call pass.
var allowed = []bpfInsn{
	{code: 0xb7, regs: 0x00, imm: 1}, // r0 = 1
	{code: 0x95},                     // return
}

// portGuard refuses bind(2) with a port other than 0.
func portGuard(g guarded) []bpfInsn {
	const port = 24 // user_port in struct bpf_sock_addr
	return g.refuse([]bpfInsn{
		{code: 0x61, regs: 0x61, off: port}, // r1 = the port
		{code: 0x15, regs: 0x01, off: 2},    // if r1 == 0: allow
		{code: 0xb7, regs: 0x00},            // r0 = 0, which refuses
		{code: 0x95},                        // return
	}, allowed)
}

// rangeGuard refuses setsockopt(2) with IP_LOCAL_PORT_RANGE. With
// a range of one port, a program that asks for port 0 gets just that one, so the kernel would no
// longer choose. The option has this level for sockets of IPv6 as well, and io_uring gets here too.
// Only a program of 32 bits does not, on a kernel of 64: the sandboxes let none run.
//
// All other calls of the whole server get here too, and must go on unchanged. That is what an optlen
// of 0 means: "optlen == 0 from BPF indicates that we should use original userspace data", says
// __cgroup_bpf_run_filter_setsockopt in kernel/bpf/cgroup.c. Without it, a value that is longer than a
// page could be refused, because the kernel shows the program only its beginning.
func rangeGuard(g guarded) []bpfInsn {
	const (
		// Fields of struct bpf_sockopt, and what they must not be together.
		level, optname, optlen = 24, 28, 32
		ip, localPortRange     = 0, 51
	)
	return g.refuse([]bpfInsn{
		{code: 0x61, regs: 0x61, off: level},                  // r1 = the level
		{code: 0x55, regs: 0x01, off: 4, imm: ip},             // if r1 != IPPROTO_IP: allow
		{code: 0x61, regs: 0x61, off: optname},                // r1 = the option
		{code: 0x55, regs: 0x01, off: 2, imm: localPortRange}, // if it is another one: allow
		{code: 0xb7, regs: 0x00},                              // r0 = 0, which refuses
		{code: 0x95},                                          // return
	}, append([]bpfInsn{
		{code: 0xb7, regs: 0x01},              // allow: r1 = 0
		{code: 0x63, regs: 0x16, off: optlen}, // optlen = 0: the value of the caller as it is, of any length
	}, allowed...))
}

// socketGuard refuses socket(2) for IPv4 and IPv6, unless it is for TCP,
// UDP or ping. The kernel has put the usual protocol in the place of a 0 by then. Sockets that it makes for
// itself do not get here, so what refuses SMC is that the site cannot have the one above them.
//
// The kernel loads the module of a protocol before it asks this program. So the module can be there
// afterwards, but the site has no socket of it.
func socketGuard(g guarded) []bpfInsn {
	const (
		protocol              = 12 // in struct bpf_sock
		icmp, tcp, udp, icmp6 = 1, 6, 17, 58
	)
	return g.refuse([]bpfInsn{
		{code: 0x61, regs: 0x61, off: protocol},    // r1 = the protocol
		{code: 0x15, regs: 0x01, off: 5, imm: tcp}, // if r1 is one of these: allow
		{code: 0x15, regs: 0x01, off: 4, imm: udp},
		{code: 0x15, regs: 0x01, off: 3, imm: icmp},
		{code: 0x15, regs: 0x01, off: 2, imm: icmp6},
		{code: 0xb7, regs: 0x00}, // r0 = 0, which refuses
		{code: 0x95},             // return
	}, allowed)
}

// What the kernel asks before a unix socket connects, and before one sends to an address, since Linux 6.7. The package
// unix does not have these yet.
const (
	bpfCgroupUnixConnect = 49
	bpfCgroupUnixSendmsg = 50
)

// abstractGuard refuses abstract names of unix sockets, as if nobody listened there:
// programs that try such a name first, such as those of X11, then take the path.
//
// The kernel shows the address to no program without type information, so this one reads it out of the memory of the
// kernel, where the second field of struct bpf_sock_addr_kern leads to it. If that is ever another one, what it reads is
// no address of a unix socket, and everything goes on as without this program: no site may lose its database over it.
// guardSites finds that out.
func abstractGuard(g guarded) []bpfInsn {
	const (
		readKernel, setRetval = 113, 187 // helpers
		address               = 8        // uaddr in struct bpf_sock_addr_kern
		noListener            = -int32(unix.ECONNREFUSED)
		abstract              = unix.AF_UNIX // the family in two bytes, and a 0 as the first byte of the name
	)
	pointer, start := int32(-8), int32(-16) // places on the stack
	return g.refuse([]bpfInsn{
		{code: 0xb7, regs: 0x01},                        // r1 = 0
		{code: 0x7b, regs: 0x1a, off: int16(start)},     // *start = r1
		{code: 0xbf, regs: 0xa1},                        // r1 = the stack
		{code: 0x07, regs: 0x01, imm: pointer},          // r1 += pointer
		{code: 0xb7, regs: 0x02, imm: 8},                // r2 = 8
		{code: 0xbf, regs: 0x63},                        // r3 = r6
		{code: 0x07, regs: 0x03, imm: address},          // r3 += address
		{code: 0x85, imm: readKernel},                   // reads 8 bytes from r3 to r1
		{code: 0x55, regs: 0x00, off: 12},               // if that has failed: allow
		{code: 0x79, regs: 0xa3, off: int16(pointer)},   // r3 = *pointer
		{code: 0xbf, regs: 0xa1},                        // r1 = the stack
		{code: 0x07, regs: 0x01, imm: start},            // r1 += start
		{code: 0xb7, regs: 0x02, imm: 3},                // r2 = 3
		{code: 0x85, imm: readKernel},                   // reads 3 bytes from r3 to r1
		{code: 0x55, regs: 0x00, off: 6},                // if that has failed: allow
		{code: 0x61, regs: 0xa1, off: int16(start)},     // r1 = these, with a 0 behind them
		{code: 0x55, regs: 0x01, off: 4, imm: abstract}, // if it is a path: allow
		{code: 0xb7, regs: 0x01, imm: noListener},       // r1 = the error
		{code: 0x85, imm: setRetval},                    // which the site gets
		{code: 0xb7, regs: 0x00},                        // r0 = 0, which refuses
		{code: 0x95},                                    // return
	}, allowed)
}

// asSite runs what do has as the user with this number would, as far as the guards can tell: they ask for the real user,
// which is one for each thread. The effective one stays, and with it all rights, so what is refused was refused by them.
// For that moment, processes of that user may send signals to this thread. So it is the last number that a site can get and that is not a person's.
func asSite(uid int, do func()) error {
	become := func(uid int) error {
		if _, _, errno := unix.RawSyscall(unix.SYS_SETRESUID, uintptr(uid), ^uintptr(0), ^uintptr(0)); errno != 0 {
			return errno
		}
		return nil
	}
	runtime.LockOSThread()
	if err := become(uid); err != nil {
		runtime.UnlockOSThread()
		return err
	}
	do()
	if err := become(0); err != nil {
		return err // nothing else may run in this thread
	}
	runtime.UnlockOSThread()
	return nil
}

// withSocket calls do with a new socket. Without IPv6 there is nothing to keep from anybody.
func withSocket(family, kind, protocol int, do func(fd int) error) error {
	fd, err := unix.Socket(family, kind|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, protocol)
	if family == unix.AF_INET6 && errors.Is(err, unix.EAFNOSUPPORT) {
		return unix.EPERM
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return do(fd)
}

// refused returns nil if err is the one that a guard gives.
func refused(err, want error) error {
	switch {
	case errors.Is(err, want):
		return nil
	case errors.Is(err, errPathRefused):
		return err
	case err == nil:
		return errors.New("the kernel has it, and allows what it should refuse")
	}
	return fmt.Errorf("it cannot be told whether it works: %w", err)
}

// errPathRefused says that a guard keeps sites from what they need.
var errPathRefused = errors.New("it also refuses sockets with a path, so it was taken away again")

// unixTargets are sockets for the tests of the guards: one with an abstract name and one with a path of each kind.
type unixTargets struct {
	abstract, path string
	close          func()
}

func newUnixTargets() (t unixTargets, err error) {
	dir, err := os.MkdirTemp("/run", "simple-panel-guard-")
	if err != nil {
		return t, err
	}
	t = unixTargets{abstract: "@simple-panel-guard-" + rand.Text(), path: filepath.Join(dir, "s"), close: func() {
		_ = os.RemoveAll(dir) // /run is empty after the next start of the server
	}}
	for _, address := range []string{t.abstract, t.path} {
		ln, err := net.Listen("unix", address)
		if err != nil {
			t.close()
			return t, err
		}
		datagrams, err := net.ListenPacket("unixgram", address+"-d")
		if err != nil {
			ln.Close()
			t.close()
			return t, err
		}
		before := t.close
		t.close = func() {
			ln.Close()
			_ = datagrams.Close() // nobody waits for it
			before()
		}
	}
	return t, nil
}

// connect and send try the abstract name, which a guard refuses, and before that the path, which it must not.
func (t unixTargets) connect() error {
	return t.both(func(name string) error {
		return withSocket(unix.AF_UNIX, unix.SOCK_STREAM, 0, func(fd int) error { return unix.Connect(fd, &unix.SockaddrUnix{Name: name}) })
	})
}

func (t unixTargets) send() error {
	return t.both(func(name string) error {
		return withSocket(unix.AF_UNIX, unix.SOCK_DGRAM, 0, func(fd int) error {
			return unix.Sendto(fd, []byte("x"), 0, &unix.SockaddrUnix{Name: name + "-d"})
		})
	})
}

func (t unixTargets) both(to func(name string) error) error {
	if err := to(t.path); err != nil {
		return fmt.Errorf("%w: %s", errPathRefused, err.Error()) // what it was must not be taken for the refusal of the other one
	}
	return to(t.abstract)
}

// bindTo asks for a port of its own choice, as a program does that wants to take the place of another one.
func bindTo(family int, address unix.Sockaddr) error {
	return withSocket(family, unix.SOCK_STREAM, 0, func(fd int) error { return unix.Bind(fd, address) })
}

// guardSites keeps the users of sites from opening ports and unusual sockets, wherever their processes run. It then
// tries each of them as such a user: that the kernel has taken a program proves nothing.
//
// people is called in here, after whoever else is at it in this process has ended; peopleLock is for other processes.
func guardSites(people func() []int) (spared sparedPeople, err error) {
	guarding.Lock() // two at once would load each program twice
	defer guarding.Unlock()
	results, spared := guardKernel(people())
	return spared, errors.Join(results...)
}

var guarding sync.Mutex

func guardKernel(people []int) (results []error, spared sparedPeople) {
	const cgroups, pins = "/sys/fs/cgroup", "/sys/fs/bpf"
	root, err := os.Open(cgroups)
	if err != nil {
		return nothingGuarded(err), sparedPeople{}
	}
	defer root.Close()
	// Without these, only the tests of the last two are missing, and not the guards.
	targets, untested := newUnixTargets()
	if untested == nil {
		defer targets.close()
	}
	tested := func(try func() error) func() error {
		return func() error {
			if untested != nil {
				return fmt.Errorf("it cannot be told whether it works: %w", untested)
			}
			return try()
		}
	}
	pin := func(name string) string { return filepath.Join(pins, "simple_panel_"+name) }
	sites := guarded{first: minUID, last: maxUID, people: -1}
	known, fresh, peopleErr := peopleMap(pin("people"))
	if peopleErr == nil {
		defer unix.Close(known)
		sites.people = known
		peopleErr = tellPeople(known, people)
	}
	ports := func(err error) error { return err }
	about := func(what string) func(error) error {
		return func(err error) error { return &socketError{what, err} }
	}
	// If one cannot be loaded, the others count nevertheless, the most important ones first. A
	// program that a later version changes needs another name, or that of before is found and stays
	// until the next start of the server. Those with the map of people have a 2 behind their names. Without the map, those of
	// before are loaded, which know no people, and go once the others work.
	guards := []struct {
		name string
		make func(guarded) []bpfInsn
		guardProgram
		says func(error) error
		try  func() error
		want error // that a site gets
	}{
		{"bind4", portGuard, guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, unix.BPF_CGROUP_INET4_BIND, portGuard(sites)}, ports,
			func() error { return bindTo(unix.AF_INET, &unix.SockaddrInet4{Port: 1, Addr: [4]byte{127, 0, 0, 1}}) }, unix.EPERM},
		{"bind6", portGuard, guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, unix.BPF_CGROUP_INET6_BIND, portGuard(sites)}, ports,
			func() error { return bindTo(unix.AF_INET6, &unix.SockaddrInet6{Port: 1, Addr: [16]byte{15: 1}}) }, unix.EPERM},
		{"range", rangeGuard, guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCKOPT, unix.BPF_CGROUP_SETSOCKOPT, rangeGuard(sites)}, func(err error) error { return &rangeError{err} },
			func() error {
				return withSocket(unix.AF_INET, unix.SOCK_STREAM, 0, func(fd int) error {
					return unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_LOCAL_PORT_RANGE, 0)
				})
			}, unix.EPERM},
		{"socket", socketGuard, guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK, unix.BPF_CGROUP_INET_SOCK_CREATE, socketGuard(sites)}, about(unusualSockets),
			// A raw socket needs no module, and this thread has the right to it. The number is for experiments.
			func() error {
				return withSocket(unix.AF_INET, unix.SOCK_RAW, 253, func(int) error { return nil })
			}, unix.EPERM},
		{"unixconnect", abstractGuard, guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, bpfCgroupUnixConnect, abstractGuard(sites)}, about(abstractNames), tested(targets.connect), unix.ECONNREFUSED},
		{"unixsend", abstractGuard, guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, bpfCgroupUnixSendmsg, abstractGuard(sites)}, about(abstractNames), tested(targets.send), unix.ECONNREFUSED},
	}
	results = make([]error, len(guards))
	suffix := withPeople
	if sites.people < 0 {
		suffix = ""
	}
	for i, g := range guards {
		if suffix == withPeople && (fresh || asksAnother(pin(g.name+suffix), known)) {
			// The one that is there asks a map that nobody can change any more, because its file is gone. Only its own file goes here.
			// It stays attached until the new one has shown that it works, so what one of the two refuses is refused.
			if err := os.Remove(pin(g.name + suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				results[i] = g.says(fmt.Errorf("%s: %w", g.name, err))
				continue
			}
		}
		if err := g.attach(root, pin(g.name+suffix)); err != nil {
			results[i] = g.says(fmt.Errorf("%s: %w", g.name, err))
		}
	}
	triedAs := maxUID
	for slices.Contains(people, triedAs) && triedAs > minUID {
		triedAs--
	}
	try := func() {
		tried := make([]error, len(guards))
		err := asSite(triedAs, func() {
			for i, g := range guards {
				if results[i] == nil {
					tried[i] = refused(g.try(), g.want)
				}
			}
		})
		if err != nil {
			err = fmt.Errorf("it cannot be told whether it works: %w", err)
		}
		for i, g := range guards {
			if err := errors.Join(tried[i], err); err != nil && results[i] == nil {
				results[i] = g.says(fmt.Errorf("%s: %w", g.name, err))
			}
		}
	}
	try()
	for i, g := range guards {
		if errors.Is(results[i], errPathRefused) {
			// No site may lose its database over it.
			if err := g.detach(root, pin(g.name+suffix)); err != nil {
				results[i] = g.says(fmt.Errorf("%w, and %w", results[i], err))
			}
		}
	}
	const broken = "one of the guards in the kernel does not work, see the dashboard"
	removed := false // one of before
	for i, g := range guards {
		// Only once the new one works, so that sites are guarded all the time. That of before knows no people, who could otherwise
		// open no port until the server restarts.
		if results[i] != nil || suffix != withPeople {
			continue
		}
		if err := g.detach(root, pin(g.name)); err == nil {
			removed = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("a guard of before stays", "name", g.name, "error", err) // the next look at what is attached finds it as well
		}
	}
	if peopleErr == nil && len(people) > 0 {
		peopleErr = readPeople(known, people)
	}
	if len(people) > 0 {
		var doubts []string // each is a part of a sentence of the page
		for i, g := range guards {
			if results[i] != nil || peopleErr != nil {
				doubts = append(doubts, broken)
				continue
			}
			plain := g.guardProgram
			plain.insns = g.make(guarded{first: minUID, last: maxUID, people: -1})
			foreign, gone, err := g.onlyOurs(root, pin(g.name+suffix), known, g.name, plain)
			removed = removed || gone
			if err != nil {
				results = append(results, &peopleError{fmt.Errorf("%s: %w", g.name, err)})
				doubts = append(doubts, "a part of an earlier version of the panel is still in the kernel, until the server restarts")
			}
			if foreign != "" {
				doubts = append(doubts, foreign)
			}
		}
		slices.Sort(doubts)
		spared.uids, spared.doubt = people, strings.Join(slices.Compact(doubts), ", and ")
	}
	if removed {
		try() // what has gone may have answered for the present ones
		if slices.ContainsFunc(results[:len(guards)], func(err error) bool { return err != nil }) {
			spared.doubt = broken
		}
	}
	if peopleErr != nil {
		// The map may still have somebody whose number belongs to a site by now, for whom all of these would be open.
		results = append(results, fmt.Errorf("people: %w", peopleErr))
		for _, what := range []string{unusualSockets, abstractNames} {
			results = append(results, &socketError{what, fmt.Errorf("people: %w", peopleErr)})
		}
	}
	return results, spared
}

// peopleMap opens the map of people, or makes it. fresh says that it was not there.
func peopleMap(pin string) (fd int, fresh bool, err error) {
	path, err := unix.BytePtrFromString(pin)
	if err != nil {
		return -1, false, err
	}
	file := bpfPath{path: unsafe.Pointer(path)}
	if fd, err = bpf(unix.BPF_OBJ_GET, unsafe.Pointer(&file), unsafe.Sizeof(file)); err == nil {
		return fd, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return -1, false, fmt.Errorf("%s: %w", pin, err)
	}
	create := bpfMap{kind: unix.BPF_MAP_TYPE_ARRAY, keySize: 4, valueSize: maxUID - minUID + 1, entries: 1}
	copy(create.name[:], "people")
	if fd, err = bpf(unix.BPF_MAP_CREATE, unsafe.Pointer(&create), unsafe.Sizeof(create)); err != nil {
		return -1, false, fmt.Errorf("the map of people: %w", err)
	}
	file.fd = uint32(fd)
	if _, err := bpf(unix.BPF_OBJ_PIN, unsafe.Pointer(&file), unsafe.Sizeof(file)); err != nil {
		unix.Close(fd)
		return -1, false, fmt.Errorf("%s: %w", pin, err)
	}
	return fd, true, nil
}

// tellPeople writes the map: who is not in it is a site.
func tellPeople(fd int, people []int) error {
	var key uint32
	var value [maxUID - minUID + 1]byte
	for _, uid := range people {
		value[uid-minUID] = 1
	}
	element := bpfElement{fd: uint32(fd), key: unsafe.Pointer(&key), value: unsafe.Pointer(&value)}
	_, err := bpf(unix.BPF_MAP_UPDATE_ELEM, unsafe.Pointer(&element), unsafe.Sizeof(element))
	return err
}

// readPeople makes sure that the kernel has just these people.
func readPeople(fd int, people []int) error {
	var key uint32
	var value [maxUID - minUID + 1]byte
	element := bpfElement{fd: uint32(fd), key: unsafe.Pointer(&key), value: unsafe.Pointer(&value)}
	if _, err := bpf(unix.BPF_MAP_LOOKUP_ELEM, unsafe.Pointer(&element), unsafe.Sizeof(element)); err != nil {
		return err
	}
	for i, is := range value {
		if (is != 0) != slices.Contains(people, minUID+i) {
			return fmt.Errorf("the kernel has something else about the number %d", minUID+i)
		}
	}
	return nil
}

// guardProgram is a program for one kind of system call, which kind and at say.
type guardProgram struct {
	kind, at uint32
	insns    []bpfInsn
}

// load has the kernel take the program, which does nothing until it is attached.
func (g guardProgram) load(name string) (fd int, err error) {
	var log [4096]byte
	// The small programs for the kernel in this file may also be used under the GNU General Public License, version 2
	// (https://www.gnu.org/licenses/old-licenses/gpl-2.0.html), because the kernel gives some of its functions, such as
	// reading its memory, only to programs with a licence that fits its own. Everything else is under the MIT licence alone.
	license := [13]byte([]byte("Dual MIT/GPL\x00"))
	load := bpfLoad{
		kind: g.kind, attachType: g.at, count: uint32(len(g.insns)),
		insns: unsafe.Pointer(&g.insns[0]), license: unsafe.Pointer(&license),
		logLevel: 1, logSize: uint32(len(log)), log: unsafe.Pointer(&log),
	}
	copy(load.name[:], name) // 15 characters at most
	fd, err = loadAgain(func() (int, error) {
		return bpf(unix.BPF_PROG_LOAD, unsafe.Pointer(&load), unsafe.Sizeof(load))
	})
	if err != nil {
		text, _, _ := bytes.Cut(log[:], []byte{0})
		return -1, fmt.Errorf("load: %w %s", err, bytes.TrimSpace(text))
	}
	return fd, nil
}

// attach attaches the program to all processes. It stays until the system is restarted. The file at
// pin is how a later agent finds it again.
func (g guardProgram) attach(cgroup *os.File, pin string) error {
	path, err := unix.BytePtrFromString(pin)
	if err != nil {
		return err
	}
	file := bpfPath{path: unsafe.Pointer(path)}
	fd, err := bpf(unix.BPF_OBJ_GET, unsafe.Pointer(&file), unsafe.Sizeof(file))
	loaded := errors.Is(err, fs.ErrNotExist)
	if loaded {
		if fd, err = g.load(strings.TrimPrefix(filepath.Base(pin), "simple_panel_")); err != nil {
			return err
		}
		defer unix.Close(fd)
		file.fd = uint32(fd)
		if _, err := bpf(unix.BPF_OBJ_PIN, unsafe.Pointer(&file), unsafe.Sizeof(file)); err != nil {
			return fmt.Errorf("%s: %w", pin, err)
		}
	} else if err != nil {
		return fmt.Errorf("%s: %w", pin, err)
	} else {
		defer unix.Close(fd)
	}
	attach := bpfAttach{target: uint32(cgroup.Fd()), prog: uint32(fd), kind: g.at, flags: unix.BPF_F_ALLOW_MULTI}
	_, err = bpf(unix.BPF_PROG_ATTACH, unsafe.Pointer(&attach), unsafe.Sizeof(attach))
	if errors.Is(err, unix.EINVAL) && !loaded {
		return nil // it is attached already, by whoever has loaded it. guardSites tries whether that is so
	}
	return err
}

// onlyOurs looks which programs are attached to all processes in the same place as g, whose file is pin. Each has to be g itself with
// the map of people, or somebody can be kept from something whom g lets alone. Those of ours from before it takes away, also if
// their file is gone: name is what they are called, and plain is g without the map. removed says that it has, and an error that one
// stays. foreign says that there is something else, or that nobody can tell. g itself always stays, whatever it asks: nothing else
// keeps sites from anything there. Programs further down, such as those of systemd for its units, do not count.
func (g guardProgram) onlyOurs(cgroup *os.File, pin string, people int, name string, plain guardProgram) (foreign string, removed bool, stays error) {
	const unknown = "the kernel does not say what else is attached there"
	present, presentErr := pinned(pin)
	if presentErr != nil {
		return unknown, false, nil
	}
	defer unix.Close(present)
	is, isErr := aboutProgram(present)
	ofPeople, mapErr := numberOfMap(people)
	ids, idsErr := g.attached(cgroup)
	// Another process may just have replaced this one, whose file was opened here before that. Then nothing can be said of the others.
	if isErr != nil || mapErr != nil || idsErr != nil || !slices.Contains(ids, is.id) || !slices.Equal(is.maps, []uint32{ofPeople}) {
		return unknown, false, nil
	}
	oldTag, oldErr := plain.tag(name)
	for _, id := range ids {
		if id == is.id {
			continue
		}
		get := bpfID{id: id}
		fd, err := bpf(unix.BPF_PROG_GET_FD_BY_ID, unsafe.Pointer(&get), unsafe.Sizeof(get))
		if err != nil {
			foreign = unknown // it may have gone just now
			continue
		}
		other, err := aboutProgram(fd)
		what := isUnknown
		if err == nil {
			what = is.compare(other, name, oldTag, oldErr == nil)
		}
		switch what {
		case isPresent:
		case isUnknown:
			foreign = unknown
		case isBefore:
			slog.Info("a guard of before is taken out of the kernel", "name", other.name, "id", id)
			detach := bpfAttach{target: uint32(cgroup.Fd()), prog: uint32(fd), kind: g.at}
			if _, err := bpf(unix.BPF_PROG_DETACH, unsafe.Pointer(&detach), unsafe.Sizeof(detach)); err != nil {
				stays = fmt.Errorf("a part of an earlier version of the panel could not be taken away: %w", err)
			} else {
				removed = true
			}
		case isForeign:
			called := "it has no name"
			if other.name != "" {
				called = fmt.Sprintf("the kernel calls it %q", tail(other.name))
			}
			foreign = "another program also decides which ports and sockets all others on this server can have (" + called + "), and the panel cannot tell what it refuses"
		}
		unix.Close(fd)
	}
	return foreign, removed, stays
}

// asksAnother reports whether the guard whose file is pin is there and asks another map than this one.
func asksAnother(pin string, people int) bool {
	present, err := pinned(pin)
	if err != nil {
		return false
	}
	defer unix.Close(present)
	is, isErr := aboutProgram(present)
	ofPeople, mapErr := numberOfMap(people)
	return isErr == nil && mapErr == nil && !slices.Equal(is.maps, []uint32{ofPeople})
}

// numberOfMap is the number by which programs name a map.
func numberOfMap(fd int) (uint32, error) {
	var info struct{ kind, id uint32 }
	err := aboutObject(fd, unsafe.Pointer(&info), unsafe.Sizeof(info))
	return info.id, err
}

// withPeople is behind the names of the programs that ask the map of people.
const withPeople = "2"

func pinned(pin string) (int, error) {
	path, err := unix.BytePtrFromString(pin)
	if err != nil {
		return -1, err
	}
	file := bpfPath{path: unsafe.Pointer(path)}
	return bpf(unix.BPF_OBJ_GET, unsafe.Pointer(&file), unsafe.Sizeof(file))
}

// attached returns the numbers of the programs at the place of g. The kernel takes 64 there.
func (g guardProgram) attached(cgroup *os.File) ([]uint32, error) {
	var ids [256]uint32
	query := bpfQuery{target: uint32(cgroup.Fd()), kind: g.at, ids: unsafe.Pointer(&ids), count: uint32(len(ids))}
	if _, err := bpf(unix.BPF_PROG_QUERY, unsafe.Pointer(&query), unsafe.Sizeof(query)); err != nil { // also if there are more
		return nil, err
	}
	return slices.Clone(ids[:min(int(query.count), len(ids))]), nil
}

// tag is what the kernel says of the program.
func (g guardProgram) tag(name string) ([unix.BPF_TAG_SIZE]byte, error) {
	fd, err := g.load(name)
	if err != nil {
		return [unix.BPF_TAG_SIZE]byte{}, err
	}
	defer unix.Close(fd)
	is, err := aboutProgram(fd)
	return is.tag, err
}

type programInfo struct {
	id   uint32
	tag  [unix.BPF_TAG_SIZE]byte
	name string
	maps []uint32
}

// What a program at the place of a guard is.
const (
	isPresent = iota // as good as the guard: another process has attached it for the same map
	isBefore
	isForeign
	isUnknown
)

// compare says what another program is, for the present guard is, which asks the map of people. name is what guards are called
// there, and old the tag of one without a map, if that is known.
func (is programInfo) compare(other programInfo, name string, old [unix.BPF_TAG_SIZE]byte, known bool) int {
	switch {
	case strings.TrimSuffix(other.name, withPeople) != name:
		return isForeign
	case other.tag == is.tag && slices.Equal(other.maps, is.maps):
		return isPresent
	case other.tag == is.tag, known && other.tag == old:
		return isBefore
	case !known && other.name == name:
		return isUnknown // it may be one of before
	}
	return isForeign
}

func aboutProgram(fd int) (programInfo, error) {
	var maps [16]uint32
	info := bpfProgInfo{maps: unsafe.Pointer(&maps), countOfMaps: uint32(len(maps))}
	err := aboutObject(fd, unsafe.Pointer(&info), unsafe.Sizeof(info))
	return programInfo{info.id, info.tag, unix.ByteSliceToString(info.name[:]), slices.Clone(maps[:min(int(info.countOfMaps), len(maps))])}, err
}

// aboutObject has the kernel write into info what it says of a program or a map.
func aboutObject(fd int, info unsafe.Pointer, size uintptr) error {
	about := bpfInfo{fd: uint32(fd), size: uint32(size), info: info}
	_, err := bpf(unix.BPF_OBJ_GET_INFO_BY_FD, unsafe.Pointer(&about), unsafe.Sizeof(about))
	return err
}

// detach undoes attach.
func (g guardProgram) detach(cgroup *os.File, pin string) error {
	path, err := unix.BytePtrFromString(pin)
	if err != nil {
		return err
	}
	file := bpfPath{path: unsafe.Pointer(path)}
	fd, err := bpf(unix.BPF_OBJ_GET, unsafe.Pointer(&file), unsafe.Sizeof(file))
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	detach := bpfAttach{target: uint32(cgroup.Fd()), prog: uint32(fd), kind: g.at}
	if _, err := bpf(unix.BPF_PROG_DETACH, unsafe.Pointer(&detach), unsafe.Sizeof(detach)); err != nil {
		return err
	}
	return os.Remove(pin)
}
