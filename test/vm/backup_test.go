//go:build vm

package vm

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const (
	localRepo     = "/var/backups/simple-panel"
	localKey      = "/etc/simple-panel/backup/local.key"
	backupUnit    = "simple-panel-backup.service"
	backupTimer   = "simple-panel-backup.timer"
	s3Address     = "127.0.0.1:7070"
	s3Root        = "/srv/s3"
	s3Credentials = "/root/sp-test-s3"
	s3AccessKey   = "sp-test-access"
	s3SecretKey   = "sp-test-secret-0123456789"

	// handoverDir makes run.sh throw this VM away and run the test again in a new one,
	// which gets the directory as handoverFile.
	handoverDir  = "/var/lib/sp-test-handover"
	handoverFile = "/tmp/sp-handover.tar"
)

// prepareBackups does what the setup does about backups, on a server without it.
func prepareBackups(ctx context.Context) error {
	for _, path := range []string{"/usr/bin/restic", "/usr/bin/bwrap"} {
		if !exists(path)() {
			if err := apt.InstallMinimal(ctx, sysruntest.Changer{Runner: sysrun.Exec{}}, func(string) {}, "restic", "bubblewrap"); err != nil {
				return err
			}
			break
		}
	}
	// Those of the package, if it is not installed.
	for _, unit := range []string{backupUnit, backupTimer} {
		if exists("/usr/lib/systemd/system/" + unit)() {
			continue
		}
		data, err := os.ReadFile("/tmp/" + unit)
		if err != nil {
			return err
		}
		if err := os.WriteFile("/etc/systemd/system/"+unit, data, 0o644); err != nil {
			return err
		}
	}
	if out, err := exec.CommandContext(ctx, "/usr/bin/systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("daemon-reload: %w: %s", err, out)
	}
	if _, err := agent.New(sysrun.Exec{}).SetUpBackups(ctx, func(string) {}); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, "/usr/bin/systemctl", "enable", "--now", backupTimer).CombinedOutput(); err != nil {
		return fmt.Errorf("enable the timer: %w: %s", err, out)
	}
	return nil
}

// needBackups sets backups up, without which no site can be deleted. It also keeps
// daily upgrades away: one of systemd in the middle of a deletion makes that fail.
func needBackups(t *testing.T) {
	t.Helper()
	if exists(localKey)() {
		return
	}
	stopDailyApt(t)
	if err := prepareBackups(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// startS3 runs an S3 server that keeps its data in s3Root.
func startS3(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(s3Root+"/backups", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s3Credentials, []byte(s3AccessKey+"\n"+s3SecretKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemd-run", "--quiet", "--unit=sp-test-s3", "--setenv=ROOT_ACCESS_KEY="+s3AccessKey, "--setenv=ROOT_SECRET_KEY="+s3SecretKey,
		"/tmp/versitygw", "--port", s3Address, "posix", s3Root)
	t.Cleanup(func() { exec.Command("/usr/bin/systemctl", "stop", "sp-test-s3.service").Run() })
	eventually(t, "the S3 server answers", func() bool {
		conn, err := net.Dial("tcp", s3Address)
		if err == nil {
			conn.Close()
		}
		return err == nil
	})
}

func s3Setup(more ...string) []string {
	return append([]string{"backup", "setup", "--non-interactive", "--s3-endpoint", "http://" + s3Address, "--s3-bucket", "backups", "--s3-prefix", "server1", "--s3-credentials-file", s3Credentials}, more...)
}

// shopApp is an application whose configuration has the password of its database.
const shopApp = `<?php
$c = require __DIR__ . '/../config.php';
try {
	$db = new mysqli('localhost', $c['user'], $c['password'], $c['database']);
	echo implode(',', array_column($db->query('SELECT name FROM goods ORDER BY id')->fetch_all(), 0)), ' ', file_get_contents(__DIR__ . '/../version');
} catch (Exception $e) { echo 'error: ', $e->getMessage(); }
`

// shopSQL makes one of everything that a database can have.
const shopSQL = `CREATE TABLE kinds (id INT PRIMARY KEY, name VARCHAR(20)) ENGINE=InnoDB;
CREATE TABLE goods (id INT AUTO_INCREMENT PRIMARY KEY, kind INT, name VARCHAR(200), picture BLOB,
	CONSTRAINT goods_kind FOREIGN KEY (kind) REFERENCES kinds (id)) ENGINE=InnoDB;
CREATE TABLE seen (what VARCHAR(200)) ENGINE=MyISAM;
CREATE SEQUENCE numbers;
INSERT INTO kinds VALUES (1, 'fruit');
CREATE VIEW fruits AS SELECT g.name FROM goods g JOIN kinds k ON g.kind = k.id;
CREATE VIEW short AS SELECT upper_name(name) AS name FROM fruits;
DELIMITER ;;
CREATE TRIGGER noted AFTER INSERT ON goods FOR EACH ROW BEGIN INSERT INTO seen VALUES (NEW.name); END;;
CREATE PROCEDURE add_fruit(IN n VARCHAR(200)) BEGIN INSERT INTO goods (kind, name) VALUES (1, n); END;;
CREATE EVENT cleaning ON SCHEDULE EVERY 1 DAY DO DELETE FROM seen;;
DELIMITER ;
INSERT INTO goods (kind, name, picture) VALUES (1, 'apple', x'00ff27');`

// shop creates a site with a database, and returns the password.
func shop(t *testing.T, name, version, database string) (api.SiteSpec, string) {
	t.Helper()
	spec := phpSpec(t, name, version)
	mustApply(t, spec)
	needMariaDB(t)
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: parse(t, ident.ParseDBName, database), User: parse(t, ident.ParseDBName, database)})
	if err != nil {
		t.Fatal(err)
	}
	put(t, spec, "config.php", fmt.Sprintf("<?php return ['user' => '%[1]s', 'password' => '%[2]s', 'database' => '%[1]s'];", database, secret.Password))
	put(t, spec, "version", "one")
	put(t, spec, "public/index.php", shopApp)
	function := "CREATE FUNCTION upper_name(n VARCHAR(200)) RETURNS VARCHAR(200) DETERMINISTIC RETURN UPPER(n);\n"
	if out := shopClient(t, spec, database, secret.Password, function+shopSQL); out != "" {
		t.Fatalf("filling the database: %s", out)
	}
	checkShop(t, spec, "apple one")
	return spec, secret.Password
}

func shopClient(t *testing.T, spec api.SiteSpec, database, password, statements string) string {
	t.Helper()
	return client(t, spec, "socket", database, password, "USE "+database+";\n"+statements)
}

// checkShop waits until the site says this: what is in its database and in its files.
func checkShop(t *testing.T, spec api.SiteSpec, want string) {
	t.Helper()
	var got answer
	if !becomes(15*time.Second, func() bool {
		var err error
		got, err = request("http://"+spec.Domain.String()+"/", nil)
		return err == nil && got.status == 200 && got.body == want
	}) {
		t.Errorf("%s says %d %q, want %q", spec.Domain, got.status, got.body, want)
	}
}

// becomes waits until something is so, and reports whether it was in time.
func becomes(limit time.Duration, ok func() bool) bool {
	for deadline := time.Now().Add(limit); ; time.Sleep(100 * time.Millisecond) {
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// changeShop makes the site say "apple,pear two".
func changeShop(t *testing.T, spec api.SiteSpec, database, password string) {
	t.Helper()
	put(t, spec, "version", "two")
	put(t, spec, "added.txt", "since the backup")
	if out := shopClient(t, spec, database, password, "CALL add_fruit('pear'); CREATE TABLE added (id INT); DROP VIEW short;"); out != "" {
		t.Fatal(out)
	}
	checkShop(t, spec, "apple,pear two")
}

// checkObjects makes sure that everything of shopSQL works and belongs to the user of
// the site.
func checkObjects(t *testing.T, spec api.SiteSpec, database, password string) {
	t.Helper()
	if got := shopClient(t, spec, database, password, "SELECT name FROM short ORDER BY 1; CALL add_fruit('fig'); SELECT COUNT(*) FROM seen WHERE what = 'fig'; DELETE FROM goods WHERE name = 'fig'; DELETE FROM seen WHERE what = 'fig'; SELECT HEX(picture) FROM goods WHERE id = 1; SELECT NEXTVAL(numbers) > 0;"); got != "APPLE\n1\n00FF27\n1\n" {
		t.Errorf("views, triggers and routines: %q", got)
	}
	if got := shopClient(t, spec, database, password, "INSERT INTO goods (kind, name) VALUES (77, 'x');"); !strings.Contains(got, "foreign key constraint fails") {
		t.Errorf("the foreign key: %q", got)
	}
	owners := sql(t, fmt.Sprintf("SELECT DISTINCT definer FROM (SELECT definer FROM information_schema.views WHERE table_schema = '%[1]s' UNION ALL SELECT definer FROM information_schema.triggers WHERE trigger_schema = '%[1]s'"+
		" UNION ALL SELECT definer FROM information_schema.routines WHERE routine_schema = '%[1]s' UNION ALL SELECT definer FROM information_schema.events WHERE event_schema = '%[1]s') d", database))
	if owners != database+"@localhost" {
		t.Errorf("owners of the objects: %q", owners)
	}
}

// checkNoLeftovers makes sure that a restore has left nothing.
func checkNoLeftovers(t *testing.T) {
	t.Helper()
	afterRestoreBackup(t)
	if got := sql(t, "SHOW DATABASES LIKE 'sp-%'; SELECT User FROM mysql.global_priv WHERE User LIKE 'sp-%'"); got != "" {
		t.Errorf("left in MariaDB: %s", got)
	}
	for _, pattern := range []string{"/var/www/.sp-restore/*", "/var/lib/simple-panel/backup/restore/*", "/var/lib/simple-panel/backup/staging/*"} {
		if left, _ := filepath.Glob(pattern); len(left) > 0 {
			t.Errorf("left: %q", left)
		}
	}
}

func siteBackups(t *testing.T, spec api.SiteSpec) api.BackupList {
	t.Helper()
	afterRestoreBackup(t)
	list, err := call[api.BackupList](t, api.OpBackupList, api.BackupQuery{Site: &spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestBackupRestore(t *testing.T) {
	a := webServer(t)
	needCron(t)
	needBackups(t)
	startS3(t)
	t.Logf("backup setup:\n%s", mustRun(t, s3Setup()...))
	spec, password := shop(t, "shop.test", "8.4", "shop")
	other := phpSpec(t, "other.test", "8.4")
	mustApply(t, other)
	put(t, other, "public/index.php", "<?php echo 'other';")
	// What a site may have, and what a backup or a restore could trip over.
	asSite(t, spec, `cd /var/www/shop.test && ln -s /etc etc && ln -s public current && mkdir -m 0500 locked && chmod 0700 locked && echo x >locked/file && chmod 0400 locked/file && chmod 0500 locked &&
		mkfifo fifo && touch -- '-rf' 'a b' $'new\nline' && mkdir -p .sp/tmp && echo secret >.sp/tmp/upload && touch -d '2020-01-02 03:04:05' version`)

	out := mustRun(t, "backup", "run")
	t.Logf("backup run:\n%s", out)
	list := siteBackups(t, spec)
	if len(list.Snapshots) != 2 || len(list.Places) != 2 || list.Places[0].LastSuccess.IsZero() || list.Places[1].LastSuccess.IsZero() || list.Places[0].Checked.IsZero() || list.Next.IsZero() {
		t.Fatalf("backups: %+v", list)
	}
	table := mustRun(t, "backup", "list", "--site", "shop.test")
	if len(regexp.MustCompile(`(?m)^[0-9a-f]{8} .* (local|remote) .* shop\.test`).FindAllString(string(table), -1)) != 2 {
		t.Errorf("backup list:\n%s", table)
	}
	checkNoBackupSecrets(t)

	restore := func(place string, files, databases bool) {
		t.Helper()
		// The oldest one: a restore makes one before and one after it.
		list := siteBackups(t, spec)
		slices.Reverse(list.Snapshots)
		i := slices.IndexFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == place && snap.Reason == "" })
		if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: place, Snapshot: list.Snapshots[i].ID, Files: files, Databases: databases}); err != nil {
			t.Fatalf("restore from %s: %v", place, err)
		}
		checkNoLeftovers(t)
		checkHealthy(t, spec)
	}

	changeShop(t, spec, "shop", password)
	restore(api.BackupLocal, true, false)
	checkShop(t, spec, "apple,pear one")
	if exists("/var/www/shop.test/added.txt")() {
		t.Error("a file that was added since the backup is still there")
	}
	checkRestoredFiles(t, spec)

	put(t, spec, "version", "two")
	restore(api.BackupRemote, false, true)
	checkShop(t, spec, "apple two")
	checkObjects(t, spec, "shop", password)
	if got := sql(t, "SHOW TABLES FROM shop LIKE 'added'"); got != "" {
		t.Error("a table that was added since the backup is still there")
	}

	// The password in the files is the one of that time.
	changeShop(t, spec, "shop", password)
	if _, err := call[api.DBSecret](t, api.OpDBResetPassword, resetOf(t, spec, parse(t, ident.ParseDBName, "shop"))); err != nil {
		t.Fatal(err)
	}
	restore(api.BackupRemote, true, true)
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", password)

	// A backup of another site is none of this one.
	foreign := siteBackups(t, other).Snapshots[0]
	_, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: foreign.Place, Snapshot: foreign.ID, Files: true})
	if err == nil || !strings.Contains(err.Error(), "there is no backup") {
		t.Errorf("with a backup of another site: %v", err)
	}
	checkShop(t, spec, "apple one")

	checkHostileDump(t, spec)
	checkFailedRestores(t, spec, password)
	checkKilledRestores(t, spec, password)
	checkUndoWithoutMariaDB(t, a, spec, password)
	checkKeptDefinitions(t, spec, password)
	checkLostDatabase(t, spec, password)
	checkLostDirectory(t, spec, password)
	checkPreparedTransaction(t, spec, password)
	checkHostileSite(t, other)
}

