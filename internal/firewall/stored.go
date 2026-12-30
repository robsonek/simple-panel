package firewall

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Stored tells for which kind of addresses each rule of ufw is. A rule without an
// address is two rules, and somebody can delete one of them by its number. "ufw show
// added" prints what is left like the whole, so only the files of ufw tell.
type Stored struct {
	// IPv6 is false if ufw has no rules for IPv6 at all: only with a line IPV6=yes it has.
	// Otherwise it closes everything there, except for programs on the server itself.
	IPv6 bool

	// Of IPv4 and IPv6, by the text of the rule, and also by that with its comment: two
	// halves of one rule can have different ones.
	byText, byComment [2]map[string]int

	ports map[string][]string

	tuples [2][]string // the rules as the files have them, by their places
}

// ReadStored reads the files of ufw below root, which is / except in tests.
func ReadStored(root string) (Stored, error) {
	var s Stored
	settings, err := read(root, "/etc/default/ufw")
	if err != nil {
		return s, err
	}
	for line := range strings.Lines(settings) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "IPV6="); ok {
			s.IPv6 = strings.EqualFold(strings.Trim(value, `"'`), "yes")
		}
	}
	if _, err := os.Stat(filepath.Join(root, "/proc/sys/net/ipv6")); err != nil {
		s.IPv6 = false // as in ufw
	}
	s.ports = map[string][]string{}
	for i, path := range []string{"/etc/ufw/user.rules", "/etc/ufw/user6.rules"} {
		s.byText[i], s.byComment[i] = map[string]int{}, map[string]int{}
		if i == 1 && !s.IPv6 {
			break // ufw does not load it
		}
		data, err := read(root, path)
		if err != nil {
			return s, err
		}
		count := 0
		for line := range strings.Lines(data) {
			tuple, ok := strings.CutPrefix(strings.TrimSpace(line), "### tuple ### ")
			if !ok {
				continue
			}
			text := textOf(tuple)
			if text == "" {
				continue
			}
			f := strings.Fields(tuple)
			s.ports[text] = append(s.ports[text], f[2]+"/"+f[1])
			s.tuples[i] = append(s.tuples[i], tuple)
			for places, key := range map[*map[string]int]string{&s.byText[i]: text, &s.byComment[i]: withComment(text, commentOf(tuple))} {
				if _, known := (*places)[key]; !known {
					(*places)[key] = count
				}
			}
			count++
		}
	}
	return s, nil
}

// read returns nothing for a file that does not exist.
func read(root, path string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, path))
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return string(data), err
}

// Places returns the places of a rule among those for IPv4 and for IPv6, or -1 where
// it does not exist. text is what "ufw show added" prints, without the comment.
func (s Stored) Places(text string) (ipv4, ipv6 int) {
	return placesIn(s.byText, text)
}

// places is Places for a rule with its comment.
func (s Stored) places(text, comment string) (ipv4, ipv6 int) {
	return placesIn(s.byComment, withComment(text, comment))
}

func placesIn(all [2]map[string]int, key string) (ipv4, ipv6 int) {
	places := [2]int{-1, -1}
	for i, m := range all {
		if place, ok := m[key]; ok {
			places[i] = place
		}
	}
	return places[0], places[1]
}

func withComment(text, comment string) string { return text + " comment " + comment }

// commentOf returns the comment at the end of a line in the files of ufw.
func commentOf(tuple string) string {
	_, text, _ := strings.Cut(tuple, " comment=")
	comment, err := hex.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return ""
	}
	return string(comment)
}

// Ports returns what a rule is about, such as "80,443/tcp" or "any/any". Only the files tell
// it for an application. text is as for Places.
func (s Stored) Ports(text string) []string { return s.ports[text] }

// Whole reports whether a rule that names no address is for everybody: for all kinds
// of addresses that ufw lets in at all.
func (s Stored) Whole(text string) bool {
	ipv4, ipv6 := s.Places(text)
	return ipv4 >= 0 && (ipv6 >= 0 || !s.IPv6)
}

// textOf returns what "ufw show added" prints for a line in its files, such as
// "allow tcp 22 0.0.0.0/0 any 192.0.2.0/24 in comment=6d696e65", or "" for one about
// traffic that the server only passes on.
func textOf(tuple string) string {
	tuple, _, _ = strings.Cut(tuple, " comment=")
	f := strings.Fields(tuple)
	if len(f) != 7 && len(f) != 9 || strings.HasPrefix(f[0], "route:") {
		return ""
	}
	action, log, _ := strings.Cut(f[0], "_")
	proto, direction := f[1], f[len(f)-1]
	to, from := end{f[3], f[2], ""}, end{f[5], f[4], ""}
	if len(f) == 9 {
		to.application, from.application = f[6], f[7]
	}
	direction, network, _ := strings.Cut(direction, "_")
	words := []string{"ufw", action}
	short := network == "" && from.String() == "" && to.isAnywhere() && to.String() != ""
	switch {
	case network != "":
		words = append(words, direction, "on", network)
	case direction == "out":
		words = append(words, direction)
	}
	if log != "" {
		words = append(words, log)
	}
	if short {
		port := to.name()
		if port == "" {
			if port = to.port; proto != "any" {
				port += "/" + proto
			}
		}
		return strings.Join(append(words, port), " ")
	}
	if text := from.String(); text != "" {
		words = append(words, "from", text)
	}
	if text := to.String(); text != "" {
		words = append(words, "to", text)
	} else if from.String() == "" && network == "" {
		words = append(words, "to", "any")
	}
	if proto != "any" && to.name() == "" && from.name() == "" {
		words = append(words, "proto", proto)
	}
	return strings.Join(words, " ")
}

// end is one end of a connection.
type end struct{ address, port, application string }

func (e end) isAnywhere() bool { return e.address == "0.0.0.0/0" || e.address == "::/0" }

// name returns the application as ufw writes it, or "".
func (e end) name() string {
	name := strings.ReplaceAll(e.application, "%20", " ")
	switch {
	case name == "" || name == "-":
		return ""
	case strings.Contains(name, " "):
		return "'" + name + "'"
	}
	return name
}

// String returns "" for everything.
func (e end) String() string {
	port := ""
	switch {
	case e.name() != "":
		port = " app " + e.name()
	case e.port != "any":
		port = " port " + e.port
	}
	switch {
	case !e.isAnywhere():
		return e.address + port
	case port != "":
		return "any" + port
	}
	return ""
}
