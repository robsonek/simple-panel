package agent

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

const poolAnswer = "134217728\t1\t629145601\n" // 128 MB, and one byte more than 600 MB

// settingsServer is a server on which everything is known.
func settingsServer(t *testing.T) *server {
	t.Helper()
	s := newServer(t)
	s.write("/proc/meminfo", "MemTotal:        4028416 kB\nMemFree: 100 kB\nMemAvailable:    1024000 kB\nSwapTotal:       2097148 kB\nSwapFree: 1 kB\n")
	if err := os.Symlink("/usr/share/zoneinfo/Europe/Warsaw", s.at("/etc/localtime")); err != nil {
		t.Fatal(err)
	}
	s.write(loginDefs, "UID_MAX 19999\nGID_MAX 19999\n")
	s.space = func(path string) (free, total uint64, err error) {
		if path != s.at("/") {
			t.Errorf("asked for the space of %s", path)
		}
		return 7<<30 + 5, 20 << 30, nil
	}
	s.mariadb = func(statements string) (string, error) {
		if !strings.Contains(statements, "innodb_buffer_pool_size") || changes(statements) {
			t.Errorf("asked for %s", statements)
		}
		return poolAnswer, nil
	}
	return s
}

func (s *server) settings() api.ServerSettings {
	s.t.Helper()
	settings, err := s.serverSettings(s.t.Context(), struct{}{}, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return settings
}

func TestServerSettings(t *testing.T) {
	s := settingsServer(t)
	got := s.settings()
	if got.Database == nil || *got.Database != (api.DatabaseMemory{PoolMB: 128, DataMB: 601}) {
		t.Errorf("database %+v", got.Database)
	}
	got.Database = nil
	if want := (api.ServerSettings{MemoryMB: 3934, SwapMB: 2047, FreeMB: 7168, ClockSynced: true, ClockKnown: true, Zone: "Europe/Warsaw", Access: &api.PanelAccess{Gate: true, Unclear: true, AtAddress: true}}); !reflect.DeepEqual(got, want) {
		t.Errorf("settings %+v, want %+v", got, want)
	}
	s.synchronized = "no"
	s.write("/swapfile", "")
	s.write("/proc/meminfo", "MemTotal: 4028416 kB\nSwapTotal: 0 kB\n")
	if got := s.settings(); got.ClockSynced || !got.ClockKnown || got.ClockSoon || got.SwapMB != 0 || !got.SwapFile {
		t.Errorf("without a clock and swap: %+v", got)
	}
	// Nothing has set it yet, which is no reason to worry right after a start.
	s.write("/proc/uptime", "299.00 1.00\n")
	if got := s.settings(); got.ClockSynced || got.ClockKnown || !got.ClockSoon {
		t.Errorf("right after a start: %+v", got)
	}
	s.synchronized = ""
	if got := s.settings(); !got.ClockSynced || !got.ClockKnown || got.ClockSoon {
		t.Errorf("right after a start, but set: %+v", got)
	}
}

// What cannot be read is not known. The rest is there nevertheless.
func TestServerSettingsThatCannotBeRead(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*server)
		want   func(*api.ServerSettings)
	}{
		"no timedatectl": {
			func(s *server) { s.fail["timedatectl"] = "no such file" },
			func(w *api.ServerSettings) { w.ClockSynced, w.ClockKnown = false, false },
		},
		"another answer of timedatectl": {
			func(s *server) { s.synchronized = "n/a" },
			func(w *api.ServerSettings) { w.ClockSynced, w.ClockKnown = false, false },
		},
		"no meminfo": {
			func(s *server) { os.Remove(s.at("/proc/meminfo")) },
			func(w *api.ServerSettings) { w.MemoryMB, w.SwapMB = 0, -1 },
		},
		"no line about swap": {
			func(s *server) { s.write("/proc/meminfo", "MemTotal: 4028416 kB\nSwapTotal: many kB\n") },
			func(w *api.ServerSettings) { w.SwapMB = -1 },
		},
		"no space": {
			func(s *server) { s.space = func(string) (uint64, uint64, error) { return 0, 0, errors.New("no") } },
			func(w *api.ServerSettings) { w.FreeMB = -1 },
		},
		"no time zone": {
			func(s *server) { os.Remove(s.at("/etc/localtime")) },
			func(w *api.ServerSettings) { w.Zone = "" },
		},
		"MariaDB does not run": {
			func(s *server) {
				s.mariadb = func(string) (string, error) {
					return "", errors.New("ERROR 2002 (HY000): Can't connect to local server")
				}
			},
			func(w *api.ServerSettings) {
				w.Database, w.DatabaseUnknown = nil, "MariaDB does not answer. It may not be running."
			},
		},
		"MariaDB without the table": {
			func(s *server) {
				s.mariadb = func(string) (string, error) { return "", errors.New("ERROR 1146 (42S02): Table doesn't exist") }
			},
			func(w *api.ServerSettings) {
				w.Database, w.DatabaseUnknown = nil, "MariaDB does not say how much data it has. The reason is in the log of the agent."
			},
		},
		"an answer of MariaDB without numbers": {
			func(s *server) { s.mariadb = func(string) (string, error) { return "134217728\t1\tNULL\n", nil } },
			func(w *api.ServerSettings) {
				w.Database, w.DatabaseUnknown = nil, "MariaDB does not say how much data it has. The reason is in the log of the agent."
			},
		},
		"no answer of MariaDB": {
			func(s *server) { s.mariadb = func(string) (string, error) { return "", nil } },
			func(w *api.ServerSettings) {
				w.Database, w.DatabaseUnknown = nil, "MariaDB does not say how much data it has. The reason is in the log of the agent."
			},
		},
		"MariaDB does not count": {
			func(s *server) { s.mariadb = func(string) (string, error) { return "134217728\t0\t0\n", nil } },
			func(w *api.ServerSettings) {
				w.Database, w.DatabaseUnknown = nil, "MariaDB does not record how much data it has, because innodb_stats_persistent is turned off."
			},
		},
	} {
		s := settingsServer(t)
		want := s.settings()
		tt.change(s)
		tt.want(&want)
		got := s.settings()
		if (got.Database == nil) != (want.Database == nil) || got.Database != nil && *got.Database != *want.Database {
			t.Errorf("%s: database %+v, want %+v", name, got.Database, want.Database)
		}
		got.Database, want.Database = nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}

