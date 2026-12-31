package agent

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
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
		"last":                  {29998, nil, nil, 29998},
		"used up":               {29999, nil, nil, 0}, // with that one the guards are tried
		"somebody has the last": {29998, map[string]int{"a": 29998}, nil, 0},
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

func (s *server) recordedUID(user string) int {
	s.t.Helper()
	accts, err := s.loadAccounts()
	if err != nil {
		s.t.Fatal(err)
	}
	return accts.Users[user].UID
}

// A process can end after each step of a deletion. The next attempt always comes to its end, and no other site ever gets the
// number. If the record of all sites is lost at that moment as well, nothing goes on until it is back.
func TestADeletionThatStopsAnywhere(t *testing.T) {
	before := stoppedAfter
	defer func() { stoppedAfter = before }()
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	user := spec.User.String()
	cut := errors.New("the power is gone")
	steps := 0
	for step := 0; ; step++ {
		s := newServer(t)
		s.apply(spec)
		stoppedAfter = func(i int) error {
			if i == step {
				return cut
			}
			return nil
		}
		if err := s.removeSite(t.Context(), spec.Domain, func(string) {}); err == nil {
			break // there are no more
		}
		stoppedAfter = func(int) error { return nil }
		steps++
		record, files := s.read(accountsPath), s.files("/etc")
		s.mustDo(s.remove(accountsPath))
		s.reset()
		s.refusesWithoutRecord(fmt.Sprintf("after step %d", step+1), spec, other)
		if lines := s.lines(); len(lines) > 0 || s.files("/etc") != files {
			t.Errorf("after step %d, something has changed without the record: %q", step+1, lines)
		}
		s.write(accountsPath, record)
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
	}
	if steps < 24 {
		t.Errorf("only %d steps", steps)
	}
}

// refusesWithoutRecord wants that nothing about any site can be changed, and that it says why.
func (s *server) refusesWithoutRecord(when string, spec, other api.SiteSpec) {
	s.t.Helper()
	apply := func(spec api.SiteSpec) error {
		_, err := s.applySite(s.t.Context(), spec, func(string) {})
		return err
	}
	for what, err := range map[string]error{"a deletion": s.delete(spec), "a change": apply(spec), "a new site": apply(other)} {
		if text := plain(err); !isReported(err) || !strings.Contains(text, accountsPath+" is missing or damaged: the sites go on") || !strings.Contains(text, "each backup of the panel has") {
			s.t.Errorf("%s: %s: %v", when, what, err)
		}
	}
}

// Whoever took a missing record for an empty one would forget the sites that are there. It counts as a damaged one.
func TestWithoutTheRecordOfTheSites(t *testing.T) {
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	for name, content := range map[string]string{"missing": "", "empty": "\n", "cut off": `{"NextUID": 200`, "without a number": "{}", "with a senseless one": `{"NextUID": 7}`, "with one that is too high": `{"NextUID": 30000}`,
		"a site without a number":     `{"NextUID": 20001, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test"}}}`,
		"a site with that of root":    `{"NextUID": 20001, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test", "UID": 0}}}`,
		"a site below the range":      `{"NextUID": 20001, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test", "UID": 19999}}}`,
		"a site with the last number": `{"NextUID": 29999, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test", "UID": 29999}}}`,
		"a site above the range":      `{"NextUID": 29999, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test", "UID": 30000}}}`,
		"a negative one":              `{"NextUID": 20001, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test", "UID": -1}}}`,
		"a number that comes next":    `{"NextUID": 20000, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test", "UID": 20000}}}`,
		"two with the same":           `{"NextUID": 20001, "Users": {"sp_a_test_52dcf5": {"Domain": "a.test", "UID": 20000}, "sp_b_test_ae869e": {"Domain": "b.test", "UID": 20000}}}`,
		"the user of another site":    `{"NextUID": 20001, "Users": {"sp_a_test_52dcf5": {"Domain": "b.test", "UID": 20000}}}`,
		"root as the user":            `{"NextUID": 20001, "Users": {"root": {"Domain": "a.test", "UID": 20000}}}`,
		"no domain":                   `{"NextUID": 20001, "Users": {"": {"UID": 20000}}}`,
		"a domain that is none":       `{"NextUID": 20001, "Users": {"sp_a_test_52dcf5": {"Domain": "../../etc", "UID": 20000}}}`} {
		s := newServer(t)
		s.apply(spec)
		s.write("/proc/700/status", "Name:\tx\nState:\tS\nUid:\t0\t0\t0\t0\n") // of root
		record, files := s.read(accountsPath), s.files("/etc")
		s.mustDo(s.remove(accountsPath))
		if content != "" {
			s.write(accountsPath, content)
		}
		s.reset()
		s.refusesWithoutRecord(name, spec, other)
		for _, first := range []bool{true, false} { // a setup, also one that takes itself for the first
			if err := s.SetUpAccounts(first); !isReported(err) {
				t.Errorf("%s: the setup, the first one: %t: %v", name, first, err)
			}
		}
		if now, _ := os.ReadFile(s.at(accountsPath)); string(now) != content || s.files("/etc") != files || len(s.lines()) > 0 {
			t.Errorf("%s: something has changed: %q, %q", name, now, s.lines())
		}
		s.write(accountsPath, record)
		if err := s.delete(spec); err != nil {
			t.Errorf("%s, with the copy: %v", name, err)
		}
	}
}

