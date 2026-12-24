//go:build vm

package vm

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// A restore creates the databases that the site has lost since. If it is undone, only what it
// has created may go, and not what root makes by hand under the same name meanwhile.
func TestBackupUndoLeavesWhatRootHasMade(t *testing.T) {
	webServer(t)
	needBackups(t)
	spec, _ := shop(t, "shop.test", "8.4", "aaa") // comes first and takes a while
	last := parse(t, ident.ParseDBName, "zzz")
	if _, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: last, User: last}); err != nil {
		t.Fatal(err)
	}
	sql(t, "CREATE TABLE zzz.mine (id INT); INSERT INTO zzz.mine VALUES (7)")
	mustRun(t, "backup", "run")
	snap := siteBackups(t, spec).Snapshots[0]
	list := func() []api.Database {
		t.Helper()
		dbs, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: spec.Domain})
		if err != nil {
			t.Fatal(err)
		}
		return dbs.Databases
	}
	for _, db := range list() {
		if _, err := call[struct{}](t, api.OpDBDrop, api.DBDrop{Site: spec.Domain, Name: db.Name, ID: db.ID}); err != nil {
			t.Fatal(err)
		}
	}

	journals := func() []string {
		found, _ := filepath.Glob("/var/lib/simple-panel/backup/restore/*/journal.json")
		return found
	}
	// at starts a restore and calls do once ready is true, without any pause.
	at := func(ready func() bool, do func(*exec.Cmd)) (string, error) {
		t.Helper()
		var out bytes.Buffer
		cmd := exec.Command("/usr/bin/simple-panel", "backup", "restore", "--site", "shop.test", "--snapshot", snap.ID, "--from", snap.Place, "--db", "--no-safety-backup")
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		for {
			select {
			case err := <-ended:
				return out.String(), errors.Join(errors.New("it had ended before"), err)
			default:
			}
			if ready() {
				do(cmd)
				return "", <-ended
			}
		}
	}
	replacing := func() bool {
		for _, path := range journals() {
			if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), `"Phase": "replacing"`) {
				return true
			}
		}
		return false
	}
	accounts := func() string {
		return sql(t, "SELECT CONCAT(User, '@', Host) FROM mysql.global_priv WHERE User IN ('aaa', 'zzz') ORDER BY 1")
	}
	settled := func() {
		t.Helper()
		if !becomes(3*time.Minute, func() bool { return len(journals()) == 0 }) {
			t.Fatal("the restore is not undone")
		}
		checkNoLeftovers(t)
		if dbs := list(); len(dbs) > 0 {
			t.Fatalf("the record still has %+v", dbs)
		}
	}

	for _, hand := range []struct{ make, clean, look, want, accounts string }{
		{"CREATE DATABASE zzz; CREATE TABLE zzz.theirs (id INT); INSERT INTO zzz.theirs VALUES (42)", "DROP DATABASE zzz", "SELECT id FROM zzz.theirs", "42", ""},
		{"CREATE USER zzz@localhost IDENTIFIED BY 'by hand'", "DROP USER zzz@localhost", "SHOW DATABASES LIKE 'zzz'", "", "zzz@localhost"},
		{"CREATE USER zzz@127.0.0.1 IDENTIFIED BY 'by hand'", "DROP USER zzz@127.0.0.1", "SHOW DATABASES LIKE 'zzz'", "", "zzz@127.0.0.1"},
	} {
		var made []byte
		var handErr error
		_, err := at(replacing, func(*exec.Cmd) {
			made, handErr = exec.Command("/usr/bin/mariadb", "-e", hand.make).CombinedOutput()
		})
		if handErr != nil || err == nil {
			t.Fatalf("%s came too late: %v %s; the restore: %v", hand.make, handErr, made, err)
		}
		settled()
		if got := sql(t, hand.look); got != hand.want {
			t.Errorf("after %s: %q, want %q", hand.make, got, hand.want)
		}
		if got := accounts(); got != hand.accounts {
			t.Errorf("after %s: the accounts are %q, want %q", hand.make, got, hand.accounts)
		}
		if got := databaseCount(t, "aaa"); got != "0" {
			t.Errorf("after %s: the database that the restore had created is left", hand.make)
		}
		sql(t, hand.clean)
	}

	// Killed right after CREATE DATABASE, before the journal says that this has worked.
	early := 0
	for try := 0; early < 3; try++ {
		if try == 30 {
			t.Fatalf("only %d of %d restores were killed early enough", early, try)
		}
		out, _ := at(exists("/var/lib/mysql/zzz"), func(cmd *exec.Cmd) { cmd.Process.Kill() })
		if out != "" {
			t.Fatalf("the restore was not killed:\n%s", out)
		}
		for _, path := range journals() {
			data, err := os.ReadFile(path)
			if err != nil {
				continue // it is undone already
			}
			var j struct {
				Databases []struct {
					Name         string
					Created, Own bool
				}
			}
			if err := json.Unmarshal(data, &j); err != nil {
				t.Fatal(err)
			}
			for _, db := range j.Databases {
				if db.Name == "zzz" && db.Created && !db.Own {
					early++
				}
			}
		}
		settled()
		if got := sql(t, "SHOW DATABASES LIKE '%zz%'; SHOW DATABASES LIKE 'aaa'") + accounts(); got != "" {
			t.Fatalf("left in MariaDB: %q", got)
		}
	}

	// And it can still be restored.
	mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", snap.ID, "--from", snap.Place, "--db", "--no-safety-backup")
	if got := sql(t, "SELECT id FROM zzz.mine"); got != "7" || len(list()) != 2 {
		t.Errorf("restored %q, %+v", got, list())
	}
	checkShop(t, spec, "apple one")
	checkHealthy(t, spec)
}
