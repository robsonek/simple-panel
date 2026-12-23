package ident

import (
	"errors"
	"net"
	"net/netip"
	"strings"
)

// ProxyTarget is the upstream of a reverse-proxy site: scheme, host and port,
// with nothing else.
type ProxyTarget struct{ url string }

// metadataIPv6 is where AWS has its metadata service for IPv6. Unlike the others it
// is not link-local.
var metadataIPv6 = netip.MustParseAddr("fd00:ec2::254")

// ParseProxyTarget accepts http or https URLs without credentials, path, query
// or fragment. The host is a domain, localhost or an IP address that is neither
// link-local nor metadataIPv6, which keeps the usual metadata services of clouds
// out of reach by address.
//
// A domain may lead to such an address as well, now or once its DNS record has
// changed, so looking it up here would prove nothing. Whatever connects to the
// target has to refuse these destinations itself: the agent sets up nginx so that
// the kernel drops everything it sends there.
func ParseProxyTarget(s string) (ProxyTarget, error) {
	fail := func(reason string) (ProxyTarget, error) {
		return ProxyTarget{}, invalid("proxy target", s, reason)
	}
	// Checked first and without repeating the input: it may hold a password.
	if strings.Contains(s, "@") {
		return ProxyTarget{}, errors.New("invalid proxy target: user names and passwords are not allowed")
	}
	if hasControl(s) || strings.Contains(s, " ") {
		return fail("spaces and control characters are not allowed")
	}
	scheme, rest, found := strings.Cut(s, "://")
	scheme = strings.ToLower(scheme)
	if !found || (scheme != "http" && scheme != "https") {
		return fail("start with http:// or https://")
	}
	if strings.ContainsAny(rest, "/?#") {
		return fail("enter only a host and port, without a path")
	}

	host, port, hasPort, bracketed := rest, "", false, false
	if inner, ok := strings.CutPrefix(rest, "["); ok {
		var after string
		host, after, ok = strings.Cut(inner, "]")
		port, hasPort = strings.CutPrefix(after, ":")
		if !ok || (after != "" && !hasPort) {
			return fail("malformed IPv6 address")
		}
		bracketed = true
	} else {
		host, port, hasPort = strings.Cut(rest, ":")
	}

	if !hasPort {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	if _, err := ParsePort(port); err != nil {
		return fail("the port must be a number from 1 to 65535; put IPv6 addresses in [brackets]")
	}

	ip, ipErr := netip.ParseAddr(host)
	switch {
	case bracketed && (ipErr != nil || !ip.Is6() || ip.Zone() != ""):
		return fail("only an IPv6 address without a zone may be in brackets")
	case ipErr == nil:
		if plain := ip.Unmap(); plain.IsLinkLocalUnicast() || plain.IsLinkLocalMulticast() {
			return fail("link-local addresses are not allowed")
		}
		if ip.WithZone("") == metadataIPv6 {
			return fail("the address of a metadata service is not allowed")
		}
		host = ip.String()
	case strings.EqualFold(host, "localhost"):
		host = "localhost"
	default:
		// Rejects the IPv4 spellings netip refuses but nginx would resolve,
		// because a domain cannot end in a number.
		domain, err := ParseDomain(host)
		if err != nil {
			return fail("the host must be a domain name, localhost or an IP address")
		}
		host = domain.String()
	}
	return ProxyTarget{scheme + "://" + net.JoinHostPort(host, port)}, nil
}

func (t ProxyTarget) String() string { return t.url }

func (t ProxyTarget) MarshalJSON() ([]byte, error) { return marshalString("proxy target", t.url) }

func (t *ProxyTarget) UnmarshalJSON(data []byte) error {
	return unmarshalString(t, data, ParseProxyTarget)
}
