package ident

import (
	"strings"
	"unicode"

	"golang.org/x/net/idna"
)

const (
	maxDomainLen = 253
	maxLabelLen  = 63
)

// Domain is a fully qualified domain name in lower-case ASCII (punycode),
// without the trailing dot.
type Domain struct{ name string }

// ParseDomain accepts a name as a user types it: international characters,
// upper case, one trailing dot and surrounding spaces are normalised.
func ParseDomain(s string) (Domain, error) {
	fail := func(reason string, values ...any) (Domain, error) {
		return Domain{}, invalid("domain", s, reason, values...)
	}
	in := strings.Trim(s, " ")
	switch {
	case in == "":
		return fail("a domain name is required")
	case strings.Contains(in, "://"):
		return fail("enter the name only, without http:// or https://")
	case hasControl(in) || strings.IndexFunc(in, unicode.IsSpace) >= 0:
		return fail("spaces and control characters are not allowed")
	}
	name, err := idna.Lookup.ToASCII(in)
	if err != nil {
		return fail("it contains characters that are not allowed in a domain name")
	}
	name = strings.TrimSuffix(name, ".")
	if len(name) > maxDomainLen {
		return fail("the name is too long")
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return fail("a full name such as example.com is required")
	}
	// Checked here as well so the result does not depend on the idna profile.
	for _, label := range labels {
		if !validLabel(label) {
			return fail("each part must be 1-63 letters, digits or inner hyphens")
		}
	}
	if isNumber(labels[len(labels)-1]) {
		return fail("IP addresses are not domain names")
	}
	return Domain{name}, nil
}

func validLabel(label string) bool {
	if label == "" || len(label) > maxLabelLen || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	return strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// isNumber reports whether a label reads as a decimal or hexadecimal number,
// which resolvers treat as part of an IPv4 address.
func isNumber(label string) bool {
	if hex, ok := strings.CutPrefix(label, "0x"); ok {
		return strings.Trim(hex, "0123456789abcdef") == ""
	}
	return strings.Trim(label, "0123456789") == ""
}

func (d Domain) String() string { return d.name }

func (d Domain) MarshalJSON() ([]byte, error) { return marshalString("domain", d.name) }

func (d *Domain) UnmarshalJSON(data []byte) error {
	return unmarshalString(d, data, func(s string) (Domain, error) {
		if strings.Trim(s, " ") != s {
			return Domain{}, invalid("domain", s, "surrounding spaces are not allowed")
		}
		return ParseDomain(s)
	})
}
