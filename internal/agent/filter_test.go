package agent

import (
	"encoding/binary"
	"strings"
	"testing"
)

// answerOf runs a filter as the kernel does, for a system call with these arguments.
func answerOf(t *testing.T, filter []byte, arch, number uint32, args ...uint64) uint32 {
	t.Helper()
	data := make([]byte, 64)
	binary.LittleEndian.PutUint32(data, number)
	binary.LittleEndian.PutUint32(data[4:], arch)
	for i, arg := range args {
		binary.LittleEndian.PutUint64(data[16+8*i:], arg)
	}
	a := uint32(0)
	for at := 0; at < len(filter); at += 8 {
		insn := filter[at : at+8]
		k := binary.LittleEndian.Uint32(insn[4:])
		is := false
		switch binary.LittleEndian.Uint16(insn) {
		case cbpfLoad:
			a = binary.LittleEndian.Uint32(data[k:])
			continue
		case cbpfReturn:
			return k
		case cbpfEqual:
			is = a == k
		case cbpfAtLeast:
			is = a >= k
		case cbpfAnyBit:
			is = a&k != 0
		default:
			t.Fatalf("instruction %x", insn)
		}
		if is {
			at += 8 * int(insn[2])
		} else {
			at += 8 * int(insn[3])
		}
	}
	t.Fatal("the filter has no end")
	return 0
}

func TestCallsOfSSHSessions(t *testing.T) {
	const refused, unknown, noFamily = seccompErrno | eperm, seccompErrno | enosys, seccompErrno | eafnosupport
	for goarch, calls := range callsOf {
		filter, err := callFilter(goarch)
		if err != nil {
			t.Fatal(err)
		}
		for name, tt := range map[string]struct {
			number uint32
			args   []uint64
			want   uint32
		}{
			"read":                     {1000, nil, seccompAllow},
			"unix":                     {calls.socket, []uint64{1, 1, 0}, seccompAllow},
			"IPv4":                     {calls.socket, []uint64{2, 1, 0}, seccompAllow},
			"IPv6":                     {calls.socket, []uint64{10, 2, 0}, seccompAllow},
			"netlink":                  {calls.socket, []uint64{16, 3, 0}, seccompAllow},
			"packet":                   {calls.socket, []uint64{17, 3, 0}, noFamily},
			"the crypto of the kernel": {calls.socket, []uint64{38, 5, 0}, noFamily},
			"a range of ports":         {calls.setsockopt, []uint64{3, 0, 51}, refused},
			"another option":           {calls.setsockopt, []uint64{3, 0, 24}, seccompAllow},
			"another level":            {calls.setsockopt, []uint64{3, 6, 51}, seccompAllow},
			"a thread":                 {calls.clone, []uint64{0x3d0f00}, seccompAllow},
			"a process":                {calls.clone, []uint64{17}, seccompAllow},
			"a user namespace":         {calls.clone, []uint64{0x10000011}, refused},
			"unshare files":            {calls.unshare, []uint64{0x400}, seccompAllow},
			"unshare the network":      {calls.unshare, []uint64{0x40000000}, refused},
			"unshare the time":         {calls.unshare, []uint64{0x80}, refused},
			"setns":                    {calls.setns, []uint64{3, 0}, refused},
			"io_uring":                 {calls.ioUring, []uint64{8}, unknown},
			"clone3":                   {calls.clone3, nil, unknown},
		} {
			if got := answerOf(t, filter, calls.arch, tt.number, tt.args...); got != tt.want {
				t.Errorf("%s, %s: %#x, want %#x", goarch, name, got, tt.want)
			}
		}
		if got := answerOf(t, filter, 0x40000003, 1000); got != refused { // of 32 bits
			t.Errorf("%s: another interface: %#x", goarch, got)
		}
		if got := answerOf(t, filter, calls.arch, 0x40000000|1000); (got == refused) != calls.x32 {
			t.Errorf("%s: x32: %#x", goarch, got)
		}
	}
	if !strings.Contains(string(sshSessionData), "--seccomp 5") || !strings.Contains(string(sshSessionData), "exec 5<"+sshFilter) {
		t.Error("the sessions do not use it")
	}
}
