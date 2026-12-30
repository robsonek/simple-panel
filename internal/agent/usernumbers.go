package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// useradd gives a new account the highest number below UID_MAX and one more. So once there is a site, a person gets a number of
// the range for sites, unless UID_MAX is below it. adduser, and useradd for an account of the system, count from below.
//
// loginDefs belongs to the owner. Only the setup of a new server changes it by itself, and only as long as the numbers there are
// those of Debian. Otherwise the setup and the page Server recommend the command.
const (
	loginDefs = "/etc/login.defs"

	debianLastID = 60000 // UID_MAX and GID_MAX, which useradd also has without the file
	debianMinID  = 1000  // the same for UID_MIN and GID_MIN

	numbersNote = "# From simple-panel: sites have the numbers from 20000 to 29999, and useradd would go on from there."
)

// idSetting is a line with a limit: its name, and the value, from which useradd takes quotes away.
var idSetting = regexp.MustCompile(`(?m)^[ \t]*([UG]ID_(?:MIN|MAX))[ \t]+["\t ]*([^"\n]*?)[ \t]*(?:".*)?$`)

// numberLimits is what loginDefs says about users or groups, for the prefix "UID" or "GID".
type numberLimits struct{ first, last int64 }

// ofSites: a new account can get a number of a site.
func (l numberLimits) ofSites() bool { return l.first <= maxUID && l.last >= minUID }

// numberLimitsIn reads them as useradd does: the last line counts, and what is no number leaves that of Debian.
func numberLimitsIn(data []byte) (users, groups numberLimits) {
	users, groups = numberLimits{debianMinID, debianLastID}, numberLimits{debianMinID, debianLastID}
	for name, value := range map[string]*int64{"UID_MIN": &users.first, "UID_MAX": &users.last, "GID_MIN": &groups.first, "GID_MAX": &groups.last} {
		for _, line := range idSetting.FindAllSubmatch(data, -1) {
			if string(line[1]) == name {
				*value = idIn(line, *value)
			}
		}
	}
	return users, groups
}

// idIn is the number in a line that idSetting has found, or otherwise.
func idIn(line [][]byte, otherwise int64) int64 {
	if number, err := strconv.ParseInt(string(line[2]), 0, 64); err == nil {
		return number
	}
	return otherwise
}

// userNumbers returns loginDefs and what it says about users and groups. Without the file, useradd has the numbers of Debian.
func (a *Agent) userNumbers() (present file, users, groups numberLimits, err error) {
	present, err = readFile(a.at(loginDefs))
	if errors.Is(err, fs.ErrNotExist) {
		uid, gid := a.owner(0, 0)
		present, err = file{path: a.at(loginDefs), mode: 0o644, uid: uid, gid: gid}, nil
	}
	if err != nil {
		return present, users, groups, err
	}
	users, groups = numberLimitsIn(present.data)
	return present, users, groups, nil
}

