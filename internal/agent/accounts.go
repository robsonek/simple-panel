package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	accountsPath = stateDir + "/accounts.json"

	// IDs of site users. Each is used once, so that files a deleted site left
	// somewhere never belong to another one. Whoever has one of them counts as a site. No site gets the last one, with which
	// guardSites tries its programs.
	minUID = 20000
	maxUID = 29999

	// FirstSiteUID is for the setup, which has everybody else get numbers below it.
	FirstSiteUID = minUID
)

// accounts records which system users belong to the panel. An entry is written
// before its user is created and removed after everything else of the site, so
// that the panel knows a site at every moment of its existence.
//
// Nothing else says which numbers were used. So the first setup writes it, and after that a file that is missing counts as
// a damaged one: whoever took it for empty would forget all sites, and give their numbers to others.
type accounts struct {
	NextUID int
	Users   map[string]account // by user name
}

// account is a site user. The group has the same name and number.
type account struct {
	Domain ident.Domain
	UID    int
}

func (a *Agent) loadAccounts() (accounts, error) {
	var accts accounts
	data, err := os.ReadFile(a.at(accountsPath))
	if err == nil {
		err = json.Unmarshal(data, &accts)
	}
	if err == nil {
		err = accts.check()
	}
	if err != nil {
		return accounts{}, rpc.Failed(accountsPath+" is missing or damaged: the sites go on, but the panel can neither change their settings nor create or delete one until you put back the copy that each backup of the panel has, see \"When something goes wrong\" on the page Backups of the documentation", err)
	}
	if accts.Users == nil {
		accts.Users = map[string]account{}
	}
	return accts, nil
}

// check refuses the whole record for one entry that cannot be true: root ends processes, gives files away and deletes
// directories by what it says, and somebody may have written it by hand.
func (accts accounts) check() error {
	if accts.NextUID < minUID || accts.NextUID > maxUID {
		return fmt.Errorf("NextUID is %d", accts.NextUID)
	}
	of := map[int]string{}
	for name, acct := range accts.Users {
		switch other, twice := of[acct.UID]; {
		case acct.Domain == ident.Domain{} || ident.DeriveSiteUser(acct.Domain).String() != name:
			return fmt.Errorf("%q is not the user of the site %q", name, acct.Domain)
		case !isSite(acct.UID) || acct.UID >= accts.NextUID:
			return fmt.Errorf("%s has the number %d, and NextUID is %d", name, acct.UID, accts.NextUID)
		case twice:
			return fmt.Errorf("%s and %s have the number %d", name, other, acct.UID)
		}
		of[acct.UID] = name
	}
	return nil
}

// isSite reports whether a number can be that of a site. Whoever ends something by a number asks this first: "kill -1" with 0
// ends the whole server.
func isSite(uid int) bool { return uid >= minUID && uid < maxUID }

// notInRecord is the error for a site that is on this server and not in the record: somebody has put back a copy from before it was
// created.
func notInRecord(domain ident.Domain) error {
	return rpc.Failed(fmt.Sprintf("%s does not have %s, which is on this server, so nothing was changed. Add it there first, see \"When something goes wrong\" on the page Backups of the documentation", accountsPath, domain), nil)
}

// SetUpAccounts writes the record if this is the first setup, in which there was no site yet. Otherwise it only says whether
// something is wrong with it.
func (a *Agent) SetUpAccounts(first bool) error {
	there, err := a.exists(accountsPath)
	if err != nil {
		return err
	}
	if first && !there {
		users, _, err := a.usersAndGroups()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(slices.Collect(maps.Keys(users)), func(name string) bool { return sshd.Match(siteUsers, name) }) {
			return a.saveAccounts(accounts{NextUID: minUID})
		}
	}
	_, err = a.loadAccounts()
	return err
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
			return rpc.Conflict(fmt.Sprintf("the user name %s already belongs to the site %s", name, a.called(acct.Domain)))
		}
		return nil
	}
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return err
	}
	if _, ok := users[name]; ok {
		if there, err := a.exists(specPath(domain)); err != nil {
			return err
		} else if there {
			return notInRecord(domain)
		}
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
	accts.Users = maps.Clone(accts.Users)
	acct, err := a.numberFor(&accts, user.String(), domain)
	if err != nil {
		return 0, err
	}
	return acct.UID, a.createAccount(ctx, acct, user.String())
}

// numberFor returns the number that a site has or gets, and records it.
func (a *Agent) numberFor(accts *accounts, name string, domain ident.Domain) (account, error) {
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return account{}, err
	}
	if acct, ok := accts.Users[name]; ok {
		return acct, nil
	}
	uid, err := nextUID(accts.NextUID, users, groups)
	if err != nil {
		return account{}, err
	}
	acct := account{domain, uid}
	accts.NextUID = uid + 1
	accts.Users[name] = acct
	// Before the user exists, so that no crash can make the number free again.
	if err := a.saveAccounts(*accts); err != nil {
		return acct, err
	}
	return acct, nil
}

func (a *Agent) createAccount(ctx context.Context, acct account, name string) error {
	id := strconv.Itoa(acct.UID)
	exists := func(ids map[string]int) (bool, error) {
		got, ok := ids[name]
		if ok && got != acct.UID {
			return false, fmt.Errorf("%s has the number %d instead of %d", name, got, acct.UID)
		}
		return ok, nil
	}
	if err := a.changeIDs(ctx, "/etc/group", exists, "/usr/sbin/groupadd", "--gid", id, name); err != nil {
		return err
	}
	// useradd locks the password. The defaults of the server can have accounts expire some time
	// after their password was set, which nobody ever does here. Nobody can log in before it is
	// certain what sshd does with sites, see letIn.
	return a.changeIDs(ctx, "/etc/passwd", exists, "/usr/sbin/useradd",
		"--uid", id, "--gid", id, "--no-user-group",
		"--home-dir", siteHome(acct.Domain), "--no-create-home",
		"--shell", noShell, "--expiredate", closedDay, "--inactive", "-1", "--key", "PASS_MAX_DAYS=-1",
		// No further IDs for user namespaces.
		"--key", "SUB_UID_COUNT=0", "--key", "SUB_GID_COUNT=0",
		name)
}

// removeAccount deletes the system user and group of a site.
func (a *Agent) removeAccount(ctx context.Context, name string) error {
	if err := a.changeIDs(ctx, "/etc/passwd", notThere(name), "/usr/sbin/userdel", name); err != nil {
		return err
	}
	if err := a.keepExpiry(name, ""); err != nil {
		return err
	}
	return a.removeGroup(ctx, name)
}

// removeGroup is for the group that userdel has left, which it usually removes as well.
func (a *Agent) removeGroup(ctx context.Context, name string) error {
	return a.changeIDs(ctx, "/etc/group", notThere(name), "/usr/sbin/groupdel", name)
}

func notThere(name string) func(map[string]int) (bool, error) {
	return func(ids map[string]int) (bool, error) {
		_, there := ids[name]
		return !there, nil
	}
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
// has.
func nextUID(next int, users, groups map[string]int) (int, error) {
	taken := map[int]bool{}
	for _, ids := range []map[string]int{users, groups} {
		for _, id := range ids {
			taken[id] = true
		}
	}
	for next = max(next, minUID); taken[next]; next++ {
	}
	if next >= maxUID {
		return 0, rpc.Conflict(fmt.Sprintf("there is no number left for the user of another site: they end with %d, and each is used once", maxUID-1))
	}
	return next, nil
}