// afterRestoreBackup waits for the backup that begins by itself after a restore. Until its end,
// nobody knows how many backups there are, and it has the lock of the site.
func afterRestoreBackup(t *testing.T) {
	t.Helper()
	within(t, 3*time.Minute, "the backup after a restore ends", func() bool {
		out := output(t, "/usr/bin/systemctl", "list-units", "--plain", "--no-legend", "--state=active,activating,deactivating", "simple-panel-backup-*.service")
		return strings.TrimSpace(out) == ""
	})
}

// checkPreparedTransaction has the site leave a transaction that no connection holds.
func checkPreparedTransaction(t *testing.T, spec api.SiteSpec, password string) {
	t.Helper()
	list := siteBackups(t, spec)
	first := list.Snapshots[len(list.Snapshots)-1]
	// Its ID would be a command in the shell of whoever copies it.
	const id = "'$(touch /root/sp-proof)`id`'"
	if out := shopClient(t, spec, "shop", password, "CREATE TABLE locked (id INT) ENGINE=InnoDB; XA START "+id+"; INSERT INTO locked VALUES (1); XA END "+id+"; XA PREPARE "+id+";"); out != "" {
		t.Fatal(out)
	}
	out, err := simplePanel("backup", "restore", "--site", "shop.test", "--snapshot", first.ID, "--from", first.Place, "--no-safety-backup")
	t.Logf("a restore with a prepared transaction:\n%s", out)
	command := regexp.MustCompile(`sudo mariadb -e "XA ROLLBACK [^"]*"`).FindString(out)
	if err == nil || command == "" || strings.Contains(out, "touch") {
		t.Fatalf("%v, command %q", err, command)
	}
	run := exec.Command("/bin/bash", "-s")
	run.Stdin = strings.NewReader(command)
	if out, err := run.CombinedOutput(); err != nil {
		t.Errorf("%s: %v %s", command, err, out)
	}
	if got := sql(t, "XA RECOVER"); got != "" || exists("/root/sp-proof")() {
		t.Errorf("left: %q", got)
	}
	if !becomes(2*time.Minute, func() bool { state := status(t, spec); return state.Attention == "" && len(state.Drift) == 0 }) {
		t.Errorf("the site does not come back: %+v", status(t, spec))
	}
	sql(t, "DROP TABLE shop.locked")
	checkNoLeftovers(t)
	checkHealthy(t, spec)
}

