package sshd

import (
	"fmt"
	"strings"
)

// Exceptions returns the lines of Match blocks that let somebody in with a password or
// as root, whom "sshd -T" does not mention. For whom a block counts can depend on
// addresses that nobody knows beforehand, so every such line is one. Those about root only
// count if they allow more than root, the value of PermitRootLogin for everybody else. Without
// passwords, "yes" lets him in with a key alone.
func Exceptions(lines []Line, root string) []Line {
	var found []Line
	for _, line := range lines {
		switch strings.ToLower(line.Keyword) {
		case "passwordauthentication", "kbdinteractiveauthentication", "challengeresponseauthentication", "permitrootlogin":
			if strings.EqualFold(line.Keyword, "permitrootlogin") && len(line.Args) > 0 && min(RootOpen(line.Args[0]), RootOpen(RootWithKey)) <= RootOpen(root) {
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
