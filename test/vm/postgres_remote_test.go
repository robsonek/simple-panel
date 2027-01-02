//go:build vm

package vm

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
)

// postgresFrom is a program at an address outside that runs statements. It has to be connected before there is another one for the same
// kind of address. to is what psql connects to, without the server.
func postgresFrom(t *testing.T, address string, spec api.SiteSpec, to, password, statements string) *exec.Cmd {
	t.Helper()
	server, route := serverIP, []string{"-n", outside, "route", "replace", serverIP + "/32", "dev", "sp1", "src", address}
	if strings.Contains(address, ":") {
		server, route = serverIPv6, []string{"-n", outside, "-6", "route", "replace", serverIPv6 + "/128", "dev", "sp1", "src", address}
	}
	output(t, "/usr/sbin/ip", route...)
	cmd := exec.Command("/usr/sbin/ip", "netns", "exec", outside, psql, "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-c", statements,
		"host="+server+" port="+postgresPort(t, spec)+" connect_timeout=5 "+to)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+password)
	return cmd
}

// closeSilent closes a database of a PostgreSQL that gives the panel no answer.
func closeSilent(t *testing.T, spec api.SiteSpec, name string) {
	t.Helper()
	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: spec.Domain})
	if err != nil || !list.PostgresSilent {
		t.Errorf("the list: %+v, %v", list, err)
	}
	for _, db := range list.Databases {
		if db.Name.String() == name {
			_, err = call[struct{}](t, api.OpDBRemote, api.DBRemote{Site: spec.Domain, Name: db.Name, ID: db.ID, Off: true})
		}
	}
	if err != nil {
		t.Errorf("%s of a PostgreSQL that does not answer is not closed: %v", name, err)
	}
}

// slowRelay passes connections from port 5470 on to PostgreSQL, from the address that it is given. It stops each one after its first bytes, which
// ask for encryption, until the file exists, so PostgreSQL has begun with a connection that has not said yet who it is.
const slowRelay = `
import os, socket, sys, threading, time
def copy(a, b):
    try:
        while data := a.recv(65536): b.sendall(data)
    except OSError: pass
    for s in (a, b):
        try: s.shutdown(socket.SHUT_RDWR)
        except OSError: pass
def serve(c):
    s = socket.create_connection((sys.argv[2], int(sys.argv[3])), 10, (sys.argv[1], 0))
    s.settimeout(None); s.sendall(c.recv(8)); c.sendall(s.recv(1))
    print("begun", flush=True)
    while not os.path.exists(sys.argv[4]): time.sleep(0.05)
    threading.Thread(target=copy, args=(s, c), daemon=True).start(); copy(c, s)
l = socket.create_server(("127.0.0.1", 5470))
while True: threading.Thread(target=serve, args=(l.accept()[0],), daemon=True).start()
`