// checkLostDirectory deletes the directory of the site and does what the messages say, until all
// is well again.
func checkLostDirectory(t *testing.T, spec api.SiteSpec, password string) {
	t.Helper()
	const home = "/var/www/shop.test"
	changeShop(t, spec, "shop", password)
	list := siteBackups(t, spec)
	first := list.Snapshots[len(list.Snapshots)-1]
	restore := api.BackupRestore{Site: spec.Domain, Place: first.Place, Snapshot: first.ID, Files: true, Databases: true}
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "sudo mkdir "+home) {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err := call[struct{}](t, api.OpBackupRestore, restore)
	refused("a restore in the panel", err)
	out, err := simplePanel("backup", "restore", "--site", "shop.test", "--no-safety-backup")
	if err == nil {
		t.Error("the command has restored a site without its directory")
	}
	refused("the command", fmt.Errorf("%s", out))
	_, err = call[struct{}](t, api.OpSiteApply, spec)
	refused("applying the site", err)
	if state := status(t, spec); !strings.Contains(state.Attention, "sudo mkdir "+home) {
		t.Errorf("state %+v", state)
	}
	if got := sql(t, "SHOW TABLES FROM shop LIKE 'added'"); got == "" {
		t.Error("the databases have changed")
	}
	mustDocumented(t, "sudo mkdir /var/www/shop.example.com", "shop.example.com", "shop.test")
	mustApply(t, spec)
	if _, err := call[struct{}](t, api.OpBackupRestore, restore); err != nil {
		t.Fatal(err)
	}
	checkNoLeftovers(t)
	checkShop(t, spec, "apple one")
	checkRestoredFiles(t, spec)
	checkHealthy(t, spec)
}

// checkLostDatabase has the user of the site drop the database, which he may do.
func checkLostDatabase(t *testing.T, spec api.SiteSpec, password string) {
	t.Helper()
	name := parse(t, ident.ParseDBName, "shop")
	before := resetOf(t, spec, name)
	if out := shopClient(t, spec, "shop", password, "DROP DATABASE shop;"); out != "" {
		t.Fatal(out)
	}
	list := siteBackups(t, spec)
	first := list.Snapshots[len(list.Snapshots)-1]
	out, err := simplePanel("backup", "run", "--site", "shop.test")
	if err == nil || !strings.Contains(out, "MariaDB does not have the database shop any more") {
		t.Errorf("a backup without the database: %v\n%s", err, out)
	}
	if after := siteBackups(t, spec); len(after.Snapshots) != len(list.Snapshots)+2 {
		t.Errorf("%d backups before, %d after", len(list.Snapshots), len(after.Snapshots))
	}
	// With a backup of the present state first.
	if _, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: first.Place, Snapshot: first.ID, Databases: true}); err != nil {
		t.Fatal(err)
	}
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", password)
	checkHealthy(t, spec)
	checkNoLeftovers(t)
	if after := resetOf(t, spec, name); after != before {
		t.Errorf("it was %+v and is %+v", before, after)
	}
}

func checkRestoredFiles(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	dir := "/var/www/" + spec.Domain.String()
	uid := siteUser(t, spec).Uid
	if target, err := os.Readlink(dir + "/etc"); err != nil || target != "/etc" {
		t.Errorf("the link: %q, %v", target, err)
	}
	for name, mode := range map[string]fs.FileMode{"locked": fs.ModeDir | 0o500, "locked/file": 0o400, "version": 0o644, "a b": 0o644, "-rf": 0o644, "new\nline": 0o644} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Error(err)
			continue
		}
		if st := info.Sys().(*syscall.Stat_t); info.Mode() != mode || st.Uid != uid || st.Gid != uid {
			t.Errorf("%q has the mode %v and belongs to %d:%d", name, info.Mode(), st.Uid, st.Gid)
		}
	}
	if info, err := os.Stat(dir + "/version"); err != nil || info.ModTime().UTC().Format("2006-01-02") != "2020-01-02" && info.ModTime().Year() != 2020 {
		t.Errorf("time of a file: %v, %v", info, err)
	}
	if exists(dir + "/.sp/tmp/upload")() {
		t.Error("temporary files were in the backup")
	}
}

// checkNoBackupSecrets looks for the keys where others could read them.
func checkNoBackupSecrets(t *testing.T) {
	t.Helper()
	key, err := os.ReadFile(localKey)
	if err != nil {
		t.Fatal(err)
	}
	logs := output(t, "/usr/bin/journalctl", "--no-pager", "--output=cat", "--unit=simple-panel*", "--unit=sp-test-agent*")
	list, err := call[json.RawMessage](t, api.OpBackupList, api.BackupQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{strings.TrimSpace(string(key)), s3SecretKey, s3AccessKey} {
		if strings.Contains(logs, secret) || strings.Contains(string(list), secret) {
			t.Errorf("a log or an answer has the secret %.10s", secret)
		}
	}
	for _, path := range []string{"/etc/simple-panel/backup", localRepo, "/var/lib/simple-panel/backup"} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v", path, info, err)
		}
	}
}

// forgeBackup makes a backup of a site as somebody could who has the place for backups and its key: the newest one, as change
// leaves it. It returns what takes it away again.
func forgeBackup(t *testing.T, host string, change func(dir string)) (forget func()) {
	t.Helper()
	const dir = "/root/sp-test-hostile"
	key := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
	run := func(program string, args ...string) {
		t.Helper()
		cmd := exec.Command(program, args...)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+key)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %q: %v\n%s", program, args, err, out)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	run("/usr/bin/restic", "-r", localRepo, "--no-cache", "restore", "latest", "--host", host, "--target", dir)
	change(dir)
	run("/usr/bin/bwrap", "--bind", "/", "/", "--tmpfs", "/mnt", "--bind", dir, "/mnt", "--chdir", "/mnt",
		"/usr/bin/restic", "-r", localRepo, "--no-cache", "backup", "--host", host, "files", "databases", "site.json")
	return func() { run("/usr/bin/restic", "-r", localRepo, "--no-cache", "forget", "latest", "--host", host) }
}

