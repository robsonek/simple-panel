//go:build vm

package vm

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const mariadbUnit = "mariadb.service"

// allowing is an agent within this process that may open a database to other addresses and looks after that. The one of the server
// refuses that, so it must not run beside this one.
func allowing(t *testing.T) *rpc.Server {
	a := agent.New(sysrun.Exec{})
	a.LetIntoDatabases()
	go a.KeepRemote(t.Context())
	s := rpc.NewServer(1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.Register(s)
	return s
}

func ask[Resp any](t *testing.T, s *rpc.Server, op string, req any) (resp Resp, err error) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"op": op, "req": req})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := s.Answer(t.Context(), body)
	if err != nil {
		return resp, err
	}
	return resp, json.Unmarshal(answer, &resp)
}

// fromAddress runs statements as somebody at an address outside.
func fromAddress(t *testing.T, address, user, password, statements string, options ...string) string {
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
	out, _ := cmd.CombinedOutput()
	return strings.TrimSpace(string(out))
}

// mariadbAsSetup writes the file of MariaDB as the setup does, for what the record says now.
func mariadbAsSetup(t *testing.T) {
	t.Helper()
	data := agent.MariaDBConfig("/")
	record := func() {
		t.Helper()
		if err := agent.RecordWritten("/", func(uid, gid int) (int, int) { return uid, gid }, agent.MariaDBConf, data); err != nil {
			t.Fatal(err)
		}
	}
	record()
	write(t, agent.MariaDBConf, string(data))
	record()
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
	server := webServer(t)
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
	if _, err := call[api.DBSecret](t, api.OpDBRemotePassword, of); err == nil || !strings.Contains(err.Error(), "cannot open a database to other addresses yet") {
		t.Errorf("the agent of the server: %v", err)
	}
	if err := server.signal(t, syscall.SIGTERM); err != nil {
		t.Errorf("the agent ended with %v", err)
	}
	aptGet(t, "install", "ufw")
	ufw := func(args ...string) { output(t, "/usr/sbin/ufw", args...) }
	ufw("allow", "22/tcp")
	ufw("allow", "from", "198.18.0.0/24", "to", "any", "port", "3306", "proto", "tcp") // the panel does that later
	ufw("--force", "enable")
	mariadbAsSetup(t)
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)

	here := allowing(t)
	set := func(change func(*api.DBRemote)) error {
		t.Helper()
		req := api.DBRemote{Site: a.Domain, Name: name, ID: of.ID, From: []netip.Prefix{parse(t, ident.ParseNetwork, clientIP(9))}, Restart: true}
		change(&req)
		_, err := ask[struct{}](t, here, api.OpDBRemote, req)
		return err
	}
	on, off := func(*api.DBRemote) {}, func(r *api.DBRemote) { r.Off, r.From = true, nil }
	password := func() string {
		t.Helper()
		secret, err := ask[api.DBSecret](t, here, api.OpDBRemotePassword, of)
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
		if err := set(on); err == nil || !strings.Contains(err.Error(), "It runs as before") {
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
	list, err := ask[api.DBList](t, here, api.OpDBList, api.SiteRef{Domain: a.Domain})
	if err != nil || list.Databases[0].Remote == nil || list.Databases[0].Remote.Trouble != "" {
		t.Errorf("the list: %+v, %v", list, err)
	}
	if outside, err := ask[api.DBOutside](t, here, api.OpDBOutside, struct{}{}); err != nil || len(outside.Others) != 1 || outside.Others[0] != "admin@%" {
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

	// MariaDB was down for a moment, and another program has its port now. The sites come first.
	output(t, "/usr/bin/systemctl", "stop", mariadbUnit)
	leave = squat(t)
	if out, err := exec.Command("/usr/bin/systemctl", "start", mariadbUnit).CombinedOutput(); err == nil {
		t.Fatalf("MariaDB starts beside another program: %s", out)
	}
	within(t, 90*time.Second, "MariaDB runs for this server", func() bool {
		return exec.Command("/usr/bin/mariadb", "-e", "SELECT 1").Run() == nil
	})
	leave()
	if out := client(t, b, "socket", "axb", secrets["axb"], "SELECT COUNT(*) FROM axb.t;"); strings.TrimSpace(out) != "0" {
		t.Errorf("another site: %q", out)
	}
	if err := set(on); err != nil || in("SELECT 1") != "1" {
		t.Errorf("on again: %v, %q", err, in("SELECT 1"))
	}

	// Off, without a restart. After the next start MariaDB listens only here.
	before := pid()
	if err := set(off); err != nil || pid() != before {
		t.Errorf("off: %v", err)
	}
	if out := in("SELECT 1"); !strings.Contains(out, "locked") {
		t.Errorf("off: %q", out)
	}
	output(t, "/usr/bin/systemctl", "restart", mariadbUnit)
	if out := in("SELECT 1"); !strings.Contains(out, "Can't connect") {
		t.Errorf("after the next start: %q", out)
	}
	if _, err := ask[struct{}](t, here, api.OpDBDrop, api.DBDrop{Site: a.Domain, Name: name, ID: of.ID}); err != nil {
		t.Fatal(err)
	}
	if left := sql(t, "SELECT User FROM mysql.global_priv WHERE User LIKE 'a\\_b%'; SELECT User FROM mysql.db WHERE User LIKE 'a\\_b%'"); left != "" {
		t.Errorf("left after the deletion: %q", left)
	}
}
