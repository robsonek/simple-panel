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
