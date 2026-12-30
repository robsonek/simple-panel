package agent

import (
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
	// somewhere never belong to another one. Whoever has one of them counts as a site.
	minUID = 20000
	maxUID = 29999

	// FirstSiteUID is for the setup, which has everybody else get numbers below it.
	FirstSiteUID = minUID
)

// accounts records which system users belong to the panel. An entry is written
// before its user is created and removed after everything else of the site, so
// that the panel knows a site at every moment of its existence.
type accounts struct {
	NextUID int                // 0 if there is no record yet, see startOfNumbers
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

// count makes all numbers that were found count as used. The record says them by itself, unless it is lost or somebody has put back
// an earlier one. It reports whether that changes anything.
func (accts *accounts) count(users, groups map[string]int, found foundNumbers) (changed bool) {
	sites := slices.Clone(found.sites)
	for _, acct := range accts.Users {
		sites = append(sites, acct.UID)
	}
	before := accts.NextUID
	if before == 0 {
		accts.NextUID = startOfNumbers(users, groups, found.trace || len(sites) > 0)
	}
	for _, id := range sites { // sites that are gone can have had those before it
		accts.NextUID = max(accts.NextUID, id+1)
	}
	return accts.NextUID != max(before, minUID)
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
	return accts.count(users, groups, found), nil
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

// beforeRemoval belongs before everything that takes the last thing away that says a number of a site. Without an error the record
// has it. The caller has changeLock.
func (a *Agent) beforeRemoval(domain ident.Domain) error {
	if err := a.rememberNumbers(domain); err != nil {
		return notCounted(err)
	}
	return nil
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
	if _, err := a.learn(accts, users, groups, domain); err != nil { // in the same record as the new number, before anything can fail
		return account{}, notCounted(err)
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
	sites []int // that a site has or had
	trace bool  // something speaks for a site, also without its number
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
	)
	return found, err
}

// numbersOf returns those of a site that are not in the record and go with the end of a restore. It looks at nothing else.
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
	return found, nil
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
// lost. If anything speaks for an earlier site, every number up to the highest that anybody has counts as used. What deleted sites
// have left somewhere must not become that of a new one.
//
// Of sites that were all deleted before the record was lost, nothing may be left that speaks for them. Then a new site can get one
// of their numbers: nothing on the server says that they were there.
func startOfNumbers(users, groups map[string]int, was bool) int {
	next := minUID
	for _, ids := range []map[string]int{users, groups} {
		for _, id := range ids {
			if was && id >= next && id <= maxUID {
				next = id + 1
			}
		}
	}
	return next
}