// Whoever ends something by a number asks first whether it is that of a site, also if the record was not.
func TestNothingIsEndedByAnotherNumber(t *testing.T) {
	for _, uid := range []int{-1, 0, 1000, minUID - 1, maxUID, maxUID + 1} {
		s := newServer(t)
		s.write("/proc/700/status", fmt.Sprintf("Name:\tx\nState:\tS\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid))
		for what, err := range map[string]error{"all": s.killAll(t.Context(), uid), "the sessions": s.endSSHSessions(t.Context(), "root", uid)} {
			if err == nil || !strings.Contains(err.Error(), "is not the number of a site") {
				t.Errorf("%s of %d: %v", what, uid, err)
			}
		}
		if lines := s.lines(); len(lines) > 0 {
			t.Errorf("%d: %q", uid, lines)
		}
	}
}

// The first setup writes the record. One that was cut off goes on with it.
func TestTheFirstSetupWritesTheRecordOfTheSites(t *testing.T) {
	spec := phpSite(t, "a.test")
	s := newServer(t)
	s.mustDo(s.remove(accountsPath))
	if err := s.SetUpAccounts(false); !isReported(err) {
		t.Errorf("a later setup: %v", err)
	}
	s.mustDo(s.SetUpAccounts(true))
	s.apply(spec)
	record := s.read(accountsPath)
	for _, first := range []bool{true, false} {
		if err := s.SetUpAccounts(first); err != nil || s.read(accountsPath) != record {
			t.Errorf("once more: %v, %s", err, s.read(accountsPath))
		}
	}
	if s.recordedUID(spec.User.String()) != 20000 {
		t.Errorf("the first site: %s", record)
	}
}

// The documentation has the whole file, for a server without a copy of it.
func TestTheExampleOfTheRecordOfTheSites(t *testing.T) {
	spec := phpSite(t, "example.com")
	for _, page := range []string{"backups.md", "pl/backups.md"} {
		text, err := os.ReadFile("../../docs/" + page)
		if err != nil {
			t.Fatal(err)
		}
		_, example, _ := strings.Cut(string(text), "```json\n")
		example, _, _ = strings.Cut(example, "```")
		s := newServer(t)
		s.write(accountsPath, example)
		accts, err := s.loadAccounts()
		if err != nil || accts.Users[spec.User.String()] != (account{spec.Domain, 20000}) || accts.NextUID != 20001 {
			t.Errorf("%s: %+v, %v", page, accts, err)
		}
	}
}

// Somebody has put back a copy from before a site was created. It is not taken for gone, and no other one is made until it is
// in there again.
func TestAnOlderRecordOfTheSites(t *testing.T) {
	spec, other := phpSite(t, "a.test"), phpSite(t, "b.test")
	s := newServer(t)
	record := s.read(accountsPath)
	s.apply(spec)
	s.write(accountsPath, record)
	_, applyErr := s.applySite(t.Context(), spec, func(string) {})
	for what, err := range map[string]error{"a deletion": s.delete(spec), "a change": applyErr} {
		if !isReported(err) || !strings.Contains(plain(err), accountsPath+" does not have a.test, which is on this server, so nothing was changed") {
			t.Errorf("%s: %v", what, err)
		}
	}
	if ok, err := s.exists(vhostPath(spec.Domain)); !ok || err != nil {
		t.Errorf("the site is gone: %v", err)
	}
	if _, err := s.applyCertified(t.Context(), other, func(string) {}); err == nil || !strings.Contains(err.Error(), "the number of the user of a.test is not known") {
		t.Errorf("another site: %v", err)
	}
	// As the documentation says.
	accts, err := s.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	accts.Users[spec.User.String()] = account{spec.Domain, 20000}
	s.mustDo(s.saveAccounts(accts))
	s.apply(other)
	if uid := s.recordedUID(other.User.String()); uid != 20001 {
		t.Errorf("another site has the number %d", uid)
	}
	if err := s.delete(spec); err != nil {
		t.Errorf("once it is in there again: %v", err)
	}
}

// The newest backup of the panel always has a copy of the record that can be used. Without the record there is none, and it is said.
func TestNoBackupOfThePanelWithoutTheRecordOfTheSites(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	before := count(r.repos[localAddress], panelHost)
	s.mustDo(s.remove(accountsPath))
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), accountsPath+" is missing or damaged") {
		t.Errorf("a run says %v", err)
	}
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.backUpPanel(t.Context(), repos[0]); !isReported(err) {
		t.Errorf("the panel: %v", err)
	}
	if n := count(r.repos[localAddress], panelHost); n != before || before == 0 {
		t.Errorf("%d backups of the panel, and before %d", n, before)
	}
}
