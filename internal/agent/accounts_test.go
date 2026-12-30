package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	}{
		"first":                 {0, map[string]int{"root": 0, "nobody": 65534}, nil, 20000},
		"counted":               {20007, nil, nil, 20007},
		"somebody has it":       {20007, map[string]int{"a": 20007}, map[string]int{"b": 20008}, 20009},
		"last":                  {29999, nil, nil, 29999},
		"used up":               {30000, nil, nil, 0},
		"somebody has the last": {29999, map[string]int{"a": 29999}, nil, 0},
	} {
		got, err := nextUID(tt.next, tt.users, tt.groups)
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

// A process can end after each step of a deletion. The next attempt always comes to its end. If the record of all sites is lost at that moment as well, no other site gets the number as
// long as anything speaks for the one that was there.
func TestADeletionThatStopsAnywhere(t *testing.T) {
	before := stoppedAfter
	defer func() { stoppedAfter = before }()
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	user := spec.User.String()
	cut := errors.New("the power is gone")
	steps, reused := 0, 0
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
		if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
			t.Errorf("after step %d, once more: %v", step+1, err)
		}
		if kind, err := s.unfinished(spec.Domain.String()); kind != "" || err != nil {
			t.Errorf("after step %d, the marker is left: %q, %v", step+1, kind, err)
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
			number := s.traceOf(spec.Domain, 20000)
			if again {
				if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err != nil {
					t.Errorf("after step %d, without the record: %v", step+1, err)
				}
			}
			s.apply(other)
			if s.recordedUID(other.User.String()) == 20000 {
				if reused++; number != "" {
					t.Errorf("after step %d, without the record, another site gets the number, although %s is there", step+1, number)
				}
			}
		}
	}
	if steps < 24 {
		t.Errorf("only %d steps", steps)
	}
	if reused == 0 { // or this test would see nothing: the last thing that is left says only that there was a site
		t.Error("the number is never given again")
	}
}

// traceOf returns something that is left of a site and has its number, or "".
func (s *server) traceOf(domain ident.Domain, uid int) string {
	s.t.Helper()
	users, groups, err := s.usersAndGroups()
	if err != nil {
		s.t.Fatal(err)
	}
	user := ident.DeriveSiteUser(domain).String()
	if users[user] == uid || groups[user] == uid {
		return "its account"
	}
	for _, path := range []string{siteHome(domain), filepath.Dir(sshLimitsPath(uid))} {
		if there, err := s.exists(path); err != nil {
			s.t.Fatal(err)
		} else if there {
			return path
		}
	}
	return ""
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

// Without the record, a new site gets the number after all that anybody has, if there was a site before.
func TestWhereNumbersBeginWithoutTheRecord(t *testing.T) {
	spec := phpSite(t, "new.test")
	for name, tt := range map[string]struct {
		prepare func(s *server)
		want    int // 0 is refused
	}{
		"a new server":                             {func(*server) {}, 20000},
		"a site, and a higher number":              {func(s *server) { s.person("sp_a_test_123456", 20000); s.person("jan", 20002) }, 20003},
		"only the group of a site":                 {func(s *server) { s.write("/etc/group", s.read("/etc/group")+"sp_a_test_123456:x:20004:\n") }, 20005},
		"only the log of one, and a higher number": {func(s *server) { s.write(siteLogDir+"/a.test/access.log", ""); s.person("jan", 20002) }, 20003},
		"only a unit of one, and a group": {func(s *server) {
			s.write(unitDir+"/sp-fpm-x.service", "")
			s.write("/etc/group", s.read("/etc/group")+"team:x:20006:\n")
		}, 20007},
		"only its record":                       {func(s *server) { s.write(cronRecords("sp_a_test_123456")+"/1.json", "{}") }, 20000}, // nobody knows its number
		"nothing is left after the last number": {func(s *server) { s.person("sp_a_test_123456", maxUID) }, 0},
		"only sites had nearly all":             {func(s *server) { s.person("sp_a_test_123456", 29950) }, 29951},
	} {
		s := newServer(t)
		s.write(PanelCertificate, "") // each server has that
		tt.prepare(s)
		_, err := s.applySite(t.Context(), spec, func(string) {})
		if tt.want == 0 {
			if err == nil || !strings.Contains(err.Error(), "there is no number left") || !strings.Contains(err.Error(), accountsPath) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if got := s.recordedUID(spec.User.String()); err != nil || got != tt.want {
			t.Errorf("%s: %d, %v, want %d", name, got, err, tt.want)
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
		for _, tt := range []struct{ old, id, next int }{{0, 20007, 20008}, {20003, 20007, 20008}, {20009, 20007, 20009}} {
			owners(t, nil)
			s := newServer(t)
			if tt.old != 0 {
				s.write(accountsPath, fmt.Sprintf(`{"NextUID": %d}`, tt.old))
			}
			make(s, tt.id)
			if got := s.learned(); got.NextUID != tt.next {
				t.Errorf("%s, %d with a record that begins at %d: %d", name, tt.id, tt.old, got.NextUID)
			}
		}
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

		s = begin(`{}`)
		_, applyErr := s.applySite(t.Context(), spec, func(string) {})
		s.mark(spec.Domain.String(), markDelete)
		for _, err := range []error{applyErr, s.delete(spec)} {
			if !isReported(err) || !strings.Contains(plain(err), "because /var/www/backup cannot be read") {
				t.Errorf("hangs: %t, without the record: %v", hangs, err)
			}
		}
		if kind, err := s.unfinished(spec.Domain.String()); kind != markDelete || err != nil {
			t.Errorf("hangs: %t, the marker is gone: %v", hangs, err)
		}
		close(back)
		for _, s := range servers {
			for s.searching.Load() != nil {
				time.Sleep(time.Millisecond)
			}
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

}

// The same with a site that the older record lacks. Its user is there.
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
