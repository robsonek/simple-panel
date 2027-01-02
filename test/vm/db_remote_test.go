//go:build vm

package vm

import (
	"bytes"
	"encoding/pem"
	"html"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const mariadbUnit = "mariadb.service"

// ownedFirewall is ufw as the setup leaves it: on, and with what is wanted in the file of the panel.
func ownedFirewall(t *testing.T) (ufw func(args ...string)) {
	t.Helper()
	aptGet(t, "install", "ufw")
	write(t, firewall.Path, "{}")
	ufw = func(args ...string) { t.Helper(); output(t, firewall.Program, args...) }
	ufw("allow", "22/tcp")
	ufw("--force", "enable")
	return ufw
}

// fromAddress runs statements as somebody at an address outside.
func fromAddress(t *testing.T, address, user, password, statements string, options ...string) string {
	t.Helper()
	out, _ := clientFrom(t, address, user, password, statements, options...).CombinedOutput()
	return strings.TrimSpace(string(out))
}

// clientFrom is the program for that. It has to be connected before there is another one for the same kind of address.
func clientFrom(t *testing.T, address, user, password, statements string, options ...string) *exec.Cmd {
	t.Helper()
	server := serverIP
	route := []string{"-n", outside, "route", "replace", serverIP + "/32", "dev", "sp1", "src", address}
	if strings.Contains(address, ":") {
		server = serverIPv6
		route = []string{"-n", outside, "-6", "route", "replace", serverIPv6 + "/128", "dev", "sp1", "src", address}
	}
	output(t, "/usr/sbin/ip", route...)
	args := append([]string{"netns", "exec", outside, "/usr/bin/mariadb", "--no-defaults", "--batch", "--skip-column-names", "--connect-timeout=10", "--host=" + server, "--user=" + user}, options...)
	cmd := exec.Command("/usr/sbin/ip", append(args, "--execute="+statements)...)
	cmd.Env = append(os.Environ(), "MYSQL_PWD="+password)
	return cmd
}

// writeMariaDBConf writes the file of MariaDB as the panel does, for what the record says now.
func writeMariaDBConf(t *testing.T) {
	t.Helper()
	data, err := agent.MariaDBConfig("/")
	if err != nil {
		t.Fatal(err)
	}
	write(t, agent.MariaDBConf, string(data))
}

// squat takes port 3306 at one address of this server without listening there, so nobody sees it, but MariaDB cannot have all addresses.
func squat(t *testing.T) (leave func()) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	address := syscall.SockaddrInet4{Port: 3306}
	copy(address.Addr[:], []byte{127, 0, 0, 33}) // nobody was ever connected there, or the kernel could still know that
	if err := syscall.Bind(fd, &address); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := syscall.Close(fd); err != nil {
			t.Error(err)
		}
	}
}

