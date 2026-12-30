package sshd

import (
	"fmt"
	"strings"
)

// Exceptions returns the lines of Match blocks that let somebody in with a password or
// as root, whom "sshd -T" does not mention. For whom a block counts can depend on
// addresses that nobody knows beforehand, so every such line is one. Those about root only
// count if he is off for everybody else (noRoot): without passwords they let him in with a
// key, as all others do.
func Exceptions(lines []Line, noRoot bool) []Line {
	var found []Line
	for _, line := range lines {
		switch strings.ToLower(line.Keyword) {
		case "passwordauthentication", "kbdinteractiveauthentication", "challengeresponseauthentication", "permitrootlogin":
			if strings.EqualFold(line.Keyword, "permitrootlogin") && !noRoot {
				continue
			}
			if line.Match != "" && (len(line.Args) == 0 || !strings.EqualFold(line.Args[0], "no")) {
				found = append(found, line)
			}
		}
	}
	return found
}

// InBlock names a line of a Match block for people.
func (l Line) InBlock() string {
	return fmt.Sprintf("%s allows \"%s\" below \"%s\"", l.File, l.Text, l.Match)
}
