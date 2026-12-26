//go:build vm

package vm

import (
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Inspect the running servers, including the replacement systemd starts after
// a crash. Both sites use the same instance name and the same key.
func TestRedisIsolationAfterACrash(t *testing.T) {
	webServer(t)
	needSandbox(t)
	outsideNetwork(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	var visitors []visitorOf
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		key, public := newKey(t, spec.Domain.String())
		applyKeys(t, spec, public)
		visitors = append(visitors, visitorOf{t, clientIP(2), spec, key})
		mustSetRedis(t, spec, []string{"main 64"})
		wantInRedis(t, "before the crash", spec, "main", "OK", "SET", "owner", spec.Domain.String())
	}

	check := func() {
		t.Helper()
		networks := map[string]string{phpNamespace(t, "1", "net"): "systemd"}
		for _, visitor := range visitors {
			spec := visitor.spec
			name := spec.Domain.String()
			cred := siteUser(t, spec)
			checkOwner(t, redisSocket(t, spec, "main"), cred.Uid, cred.Gid, fs.ModeSocket|0o600)
			pid := property(t, redisUnit(spec, "main"), "MainPID")
			ns := phpNamespace(t, pid, "net")
			if other, ok := networks[ns]; ok {
				t.Errorf("Redis of %s shares its network with %s", name, other)
			}
			networks[ns] = name
			status := processStatus(t, pid)
			uid, gid := strconv.Itoa(int(cred.Uid)), strconv.Itoa(int(cred.Gid))
			for key, want := range map[string][]string{
				"Uid": {uid, uid, uid, uid}, "Gid": {gid, gid, gid, gid},
				"CapEff": {"0000000000000000"}, "CapBnd": {"0000000000000000"},
				"NoNewPrivs": {"1"}, "Seccomp": {"2"},
			} {
				if !slices.Equal(status[key], want) {
					t.Errorf("Redis of %s has %s %v, want %v", name, key, status[key], want)
				}
			}
			command := "id -u && id -G && ls -A /var/www && " + redisCommand(t, spec, "main", "GET", "owner")
			want := fmt.Sprintf("%d %d %s %s", cred.Uid, cred.Gid, name, name)
			if out, code := visitor.run(command); code != 0 || strings.Join(strings.Fields(out), " ") != want {
				t.Errorf("SSH to %s: exit %d, got %q, want %q", name, code, out, want)
			}
		}
	}
	check()
	unit := redisUnit(b, "main")
	before := mainPIDs(t, unit)[unit]
	killRedis(t, a, "main")
	// A cache can lose its last writes. Only refill the one that crashed.
	wantInRedis(t, "after the crash", a, "main", "OK", "SET", "owner", a.Domain.String())
	check()
	if property(t, unit, "MainPID") != before {
		t.Errorf("%s restarted along with the other site", unit)
	}
}
