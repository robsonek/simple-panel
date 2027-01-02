package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

var ofSites = guarded{first: minUID, last: maxUID}

// verdictOf runs a program as the kernel does, for a user and with what the kernel shows it. It returns r0, and leaves in
// shown what the program has written there.
func verdictOf(t *testing.T, program []bpfInsn, uid uint32, shown []byte) uint64 {
	t.Helper()
	return verdictIn(t, program, 77, uid, shown)
}

// verdictIn is verdictOf for somebody in this group.
func verdictIn(t *testing.T, program []bpfInsn, gid, uid uint32, shown []byte) uint64 {
	t.Helper()
	var r [11]uint64
	stack := bytes.Repeat([]byte{0xff}, 512) // what is left of others
	const context, bottom = 1 << 40, 1 << 41 // the addresses of shown and of the stack
	r[1], r[10] = context, bottom+uint64(len(stack))
	at := func(address uint64, off int16) []byte {
		memory, i := shown, int64(address)-context+int64(off)
		if address >= bottom {
			memory, i = stack, int64(address)-bottom+int64(off)
		}
		if i < 0 || i+4 > int64(len(memory)) {
			t.Fatalf("reads or writes at %d", i)
		}
		return memory[i:]
	}
	failed := int32(0)
	for pc := 0; pc < len(program); pc++ {
		insn := program[pc]
		to, from := &r[insn.regs&15], r[insn.regs>>4]
		jump := false
		switch insn.code {
		case 0xbf:
			*to = from
		case 0xbc:
			*to = from & 0xffffffff
		case 0xb7:
			*to = uint64(int64(insn.imm))
		case 0x85:
			answer := uint64(0)
			switch insn.imm {
			case 15:
				answer = uint64(gid)<<32 | uint64(uid)
			case 113: // reads r2 bytes of the memory of the kernel, which is all in shown here
				if from := int64(r[3]) - context; from < 0 || from+int64(r[2]) > int64(len(shown)) {
					answer = 1<<64 - 14
				} else {
					copy(at(r[1], 0), shown[from:from+int64(r[2])])
				}
			case 187:
				failed = int32(r[1])
			default:
				t.Fatalf("calls %d", insn.imm)
			}
			r = [11]uint64{0: answer, 6: r[6], 7: r[7], 10: r[10]} // a call takes r1 to r5
		case 0x07:
			*to += uint64(int64(insn.imm))
		case 0x0f:
			*to += from
		case 0x77:
			*to >>= insn.imm
		case 0xdc:
			two := make([]byte, 2)
			binary.NativeEndian.PutUint16(two, uint16(*to))
			*to = uint64(binary.BigEndian.Uint16(two))
		case 0x18:
			if insn.regs>>4 != 1 || program[pc+1] != (bpfInsn{}) {
				t.Fatal("takes no map there")
			}
			*to = uint64(insn.imm)
			pc++
		case 0x62:
			binary.NativeEndian.PutUint32(at(*to, insn.off), uint32(insn.imm))
		case 0x79:
			*to = binary.NativeEndian.Uint64(at(from, insn.off))
		case 0x7b:
			binary.NativeEndian.PutUint64(at(*to, insn.off), from)
		case 0x61:
			*to = uint64(binary.NativeEndian.Uint32(at(from, insn.off)))
		case 0x63:
			binary.NativeEndian.PutUint32(at(*to, insn.off), uint32(from))
		case 0xa5:
			jump = *to < uint64(int64(insn.imm))
		case 0x25:
			jump = *to > uint64(int64(insn.imm))
		case 0x15:
			jump = *to == uint64(int64(insn.imm))
		case 0x55:
			jump = *to != uint64(int64(insn.imm))
		case 0x5d:
			jump = *to != from
		case 0x95:
			if failed != 0 && r[0] == 0 {
				return uint64(-failed) // the error, in the place of the usual one
			}
			return r[0]
		default:
			t.Fatalf("instruction %#x", insn.code)
		}
		if jump {
			pc += int(insn.off)
		}
	}
	t.Fatal("the program has no end")
	return 0
}