// The page waits two seconds for this and all others together.
func TestServerSettingsDoNotWaitForWhatHangs(t *testing.T) {
	s := settingsServer(t)
	s.hang = func(line string) bool {
		return strings.HasPrefix(line, timedatectl) || strings.HasPrefix(line, mariadbClient)
	}
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		got, err := s.serverSettings(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 1500*time.Millisecond {
			t.Errorf("it took %s", took)
		}
		if got.ClockKnown || got.Database != nil || got.DatabaseUnknown != "MariaDB did not answer in time." || got.SwapMB != 2047 {
			t.Errorf("%+v", got)
		}
	})
}

func TestServerSettingsAboutRedis(t *testing.T) {
	const record = redisDir + "/sp_a_example-main.json"
	for name, tt := range map[string]struct {
		change func(*server)
		redis  bool
		value  int
	}{
		"no instance":             {func(*server) {}, false, 0},
		"no instance any more":    {func(s *server) { s.write(redisDir+"/other.conf", "") }, false, 0},
		"an instance":             {func(s *server) { s.write(record, "{}") }, true, 0},
		"an instance, and it can": {func(s *server) { s.write(record, "{}"); s.write(overcommit.path, "1\n") }, true, 1},
		"a kernel that is silent": {func(s *server) {
			s.write(record, "{}")
			if err := os.Remove(s.at(overcommit.path)); err != nil {
				t.Fatal(err)
			}
		}, true, -1},
		"a senseless answer": {func(s *server) { s.write(record, "{}"); s.write(overcommit.path, "x\n") }, true, -1},
	} {
		s := settingsServer(t)
		s.write(overcommit.path, "0\n")
		tt.change(s)
		if got := s.settings(); got.Redis != tt.redis || got.Overcommit != tt.value {
			t.Errorf("%s: %t, %d", name, got.Redis, got.Overcommit)
		}
	}
}