// checkPostgresSigningIn takes an address away from a database while somebody there connects without a pause, and while another connection of
// his has begun and not said yet who it is. The port stays open for him, because another database has the same address.
func checkPostgresSigningIn(t *testing.T, a api.SiteSpec, remote, secret string, set func(name string, readOnly bool, from ...string)) {
	t.Helper()
	const goOn, program = "/tmp/sp-go-on", "/tmp/sp-slowly.py"
	write(t, program, slowRelay)
	set("shop", false, clientIP(9), clientIP(10))
	set("blog", false, clientIP(10))
	said := &lockedBuffer{}
	relay := exec.Command("/usr/sbin/ip", "netns", "exec", outside, "python3", program, clientIP(10), serverIP, postgresPort(t, a), goOn)
	relay.Stdout, relay.Stderr = said, said
	if err := relay.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Process.Kill(); _ = relay.Wait() }()
	late := exec.Command("/usr/sbin/ip", "netns", "exec", outside, psql, "-X", "-qAt", "-c", "SELECT 'came in'", "host=127.0.0.1 port=5470 connect_timeout=90 sslmode=require "+remote)
	late.Env = append(os.Environ(), "PGPASSWORD="+secret)
	lateSaid := &lockedBuffer{}
	late.Stdout, late.Stderr = lateSaid, lateSaid
	within(t, 10*time.Second, "the relay listens", func() bool {
		return strings.Contains(output(t, "/usr/sbin/ip", "netns", "exec", outside, "ss", "-tlnH"), "127.0.0.1:5470 ")
	})
	if err := late.Start(); err != nil {
		t.Fatal(err)
	}
	within(t, 10*time.Second, "a connection has begun", func() bool { return strings.Contains(said.String(), "begun") })

	// Ten of them at once, each again as soon as it has ended.
	output(t, "/usr/sbin/ip", "-n", outside, "route", "replace", serverIP+"/32", "dev", "sp1", "src", clientIP(10))
	crowd := exec.Command("/usr/sbin/ip", "netns", "exec", outside, "/bin/bash", "-s", "--", psql, "host="+serverIP+" port="+postgresPort(t, a)+" connect_timeout=5 sslmode=require "+remote)
	crowd.Stdin = strings.NewReader(`for i in 1 2 3 4 5 6 7 8 9 10; do while :; do "$1" -X -qAt -c "SELECT pg_sleep(600)" "$2" </dev/null 2>/dev/null; done & done; wait`)
	crowd.Env = append(os.Environ(), "PGPASSWORD="+secret)
	crowd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := crowd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-crowd.Process.Pid, syscall.SIGKILL); _ = crowd.Wait() }()
	inside := func() string {
		return asPostgres(t, a, "SELECT count(*) FROM pg_stat_activity WHERE datname = 'shop' AND client_addr = '"+clientIP(10)+"' AND query LIKE '%pg_sleep%'")
	}
	within(t, 20*time.Second, "all of them are connected", func() bool { return inside() == "10" })
	for range 3 {
		set("shop", false, clientIP(9))
		if n := inside(); n != "0" {
			t.Errorf("%s of an address that was taken away are still connected", n)
		}
		time.Sleep(2 * time.Second)
		if n := inside(); n != "0" {
			t.Errorf("%s of an address that was taken away have come in again", n)
		}
		write(t, goOn, "")
		_ = late.Wait()
		if got := lateSaid.String(); strings.Contains(got, "came in") || got == "" {
			t.Errorf("who had begun before, and says who he is afterwards: %q", got)
		}
		set("shop", false, clientIP(9), clientIP(10))
		within(t, 20*time.Second, "they come in again once they may", func() bool { return inside() == "10" })
	}
	set("blog", false)
}

