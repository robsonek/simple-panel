package agent

import (
	"encoding/binary"
	"fmt"
)

// sshFilter has the rules for system calls of SSH sessions, for seccomp(2) in the form that
// bubblewrap reads. PHP and cron jobs have the same ones from RestrictNamespaces,
// RestrictAddressFamilies, SystemCallArchitectures and SystemCallFilter in sandbox.tmpl. bubblewrap
// itself makes its namespaces before they count.
const sshFilter = configDir + "/ssh/filter"

// systemCalls are the numbers of those that the rules are about.
type systemCalls struct {
	arch                                              uint32 // of linux/audit.h
	socket, setsockopt, clone, unshare, setns, clone3 uint32
	ioUring                                           uint32 // io_uring_setup
	x32                                               bool   // there are calls of another interface with the same arch
}

var callsOf = map[string]systemCalls{
	"amd64": {arch: 0xC000003E, socket: 41, setsockopt: 54, clone: 56, unshare: 272, setns: 308, clone3: 435, ioUring: 425, x32: true},
	"arm64": {arch: 0xC00000B7, socket: 198, setsockopt: 208, clone: 220, unshare: 97, setns: 268, clone3: 435, ioUring: 425},
}

// Codes of the classic BPF, see linux/filter.h, and answers of seccomp.
const (
	cbpfLoad    = 0x20 // a word of struct seccomp_data
	cbpfReturn  = 0x06
	cbpfEqual   = 0x15
	cbpfAtLeast = 0x35
	cbpfAnyBit  = 0x45

	seccompAllow = 0x7fff0000
	seccompErrno = 0x00050000 // and the number of the error

	eperm, enosys, eafnosupport = 1, 38, 97
)

type cbpfInsn struct {
	code    uint16
	yes, no uint8 // how many to skip
	k       uint32
}

// callFilter returns the filter for the machine that goarch names.
func callFilter(goarch string) ([]byte, error) {
	calls, ok := callsOf[goarch]
	if !ok {
		return nil, fmt.Errorf("no system calls are known for %s", goarch)
	}
	const number, arch = 0, 4
	argument := func(i uint32) uint32 { return 16 + 8*i } // its lower half, which is all that these look at
	refuse := func(errno uint32) cbpfInsn { return cbpfInsn{code: cbpfReturn, k: seccompErrno | errno} }
	allow := cbpfInsn{code: cbpfReturn, k: seccompAllow}

	// Every kind of namespace, for clone(2). unshare(2) also knows that of time.
	const namespaces, timeNamespace = 0x7E020000, 0x80
	anyOf := func(bits uint32) []cbpfInsn {
		return []cbpfInsn{{code: cbpfLoad, k: argument(0)}, {code: cbpfAnyBit, no: 1, k: bits}, refuse(eperm), allow}
	}
	program := []cbpfInsn{
		{code: cbpfLoad, k: arch},
		{code: cbpfEqual, yes: 1, k: calls.arch},
		refuse(eperm),
		{code: cbpfLoad, k: number},
	}
	if calls.x32 {
		program = append(program, cbpfInsn{code: cbpfAtLeast, no: 1, k: 0x40000000}, refuse(eperm))
	}
	for _, rule := range []struct {
		call uint32
		then []cbpfInsn // all of them end with an answer
	}{
		{calls.socket, []cbpfInsn{ // AF_UNIX, AF_INET, AF_INET6, AF_NETLINK
			{code: cbpfLoad, k: argument(0)},
			{code: cbpfEqual, yes: 4, k: 1}, {code: cbpfEqual, yes: 3, k: 2}, {code: cbpfEqual, yes: 2, k: 10}, {code: cbpfEqual, yes: 1, k: 16},
			refuse(eafnosupport), allow,
		}},
		{calls.setsockopt, []cbpfInsn{ // IPPROTO_IP, IP_LOCAL_PORT_RANGE, see rangeGuard
			{code: cbpfLoad, k: argument(1)}, {code: cbpfEqual, no: 3, k: 0},
			{code: cbpfLoad, k: argument(2)}, {code: cbpfEqual, no: 1, k: 51},
			refuse(eperm), allow,
		}},
		{calls.clone, anyOf(namespaces)},
		{calls.unshare, anyOf(namespaces | timeNamespace)},
		{calls.setns, []cbpfInsn{refuse(eperm)}},
		// Its flags are in memory, where no filter can look. Without it, programs use clone.
		{calls.clone3, []cbpfInsn{refuse(enosys)}},
		// It makes sockets, and more, that no filter sees. Programs that use it go on without.
		{calls.ioUring, []cbpfInsn{refuse(enosys)}},
	} {
		program = append(program, cbpfInsn{code: cbpfEqual, no: uint8(len(rule.then)), k: rule.call})
		program = append(program, rule.then...)
	}
	program = append(program, allow)

	var data []byte
	for _, insn := range program {
		data = binary.LittleEndian.AppendUint16(data, insn.code)
		data = append(data, insn.yes, insn.no)
		data = binary.LittleEndian.AppendUint32(data, insn.k)
	}
	return data, nil
}
