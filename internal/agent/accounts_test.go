package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func TestNextUID(t *testing.T) {
	for name, tt := range map[string]struct {
		next          int
		users, groups map[string]int
		want          int // 0 is an error
		people        []int
	}{
		"first":                   {0, map[string]int{"root": 0, "nobody": 65534}, nil, 20000, nil},
		"counted":                 {20007, nil, nil, 20007, nil},
		"taken by others":         {20007, map[string]int{"a": 20007}, map[string]int{"b": 20008}, 20009, nil},
		"others do not lift it":   {20007, map[string]int{"a": 29999}, nil, 20007, nil},
		"last":                    {29999, nil, nil, 29999, nil},
		"used up":                 {30000, nil, nil, 0, nil},
		"used up by someone else": {29999, map[string]int{"a": 29999}, nil, 0, nil},
		"people had them":         {20007, nil, nil, 20009, []int{20007, 20008, 29999}},
		"the first site":          {0, map[string]int{"a": 29999}, map[string]int{"a": 29999}, 20000, []int{29999}},
		"a person had the last":   {29999, nil, nil, 0, []int{29999}},
	} {
		got, err := nextUID(tt.next, tt.users, tt.groups, tt.people)
		if got != tt.want || (err != nil) != (tt.want == 0) {
			t.Errorf("%s: nextUID = %d, %v, want %d", name, got, err, tt.want)
		}
	}
}

// The lock of /etc/passwd may be held by another program for a moment, or the
// useradd of a killed agent may finish only now.
func TestAccountProgramsAreRepeated(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	attempts := 0
	s.before = func(line string) {
		if !strings.HasPrefix(line, "/usr/sbin/useradd") {
			return
		}
		if attempts++; attempts == 1 {
			s.fail["useradd"] = "useradd: cannot lock /etc/passwd; try again later."
			return
		}
		s.write("/etc/passwd", s.read("/etc/passwd")+spec.User.String()+":x:20000:20000::/:/\n")
		s.fail["useradd"] = "useradd: user exists"
	}
	s.apply(spec)
	if attempts != 2 {
		t.Errorf("%d attempts, want 2", attempts)
	}
}

// person adds an account that somebody has made.
func (s *server) person(name string, uid int) {
	s.t.Helper()
	s.write("/etc/passwd", s.read("/etc/passwd")+fmt.Sprintf("%s:x:%d:%d::/home/%s:/bin/bash\n", name, uid, uid, name))
	s.write("/etc/group", s.read("/etc/group")+fmt.Sprintf("%s:x:%d:\n", name, uid))
}

func (s *server) recordedUID(user string) int {
	s.t.Helper()
	accts, err := s.loadAccounts()
	if err != nil {
		s.t.Fatal(err)
	}
	return accts.Users[user].UID
}

func TestWhoIsAPerson(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.person("below", minUID-1)
	s.person("jan", minUID+1)
	s.person("ola", maxUID)
	s.person("above", maxUID+1)
	s.person("alias", minUID)             // of the site
	s.person("sp_lost_123456", minUID+2)  // a site whose record is gone
	s.person("sp_other_123456", minUID+3) // and one more, with somebody who has the same number
	s.person("both", minUID+3)
	want := []api.Person{{Name: "jan", UID: minUID + 1}, {Name: "ola", UID: maxUID}}
	if people, err := s.people(); err != nil || !slices.Equal(people, want) {
		t.Errorf("%v, %v", people, err)
	}
	if uids := s.peopleUIDs(); !slices.Equal(uids, []int{minUID + 1, maxUID}) {
		t.Errorf("%v", uids)
	}
	// A site whose user is gone keeps its number as long as it is recorded: something of it may still run.
	s.dropLine("/etc/passwd", spec.User.String())
	if people, err := s.people(); err != nil || !slices.Equal(people, want) {
		t.Errorf("without the user of the site: %v, %v", people, err)
	}
	// If it is not known who the sites are, nobody is let alone.
	s.write(accountsPath, "{")
	if uids := s.peopleUIDs(); len(uids) > 0 {
		t.Errorf("without the record: %v", uids)
	}
}

// Somebody can get the number of a site between its record and its user.
func TestASiteTakesNoNumberOfAPerson(t *testing.T) {
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	cut := func(t *testing.T, group bool) *server {
		s := newServer(t)
		s.write(accountsPath, fmt.Sprintf(`{"NextUID": 20001, "Users": {%q: {"Domain": "a.test", "UID": 20000}}}`, user))
		if group {
			s.write("/etc/group", s.read("/etc/group")+user+":x:20000:\n")
		}
		s.write("/etc/passwd", s.read("/etc/passwd")+"jan:x:20000:1000::/home/jan:/bin/bash\n")
		return s
	}
	for _, group := range []bool{false, true} {
		s := cut(t, group)
		s.apply(spec)
		users, groups, err := s.usersAndGroups()
		if err != nil || s.recordedUID(user) != 20001 || users[user] != 20001 || groups[user] != 20001 || users["jan"] != 20000 {
			t.Errorf("with a group: %t: %v %v, %v", group, users, groups, err)
		}
	}
	// With files, they would be his.
	s := cut(t, false)
	s.write("/var/www/a.test/public/index.html", "x")
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil || !strings.Contains(err.Error(), "belongs to jan now") || s.recordedUID(user) != 20000 {
		t.Errorf("with files: %v, number %d", err, s.recordedUID(user))
	}
}

