package ident

import "strconv"

// Port is a TCP or UDP port from 1 to 65535. In JSON it is a string, like the
// other identifiers.
type Port struct{ number uint16 }

func ParsePort(s string) (Port, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n == 0 || s[0] == '0' {
		return Port{}, invalid("port", s, "enter a number from 1 to 65535")
	}
	return Port{uint16(n)}, nil
}

func (p Port) String() string {
	if p.number == 0 {
		return ""
	}
	return strconv.Itoa(int(p.number))
}

func (p Port) MarshalJSON() ([]byte, error) { return marshalString("port", p.String()) }

func (p *Port) UnmarshalJSON(data []byte) error {
	return unmarshalString(p, data, ParsePort)
}