func TestWhichSocketsASiteCanHave(t *testing.T) {
	program := socketGuard(ofSites)
	for name, tt := range map[string]struct {
		protocol uint32
		allowed  bool
	}{
		"TCP": {6, true}, "UDP": {17, true}, "ping": {1, true}, "ping for IPv6": {58, true},
		"none": {0, false}, "SCTP": {132, false}, "DCCP": {33, false}, "UDP-Lite": {136, false}, "L2TP": {115, false}, "raw": {255, false},
		"SMC": {256, false}, "MPTCP": {262, false}, "TCP and more": {256 + 6, false}, "TCP in the wrong half": {6 << 16, false},
	} {
		for _, uid := range []uint32{0, 33, minUID - 1, minUID, minUID + 5, maxUID, maxUID + 1, 65534, 1<<32 - 1} {
			ofSite := uid >= minUID && uid <= maxUID
			socket := make([]byte, 80) // struct bpf_sock
			binary.NativeEndian.PutUint32(socket[4:], 2)
			binary.NativeEndian.PutUint32(socket[8:], 6) // the kind must not be taken for the protocol
			binary.NativeEndian.PutUint32(socket[12:], tt.protocol)
			if got, want := verdictOf(t, program, uid, socket), tt.allowed || !ofSite; got > 1 || got == 1 != want {
				t.Errorf("%s for user %d: %d", name, uid, got)
			}
		}
	}
}

func TestWhichPortsASiteCanHave(t *testing.T) {
	for _, uid := range []uint32{0, minUID - 1, minUID, maxUID, maxUID + 1} {
		ofSite := uid >= minUID && uid <= maxUID
		for _, port := range []uint32{0, 80, 40000} {
			address := make([]byte, 64) // struct bpf_sock_addr
			binary.NativeEndian.PutUint32(address[24:], port)
			if got, want := verdictOf(t, portGuard(ofSites), uid, address), port == 0 || !ofSite; got > 1 || got == 1 != want {
				t.Errorf("port %d for user %d: %d", port, uid, got)
			}
		}
		for option, refused := range map[[2]uint32]bool{{0, 51}: true, {0, 24}: false, {6, 51}: false} {
			call := make([]byte, 40) // struct bpf_sockopt
			binary.NativeEndian.PutUint32(call[24:], option[0])
			binary.NativeEndian.PutUint32(call[28:], option[1])
			binary.NativeEndian.PutUint32(call[32:], 9000)
			got, want := verdictOf(t, rangeGuard(ofSites), uid, call), !refused || !ofSite
			if got > 1 || got == 1 != want || got == 1 && binary.NativeEndian.Uint32(call[32:]) != 0 {
				t.Errorf("option %v for user %d: %d, length %d", option, uid, got, binary.NativeEndian.Uint32(call[32:]))
			}
		}
	}
}

// The PostgreSQL of a site can have the port with the number of the site, and nobody else can, not even another program of it.
func TestWhichPortPostgresCanHave(t *testing.T) {
	const tcp, udp = 6, 17
	for _, tt := range []struct {
		gid, uid, port, protocol uint32
		allowed                  bool
	}{
		{postgresID, minUID + 1, minUID + 1, tcp, true},
		{postgresID, maxUID - 1, maxUID - 1, tcp, true},
		{postgresID, minUID + 1, 0, tcp, true},
		{postgresID, minUID + 1, minUID + 1, udp, false},
		{postgresID, minUID + 1, minUID + 2, tcp, false},
		{postgresID, minUID + 1, 5432, tcp, false},
		{minUID + 1, minUID + 1, minUID + 1, tcp, false},
		{0, minUID + 1, minUID + 1, tcp, false},
	} {
		address := make([]byte, 64) // struct bpf_sock_addr
		port := make([]byte, 4)
		binary.BigEndian.PutUint16(port, uint16(tt.port))
		copy(address[24:], port)
		binary.NativeEndian.PutUint32(address[36:], tt.protocol)
		if got := verdictIn(t, portGuard(ofSites), tt.gid, tt.uid, address); got > 1 || got == 1 != tt.allowed {
			t.Errorf("%+v: %d", tt, got)
		}
	}
}