func TestADeletionSparesPeople(t *testing.T) {
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	ends := func(line string) bool {
		return strings.Contains(line, "/usr/bin/kill") || strings.Contains(line, "stop user-20000.slice")
	}
	begin := func() *server {
		s := newServer(t)
		s.apply(spec)
		s.write("/proc/700/status", "Name:\tx\nState:\tS\nUid:\t20000\t20000\t20000\t20000\n")
		s.write("/proc/700/cgroup", "0::/user.slice/user-20000.slice/session-3.scope\n")
		s.write("/proc/700/stat", "700 (x) S 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 100 0\n")
		s.reset()
		return s
	}

	// Somebody has deleted the user by hand, and another one has got the number. Nobody can tell whose the process is.
	s := begin()
	s.dropLine("/etc/passwd", user)
	s.person("jan", 20000)
	taken := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "its number 20000 belongs to jan now") || len(s.lines()) > 0 {
			t.Errorf("%s: %v, %q", what, err, s.lines())
		}
	}
	taken("a deletion", s.removeSite(t.Context(), spec.Domain, func(string) {}))
	taken("a restore", s.checkRestorable(t.Context(), spec.Domain))
	taken("the end of its sessions", s.endSSHSessions(t.Context(), user, 20000))
	// He gets another number, as the error says. Then all of the site goes, also what still runs.
	s.dropLine("/etc/passwd", "jan")
	s.person("jan", 1500)
	ends700 := func(line string) {
		if strings.HasPrefix(line, "/usr/bin/kill") {
			if err := os.RemoveAll(s.at("/proc/700")); err != nil {
				t.Error(err)
			}
		}
	}
	s.before = ends700
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.exists("/proc/700/status"); ok || err != nil || s.recordedUID(user) != 0 {
		t.Errorf("something of the site is left: %t, %v", ok, err)
	}

	// Somebody has deleted the user with all of his files. That is no deletion of the site, and one that had only begun has ended
	// nothing either.
	s = begin()
	s.dropLine("/etc/passwd", user)
	if err := os.RemoveAll(s.at(siteHome(spec.Domain))); err != nil {
		t.Fatal(err)
	}
	s.person("jan", 20000)
	taken("a restore without the files", s.checkRestorable(t.Context(), spec.Domain))
	for _, begun := range []bool{false, true} {
		if begun {
			s.mark("a.test", markDelete)
		}
		taken("a deletion without the files", s.removeSite(t.Context(), spec.Domain, func(string) {}))
	}
	s.dropLine("/etc/passwd", "jan")
	s.person("jan", 1500)
	s.before = ends700
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.exists("/proc/700/status"); ok || err != nil || s.recordedUID(user) != 0 {
		t.Errorf("without the files, something of the site is left: %t, %v", ok, err)
	}

	// A deletion that was cut off after the user was gone, and somebody has got the number.
	s = begin()
	s.fail["/usr/sbin/groupdel"] = "cut off"
	if err := os.RemoveAll(s.at("/proc/700")); err != nil {
		t.Fatal(err)
	}
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err == nil {
		t.Fatal("it was not cut off")
	}
	delete(s.fail, "/usr/sbin/groupdel")
	s.write("/proc/700/status", "Name:\tx\nState:\tS\nUid:\t20000\t20000\t20000\t20000\n")
	s.person("jan", 20000)
	s.reset()
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if lines := s.lines(); slices.ContainsFunc(lines, ends) {
		t.Errorf("it ends what he runs: %q", lines)
	}
	if ok, err := s.exists(siteHome(spec.Domain)); ok || err != nil || s.recordedUID(user) != 0 {
		t.Errorf("the site is still there: %t, %v", ok, err)
	}
	if kind, err := s.unfinished(endedMarker(spec.Domain)); kind != "" || err != nil { // or a later site of this name had it
		t.Errorf("the marker is left: %q, %v", kind, err)
	}

	// Somebody has the same number on purpose.
	s = begin()
	s.person("alias", 20000)
	err := s.removeSite(t.Context(), spec.Domain, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "together with another account (alias)") || len(s.lines()) > 0 {
		t.Errorf("%v, %q", err, s.lines())
	}
	if err := s.checkRestorable(t.Context(), spec.Domain); err == nil || !strings.Contains(err.Error(), "alias") {
		t.Errorf("a restore: %v", err)
	}
	s.dropLine("/etc/passwd", "alias")
	if err := s.checkRestorable(t.Context(), spec.Domain); err != nil {
		t.Errorf("a restore without him: %v", err)
	}
}

// While a person has a number of the range, the rules for sites are not about him, and they follow the accounts.
func TestTheRulesSparePeople(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	n.person("jan", 20001)
	basis := n.networkFacts()
	n.mustEnsure()
	if table, _ := n.loaded(); !slices.Contains(n.elements["people"], "20001") || !strings.Contains(table, "meta skuid 20000-29999 meta skuid != @people goto site") {
		t.Errorf("%v, %s", n.elements["people"], table)
	}
	n.dropLine("/etc/passwd", "jan")
	if n.networkFacts() == basis {
		t.Error("nobody notices that somebody is gone")
	}
	n.mustEnsure()
	if len(n.elements["people"]) > 0 {
		t.Errorf("he is gone: %v", n.elements["people"])
	}
}