// SetUserNumbers has useradd and groupadd stay below the numbers of sites. No account changes.
func (a *Agent) SetUserNumbers(_ context.Context, p rpc.Progress) (changed bool, err error) {
	present, users, groups, err := a.userNumbers()
	switch {
	case err != nil:
		return false, unchanged(err, "%s cannot be read: %v", loginDefs, err)
	case !users.ofSites() && !groups.ofSites():
		p("New accounts get no number of a site already")
		return false, nil
	case users.first >= minUID || groups.first >= minUID:
		return false, unchanged(nil, "in %s, the first number for new accounts is %d. Somebody has chosen that, so it stays. Sites have the numbers from %d to %d: choose others there", loginDefs, max(users.first, groups.first), minUID, maxUID)
	}
	if info, err := os.Lstat(present.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, unchanged(err, "%v", err)
	} else if err == nil && !info.Mode().IsRegular() {
		return false, unchanged(nil, "%s is no usual file. Set UID_MAX and GID_MAX to %d there yourself", loginDefs, minUID-1)
	}
	// Only what is too high changes.
	data := idSetting.ReplaceAllFunc(present.data, func(line []byte) []byte {
		if m := idSetting.FindSubmatch(line); strings.HasSuffix(string(m[1]), "_MAX") && idIn(m, debianLastID) >= minUID {
			return fmt.Appendf(nil, "%s\t\t\t%d", m[1], minUID-1)
		}
		return line
	})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, "\n"+numbersNote+"\n"...)
	users, groups = numberLimitsIn(data)
	for i, limits := range []numberLimits{users, groups} {
		if limits.ofSites() { // there is no such line
			data = fmt.Appendf(data, "%s_MAX\t\t\t%d\n", []string{"UID", "GID"}[i], minUID-1)
		}
	}
	p(fmt.Sprintf("Having new accounts and groups get numbers below %d, with UID_MAX and GID_MAX in %s", minUID, loginDefs))
	if err := sysrun.WriteFile(present.path, data, present.mode, present.uid, present.gid); err != nil { // in one step
		return false, unchanged(err, "%s cannot be written: %v", loginDefs, err)
	}
	p("New accounts get a number below those of sites from now on. Those that are there already keep theirs")
	return true, nil
}

// SetUpUserNumbers is SetUserNumbers for the setup. It changes nothing on a server that has had the panel before, or if somebody
// has chosen other numbers, and says then how to change them.
func SetUpUserNumbers(ctx context.Context, root string, owner func(uid, gid int) (int, int), finished bool, p rpc.Progress) {
	a := New(nil)
	a.root, a.owner = root, owner
	_, users, groups, err := a.userNumbers()
	if err != nil {
		p("Warning: it cannot be told which numbers new accounts get: " + err.Error())
		return
	}
	if !users.ofSites() && !groups.ofSites() {
		return
	}
	const command = "run: sudo simple-panel server user-numbers"
	debian := numberLimits{debianMinID, debianLastID}
	if !finished && users == debian && groups == debian {
		// The record of the setup can be lost. What an earlier one has made says for certain that the server is not new.
		used, err := a.wasSetUp()
		if err == nil && !used {
			_, err = a.SetUserNumbers(ctx, func(string) {})
		}
		if err != nil {
			p("Warning: new accounts can get a number that is meant for sites, and that could not be changed: " + strings.ReplaceAll(why(err), "\n", ". ") + ". To try it again, " + command)
			return
		}
		if !used {
			p(fmt.Sprintf("New accounts get numbers below %d from now on, because of UID_MAX and GID_MAX in %s: those from there on are for sites", minUID, loginDefs))
			return
		}
	}
	p(fmt.Sprintf("useradd can give a new account a number from %d to %d, which are for sites. The setup leaves %s as it is. To have it give lower ones, %s", minUID, maxUID, loginDefs, command))
}

// wasSetUp reports whether a setup has come to the panel before, or there is or was a site. This one makes the first of these files
// only after it has looked at the numbers.
func (a *Agent) wasSetUp() (bool, error) {
	for _, path := range []string{PanelVhost, accountsPath} {
		if there, err := a.exists(path); err != nil || there {
			return there, err
		}
	}
	users, err := a.ids("/etc/passwd")
	for name := range users {
		if sshd.Match(siteUsers, name) {
			return true, err
		}
	}
	return false, err
}

// unchanged is an error after which everything is as before.
func unchanged(err error, format string, args ...any) error {
	return rpc.Failed(fmt.Sprintf(format, args...)+"\nNothing was changed", err)
}

// why is the reason for an error in words for root, who may see all of it.
func why(err error) string {
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return reported.Message
	}
	if text := complaint(err); text != "" {
		return text
	}
	return err.Error()
}

// readFile returns a file as it is.
func readFile(path string) (f file, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return f, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return f, fmt.Errorf("%s: owner unknown", path)
	}
	data, err := os.ReadFile(path)
	return file{path: path, data: data, mode: info.Mode().Perm(), uid: int(st.Uid), gid: int(st.Gid)}, err
}
