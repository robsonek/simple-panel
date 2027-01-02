//go:build vm

package vm

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// breakIn tries without a pause to get into the PostgreSQL that a restore fills: at every path where it could be, and through
// whatever process the kernel lets it look into. Its first round goes to the present one, which is the site's own, so a program
// that cannot even do that is found.
const breakIn = `cd /var/www/shop.test/got || exit
live=%[1]s port=%[2]s
ask() { PGCONNECT_TIMEOUT=2 %[3]s -X -qAt -h "$1" -p $port -U postgres -d postgres -c "$2" >/dev/null 2>&1; }
ask $live 'SELECT 1' && touch can.$1
while [ ! -e stop ]; do
	echo >>rounds.$1
	for dir in $live.import /var/lib/simple-panel/import /var/lib/simple-panel/postgresql/.import/* ${live%%/*}/.import/${live##*/} /proc/[0-9]*/cwd /proc/[0-9]*/root/var/lib/simple-panel/import /proc/[0-9]*/root$live.import; do
		[ -S "$dir/.s.PGSQL.$port" ] || [ -e "$dir/PG_VERSION" ] || continue
		[ "$dir" -ef "$live" ] && continue
		echo "$dir" >>found.$1
		ask "$dir" "CREATE ROLE evil_$1 SUPERUSER LOGIN PASSWORD 'x'" && echo "a role in $dir" >>found.$1
		ask "$dir" "ALTER SYSTEM SET work_mem = '123MB'" && echo "a setting in $dir" >>found.$1
		{ echo "maintenance_work_mem = '123MB'" >>"$dir/postgresql.auto.conf"; } 2>/dev/null && echo "a file in $dir" >>found.$1
	done
	sleep 0.02
done
`

// breakInFromPostgres is the same for the superuser of the present PostgreSQL. What it says goes to whoever has started it.
const breakInFromPostgres = `SET client_min_messages = warning;
CREATE EXTENSION dblink;
SELECT 'can';
DO $$ DECLARE dir text; BEGIN
	LOOP
		RAISE WARNING 'round';
		FOREACH dir IN ARRAY ARRAY['%[1]s.import', '/var/lib/simple-panel/import', '%[3]s'] LOOP
			BEGIN
				PERFORM pg_ls_dir(dir);
				RAISE WARNING 'found %%', dir;
			EXCEPTION WHEN OTHERS THEN NULL; END;
			BEGIN
				PERFORM dblink_exec('host=' || dir || ' port=%[2]s user=postgres dbname=postgres', 'CREATE ROLE evil_postgres SUPERUSER LOGIN');
				RAISE WARNING 'found a role in %%', dir;
			EXCEPTION WHEN OTHERS THEN NULL; END;
		END LOOP;
		PERFORM pg_sleep(0.02);
	END LOOP;
END $$;
`

