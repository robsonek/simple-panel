package agent

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Replaced by tests.
var (
	dnsPort    = "53"
	dnsTimeout = 3 * time.Second // for one answer of one server
)

const (
	dnsRounds = 2 // how often each name server is asked

	// maxAddresses is how many addresses of a name count. No honest one has more.
	maxAddresses = 32
)

// NameServers returns the name servers in a file such as /etc/resolv.conf, which need not
// exist.
func NameServers(path string) ([]netip.Addr, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var servers []netip.Addr
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "nameserver" {
			if ip, err := netip.ParseAddr(fields[1]); err == nil {
				servers = append(servers, ip)
			}
		}
	}
	return servers, nil
}

// upstreamServers returns the name servers of the network. The one of
// systemd-resolved, on this server, answers from /etc/hosts and for the name of
// the server, and nobody else sees those answers.
func (a *Agent) upstreamServers() ([]netip.Addr, error) {
	servers, err := NameServers(a.at("/etc/resolv.conf"))
	if err != nil {
		return nil, err
	}
	if slices.Contains(servers, netip.MustParseAddr("127.0.0.53")) || slices.Contains(servers, netip.MustParseAddr("127.0.0.54")) {
		upstream, err := NameServers(a.at("/run/systemd/resolve/resolv.conf"))
		if err != nil || len(upstream) > 0 {
			return upstream, err
		}
	}
	return servers, nil
}

// lookupAddresses returns what the A and AAAA records of a name lead to. It does
// not use the resolver of Go, which reads /etc/hosts: many servers have their own
// name in there, with a loopback address. An error means that nobody knows.
func (a *Agent) lookupAddresses(ctx context.Context, name string) ([]netip.Addr, error) {
	servers, err := a.upstreamServers()
	if err != nil {
		return nil, err
	}
	if len(servers) == 0 {
		return nil, errors.New("/etc/resolv.conf has no name server")
	}
	var all []netip.Addr
	for _, kind := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		found, err := queryAny(ctx, servers, name, kind)
		if err != nil {
			return nil, err
		}
		all = append(all, found...)
	}
	return all, nil
}

// queryAny asks one server after another until one answers.
func queryAny(ctx context.Context, servers []netip.Addr, name string, kind dnsmessage.Type) (found []netip.Addr, err error) {
	for range dnsRounds {
		for _, server := range servers {
			if found, err = query(ctx, server, name, kind); err == nil {
				return found, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}
	return nil, err
}

// query asks a server over UDP, and over TCP if the answer is too long for that.
func query(ctx context.Context, server netip.Addr, name string, kind dnsmessage.Type) ([]netip.Addr, error) {
	full, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return nil, err
	}
	var id [2]byte
	rand.Read(id[:])
	question := dnsmessage.Question{Name: full, Type: kind, Class: dnsmessage.ClassINET}
	request := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:]), RecursionDesired: true},
		Questions: []dnsmessage.Question{question},
	}
	packet, err := request.Pack()
	if err != nil {
		return nil, err
	}
	for _, network := range []string{"udp", "tcp"} {
		found, truncated, err := exchange(ctx, network, server, packet, request.ID, question)
		if err != nil || !truncated {
			return found, err
		}
	}
	return nil, errors.New("the answer over TCP was cut off")
}

func exchange(ctx context.Context, network string, server netip.Addr, packet []byte, id uint16, question dnsmessage.Question) (found []netip.Addr, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, network, net.JoinHostPort(server.String(), dnsPort))
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })()
	if network == "tcp" {
		packet = append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
	}
	if _, err := conn.Write(packet); err != nil {
		return nil, false, err
	}
	for {
		answer := make([]byte, 4096)
		var n int
		if network == "tcp" {
			var size [2]byte
			if _, err := io.ReadFull(conn, size[:]); err != nil {
				return nil, false, err
			}
			answer = make([]byte, binary.BigEndian.Uint16(size[:]))
			n, err = io.ReadFull(conn, answer)
		} else {
			n, err = conn.Read(answer)
		}
		if err != nil {
			return nil, false, err
		}
		found, truncated, mine, err := parseAnswer(answer[:n], id, question)
		if mine || network == "tcp" {
			return found, truncated, err
		}
		// Something else was sent to this port. The right answer may still come.
	}
}