// What a person has left belongs to nobody, and not to the next site.
func TestNoSiteGetsTheNumberOfAFormerPerson(t *testing.T) {
	n := newNetKernel(t)
	first, second := phpSite(t, "a.test"), phpSite(t, "b.test")
	n.mustRequest(first)
	n.person("jan", 20001)
	n.person("ola", maxUID)
	n.mustEnsure()
	n.dropLine("/etc/passwd", "jan")
	n.dropLine("/etc/group", "jan")
	n.mustEnsure()
	n.mustRequest(second)
	accts, err := n.loadAccounts()
	if err != nil || accts.Users[second.User.String()].UID != 20002 || accts.NextUID != 20003 {
		t.Errorf("%+v, %v", accts, err)
	}
	n.mustEnsure()
	if accts, err = n.loadAccounts(); err != nil || !slices.Equal(accts.Seen, []int{maxUID}) { // no site can get the other one any more
		t.Errorf("%+v, %v", accts, err)
	}
}

// An account of a directory such as LDAP is not in /etc/passwd, and useradd refuses its number.
func TestASiteGoesPastTheNumbersOfADirectory(t *testing.T) {
	const inUse = "is not unique"
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	of := func(s *server, program string, numbers ...string) {
		s.before = func(line string) {
			if strings.HasPrefix(line, "/usr/sbin/"+program) && slices.ContainsFunc(numbers, func(n string) bool { return strings.Contains(line, "id "+n+" ") }) {
				s.fail[program] = inUse
			} else {
				delete(s.fail, program)
			}
		}
	}
	for _, program := range []string{"useradd", "groupadd"} {
		s := newServer(t)
		of(s, program, "20000", "20001")
		s.apply(spec)
		users, groups, err := s.usersAndGroups()
		if err != nil || users[user] != 20002 || groups[user] != 20002 || s.recordedUID(user) != 20002 {
			t.Errorf("%s: %v %v, %v", program, users, groups, err)
		}
		// One that has files keeps its number.
		s.dropLine("/etc/passwd", user)
		of(s, "useradd", "20002")
		if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil || !strings.Contains(err.Error(), "a directory such as LDAP") || s.recordedUID(user) != 20002 {
			t.Errorf("%s, with files: %v, number %d", program, err, s.recordedUID(user))
		}
	}
}

func TestWhoSharesTheNumberOfASite(t *testing.T) {
	s := settingsServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	s.person("alias", 20000)
	s.person("jan", 20001)
	want := []api.SharedNumber{{Person: api.Person{Name: "alias", UID: 20000}, Site: spec.Domain}}
	if got := s.settings(); !slices.Equal(got.Shared, want) || len(got.People) != 1 {
		t.Errorf("%+v", got)
	}
	// Whoever takes away the last SSH key hears whose sessions end with it.
	var said []string
	if _, err := s.applySSHKeys(t.Context(), api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: []api.SSHKey{}, Remove: []string{}}, func(m string) { said = append(said, m) }); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(said, func(m string) bool { return strings.Contains(m, "(alias), so its SSH sessions end as well") }) {
		t.Errorf("%q", said)
	}
}

// Whatever is seen when a site gets its number is in the same record, whatever fails afterwards: accounts and groups.
func TestSeenNumbersAreRecordedWithTheNewOne(t *testing.T) {
	s := newServer(t)
	first, second := phpSite(t, "a.test"), phpSite(t, "b.test")
	s.write(accountsPath, `{"NextUID": 20000}`)
	s.person("jan", 20002)
	s.write("/etc/group", s.read("/etc/group")+"team:x:20001:\n")
	delay := accountDelay
	accountDelay = 0
	defer func() { accountDelay = delay }()
	s.fail["useradd"] = "no space"
	if _, err := s.applySite(t.Context(), first, func(string) {}); err == nil {
		t.Fatal("the user was created")
	}
	delete(s.fail, "useradd")
	for _, name := range []string{"jan", "team"} {
		if name == "jan" {
			s.dropLine("/etc/passwd", name)
		}
		s.dropLine("/etc/group", name)
	}
	s.apply(second)
	if uid := s.recordedUID(second.User.String()); uid != 20003 {
		t.Errorf("the next site has the number %d", uid)
	}
}

// The page only says that all is well if that was seen: in the kernel for this number, and in the rules that the kernel has.
func TestWhenPeopleAreLetAlone(t *testing.T) {
	n := newNetKernel(t)
	spec := phpSite(t, "a.test")
	n.mustRequest(spec)
	n.mustEnsure()
	n.person("jan", 20001)
	spared := func() bool {
		t.Helper()
		people, err := n.people()
		if err != nil || len(people) != 1 {
			t.Fatalf("%v, %v", people, err)
		}
		return n.peopleSpared(t.Context(), people) == ""
	}
	if n.GuardSites(); spared() {
		t.Error("the rules do not have him yet")
	}
	n.silent = "the kernel takes no rules" // so those from before stay
	if err := n.ensureNetwork(gently(t.Context())); err == nil || spared() {
		t.Errorf("the rules could not be changed: %v", err)
	}
	n.silent = ""
	if n.mustEnsure(); !spared() {
		t.Error("he is let alone everywhere, and nobody says so")
	}
	seen := n.guard
	n.guard = func(people func() []int) (sparedPeople, error) { // one of before could not be detached
		return sparedPeople{people(), "a part of an earlier version of the panel is still in the kernel, until the server restarts"}, errors.Join(&peopleError{errors.New("bind4: a guard of before stays: busy")})
	}
	if n.GuardSites(); spared() {
		t.Error("a guard of before still refuses him")
	}
	if got := n.guardProblems(); len(got) != 1 || got[0].About != api.UnguardedPeople || !strings.Contains(got[0].What, "stays: busy") {
		t.Errorf("%+v", got)
	}
	n.guard = seen
	n.GuardSites()
	// Whoever loads rules at this moment may take long. The page has what was seen last.
	n.networkLock.Lock()
	n.GuardSites()
	if !spared() {
		t.Error("what was seen last is forgotten during a load")
	}
	n.networkLock.Unlock()
	// The agent looks by itself, and somebody new is seen without any page that asks.
	n.dropLine("/etc/passwd", "jan")
	n.person("ola", 20005)
	n.GuardSites()
	n.mustEnsure()
	n.networkLock.Lock() // somebody looks or loads again at this moment
	if !spared() {
		t.Error("the page has what an earlier one has seen, and not the agent")
	}
	n.networkLock.Unlock()
	n.flush()
	if loaded, err := n.networkLoaded(t.Context()); loaded || err != nil {
		t.Errorf("the rules are gone: %t, %v", loaded, err)
	}
	if !spared() {
		t.Error("without a table nothing is refused")
	}
	n.silent, n.networkAway = "no answer", "they cannot be loaded"
	if spared() {
		t.Error("nobody knows what the kernel has")
	}

	// A server whose kernel takes no rules has none.
	never := newNetKernel(t)
	never.person("jan", 20001)
	never.GuardSites()
	never.silent = "Operation not supported"
	if people, err := never.people(); err != nil || never.peopleSpared(t.Context(), people) != "" {
		t.Errorf("without any rules: %q, %v", never.peopleSpared(t.Context(), people), err)
	}
}

