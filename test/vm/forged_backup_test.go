//go:build vm

package vm

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// oddNames is a database whose names try to leave the place where a dump, a list or a statement of root has them.
const oddNames = "CREATE TABLE `t``; CREATE DATABASE pwned; -- x` (`c``d` INT);\n" +
	"CREATE TABLE `a\nb'\"\\! touch /root/pwned\n\\! touch /root/pwned` (v TEXT COMMENT '*/; CREATE DATABASE pwned; /*');\n" +
	"INSERT INTO `t``; CREATE DATABASE pwned; -- x` VALUES (1);\n" +
	"CREATE VIEW `v``; CREATE DATABASE pwned; -- x` AS SELECT * FROM `t``; CREATE DATABASE pwned; -- x`;\n" +
	"DELIMITER ;;\n" +
	"CREATE TRIGGER `g``; CREATE DATABASE pwned; -- x` BEFORE INSERT ON `t``; CREATE DATABASE pwned; -- x` FOR EACH ROW BEGIN SET @x = ';\\n\\\\! touch /root/pwned\\n'; END;;\n" +
	"CREATE PROCEDURE `p``; CREATE DATABASE pwned; -- x`() COMMENT '\\n\\\\! touch /root/pwned\\n' BEGIN SELECT '\nDELIMITER //\n\\\\! touch /root/pwned\n'; END;;\n" +
	"CREATE EVENT `e``; CREATE DATABASE pwned; -- x` ON SCHEDULE EVERY 1 DAY DO SELECT 1;;\n" +
	"DELIMITER ;"

// Whoever has the place for backups and its key, or had the site, can write into a backup what he likes. A restore gives him
// what the site could do anyway, and nothing else.
func TestForgedBackup(t *testing.T) {
	webServer(t)
	needBackups(t)
	needMariaDB(t)
	needCron(t)
	spec, password := shop(t, "shop.test", "8.4", "shop")
	other, _ := shop(t, "other.test", "8.4", "other")
	if out := shopClient(t, spec, "shop", password, oddNames); out != "" {
		t.Fatal(out)
	}
	names := func() string {
		t.Helper()
		const of = " FROM information_schema."
		return sql(t, "SELECT HEX(table_name), table_type"+of+"tables WHERE table_schema = 'shop' ORDER BY 1; SELECT HEX(trigger_name)"+of+"triggers WHERE trigger_schema = 'shop' ORDER BY 1; "+
			"SELECT HEX(routine_name), HEX(routine_definition)"+of+"routines WHERE routine_schema = 'shop' ORDER BY 1; SELECT HEX(event_name)"+of+"events WHERE event_schema = 'shop' ORDER BY 1")
	}
	safe := func(when string) {
		t.Helper()
		if exists("/root/pwned")() {
			t.Errorf("%s: a command has run as root", when)
		}
		if got := sql(t, "SHOW DATABASES LIKE 'pwned%'; SELECT user FROM mysql.global_priv WHERE user LIKE 'pwned%'"); got != "" {
			t.Errorf("%s: MariaDB has %s", when, got)
		}
		checkShop(t, other, "apple one")
	}
	before := names()
	if strings.Count(before, "\n") < 8 {
		t.Fatalf("the names are not there:\n%s", before)
	}
	mustRun(t, "backup", "run", "--site", "shop.test")
	restore := func() (string, error) {
		t.Helper()
		out, err := simplePanel("backup", "restore", "--site", "shop.test", "--from", "local")
		siteBackups(t, spec) // it waits for the backup that follows
		return out, err
	}
	if out, err := restore(); err != nil {
		t.Fatalf("with odd names: %v\n%s", err, out)
	}
	if after := names(); after != before {
		t.Errorf("the names before\n%s\nafter\n%s", before, after)
	}
	safe("with odd names")
	checkNoLeftovers(t)

	// Statements that the dump of the site could not have. The first one is harmless, and shows that it is not the change itself
	// that is refused.
	const end, harmless = "\n-- Dump completed", "CREATE TABLE harmless (a INT);"
	for _, statement := range []string{
		harmless,
		"SET SESSION AUTHORIZATION root@localhost;\nCREATE DATABASE pwned;", "CREATE DATABASE pwned;", "CREATE USER pwned@localhost;", "GRANT ALL ON *.* TO pwned@localhost IDENTIFIED BY 'x';",
		"SET PASSWORD FOR root@localhost = PASSWORD('x');", "DROP DATABASE other;", "INSERT INTO other.kinds VALUES (2, 'x');", "USE other;\nDELETE FROM goods;",
		"SELECT 1 INTO OUTFILE '/var/lib/mysql/pwned';", "CREATE TABLE l AS SELECT LOAD_FILE('/etc/shadow') AS f;\nINSERT INTO l SELECT 1 / (SELECT f IS NOT NULL FROM l WHERE f IS NOT NULL);\nDROP DATABASE other;", "SET GLOBAL general_log = 1;", "INSTALL SONAME 'x';",
		"\\! touch /root/pwned", "system touch /root/pwned", "source /etc/passwd", "DELIMITER //\n\\! touch /root/pwned\n//",
	} {
		state := siteStateOf(t, spec)
		forget := forgeBackup(t, "shop.test", func(dir string) {
			forgeDump(t, dir, "shop.sql", func(dump string) string { return strings.Replace(dump, end, "\n"+statement+"\n"+end, 1) })
		})
		out, err := simplePanel("backup", "restore", "--site", "shop.test", "--from", "local", "--no-safety-backup")
		if (err == nil) != (statement == harmless) {
			t.Errorf("the dump with %q: %v\n%s", statement, err, out)
		}
		if err == nil {
			siteBackups(t, spec)
		} else if after := siteStateOf(t, spec); after != state {
			t.Errorf("%q: before\n%s\nafter\n%s", statement, state, after)
		}
		safe(statement)
		checkNoLeftovers(t)
		forget()
	}

	checkForgedFiles(t, spec, restore)
	safe("with forged files")
	checkForgedSettings(t, spec, other)
	safe("with forged settings")
}

