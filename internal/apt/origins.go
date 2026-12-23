package apt

import (
	"bytes"
	"fmt"
)

// RenderOrigins returns an apt.conf.d drop-in that lets unattended-upgrades also
// install from repos. apt merges its lists with those of 50unattended-upgrades,
// so Debian's security updates stay as Debian configures them.
func RenderOrigins(repos []Repo) []byte {
	var b bytes.Buffer
	b.WriteString("// Managed by simple-panel; changes are overwritten.\n" +
		"// Debian's own updates are configured in 50unattended-upgrades.\n" +
		"Unattended-Upgrade::Origins-Pattern {\n")
	var blacklist []string
	for _, r := range repos {
		fmt.Fprintf(&b, "\t\"origin=%s,codename=%s,site=%s\";\n", r.Origin, r.Suite, r.site())
		blacklist = append(blacklist, r.Unversioned...)
	}
	b.WriteString("};\n")
	if len(blacklist) > 0 {
		b.WriteString("Unattended-Upgrade::Package-Blacklist {\n")
		for _, pattern := range blacklist {
			fmt.Fprintf(&b, "\t\"%s\";\n", pattern)
		}
		b.WriteString("};\n")
	}
	return b.Bytes()
}
