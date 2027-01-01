//go:build vm

package vm

import (
	"fmt"
	"regexp"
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

	done := make(chan string, 2)
	for _, name := range []string{"a.test", "b.test"} {
		go func(n string) {
			start := time.Now()
			out, err := simplePanel("backup", "restore", "--site", n, "--from", "local")
			done <- fmt.Sprintf("%s (%s): %v\n%s", n, time.Since(start).Round(time.Millisecond), err, out)
		}(name)
	}
	for range 2 {
		line := <-done
		t.Logf("restore %s", line)
		if strings.Contains(line, "nothing was restored") || regexp.MustCompile(`: [^<]*err`).MatchString(line) {
			t.Errorf("a concurrent restore failed: %s", line)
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
