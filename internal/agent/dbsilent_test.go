package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// silentSites has a database of a.test in MariaDB, and one of each site in its PostgreSQL.
func silentSites(t *testing.T) *server {
	t.Helper()
	s, _ := pgSites(t)
	s.createDB(t, "a.test", "old", "old")
	s.mustCreatePG("a.test", "shop", "clerk")
	s.mustCreatePG("b.test", "theirs", "theirs")
	return s
}

// A restart is no trouble, so only what is silent at two looks counts. What another agent can have told somebody is not over before the
// server has answered.
func TestWhichServersOfDatabasesAreSilent(t *testing.T) {
	s := silentSites(t)
	answers := s.mariadb
	at := s.now()
	s.Agent.now = func() time.Time { return at }
	record := s.read(databasesPath)
	// Each letter is a look: m MariaDB is silent, a and b are the sites whose PostgreSQL is, + all answer, x the record cannot be read, and
	// | is another agent, which has not looked yet. Then these letters for what the server says, ? if it cannot tell yet, and x if not at all.
	for looks, want := range map[string]string{
		"| + +":       "? . .",
		"+ m + m":     ". . . .",
		"+ m m m +":   ". . m m .",
		"+ a ab b b":  ". . a b b",
		"+ a b a b":   ". . . . .",
		"+ mab mab +": ". . mab .",
		"| a a +":     "? ? a .",
		"| a + a a":   "? ? . . a",
		"| a b b":     "? ? . b",
		"+ m m | m m": ". . m ? ? m",
		"+ m m x x +": ". . m x x .",
		"+ x m m +":   ". x ? m .",
		"x | x a":     "x ? x ?",
	} {
		s.silence = silence{at: at}
		var found []string
		for look := range strings.FieldsSeq(looks) {
			at = at.Add(time.Minute)
			s.write(databasesPath, record)
			s.mariadb, s.postgres.silent = answers, map[string]bool{}
			for _, letter := range look {
				switch letter {
				case 'm':
					s.mariadb = func(string) (string, error) { return "", errors.New("ERROR 2002 (HY000): Can't connect") }
				case 'a', 'b':
					s.postgres.silent[ident.DeriveSiteUser(domain(t, string(letter)+".test")).String()] = true
				case 'x':
					s.write(databasesPath, "{")
				}
			}
			if look == "|" {
				s.silence = silence{}
			} else {
				s.lookForSilence(t.Context())
			}
			status, says := s.machine(), ""
			for _, one := range status.Silent {
				if !one.Since.Equal(at.Add(-time.Minute)) {
					t.Errorf("%s: silent since %s, and the look before was at %s", looks, one.Since, at.Add(-time.Minute))
				}
				switch sites := fmt.Sprint(one.Sites); {
				case one.Kind == api.MariaDB && sites == "[a.test]":
					says += "m"
				case one.Kind == api.PostgreSQL:
					says += strings.TrimSuffix(strings.Trim(sites, "[]"), ".test")
				default:
					t.Errorf("%+v", one)
				}
			}
			if status.SilentLooking {
				says += "?"
			}
			if status.SilentUnknown {
				says += "x"
			}
			if says == "" {
				says = "."
			}
			found = append(found, says)
		}
		if got := strings.Join(found, " "); got != want {
			t.Errorf("%s: %s, want %s", looks, got, want)
		}
	}
}

// Nobody asks a server without a database that is complete.
func TestServersWithoutADatabaseAreNotAsked(t *testing.T) {
	s := silentSites(t)
	s.record(func(dbs databases) {
		delete(dbs.Databases, "old")
		one := dbs.Databases["shop"]
		one.Complete = false
		dbs.Databases["shop"] = one
	})
	s.mariadb = func(string) (string, error) { return "", errors.New("no answer") }
	s.stuckPG("a.test")
	if silent, err := s.silentServers(t.Context()); err != nil || len(silent) > 0 {
		t.Errorf("%+v, %v", silent, err)
	}
	s.reset()
	s.record(func(dbs databases) { clear(dbs.Databases) })
	if silent, err := s.silentServers(t.Context()); err != nil || len(silent) > 0 || len(s.Calls()) > 0 {
		t.Errorf("without any: %+v, %v, %+v", silent, err, s.Calls())
	}
}

// Each site decides how long its PostgreSQL takes. Those that are asked together take no longer than one, and nothing of the agent waits for
// them.
func TestSilentServersHoldUpNobody(t *testing.T) {
	s := silentSites(t)
	release, err := s.acquire(t.Context(), changeLock) // which a look does not need
	s.mustDo(err)
	defer release()
	s.reset()
	s.hang = func(line string) bool {
		return strings.HasSuffix(line, "--dbname=postgres") || strings.HasPrefix(line, mariadbClient)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		silent, err := s.silentServers(t.Context())
		if err != nil || len(silent) != 3 {
			t.Errorf("%+v, %v", silent, err)
		}
		if took := time.Since(start); took != postgresPatience {
			t.Errorf("it took %s", took)
		}
	})
	for _, c := range s.Calls() {
		if line := strings.Join(c.Args, " "); strings.Contains(line, "/bin/psql") && !strings.Contains(line, fmt.Sprintf(" --data=%d ", askMemory)) {
			t.Errorf("a site decides how much memory this takes: %s", line)
		}
	}
}

