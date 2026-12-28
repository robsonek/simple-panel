package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	accountsPath = stateDir + "/accounts.json"

	// IDs of site users. Each is used once, so that files a deleted site left
	// somewhere never belong to another one. A person can have one as well, see people.
	minUID = 20000
	maxUID = 29999
	// fewUIDs that are left for new sites are no reason to go on without somebody who can make room.
	fewUIDs = 100
)

// accounts records which system users belong to the panel. An entry is written
// before its user is created and removed after everything else of the site, so
// that the panel knows a site at every moment of its existence.
type accounts struct {
	NextUID int                // 0 if there is no record yet, see startOfNumbers
	Seen    []int              `json:",omitempty"` // numbers from NextUID on that others had: what is left of them must not become that of a site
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

// people returns the accounts of /etc/passwd with a number of the range for sites that are no sites, by number: useradd gives the highest
// number and one more. What keeps sites from something by the range lets them alone.
//
// Everything else there counts as a site, because a mistake must never open one: a number without an account there, such as what is
// left of a site or somebody of a directory such as LDAP, one that a site has or had when its deletion was cut off, whoever has it now, and an account whose name is
// that of a site. No site can make an account, so none can become one of these.
func (a *Agent) people() ([]api.Person, error) {
	users, err := a.ids("/etc/passwd")
	if err != nil {
		return nil, err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	ofSite := map[int]bool{}
	for _, acct := range accts.Users {
		ofSite[acct.UID] = true
	}
	for name, id := range users {
		if sshd.Match(siteUsers, name) {
			ofSite[id] = true
		}
	}
	var people []api.Person
	for name, id := range users {
		if id >= minUID && id <= maxUID && !ofSite[id] {
			people = append(people, api.Person{Name: name, UID: id})
		}
	}
	slices.SortFunc(people, func(a, b api.Person) int { return cmp.Or(a.UID-b.UID, strings.Compare(a.Name, b.Name)) })
	return people, nil
}

// sharedNumbers returns the accounts that have the number of a site without being its user. They count as the site in everything.
func (a *Agent) sharedNumbers() (all []api.SharedNumber, err error) {
	accts, err := a.loadAccounts()
	if err != nil {
		return nil, err
	}
	users, err := a.ids("/etc/passwd")
	if err != nil {
		return nil, err
	}
	sites := map[int]string{} // by number
	for user, acct := range accts.Users {
		sites[acct.UID] = user
	}
	for _, name := range slices.Sorted(maps.Keys(users)) {
		if user, ok := sites[users[name]]; ok && name != user {
			all = append(all, api.SharedNumber{Person: api.Person{Name: name, UID: users[name]}, Site: accts.Users[user].Domain})
		}
	}
	return all, nil
}

// peopleUIDs are the numbers of people. If nobody can tell who they are, all of the range is for sites.
func (a *Agent) peopleUIDs() []int {
	people, err := a.people()
	said := ""
	if err != nil {
		said = err.Error()
	}
	a.mu.Lock()
	before := a.saidPeople
	a.saidPeople = said
	a.mu.Unlock()
	if err != nil && said != before { // it is asked every few seconds
		slog.Error("it cannot be told which accounts with a number of the range for sites are people, so they are kept from the same as sites", "error", err)
	}
	var uids []int
	for _, person := range people {
		uids = append(uids, person.UID)
	}
	return slices.Compact(uids)
}

// remember adds the numbers of the range that others than sites have at present, as an account or a group, and those in more, and
// reports whether that changes anything. No site gets one of them later either. The user of a site that the record lacks is no
// other: his number says that the record is an earlier one, see count.
func (accts *accounts) remember(users, groups map[string]int, more ...int) bool {
	seen := slices.Concat(accts.Seen, more)
	for _, ids := range []map[string]int{users, groups} {
		for name, id := range ids {
			if !sshd.Match(siteUsers, name) && id >= minUID && id <= maxUID {
				seen = append(seen, id)
			}
		}
	}
	slices.Sort(seen)
	seen = slices.DeleteFunc(slices.Compact(seen), func(id int) bool { return id < accts.NextUID })
	if slices.Equal(seen, accts.Seen) {
		return false
	}
	accts.Seen = seen
	return true
}

// used reports whether no new site gets a number any more.
func (accts *accounts) used(id int) bool {
	return id < accts.NextUID || slices.Contains(accts.Seen, id)
}

// count makes all numbers that were found count as used, and those that others have. The record says them by itself, unless it is
// lost or somebody has put back an earlier one. It reports whether that changes anything.
func (accts *accounts) count(users, groups map[string]int, found foundNumbers) (changed bool, err error) {
	sites := slices.Clone(found.sites)
	for _, acct := range accts.Users {
		sites = append(sites, acct.UID)
	}
	if accts.NextUID == 0 {
		// Written down also without a new site: if whoever has the highest number goes later, nothing says any more where it was.
		if accts.NextUID, err = startOfNumbers(users, groups, sites, found.trace || len(sites) > 0); err != nil {
			return false, err
		}
		changed = accts.NextUID > minUID
	}
	person := map[int]bool{}
	for _, ids := range []map[string]int{users, groups} {
		for name, id := range ids {
			person[id] = person[id] || !sshd.Match(siteUsers, name)
		}
	}
	single := slices.Clone(found.others)
	slices.Sort(sites)
	for _, id := range sites {
		switch {
		case accts.used(id):
		case person[id] || maxUID-id < fewUIDs: // the numbers below it stay for sites
			single = append(single, id)
		default: // sites that are gone can have had those before it
			accts.NextUID, changed = id+1, true
		}
	}
	return accts.remember(users, groups, single...) || changed, nil
}

// learn is count for what is on the server. domain is the site that is about to go or to come, if any.
//
// If something cannot be read, such as a mount of the owner in /var/www whose other end is gone, a record goes without the search:
// then only the numbers of this site have to be certain, or nobody could delete it. If that record is an earlier one that somebody
// has put back, others may be missing in it until the search works again. Without a record, the search is all that protects.
func (a *Agent) learn(accts *accounts, users, groups map[string]int, domain ident.Domain) (changed bool, err error) {
	found, err := a.searchNumbers()
	if err != nil && accts.NextUID != 0 {
		slog.Warn("not everything could be searched for numbers of sites, so only the record counts", "error", err)
		found, err = a.numbersOf(domain)
	}
	if err != nil {
		return false, err
	}
	return accts.count(users, groups, found)
}

// rememberNumbers does that without a new site. The caller has changeLock.
func (a *Agent) rememberNumbers(domain ident.Domain) error {
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return err
	}
	if changed, err := a.learn(&accts, users, groups, domain); err != nil || !changed {
		return err
	}
	return a.saveAccounts(accts)
}

// rememberPeople writes down which numbers others than sites have. Without a record, where the numbers begin has to be searched
// first: that is for the function that it returns, once there are rules, because it can take long. An error is only logged: the
// rules must not be missing for it, and whatever creates or removes a site stops at the same one.
func (a *Agent) rememberPeople() (afterwards func()) {
	say := func(err error) {
		if err != nil {
			slog.Error("the numbers of people cannot be written down, so a later site could get one of them", "error", err)
		}
	}
	accts, err := a.loadAccounts()
	if err == nil && accts.NextUID == 0 {
		return func() { say(a.rememberNumbers(ident.Domain{})) }
	}
	var users, groups map[string]int
	if err == nil {
		users, groups, err = a.usersAndGroups()
	}
	if err == nil && accts.remember(users, groups) {
		err = a.saveAccounts(accts)
	}
	say(err)
	return func() {}
}

// beforeRemoval belongs before everything that takes the last thing away that says a number of a site. Without an error the record
// has it, also if other numbers cannot be written down. The caller has changeLock.
func (a *Agent) beforeRemoval(domain ident.Domain) error {
	err := a.rememberNumbers(domain)
	if err == nil {
		return nil
	}
	if accts, loadErr := a.loadAccounts(); loadErr == nil && accts.NextUID != 0 {
		own, ownErr := a.numbersOf(domain)
		if acct, ok := accts.Users[ident.DeriveSiteUser(domain).String()]; ok {
			own.sites = append(own.sites, acct.UID)
		}
		if ownErr == nil && !slices.ContainsFunc(own.sites, func(id int) bool { return !accts.used(id) }) {
			slog.Error("the numbers of others cannot be written down, so a later site could get one of them", "error", err)
			return nil
		}
	}
	return notCounted(err)
}

// notCounted is the error for the owner if the record does not have the numbers of sites and cannot get them.
func notCounted(err error) error {
	if isReported(err) {
		return err
	}
	const risk = "A new site could get the number of an earlier one, with files that this one has left, so nothing was changed. Nothing is lost. "
	if where, ok := errors.AsType[unreadable](err); ok {
		return rpc.Failed(fmt.Sprintf("it cannot be told which numbers sites have had, because %s cannot be read. "+risk+"Repair that, or unmount it if it is from another server, and then try again", where.path), err)
	}
	next := "Look that the file can be read and written and that the disk is not full"
	if errors.Is(err, syscall.ENOSPC) {
		next = "The disk of the server is full: make space"
	}
	return rpc.Failed(fmt.Sprintf("the numbers that sites have had could not be written down in %s. "+risk+next+", and then try again", accountsPath), err)
}

// othersWith returns who else has the number of the user of a site, and whether that user still has it.
func (a *Agent) othersWith(user string, uid int) (others []string, own bool, err error) {
	users, err := a.ids("/etc/passwd")
	if err != nil {
		return nil, false, err
	}
	for name, id := range users {
		if id == uid && name != user {
			others = append(others, name)
		}
	}
	slices.Sort(others)
	return others, users[user] == uid, nil
}

// gone reports whether the number of a site belongs to somebody else by now, and nothing of the site has it any more: a deletion
// that was cut off had ended everything with the number before that, and says so in endedMarker, or nothing of the site has ever
// run. Otherwise somebody has deleted the user by hand, whether his files are there or not, and what the site has left running
// cannot be told from what the other one runs. That is an error: to end it could hit him, and to leave it would make it his.
func (a *Agent) gone(user string, uid int) (bool, error) {
	others, own, err := a.othersWith(user, uid)
	if err != nil || own || len(others) == 0 {
		return false, err
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return false, err
	}
	domain := accts.Users[user].Domain
	if number, err := a.unfinished(endedMarker(domain)); err != nil || number == strconv.Itoa(uid) {
		return err == nil, err
	}
	if made, err := a.wasMade(domain); err != nil || !made {
		return err == nil, err
	}
	return false, numberTaken(user, uid, others[0])
}

// endedMarker is there while a site is being deleted of which nothing runs any more, and has the number of its user. It goes only
// after the record of the account, for which it is the proof. If one is left over, a later site of this name has another number,
// and takes it away once that is written down.
func endedMarker(domain ident.Domain) string { return "ended:" + domain.String() }

// wasMade reports whether the creation of a site has come so far that anything could run for it: its directory comes before that
// and its spec before PHP. A deletion takes both away only after it has ended everything. If root has deleted both by hand and the
// user as well, while an SSH session of the site is open, and somebody has got the number, that session is taken for his.
func (a *Agent) wasMade(domain ident.Domain) (bool, error) {
	if home, err := a.exists(siteHome(domain)); err != nil || home {
		return home, err
	}
	return a.exists(specPath(domain))
}

// numberTaken is the error if somebody else has the number of a site of which something can be left. Once he has another one,
// the site can get its user back, and can be deleted.
func numberTaken(user string, uid int, other string) error {
	return rpc.Conflict(fmt.Sprintf("the system user %s of the site is missing, and its number %d belongs to %s now, so what the two run cannot be told apart. Nothing was changed. Give %[3]s another number, as the documentation says under \"Accounts for people\", and then apply the settings of the site again or delete it", user, uid, other))
}

// refuseOthers refuses to end everything of a site if that could hit somebody else: if he has its number in the place of its
// user, or shares it, which only "useradd -o" does.
func (a *Agent) refuseOthers(user string, uid int) error {
	if _, err := a.gone(user, uid); err != nil {
		return err
	}
	others, own, err := a.othersWith(user, uid)
	if err != nil || !own || len(others) == 0 {
		return err
	}
	return rpc.Conflict(fmt.Sprintf("the user %s of the site has the number %d together with another account (%s), so whatever that one runs would be ended as well. Nothing was changed. The other account needs a number of its own first: see \"Accounts for people\" in the documentation", user, uid, strings.Join(others, ", ")))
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
//
// Accounts of a directory such as LDAP are not in /etc/passwd. useradd knows them and refuses their numbers, so a new site gets
// the next one then. Each number that was tried counts as used, up to most of them for one attempt.
func (a *Agent) ensureAccount(ctx context.Context, accts accounts, user ident.SiteUser, domain ident.Domain) (int, error) {
	const most = 200 // in a row
	name := user.String()
	accts.Users = maps.Clone(accts.Users)
	for range most {
		acct, err := a.numberFor(ctx, &accts, name, domain)
		if err != nil {
			return 0, err
		}
		if err = a.createAccount(ctx, acct, name); !errors.Is(err, errNumberTaken) {
			return acct.UID, err
		}
		if files, err := a.exists(siteHome(domain)); err != nil {
			return 0, err
		} else if files {
			return 0, numberTaken(name, acct.UID, "an account of a directory such as LDAP")
		}
		if err := a.removeGroup(ctx, name); err != nil {
			return 0, err
		}
		delete(accts.Users, name) // the number is not used again
	}
	return 0, fmt.Errorf("the numbers of %d accounts in a row belong to others", most)
}

// numberFor returns the number that a site has or gets, and records it.
func (a *Agent) numberFor(ctx context.Context, accts *accounts, name string, domain ident.Domain) (account, error) {
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return account{}, err
	}
	acct, ok := accts.Users[name]
	if ok {
		if ok, err = a.keepsNumber(ctx, acct, name, users, groups); err != nil || ok {
			return acct, err
		}
	}
	if _, err := a.learn(accts, users, groups, domain); err != nil { // in the same record as the new number, before anything can fail
		return account{}, notCounted(err)
	}
	uid, err := nextUID(accts.NextUID, users, groups, accts.Seen)
	if err != nil {
		return account{}, err
	}
	acct = account{domain, uid}
	accts.NextUID = uid + 1
	accts.Users[name] = acct
	accts.remember(nil, nil) // without those below it
	// Before the user exists, so that no crash can make the number free again.
	if err := a.saveAccounts(*accts); err != nil {
		return acct, err
	}
	// Only now: without the record, what an earlier site of this name has left there can be all that still says its number. It
	// proves nothing about this one, which has another number.
	if err := a.remove(markerPath(endedMarker(domain))); err != nil {
		slog.Warn("the proof that an earlier site has ended stays", "site", domain.String(), "error", err)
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

// keepsNumber reports whether a site that is recorded can have its number. Somebody else may have got it before the user of the
// site was created, or after somebody has deleted that user. Then the site needs another one, which is only possible as long as
// it has no files: they would belong to him.
func (a *Agent) keepsNumber(ctx context.Context, acct account, name string, users, groups map[string]int) (bool, error) {
	if _, there := users[name]; there {
		return true, nil
	}
	other := ""
	for _, ids := range []map[string]int{users, groups} {
		for _, candidate := range slices.Sorted(maps.Keys(ids)) {
			if other == "" && candidate != name && ids[candidate] == acct.UID {
				other = candidate
			}
		}
	}
	if other == "" {
		return true, nil
	}
	if files, err := a.exists(siteHome(acct.Domain)); err != nil {
		return false, err
	} else if files {
		return false, numberTaken(name, acct.UID, other)
	}
	// Its group may be there already, with the number that the site cannot keep.
	return false, a.removeGroup(ctx, name)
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

// numberInUse is how useradd and groupadd end if somebody has the number already.
const numberInUse = 4

var errNumberTaken = errors.New("somebody else has the number")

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
			if exit, ok := errors.AsType[*sysrun.ExitError](err); ok && exit.Code == numberInUse && strings.HasSuffix(program, "add") {
				if ok, err := done(); ok || err != nil { // an earlier attempt has only finished now
					return err
				}
				return fmt.Errorf("%w: %w", errNumberTaken, failed)
			}
		}
	}
	return failed
}

// nextUID returns the first number from next on that neither a user nor a group
// has, and that is not in seen.
func nextUID(next int, users, groups map[string]int, seen []int) (int, error) {
	taken := map[int]bool{}
	for _, id := range seen {
		taken[id] = true
	}
	for _, ids := range []map[string]int{users, groups} {
		for _, id := range ids {
			taken[id] = true
		}
	}
	for next = max(next, minUID); taken[next]; next++ {
	}
	if next > maxUID {
		return 0, rpc.Conflict(fmt.Sprintf("there is no number left for the user of another site: they end with %d, and each is used once. If most of them were never used, because %s was lost at some time, set NextUID in that file to the first number after which nobody has had one", maxUID, accountsPath))
	}
	return next, nil
}

// siteTraces is what only a server has on which there was a site. The panel itself has a certificate too, whose directory is no
// domain.
var siteTraces = []string{specDir + "/*", siteLogDir + "/*", fpmDir + "/*", tlsDir + "/*.*", passwordDir + "/*", redisDir + "/*", api.CronDir + "/*", api.SiteBinDir + "/*", programDir + "/*",
	sshKeyDir + "/" + siteUsers, crontabDir + "/sp-" + siteUsers, unitDir + "/sp-*", unfinishedDir + "/*.*"}

// ownedBySites is what has the number of a site as its owner or group, besides the traces.
var ownedBySites = []string{webDir + "/*", filesParent + "/*/files", redisDataDir + "/*"}

// ownersOf returns the numbers of the owner and the group of a file. Replaced by tests.
var ownersOf = func(path string) ([]int, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if owner, ok := info.Sys().(*syscall.Stat_t); ok {
		return []int{int(owner.Uid), int(owner.Gid)}, nil
	}
	return nil, nil
}

// foundNumbers are numbers of the range.
type foundNumbers struct {
	sites  []int // that a site has or had
	others []int // of what somebody has put next to the sites
	trace  bool  // something speaks for a site, also without its number
}

func (f *foundNumbers) add(ids ...int) {
	f.sites = append(f.sites, slices.DeleteFunc(ids, func(id int) bool { return id < minUID || id > maxUID })...)
}

// unreadable is the error for something that has to be known.
type unreadable struct {
	path string
	error
}

func (e unreadable) Unwrap() error { return e.error }

// searchLimit is for all of a search. A mount whose other end is gone may never answer. Replaced by tests.
var searchLimit = 10 * time.Second

// searchNumbers looks at everything on the server but the record that says a number of a site. If something cannot be read, there is
// no answer. Only a disk that is not mounted looks as if nothing was there.
func (a *Agent) searchNumbers() (foundNumbers, error) {
	if at := a.searching.Load(); at != nil {
		return foundNumbers{}, unreadable{*at, errors.New("an earlier search still waits for it")}
	}
	type result struct {
		found foundNumbers
		err   error
	}
	done := make(chan result, 1)
	a.searching.Store(new("/etc/passwd"))
	go func() { // nobody can end a call that the kernel does not come back from
		var r result
		r.found, r.err = a.numbersOfSites()
		a.searching.Store(nil)
		done <- r
	}()
	select {
	case r := <-done:
		return r.found, r.err
	case <-time.After(searchLimit):
	}
	if at := a.searching.Load(); at != nil {
		return foundNumbers{}, unreadable{*at, errors.New("no answer")}
	}
	r := <-done
	return r.found, r.err
}

func (a *Agent) numbersOfSites() (found foundNumbers, err error) {
	users, groups, err := a.usersAndGroups()
	if err != nil {
		return found, err
	}
	for _, ids := range []map[string]int{users, groups} {
		for name, id := range ids {
			if sshd.Match(siteUsers, name) {
				found.trace = true
				found.add(id)
			}
		}
	}
	each := func(patterns []string, do func(path string) error) error {
		for _, pattern := range patterns {
			a.searching.Store(new(filepath.Dir(pattern)))
			paths, err := a.matching(pattern)
			if err != nil {
				return err
			}
			for _, path := range paths {
				a.searching.Store(&path)
				if err := do(path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	owners := func(path string) error {
		ids, err := a.numbersAt(path)
		if _, wrong := ident.ParseDomain(filepath.Base(path)); filepath.Dir(path) == webDir && wrong != nil {
			var other foundNumbers
			other.add(ids...)
			found.others = append(found.others, other.sites...)
			return err
		}
		found.add(ids...)
		return err
	}
	named := func(path string) error { // user-N.slice.d, user@N.service and the marker user-N
		text := strings.TrimLeft(strings.TrimPrefix(filepath.Base(path), "user"), "-@")
		text, _, _ = strings.Cut(text, ".")
		if id, err := strconv.Atoi(text); err == nil {
			found.add(id)
		}
		return nil
	}
	err = errors.Join(
		each(siteTraces, func(path string) error { found.trace = true; return owners(path) }),
		each(ownedBySites, owners),
		each([]string{unitDir + "/user-*.slice.d", unitDir + "/user@*.service", markerPath("user-*")}, named),
		each([]string{markerPath("ended:*")}, func(path string) error { return a.addEnded(&found, filepath.Base(path)) }),
	)
	return found, err
}

// numbersOf returns those of a site that are not in the record and go with a deletion that was cut off or the end of a restore. It
// looks at nothing else.
func (a *Agent) numbersOf(domain ident.Domain) (found foundNumbers, err error) {
	if domain == (ident.Domain{}) {
		return found, nil
	}
	paths := []string{newFiles(domain)}
	for _, name := range ident.RedisNames() {
		paths = append(paths, redisData(ident.DeriveSiteUser(domain).String(), name)+redisAside)
	}
	for _, path := range paths {
		ids, err := a.numbersAt(path)
		if err != nil {
			return found, err
		}
		found.add(ids...)
	}
	return found, a.addEnded(&found, endedMarker(domain))
}

// addEnded adds the number in the proof that nothing of a site runs any more, which a deletion takes away last.
func (a *Agent) addEnded(found *foundNumbers, marker string) error {
	text, err := a.unfinished(marker)
	if err != nil {
		return unreadable{markerPath(marker), err}
	}
	if id, err := strconv.Atoi(text); err == nil {
		found.add(id)
	}
	return nil
}

func (a *Agent) numbersAt(path string) ([]int, error) {
	ids, err := ownersOf(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, unreadable{path, err}
	}
	return ids, nil
}

// matching is filepath.Glob for whoever must know if a directory cannot be read, which that one takes for empty.
func (a *Agent) matching(pattern string) (paths []string, err error) {
	dirs, name := []string{filepath.Dir(pattern)}, filepath.Base(pattern)
	if strings.Contains(dirs[0], "*") {
		if dirs, err = a.matching(dirs[0]); err != nil {
			return nil, err
		}
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(a.at(dir))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, unreadable{dir, err}
		}
		for _, entry := range entries {
			if ok, err := filepath.Match(name, entry.Name()); err != nil {
				return nil, err
			} else if ok {
				paths = append(paths, filepath.Join(dir, entry.Name()))
			}
		}
	}
	return paths, nil
}

// startOfNumbers returns where the numbers of new sites begin without a record: either there was never a site, or the record is
// lost. If anything speaks for an earlier site, every number up to the highest that anybody has counts as used, whoever that is:
// useradd gives a person the one after the last site, so his says something about sites that are deleted. What they have left
// somewhere must not become that of a new one.
//
// Of sites that were all deleted before the record was lost, nothing may be left that speaks for them. If nobody has a number after
// theirs either, a new site can get one of them. Then nothing on the server says that they were there.
func startOfNumbers(users, groups map[string]int, traces []int, was bool) (int, error) {
	if !was {
		return minUID, nil
	}
	highest, other := minUID-1, "" // other is who has the highest number, if that is no site
	for _, ids := range []map[string]int{users, groups} {
		for _, name := range slices.Sorted(maps.Keys(ids)) {
			if id := ids[name]; id > highest && id <= maxUID && !sshd.Match(siteUsers, name) {
				highest, other = id, name
			}
		}
	}
	for _, id := range traces {
		if id > highest && id <= maxUID {
			highest, other = id, ""
		}
	}
	if highest == maxUID || other != "" && maxUID-highest < fewUIDs {
		way := "Bring that file back from a backup of the server"
		if other != "" {
			way = fmt.Sprintf("But %s has the number %d, after which there are too few. Give it another one, as the documentation says under \"Accounts for people\", or bring that file back from a backup of the server", other, highest)
		}
		return 0, rpc.Conflict(fmt.Sprintf("the record of which numbers sites have had is lost (%s), so a new site would get the one after the highest on this server. %s, and then try again", accountsPath, way))
	}
	return highest + 1, nil
}