func TestWhichNamesASiteCanConnectTo(t *testing.T) {
	const context, refused = 1 << 40, uint64(syscall.ECONNREFUSED)
	for name, tt := range map[string]struct {
		address string // struct sockaddr_un
		at      uint64 // where the kernel says that it is
		refused bool
	}{
		"a path":            {"\x01\x00/run/mysqld/mysqld.sock\x00", context + 48, false},
		"an abstract name":  {"\x01\x00\x00/tmp/.X11-unix/X77", context + 48, true},
		"another family":    {"\x02\x00\x00\x50\x7f\x00\x00\x01", context + 48, false},
		"a kernel to come":  {"\x01\x00\x00x", 7, false}, // what is there is no address
		"and one with more": {"\x01\x00\x00x", context + 16, false},
	} {
		for _, uid := range []uint32{0, 33, minUID - 1, minUID, maxUID, maxUID + 1} {
			call := make([]byte, 96) // struct bpf_sock_addr_kern, and the address behind it
			binary.NativeEndian.PutUint64(call[8:], tt.at)
			copy(call[48:], tt.address)
			want := uint64(1)
			if tt.refused && uid >= minUID && uid <= maxUID {
				want = refused
			}
			if got := verdictOf(t, abstractGuard(ofSites), uid, call); got != want {
				t.Errorf("%s for user %d: %d, want %d", name, uid, got, want)
			}
			if got := verdictOf(t, abstractGuard(ofSites), uid, call[:8]); got != 1 { // not even the place can be read
				t.Errorf("without an address, for user %d: %d", uid, got)
			}
		}
	}
}

// A signal that waits makes the kernel give up, which says nothing about the program. Whatever else it says counts at once.
func TestAProgramIsLoadedAgainAfterASignal(t *testing.T) {
	for name, tt := range map[string]struct {
		answers []error // the last one stays
		takes   time.Duration
		calls   int
		err     error
	}{
		"at once":               {[]error{nil}, 0, 1, nil},
		"after two signals":     {[]error{unix.EAGAIN, unix.EAGAIN, nil}, 0, 3, nil},
		"refused":               {[]error{unix.EPERM, nil}, 0, 1, unix.EPERM},
		"refused after one":     {[]error{unix.EAGAIN, unix.EINVAL, nil}, 0, 2, unix.EINVAL},
		"signals without end":   {[]error{unix.EAGAIN}, 0, loadTries, unix.EAGAIN},
		"no time for all tries": {[]error{unix.EAGAIN}, loadTime / 4, 4, unix.EAGAIN},
	} {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			fd, err := loadAgain(func() (int, error) {
				time.Sleep(tt.takes)
				answer := tt.answers[min(calls, len(tt.answers)-1)]
				if calls++; answer != nil {
					return -1, answer
				}
				return 7, nil
			})
			if calls != tt.calls || !errors.Is(err, tt.err) || (err == nil) != (fd == 7) {
				t.Errorf("%s: %d calls, %d, %v", name, calls, fd, err)
			}
		})
	}
}

// A path that is refused is never taken for an abstract name.
func TestWhatATrialSays(t *testing.T) {
	path := unixTargets{}.both(func(string) error { return unix.ECONNREFUSED })
	for name, tt := range map[string]struct {
		err     error
		refused bool
	}{"works": {nil, false}, "refused": {unix.ECONNREFUSED, true}, "something else": {unix.ENOBUFS, false}, "a path": {path, false}} {
		if got := refused(tt.err, unix.ECONNREFUSED); (got == nil) != tt.refused {
			t.Errorf("%s: %v", name, got)
		}
	}
	if !errors.Is(refused(path, unix.ECONNREFUSED), errPathRefused) {
		t.Errorf("a refused path: %v", path)
	}
}
