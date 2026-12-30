package agent

import (
	"bytes"
	"encoding/binary"
	"slices"
	"syscall"
	"testing"
)

// netlink makes a message of the kernel.
func netlink(kind uint16, data []byte) []byte {
	var b bytes.Buffer
	length := uint32(syscall.SizeofNlMsghdr + len(data))
	for _, field := range []any{length, kind, uint16(0), uint32(1), uint32(0), data} {
		binary.Write(&b, binary.NativeEndian, field)
	}
	return append(b.Bytes(), make([]byte, (4-len(data)%4)%4)...)
}

func routeTo(kind, family, bits byte, destination ...byte) []byte {
	data := []byte{family, bits, 0, 0, 255, 2, 254, kind, 0, 0, 0, 0}
	if len(destination) > 0 {
		data = binary.NativeEndian.AppendUint16(data, uint16(syscall.SizeofRtAttr+len(destination)))
		data = binary.NativeEndian.AppendUint16(data, syscall.RTA_DST)
		data = append(data, destination...)
	}
	return netlink(syscall.RTM_NEWROUTE, data)
}

func TestLocalRoutes(t *testing.T) {
	done := netlink(syscall.NLMSG_DONE, make([]byte, 4))
	six := append([]byte{0x20, 1, 0xd, 0xb8}, make([]byte, 11)...)
	routes := slices.Concat(
		routeTo(syscall.RTN_LOCAL, syscall.AF_INET, 8, 127, 0, 0, 0),
		routeTo(syscall.RTN_UNICAST, syscall.AF_INET, 24, 192, 0, 2, 0),
		routeTo(syscall.RTN_BROADCAST, syscall.AF_INET, 32, 192, 0, 2, 255),
		routeTo(syscall.RTN_LOCAL, syscall.AF_INET, 32, 192, 0, 2, 7),
		routeTo(syscall.RTN_UNICAST, syscall.AF_INET, 0),
		routeTo(syscall.RTN_LOCAL, syscall.AF_INET6, 128, append(six, 7)...),
	)
	own, err := localRoutes(append(slices.Clone(routes), done...))
	var got []string
	for _, network := range own {
		got = append(got, network.String())
	}
	if want := []string{"127.0.0.0/8", "192.0.2.7/32", "2001:db8::7/128"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
	// Whatever is not certain is an error, and never fewer addresses.
	for name, data := range map[string][]byte{
		"nothing": nil, "no end": routes, "only the end": done, "cut off": append(slices.Clone(routes[:len(routes)-6]), done...),
		"an error":          netlink(syscall.NLMSG_ERROR, []byte{0xff, 0xff, 0xff, 0xff}),
		"an odd address":    append(routeTo(syscall.RTN_LOCAL, syscall.AF_INET, 32, 192, 0, 2), done...),
		"too long a prefix": append(routeTo(syscall.RTN_LOCAL, syscall.AF_INET, 33, 192, 0, 2, 7), done...),
	} {
		if own, err := localRoutes(data); err == nil {
			t.Errorf("%s: %v", name, own)
		}
	}
}