// What only a real MariaDB, systemd and ufw show: how the account looks in MariaDB, what it can do, and that MariaDB runs whatever is
// at its port.
func TestDatabaseFromOtherAddresses(t *testing.T) {
	webServer(t)
	outsideNetwork(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	secrets := map[string]string{}
	for name, spec := range map[string]api.SiteSpec{"a_b": a, "axb": b} { // _ in a GRANT would let the first one into the second
		db := parse(t, ident.ParseDBName, name)
		secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: db, User: db})
		if err != nil {
			t.Fatal(err)
		}
		secrets[name] = secret.Password
	}
	sql(t, "CREATE TABLE a_b.t (n INT); INSERT INTO a_b.t VALUES (1); CREATE TABLE axb.t (n INT)")
	name := parse(t, ident.ParseDBName, "a_b")
	of := api.DBReset{Site: a.Domain, Name: name, ID: idOf(t, a, "a_b")}
	ufw := ownedFirewall(t)
	writeMariaDBConf(t)
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)

	set := func(change func(*api.DBRemote)) error {
		t.Helper()
		req := api.DBRemote{Site: a.Domain, Name: name, ID: of.ID, From: []netip.Prefix{parse(t, ident.ParseNetwork, clientIP(9))}, Restart: true}
		change(&req)
		_, err := call[struct{}](t, api.OpDBRemote, req)
		return err
	}
	on, off := func(*api.DBRemote) {}, func(r *api.DBRemote) { r.Off, r.From = true, nil }
	password := func() string {
		t.Helper()
		secret, err := call[api.DBSecret](t, api.OpDBRemotePassword, of)
		if err != nil {
			t.Fatal(err)
		}
		of.Passwords++
		return secret.Password
	}
	const user = "a_b-remote"
	secret := password()
	in := func(statements string, options ...string) string {
		return fromAddress(t, clientIP(9), user, secret, statements, options...)
	}
	pid := func() string { return property(t, mariadbUnit, "MainPID") }
	if out := in("SELECT 1"); !strings.Contains(out, "Can't connect") {
		t.Errorf("before it is open: %q", out)
	}

	// MariaDB cannot have the port at one address. It runs as before, however often.
	leave := squat(t)
	for range 4 {
		if err := set(on); err == nil || !strings.Contains(err.Error(), "MariaDB runs as before") {
			t.Errorf("another program at the port: %v", err)
		}
		if sql(t, "SELECT 1") != "1" || in("SELECT 1") == "1" {
			t.Error("MariaDB does not run as before")
		}
	}
	leave()

	sql(t, "CREATE USER `admin`@`%` IDENTIFIED BY 'x'")
	if err := set(on); err != nil {
		t.Fatal(err)
	}
	list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: a.Domain})
	if err != nil || list.Databases[0].Remote == nil || list.Databases[0].Remote.Trouble != "" {
		t.Errorf("the list: %+v, %v", list, err)
	}
	if outside, err := call[api.DBOutside](t, api.OpDBOutside, api.DBOutsideOf{Site: a.Domain}); err != nil || len(outside.Others) != 1 || outside.Others[0] != "admin@%" {
		t.Errorf("accounts of others: %+v, %v", outside, err)
	}
	for statement, want := range map[string]string{
		"SELECT COUNT(*) FROM a_b.t": "1", "SELECT * FROM axb.t": "denied", "SELECT User FROM mysql.global_priv": "denied", "CREATE DATABASE more": "denied",
		"GRANT SELECT ON a_b.* TO axb@localhost": "denied", "CREATE VIEW a_b.v AS SELECT n FROM a_b.t": "",
	} {
		if out := in(statement); out != want && (want != "denied" || !strings.Contains(out, want)) {
			t.Errorf("%s: %q, want %q", statement, out, want)
		}
	}
	// As the documentation says, this client checks the server by the password, although MariaDB has made its certificate itself.
	if out := in("SELECT 1", "--ssl-verify-server-cert"); out != "1" {
		t.Errorf("with a check of the certificate: %q", out)
	}
	if out := in("SELECT 1", "--skip-ssl"); !strings.Contains(out, "Access denied") {
		t.Errorf("without encryption: %q", out)
	}
	if out := fromAddress(t, clientIP(9), "a_b", secrets["a_b"], "SELECT 1"); !strings.Contains(out, "Access denied") {
		t.Errorf("the user of the application from outside: %q", out)
	}

	// The regular look finds that all is right, so it ends no connection.
	if out := in("SELECT SLEEP(130)"); out != "0" {
		t.Errorf("somebody who is connected for two looks: %q", out)
	}
	// ufw leaves open connections alone. Whoever is connected from an address that goes is thrown out nevertheless, and whoever stays on the
	// list can sign in again at once.
	if err := set(func(r *api.DBRemote) { r.From = append(r.From, parse(t, ident.ParseNetwork, clientIP(10))) }); err != nil {
		t.Fatal(err)
	}
	sleeping := func() string {
		return sql(t, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE 'SELECT SLEEP%'")
	}
	type visitor struct {
		name  string
		cmd   *exec.Cmd
		said  bytes.Buffer
		ended chan struct{}
	}
	var visitors []*visitor
	for _, account := range [][2]string{{user, secret}, {"admin", "x"}} { // the second one is of the owner, and the panel does not know its password
		v := &visitor{name: account[0], cmd: clientFrom(t, clientIP(10), account[0], account[1], "SELECT SLEEP(300)"), ended: make(chan struct{})}
		v.cmd.Stdout, v.cmd.Stderr = &v.said, &v.said
		if err := v.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			defer close(v.ended)
			_ = v.cmd.Wait() // what it has said is looked at below
		}()
		visitors = append(visitors, v)
	}
	// MariaDB looks for the name of each address first, and there is no name server that answers.
	within(t, 30*time.Second, "two are connected from the second address", func() bool { return sleeping() == "2" })
	inside := exec.Command("/usr/bin/mariadb", "--no-defaults", "--host=127.0.0.1", "--user=a_b", "--execute=SELECT SLEEP(20)") // as a site does
	inside.Env = append(os.Environ(), "MYSQL_PWD="+secrets["a_b"])
	if err := inside.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "and one from this server", func() bool { return sleeping() == "3" })
	if in("SELECT 1") != "1" || sleeping() != "3" {
		t.Error("the connections of the second address do not stay beside another one")
	}
	if err := set(on); err != nil {
		t.Fatal(err)
	}
	if out := in("SELECT 1"); out != "1" {
		t.Errorf("whoever stays on the list, right after that: %q", out)
	}
	for _, v := range visitors {
		select {
		case <-v.ended:
			if !strings.Contains(v.said.String(), "ERROR") {
				t.Errorf("%s, who was taken off the list, says %q", v.name, v.said.String())
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s, who was taken off the list, is still connected", v.name)
			_ = v.cmd.Process.Kill() // which can have ended by now
			<-v.ended
		}
	}
	if err := inside.Wait(); err != nil {
		t.Errorf("the connection from this server has ended: %v", err)
	}
	if out := fromAddress(t, clientIP(10), user, secret, "SELECT 1"); !strings.Contains(out, "Can't connect") {
		t.Errorf("he comes in again: %q", out)
	}
	sql(t, "ALTER USER `"+user+"`@`%` ACCOUNT LOCK; REVOKE ALL PRIVILEGES ON `a\\_b`.* FROM `"+user+"`@`%`; GRANT SELECT ON axb.t TO `"+user+"`@`%`")
	within(t, 90*time.Second, "the account is put right again", func() bool { return in("SELECT COUNT(*) FROM a_b.t") == "1" })
	if out := in("SELECT * FROM axb.t"); !strings.Contains(out, "denied") {
		t.Errorf("a right for another database that somebody has given it: %q", out)
	}
	ufw("disable")
	within(t, 90*time.Second, "without the firewall nobody comes in", func() bool { return strings.Contains(in("SELECT 1"), "locked") })
	ufw("--force", "enable")
	within(t, 90*time.Second, "with the firewall he comes in again", func() bool { return in("SELECT 1") == "1" })

	// Only reading, once nothing needs the other rights.
	reads := func(r *api.DBRemote) { r.ReadOnly = true }
	if err := set(reads); err == nil || !strings.Contains(err.Error(), "view v") {
		t.Errorf("a view needs the rights: %v", err)
	}
	client(t, a, "socket", "a_b", secrets["a_b"], "USE a_b; CREATE OR REPLACE VIEW v AS SELECT n FROM t;")
	if err := set(reads); err != nil {
		t.Fatal(err)
	}
	if read, write := in("SELECT COUNT(*) FROM a_b.v"), in("INSERT INTO a_b.t VALUES (2)"); read != "1" || !strings.Contains(write, "denied") {
		t.Errorf("only reading: %q, %q", read, write)
	}
	if err := set(on); err != nil {
		t.Fatal(err)
	}
	old := secret
	if secret = password(); in("SELECT 1") != "1" || !strings.Contains(fromAddress(t, clientIP(9), user, old, "SELECT 1"), "denied") {
		t.Error("the old password counts, or the new one does not")
	}

	// MariaDB was down for a moment, and another program had its port. Once somebody starts it again, all is as before.
	output(t, "/usr/bin/systemctl", "stop", mariadbUnit)
	leave = squat(t)
	if out, err := exec.Command("/usr/bin/systemctl", "start", mariadbUnit).CombinedOutput(); err == nil {
		t.Fatalf("MariaDB starts beside another program: %s", out)
	}
	leave()
	output(t, "/usr/bin/systemctl", "start", mariadbUnit)
	if out := client(t, b, "socket", "axb", secrets["axb"], "SELECT COUNT(*) FROM axb.t;"); strings.TrimSpace(out) != "0" || in("SELECT 1") != "1" {
		t.Errorf("another site: %q, from outside: %q", out, in("SELECT 1"))
	}

	// Off, without a restart. After the next start MariaDB listens only here.
	before := pid()
	if err := set(off); err != nil || pid() != before {
		t.Errorf("off: %v", err)
	}
	if out := in("SELECT 1"); !strings.Contains(out, "Can't connect") {
		t.Errorf("off: %q", out)
	}
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	if out := in("SELECT 1"); !strings.Contains(out, "Can't connect") {
		t.Errorf("after the next start: %q", out)
	}
	if _, err := call[struct{}](t, api.OpDBDrop, api.DBDrop{Site: a.Domain, Name: name, ID: of.ID}); err != nil {
		t.Fatal(err)
	}
	if left := sql(t, "SELECT User FROM mysql.global_priv WHERE User LIKE 'a\\_b%'; SELECT User FROM mysql.db WHERE User LIKE 'a\\_b%'"); left != "" {
		t.Errorf("left after the deletion: %q", left)
	}
}