// A process can end after each step of a deletion. The next attempt always comes to its end, whoever has got the number of the site
// meanwhile, and ends nothing of his. If the record of all sites is lost at that moment as well, no other site gets the number as
// long as anything speaks for the one that was there.
func TestADeletionThatStopsAnywhere(t *testing.T) {
	before := stoppedAfter
	defer func() { stoppedAfter = before }()
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	user := spec.User.String()
	cut := errors.New("the power is gone")
	steps, reused, last := 0, 0, 0
	for step := 0; ; step++ {
		begin := func() *server {
			s := newServer(t)
			s.apply(spec)
			s.mark("network:units", markApply) // is no trace of a site
			stoppedAfter = func(i int) error {
				if i == step {
					return cut
				}
				return nil
			}
			if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err == nil {
				return nil
			}
			stoppedAfter = func(int) error { return nil }
			s.reset()
			return s
		}
		s := begin()
		if s == nil {
			break // there are no more
		}
		steps++
		users, _, err := s.usersAndGroups()
		if err != nil {
			t.Fatal(err)
		}
		_, there := users[user]
		if !there {
			s.write("/proc/700/status", "Name:\tx\nState:\tS\nUid:\t20000\t20000\t20000\t20000\n")
			s.person("jan", 20000)
		}
		if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
			t.Errorf("after step %d, once more: %v", step+1, err)
		}
		if lines := s.lines(); !there && slices.ContainsFunc(lines, func(l string) bool {
			return strings.Contains(l, "/usr/bin/kill") || strings.Contains(l, "stop user-20000.slice")
		}) {
			t.Errorf("after step %d, it ends what jan runs: %q", step+1, lines)
		}
		for _, name := range []string{spec.Domain.String(), endedMarker(spec.Domain)} {
			if kind, err := s.unfinished(name); kind != "" || err != nil {
				t.Errorf("after step %d, the marker %s is left: %q, %v", step+1, name, kind, err)
			}
		}
		if s.recordedUID(user) != 0 {
			t.Errorf("after step %d, the record is left", step+1)
		}
		s.apply(spec) // and a new one of this name begins anew
		if uid := s.recordedUID(user); uid != 20001 {
			t.Errorf("after step %d, a new site has the number %d", step+1, uid)
		}

		for _, again := range []bool{false, true} { // whether somebody asks for the deletion again first
			s = begin()
			if err := s.remove(accountsPath); err != nil {
				t.Fatal(err)
			}
			if again {
				if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
					t.Errorf("after step %d, without the record: %v", step+1, err)
				}
			}
			if _, err := s.applyCertified(t.Context(), other, func(string) {}); err != nil {
				if !strings.Contains(err.Error(), "the number of the user of a.test is not known") {
					t.Errorf("after step %d, another site: %v", step+1, err)
				}
				continue
			}
			if s.recordedUID(other.User.String()) == 20000 {
				reused++
				last = step
			}
		}
	}
	if steps < 25 {
		t.Errorf("only %d steps", steps)
	}
	if reused > 4 || last != steps-1 { // only once nothing is left of the site at all
		t.Errorf("without the record, the number is given again after %d of %d steps", reused, steps)
	}
}

// noRecord has every attempt to write the record of the numbers fail until the function that it returns is called.
func (s *server) noRecord() (writable func()) {
	write, full := s.Agent.write, true
	s.Agent.write = func(path string, data []byte, mode os.FileMode, uid, gid int) error {
		if full && strings.HasSuffix(path, accountsPath) {
			return syscall.ENOSPC
		}
		return write(path, data, mode, uid, gid)
	}
	return func() { full = false }
}

// learned is the record after rememberNumbers.
func (s *server) learned() accounts {
	s.t.Helper()
	if err := s.rememberNumbers(ident.Domain{}); err != nil {
		s.t.Fatal(err)
	}
	accts, err := s.loadAccounts()
	if err != nil {
		s.t.Fatal(err)
	}
	return accts
}

// If the record cannot be written at the end, the proof for it has to stay.
func TestAnEndedSiteWhoseRecordStays(t *testing.T) {
	s := newServer(t)
	spec := phpSite(t, "a.test")
	s.apply(spec)
	writable := s.noRecord()
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err == nil {
		t.Fatal("the record was written")
	}
	s.person("jan", 20000)
	writable()
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil || s.recordedUID(spec.User.String()) != 0 {
		t.Errorf("once more: %v", err)
	}
}

