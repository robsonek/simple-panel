package setup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strconv"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const loginDefs = "/etc/login.defs"

// lastID is a line with the highest number that useradd or groupadd gives.
var lastID = regexp.MustCompile(`(?m)^[ \t]*([UG]ID_MAX)[ \t]+"?([0-9]+)"?[ \t]*$`)

// firstID is one with the lowest.
var firstID = regexp.MustCompile(`(?m)^[ \t]*([UG]ID_MIN)[ \t]+"?([0-9]+)`)

// keepNumbers has new accounts get no number of a site. useradd gives the highest number below UID_MAX and one more, so without
// this a person would get one as soon as there is a site, and whoever has one counts as a site. A lower limit stays, and so does
// everything if the lowest number is above that: with a limit below it, nobody could make an account.
func (s *Setup) keepNumbers() error {
	before, err := os.ReadFile(s.at(loginDefs))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, m := range firstID.FindAllSubmatch(before, -1) {
		if id, err := strconv.Atoi(string(m[2])); err != nil || id >= agent.FirstSiteUID {
			s.note(fmt.Sprintf("New accounts get numbers from %s on, by %s in %s, so the setup leaves that file as it is. Give no account a number from 20000 to 29999: they belong to the sites", m[2], m[1], loginDefs))
			return nil //nolint:nilerr // a number that is too large for an int is above them as well
		}
	}
	there := map[string]bool{}
	data := lastID.ReplaceAllFunc(before, func(line []byte) []byte {
		m := lastID.FindSubmatch(line)
		there[string(m[1])] = true
		if id, err := strconv.Atoi(string(m[2])); err == nil && id < agent.FirstSiteUID {
			return line
		}
		return fmt.Appendf(nil, "%s\t\t\t%d", m[1], agent.FirstSiteUID-1)
	})
	for _, name := range []string{"UID_MAX", "GID_MAX"} {
		if !there[name] { // then it is that of Debian, which is higher
			data = fmt.Appendf(data, "\n%s\t\t\t%d\n", name, agent.FirstSiteUID-1)
		}
	}
	if string(data) == string(before) {
		return nil
	}
	uid, gid := s.owner(0, 0)
	return sysrun.WriteFile(s.at(loginDefs), data, 0o644, uid, gid)
}
