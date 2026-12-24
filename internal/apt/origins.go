package apt

import (
	"bytes"
	"fmt"
	"slices"
)

// RenderOrigins returns an apt.conf.d drop-in that lets unattended-upgrades also
// install from repos, except for those whose names are in manual. apt merges its lists with
// those of 50unattended-upgrades, so Debian's security updates stay as Debian configures them.
//
// The dpkg options keep a changed configuration file as it is. Without them
// unattended-upgrades holds back a package that would ask about the file,
// security update or not.
func RenderOrigins(repos []Repo, manual ...string) []byte {
	var b bytes.Buffer
	b.WriteString("// Managed by simple-panel; changes are overwritten.\n" +
		"// Debian's own updates are configured in 50unattended-upgrades.\n" +
		"Unattended-Upgrade::Origins-Pattern {\n")
	var blacklist []string
	for _, r := range repos {
		// Also of one that is left out: a pattern of the owner may cover it.
		blacklist = append(blacklist, r.Unversioned...)
		if slices.Contains(manual, r.Name) {
			fmt.Fprintf(&b, "\t// %s: only when somebody asks for it in the panel\n", r.Name)
			continue
		}
		fmt.Fprintf(&b, "\t\"origin=%s,codename=%s,site=%s\";\n", r.Origin, r.Suite, r.Host())
	}
	b.WriteString("};\n")
	if len(blacklist) > 0 {
		b.WriteString("Unattended-Upgrade::Package-Blacklist {\n")
		for _, pattern := range blacklist {
			fmt.Fprintf(&b, "\t\"%s\";\n", pattern)
		}
		b.WriteString("};\n")
	}
	b.WriteString("DPkg::Options {\n\t\"--force-confdef\";\n\t\"--force-confold\";\n};\n")
	return b.Bytes()
}