// hangingRestart has a restart of MariaDB wait until somebody kills its process, or for ten times as long as the agent does.
type hangingRestart struct {
	s         *server
	lock      sync.Mutex // for the states of the units
	restarted func()     // what becomes of it once it was asked to end
	over      chan struct{}
}

func (h *hangingRestart) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	h.lock.Lock()
	res, err := h.s.Run(ctx, c)
	line := c.Path + " " + strings.Join(c.Args, " ")
	restarts := line == systemctl+" restart "+mariadbService
	switch {
	case restarts:
		h.restarted()
	case line == systemctl+" kill --kill-whom=main --signal=KILL "+mariadbService:
		h.s.states[mariadbService], h.s.pids[mariadbService] = "active running", 72
		close(h.over)
	}
	h.lock.Unlock()
	if restarts {
		select {
		case <-h.over:
		case <-time.After(10 * silentEnds):
			h.lock.Lock()
			h.s.states[mariadbService] = "active running"
			h.lock.Unlock()
		}
	}
	return res, err
}

// The button ends a MariaDB that hangs, and only that one: neither one that answers and takes its time, nor the process that comes next.
func TestARestartEndsAMariaDBThatHangs(t *testing.T) {
	instantChecks(t)
	before := silentEnds
	silentEnds = 20 * time.Millisecond
	t.Cleanup(func() { silentEnds = before })
	for name, tt := range map[string]struct {
		answers bool
		state   string // before
		pid     int
		ends    string // what becomes of the process once it was asked to end
		killed  bool
	}{
		"it hangs":                               {false, "active running", 71, "deactivating stop-sigterm", true},
		"it hangs since another restart":         {false, "deactivating final-sigterm", 71, "deactivating final-sigterm", true},
		"it answers and ends slowly":             {true, "active running", 71, "deactivating stop-sigterm", false},
		"it is silent and ends":                  {false, "active running", 71, "", false},
		"it repairs its data at its start":       {false, "activating start", 71, "deactivating stop-sigterm", false},
		"it does not run":                        {false, "inactive dead", 0, "", false},
		"nobody has asked it to end yet":         {false, "active running", 71, "active running", false},
		"the next one does not get to its start": {false, "active running", 71, "next", false},
	} {
		t.Run(name, func(t *testing.T) {
			s := silentSites(t)
			if !tt.answers {
				s.mariadb = func(string) (string, error) { return "", errors.New("ERROR 2002 (HY000): Can't connect") }
			}
			s.states[mariadbService], s.pids[mariadbService] = tt.state, tt.pid
			s.reset()
			hangs := &hangingRestart{s: s, over: make(chan struct{})}
			hangs.restarted = func() {
				switch tt.ends {
				case "":
					s.states[mariadbService], s.pids[mariadbService] = "active running", 72
				case "next":
					s.states[mariadbService], s.pids[mariadbService] = "deactivating stop-sigterm", 72
				default:
					s.states[mariadbService] = tt.ends
				}
			}
			s.run = hangs
			var lock sync.Mutex
			var said []string
			_, err := s.restartService(t.Context(), api.ServiceRef{Name: api.ServiceMariaDB}, func(line string) {
				lock.Lock()
				defer lock.Unlock()
				said = append(said, line)
			})
			if err != nil {
				t.Errorf("%v, %q", err, said)
			}
			killed := slices.ContainsFunc(s.lines(), func(line string) bool { return strings.Contains(line, " kill ") })
			if told := slices.Contains(said, "MariaDB has not ended, so it is killed now"); killed != tt.killed || told != tt.killed {
				t.Errorf("killed: %t, %q", killed, said)
			}
		})
	}
}

// Many sites are asked a few at a time, and each has all of its time: those before it take nothing from it.
func TestEachSilentServerHasItsOwnTime(t *testing.T) {
	s := silentSites(t)
	synctest.Test(t, func(t *testing.T) {
		before := askAtOnce
		askAtOnce = 1
		defer func() { askAtOnce = before }()
		s.hang = func(line string) bool { return strings.HasSuffix(line, "--dbname=postgres") }
		start := time.Now()
		if silent, err := s.silentServers(t.Context()); err != nil || len(silent) != 2 || time.Since(start) != 2*postgresPatience {
			t.Errorf("%+v, %v after %s", silent, err, time.Since(start))
		}
	})
}

func TestWhatIsNoAnswer(t *testing.T) {
	maria := func(stderr string) error { return fmt.Errorf("exit status 1: %s", stderr) }
	for _, tt := range []struct {
		err    error
		silent bool
	}{
		{nil, false},
		{errPostgresSilent, true}, // also if it refuses the connection, whatever its reason is
		{errors.New("context deadline exceeded"), true},
		{postgresError{"57014"}, true}, // SELECT 1 has taken longer than its limit
		{postgresError{"42501"}, false},
		{maria("ERROR 2002 (HY000)"), true}, // nobody is at the socket
		{maria("ERROR 2013 (HY000)"), true}, // it is gone in the middle
		{maria("ERROR 1040 (08004)"), true}, // too many connections
		{maria("ERROR 1053 (08S01)"), true}, // it is going down
		{maria("ERROR 1045 (28000)"), false},
		{maria("ERROR 1698 (28000)"), false},
		{maria("ERROR 4031 (HY000)"), false},
	} {
		if got := isSilence(tt.err); got != tt.silent {
			t.Errorf("%v: silent: %t", tt.err, got)
		}
	}
}
