//go:build vm

package vm

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Two restores at once, of different sites, must stay apart: the locks keep them from each
// other, both end in the state of their own backup, and nothing of either is left in
// MariaDB or on disk.
func TestTwoRestoresAtOnceStayApart(t *testing.T) {
	webServer(t)
	needCron(t)
	needBackups(t)
	a, aPass := shop(t, "a.test", "8.4", "dba")
	b, bPass := shop(t, "b.test", "8.4", "dbb")
	mustRun(t, "backup", "run")
	// Both move on from the backup, in files and in the database.
	changeShop(t, a, "dba", aPass)
	changeShop(t, b, "dbb", bPass)
	checkShop(t, a, "apple,pear two")
	checkShop(t, b, "apple,pear two")

	done := make(chan error, 2)
	for _, name := range []string{"a.test", "b.test"} {
		go func(n string) {
			start := time.Now()
			out, err := simplePanel("backup", "restore", "--site", n, "--from", "local")
			t.Logf("restore %s (%s):\n%s", n, time.Since(start).Round(time.Millisecond), out)
			if err != nil {
				err = fmt.Errorf("the restore of %s next to another one: %w", n, err)
			}
			done <- err
		}(name)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}

	// Each site is back in the state of its own backup, with its own objects and not the
	// other's; checkObjects also checks that the objects belong to the site's own user.
	checkShop(t, a, "apple one")
	checkShop(t, b, "apple one")
	checkObjects(t, a, "dba", aPass)
	checkObjects(t, b, "dbb", bPass)
	if got := strings.TrimSpace(sql(t, "SELECT COUNT(*) FROM dba.goods; SELECT COUNT(*) FROM dbb.goods")); got != "1\n1" {
		t.Errorf("the goods of the two sites after a concurrent restore: %q", got)
	}
	checkNoLeftovers(t)
	checkHealthy(t, a)
	checkHealthy(t, b)
}