// parseAnswer reads the addresses in an answer. It is mine if it belongs to the
// question.
func parseAnswer(data []byte, id uint16, question dnsmessage.Question) (found []netip.Addr, truncated, mine bool, err error) {
	var p dnsmessage.Parser
	header, err := p.Start(data)
	if err != nil {
		return nil, false, false, err
	}
	asked, err := p.Question()
	if err != nil || header.ID != id || !header.Response || asked.Type != question.Type || !strings.EqualFold(asked.Name.String(), question.Name.String()) {
		return nil, false, false, errors.New("an answer to another question")
	}
	switch {
	case header.RCode == dnsmessage.RCodeNameError:
		return nil, false, true, nil
	case header.RCode != dnsmessage.RCodeSuccess:
		return nil, false, true, fmt.Errorf("the name server reports %s", strings.TrimPrefix(header.RCode.String(), "RCode"))
	case header.Truncated:
		return nil, true, true, nil
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, false, true, err
	}
	// If the name is an alias (CNAME), the addresses of its target follow.
	for len(found) < maxAddresses {
		resource, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			break
		}
		if err != nil {
			return nil, false, true, err
		}
		switch {
		case resource.Type == dnsmessage.TypeA && question.Type == dnsmessage.TypeA:
			var r dnsmessage.AResource
			if r, err = p.AResource(); err == nil {
				found = append(found, netip.AddrFrom4(r.A))
			}
		case resource.Type == dnsmessage.TypeAAAA && question.Type == dnsmessage.TypeAAAA:
			var r dnsmessage.AAAAResource
			if r, err = p.AAAAResource(); err == nil {
				found = append(found, netip.AddrFrom16(r.AAAA).Unmap())
			}
		default:
			err = p.SkipAnswer()
		}
		if err != nil {
			return nil, false, true, err
		}
	}
	return found, false, true, nil
}

// notPublic are networks that Go takes for global ones although they do not lead
// to a server on the internet, from the registries of special addresses at IANA.
// Some of them have an address of IPv4 inside, which may be an internal one. Three
// networks for documentation are missing, because the tests use them as public
// ones: 198.51.100.0/24, 203.0.113.0/24 and 2001:db8::/32.
var notPublic = parsePrefixes(
	"0.0.0.0/8",
	"100.64.0.0/10", // between providers and their customers
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24", // to 6to4
	"198.18.0.0/15",  // for benchmarks
	"240.0.0.0/4",

	"::/96",        // IPv4 inside
	"64:ff9b::/96", // NAT64, IPv4 inside
	"64:ff9b:1::/48",
	"100::/64", "100:0:0:1::/64",
	"2001::/23", // for protocols; 2001::/32 is Teredo, IPv4 inside
	"2002::/16", // 6to4, IPv4 inside
	"3fff::/20",
	"5f00::/16",
	"fec0::/10",
)

func parsePrefixes(texts ...string) []netip.Prefix {
	networks := make([]netip.Prefix, len(texts))
	for i, text := range texts {
		networks[i] = netip.MustParsePrefix(text)
	}
	return networks
}

// isPublic reports whether an address can be reached from the internet.
func isPublic(address netip.Addr) bool {
	return address.IsGlobalUnicast() && !address.IsPrivate() &&
		!slices.ContainsFunc(notPublic, func(network netip.Prefix) bool { return network.Contains(address) })
}

// publicAddresses returns the addresses of this server that can be reached from
// the internet. Behind NAT there are none.
func publicAddresses() ([]netip.Addr, error) {
	all, err := allAddresses()
	return slices.DeleteFunc(all, func(address netip.Addr) bool { return !isPublic(address) }), err
}

// allAddresses returns the addresses of this server, each once.
func allAddresses() ([]netip.Addr, error) {
	interfaces, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var all []netip.Addr
	for _, address := range interfaces {
		network, ok := address.(*net.IPNet)
		if !ok {
			continue
		}
		if ip, ok := netip.AddrFromSlice(network.IP); ok && !slices.Contains(all, ip.Unmap()) {
			all = append(all, ip.Unmap())
		}
	}
	return all, nil
}

// MainAddress returns the address that the server uses for connections to the
// internet. Nothing is sent: this only asks the kernel for the route.
func MainAddress() (netip.Addr, error) {
	// Addresses for documentation, which only the default route covers.
	for _, target := range []string{"192.0.2.1:9", "[2001:db8::1]:9"} {
		conn, err := net.Dial("udp", target)
		if err != nil {
			continue
		}
		address := conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		conn.Close()
		return address.WithZone(""), nil
	}
	return netip.Addr{}, errors.New("the server has no default route, so its address is not known")
}