// Without the record, a new site gets the number after all that anybody has, if there was a site before.
func TestWhereNumbersBeginWithoutTheRecord(t *testing.T) {
	spec := phpSite(t, "new.test")
	for name, tt := range map[string]struct {
		prepare func(s *server)
		want    int // 0 is refused
	}{
		"a new server":                              {func(*server) {}, 20000},
		"a new server with a person":                {func(s *server) { s.person("jan", 20002) }, 20000},
		"a new server with a person at the end":     {func(s *server) { s.person("jan", maxUID) }, 20000},
		"a site, one that is deleted, and a person": {func(s *server) { s.person("sp_a_test_123456", 20000); s.person("jan", 20002) }, 20003},
		"only the group of a site":                  {func(s *server) { s.write("/etc/group", s.read("/etc/group")+"sp_a_test_123456:x:20004:\n") }, 20005},
		"only the log of one, and a person":         {func(s *server) { s.write(siteLogDir+"/a.test/access.log", ""); s.person("jan", 20002) }, 20003},
		"only a unit of one, and a group": {func(s *server) {
			s.write(unitDir+"/sp-fpm-x.service", "")
			s.write("/etc/group", s.read("/etc/group")+"team:x:20006:\n")
		}, 20007},
		"only its record":                       {func(s *server) { s.write(cronRecords("sp_a_test_123456")+"/1.json", "{}") }, 20000}, // nobody knows its number
		"nothing is left after the last number": {func(s *server) { s.person("sp_a_test_123456", 20000); s.person("jan", maxUID) }, 0},
		"hardly anything is left":               {func(s *server) { s.person("sp_a_test_123456", 20000); s.person("jan", 29950) }, 0},
		"only sites had nearly all":             {func(s *server) { s.person("sp_a_test_123456", 29950) }, 29951},
		"only the proof of a deletion":          {func(s *server) { s.mark("ended:a.test", "20007") }, 20008},
	} {
		s := newServer(t)
		s.write(PanelCertificate, "") // each server has that
		tt.prepare(s)
		_, err := s.applySite(t.Context(), spec, func(string) {})
		if tt.want == 0 {
			if err == nil || !strings.Contains(err.Error(), "jan has the number") || !strings.Contains(err.Error(), accountsPath) {
				t.Errorf("%s: %v", name, err)
			}
			if there, err := s.exists(accountsPath); there || err != nil { // or it would stay like that once he has another number
				t.Errorf("%s: the record is there: %t, %v", name, there, err)
			}
			continue
		}
		if got := s.recordedUID(spec.User.String()); err != nil || got != tt.want {
			t.Errorf("%s: %d, %v, want %d", name, got, err, tt.want)
		}
	}
}

// Whoever has the highest number can go before the next site is made. What he says of earlier sites is written down before.
func TestWhereNumbersBeginIsWrittenDown(t *testing.T) {
	s := newServer(t)
	s.person("sp_a_test_123456", 20000)
	s.person("jan", 20005)
	if err := s.rememberNumbers(ident.Domain{}); err != nil {
		t.Fatal(err)
	}
	s.dropLine("/etc/passwd", "jan")
	s.dropLine("/etc/group", "jan")
	spec := phpSite(t, "new.test")
	s.apply(spec)
	if got := s.recordedUID(spec.User.String()); got != 20006 {
		t.Errorf("the number %d", got)
	}
}

// A creation can end before there is a user, and somebody can get the number then. Nothing of the site has ever run, so it can be
// deleted as well as created, and he keeps what he has.
func TestACreationThatStopsBeforeTheUser(t *testing.T) {
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	delay := accountDelay
	accountDelay = 0
	defer func() { accountDelay = delay }()
	for _, program := range []string{"groupadd", "useradd"} {
		for _, next := range []string{"delete", "apply"} {
			s := newServer(t)
			s.fail[program] = "the power is gone"
			if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil || s.recordedUID(user) != 20000 {
				t.Fatalf("%s: %v", program, err)
			}
			delete(s.fail, program)
			s.write("/etc/passwd", s.read("/etc/passwd")+"jan:x:20000:1000::/home/jan:/bin/bash\n")
			s.write("/proc/700/status", "Name:\tx\nState:\tS\nUid:\t20000\t20000\t20000\t20000\n")
			s.reset()
			want := 0
			if next == "delete" {
				if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
					t.Errorf("%s, then %s: %v", program, next, err)
				}
			} else {
				s.apply(spec)
				want = 20001
			}
			if got := s.recordedUID(user); got != want {
				t.Errorf("%s, then %s: the site has the number %d", program, next, got)
			}
			if lines := s.lines(); slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "/usr/bin/kill") }) {
				t.Errorf("%s, then %s: it ends what jan runs: %q", program, next, lines)
			}
			if groups, err := s.ids("/etc/group"); err != nil || next == "delete" && groups[user] != 0 {
				t.Errorf("%s, then %s: the group is left: %v, %v", program, next, groups, err)
			}
		}
	}
}