// What only a real PostgreSQL, systemd, ufw and the kernel show about direct access.
func TestPostgresFromOutside(t *testing.T) {
	webServer(t)
	stopDailyApt(t)
	needSandbox(t)
	outsideNetwork(t)
	a, b := phpSpec(t, "a.test", "8.5"), phpSpec(t, "b.test", "8.5")
	aptGet(t, "update")
	aptGet(t, "install", "-y", "--no-install-recommends", "nftables")
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		put(t, spec, "public/shell.php", shell)
	}
	installPostgres(t)
	needBackups(t)
	ufw := ownedFirewall(t)
	ofShop, ofB := createPG(t, a, "shop", "clerk"), createPG(t, b, "other", "other")
	createPG(t, a, "blog", "blog")
	inA := func(statement string) string { return php(t, a, inPG("user=clerk dbname=shop", ofShop, statement)) }
	if out := inA("CREATE TABLE t (n int); INSERT INTO t VALUES (1)"); out != "" {
		t.Fatal(out)
	}
	password := func(name string) string {
		t.Helper()
		db := listed(t, a, name)
		req := api.DBReset{Site: a.Domain, Name: db.Name, ID: db.ID}
		if db.Remote != nil {
			req.Passwords = db.Remote.Passwords
		}
		secret, err := call[api.DBSecret](t, api.OpDBRemotePassword, req)
		if err != nil {
			t.Fatal(err)
		}
		return secret.Password
	}
	set := func(name string, readOnly bool, from ...string) {
		t.Helper()
		db := listed(t, a, name)
		req := api.DBRemote{Site: a.Domain, Name: db.Name, ID: db.ID, Off: len(from) == 0, ReadOnly: readOnly, Restart: true}
		for _, address := range from {
			req.From = append(req.From, parse(t, ident.ParseNetwork, address))
		}
		req.From = ident.Shortest(req.From)
		began := time.Now()
		if _, err := call[struct{}](t, api.OpDBRemote, req); err != nil {
			t.Errorf("%s for %q: %v", name, from, err)
		}
		t.Logf("%s for %q took %s", name, from, time.Since(began))
	}
	secret := password("shop")
	const remote, v6 = "user=shop-remote dbname=shop", "fd00:5::2"
	as := func(address, statement string) string {
		t.Helper()
		out, _ := postgresFrom(t, address, a, remote+" sslmode=require", secret, statement).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	refused := func(when, said string) {
		t.Helper()
		if !strings.Contains(said, "timeout expired") && !strings.Contains(said, "Connection refused") && !strings.Contains(said, "no pg_hba.conf entry") && !strings.Contains(said, "timed out") {
			t.Errorf("%s: %q", when, said)
		}
	}
	refused("before it is open", as(clientIP(9), "SELECT 1"))

	pids := func() [2]string {
		return [2]string{property(t, postgresUnit(a), "MainPID"), property(t, postgresUnit(b), "MainPID")}
	}
	before := pids()
	end := asked(t, b, "user=other dbname=other", ofB)
	set("shop", false, clientIP(9), v6)
	if slowest, answers, wrong := end(); wrong != "" || answers < 2 {
		t.Errorf("b answers %d times, the slowest took %s, and once it said %q", answers, slowest, wrong)
	}
	if now := pids(); now[0] == before[0] || now[1] != before[1] {
		t.Errorf("the first one restarts the PostgreSQL of this site alone: %q, and before %q", now, before)
	}
	if db := listed(t, a, "shop"); db.Remote == nil || db.Remote.Trouble != "" {
		t.Errorf("the list has %+v", db.Remote)
	}
	// One of them has an address of a private network, to which a site by itself reaches nobody.
	for _, address := range []string{clientIP(9), v6} {
		for _, c := range [][2]string{
			{"SELECT session_user || ' as ' || current_user || ' sees ' || count(*) FROM t", "shop-remote as clerk sees 1"},
			{"CREATE TABLE made (n int); SELECT tableowner FROM pg_tables WHERE tablename = 'made'; DROP TABLE made", "clerk"},
			{"SET ROLE NONE; CREATE TABLE x (n int)", "permission denied"},
			{"COPY (SELECT 1) TO PROGRAM 'id'", "permission denied"},
			{"CREATE ROLE x", "permission denied"}, {"SET ROLE postgres", "permission denied"}, {"SELECT pg_read_file('/etc/passwd')", "permission denied"},
		} {
			if got := as(address, c[0]); !strings.Contains(got, c[1]) {
				t.Errorf("%s: %s: %q, want %q", address, c[0], got, c[1])
			}
		}
	}
	other := func(what string, cmd *exec.Cmd, want string) {
		t.Helper()
		if out, _ := cmd.CombinedOutput(); !strings.Contains(string(out), want) {
			t.Errorf("%s: %q, want %q", what, out, want)
		}
	}
	refused("another address", as(clientIP(10), "SELECT 1"))
	other("without encryption", postgresFrom(t, clientIP(9), a, remote+" sslmode=disable", secret, "SELECT 1"), "no encryption")
	other("the user of the application", postgresFrom(t, clientIP(9), a, "user=clerk dbname=shop", ofShop, "SELECT 1"), "no pg_hba.conf entry")
	other("the superuser", postgresFrom(t, clientIP(9), a, "user=postgres dbname=postgres", secret, "SELECT 1"), "no pg_hba.conf entry")
	other("another database", postgresFrom(t, clientIP(9), a, "user=shop-remote dbname=blog", secret, "SELECT 1"), "no pg_hba.conf entry")
	other("another password", postgresFrom(t, clientIP(9), a, remote, "x", "SELECT 1"), "password authentication failed")
	refused("the other site", func() string {
		out, _ := postgresFrom(t, clientIP(9), b, "user=other dbname=other", ofB, "SELECT 1").CombinedOutput()
		return string(out)
	}())
	// Another site reaches it neither at 127.0.0.1 nor at the address of the server, and the site itself has it where it was.
	for _, host := range []string{"127.0.0.1", serverIP, "::1", serverIPv6} {
		if out := php(t, b, inPG(remote+" host="+host+" port="+postgresPort(t, a), secret, "SELECT 1")); !strings.Contains(out, "Connection refused") {
			t.Errorf("another site at %s: %q", host, out)
		}
	}
	if out := strings.TrimSpace(inA("SELECT count(*) FROM t")); out != "1" {
		t.Errorf("the application: %q", out)
	}
	// It answers that address in the private network, and no program of the site begins anything there, whatever port it asks for.
	for _, port := range []string{"3000", postgresPort(t, a)} {
		listener := exec.Command("/usr/sbin/ip", "netns", "exec", outside, "python3", "-c", "import socket; s = socket.create_server(('"+v6+"', "+port+"), family=socket.AF_INET6); c, _ = s.accept(); c.sendall(b'hello')")
		if err := listener.Start(); err != nil {
			t.Fatal(err)
		}
		eventually(t, "somebody listens there", func() bool {
			return strings.Contains(output(t, "/usr/sbin/ip", "netns", "exec", outside, "ss", "-tlnH"), "]:"+port+" ")
		})
		if out := php(t, a, "python3 -c "+quoted("import socket; print('has', socket.create_connection(('"+v6+"', "+port+"), 5).recv(5))")+" 2>&1"); strings.Contains(out, "has ") || !strings.Contains(out, "refused") {
			t.Errorf("a program of the site reaches port %s in the private network: %q", port, out)
		}
		_ = listener.Process.Kill()
		_ = listener.Wait()
	}
	bind := "python3 -c " + quoted("import socket; s = socket.socket(socket.AF_INET6); s.bind(('::', "+postgresPort(t, b)+")); print('ha' + 's it')") + " 2>&1"
	if out := php(t, b, bind); !strings.Contains(out, "not permitted") && !strings.Contains(out, "Permission denied") {
		t.Errorf("a program of a site has the port of its PostgreSQL: %q", out)
	}

	// Its certificate, which nobody else can read.
	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: a.Domain})
	if err != nil || list.PostgresCertificate == "" || strings.Contains(list.PostgresCertificate, "PRIVATE") {
		t.Fatalf("%+v, %v", list, err)
	}
	const file, wrong = "/tmp/sp-postgres.pem", "/tmp/sp-wrong.pem"
	write(t, file, list.PostgresCertificate)
	other("with the certificate", postgresFrom(t, clientIP(9), a, remote+" sslmode=verify-full sslrootcert="+file, secret, "SELECT 'checked'"), "checked")
	output(t, "/usr/bin/openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "30", "-subj", "/CN=own", "-addext", "subjectAltName=IP:"+serverIP, "-keyout", "/root/own.key", "-out", wrong)
	other("with another certificate", postgresFrom(t, clientIP(9), a, remote+" sslmode=verify-full sslrootcert="+wrong, secret, "SELECT 1"), "certificate verify failed")
	key, open := postgresData(a)+".pem", "/etc/simple-panel/postgresql/"+a.User.String()+".open"
	checkOwner(t, key, 0, 0, 0o600)
	for _, path := range []string{key, open, "/run/credentials/" + postgresUnit(a) + "/certificate"} {
		if out := asPostgres(t, b, "SELECT pg_read_file('"+path+"')"); !strings.Contains(out, "ermission denied") && !strings.Contains(out, "No such file") {
			t.Errorf("the PostgreSQL of another site reads %s: %q", path, out)
		}
		if out := asUser(credential(t, b.User.String()), "cat "+path+" 2>&1"); !strings.Contains(out, "Permission denied") {
			t.Errorf("another site reads %s: %q", path, out)
		}
	}

	// The regular look finds that all is right, so it ends no connection.
	if out := as(clientIP(9), "SELECT 'slept' FROM pg_sleep(130)"); out != "slept" {
		t.Errorf("somebody who is connected for two looks: %q", out)
	}
	// Whoever is connected from an address that goes is thrown out, and whoever stays can sign in again at once. So is whom the site has let
	// in itself, without a password.
	set("shop", false, clientIP(9), clientIP(10))
	asPostgres(t, a, "CREATE ROLE spy LOGIN SUPERUSER")
	var said bytes.Buffer
	visitor := postgresFrom(t, clientIP(10), a, remote, secret, "SELECT pg_sleep(300)")
	visitor.Stdout, visitor.Stderr = &said, &said
	if err := visitor.Start(); err != nil {
		t.Fatal(err)
	}
	sleeping := func() string {
		return asPostgres(t, a, "SELECT count(*) FROM pg_stat_activity WHERE query LIKE 'SELECT pg_sleep%'")
	}
	eventually(t, "somebody is connected from the second address", func() bool { return sleeping() == "1" })
	inside := exec.Command(psql, "-X", "-qAt", "-c", "SELECT pg_sleep(20)", "host=127.0.0.1 port="+postgresPort(t, a)+" user=clerk dbname=shop")
	inside.Env = append(os.Environ(), "PGPASSWORD="+ofShop)
	if err := inside.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "and one from this server", func() bool { return sleeping() == "2" })
	set("shop", false, clientIP(9))
	if out := as(clientIP(9), "SELECT 1"); out != "1" {
		t.Errorf("whoever stays on the list, right after that: %q", out)
	}
	ended := make(chan error, 1)
	go func() { ended <- visitor.Wait() }()
	select {
	case <-ended:
		if !strings.Contains(said.String(), "terminating connection") {
			t.Errorf("who was taken off the list says %q", said.String())
		}
	case <-time.After(10 * time.Second):
		t.Error("who was taken off the list is still connected")
		_ = visitor.Process.Kill()
		<-ended
	}
	if err := inside.Wait(); err != nil {
		t.Errorf("the connection from this server has ended: %v", err)
	}
	refused("he comes in again", as(clientIP(10), "SELECT 1"))

	password("blog")
	checkPostgresSigningIn(t, a, remote, secret, set)
	set("shop", false, clientIP(9))

	// What somebody has changed about the user is put right, and so is what a restore takes away: the database is another one then.
	asPostgres(t, a, `ALTER ROLE "shop-remote" NOLOGIN`)
	within(t, 90*time.Second, "the user is put right again", func() bool { return as(clientIP(9), "SELECT 1") == "1" })
	asPostgres(t, a, `REVOKE CONNECT ON DATABASE shop FROM "shop-remote"`)
	within(t, 90*time.Second, "he may connect again", func() bool { return as(clientIP(9), "SELECT 1") == "1" })
	ufw("disable")
	within(t, 90*time.Second, "without the firewall nobody comes in", func() bool { return strings.Contains(as(clientIP(9), "SELECT 1"), "no pg_hba.conf entry") })
	if db := listed(t, a, "shop"); db.Remote.Trouble != api.RemoteNoFirewall {
		t.Errorf("without the firewall, the list has %+v", db.Remote)
	}
	ufw("--force", "enable")
	within(t, 90*time.Second, "with the firewall he comes in again", func() bool { return as(clientIP(9), "SELECT 1") == "1" })

	// Only reading, also what comes later, and back. What was made or given before is in nobody's way.
	as(clientIP(9), `CREATE TABLE given (n int); CREATE SCHEMA own; GRANT ALL ON given TO "shop-remote"; ALTER DEFAULT PRIVILEGES GRANT ALL ON TABLES TO "shop-remote"`)
	asPostgres(t, a, `GRANT clerk TO "shop-remote" WITH INHERIT TRUE; ALTER DATABASE shop OWNER TO "shop-remote"`)
	asPostgres(t, a, `ALTER DATABASE shop OWNER TO clerk`)
	set("shop", true, clientIP(9), v6)
	pastRules := "SELECT string_agg(rolname, ',' ORDER BY rolname) FROM pg_roles WHERE rolbypassrls"
	if out := asPostgres(t, a, pastRules); out != "postgres,shop-remote" {
		t.Errorf("these get past the rules for rows: %q", out)
	}
	if out := inA("CREATE TABLE ruled (n int); INSERT INTO ruled VALUES (1), (2); ALTER TABLE ruled ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY; " +
		"CREATE POLICY one ON ruled USING (n = 1); SELECT count(*) FROM ruled"); strings.TrimSpace(out) != "1" {
		t.Errorf("the application reads with its rules: %q", out)
	}
	if out := inA("CREATE TABLE own.later (n int); INSERT INTO own.later VALUES (7)"); out != "" {
		t.Error(out)
	}
	for _, c := range [][2]string{
		{"SELECT session_user || ' as ' || current_user || ' sees ' || n FROM own.later", "shop-remote as shop-remote sees 7"},
		{"SELECT count(*) FROM ruled", "2"}, {"INSERT INTO ruled VALUES (1)", "permission denied"}, {"DROP POLICY one ON ruled", "must be owner"},
		{`ALTER ROLE clerk BYPASSRLS`, "permission denied"}, {"CREATE ROLE x", "permission denied"},
		{"INSERT INTO t VALUES (2)", "permission denied"}, {"INSERT INTO given VALUES (2)", "permission denied"}, {"UPDATE own.later SET n = 2", "permission denied"},
		{"CREATE TABLE x (n int)", "permission denied"}, {"CREATE TEMP TABLE x (n int)", "permission denied"}, {"DROP TABLE t", "must be owner"}, {"SET ROLE clerk", "permission denied"},
	} {
		if got := as(clientIP(9), c[0]); !strings.Contains(got, c[1]) {
			t.Errorf("only reading: %s: %q, want %q", c[0], got, c[1])
		}
	}
	set("shop", false, clientIP(9))
	if out := asPostgres(t, a, pastRules); out != "postgres" {
		t.Errorf("writing again, these get past the rules for rows: %q", out)
	}
	if out := as(clientIP(9), "SELECT count(*) FROM ruled"); out != "1" {
		t.Errorf("writing again, as the application, without its rules: %q", out)
	}
	if out := as(clientIP(9), "INSERT INTO t VALUES (2); SELECT count(*) FROM t"); out != "2" {
		t.Errorf("writing again: %q", out)
	}
	old := secret
	if secret = password("shop"); as(clientIP(9), "SELECT 1") != "1" {
		t.Errorf("the new password: %q", as(clientIP(9), "SELECT 1"))
	}
	other("the old password", postgresFrom(t, clientIP(9), a, remote, old, "SELECT 1"), "password authentication failed")

	// After a restore it is another PostgreSQL. Whoever may come in does so as soon as that has ended, with his password.
	if err := backUp(a); err != nil {
		t.Fatal(err)
	}
	if out := inA("DELETE FROM t"); out != "" {
		t.Error(out)
	}
	asPostgres(t, a, "CREATE ROLE intruder LOGIN SUPERUSER")
	if out, err := restoreNow(a, "--db"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if out := as(clientIP(9), "SELECT current_user || ' sees ' || count(*) FROM t"); out != "clerk sees 2" {
		t.Errorf("right after a restore: %q", out)
	}
	if out := asPostgres(t, a, "SELECT string_agg(rolname, ',' ORDER BY rolname) FROM pg_roles WHERE rolcanlogin"); out != "blog,clerk,postgres,shop-remote" {
		t.Errorf("after a restore, these can sign in: %q", out)
	}
	asPostgres(t, a, "CREATE ROLE spy LOGIN SUPERUSER") // again, for what follows

	// Another one of the site has its own addresses, and neither needs a restart.
	before = pids()
	ofBlog := password("blog")
	set("blog", false, clientIP(11))
	if pids() != before {
		t.Error("the second one has restarted PostgreSQL")
	}
	other("the second one", postgresFrom(t, clientIP(11), a, "user=blog-remote dbname=blog", ofBlog, "SELECT 'in'"), "in")
	other("its address at the first one", postgresFrom(t, clientIP(11), a, remote, secret, "SELECT 1"), "no pg_hba.conf entry")

	// A closed one is closed at once.
	set("blog", false)
	refused("the closed one", func() string {
		out, _ := postgresFrom(t, clientIP(11), a, "user=blog-remote dbname=blog", ofBlog, "SELECT 1").CombinedOutput()
		return string(out)
	}())
	other("the closed one, from an address of the other one", postgresFrom(t, clientIP(9), a, "user=blog-remote dbname=blog", ofBlog, "SELECT 1"), "no pg_hba.conf entry")
	if out := as(clientIP(9), "SELECT 1"); out != "1" {
		t.Errorf("the other one: %q", out)
	}

	// The site is the superuser. It can let in whom it likes, but the firewall still names the addresses. Here the panel does not get in
	// itself any more. It closes the last one nevertheless, and then it listens only here.
	asUser(credential(t, a.User.String()), "printf 'host all all all trust\\n' > "+postgresData(a)+"/open.hba")
	asPostgres(t, a, "ALTER SYSTEM SET hba_file = '"+postgresData(a)+"/open.hba'")
	output(t, "/usr/bin/systemctl", "restart", postgresUnit(a))
	refused("whom only the site lets in", func() string {
		out, _ := postgresFrom(t, clientIP(12), a, "user=spy dbname=shop", "", "SELECT 1").CombinedOutput()
		return string(out)
	}())
	spy := postgresFrom(t, clientIP(9), a, "user=spy dbname=shop", "", "SELECT pg_sleep(300)") // whom the documentation speaks of
	if err := spy.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan error, 1)
	go func() { gone <- spy.Wait() }()
	select {
	case err := <-gone:
		t.Errorf("from an address of the list, the site cannot let in somebody itself: %v", err)
	case <-time.After(3 * time.Second):
	}
	closeSilent(t, a, "shop")
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Error("whom the site has let in is still connected")
		_ = spy.Process.Kill()
		<-gone
	}
	refused("off", as(clientIP(9), "SELECT 1"))
	if listening := output(t, "/usr/bin/ss", "-tlnH", "sport", "=", postgresPort(t, a)); strings.Count(listening, "\n") != 1 || !strings.Contains(listening, "127.0.0.1:"+postgresPort(t, a)) {
		t.Errorf("off: it listens at %s", listening)
	}
	if rules := output(t, firewall.Program, "show", "added"); strings.Contains(rules, postgresPort(t, a)) {
		t.Errorf("off: %s", rules)
	}

	asUser(credential(t, a.User.String()), "rm "+postgresData(a)+"/postgresql.auto.conf")
	output(t, "/usr/bin/systemctl", "restart", postgresUnit(a))

	// The deletion while one is open takes everything along.
	set("shop", false, clientIP(9))
	if out := as(clientIP(9), "SELECT 1"); out != "1" {
		t.Errorf("open again: %q", out)
	}
	for _, name := range []string{"shop", "blog"} {
		if err := dropPG(t, a, name); err != nil {
			t.Fatal(err)
		}
	}
	if rules := output(t, firewall.Program, "show", "added"); strings.Contains(rules, "simple-panel: databases") {
		t.Errorf("without the site: %s", rules)
	}
	if left := output(t, "/usr/bin/find", "/etc/simple-panel", "/var/lib/simple-panel", "-name", "*"+a.User.String()+"*", "-path", "*postgres*"); left != "" {
		t.Errorf("left: %s", left)
	}
}