// checkForgedFiles has files in a backup that give more rights, or lead out of the site.
func checkForgedFiles(t *testing.T, spec api.SiteSpec, restore func() (string, error)) {
	t.Helper()
	forgeBackup(t, "shop.test", func(dir string) {
		at := dir + "/files/"
		output(t, "/usr/bin/cp", "/usr/bin/id", at+"suid")
		output(t, "/usr/bin/chown", "0:0", at+"suid")
		output(t, "/usr/bin/chmod", "6755", at+"suid")
		output(t, "/usr/bin/cp", "/usr/bin/id", at+"able")
		output(t, "/usr/sbin/setcap", "cap_setuid+ep", at+"able")
		output(t, "/usr/bin/mknod", at+"disk", "b", "8", "0")
		output(t, "/usr/bin/mkdir", at+"out")
		output(t, "/usr/bin/ln", "-s", "/etc", at+"out/etc")
		output(t, "/usr/bin/ln", "-s", "/root/pwned", at+"out/pwned")
	})
	if out, err := restore(); err != nil {
		t.Fatalf("with forged files: %v\n%s", err, out)
	}
	uid := siteUser(t, spec).Uid
	home := "/var/www/" + spec.Domain.String()
	if left := output(t, "/usr/bin/find", home, "-mindepth", "1", "(", "-type", "b", "-o", "-type", "c", "-o", "-user", "0", ")", "-not", "-path", "*/.sp*", "-printf", "%p %M %U\n"); left != "" {
		t.Errorf("the site has now\n%s", left)
	}
	// What can go without these rights is there.
	for _, name := range []string{"suid", "able"} {
		info, err := os.Lstat(home + "/" + name)
		if err != nil {
			t.Errorf("the restore has not brought %s: %v", name, err)
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uid || info.Mode() != 0o755 || info.Size() == 0 {
			t.Errorf("%s is %v with %d bytes, %+v", name, info.Mode(), info.Size(), info.Sys())
		}
	}
	for name, want := range map[string]string{"etc": "/etc", "pwned": "/root/pwned"} {
		if got, err := os.Readlink(home + "/out/" + name); err != nil || got != want {
			t.Errorf("the link out/%s leads to %q, %v", name, got, err)
		}
	}
	if info, err := os.Lstat(home + "/disk"); err == nil && (!info.Mode().IsRegular() || info.Size() > 0) { // restic hands on an empty file
		t.Errorf("the restore has made %v with %d bytes of a device", info.Mode(), info.Size())
	}
	if got := output(t, "/usr/sbin/getcap", "-r", home); got != "" {
		t.Errorf("a program with more rights: %s", got)
	}
}

// checkForgedSettings has settings in a backup that nobody could have entered in the panel. The site is not there, so that they
// would all count.
func checkForgedSettings(t *testing.T, spec, other api.SiteSpec) {
	t.Helper()
	if out, err := simplePanel("site", "delete", "shop.test", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	type object = map[string]any
	database := func(record object) object { return record["Databases"].([]any)[0].(object) }
	site := func(record object) object { return record["Spec"].(object) }
	_, key := newKey(t, "forged")
	for name, c := range map[string]struct {
		change func(record object)
		want   string // of the reason, so that it is this what is refused
	}{
		"the database mysql":           {func(r object) { database(r)["Name"] = "mysql" }, `name "mysql": this name is reserved`},
		"the user root":                {func(r object) { database(r)["User"] = "root" }, `name "root": this name is reserved`},
		"a name with a path":           {func(r object) { database(r)["Name"] = "../other" }, `invalid database name "../other"`},
		"the database of the other":    {func(r object) { database(r)["Name"] = "other" }, "the database other belongs to another site"},
		"the user of the other":        {func(r object) { database(r)["User"] = "other" }, "the database user other belongs to the database other of other.test"},
		"a hash with a statement":      {func(r object) { database(r)["Hash"] = "*0' OR '1'='1" }, "have a database shop that is not as it should be"},
		"a character set":              {func(r object) { database(r)["Charset"] = "utf8; DROP DATABASE other" }, "have a database shop that is not as it should be"},
		"the other site":               {func(r object) { site(r)["Domain"] = other.Domain.String() }, "are those of other.test"},
		"the system user of the other": {func(r object) { site(r)["User"] = other.User.String() }, "the user of shop.test must be "},
		"an alias of the other":        {func(r object) { site(r)["Aliases"] = []string{other.Domain.String()} }, "other.test already belongs to the site other.test"},
		"a directory outside":          {func(r object) { site(r)["PublicDir"] = "../other.test/public" }, `invalid public directory "../other.test/public"`},
		"a cron job with two lines": {func(r object) {
			r["CronJobs"] = []object{{"ID": 1, "Schedule": "* * * * *", "Command": "true\n* * * * * root touch /root/pwned", "Enabled": true}}
		}, "invalid command"},
		"a key with options": {func(r object) {
			r["SSHKeys"] = []object{{"Name": "x", "Key": `command="touch /root/pwned" ` + key}}
		}, "options before the key type are not allowed"},
		"a package for an extension":  {func(r object) { r["Extensions"] = []string{"--reinstall"} }, "an extension of PHP that is not as it should be"},
		"a setting that there is not": {func(r object) { site(r)["Root"] = true }, `unknown field "Root"`},
	} {
		forget := forgeBackup(t, "shop.test", func(dir string) { forgeRecord(t, dir, c.change) })
		out, err := simplePanel("backup", "restore", "--site", "shop.test", "--from", "local")
		if err == nil {
			t.Errorf("%s: restored\n%s", name, out)
			if out, err := simplePanel("site", "delete", "shop.test", "--yes", "--without-backup"); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		}
		if !strings.Contains(out, c.want) {
			t.Errorf("%s: refused without %q:\n%s", name, c.want, out)
		}
		if exists("/var/www/shop.test")() {
			t.Errorf("%s: something of the site is there", name)
		}
		forget()
	}
	if out, err := simplePanel("backup", "restore", "--site", "shop.test", "--from", "local"); err != nil {
		t.Errorf("the backup that nobody has changed: %v\n%s", err, out)
	}
	siteBackups(t, spec)
	if got := fmt.Sprint(sql(t, "SELECT user FROM mysql.global_priv WHERE user NOT IN ('root', 'mysql', 'mariadb.sys', 'shop', 'other', 'PUBLIC') AND user NOT LIKE 'mariadb%'")); got != "" {
		t.Errorf("MariaDB has the users %s", got)
	}
}