// Each trace of an earlier site counts by itself, also one that does not say its number.
func TestEachTraceOfASiteCounts(t *testing.T) {
	made := cronServer(t)
	spec := phpSite(t, "a.test")
	spec.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: someHash}
	made.apply(spec)
	if err := made.applyCron(spec, cronJob(t, 1, "* * * * *", "true", true)); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{ // those that a site only has with more than that, as the panel calls them
		sshKeyDir + "/" + siteUsers: sshKeysPath(spec.User.String()), redisDir + "/*": redisDir + "/x.json", programDir + "/*": programScript, unfinishedDir + "/*.*": markerPath("a.test"),
	}
	for _, trace := range siteTraces {
		path := names[trace]
		if path == "" {
			found, err := filepath.Glob(made.at(trace))
			if err != nil || len(found) == 0 {
				t.Errorf("a site leaves nothing at %s: %v", trace, err)
				continue
			}
			path = strings.TrimPrefix(found[0], made.root)
		} else if ok, err := filepath.Match(trace, path); !ok || err != nil {
			t.Errorf("%s does not match %s", trace, path)
		}
		s := newServer(t)
		s.write(path+"-x", "")
		s.person("jan", 20002)
		if got := s.learned(); got.NextUID != 20003 {
			t.Errorf("%s: %+v", path, got)
		}
	}
}

// Without the record, the proof of a deletion can be all that says a number. It is only taken away once that is written down.
func TestTheLastWordAboutANumber(t *testing.T) {
	spec := phpSite(t, "a.test")
	begin := func() *server {
		s := newServer(t)
		s.mark(endedMarker(spec.Domain), "20007")
		return s
	}
	s := begin()
	writable := s.noRecord()
	if _, err := s.applySite(t.Context(), spec, func(string) {}); err == nil {
		t.Fatal("the record was written")
	}
	writable()
	s.apply(spec)
	if got := s.recordedUID(spec.User.String()); got != 20008 {
		t.Errorf("after a full disk: %d", got)
	}
	if kind, err := s.unfinished(endedMarker(spec.Domain)); kind != "" || err != nil {
		t.Errorf("the proof is left: %q, %v", kind, err)
	}

	// A deletion of what the record does not know any more.
	other := phpSite(t, "b.test")
	for _, begun := range []bool{false, true} {
		s = begin()
		names := []string{endedMarker(spec.Domain)}
		if begun {
			s.mark(spec.Domain.String(), markDelete)
			names = append(names, spec.Domain.String())
		}
		left := func(when string, want bool) {
			t.Helper()
			for _, name := range names {
				if there, err := s.exists(markerPath(name)); err != nil || there != want {
					t.Errorf("%s, the marker %s is there: %t, %v", when, name, there, err)
				}
			}
		}
		writable := s.noRecord()
		for range 2 {
			err := s.delete(spec)
			if !isReported(err) || !strings.Contains(plain(err), "Nothing is lost. The disk of the server is full") {
				t.Errorf("the record cannot be written: %v", err)
			}
			left("without the record", true)
		}
		writable()
		s.write(markerPath("ended:x.test")+"/x", "") // cannot be read
		if err := s.delete(spec); !isReported(err) {
			t.Errorf("a proof cannot be read: %v", err)
		}
		left("with a proof that cannot be read", true)
		if err := os.RemoveAll(s.at(markerPath("ended:x.test"))); err != nil {
			t.Fatal(err)
		}
		if err := s.delete(spec); err != nil {
			t.Fatal(err)
		}
		left("at the end", false)
		s.apply(other)
		if got := s.recordedUID(other.User.String()); got != 20008 {
			t.Errorf("after another deletion: %d", got)
		}
	}
}

// Each thing with the number of a site counts, if the record is lost and if somebody has put back one that is older. Nothing
// else has to speak for the site.
func TestEachNumberOfASiteCounts(t *testing.T) {
	owners(t, nil)
	const user = "sp_a_test_123456"
	made := map[string]func(s *server, id int){
		"the user": func(s *server, id int) {
			s.write("/etc/passwd", s.read("/etc/passwd")+fmt.Sprintf("%s:x:%d:1::/:/x\n", user, id))
		},
		"the group": func(s *server, id int) {
			s.write("/etc/group", s.read("/etc/group")+fmt.Sprintf("%s:x:%d:\n", user, id))
		},
		"the limits for SSH":       func(s *server, id int) { s.write(sshLimitsPath(id), "") },
		"the service of the user":  func(s *server, id int) { s.write(unitDir+"/"+userManagerUnit(id), "") },
		"the marker of the limits": func(s *server, id int) { s.mark(sshLimitsMarker(id), markApply) },
		"the proof of a deletion":  func(s *server, id int) { s.mark("ended:a.test", strconv.Itoa(id)) },
		"the record itself": func(s *server, id int) {
			accts, err := s.loadAccounts()
			accts.Users[user] = account{phpSite(t, "a.test").Domain, id}
			s.mustDo(errors.Join(err, s.saveAccounts(accts)))
		},
	}
	for name, path := range map[string]string{
		"the files": siteHome(phpSite(t, "a.test").Domain), "the files of a restore": filesParent + "/" + user + "/files", "the data of Redis": redisDataDir + "/" + user + "-1",
		"the logs": siteLogDir + "/a.test", "the commands": siteBin(user), "the records of cron jobs": cronRecords(user), "the records of programs": programRecords(user), "the SSH keys": sshKeysPath(user),
	} {
		made[name] = func(s *server, id int) {
			s.write(path, "")
			owners(t, map[string]int{path: id})
		}
	}
	for name, make := range made {
		for _, tt := range []struct {
			old, id, next int
			seen          []int
		}{
			{0, 20007, 20008, nil},
			{20003, 20007, 20008, nil},
			{20009, 20007, 20009, nil},
			{20003, maxUID - 1, 20003, []int{maxUID - 1}}, // the numbers before it are not lost for that
		} {
			owners(t, nil)
			s := newServer(t)
			if tt.old != 0 {
				s.write(accountsPath, fmt.Sprintf(`{"NextUID": %d}`, tt.old))
			}
			make(s, tt.id)
			if tt.old != 0 {
				s.rememberPeople()() // as at each start of the agent
			}
			if got := s.learned(); got.NextUID != tt.next || !slices.Equal(got.Seen, tt.seen) {
				t.Errorf("%s, %d with a record that begins at %d: %d, %v", name, tt.id, tt.old, got.NextUID, got.Seen)
			}
		}
	}

	// What a person has says nothing about sites as long as there is a record, also once he is gone. The name can be like that of a
	// site. And somebody of a directory such as LDAP, whom nobody here knows, may only have something with another name.
	owners(t, map[string]int{"/var/www/jan.test": 29800, "/var/www/backup": 29700})
	s := newServer(t)
	s.write(accountsPath, `{"NextUID": 20003}`)
	s.write("/var/www/jan.test/x", "")
	s.write("/var/www/backup/x", "")
	s.person("jan", 29800)
	for _, when := range []string{"while he is there", "later"} {
		if got := s.learned(); got.NextUID != 20003 || !slices.Equal(got.Seen, []int{29700, 29800}) {
			t.Errorf("the directories of a person, %s: %d, %v", when, got.NextUID, got.Seen)
		}
		s.dropLine("/etc/passwd", "jan")
		s.dropLine("/etc/group", "jan")
	}
}

