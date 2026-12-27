package agent

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
)

func bpf(command int, attr unsafe.Pointer, size uintptr) (int, error) {
	fd, _, errno := unix.Syscall(unix.SYS_BPF, uintptr(command), uintptr(attr), size)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// portGuard refuses bind(2) with a port other than 0 to the users from first to last.
func portGuard(first, last int32) []bpfInsn {
	const (
		uidGid = 15 // bpf_get_current_uid_gid
		port   = 24 // user_port in struct bpf_sock_addr
	)
	return []bpfInsn{
		{code: 0xbf, regs: 0x16},                     // r6 = r1, what bind was called with
		{code: 0x85, imm: uidGid},                    // r0 = the numbers of the user and the group
		{code: 0xbc, regs: 0x00},                     // w0 = w0, that of the user
		{code: 0xa5, regs: 0x00, off: 5, imm: first}, // if r0 < first: allow
		{code: 0x25, regs: 0x00, off: 4, imm: last},  // if r0 > last: allow
		{code: 0x61, regs: 0x61, off: port},          // r1 = the port
		{code: 0x15, regs: 0x01, off: 2},             // if r1 == 0: allow
		{code: 0xb7, regs: 0x00},                     // r0 = 0, which refuses
		{code: 0x95},                                 // return
		{code: 0xb7, regs: 0x00, imm: 1},             // allow: r0 = 1
		{code: 0x95},                                 // return
	}
}

// rangeGuard refuses setsockopt(2) with IP_LOCAL_PORT_RANGE to the users from first to last. With
// a range of one port, a program that asks for port 0 gets just that one, so the kernel would no
// longer choose. The option has this level for sockets of IPv6 as well, and io_uring gets here too.
// Only a program of 32 bits does not, on a kernel of 64: the sandboxes let none run.
//
// All other calls of the whole server get here too, and must go on unchanged. That is what an optlen
// of 0 means: "optlen == 0 from BPF indicates that we should use original userspace data", says
// __cgroup_bpf_run_filter_setsockopt in kernel/bpf/cgroup.c. Without it, a value that is longer than a
// page could be refused, because the kernel shows the program only its beginning.
func rangeGuard(first, last int32) []bpfInsn {
	const (
		uidGid = 15 // bpf_get_current_uid_gid
		// Fields of struct bpf_sockopt, and what they must not be together.
		level, optname, optlen = 24, 28, 32
		ip, localPortRange     = 0, 51
	)
	return []bpfInsn{
		{code: 0xbf, regs: 0x16},                              // r6 = r1, what setsockopt was called with
		{code: 0x85, imm: uidGid},                             // r0 = the numbers of the user and the group
		{code: 0xbc, regs: 0x00},                              // w0 = w0, that of the user
		{code: 0xa5, regs: 0x00, off: 7, imm: first},          // if r0 < first: allow
		{code: 0x25, regs: 0x00, off: 6, imm: last},           // if r0 > last: allow
		{code: 0x61, regs: 0x61, off: level},                  // r1 = the level
		{code: 0x55, regs: 0x01, off: 4, imm: ip},             // if r1 != IPPROTO_IP: allow
		{code: 0x61, regs: 0x61, off: optname},                // r1 = the option
		{code: 0x55, regs: 0x01, off: 2, imm: localPortRange}, // if it is another one: allow
		{code: 0xb7, regs: 0x00},                              // r0 = 0, which refuses
		{code: 0x95},                                          // return
		{code: 0xb7, regs: 0x01},                              // allow: r1 = 0
		{code: 0x63, regs: 0x16, off: optlen},                 // optlen = 0: the value of the caller as it is, of any length
		{code: 0xb7, regs: 0x00, imm: 1},                      // r0 = 1
		{code: 0x95},                                          // return
	}
}

// socketGuard refuses socket(2) for IPv4 and IPv6 to the users from first to last, unless it is for TCP,
// UDP or ping. The kernel has put the usual protocol in the place of a 0 by then. Sockets that it makes for
// itself do not get here, so what refuses SMC is that the site cannot have the one above them.
//
// The kernel loads the module of a protocol before it asks this program. So the module can be there
// afterwards, but the site has no socket of it.
func socketGuard(first, last int32) []bpfInsn {
	const (
		uidGid                = 15 // bpf_get_current_uid_gid
		protocol              = 12 // in struct bpf_sock
		icmp, tcp, udp, icmp6 = 1, 6, 17, 58
	)
	return []bpfInsn{
		{code: 0xbf, regs: 0x16},                     // r6 = r1, the new socket
		{code: 0x85, imm: uidGid},                    // r0 = the numbers of the user and the group
		{code: 0xbc, regs: 0x00},                     // w0 = w0, that of the user
		{code: 0xa5, regs: 0x00, off: 8, imm: first}, // if r0 < first: allow
		{code: 0x25, regs: 0x00, off: 7, imm: last},  // if r0 > last: allow
		{code: 0x61, regs: 0x61, off: protocol},      // r1 = the protocol
		{code: 0x15, regs: 0x01, off: 5, imm: tcp},   // if r1 is one of these: allow
		{code: 0x15, regs: 0x01, off: 4, imm: udp},
		{code: 0x15, regs: 0x01, off: 3, imm: icmp},
		{code: 0x15, regs: 0x01, off: 2, imm: icmp6},
		{code: 0xb7, regs: 0x00},         // r0 = 0, which refuses
		{code: 0x95},                     // return
		{code: 0xb7, regs: 0x00, imm: 1}, // allow: r0 = 1
		{code: 0x95},                     // return
	}
}

// What the kernel asks before a unix socket connects, and before one sends to an address, since Linux 6.7. The package
// unix does not have these yet.
const (
	bpfCgroupUnixConnect = 49
	bpfCgroupUnixSendmsg = 50
)

// abstractGuard refuses abstract names of unix sockets to the users from first to last, as if nobody listened there:
// programs that try such a name first, such as those of X11, then take the path.
//
// The kernel shows the address to no program without type information, so this one reads it out of the memory of the
// kernel, where the second field of struct bpf_sock_addr_kern leads to it. If that is ever another one, what it reads is
// no address of a unix socket, and everything goes on as without this program: no site may lose its database over it.
// testAbstract finds that out.
func abstractGuard(first, last int32) []bpfInsn {
	const (
		uidGid, readKernel, setRetval = 15, 113, 187 // helpers
		address                       = 8            // uaddr in struct bpf_sock_addr_kern
		noListener                    = -int32(unix.ECONNREFUSED)
		abstract                      = unix.AF_UNIX // the family in two bytes, and a 0 as the first byte of the name
	)
	pointer, start := int32(-8), int32(-16) // places on the stack
	return []bpfInsn{
		{code: 0xbf, regs: 0x16},                        // r6 = r1, what connect or sendmsg was called with
		{code: 0x85, imm: uidGid},                       // r0 = the numbers of the user and the group
		{code: 0xbc, regs: 0x00},                        // w0 = w0, that of the user
		{code: 0xa5, regs: 0x00, off: 22, imm: first},   // if r0 < first: allow
		{code: 0x25, regs: 0x00, off: 21, imm: last},    // if r0 > last: allow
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
		{code: 0xb7, regs: 0x00, imm: 1},                // allow: r0 = 1
		{code: 0x95},                                    // return
	}
}

// testAbstract connects to an abstract name as the user of a site would, and returns nil if that is refused.
func testAbstract(uid int) error {
	name := "@simple-panel-guard-" + rand.Text()
	ln, err := net.Listen("unix", name)
	if err != nil {
		return err
	}
	defer ln.Close()
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	// The guard asks for the real user, which is one for each thread. The effective one stays, and with it all rights.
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
	connected := unix.Connect(fd, &unix.SockaddrUnix{Name: name})
	if err := become(0); err != nil {
		return err // nothing else may run in this thread
	}
	runtime.UnlockOSThread()
	switch {
	case connected == nil:
		return errors.New("the kernel goes on without looking at the name")
	case !errors.Is(connected, unix.ECONNREFUSED):
		return connected
	}
	return nil
}

// guardSites keeps the users of sites from opening ports and unusual sockets, wherever their processes run.
func guardSites() error {
	const cgroups, pins = "/sys/fs/cgroup", "/sys/fs/bpf"
	root, err := os.Open(cgroups)
	if err != nil {
		return err
	}
	defer root.Close()
	// If one cannot be loaded, the others count nevertheless, the most important ones first. A
	// program that a later version changes needs another name, or that of before is found and stays
	// until the next start of the server.
	attach := func(name string, g guardProgram) error {
		if err := g.attach(root, filepath.Join(pins, "simple_panel_"+name)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	bind4 := attach("bind4", guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, unix.BPF_CGROUP_INET4_BIND, portGuard(minUID, maxUID)})
	bind6 := attach("bind6", guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, unix.BPF_CGROUP_INET6_BIND, portGuard(minUID, maxUID)})
	ranged := attach("range", guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCKOPT, unix.BPF_CGROUP_SETSOCKOPT, rangeGuard(minUID, maxUID)})
	if ranged != nil {
		ranged = &rangeError{ranged}
	}
	socket := attach("socket", guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK, unix.BPF_CGROUP_INET_SOCK_CREATE, socketGuard(minUID, maxUID)})
	if socket != nil {
		socket = &socketError{unusualSockets, socket}
	}
	abstract := errors.Join(
		attach("unixconnect", guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, bpfCgroupUnixConnect, abstractGuard(minUID, maxUID)}),
		attach("unixsend", guardProgram{unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, bpfCgroupUnixSendmsg, abstractGuard(minUID, maxUID)}))
	if abstract == nil {
		abstract = testAbstract(maxUID)
	}
	if abstract != nil {
		abstract = &socketError{abstractNames, abstract}
	}
	return errors.Join(bind4, bind6, ranged, socket, abstract)
}

// guardProgram is a program for one kind of system call, which kind and at say.
type guardProgram struct {
	kind, at uint32
	insns    []bpfInsn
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
		var log [4096]byte
		license := [13]byte([]byte("Dual MIT/GPL\x00")) // the kernel lets only these read its memory
		load := bpfLoad{
			kind: g.kind, attachType: g.at, count: uint32(len(g.insns)),
			insns: unsafe.Pointer(&g.insns[0]), license: unsafe.Pointer(&license),
			logLevel: 1, logSize: uint32(len(log)), log: unsafe.Pointer(&log),
		}
		copy(load.name[:], strings.TrimPrefix(filepath.Base(pin), "simple_panel_")) // 15 characters at most
		if fd, err = bpf(unix.BPF_PROG_LOAD, unsafe.Pointer(&load), unsafe.Sizeof(load)); err != nil {
			text, _, _ := bytes.Cut(log[:], []byte{0})
			return fmt.Errorf("load: %w %s", err, bytes.TrimSpace(text))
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
		return nil // it is attached already, by the agent that has loaded it
	}
	return err
}