// The whole way through the page, for one address: MariaDB, the firewall and the account do what the row says.
func TestDirectAccessOnThePage(t *testing.T) {
	needWebBase(t)
	stopDailyApt(t)
	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err != nil {
		t.Fatal(err)
	}
	outsideNetwork(t)
	ufw := ownedFirewall(t)
	ufw("limit", "2222/tcp")
	ufw("deny", "8099/tcp")
	writeMariaDBConf(t)
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	b := signedInPanel(t)
	job(t, b, b.post(t, "/sites", url.Values{"domain": {"a.test"}, "kind": {"static"}, "public_dir": {"public"}}), "Succeeded")
	tab := siteOnPage(t, b, "a.test") + "/databases"
	b.newDatabase(t, tab, "mariadb", "shop")
	sql(t, "CREATE TABLE shop.t (n INT); INSERT INTO shop.t VALUES (1)")

	const direct = "/direct"
	form := func(action, addresses, rights string) answer {
		t.Helper()
		page := b.get(t, tab)
		m := regexp.MustCompile(`(?s)action="[^"]*/databases/direct(?:/change)?">.*?name="id" value="([^"]+)">\s*<input type="hidden" name="passwords" value="(\d+)">`).FindStringSubmatch(page.body)
		if m == nil {
			t.Fatalf("no form for direct access: %s", page.body)
		}
		return b.post(t, tab+direct+action, url.Values{"version": {versionOn(t, page)}, "name": {"shop"}, "id": {m[1]}, "passwords": {m[2]}, "addresses": {addresses}, "rights": {rights}})
	}
	row := func(want string) bool {
		text := strings.Join(strings.Fields(html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(b.get(t, tab).body, " "))), " ")
		_, card, _ := strings.Cut(text, "your computer or another server.")
		return strings.HasPrefix(card, " shop "+want)
	}
	if !row("Off Turn on") {
		t.Error("it does not begin with off")
	}
	password := passwordOn(t, b.confirm(t, tab+direct, form("", clientIP(9), "write"), "MariaDB is restarted for this."))
	as := func(address, statements string) string {
		return fromAddress(t, address, "shop-remote", password, statements)
	}
	within(t, 2*time.Minute, "it is on", func() bool { return row("On Only " + clientIP(9) + " Change") })
	if out := as(clientIP(9), "INSERT INTO shop.t VALUES (2); SELECT COUNT(*) FROM shop.t"); out != "2" {
		t.Errorf("from the address: %q", out)
	}
	if out := as(clientIP(8), "SELECT 1"); !strings.Contains(out, "Can't connect") {
		t.Errorf("from another address: %q", out)
	}

	job(t, b, form("/change", clientIP(9), "read"), "Succeeded")
	if read, write := as(clientIP(9), "SELECT COUNT(*) FROM shop.t"), as(clientIP(9), "INSERT INTO shop.t VALUES (3)"); read != "2" || !strings.Contains(write, "denied") {
		t.Errorf("only reading: %q, %q", read, write)
	}
	job(t, b, b.confirm(t, tab+direct+"/change", form("/change", clientIP(8), "read"), "This takes "+clientIP(9)+" off the list for the database shop, but does not change the password."), "Succeeded")
	if former, now := as(clientIP(9), "SELECT 1"), as(clientIP(8), "SELECT 1"); !strings.Contains(former, "Can't connect") || now != "1" {
		t.Errorf("another address instead: %q, %q", former, now)
	}

	ufw("disable")
	within(t, 90*time.Second, "without the firewall nobody comes in", func() bool { return strings.Contains(as(clientIP(8), "SELECT 1"), "locked") })
	if !row("Closed Only " + clientIP(8) + " , only reading The firewall is off or lets everybody in.") {
		t.Errorf("the row does not say so: %s", b.get(t, tab).body)
	}
	const warning = "Direct access is on, but nobody gets in"
	within(t, 3*time.Minute, "the dashboard says so", func() bool { return strings.Contains(b.get(t, "/").body, warning) })
	ufw("--force", "enable")
	within(t, 90*time.Second, "with the firewall he comes in again", func() bool { return as(clientIP(8), "SELECT 1") == "1" })
	within(t, 90*time.Second, "the dashboard says it no more", func() bool { return !strings.Contains(b.get(t, "/").body, warning) })

	job(t, b, form("/off", "", ""), "Succeeded")
	if out := as(clientIP(8), "SELECT 1"); !strings.Contains(out, "Can't connect") || !row("Off Turn on") {
		t.Errorf("off: %q", out)
	}
	if rules := output(t, firewall.Program, "show", "added"); !strings.Contains(rules, "ufw limit 2222/tcp") || !strings.Contains(rules, "ufw deny 8099/tcp") || strings.Contains(rules, "3306") {
		t.Errorf("rules by hand: %s", rules)
	}
	// On again, with the password from before.
	job(t, b, b.confirm(t, tab+direct, form("", clientIP(9), "write"), "The password stays the same as before."), "Succeeded")
	if out := as(clientIP(9), "SELECT 1"); out != "1" {
		t.Errorf("on again: %q", out)
	}
}

