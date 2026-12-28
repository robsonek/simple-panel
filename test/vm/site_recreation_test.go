//go:build vm

package vm

import (
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// Reuse all of the names, without asking to restore a backup.
func TestRecreatedSiteStartsEmpty(t *testing.T) {
	webServer(t)
	needBackups(t)
	needSandbox(t)
	needCron(t)
	a, password := shop(t, "a.test", "8.4", "shopa")
	b, other := shop(t, "b.test", "8.4", "shopb")
	changeShop(t, b, "shopb", other)
	writePrivateFiles(t, a)
	kept := writePrivateFiles(t, b)
	access := api.LogQuery{Site: a.Domain, Kind: api.LogAccess, Lines: 100}
	checkLog := func(marker, home string) {
		t.Helper()
		if page := get(t, "http://a.test/?"+marker); page.status != 200 || page.body != home {
			t.Fatalf("the request for the log entry: %d %.80q, want %q", page.status, page.body, home)
		}
		eventually(t, "the current request reaches the log", func() bool {
			return strings.Contains(logText(t, access), marker)
		})
	}
	checkLog("previous-owner", "apple one")
	id := idOf(t, a, "shopa")
	_, public := newKey(t, "old-owner")
	applyKeys(t, a, public)
	applyCron(t, a, cronJobSpec(t, 1, never, "true"))
	mustSetRedis(t, a, []string{"main 64"})
	wantInRedis(t, "before deletion", a, "main", "OK", "SET", "owner", "old")
	checkCounts := func(want int) {
		t.Helper()
		ref := api.SiteRef{Domain: a.Domain}
		cron, err := call[api.CronStatus](t, api.OpCronStatus, ref)
		if err != nil {
			t.Fatal(err)
		}
		redis, err := call[api.RedisStatus](t, api.OpRedisStatus, ref)
		if err != nil {
			t.Fatal(err)
		}
		if len(keysStatus(t, a).Keys) != want || len(cron.Jobs) != want ||
			len(redis.Instances) != want || len(databaseNames(t, a)) != want {
			t.Fatalf("want %d each of SSH keys, cron jobs, Redis instances and databases", want)
		}
	}
	checkCounts(1)
	mustDelete(t, a)
	checkShop(t, b, "apple,pear two")
	mustApply(t, a)
	checkCounts(0)
	privateFiles{}.check(t, a)
	kept.check(t, b)
	if !status(t, a).Empty || exists("/var/www/a.test/config.php")() || exists("/var/www/a.test/public/index.php")() {
		t.Error("the recreated site inherited files")
	}
	if sql(t, "SELECT Host FROM mysql.global_priv WHERE User='shopa'; SHOW DATABASES LIKE 'shopa'") != "" {
		t.Fatal("the previous SQL accounts or schema survived deletion")
	}

	mustSetRedis(t, a, []string{"main 64"})
	wantInRedis(t, "after recreation", a, "main", "0", "DBSIZE")
	name := parse(t, ident.ParseDBName, "shopa")
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: a.Domain, Name: name, User: name})
	if err != nil {
		t.Fatal(err)
	}
	if secret.Password == "" || secret.Password == password || idOf(t, a, "shopa") == id {
		t.Error("expected a fresh database identity and password")
	}
	if shopClient(t, a, "shopa", secret.Password, "SHOW TABLES") != "" {
		t.Error("expected an empty schema under the reused name")
	}
	checkHealthy(t, a)
	put(t, a, "public/index.php", "<?php echo 'new';")
	checkLog("current-owner", "new")
	if strings.Contains(logText(t, access), "previous-owner") {
		t.Error("the recreated site inherited the previous access log")
	}
	kept.check(t, b)
	checkShop(t, b, "apple,pear two")
}
