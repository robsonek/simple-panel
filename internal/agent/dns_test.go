package agent

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// bothOnOnePort listens over UDP and TCP at the same port. The kernel only looks for one that is free for the first of them, and
// somebody else can have the other.
func bothOnOnePort(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	for tries := 1; ; tries++ {
		udp, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { udp.Close() }) // also of one that is not used, so that the next is another port
		tcp, err := net.Listen("tcp", udp.LocalAddr().String())
		if err == nil {
			t.Cleanup(func() { tcp.Close() })
			return udp, tcp
		}
		if !errors.Is(err, syscall.EADDRINUSE) || tries == 20 {
			t.Fatal(err)
		}
	}
}

// dnsServer answers over UDP and TCP on a port of its own. The answers to UDP
// are cut off for names that begin with "long".
func dnsServer(t *testing.T, answer func(q dnsmessage.Question) (dnsmessage.RCode, []dnsmessage.Resource)) {
	t.Helper()
	udp, tcp := bothOnOnePort(t)
	_, port, _ := net.SplitHostPort(udp.LocalAddr().String())
	old := dnsPort
	dnsPort = port
	t.Cleanup(func() { dnsPort = old })

	reply := func(query []byte, overUDP bool) []byte {
		var m dnsmessage.Message
		if err := m.Unpack(query); err != nil {
			t.Error(err)
			return nil
		}
		m.Response = true
		m.RCode, m.Answers = answer(m.Questions[0])
		if overUDP && strings.HasPrefix(m.Questions[0].Name.String(), "long") {
			m.Truncated, m.Answers = true, nil
		}
		data, err := m.Pack()
		if err != nil {
			t.Error(err)
		}
		return data
	}
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			// An answer to another question, as an attacker might send it, comes first.
			forged := slices.Clone(buf[:n])
			forged[0] ^= 0xff
			udp.WriteTo(reply(forged, true), from)
			udp.WriteTo(reply(buf[:n], true), from)
		}
	}()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			var size [2]byte
			io.ReadFull(conn, size[:])
			query := make([]byte, binary.BigEndian.Uint16(size[:]))
			io.ReadFull(conn, query)
			data := reply(query, false)
			conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(data))), data...))
			conn.Close()
		}
	}()
}

func record(q dnsmessage.Question, address string) dnsmessage.Resource {
	header := dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: dnsmessage.ClassINET, TTL: 60}
	addr := netip.MustParseAddr(address)
	if addr.Is4() {
		return dnsmessage.Resource{Header: header, Body: &dnsmessage.AResource{A: addr.As4()}}
	}
	return dnsmessage.Resource{Header: header, Body: &dnsmessage.AAAAResource{AAAA: addr.As16()}}
}

func TestLookupAsksTheNameServers(t *testing.T) {
	dnsServer(t, func(q dnsmessage.Question) (dnsmessage.RCode, []dnsmessage.Resource) {
		is4 := q.Type == dnsmessage.TypeA
		switch q.Name.String() {
		case "a.test.", "long.test.":
			if is4 {
				return dnsmessage.RCodeSuccess, []dnsmessage.Resource{record(q, "203.0.113.5"), record(q, "203.0.113.6")}
			}
			return dnsmessage.RCodeSuccess, []dnsmessage.Resource{record(q, "2001:db8::5")}
		case "alias.test.":
			target := dnsmessage.MustNewName("a.test.")
			cname := dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeCNAME, Class: dnsmessage.ClassINET}, Body: &dnsmessage.CNAMEResource{CNAME: target}}
			if is4 {
				return dnsmessage.RCodeSuccess, []dnsmessage.Resource{cname, record(q, "203.0.113.5")}
			}
			return dnsmessage.RCodeSuccess, []dnsmessage.Resource{cname}
		case "broken.test.":
			return dnsmessage.RCodeServerFailure, nil
		case "half.test.":
			if is4 {
				return dnsmessage.RCodeSuccess, []dnsmessage.Resource{record(q, "203.0.113.5")}
			}
			return dnsmessage.RCodeServerFailure, nil
		}
		return dnsmessage.RCodeNameError, nil
	})
	s := newServer(t)
	// Others do not know the names in here.
	s.write("/etc/hosts", "127.0.1.1 none.test\n")
	s.write("/etc/resolv.conf", "nameserver 127.0.0.1\n")
	for name, want := range map[string]string{
		"a.test": "203.0.113.5 203.0.113.6 2001:db8::5", "long.test": "203.0.113.5 203.0.113.6 2001:db8::5",
		"alias.test": "203.0.113.5", "none.test": "", "broken.test": "error", "half.test": "error",
	} {
		addresses, err := s.lookupAddresses(t.Context(), name)
		var words []string
		for _, a := range addresses {
			words = append(words, a.String())
		}
		got := strings.Join(words, " ")
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("%s: %q (%v), want %q", name, got, err, want)
		}
	}
}

func TestLookupLeavesTheLocalResolverOut(t *testing.T) {
	s := newServer(t)
	s.write("/etc/resolv.conf", "nameserver 127.0.0.53\noptions edns0\n")
	if got, err := s.upstreamServers(); err != nil || len(got) != 1 || got[0].String() != "127.0.0.53" {
		t.Errorf("without anything better: %v, %v", got, err)
	}
	s.write("/run/systemd/resolve/resolv.conf", "nameserver 192.0.2.1\nnameserver fe80::1%eth0\n")
	if got, err := s.upstreamServers(); err != nil || len(got) != 2 || got[0].String() != "192.0.2.1" || got[1].Zone() != "eth0" {
		t.Errorf("with systemd-resolved: %v, %v", got, err)
	}
}

func TestLookupEnds(t *testing.T) {
	old := dnsTimeout
	dnsTimeout = 20 * time.Millisecond
	t.Cleanup(func() { dnsTimeout = old })
	silent, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	oldPort := dnsPort
	_, dnsPort, _ = net.SplitHostPort(silent.LocalAddr().String())
	t.Cleanup(func() { dnsPort = oldPort })
	s := newServer(t)
	s.write("/etc/resolv.conf", "nameserver 127.0.0.1\n")
	start := time.Now()
	if _, err := s.lookupAddresses(t.Context(), "a.test"); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}

func TestPublicAddresses(t *testing.T) {
	for address, want := range map[string]bool{
		"203.0.113.5": true, "2001:db8::1": true, "10.0.0.1": false, "172.16.0.1": false, "192.168.1.1": false, "100.64.0.1": false,
		"127.0.0.1": false, "169.254.1.1": false, "fe80::1": false, "fd00::1": false, "::1": false, "0.0.0.0": false, "198.18.0.1": false, "240.0.0.1": false, "0.1.2.3": false, "192.88.99.1": false, "192.0.0.1": false,
		"64:ff9b::a00:1": false, "64:ff9b:1::1": false, "2002:a00:1::1": false, "::a00:1": false, "fec0::1": false, "2001::1": false, "2001:20::1": false,
		"100::1": false, "3fff::1": false, "5f00::1": false, "ff02::1": false, "2a01:4f8::1": true, "2001:4860:4860::8888": true, "8.8.8.8": true,
		"224.0.0.1": false,
	} {
		if got := isPublic(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: %v", address, got)
		}
	}
}
