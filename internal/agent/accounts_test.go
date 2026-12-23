package agent

import (
	"strings"
	"testing"
)

func TestNextUID(t *testing.T) {
	for name, tt := range map[string]struct {
		next          int
		users, groups map[string]int
		want          int // 0 is an error
	}{
		"first":                   {0, map[string]int{"root": 0, "nobody": 65534}, nil, 20000},
		"counted":                 {20007, nil, nil, 20007},
		"taken by others":         {20007, map[string]int{"a": 20007}, map[string]int{"b": 20008}, 20009},
		"others do not lift it":   {20007, map[string]int{"a": 29999}, nil, 20007},
		"record lost":             {0, map[string]int{"a": 20011}, map[string]int{"b": 20012}, 20013},
		"last":                    {29999, nil, nil, 29999},
		"used up":                 {30000, nil, nil, 0},
		"used up by someone else": {29999, map[string]int{"a": 29999}, nil, 0},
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
