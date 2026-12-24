package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	accountsPath = stateDir + "/accounts.json"

	// IDs of site users. Each is used once, so that files a deleted site left
	// somewhere never belong to another one.
	minUID = 20000
	maxUID = 29999
)

// accounts records which system users belong to the panel. An entry is written
// before its user is created and removed after everything else of the site, so
// that the panel knows a site at every moment of its existence.
type accounts struct {
	NextUID int                // 0 if there is no record yet
	Users   map[string]account // by user name
}

// account is a site user. The group has the same name and number.
type account struct {
	Domain ident.Domain
	UID    int
}

func (a *Agent) loadAccounts() (accounts, error) {
	accts := accounts{Users: map[string]account{}}
	data, err := os.ReadFile(a.at(accountsPath))
	if errors.Is(err, fs.ErrNotExist) {
		return accts, nil
	}
	if err != nil {
		return accts, err
	}
	if err := json.Unmarshal(data, &accts); err != nil {
		return accts, fmt.Errorf("%s: %w", accountsPath, err)
	}
	if accts.Users == nil {
		accts.Users = map[string]account{}
	}
	return accts, nil
}

func (a *Agent) saveAccounts(accts accounts) error {
	data, err := json.MarshalIndent(accts, "", "  ")
	if err != nil {
		return err
	}
	return a.writeFile(file{path: accountsPath, data: append(data, '\n'), mode: 0o600})
}

// ids reads the numbers of all users from /etc/passwd or groups from /etc/group.
func (a *Agent) ids(path string) (map[string]int, error) {
	data, err := os.ReadFile(a.at(path))
	if err != nil {
		return nil, err
	}
	ids := map[string]int{}
	for line := range strings.Lines(string(data)) {
		fields := strings.Split(line, ":")
		if len(fields) < 3 {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSpace(fields[2]))
		if err != nil {
			return nil, fmt.Errorf("%s: the entry %q has no number", path, fields[0])
		}
		ids[fields[0]] = id
	}
	return ids, nil
}

func (a *Agent) usersAndGroups() (users, groups map[string]int, err error) {
	if users, err = a.ids("/etc/passwd"); err != nil {
		return nil, nil, err
	}
	groups, err = a.ids("/etc/group")
	return users, groups, err
}

// checkAccount refuses a user name that the site cannot have, before anything is
// changed.
func (a *Agent) checkAccount(accts accounts, user ident.SiteUser, domain ident.Domain) error {
	name := user.String()
	if acct, ok := accts.Users[name]; ok {
		if acct.Domain != domain {
			return rpc.Conflict(fmt.Sprintf("the user name %s already belongs to the site %s", name, acct.Domain))
		}
		return nil
	}
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return err
	}
	if _, ok := users[name]; ok {
		return rpc.Conflict(fmt.Sprintf("the system user %s exists but was not created by the panel", name))
	}
	if _, ok := groups[name]; ok {
		return rpc.Conflict(fmt.Sprintf("the system group %s exists but was not created by the panel", name))
	}
	return nil
}

// ensureAccount creates the system user and group of a site unless they exist,
// and returns their number. checkAccount must have accepted them.
func (a *Agent) ensureAccount(ctx context.Context, accts accounts, user ident.SiteUser, domain ident.Domain) (int, error) {
	name := user.String()
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return 0, err
	}
	acct, ok := accts.Users[name]
	if !ok {
		uid, err := nextUID(accts.NextUID, users, groups)
		if err != nil {
			return 0, err
		}
		acct = account{domain, uid}
		accts.NextUID = uid + 1
		accts.Users = maps.Clone(accts.Users)
		accts.Users[name] = acct
		// Before the user exists, so that no crash can make the number free again.
		if err := a.saveAccounts(accts); err != nil {
			return 0, err
		}
	}
	id := strconv.Itoa(acct.UID)
	exists := func(ids map[string]int) (bool, error) {
		got, ok := ids[name]
		if ok && got != acct.UID {
			return false, fmt.Errorf("%s has the number %d instead of %d", name, got, acct.UID)
		}
		return ok, nil
	}
	if err := a.changeIDs(ctx, "/etc/group", exists, "/usr/sbin/groupadd", "--gid", id, name); err != nil {
		return 0, err
	}
	// useradd locks the password. The defaults of the server can have accounts expire some time
	// after their password was set, which nobody ever does here. Nobody can log in before it is
	// certain what sshd does with sites, see letIn.
	return acct.UID, a.changeIDs(ctx, "/etc/passwd", exists, "/usr/sbin/useradd",
		"--uid", id, "--gid", id, "--no-user-group",
		"--home-dir", siteHome(domain), "--no-create-home",
		"--shell", noShell, "--expiredate", closedDay, "--inactive", "-1", "--key", "PASS_MAX_DAYS=-1",
		// No further IDs for user namespaces.
		"--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0",
		name)
}

// removeAccount deletes the system user and group of a site.
func (a *Agent) removeAccount(ctx context.Context, name string) error {
	gone := func(ids map[string]int) (bool, error) {
		_, ok := ids[name]
		return !ok, nil
	}
	if err := a.changeIDs(ctx, "/etc/passwd", gone, "/usr/sbin/userdel", name); err != nil {
		return err
	}
	if err := a.keepExpiry(name, ""); err != nil {
		return err
	}
	// userdel usually removes the group as well.
	return a.changeIDs(ctx, "/etc/group", gone, "/usr/sbin/groupdel", name)
}

// Replaced by tests.
var accountDelay = time.Second

// changeIDs is changePasswd for a program that adds or removes an entry of path.
// done looks at the numbers of all entries.
func (a *Agent) changeIDs(ctx context.Context, path string, done func(map[string]int) (bool, error), program string, args ...string) error {
	return a.changePasswd(ctx, path, func() (bool, error) {
		ids, err := a.ids(path)
		if err != nil {
			return false, err
		}
		return done(ids)
	}, program, args...)
}

// changePasswd runs a program that changes path until done accepts what is there.
// The program may fail because another one holds the lock of these files; that can
// even be the same command, started by an agent that was killed.
func (a *Agent) changePasswd(ctx context.Context, path string, done func() (bool, error), program string, args ...string) error {
	failed := fmt.Errorf("%s did not change %s as expected", program, path)
	for attempt := range 11 {
		if ok, err := done(); ok || err != nil {
			return err
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(accountDelay):
			}
		}
		if _, err := a.run.Run(ctx, sysrun.Cmd{Path: program, Args: args}); err != nil {
			failed = withStderr(err)
		}
	}
	return failed
}

// nextUID returns the first number from next on that neither a user nor a group
// has. If next is 0, the record of used numbers is missing or was lost, and
// every number up to the highest existing one counts as used.
func nextUID(next int, users, groups map[string]int) (int, error) {
	taken := map[int]bool{}
	highest := minUID - 1
	for _, ids := range []map[string]int{users, groups} {
		for _, id := range ids {
			taken[id] = true
			if id <= maxUID {
				highest = max(highest, id)
			}
		}
	}
	if next == 0 {
		next = highest + 1
	}
	for next = max(next, minUID); taken[next]; next++ {
	}
	if next > maxUID {
		return 0, fmt.Errorf("all user IDs from %d to %d were used", minUID, maxUID)
	}
	return next, nil
}