// owners has files belong to these numbers, by their paths, and all others to root.
func owners(t *testing.T, of map[string]int) {
	before := ownersOf
	t.Cleanup(func() { ownersOf = before })
	ownersOf = func(path string) ([]int, error) {
		if _, err := os.Lstat(path); err != nil {
			return nil, err
		}
		for end, id := range of {
			if strings.HasSuffix(path, end) {
				return []int{0, id}, nil
			}
		}
		return []int{0, 0}, nil
	}
}

// Something of the owner next to the sites cannot be read, or never answers. With a record, a site can be created and deleted all the
// same, and its number is not used again. Without one, nothing goes, and the error names what is in the way.
func TestSitesBesideABrokenMount(t *testing.T) {
	limit := searchLimit
	defer func() { searchLimit = limit }()
	searchLimit = 100 * time.Millisecond
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	for _, hangs := range []bool{false, true} {
		var servers []*server
		back := make(chan struct{}) // the other end is
		owners(t, nil)
		own := ownersOf
		ownersOf = func(path string) ([]int, error) {
			if !strings.HasSuffix(path, "/var/www/backup") {
				return own(path)
			}
			if hangs {
				<-back
			}
			return nil, syscall.EACCES
		}
		begin := func(record string) *server {
			s := newServer(t)
			servers = append(servers, s)
			s.write("/var/www/backup/x", "")
			s.write(accountsPath, record)
			return s
		}
		next := func(s *server, want int) {
			t.Helper()
			s.apply(other)
			if got := s.recordedUID(other.User.String()); got != want {
				t.Errorf("hangs: %t, the next site has the number %d, want %d", hangs, got, want)
			}
		}
		s := begin(`{"NextUID": 20005}`)
		s.apply(spec)
		s.write(accountsPath, strings.Replace(s.read(accountsPath), `"NextUID": 20006`, `"NextUID": 20002`, 1)) // somebody has put it back
		if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
			t.Errorf("hangs: %t, %v", hangs, err)
		}
		next(s, 20006)

		s = begin(`{"NextUID": 20002}`)
		s.mark(endedMarker(spec.Domain), "20007")
		if err := s.delete(spec); err != nil {
			t.Errorf("hangs: %t, a site that the record does not know: %v", hangs, err)
		}
		next(s, 20008)

		s = begin(`{}`)
		s.mark(endedMarker(spec.Domain), "20007")
		_, applyErr := s.applySite(t.Context(), spec, func(string) {})
		for _, err := range []error{applyErr, s.delete(spec)} {
			if !isReported(err) || !strings.Contains(plain(err), "because /var/www/backup cannot be read") {
				t.Errorf("hangs: %t, without the record: %v", hangs, err)
			}
		}
		if kind, err := s.unfinished(endedMarker(spec.Domain)); kind != "20007" || err != nil {
			t.Errorf("hangs: %t, the proof is gone: %v", hangs, err)
		}
		close(back)
		for _, s := range servers {
			for s.searching.Load() != nil {
				time.Sleep(time.Millisecond)
			}
		}
	}
}

// Nothing that can hang comes before the rules of the network.
func TestTheRulesDoNotWaitForNumbers(t *testing.T) {
	for _, record := range []bool{true, false} {
		n := newNetKernel(t)
		if record {
			n.write(accountsPath, `{"NextUID": 20003}`)
		}
		n.write("/var/www/backup/x", "")
		n.person("jan", 20001)
		n.person("eva", 20007)
		looked := 0
		owners(t, nil)
		own := ownersOf
		ownersOf = func(path string) ([]int, error) {
			looked++
			if there, err := n.exists(networkRules); err != nil || !there {
				t.Errorf("it looks at %s before there are rules: %v", path, err)
			}
			return own(path)
		}
		n.mustEnsure()
		accts, err := n.loadAccounts()
		if err != nil || (looked > 0) == record || !slices.Contains(accts.Seen, 20007) {
			t.Errorf("with a record: %t, it looked %d times and has seen %v: %v", record, looked, accts.Seen, err)
		}
	}
}

