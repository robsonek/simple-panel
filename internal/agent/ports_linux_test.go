package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The programs of the tests below ask this map, of which people is the entry.
const mapOfPeople = 5

var (
	ofSites = guarded{first: minUID, last: maxUID, people: mapOfPeople}
	people  = make([]byte, maxUID-minUID+1)
)

// verdictOf runs a program as the kernel does, for a user and with what the kernel shows it. It returns r0, and leaves in
// shown what the program has written there.
func verdictOf(t *testing.T, program []bpfInsn, uid uint32, shown []byte) uint64 {
	t.Helper()
	var r [11]uint64
	stack := bytes.Repeat([]byte{0xff}, 512)                 // what is left of others
	const context, bottom, entry = 1 << 40, 1 << 41, 1 << 42 // the addresses of shown, of the stack and of the map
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
			case 1:
				if key := binary.NativeEndian.Uint32(at(r[2], 0)); r[1] != mapOfPeople || key != 0 {
					t.Fatalf("asks the map %d for the entry %d", r[1], key)
				}
				answer = entry
				if people == nil {
					answer = 0
				}
			case 15:
				answer = 77<<32 | uint64(uid) // 77 is the group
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
		case 0x18:
			if insn.regs>>4 != 1 || program[pc+1] != (bpfInsn{}) {
				t.Fatal("takes no map there")
			}
			*to = uint64(insn.imm)
			pc++
		case 0x62:
			binary.NativeEndian.PutUint32(at(*to, insn.off), uint32(insn.imm))
		case 0x71:
			i := int64(from) - entry
			if i < 0 || i >= int64(len(people)) {
				t.Fatalf("reads the map at %d", i)
			}
			*to = uint64(people[i])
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

// Whoever is no site but has such a number is let alone, and nobody else is because of him.
func TestTheKernelLetsPeopleAlone(t *testing.T) {
	bind := make([]byte, 64)
	binary.NativeEndian.PutUint32(bind[24:], 80)
	option := make([]byte, 40)
	binary.NativeEndian.PutUint32(option[28:], 51)
	socket := make([]byte, 80)
	binary.NativeEndian.PutUint32(socket[12:], 132)
	call := make([]byte, 96)
	binary.NativeEndian.PutUint64(call[8:], 1<<40+48)
	copy(call[48:], "\x01\x00\x00x")
	before := people
	defer func() { people = before }()
	for name, guard := range map[string]struct {
		program func(guarded) []bpfInsn
		shown   []byte
		refused uint64
	}{"port": {portGuard, bind, 0}, "range": {rangeGuard, option, 0}, "socket": {socketGuard, socket, 0}, "name": {abstractGuard, call, uint64(syscall.ECONNREFUSED)}} {
		ask := func(g guarded, uid uint32) uint64 {
			return verdictOf(t, guard.program(g), uid, bytes.Clone(guard.shown))
		}
		for _, person := range []uint32{minUID, minUID + 1, maxUID} {
			people = make([]byte, maxUID-minUID+1)
			people[person-minUID] = 1
			for _, uid := range []uint32{minUID, minUID + 1, minUID + 2, maxUID - 1, maxUID} {
				want := guard.refused
				if uid == person {
					want = 1
				}
				if got := ask(ofSites, uid); got != want {
					t.Errorf("%s: with the person %d, the user %d gets %d", name, person, uid, got)
				}
			}
		}
		// Without an answer, and without a map, everybody there is a site.
		people = nil
		for _, g := range []guarded{ofSites, {first: minUID, last: maxUID, people: -1}} {
			if got := ask(g, minUID); got != guard.refused {
				t.Errorf("%s: without people, a site gets %d", name, got)
			}
			if got := ask(g, minUID-1); got != 1 {
				t.Errorf("%s: without people, somebody else gets %d", name, got)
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

// What the kernel fills in has to lie where the kernel writes it, see struct bpf_prog_info and union bpf_attr in linux/bpf.h.
func TestWhereTheKernelWrites(t *testing.T) {
	var info bpfProgInfo
	var query bpfQuery
	for name, tt := range map[string][2]uintptr{
		"id": {unsafe.Offsetof(info.id), 4}, "tag": {unsafe.Offsetof(info.tag), 8}, "nr_map_ids": {unsafe.Offsetof(info.countOfMaps), 52}, "map_ids": {unsafe.Offsetof(info.maps), 56},
		"name": {unsafe.Offsetof(info.name), 64}, "size": {unsafe.Sizeof(info), 80},
		"prog_ids": {unsafe.Offsetof(query.ids), 16}, "prog_cnt": {unsafe.Offsetof(query.count), 24}, "revision": {unsafe.Offsetof(query.revision), 56}, "size of query": {unsafe.Sizeof(query), 64},
		"info": {unsafe.Offsetof(bpfInfo{}.info), 8}, "size of info": {unsafe.Sizeof(bpfInfo{}), 16},
	} {
		if tt[0] != tt[1] {
			t.Errorf("%s is at %d and not at %d", name, tt[0], tt[1])
		}
	}
}

// Without the map of people, the programs have to stay as they are, or those that another version has left are not known by
// their tag.
func TestGuardsWithoutPeopleAreThoseOfBefore(t *testing.T) {
	const last = maxUID
	plain := guarded{first: minUID, last: last, people: -1}
	want := []bpfInsn{
		{code: 0xbf, regs: 0x16}, {code: 0x85, imm: 15}, {code: 0xbc}, {code: 0xa5, off: 5, imm: minUID}, {code: 0x25, off: 4, imm: last},
		{code: 0x61, regs: 0x61, off: 24}, {code: 0x15, regs: 0x01, off: 2}, {code: 0xb7}, {code: 0x95}, {code: 0xb7, imm: 1}, {code: 0x95},
	}
	if got := portGuard(plain); !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
}

// Only what is for certain one of before may be taken away: never one that asks the present map, which another process may just have
// attached, and none that is only called the same.
func TestWhichProgramsAreGuardsOfBefore(t *testing.T) {
	present, old, other := [8]byte{1}, [8]byte{2}, [8]byte{3}
	is := programInfo{1, present, "bind42", []uint32{7}}
	for name, tt := range map[string]struct {
		other programInfo
		known bool
		want  int
	}{
		"attached by another process": {programInfo{2, present, "bind42", []uint32{7}}, true, isPresent},
		"with a map that is gone":     {programInfo{2, present, "bind42", []uint32{6}}, true, isBefore},
		"without the map":             {programInfo{2, old, "bind4", nil}, true, isBefore},
		"maybe without the map":       {programInfo{2, old, "bind4", nil}, false, isUnknown},
		"only called the same":        {programInfo{2, other, "bind4", nil}, true, isForeign},
		"with the same tag":           {programInfo{2, present, "stranger", []uint32{6}}, true, isForeign},
		"something else":              {programInfo{2, other, "", nil}, false, isForeign},
	} {
		if got := is.compare(tt.other, "bind4", old, tt.known); got != tt.want {
			t.Errorf("%s: %d, want %d", name, got, tt.want)
		}
	}
}