// TestPostgresRestoreWithAnIntruder restores the databases of a site while somebody is in it, and in its PostgreSQL. Nothing
// of him gets into the new one.
func TestPostgresRestoreWithAnIntruder(t *testing.T) {
	webServer(t)
	needBackups(t)
	needMariaDB(t)
	needCron(t)
	needSandbox(t)
	outsideNetwork(t)
	aptGet(t, "update")
	installPostgres(t)
	spec, _ := shop(t, "shop.test", "8.4", "goods")
	s := pgSite{spec, "films"}
	put(t, spec, "pgpassword", createPG(t, spec, "films", "films"))
	if out := s.run(t, "CREATE TABLE note AS SELECT 'one' AS n; CREATE TABLE big AS SELECT g AS id, repeat('x', 300) AS pad FROM generate_series(1, 1200000) g"); out != "" {
		t.Fatalf("filling the database: %s", out)
	}
	if err := backUp(spec); err != nil {
		t.Fatal(err)
	}
	first := siteBackups(t, spec).Snapshots[0].ID

	live, port := postgresData(spec), postgresPort(t, spec)
	imported := "/var/lib/simple-panel/postgresql/.import/" + spec.User.String()
	put(t, spec, "got/break-in.sh", fmt.Sprintf(breakIn, live, port, psql))
	put(t, spec, "got/break-in.sql", fmt.Sprintf(breakInFromPostgres, live, port, imported))
	put(t, spec, "public/shell.php", shell)
	const script = "/bin/bash /var/www/shop.test/got/break-in.sh "
	php(t, spec, "("+script+"php) >/dev/null 2>&1 &")
	applyCron(t, spec, cronJobSpec(t, 1, never, script+"cron"))
	startCron(t, spec, 1)
	mustSetPrograms(t, spec, []string{"evil 1 " + script + "program"})
	key, public := newKey(t, "ola")
	applyKeys(t, spec, public)
	visitorOf{t: t, from: clientIP(2), spec: spec, key: key}.start(script + "ssh")
	cred := siteUser(t, spec)
	// Outside of every sandbox, which nothing of a site is.
	for _, command := range []string{script + "user",
		fmt.Sprintf("cd /var/www/shop.test/got && %s -X -qAt -h %s -p %s -U postgres -d postgres -f break-in.sql >can.postgres 2>all.postgres", psql, live, port)} {
		cmd := exec.Command("/bin/bash", "-s")
		cmd.Stdin = strings.NewReader(command)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	}
	from := []string{"php", "cron", "program", "ssh", "user", "postgres"}
	rounds := func(name string) int {
		if name == "postgres" {
			data, _ := os.ReadFile("/var/www/shop.test/got/all.postgres")
			return strings.Count(string(data), "round")
		}
		data, _ := os.ReadFile("/var/www/shop.test/got/rounds." + name)
		return len(data)
	}
	for _, name := range from {
		within(t, 30*time.Second, name+" is at work", func() bool { return rounds(name) > 0 })
		if data, err := os.ReadFile("/var/www/shop.test/got/can." + name); err != nil || name == "postgres" && !strings.Contains(string(data), "can") {
			t.Errorf("%s does not even reach the present PostgreSQL: %v, %s", name, err, data)
		}
	}

	cmd := exec.Command("/usr/bin/simple-panel", "backup", "restore", "--site", "shop.test", "--no-safety-backup", "--db", "--snapshot", first)
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		t.Fatal(err)
	}
	began, before, during := time.Now(), map[string]int{}, map[string]int{}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		t.Logf("%s %s", time.Since(began).Round(time.Millisecond), lines.Text())
		for _, name := range from {
			switch {
			case strings.HasPrefix(lines.Text(), "Fetching the database films"):
				before[name] = rounds(name)
			case strings.HasPrefix(lines.Text(), "Stopping the site"):
				during[name] = rounds(name) - before[name]
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // the programs are back
	put(t, spec, "got/stop", "")
	for _, name := range from {
		if during[name] < 3 {
			t.Errorf("%s has tried it only %d times", name, during[name])
		}
		said := string(readOptional("/var/www/shop.test/got/found." + name))
		if name == "postgres" {
			for line := range strings.Lines(read(t, "/var/www/shop.test/got/all.postgres")) {
				if strings.Contains(line, "found") {
					said += line
				}
			}
		}
		if said != "" {
			t.Errorf("%s has found %.600s", name, said)
		}
	}
	if got := asPostgres(t, spec, "SELECT string_agg(rolname, ' ' ORDER BY rolname) FROM pg_roles WHERE rolname !~ '^pg_'; SELECT count(*) FROM pg_roles WHERE rolsuper; SHOW work_mem; SHOW maintenance_work_mem; SELECT count(*) FROM pg_extension WHERE extname = 'dblink'"); got != "films postgres\n1\n4MB\n64MB\n0" {
		t.Errorf("PostgreSQL has\n%s", got)
	}
	if got := s.run(t, "SELECT n FROM note; SELECT count(*) FROM big"); got != "one\n1200000\n" {
		t.Errorf("the database has %q", got)
	}
	nothingOfARestore(t)
}
