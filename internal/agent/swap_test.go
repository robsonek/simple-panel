package agent

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// The unit is one of the files of the server once the setup has written it, and only then: a server with other swap has none.
func TestTheUnitOfTheSwap(t *testing.T) {
	s := newServer(t)
	if err := os.MkdirAll(s.at("/etc/apt/apt.conf.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	isThere := func() bool {
		t.Helper()
		files, err := s.serverFiles(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(files, func(f file) bool { return f.path == SwapPath && string(f.data) == string(SwapConf()) })
	}
	renew := func(only []api.ChangedFile) {
		t.Helper()
		r := &renewal{}
		if s.renewServer(gently(t.Context(), only...), r, only); len(r.Problems) > 0 {
			t.Errorf("%v", r.Problems)
		}
	}
	renew(nil)
	if there, err := s.exists(SwapPath); err != nil || there || isThere() {
		t.Error("the agent makes a unit for swap that the setup has not made")
	}
	const old = "[Swap]\nWhat=/swapfile\n"
	s.write(SwapPath, old)
	if err := RecordWritten(s.root, s.owner, SwapPath, []byte(old)); err != nil {
		t.Fatal(err)
	}
	s.reset()
	if renew(nil); !isThere() || s.read(SwapPath) != string(SwapConf()) || !slices.ContainsFunc(s.lines(), func(l string) bool { return strings.HasSuffix(l, "systemctl daemon-reload") }) {
		t.Errorf("one of an earlier version: %s, %q", s.read(SwapPath), s.lines())
	}
	// What somebody has changed stays until he says so.
	s.write(SwapPath, "[Swap]\n")
	renew(nil)
	now, err := s.compareServer(t.Context())
	seen := []api.ChangedFile{{Path: SwapPath, Hash: hashOf([]byte("[Swap]\n"))}}
	if err != nil || !slices.Equal(now.changed, seen) {
		t.Errorf("changed: %+v, %v", now.changed, err)
	}
	if renew(seen); s.read(SwapPath) != string(SwapConf()) {
		t.Errorf("not repaired: %s", s.read(SwapPath))
	}
}
