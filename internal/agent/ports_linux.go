package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// guardPorts keeps the users of sites from opening ports, wherever their processes run.
func guardPorts() error {
	const cgroups, pins = "/sys/fs/cgroup", "/sys/fs/bpf"
	root, err := os.Open(cgroups)
	if err != nil {
		return err
	}
	defer root.Close()
	for name, kind := range map[string]uint32{"bind4": unix.BPF_CGROUP_INET4_BIND, "bind6": unix.BPF_CGROUP_INET6_BIND} {
		if err := guardBind(root, filepath.Join(pins, "simple_panel_"+name), kind); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// guardBind attaches the program for one kind of address to all processes. It stays
// until the system is restarted. The file at pin is how a later agent finds it again.
func guardBind(cgroup *os.File, pin string, kind uint32) error {
	path, err := unix.BytePtrFromString(pin)
	if err != nil {
		return err
	}
	file := bpfPath{path: unsafe.Pointer(path)}
	fd, err := bpf(unix.BPF_OBJ_GET, unsafe.Pointer(&file), unsafe.Sizeof(file))
	loaded := errors.Is(err, fs.ErrNotExist)
	if loaded {
		var log [4096]byte
		insns, license := portGuard(minUID, maxUID), [4]byte{'M', 'I', 'T'}
		load := bpfLoad{
			kind: unix.BPF_PROG_TYPE_CGROUP_SOCK_ADDR, attachType: kind, count: uint32(len(insns)),
			insns: unsafe.Pointer(&insns[0]), license: unsafe.Pointer(&license),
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
	attach := bpfAttach{target: uint32(cgroup.Fd()), prog: uint32(fd), kind: kind, flags: unix.BPF_F_ALLOW_MULTI}
	_, err = bpf(unix.BPF_PROG_ATTACH, unsafe.Pointer(&attach), unsafe.Sizeof(attach))
	if errors.Is(err, unix.EINVAL) && !loaded {
		return nil // it is attached already, by the agent that has loaded it
	}
	return err
}
