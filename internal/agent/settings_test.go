package agent

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// settingsServer is a server on which everything is known.
func settingsServer(t *testing.T) *server {
	t.Helper()
	s := newServer(t)
	if err := os.Symlink("/usr/share/zoneinfo/Europe/Warsaw", s.at("/etc/localtime")); err != nil {
		t.Fatal(err)
	}
	s.write(loginDefs, "UID_MAX 19999\nGID_MAX 19999\n")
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
	if want := (api.ServerSettings{ClockSynced: true, ClockKnown: true, Zone: "Europe/Warsaw", Access: &api.PanelAccess{Gate: true, Unclear: true}}); !reflect.DeepEqual(got, want) {
		t.Errorf("settings %+v, want %+v", got, want)
	}
	s.synchronized = "no"
	if got := s.settings(); got.ClockSynced || !got.ClockKnown || got.ClockSoon {
		t.Errorf("without a clock: %+v", got)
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
		"no time zone": {
			func(s *server) { os.Remove(s.at("/etc/localtime")) },
			func(w *api.ServerSettings) { w.Zone = "" },
		},
	} {
		s := settingsServer(t)
		want := s.settings()
		tt.change(s)
		tt.want(&want)
		got := s.settings()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}

// The page waits two seconds for this and all others together.
func TestServerSettingsDoNotWaitForWhatHangs(t *testing.T) {
	s := settingsServer(t)
	s.hang = func(line string) bool { return strings.HasPrefix(line, timedatectl) }
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		got, err := s.serverSettings(t.Context(), struct{}{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 1500*time.Millisecond {
			t.Errorf("it took %s", took)
		}
		if got.ClockKnown || got.Zone == "" {
			t.Errorf("%+v", got)
		}
	})
}
