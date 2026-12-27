package notify

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// rulePort is LANDLOCK_RULE_NET_PORT.
const rulePort = 2

// OnlyPorts keeps this process from connecting to any other TCP port and from listening at one, for good. The addresses
// cannot be limited like that: the name server and even the mail server can be at a private one.
func OnlyPorts(ports ...int) error {
	if err := onlyPlainSockets(); err != nil {
		return err
	}
	set := struct{ files, network uint64 }{network: unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&set)), unsafe.Sizeof(set), 0)
	if errno != 0 {
		return fmt.Errorf("the kernel knows no limits for ports: %w", errno)
	}
	defer unix.Close(int(fd))
	for _, port := range ports {
		rule := struct{ access, port uint64 }{unix.LANDLOCK_ACCESS_NET_CONNECT_TCP, uint64(port)}
		if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, rulePort, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 {
			return fmt.Errorf("the port %d: %w", port, errno)
		}
	}
	// For every thread of the program, which Go starts as it likes.
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return fmt.Errorf("the limit for ports is refused: %w", errno)
	}
	return nil
}

// onlyPlainSockets refuses all protocols but TCP and UDP. The limit of the kernel for ports only sees TCP, and MPTCP goes
// on as that with whoever does not know it. Go does without if it is refused. The unit has to refuse io_uring, which
// makes sockets that no filter sees.
func onlyPlainSockets() error {
	const (
		number, protocol = 0, 16 + 2*8 // where the number of the call and its third argument are, see seccomp(2)
		load             = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		equal            = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		end              = unix.BPF_RET | unix.BPF_K
	)
	filter := []unix.SockFilter{
		{Code: load, K: number},
		{Code: equal, K: unix.SYS_SOCKET, Jf: 5},
		{Code: load, K: protocol},
		{Code: equal, K: 0, Jt: 3}, // the usual one of its kind, such as a unix socket
		{Code: equal, K: unix.IPPROTO_TCP, Jt: 2},
		{Code: equal, K: unix.IPPROTO_UDP, Jt: 1},
		{Code: end, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPROTONOSUPPORT)},
		{Code: end, K: unix.SECCOMP_RET_ALLOW},
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program))); errno != 0 {
		return fmt.Errorf("the kernel takes no filter for sockets: %w", errno)
	}
	return nil
}
