package agent

import (
	"os"
	"strings"
	"testing"
)

const debianLogin = "# Min/max values\n#UID_MAX 5\nUID_MIN\t\t\t 1000\nUID_MAX\t\t\t60000\n#SYS_UID_MAX\t\t  999\nSUB_UID_MAX\t\t600100000\nGID_MIN\t\t\t 1000\nGID_MAX\t\t\t60000\nUMASK 022\n"

func TestNewAccountsGetNoNumberOfASite(t *testing.T) {
	limited := strings.ReplaceAll(debianLogin, "60000", "19999") + "\n" + numbersNote + "\n"
	for name, tt := range map[string]struct {
		before, after string // after is "" if nothing changes
		setup         bool   // the setup changes it as well
		args          int    // for useradd before the change
		refused       bool
	}{
		"Debian":            {debianLogin, limited, true, 8, false},
		"no lines":          {"UMASK 022", "UMASK 022\n\n" + numbersNote + "\nUID_MAX\t\t\t19999\nGID_MAX\t\t\t19999\n", true, 8, false},
		"done":              {limited, "", false, 0, false},
		"another limit":     {"UID_MAX 30000\nGID_MAX 60000\n", "UID_MAX\t\t\t19999\nGID_MAX\t\t\t19999\n\n" + numbersNote + "\n", false, 8, false},
		"only groups":       {"UID_MAX 9999\nGID_MAX 60000\n", "UID_MAX 9999\nGID_MAX\t\t\t19999\n\n" + numbersNote + "\n", false, 4, false},
		"only users":        {"UID_MAX 60000\nGID_MAX 9999\n", "UID_MAX\t\t\t19999\nGID_MAX 9999\n\n" + numbersNote + "\n", false, 4, false},
		"above the sites":   {"UID_MIN 30000\nGID_MIN 30000\n", "", false, 0, false},
		"among the sites":   {"UID_MIN 25000\nGID_MIN 25000\n", "", false, 8, true},
		"the last counts":   {"UID_MAX 19999\nGID_MAX 19999\nUID_MAX 60000\n", "UID_MAX 19999\nGID_MAX 19999\nUID_MAX\t\t\t19999\n\n" + numbersNote + "\n", false, 4, false},
		"hexadecimal":       {"UID_MAX 0x4e1f\nGID_MAX 047037\n", "", false, 0, false},
		"in quotes":         {"UID_MAX \"60000\"\nGID_MAX\t\"19999\"\n", "UID_MAX\t\t\t19999\nGID_MAX\t\"19999\"\n\n" + numbersNote + "\n", false, 4, false},
		"no number":         {"UID_MAX many\nGID_MAX\n", "UID_MAX\t\t\t19999\nGID_MAX\n\n" + numbersNote + "\nGID_MAX\t\t\t19999\n", true, 8, false},
		"without that file": {"", "\n" + numbersNote + "\nUID_MAX\t\t\t19999\nGID_MAX\t\t\t19999\n", true, 8, false},
	} {
		t.Run(name, func(t *testing.T) {
			now := func(s *server) string {
				data, err := os.ReadFile(s.at(loginDefs))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				return string(data)
			}
			begin := func() *server {
				s := newServer(t)
				if tt.before != "" {
					s.write(loginDefs, tt.before)
				}
				return s
			}
			s := begin()
			if args, err := NumbersForPeople(s.root); len(args) != tt.args || err != nil {
				t.Errorf("useradd %q, %v", args, err)
			}
			want := tt.after
			if want == "" {
				want = tt.before
			}
			changed, err := s.SetUserNumbers(t.Context(), func(string) {})
			if changed != (tt.after != "") || (err != nil) != tt.refused || now(s) != want {
				t.Errorf("changed: %t, %v, %q", changed, err, now(s))
			}
			if changed, err := s.SetUserNumbers(t.Context(), func(string) {}); changed || (err != nil) != tt.refused || now(s) != want {
				t.Errorf("once more: %t, %v, %q", changed, err, now(s))
			}
			setUp := func(what string, finished, changes bool, before func(*server)) {
				t.Helper()
				s := begin()
				before(s)
				want := tt.before
				if changes {
					want = tt.after
				}
				var said []string
				SetUpUserNumbers(t.Context(), s.root, s.owner, finished, func(m string) { said = append(said, m) })
				quiet := tt.after == "" && !tt.refused
				if now(s) != want || (len(said) == 0) != quiet || !quiet && strings.Contains(said[0], "server user-numbers") == changes {
					t.Errorf("%s: the setup says %q and leaves %q", what, said, now(s))
				}
			}
			setUp("a new server", false, tt.setup, func(*server) {})
			setUp("one that has the panel", true, false, func(*server) {})
			setUp("one that has lost the record of its setup", false, false, func(s *server) { s.write(PanelVhost, "") })
			setUp("one with a site", false, false, func(s *server) { s.write("/etc/passwd", s.read("/etc/passwd")+"sp_a_test_123456:x:20000:20000::/:/\n") })
		})
	}
}

// A file that is a link leads to something that somebody has arranged.
func TestALinkedLoginDefsStays(t *testing.T) {
	s := newServer(t)
	s.write("/srv/login.defs", debianLogin)
	if err := os.Symlink(s.at("/srv/login.defs"), s.at(loginDefs)); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.SetUserNumbers(t.Context(), func(string) {}); changed || err == nil || s.read("/srv/login.defs") != debianLogin {
		t.Errorf("changed: %t, %v", changed, err)
	}
}