// A program that knows only the certificate of the tab goes on after each restart. On a server with version 0.8.0, on which MariaDB runs
// without it, nothing is interrupted, and neither is it when there is a new one.
func TestTheCertificateOfDirectAccess(t *testing.T) {
	const file = "/etc/mysql/mariadb.conf.d/91-simple-panel-certificate.cnf"
	running := webServer(t)
	outsideNetwork(t)
	a := phpSpec(t, "a.test", "8.4")
	mustApply(t, a)
	name := parse(t, ident.ParseDBName, "shop")
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: a.Domain, Name: name, User: name})
	if err != nil {
		t.Fatal(err)
	}
	ofSite := secret.Password
	ownedFirewall(t)
	writeMariaDBConf(t)
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	id := idOf(t, a, "shop")
	if secret, err = call[api.DBSecret](t, api.OpDBRemotePassword, api.DBReset{Site: a.Domain, Name: name, ID: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := call[struct{}](t, api.OpDBRemote, api.DBRemote{Site: a.Domain, Name: name, ID: id, From: []netip.Prefix{parse(t, ident.ParseNetwork, clientIP(9))}, Restart: true}); err != nil {
		t.Fatal(err)
	}

	// certificate has the one of the tab in a file.
	certificate := func(path string) string {
		t.Helper()
		list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: a.Domain})
		if err != nil || list.Silent || strings.Contains(list.Certificate, "PRIVATE") {
			t.Fatalf("%+v, %v", list, err)
		}
		write(t, path, list.Certificate)
		return list.Certificate
	}
	in := func(statements string, options ...string) string {
		return fromAddress(t, clientIP(9), "shop-remote", secret.Password, statements, options...)
	}
	checked := func(path string) string { return in("SELECT 1", "--ssl-ca="+path, "--ssl-verify-server-cert") }
	const first, second, third = "/tmp/sp-first.pem", "/tmp/sp-second.pem", "/tmp/sp-third.pem"
	one := certificate(first)
	if out := checked(first); one == "" || out != "1" {
		t.Fatalf("with the certificate %q: %q", one, out)
	}
	mysql := credential(t, "mysql")
	checkOwner(t, file, 0, mysql.Gid, 0o640)
	if out := asSite(t, a, "cat "+file); !strings.Contains(out, "Permission denied") {
		t.Errorf("a site reads the key: %q", out)
	}
	if out := client(t, a, "socket", "shop", ofSite, "SELECT LOAD_FILE('"+file+"') IS NULL;"); strings.TrimSpace(out) != "1" {
		t.Errorf("a site has MariaDB read the key: %q", out)
	}
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	if out := checked(first); out != "1" || certificate(first) != one {
		t.Errorf("after a restart: %q", out)
	}

	// Each client reads the directory of the file as well. None says a word about it, and nobody but root gets the key out of it.
	block, _ := pem.Decode(regexp.MustCompile(`(?s)-----BEGIN PRIVATE.*`).Find(readOptional(file)))
	if block == nil {
		t.Fatal("there is no key in the file")
	}
	key := strings.Split(string(pem.EncodeToMemory(block)), "\n")[1]
	programs := []string{
		"mariadb -u shop -e 'SELECT 1'", "mariadb -u shop -h 127.0.0.1 -e 'SELECT 1'", "mariadb-dump --single-transaction --routines --events -u shop shop", "mariadb-admin -u shop ping",
		`php8.4 -r '$m = new mysqli("localhost", "shop", getenv("MYSQL_PWD"), "shop"); $p = new PDO("mysql:host=127.0.0.1;dbname=shop", "shop", getenv("MYSQL_PWD")); $m->query("SELECT 1"); $p->query("SELECT 1");'`,
	}
	for name, as := range map[string]syscall.Credential{"a site": siteUser(t, a), "the panel": credential(t, api.PanelUser), "root": {}} {
		for _, program := range programs {
			if said := asUser(as, "export MYSQL_PWD="+ofSite+"\n"+program+" >/dev/null"); said != "" {
				t.Errorf("%s as %s says %q", program, name, said)
			}
		}
		if name != "root" {
			for _, program := range []string{"my_print_defaults mariadbd simple-panel-certificate", "mariadbd --print-defaults", "mariadbd --verbose --help"} {
				if out := asUser(as, program); out == "" || strings.Contains(out, key) {
					t.Errorf("%s as %s shows the key, or nothing at all", program, name)
				}
			}
		}
	}
	// Missing, unreadable or empty, the file does not keep MariaDB from starting.
	for _, broken := range [][]string{{"/usr/bin/rm", file}, {"/usr/bin/chown", "root:root", file}, {"/usr/bin/truncate", "-s", "0", file}} {
		output(t, "/usr/bin/cp", "-a", file, "/root/kept")
		output(t, broken[0], broken[1:]...)
		output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
		if out := in("SELECT 1"); out != "1" || certificate(second) != "" {
			t.Errorf("after %q: %q", broken, out)
		}
		output(t, "/usr/bin/cp", "-a", "/root/kept", file)
	}
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	// A certificate of the owner counts, also if he has written nothing about its key, which is in the same file.
	const own, ownFile = "/etc/mysql/mariadb.conf.d/99-own.cnf", "/etc/mysql/own.pem"
	output(t, "/usr/bin/openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "30", "-subj", "/CN=own", "-addext", "subjectAltName=IP:"+serverIP, "-keyout", "/root/own.key", "-out", "/root/own.crt")
	write(t, ownFile, string(readOptional("/root/own.crt"))+string(readOptional("/root/own.key")))
	output(t, "/usr/bin/chown", "root:mysql", ownFile)
	output(t, "/usr/bin/chmod", "0640", ownFile)
	for _, setting := range []string{"ssl_cert = " + ownFile + "\n", "ssl_cert = " + ownFile + "\nssl_key = " + ownFile + "\n"} {
		write(t, own, "[mariadbd]\n"+setting)
		output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
		if with, without := checked("/root/own.crt"), checked(first); with != "1" || !strings.Contains(without, "certificate") || certificate(second) != "" {
			t.Errorf("with %q of the owner: %q, and with the certificate of the panel: %q", setting, with, without)
		}
	}
	output(t, "/usr/bin/rm", own)
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	if out := checked(first); out != "1" {
		t.Errorf("without that of the owner: %q", out)
	}
	// Lines that MariaDB does not know keep it from starting, as they could in a later version. The restart in the panel sees that before.
	good := string(readOptional(file))
	write(t, file, strings.Replace(good, "[simple-panel-certificate]\n", "", 1)) // which leaves its owner and mode
	checkOwner(t, file, 0, mysql.Gid, 0o640)
	before := property(t, mariadbUnit, "MainPID")
	if _, err := call[struct{}](t, api.OpServiceRestart, api.ServiceRef{Name: api.ServiceMariaDB}); err == nil || !strings.Contains(err.Error(), "it does not take "+file) || property(t, mariadbUnit, "MainPID") != before {
		t.Errorf("a restart with a file that MariaDB refuses: %v", err)
	}
	write(t, file, good)

	// As version 0.8.0 has left it, and with the next version.
	restartAgent := func(setup string) {
		t.Helper()
		write(t, agent.SetupPath, setup) // the agent leaves the files to a setup that has not finished
		if err := running.signal(t, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		running = startAgent(t)
	}
	pid := func() string { return property(t, mariadbUnit, "MainPID") }
	output(t, "/usr/bin/rm", file)
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	before = pid()
	restartAgent(`{"Finished": true}`)
	eventually(t, "the file of this version", exists(file))
	if in("SELECT 1") != "1" || pid() != before || certificate(second) != "" {
		t.Error("before the next start, MariaDB does not go on as it was")
	}
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	two := certificate(second)
	if out := checked(second); out != "1" || two == "" || two == one {
		t.Errorf("after the next start: %q", out)
	}

	// Another one, because the panel has got a domain: whoever is connected stays.
	before = pid()
	visitor := clientFrom(t, clientIP(9), "shop-remote", secret.Password, "SELECT SLEEP(60)")
	var said bytes.Buffer
	visitor.Stdout, visitor.Stderr = &said, &said
	if err := visitor.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "somebody is connected", func() bool {
		return sql(t, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE 'SELECT SLEEP%'") == "1"
	})
	restartAgent(`{"Finished": true, "Domain": "panel.test"}`)
	within(t, 50*time.Second, "MariaDB shows the new one", func() bool { now := certificate(third); return now != "" && now != two })
	if with, without := checked(third), checked(second); with != "1" || !strings.Contains(without, "certificate") {
		t.Errorf("with the new one: %q, and with the one before: %q", with, without)
	}
	verify := exec.Command("/usr/bin/openssl", "s_client", "-connect", "127.0.0.1:3306", "-starttls", "mysql", "-CAfile", third, "-verify_return_error", "-verify_hostname", "panel.test")
	if out, err := verify.CombinedOutput(); err != nil || !strings.Contains(string(out), "Verify return code: 0 (ok)") {
		t.Errorf("the domain of the panel is not in it: %v\n%s", err, out)
	}
	if err := visitor.Wait(); err != nil || strings.TrimSpace(said.String()) != "0" || pid() != before {
		t.Errorf("whoever was connected: %v, %q", err, said.String())
	}
}