// A directory that cannot be read is not taken for an empty one, wherever it is, and one that is not there is.
func TestNumbersInADirectoryThatCannotBeRead(t *testing.T) {
	dirs := map[string]bool{unfinishedDir: true, unitDir: true, filesParent + "/sp_a_test_123456": true}
	for _, pattern := range slices.Concat(siteTraces, ownedBySites) {
		if dir := filepath.Dir(pattern); !strings.Contains(dir, "*") {
			dirs[dir] = true
		}
	}
	for dir := range dirs {
		s := newServer(t)
		s.mustDo(errors.Join(os.RemoveAll(s.at(dir)), os.MkdirAll(filepath.Dir(s.at(dir)), 0o755)))
		if err := s.rememberNumbers(ident.Domain{}); err != nil {
			t.Errorf("without %s: %v", dir, err)
		}
		s.mustDo(os.Symlink(filepath.Base(dir), s.at(dir))) // leads to itself, so nobody can read it, not even root
		if err := s.rememberNumbers(ident.Domain{}); !errors.Is(err, syscall.ELOOP) {
			t.Errorf("%s cannot be read: %v", dir, err)
		}
	}
}

// Somebody has put back a record from before the site had its number. Its deletion takes everything away that says it, so that is
// written down first, or nothing goes.
func TestADeletionWithAnOlderRecord(t *testing.T) {
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	s := newServer(t)
	s.write(accountsPath, `{"NextUID": 20005}`)
	s.apply(spec)
	s.write(accountsPath, strings.Replace(s.read(accountsPath), `"NextUID": 20006`, `"NextUID": 20002`, 1))
	if got := s.recordedUID(spec.User.String()); got != 20005 {
		t.Fatal(got)
	}
	writable := s.noRecord()
	s.reset()
	files := s.files("/etc")
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); !isReported(err) || !strings.Contains(plain(err), "nothing was changed") {
		t.Errorf("the record cannot be written: %v", err)
	}
	if lines := s.lines(); len(lines) > 0 || s.files("/etc") != files {
		t.Errorf("something has gone: %q", lines)
	}
	writable()
	if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
		t.Fatal(err)
	}
	s.apply(other)
	if got := s.recordedUID(other.User.String()); got != 20006 {
		t.Errorf("the next site has the number %d", got)
	}

	// It may be a person who has the number by now. That says nothing about others, but it has to be written down all the same.
	s = newServer(t)
	s.write(accountsPath, `{"NextUID": 20002}`)
	s.mark(endedMarker(spec.Domain), "20005")
	s.person("jan", 20005)
	s.noRecord()
	if err := s.delete(spec); !isReported(err) {
		t.Errorf("a person has the number, and the record cannot be written: %v", err)
	}
	if kind, err := s.unfinished(endedMarker(spec.Domain)); kind == "" || err != nil {
		t.Errorf("the proof is gone: %v", err)
	}

	// Another account of a person that cannot be written down is no reason to keep a site.
	s = newServer(t)
	s.apply(spec)
	s.person("jan", 20020)
	s.noRecord()
	if err := s.beforeRemoval(spec.Domain); err != nil {
		t.Errorf("only a person is new: %v", err)
	}
}

// The same with a site that the older record lacks. Its user is there, and the rules of the network have been made since: he must not
// count as a person for that, or the next site gets the number of one that is deleted.
func TestACreationWithAnOlderRecord(t *testing.T) {
	n := newNetKernel(t)
	n.write(accountsPath, `{"NextUID": 20003}`)
	n.person("sp_a_test_123456", 20007)
	n.mustEnsure()
	spec := phpSite(t, "b.test")
	n.apply(spec)
	if got := n.recordedUID(spec.User.String()); got != 20008 {
		t.Errorf("the next site has the number %d", got)
	}
}

// Without the record, the files that a restore has fetched can be all that says the number. They stay until that is written down,
// whoever cleans up.
func TestTheEndOfARestoreWithoutTheRecord(t *testing.T) {
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	dir := newFiles(spec.Domain)
	settle := func(s *server) error { _, err := s.settle(t.Context(), spec.Domain); return err }
	remove := func(s *server) error {
		return s.DeleteSite(t.Context(), spec.Domain, DeleteOptions{WithoutBackup: true}, func(string) {})
	}
	for name, tt := range map[string]struct {
		phase string
		do    func(s *server) error
	}{
		"the undo":                       {phaseReplacing, settle},
		"a clean-up that was cut off":    {phaseDone, settle},
		"a deletion during the undo":     {phaseReplacing, remove},
		"a deletion during the clean-up": {phaseDone, remove},
	} {
		owners(t, map[string]int{dir: 20007})
		s := newServer(t)
		s.write(dir+"/x", "")
		s.mustDo(os.MkdirAll(s.at(journalDir(spec.Domain)), 0o700))
		s.mustDo(s.saveJournal(&restoreJournal{Site: spec.Domain, Created: true, Files: true, Phase: tt.phase}))
		writable := s.noRecord()
		if err := tt.do(s); err != nil && !isReported(err) {
			t.Errorf("%s, the record cannot be written: %v", name, err)
		}
		if there, err := s.exists(dir); err != nil || !there {
			t.Errorf("%s: the files are gone: %v", name, err)
		}
		writable()
		if err := tt.do(s); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if there, err := s.exists(dir); err != nil || there {
			t.Errorf("%s: the files are still there: %v", name, err)
		}
		s.apply(other)
		if got := s.recordedUID(other.User.String()); got != 20008 {
			t.Errorf("%s: the next site has the number %d", name, got)
		}
	}
}
