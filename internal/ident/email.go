package ident

import (
	"regexp"
	"strings"
)

// Email is an e-mail address for which nothing needs quotes, such as admin@example.com.
type Email struct{ address string }

var mailbox = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+)*$")

func ParseEmail(input string) (Email, error) {
	address := strings.TrimSpace(input)
	local, host, _ := strings.Cut(address, "@")
	domain, err := ParseDomain(host)
	if err != nil || !mailbox.MatchString(local) || len(local) > 64 || !strings.EqualFold(domain.String(), host) {
		return Email{}, invalid("e-mail address", input, "it must be like name@example.com")
	}
	return Email{address}, nil
}

func (e Email) String() string { return e.address }

func (e Email) MarshalJSON() ([]byte, error) { return marshalString("e-mail address", e.address) }

func (e *Email) UnmarshalJSON(data []byte) error { return unmarshalString(e, data, ParseEmail) }