// forgeDump changes the dump of a database in a backup, and the size and hash of it in the settings.
func forgeDump(t *testing.T, dir, file string, change func(dump string) string) {
	t.Helper()
	dump, err := os.ReadFile(dir + "/databases/" + file)
	if err != nil {
		t.Fatal(err)
	}
	changed := change(string(dump))
	if changed == string(dump) {
		t.Fatalf("%s is as it was", file)
	}
	if err := os.WriteFile(dir+"/databases/"+file, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	forgeRecord(t, dir, func(record map[string]any) {
		name, _, _ := strings.Cut(file, ".")
		for _, one := range record["Databases"].([]any) {
			if db := one.(map[string]any); db["Name"] == name {
				db["Size"], db["SHA256"] = len(changed), fmt.Sprintf("%x", sha256.Sum256([]byte(changed)))
			}
		}
	})
}

// forgeRecord changes the settings in a backup.
func forgeRecord(t *testing.T, dir string, change func(record map[string]any)) {
	t.Helper()
	var record map[string]any
	data, err := os.ReadFile(dir + "/site.json")
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err != nil {
		t.Fatal(err)
	}
	change(record)
	if data, err = json.Marshal(record); err == nil {
		err = os.WriteFile(dir+"/site.json", data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// checkHostileDump restores a backup that somebody has changed, so that the dump wants a
// file of root. The database must not get it.
func checkHostileDump(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	const end = "\n-- Dump completed"
	forget := forgeBackup(t, "shop.test", func(dir string) {
		forgeDump(t, dir, "shop.sql", func(dump string) string {
			return strings.Replace(dump, end, "\nCREATE TABLE stolen (line TEXT);\nLOAD DATA LOCAL INFILE '/etc/shadow' INTO TABLE stolen;\n"+end, 1)
		})
	})
	before := siteStateOf(t, spec)
	out, err := simplePanel("backup", "restore", "--site", "shop.test", "--from", "local", "--no-safety-backup")
	t.Logf("a dump that wants a file of root:\n%s", out)
	if err == nil || !strings.Contains(out, "MariaDB refused it") {
		t.Errorf("the dump was accepted: %v", err)
	}
	if got := sql(t, "SHOW TABLES FROM shop LIKE 'stolen'"); got != "" {
		t.Error("the table with the file of root is there")
	}
	if after := siteStateOf(t, spec); after != before {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}
	checkNoLeftovers(t)
	forget()
	checkShop(t, spec, "apple one")
}

// siteStateOf is what a restore could change.
func siteStateOf(t *testing.T, spec api.SiteSpec) string {
	t.Helper()
	return output(t, "/usr/bin/find", "/var/www/"+spec.Domain.String(), "-path", "*/.sp", "-prune", "-o", "-printf", "%P %M %U %s %T@ %l\n") +
		sql(t, "CHECKSUM TABLE shop.goods, shop.kinds, shop.seen; SHOW TABLES FROM shop; SELECT Priv FROM mysql.global_priv WHERE User = 'shop'; SELECT routine_name FROM information_schema.routines WHERE routine_schema = 'shop'")
}

// checkFailedRestores makes restores fail and looks at the site afterwards.
func checkFailedRestores(t *testing.T, spec api.SiteSpec, password string) {
	t.Helper()
	changeShop(t, spec, "shop", password)
	before := withoutTimes(siteStateOf(t, spec))
	first := func() api.BackupSnapshot {
		list := siteBackups(t, spec)
		return list.Snapshots[len(list.Snapshots)-1]
	}()
	try := func(name string) {
		t.Helper()
		out, err := simplePanel("backup", "restore", "--site", "shop.test", "--snapshot", first.ID, "--from", first.Place, "--no-safety-backup")
		if err == nil {
			t.Errorf("%s: the restore succeeded:\n%s", name, out)
		}
		t.Logf("%s:\n%s", name, out)
		if after := withoutTimes(siteStateOf(t, spec)); after != before {
			t.Errorf("%s: before\n%s\nafter\n%s", name, before, after)
		}
		checkNoLeftovers(t)
		checkShop(t, spec, "apple,pear two")
		checkHealthy(t, spec)
	}

	output(t, "/usr/bin/systemctl", "stop", "mariadb.service")
	out, err := simplePanel("backup", "restore", "--site", "shop.test", "--snapshot", first.ID, "--from", first.Place, "--no-safety-backup")
	output(t, "/usr/bin/systemctl", "start", "mariadb.service")
	if err == nil {
		t.Errorf("without MariaDB: %s", out)
	}
	checkShop(t, spec, "apple,pear two")

	// PHP cannot start with its configuration, which is found out at the very end.
	user := spec.User.String()
	unit := "/etc/systemd/system/" + fpmUnit(spec) + ".service.d"
	if err := os.MkdirAll(unit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit+"/broken.conf", []byte("[Service]\nExecStartPre=/usr/bin/test ! -e /var/www/shop.test/locked/file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	asSite(t, spec, "chmod 0700 /var/www/shop.test/locked; rm /var/www/shop.test/locked/file; chmod 0500 /var/www/shop.test/locked")
	before = withoutTimes(siteStateOf(t, spec))
	try("PHP of " + user + " does not start")
	if err := os.RemoveAll(unit); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")

	// No space for the files.
	filler := "/var/www/filler"
	free := strings.Fields(output(t, "/usr/bin/df", "--output=avail", "-B1M", "/var/www"))[1]
	var megabytes int
	fmt.Sscan(free, &megabytes)
	output(t, "/usr/bin/fallocate", "-l", fmt.Sprintf("%dM", megabytes-600), filler)
	try("the disk is full")
	if err := os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", first.ID, "--from", first.Place, "--no-safety-backup"); !strings.Contains(string(out), "The site was restored") {
		t.Errorf("restore:\n%s", out)
	}
	checkShop(t, spec, "apple one")
}

// withoutTimes leaves out what the panel itself touches.
func withoutTimes(state string) string {
	return regexp.MustCompile(`(?m)^( d\S+ \d+) \d+ \S+`).ReplaceAllString(state, "$1")
}

// checkKilledRestores kills the restore at several points. The agent has to bring the
// site back into one of the two states by itself.
func checkKilledRestores(t *testing.T, spec api.SiteSpec, password string) {
	t.Helper()
	list := siteBackups(t, spec)
	first := list.Snapshots[len(list.Snapshots)-1]
	for _, at := range []string{"Fetching the database", "Stopping the site", "Putting the database shop in place", "Putting the files in place", "Starting the site"} {
		changeShop(t, spec, "shop", password)
		cmd := exec.Command("/usr/bin/simple-panel", "backup", "restore", "--site", "shop.test", "--snapshot", first.ID, "--from", first.Place, "--no-safety-backup")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for lines := bufio.NewScanner(out); lines.Scan(); {
			if strings.HasPrefix(lines.Text(), at) {
				break
			}
		}
		cmd.Process.Kill()
		cmd.Wait()
		if !becomes(3*time.Minute, func() bool {
			left, _ := filepath.Glob("/var/lib/simple-panel/backup/restore/*")
			return len(left) == 0
		}) {
			t.Fatalf("killed at %q: the agent does not settle it", at)
		}
		a, err := request("http://shop.test/", nil)
		if !becomes(20*time.Second, func() bool {
			a, err = request("http://shop.test/", nil)
			return err == nil && a.status == 200
		}) || a.body != "apple,pear two" && a.body != "apple one" {
			t.Errorf("killed at %q: the site says %v %q", at, err, a.body)
		}
		t.Logf("killed at %q: %s", at, a.body)
		checkNoLeftovers(t)
		checkHealthy(t, spec)
		// The next round begins at the same state.
		mustRun(t, "backup", "restore", "--site", "shop.test", "--snapshot", first.ID, "--from", first.Place, "--no-safety-backup")
		checkShop(t, spec, "apple one")
	}
}

// oldRestore are the arguments that restore the first backup of shop.test.
func oldRestore(t *testing.T, spec api.SiteSpec) []string {
	t.Helper()
	list := siteBackups(t, spec)
	first := list.Snapshots[len(list.Snapshots)-1]
	return []string{"backup", "restore", "--site", "shop.test", "--snapshot", first.ID, "--from", first.Place, "--no-safety-backup"}
}

// checkUndoWithoutMariaDB cuts a restore off once the database is replaced, and MariaDB does
// not run when the agent first looks. The site must not run on a mixture, and what happens
// to the database before the next attempt must not stop that.
func checkUndoWithoutMariaDB(t *testing.T, a *agentProcess, spec api.SiteSpec, password string) {
	t.Helper()
	changeShop(t, spec, "shop", password)
	put(t, spec, "public/static.txt", "a static file")
	before := withoutTimes(siteStateOf(t, spec))
	args := oldRestore(t, spec)
	signal := func(sig syscall.Signal) {
		if err := a.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
	signal(syscall.SIGSTOP)
	cmd := exec.Command("/usr/bin/simple-panel", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		if strings.HasPrefix(lines.Text(), "Putting the files in place") {
			break
		}
	}
	cmd.Process.Kill()
	cmd.Wait()
	if got := sql(t, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'sp-old-shop'"); got == "0" {
		t.Fatal("the database was not replaced yet")
	}
	output(t, "/usr/bin/systemctl", "stop", "mariadb.service")
	signal(syscall.SIGCONT)
	if !becomes(time.Minute, func() bool { return strings.Contains(a.logged(), "is not undone yet") }) {
		t.Fatal("the agent does not try")
	}
	if version, err := os.ReadFile("/var/www/shop.test/version"); err != nil || string(version) != "two" {
		t.Errorf("the files are not back: %q, %v", version, err)
	}
	if answer, err := request("http://shop.test/", nil); err == nil && answer.status == 200 {
		t.Errorf("the site runs although its tables are not back: %q", answer.body)
	}
	// The backup does not have this file, so it comes from the previous ones.
	if answer := get(t, "http://shop.test/static.txt"); answer.status != 200 || answer.body != "a static file" {
		t.Errorf("a static file while the site is off: %d %q", answer.status, answer.body)
	}
	var state api.SiteState
	if !becomes(20*time.Second, func() bool {
		state = status(t, spec) // only "busy" during an attempt
		return strings.Contains(state.Attention, "sudo systemctl start mariadb") && strings.Contains(state.Attention, "static files")
	}) {
		t.Errorf("the panel does not say why the site is off: %+v", state)
	}
	// The next attempt has to cope with this. One table was in the backup, one is among
	// those that wait, and one is new.
	signal(syscall.SIGSTOP)
	output(t, "/usr/bin/systemctl", "start", "mariadb.service")
	sql(t, "DROP TABLE shop.goods; CREATE TABLE shop.added (other TEXT); CREATE TABLE shop.fresh (id INT); CREATE VIEW shop.numbers2 AS SELECT 1")
	signal(syscall.SIGCONT)
	if !becomes(time.Minute, func() bool {
		left, _ := filepath.Glob("/var/lib/simple-panel/backup/restore/*")
		return len(left) == 0
	}) {
		t.Fatalf("the agent does not get on:\n%s", a.logged())
	}
	if after := withoutTimes(siteStateOf(t, spec)); after != before {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}
	checkShop(t, spec, "apple,pear two")
	checkNoLeftovers(t)
	checkHealthy(t, spec)
	mustRun(t, args...)
	checkShop(t, spec, "apple one")
}

// checkKeptDefinitions undoes a restore of a site with a view that only root can create. The
// command that the panel shows then has to work.
func checkKeptDefinitions(t *testing.T, spec api.SiteSpec, password string) {
	t.Helper()
	sql(t, "CREATE VIEW shop.rooted AS SELECT User FROM mysql.global_priv")
	// For the server this is one statement, and for the client that loads a dump there are three.
	hide := exec.Command("/usr/bin/mariadb", "--no-defaults", "--binary-mode", "--user=shop", "shop")
	hide.Env = append(os.Environ(), "MYSQL_PWD="+password)
	hide.Stdin = strings.NewReader("DELIMITER //\nCREATE PROCEDURE hidden() SELECT 1 --\x01 ;; CREATE DATABASE `sp-proof` ;; SELECT 2\n FROM dual//\n")
	if out, err := hide.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	unit := "/etc/systemd/system/" + fpmUnit(spec) + ".service.d"
	if err := os.MkdirAll(unit, 0o755); err != nil {
		t.Fatal(err)
	}
	// PHP starts with the present files only.
	if err := os.WriteFile(unit+"/broken.conf", []byte("[Service]\nExecStartPre=/usr/bin/test -e /var/www/shop.test/present\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	put(t, spec, "present", "")
	out, err := simplePanel(oldRestore(t, spec)...)
	t.Logf("a restore that is undone without the view of root:\n%s", out)
	if err := os.RemoveAll(unit); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	command := regexp.MustCompile(`sudo cat (\S+) \| mariadb (.*) --password (\w+)`).FindStringSubmatch(out)
	if err == nil || command == nil || strings.Contains(out, "sudo mariadb") {
		t.Fatalf("nothing says how to go on: %v", err)
	}
	if state := status(t, spec); !strings.Contains(state.Attention, command[0]) {
		t.Errorf("the panel says %q", state.Attention)
	}
	checkShop(t, spec, "apple one") // it works without the view
	// Twice, because triggers that are there already must not matter.
	for range 2 {
		load := exec.Command("/bin/bash", "-s")
		load.Env = append(os.Environ(), "MYSQL_PWD="+password) // nobody is there who types it
		load.Stdin = strings.NewReader("cat " + command[1] + " | mariadb " + command[2] + " " + command[3])
		load.Run() // what the user of the database may not do is left out
	}
	if got := sql(t, "SELECT COUNT(*) FROM information_schema.views WHERE table_schema = 'shop' AND table_name = 'rooted'; SHOW DATABASES LIKE 'sp-proof%'; SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = 'shop' AND routine_name = 'hidden'"); got != "0\n1" {
		t.Errorf("the view of root, what the site has hidden, and its routine: %q", got)
	}
	sql(t, "DROP PROCEDURE shop.hidden")
	checkObjects(t, spec, "shop", password)
	mustApply(t, spec)
	checkHealthy(t, spec)
	checkNoLeftovers(t)
}

// checkHostileSite has a site swap directories for links to the root directory while
// it is backed up. Nothing of root may get into the backup.
func checkHostileSite(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	dir := "/var/www/" + spec.Domain.String()
	asSite(t, spec, `cd `+dir+` && for i in $(seq 100); do mkdir -p x$i/etc/simple-panel/backup x$i/repository x$i/root; for f in etc/shadow etc/simple-panel/backup/local.key repository/config root/sp-test-s3; do echo bait >x$i/$f; done; done`)
	cred := siteUser(t, spec)
	swap := exec.Command("/bin/bash", "-s")
	swap.Stdin = strings.NewReader(`cd ` + dir + `; while :; do for i in $(seq 100); do mv x$i y$i; ln -s / x$i; rm x$i; mv y$i x$i; done; done`)
	swap.SysProcAttr = &syscall.SysProcAttr{Credential: &cred, Setpgid: true}
	if err := swap.Start(); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if out, err := simplePanel("backup", "run", "--site", spec.Domain.String()); err != nil {
			t.Errorf("a backup of a site that changes all the time: %v\n%s", err, out)
		}
	}
	syscall.Kill(-swap.Process.Pid, syscall.SIGKILL)
	swap.Wait()
	secret := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
	shadow := strings.Split(output(t, "/usr/bin/head", "-n1", "/etc/shadow"), "\n")[0]
	for _, snap := range siteBackups(t, spec).Snapshots {
		if snap.Place != api.BackupLocal {
			continue
		}
		cmd := exec.Command("/usr/bin/restic", "-r", localRepo, "--no-cache", "dump", "--archive", "tar", snap.ID, "/files")
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+secret)
		data, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{"the recovery key": secret, "/etc/shadow": shadow, "the S3 key": s3SecretKey, "the config of the repository": `"chunker_polynomial"`} {
			if strings.Contains(string(data), content) {
				t.Errorf("the backup %.8s of a hostile site has %s", snap.ID, name)
			}
		}
	}
}

func TestBackupSFTP(t *testing.T) {
	webServer(t)
	needBackups(t)
	output(t, "/usr/sbin/useradd", "--uid", "1500", "--create-home", "--shell", "/bin/sh", "storage")
	fingerprint := strings.Fields(output(t, "/usr/bin/ssh-keygen", "-l", "-f", "/etc/ssh/ssh_host_ed25519_key.pub"))[1]
	args := []string{"backup", "setup", "--non-interactive", "--sftp", "storage@127.0.0.1:panel/server1", "--sftp-fingerprint"}
	if out, err := simplePanel(append(args, "SHA256:wrong")...); err == nil || !strings.Contains(out, fingerprint) {
		t.Errorf("with a wrong fingerprint: %v\n%s", err, out)
	}
	// It prints its key before it tries, and cannot get in yet.
	out, err := simplePanel(append(args, fingerprint)...)
	public := regexp.MustCompile(`(?m)^ssh-ed25519 \S+.*$`).FindString(out)
	if err == nil || public == "" {
		t.Fatalf("without the key on the other side: %v\n%s", err, out)
	}
	if list, err := call[api.BackupList](t, api.OpBackupList, api.BackupQuery{}); err != nil || len(list.Places) != 1 {
		t.Errorf("a repository that does not work was stored: %+v, %v", list, err)
	}
	output(t, "/usr/bin/install", "-d", "-o", "storage", "-g", "storage", "-m", "0700", "/home/storage/.ssh", "/home/storage/panel")
	if err := os.WriteFile("/home/storage/.ssh/authorized_keys", []byte(public+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("backup setup:\n%s", mustRun(t, append(args, fingerprint)...))

	spec, password := shop(t, "shop.test", "8.4", "shop")
	mustRun(t, "backup", "run")
	changeShop(t, spec, "shop", password)
	t.Logf("restore:\n%s", mustRun(t, "backup", "restore", "--site", "shop.test", "--from", "remote"))
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", password)
	checkNoLeftovers(t)

	// By hand, as in the docs.
	afterRestoreBackup(t)
	t.Setenv("HOME", "/root")
	mustDocumented(t, `flock /run/simple-panel-backup-remote.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/remote.key restic -r sftp://USER@HOST:22/DIRECTORY -o sftp.args="-F none -i /etc/simple-panel/backup/sftp_key -o IdentitiesOnly=yes -o UserKnownHostsFile=/etc/simple-panel/backup/sftp_known_hosts" forget --host old.example.com --unsafe-allow-remove-all --prune`, "sftp://USER@HOST:22/DIRECTORY", siteBackups(t, spec).Places[1].Address, "old.example.com", "shop.test")
	if out := mustRun(t, "backup", "list", "--from", "remote"); strings.Contains(string(out), "shop.test") {
		t.Errorf("still in the remote place:\n%s", out)
	}

	// The other place is down: this one goes on, and both tell the truth.
	output(t, "/usr/bin/mv", "/home/storage/.ssh/authorized_keys", "/home/storage/.ssh/gone")
	if out, err := simplePanel("backup", "run"); err == nil {
		t.Errorf("the remote repository is away, and nobody says so:\n%s", out)
	}
	list := siteBackups(t, spec)
	if len(list.Places) != 2 || list.Places[0].Error != "" || list.Places[1].Error == "" {
		t.Errorf("places: %+v", list.Places)
	}
	if last := list.Snapshots[0]; last.Place != api.BackupLocal {
		t.Errorf("the last backup: %+v", last)
	}

	if out := mustRun(t, "backup", "forget-remote", "--yes"); !strings.Contains(string(out), "authorized_keys") {
		t.Errorf("backup forget-remote:\n%s", out)
	}
	if list := siteBackups(t, spec); len(list.Places) != 1 {
		t.Errorf("the remote place is still there: %+v", list.Places)
	}
	mustRun(t, "backup", "run")
}

func TestBackupDeletion(t *testing.T) {
	webServer(t)
	needCron(t)
	needSandbox(t)
	needBackups(t)
	spec, password := shop(t, "shop.test", "8.4", "shop")
	applyCron(t, spec, cronJobSpec(t, 7, never, "true"))
	_, public := newKey(t, "ola")
	applyKeys(t, spec, public)

	// Without a last backup nothing is deleted.
	output(t, "/usr/bin/mv", localRepo+"/config", localRepo+"/config.away")
	_, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: spec.Domain})
	if err == nil || !strings.Contains(err.Error(), "the site was not deleted, because its last backup failed") {
		t.Errorf("without a repository: %v", err)
	}
	checkShop(t, spec, "apple one")
	checkHealthy(t, spec)
	if out, err := simplePanel("site", "delete", "shop.test", "--yes"); err == nil {
		t.Errorf("root without --without-backup: %s", out)
	}
	output(t, "/usr/bin/mv", localRepo+"/config.away", localRepo+"/config")

	mustDelete(t, spec)
	if left := databaseCount(t, "shop"); left != "0" {
		t.Error("the database is still there")
	}
	list, err := call[api.BackupList](t, api.OpBackupList, api.BackupQuery{})
	if err != nil || len(list.Deleted) != 1 || list.Deleted[0].Domain != spec.Domain {
		t.Errorf("deleted sites: %+v, %v", list.Deleted, err)
	}

	t.Logf("restore:\n%s", mustRun(t, "backup", "restore", "--site", "shop.test"))
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", password)
	checkHealthy(t, spec)
	checkNoLeftovers(t)
	sites, err := call[api.SiteList](t, api.OpSiteList, api.SiteListQuery{})
	if err != nil || len(sites.Sites) != 1 || len(sites.Sites[0].CronJobs) != 1 || sites.Sites[0].CronJobs[0].ID != 7 || len(sites.Sites[0].SSHKeys) != 1 || sites.Sites[0].SSHKeys[0].Key.Bare().String() != strings.Join(strings.Fields(public)[:2], " ") {
		t.Errorf("sites: %+v, %v", sites, err)
	}

	// Root can do without.
	output(t, "/usr/bin/mv", localRepo+"/config", localRepo+"/config.away")
	mustRun(t, "site", "delete", "shop.test", "--yes", "--without-backup")
	if exists("/var/www/shop.test")() {
		t.Error("the site is still there")
	}
}

func databaseCount(t *testing.T, name string) string {
	t.Helper()
	return sql(t, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = '"+name+"'")
}

func TestBackupNoSpace(t *testing.T) {
	webServer(t)
	needBackups(t)
	// A disk of its own for the repository, with 300 MB.
	output(t, "/usr/bin/fallocate", "-l", "300M", "/srv/small.img")
	output(t, "/usr/sbin/mkfs.ext4", "-q", "-m", "0", "/srv/small.img")
	output(t, "/usr/bin/mount", "-o", "loop", "/srv/small.img", "/mnt")
	output(t, "/usr/bin/cp", "-a", localRepo+"/.", "/mnt/")
	output(t, "/usr/bin/chmod", "700", "/mnt")
	output(t, "/usr/bin/umount", "/mnt")
	output(t, "/usr/bin/mount", "-o", "loop", "/srv/small.img", localRepo)
	t.Cleanup(func() { exec.Command("/usr/bin/umount", localRepo).Run() })

	spec := phpSpec(t, "large.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", "<?php echo 'fine';")
	mustRun(t, "backup", "run")
	before := output(t, "/usr/bin/find", localRepo+"/snapshots", "-type", "f")
	used := func() (n int) {
		fmt.Sscan(strings.Fields(output(t, "/usr/bin/df", "--output=used", "-B1M", localRepo))[1], &n)
		return n
	}
	usedBefore := used()

	asSite(t, spec, "head -c 400M /dev/urandom >/var/www/large.test/large")
	start := time.Now()
	out, err := simplePanel("backup", "run")
	if err == nil || !strings.Contains(out, "free") || !strings.Contains(out, "large.test") {
		t.Errorf("a backup that does not fit: %v\n%s", err, out)
	}
	t.Logf("after %s:\n%s", time.Since(start), out)
	if after := output(t, "/usr/bin/find", localRepo+"/snapshots", "-type", "f"); !strings.Contains(after, strings.TrimSpace(strings.Split(before, "\n")[0])) {
		t.Errorf("old backups are gone: before\n%s\nafter\n%s", before, after)
	}
	if n := used(); n > usedBefore+40 {
		t.Errorf("the attempt has left %d MB", n-usedBefore)
	}
	asSite(t, spec, "rm /var/www/large.test/large")
	mustRun(t, "backup", "run")
}

// A backup must not keep anybody from working, and an upgrade must not end it.
func TestBackupDuringAnUpgrade(t *testing.T) {
	spec := installedSite(t)
	needBackups(t)
	other := phpSpec(t, "other.test", "8.4")
	mustApply(t, other)
	asSite(t, spec, "head -c 700M /dev/urandom >/var/www/package.test/large")
	if _, err := call[struct{}](t, api.OpBackupRun, api.BackupRun{}); err != nil {
		t.Fatal(err)
	}
	restic := func() bool { return exec.Command("/usr/bin/pgrep", "-x", "restic").Run() == nil }
	runs := func() bool { return property(t, backupUnit, "ActiveState") == "activating" }
	if !becomes(30*time.Second, restic) {
		t.Fatal("the backup does not start")
	}
	if list, err := call[api.BackupList](t, api.OpBackupList, api.BackupQuery{}); err != nil || !list.Running {
		t.Errorf("the backup runs, but %+v, %v", list, err)
	}
	for _, s := range []api.SiteSpec{other, spec} { // also the one that is being backed up
		s.PHP.MemoryMB = 192
		began := time.Now()
		mustApply(t, s)
		if d := time.Since(began); d > 20*time.Second {
			t.Errorf("a change of %s took %s", s.Domain, d)
		}
	}
	if !runs() {
		t.Error("the backup had ended before the changes had")
	}
	// A backup starts restic several times, with work in between, so there is not one at every moment.
	var nice []string
	if !becomes(30*time.Second, func() bool {
		out, _ := exec.Command("/usr/bin/ps", "-o", "ni=", "-C", "restic").Output() // an error if there is none
		nice = strings.Fields(string(out))
		return len(nice) > 0
	}) {
		t.Error("restic does not run any more")
	}
	for _, n := range nice {
		if n != "19" {
			t.Errorf("restic has the priority %s", n)
		}
	}
	before := property(t, backupUnit, "ExecMainStartTimestampMonotonic")
	installDeb(t, newDeb)
	if !runs() {
		t.Error("the backup did not survive the upgrade, or was too fast for this test")
	}
	if !becomes(5*time.Minute, func() bool { return !runs() }) {
		t.Fatal("the backup does not end")
	}
	if got := property(t, backupUnit, "ExecMainStartTimestampMonotonic"); got != before {
		t.Error("the backup was started again")
	}
	if result := property(t, backupUnit, "Result"); result != "success" {
		t.Errorf("result %s:\n%s", result, output(t, "/usr/bin/journalctl", "--no-pager", "--unit="+backupUnit))
	}
	if list := siteBackups(t, spec); len(list.Snapshots) != 1 {
		t.Errorf("backups: %+v", list)
	}
}

// The agent is restarted while somebody waits for a restore. One that still waits for its turn
// must never begin, and one that has begun must come to its end. The name makes run.sh bring
// the package, whose service the agent runs in.
func TestPackageAgentRestartDuringARestore(t *testing.T) {
	installedSite(t)
	needBackups(t)
	spec, password := shop(t, "shop.test", "8.4", "shop")
	mustRun(t, "backup", "run")
	first := siteBackups(t, spec).Snapshots[0]
	changeShop(t, spec, "shop", password)
	unit := "simple-panel-restore-" + spec.User.String() + ".service"
	restore := func() chan error {
		done := make(chan error, 1)
		go func() {
			_, err := call[struct{}](t, api.OpBackupRestore, api.BackupRestore{Site: spec.Domain, Place: first.Place, Snapshot: first.ID, Files: true, Databases: true})
			done <- err
		}()
		return done
	}
	answer := func(done chan error, want string) {
		t.Helper()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("answer %v, want %q", err, want)
			}
		case <-time.After(time.Minute):
			t.Fatal("no answer")
		}
	}

	// As during a backup of the site.
	busy, err := os.OpenFile("/run/simple-panel-site-"+spec.User.String()+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if err := syscall.Flock(int(busy.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := restore()
	select {
	case err := <-done:
		t.Fatalf("the restore does not wait: %v", err)
	case <-time.After(5 * time.Second):
	}
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	answer(done, "the operation was not started")
	if err := syscall.Flock(int(busy.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Second)
	if log := output(t, "/usr/bin/journalctl", "--no-pager", "--quiet", "--output=cat", "--unit="+unit); log != "" {
		t.Errorf("a restore has begun for which nobody waits:\n%s", log)
	}
	checkShop(t, spec, "apple,pear two")
	if last := siteBackups(t, spec).LastRestore; last != nil {
		t.Errorf("the last restore: %+v", last)
	}

	// The agent gives its operations 30 seconds, so PHP takes longer than that to start.
	slow := "/etc/systemd/system/" + fpmUnit(spec) + ".service.d"
	if err := os.MkdirAll(slow, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(slow+"/slow.conf", []byte("[Service]\nExecStartPre=/usr/bin/sleep 60\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	done = restore()
	journal := "/var/lib/simple-panel/backup/restore/" + spec.User.String() + "/journal.json"
	if !becomes(time.Minute, func() bool {
		data, _ := os.ReadFile(journal)
		return strings.Contains(string(data), `"replacing"`)
	}) {
		t.Fatal("the restore does not come to the replacement")
	}
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	answer(done, "The agent was stopped, but the restore goes on")
	if state := property(t, unit, "ActiveState"); state != "active" {
		t.Fatalf("the restore is %s:\n%s", state, output(t, "/usr/bin/journalctl", "--no-pager", "--unit="+unit))
	}
	if list := siteBackups(t, spec); !list.Running || list.LastRestore == nil || !list.LastRestore.Ended.IsZero() {
		t.Errorf("while it runs: %v %+v", list.Running, list.LastRestore)
	}
	if !becomes(2*time.Minute, func() bool { return property(t, unit, "ActiveState") != "active" }) {
		t.Fatal("the restore does not end")
	}
	if last := siteBackups(t, spec).LastRestore; last == nil || last.Ended.IsZero() || last.Error != "" {
		t.Errorf("the last restore: %+v", last)
	}
	if err := os.RemoveAll(slow); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", password)
	checkHealthy(t, spec)
	checkNoLeftovers(t)
}

// expected is what a server had before it was lost, for TestDisasterRecovery.
type expected struct{ RecoveryKey, Password, SitePassword, Orders string }

// TestDisasterRecovery loses a server. The new one is another VM, to which run.sh
// brings nothing but the content of handoverDir: the data of the S3 server, which stands
// for a storage provider, and what somebody has written down.
func TestDisasterRecovery(t *testing.T) {
	if exists(handoverFile)() {
		recoverServer(t)
		return
	}
	freshInstall(t)
	idleDailyApt(t) // setup enables the timers before the restore can stop them
	_, public := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--admin-key", public)
	stopAptTimers(t) // a new libc starts systemd again, and whoever asks it at that moment gets no answer
	key := out.find(t, `^  Recovery key: +(\S+)\r?$`)
	startS3(t)
	mustRun(t, s3Setup()...)
	// One that is not on every server.
	if _, err := call[struct{}](t, api.OpPHPInstall, api.PHPRef{Version: phpSpec(t, "x.test", "8.3").PHP.Version}); err != nil {
		t.Fatal(err)
	}
	spec, password := shop(t, "shop.test", "8.3", "shop")
	installPostgres(t)
	orders := createPG(t, spec, "orders", "orders")
	if out := ofOwner(t, spec, "orders", orders, "CREATE SCHEMA app; CREATE TABLE app.orders AS SELECT 'first' AS name; ALTER ROLE orders SET search_path = app, public"); out != "" {
		t.Fatal(out)
	}
	applyCron(t, spec, cronJobSpec(t, 7, never, "true"))
	_, ola := newKey(t, "ola")
	applyKeys(t, spec, ola)
	static := phpSpec(t, "static.test", "8.3")
	static.Kind, static.PHP = api.KindStatic, nil
	const sitePassword = "correct horse"
	hash, err := call[api.SitePasswordHash](t, api.OpSiteHashPassword, api.SitePassword{Password: sitePassword})
	if err != nil {
		t.Fatal(err)
	}
	static.Access.BasicAuth = &api.BasicAuth{User: "bob", Hash: hash.Hash}
	mustApply(t, static)
	put(t, static, "public/index.html", "static")
	target := parse(t, ident.ParseProxyTarget, "http://app.example.com")
	proxy := phpSpec(t, "proxy.test", "8.3")
	proxy.Kind, proxy.PHP, proxy.PublicDir, proxy.Proxy = api.KindProxy, nil, ident.PublicDir{}, &target
	mustApply(t, proxy)
	gone := static
	gone.Domain = parse(t, ident.ParseDomain, "gone.test")
	gone.User = phpSpec(t, "gone.test", "8.3").User
	mustApply(t, gone)
	mustRun(t, "backup", "run")
	mustDelete(t, gone)
	checkShop(t, spec, "apple one")
	killPrune(t, api.BackupRemote, s3Locks)
	lock := resticLocks(s3Locks)[0]
	output(t, "/usr/bin/cp", "-a", lock, "/root/lock")
	resticS3(t, key, "unlock", "--remove-all")

	// The server was lost long ago: all of this is much older than backups are kept.
	past := time.Now().AddDate(0, 0, -60)
	resticS3(t, key, "rewrite", "--forget", "--new-time", past.Format(time.DateTime))
	resticS3(t, key, "rewrite", "--forget", "--new-time", past.Add(time.Hour).Format(time.DateTime), "--tag", "reason=deletion")
	// It was lost in the middle of a prune.
	output(t, "/usr/bin/mkdir", "-p", s3Locks) // the S3 server removes empty directories
	output(t, "/usr/bin/cp", "-a", "/root/lock", s3Locks+"/"+filepath.Base(lock))

	output(t, "/usr/bin/systemctl", "stop", "sp-test-s3.service")
	if err := os.MkdirAll(handoverDir, 0o700); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/tar", "--xattrs", "--xattrs-include=*", "-C", s3Root, "-cf", handoverDir+"/s3.tar", ".")
	data, err := json.Marshal(expected{key, password, sitePassword, orders})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(handoverDir+"/expected.json", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if t.Failed() {
		os.RemoveAll(handoverDir)
	}
}

// resticS3 runs restic on the remote repository, as somebody with the recovery key could
// do from any computer.
func resticS3(t *testing.T, key string, args ...string) string {
	t.Helper()
	cmd := exec.Command("/usr/bin/restic", append([]string{"-r", "s3:http://" + s3Address + "/backups/server1", "--no-cache"}, args...)...)
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+key, "AWS_ACCESS_KEY_ID="+s3AccessKey, "AWS_SECRET_ACCESS_KEY="+s3SecretKey)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restic %q: %v\n%s", args, err, out)
	}
	return string(out)
}

func recoverServer(t *testing.T) {
	const dir = "/root/handover"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/tar", "-C", dir, "-xf", handoverFile)
	data, err := os.ReadFile(dir + "/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var want expected
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s3Root, 0o755); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/tar", "--xattrs", "--xattrs-include=*", "-C", s3Root, "-xf", dir+"/s3.tar")
	startS3(t)

	// From here on, these are the steps of docs/recovery.md.
	freshInstall(t)
	idleDailyApt(t) // setup enables the timers before the restore can stop them
	_, public := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--admin-key", public)
	stopAptTimers(t) // a new libc starts systemd again, and whoever asks it at that moment gets no answer
	if out.find(t, `^  Recovery key: +(\S+)\r?$`) == want.RecoveryKey {
		t.Fatal("this is not a new server")
	}
	if out, err := simplePanel(s3Setup()...); err == nil || !strings.Contains(out, "--recovery-key-file") {
		t.Errorf("without the recovery key: %v\n%s", err, out)
	}
	connect := func(directory string, more ...[2]string) *typist {
		p := startOnTerminal(t, "simple-panel backup setup")
		for _, a := range append([][2]string{
			{"Where are the remote backups to go?", "1"}, {"Endpoint of S3", "http://" + s3Address}, {"Name of the bucket", "backups"},
			{"Directory in the bucket", directory}, {"Region", ""}, {"Access key", s3AccessKey}, {"Secret key", s3SecretKey},
		}, more...) {
			p.answer(a[0], a[1])
		}
		return p
	}
	// A typing mistake must not end in a new, empty repository.
	mistyped := connect("sever1")
	mistyped.wait("If you expected some")
	mistyped.interrupt()
	if exists(s3Root+"/backups/sever1/config")() || exists("/etc/simple-panel/backup/remote.json")() {
		t.Error("a repository was made in a mistyped place")
	}
	p := connect("server1", [2]string{"Enter their recovery key", "wrong"}, [2]string{"This key does not open them", strings.ToLower(want.RecoveryKey)},
		[2]string{"Is the lock to be removed?", "yes"})
	p.wait("Nothing is deleted there until you say")
	p.wait("shop.test, the last one from")
	p.wait("static.test")
	p.wait("backup restore --all")
	if err := p.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	found := p.screen.String()
	t.Logf("backup setup:\n%s", found)
	for _, secret := range []string{s3AccessKey, s3SecretKey, strings.ToLower(want.RecoveryKey)} {
		if strings.Contains(found, secret) {
			t.Errorf("the terminal shows %q", secret)
		}
	}
	// Two nights come before anybody restores anything.
	waitForClock(t)
	output(t, "/usr/bin/systemctl", "start", backupUnit)
	if left := resticS3(t, want.RecoveryKey, "snapshots"); !strings.Contains(left, "gone.test") {
		t.Errorf("after such a long pause, nothing may expire at once:\n%s", left)
	}
	output(t, "/usr/bin/systemctl", "start", backupUnit)
	if left := resticS3(t, want.RecoveryKey, "snapshots"); !strings.Contains(left, "gone.test") {
		t.Errorf("nobody has said for how long to keep the backups of the lost server:\n%s", left)
	}
	mustRun(t, "backup", "retention", "--days", "14", "--weeks", "0", "--months", "0", "--yes") // which the page would do after the restore
	output(t, "/usr/bin/systemctl", "start", backupUnit)
	left := resticS3(t, want.RecoveryKey, "snapshots")
	t.Logf("after the third scheduled backup of the new server:\n%s", left)
	for name, stays := range map[string]bool{"shop.test": true, "static.test": true, "gone.test": false} {
		if strings.Contains(left, name) != stays {
			t.Errorf("%s is in the repository: %v", name, !stays)
		}
	}
	// Once more, as somebody who corrects something: it needs no key now.
	if out, err := simplePanel(s3Setup()...); err != nil {
		t.Errorf("backup setup again: %v\n%s", err, out)
	}
	if exists(agent.MariaDBConf)() {
		t.Error("MariaDB is there before a site needs it")
	}
	if said := mustDocumented(t, "sudo simple-panel backup restore --all"); strings.Count(said, "need MariaDB, which is not on this server yet") != 1 {
		t.Errorf("the restore says nothing about MariaDB:\n%s", said)
	} else if strings.Count(said, "need PostgreSQL, which is not on this server yet") != 1 {
		t.Errorf("the restore says nothing about PostgreSQL:\n%s", said)
	}
	wantMariaDB(t)

	spec := phpSpec(t, "shop.test", "8.3")
	checkShop(t, spec, "apple one")
	checkObjects(t, spec, "shop", want.Password)
	if got := ofOwner(t, spec, "orders", want.Orders, "SELECT name FROM orders"); got != "first\n" {
		t.Errorf("the database in PostgreSQL: %q", got)
	}
	wantPostgres(t, spec)
	nothingOfARestore(t)
	checkHealthy(t, spec)
	static := phpSpec(t, "static.test", "8.3")
	if a := get(t, "http://static.test/"); a.status != 401 {
		t.Errorf("static.test without its password: %d %q", a.status, a.body)
	}
	req, err := http.NewRequest(http.MethodGet, "http://static.test/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("bob", want.SitePassword)
	if resp, err := httpClient.Do(req); err != nil {
		t.Error(err)
	} else {
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "static" || err != nil {
			t.Errorf("static.test with its password: %d %q, %v", resp.StatusCode, body, err)
		}
	}
	proxy := phpSpec(t, "proxy.test", "8.3")
	checkHealthy(t, static)
	checkHealthy(t, proxy)
	if exists("/var/www/gone.test")() {
		t.Error("a site that was deleted on purpose is back")
	}

	// The panel shows them.
	outsideNetwork(t)
	b := newBrowser(clientIP(2))
	b.signIn(t, "admin", b.createAccount(t, out.link(t), "admin"))
	sites := b.get(t, "/sites")
	path := regexp.MustCompile(`href="(/sites/\d+)"[^>]*>\s*(?:<[^>]*>)*\s*shop\.test`).FindStringSubmatch(sites.body)
	if path == nil || !strings.Contains(sites.body, "static.test") {
		t.Fatalf("the panel does not show the sites: %s", sites.body)
	}
	for tab, text := range map[string]string{"/cron": "true", "/ssh": "test", "/databases": "shop", "/server": "The server matches the settings", "/backups": "UTC"} {
		if page := b.get(t, path[1]+tab); page.status != 200 || !strings.Contains(page.body, text) {
			t.Errorf("the tab %s has no %q: %d\n%s", tab, text, page.status, page.body)
		}
	}
	// And they can be changed there: the panel applies what it has taken over.
	if _, err := call[struct{}](t, api.OpSiteStatus, api.SiteRef{Domain: static.Domain}); err != nil {
		t.Error(err)
	}
	page := b.get(t, path[1]+"/settings")
	version := regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(page.body)
	if a := b.post(t, path[1]+"/apply", url.Values{"version": {version[1]}}); a.status != 303 {
		t.Fatalf("apply: %d %s", a.status, a.body)
	}
	within(t, time.Minute, "the site is applied", func() bool { return strings.Contains(b.get(t, path[1]).body, ">Active</span>") })
	checkShop(t, spec, "apple one")
	mustRun(t, "backup", "run")

	// Somebody removes old backups by hand, as with append-only storage. The new ones are the
	// first after two months, and those of the lost server must stay.
	for name, value := range map[string]string{"RESTIC_PASSWORD": want.RecoveryKey, "AWS_ACCESS_KEY_ID": s3AccessKey, "AWS_SECRET_ACCESS_KEY": s3SecretKey} {
		t.Setenv(name, value)
	}
	t.Setenv("HOME", "/root")
	mustDocumented(t, "restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --group-by host --keep-within 14d --keep-daily 14 --prune", "https://ENDPOINT/BUCKET/DIRECTORY", "http://"+s3Address+"/backups/server1")
	left = resticS3(t, want.RecoveryKey, "snapshots", "--host", "shop.test")
	if n := strings.Count(left, "shop.test  "); n < 2 || !strings.Contains(left, time.Now().AddDate(0, 0, -60).Format(time.DateOnly)) {
		t.Errorf("the backup of the lost server is gone:\n%s", left)
	}
}
