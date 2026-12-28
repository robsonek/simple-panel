package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strconv"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// useradd gives a new account the highest number below UID_MAX and one more. So once there is a site, a person gets a number of
// the range for sites, unless UID_MAX is below it. adduser, and useradd for an account of the system, count from below.
//
// loginDefs belongs to the owner. Only the setup changes it by itself, and only as long as the numbers there are those of
// Debian. On a server that has been set up, the page Server recommends the command.
const (
	loginDefs = "/etc/login.defs"

	debianLastID = 60000 // UID_MAX and GID_MAX, which useradd also has without the file
	debianMinID  = 1000  // the same for UID_MIN and GID_MIN

	numbersNote = "# From simple-panel: sites have the numbers from 20000 to 29999, and useradd would go on from there."
)

// lastIDs finds the lines with the last numbers for people.
var lastIDs = regexp.MustCompile(`(?m)^([ \t]*[UG]ID_MAX[ \t]+)(\S+)`)

// numberLimits is what loginDefs says about users or groups, for the prefix "UID" or "GID".
type numberLimits struct{ first, last int64 }

// ofSites: a new account can get a number of a site.
func (l numberLimits) ofSites() bool { return l.first <= maxUID && l.last >= minUID }

// numberLimitsIn reads them as useradd does: the last line counts.
func numberLimitsIn(data []byte, prefix string) (numberLimits, error) {
	l := numberLimits{debianMinID, debianLastID}
	for name, value := range map[string]*int64{prefix + "_MIN": &l.first, prefix + "_MAX": &l.last} {
		for _, line := range regexp.MustCompile(`(?m)^[ \t]*`+name+`[ \t]+(\S+)`).FindAllSubmatch(data, -1) {
			number, err := strconv.ParseInt(string(line[1]), 0, 64)
			if err != nil {
				return l, fmt.Errorf("%s: %s is %q, which is no number", loginDefs, name, tail(string(line[1])))
			}
			*value = number
		}
	}
	return l, nil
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
	if users, err = numberLimitsIn(present.data, "UID"); err == nil {
		groups, err = numberLimitsIn(present.data, "GID")
	}
	return present, users, groups, err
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
	data := lastIDs.ReplaceAll(present.data, fmt.Appendf(nil, "${1}%d", minUID-1))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, "\n"+numbersNote+"\n"...)
	for _, prefix := range []string{"UID", "GID"} {
		if limits, err := numberLimitsIn(data, prefix); err != nil {
			return false, unchanged(err, "%v", err)
		} else if limits.ofSites() { // there is no such line
			data = fmt.Appendf(data, "%s_MAX\t\t\t%d\n", prefix, minUID-1)
		}
	}
	p(fmt.Sprintf("Setting UID_MAX and GID_MAX in %s to %d", loginDefs, minUID-1))
	if err := sysrun.WriteFile(present.path, data, present.mode, present.uid, present.gid); err != nil { // in one step
		return false, unchanged(err, "%s cannot be written: %v", loginDefs, err)
	}
	p("New accounts get a number below those of sites from now on. Those that are there already keep theirs")
	return true, nil
}

// SetUpUserNumbers is SetUserNumbers for the setup, which leaves alone what somebody has chosen, and names it.
func SetUpUserNumbers(ctx context.Context, root string, owner func(uid, gid int) (int, int), p rpc.Progress) {
	a := New(nil)
	a.root, a.owner = root, owner
	_, users, groups, err := a.userNumbers()
	switch {
	case err != nil:
		p("Warning: it cannot be told which numbers new accounts get: " + err.Error())
		return
	case !users.ofSites() && !groups.ofSites():
		return
	case users.last == debianLastID && users.first < minUID && groups.last == debianLastID && groups.first < minUID:
		if _, err = a.SetUserNumbers(ctx, func(string) {}); err == nil {
			p(fmt.Sprintf("New accounts get numbers below %d from now on, because of UID_MAX and GID_MAX in %s: those from there on are for sites", minUID, loginDefs))
			return
		}
		slog.Error("the numbers of new accounts cannot be limited", "error", err)
	}
	p(fmt.Sprintf("Warning: useradd can give a new account a number from %d to %d, which are for sites. To see how to change that, open the page Server of the panel once it runs", minUID, maxUID))
}

// NumbersForPeople are arguments for useradd with which an account gets no number of a site, if it could get one otherwise.
func NumbersForPeople(root string) (args []string, err error) {
	a := New(nil)
	a.root = root
	_, users, groups, err := a.userNumbers()
	if err != nil {
		return nil, err
	}
	for i, limits := range []numberLimits{users, groups} {
		if prefix := []string{"UID", "GID"}[i]; limits.ofSites() {
			args = append(args, "--key", fmt.Sprintf("%s_MIN=%d", prefix, min(limits.first, debianMinID)), "--key", fmt.Sprintf("%s_MAX=%d", prefix, minUID-1))
		}
	}
	return args, nil
}
