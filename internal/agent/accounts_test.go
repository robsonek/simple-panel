package agent

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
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
		"record lost":             {0, map[string]int{"sp_a_test_123456": 20011}, map[string]int{"sp_b_test_123456": 20012, "team": 29999}, 20013, nil},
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

// While a person has a number of the range, the rules for closed sites are not about him, and they follow the accounts.
func TestTheRulesSparePeople(t *testing.T) {
	n := newNetKernel(t)
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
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
	spec := closedSpec(phpSite(t, "a.test"), nil, nil)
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
