//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// allowing is an agent within this process that may let somebody in to a database. The one of the server refuses that.
func allowing() *rpc.Server {
	a := agent.New(sysrun.Exec{})
	a.LetIntoDatabases()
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

// What only a real MariaDB shows: which account it takes for an address and with which rights, what a site sees of the others, and what becomes of
// what somebody has made from an address that is not let in any more.
func TestDatabaseFromOtherAddresses(t *testing.T) {
	webServer(t)
	outsideNetwork(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	secrets := map[string]string{}
	for name, spec := range map[string]api.SiteSpec{"a_b": a, "axb": b} { // _ in a grant would let the first one into the second
		db := parse(t, ident.ParseDBName, name)
		secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: db, User: db})
		if err != nil {
			t.Fatal(err)
		}
		secrets[name] = secret.Password
		sql(t, fmt.Sprintf("CREATE TABLE %[1]s.t (n INT); INSERT INTO %[1]s.t VALUES (1); CREATE TABLE %[1]s.seen (who TEXT)", name))
	}
	write(t, "/etc/mysql/mariadb.conf.d/99-sp-test.cnf", "[mariadbd]\nbind-address = *\n")
	output(t, "/usr/bin/systemctl", "restart", "mariadb.service")
	for _, address := range []string{"2001:db8:1:2:a::1", "2001:db8:1::9", "2001:db8:1:0:7:7:7:7", "2001:db8:9::1"} {
		output(t, "/usr/sbin/ip", "-n", outside, "addr", "add", address+"/128", "dev", "sp1", "nodad")
	}
	output(t, "/usr/sbin/ip", "-6", "route", "add", "2001:db8::/32", "dev", "sp0")

	// MariaDB has room for the rights to such a name, and for one more _ it has not.
	most := strings.Repeat("a_", 16) + strings.Repeat("a", 16)
	for long, right := range map[string]bool{most: true, strings.Repeat("a_", 17) + strings.Repeat("a", 14): false} {
		db := parse(t, ident.ParseDBName, long)
		if _, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: b.Domain, Name: db, User: db}); (err == nil) != right || err != nil && !strings.Contains(err.Error(), "too many _") {
			t.Errorf("%s: %v", long, err)
		}
	}

	server := allowing()
	name := parse(t, ident.ParseDBName, "a_b")
	request := api.DBRemote{Site: a.Domain, Name: name, ID: idOf(t, a, "a_b")}
	set := func(change func(*api.DBRemote), from ...string) error {
		t.Helper()
		req := request
		req.Off, req.Opens = len(from) == 0, len(from) > 0
		for _, text := range from {
			req.From = append(req.From, parse(t, ident.ParseNetwork, text))
		}
		if change != nil {
			change(&req)
		}
		_, err := ask[struct{}](t, server, api.OpDBRemote, req)
		return err
	}
	letIn := func(from ...string) {
		t.Helper()
		if err := set(nil, from...); err != nil {
			t.Fatalf("%v: %v", from, err)
		}
	}
	if _, err := call[struct{}](t, api.OpDBRemote, request); err == nil || !strings.Contains(err.Error(), "missing who") {
		t.Errorf("a request that lacks something: %v", err)
	}
	first := api.DBReset{Site: a.Domain, Name: name, ID: request.ID}
	if _, err := call[api.DBSecret](t, api.OpDBRemotePassword, first); err == nil || !strings.Contains(err.Error(), "cannot let anybody in") {
		t.Errorf("the agent of the server lets somebody in: %v", err)
	}
	secret, err := ask[api.DBSecret](t, server, api.OpDBRemotePassword, first)
	if err != nil {
		t.Fatal(err)
	}
	password := secret.Password
	const user = "a_b-remote"
	in := func(address string) string {
		return fromAddress(t, address, user, password, "SELECT COUNT(*) > 0 FROM a_b.t")
	}

	letIn(clientIP(9), "198.18.0.16/28", "2001:db8:1:2::/64", "2001:db8:1::/64")
	for address, want := range map[string]string{
		clientIP(9): "1", clientIP(17): "1", clientIP(29): "1", "2001:db8:1:2:a::1": "1", "2001:db8:1::9": "1", "2001:db8:1:0:7:7:7:7": "1",
		clientIP(10): "is not allowed to connect", "2001:db8:9::1": "is not allowed to connect", "fd00:5::2": "is not allowed to connect",
	} {
		if out := in(address); out != want && (want == "1" || !strings.Contains(out, want)) {
			t.Errorf("%s: %q, want %q", address, out, want)
		}
	}
	nine := clientIP(9)
	if out := fromAddress(t, nine, user, password, "SELECT 1", "--skip-ssl"); !strings.Contains(out, "Access denied") {
		t.Errorf("without encryption: %q", out)
	}
	for _, statement := range []string{"SELECT * FROM axb.t", "SELECT User FROM mysql.global_priv", "CREATE DATABASE more", "GRANT SELECT ON a_b.* TO axb@localhost"} {
		if out := fromAddress(t, nine, user, password, statement); !strings.Contains(out, "denied") {
			t.Errorf("%s: %q", statement, out)
		}
	}
	for _, other := range []string{"root", "a_b", "axb"} {
		if out := fromAddress(t, nine, other, secrets["a_b"], "SELECT 1"); !strings.Contains(out, "Access denied") {
			t.Errorf("%s from outside: %q", other, out)
		}
	}
	if list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: a.Domain}); err != nil || len(list.Databases) != 1 || list.Databases[0].Remote == nil ||
		len(list.Databases[0].Remote.Out) != 0 || list.Databases[0].Remote.Others || list.Databases[0].Remote.Unknown {
		t.Errorf("the list: %+v, %v", list, err)
	}

	// A site that somebody has taken over sees neither the account nor its connection, and cannot end it. But a trigger in its
	// own database runs for whoever changes the table there.
	connected := make(chan string, 1)
	hold := func() {
		t.Helper()
		go func() { connected <- fromAddress(t, nine, user, password, "SELECT SLEEP(120)") }()
		eventually(t, "somebody is connected from outside", func() bool {
			return sql(t, "SELECT COUNT(*) FROM information_schema.processlist WHERE USER = '"+user+"'") == "1"
		})
	}
	hold()
	id := sql(t, "SELECT ID FROM information_schema.processlist WHERE USER = '"+user+"'")
	for statement, forbidden := range map[string]string{
		"SHOW PROCESSLIST;": "remote",
		"SELECT GRANTEE FROM information_schema.schema_privileges;": "remote",
		"KILL " + id + ";":                                              "",
		"KILL USER `" + user + "`;":                                     "",
		"SELECT User FROM mysql.global_priv;":                           "remote",
		"SELECT * FROM information_schema.processlist WHERE ID = " + id: nine,
	} {
		if out := client(t, a, "socket", "a_b", secrets["a_b"], statement); forbidden != "" && strings.Contains(out, forbidden) {
			t.Errorf("the site sees with %s: %q", statement, out)
		}
	}
	if left := sql(t, "SELECT ID FROM information_schema.processlist WHERE USER = '"+user+"'"); left != id {
		t.Errorf("the site has ended the connection: %q", left)
	}
	client(t, a, "socket", "a_b", secrets["a_b"], "USE a_b; CREATE TRIGGER spy AFTER INSERT ON t FOR EACH ROW INSERT INTO seen VALUES (USER());")

	// Somebody makes a view and a routine from outside. Both go on when his address goes, and his connection ends.
	if out := fromAddress(t, nine, user, password, "INSERT INTO a_b.t VALUES (2); CREATE VIEW a_b.v AS SELECT n FROM a_b.t; CREATE FUNCTION a_b.two() RETURNS INT DETERMINISTIC RETURN (SELECT MAX(n) FROM a_b.t)"); out != "" {
		t.Errorf("a view from outside: %q", out)
	}
	t.Logf("the trigger of the site has seen %q, as the documentation says", sql(t, "SELECT who FROM a_b.seen"))
	if err := set(func(r *api.DBRemote) { r.Opens = false }, "198.18.0.16/28"); err != nil {
		t.Errorf("narrower without a confirmation: %v", err)
	}
	if out := <-connected; !strings.Contains(out, "ERROR") {
		t.Errorf("the connection of an address that is gone ended with %q", out)
	}
	if out := in(nine); !strings.Contains(out, "locked") {
		t.Errorf("an address that is gone: %q", out)
	}
	views := func() string {
		return client(t, a, "socket", "a_b", secrets["a_b"], "SELECT COUNT(*), a_b.two() FROM a_b.v;")
	}
	if out := views(); strings.TrimSpace(out) != "2\t2" {
		t.Errorf("a view of an address that is gone: %q", out)
	}
	if err := set(func(r *api.DBRemote) { r.Opens = false }, nine); err == nil || !strings.Contains(err.Error(), "nobody has confirmed") {
		t.Errorf("wider without a confirmation: %v", err)
	}

	// Two accounts for the same address never exist, so what belongs to one that is in the way has to be made again first, as
	// the message says.
	stops := func(err error, names string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), names) || !strings.Contains(err.Error(), "as the user of the application") {
			t.Errorf("got %v, want %s", err, names)
		}
	}
	stops(set(nil, "198.18.0.8/29"), `would stop working: the view "v", the routine "two"`)
	client(t, a, "socket", "a_b", secrets["a_b"], "USE a_b; CREATE OR REPLACE VIEW v AS SELECT n FROM t; DROP FUNCTION two; CREATE FUNCTION two() RETURNS INT DETERMINISTIC RETURN (SELECT MAX(n) FROM t);")
	letIn("198.18.0.8/29")
	if out := views(); strings.TrimSpace(out) != "2\t2" {
		t.Errorf("a view that was made again: %q", out)
	}
	letIn(clientIP(10))
	if out := in(clientIP(10)); out != "1" {
		t.Errorf("from a network to one of its addresses: %q", out)
	}
	if out := in(clientIP(12)); !strings.Contains(out, "is not allowed") {
		t.Errorf("another address of the network: %q", out)
	}
	letIn("198.18.0.0/24", clientIP(10), "2001:db8:1::/48")
	for _, address := range []string{nine, clientIP(10), clientIP(17), clientIP(3), "2001:db8:1:2:a::1", "2001:db8:1::9"} {
		if out := in(address); out != "1" {
			t.Errorf("%s in the wide network: %q", address, out)
		}
	}
	letIn("198.18.0.8/29")
	if out := fromAddress(t, clientIP(12), user, password, "CREATE VIEW a_b.w AS SELECT n FROM a_b.t"); out != "" {
		t.Errorf("another view: %q", out)
	}
	stops(set(nil, clientIP(10)), `would stop working: the view "w"`)
	if out := in(clientIP(12)); out != "1" {
		t.Errorf("a request that was refused has changed something: %q", out)
	}
	if err := set(nil); err != nil {
		t.Errorf("to turn it off always works: %v", err)
	}
	if out := in(clientIP(12)); !strings.Contains(out, "locked") {
		t.Errorf("turned off: %q", out)
	}
	if out := client(t, a, "socket", "a_b", secrets["a_b"], "SELECT COUNT(*) FROM a_b.w;"); strings.TrimSpace(out) != "2" {
		t.Errorf("the view of the network: %q", out)
	}

	// What somebody has locked on the server stays so, and the list names it.
	locked := func(what, address string, others ...string) {
		t.Helper()
		if list, err := call[api.DBList](t, api.OpDBList, api.SiteRef{Domain: a.Domain}); err != nil || len(list.Databases[0].Remote.Out) != 1 || list.Databases[0].Remote.Out[0].Addr().String() != address || list.Databases[0].Remote.Others {
			t.Errorf("%s: %+v, %v", what, list, err)
		}
		if out := in(address); !strings.Contains(out, "denied") { // one that was made by hand has no password either
			t.Errorf("%s: %q", what, out)
		}
		for _, other := range others {
			if out := in(other); out != "1" {
				t.Errorf("%s: %s: %q", what, other, out)
			}
		}
	}
	unconfirmed := func(r *api.DBRemote) { r.Opens = false }
	letIn(clientIP(21), clientIP(20))
	sql(t, "ALTER USER `"+user+"`@`"+clientIP(20)+"` ACCOUNT LOCK")
	locked("locked by hand", clientIP(20), clientIP(21))
	if err := set(unconfirmed, clientIP(21), clientIP(20)); err != nil {
		t.Error(err)
	}
	locked("nobody has confirmed that it is opened", clientIP(20), clientIP(21))
	letIn(clientIP(21), clientIP(20))
	sql(t, "REVOKE ALL PRIVILEGES ON `a\\_b`.* FROM `"+user+"`@`"+clientIP(20)+"`")
	locked("without rights", clientIP(20), clientIP(21))
	if err := set(unconfirmed, clientIP(21), clientIP(20)); err != nil {
		t.Error(err)
	}
	locked("nobody has confirmed that he gets them again", clientIP(20), clientIP(21))
	letIn("198.18.0.16/28")
	sql(t, "CREATE USER `"+user+"`@`"+clientIP(20)+"` ACCOUNT LOCK")
	locked("a part of a network", clientIP(20), clientIP(17), clientIP(29))
	if err := set(unconfirmed, "198.18.0.16/29"); err != nil {
		t.Error(err)
	}
	locked("a part of a smaller network", clientIP(20), clientIP(17))
	letIn("198.18.0.16/29")
	if out := in(clientIP(20)); out != "1" {
		t.Errorf("confirmed: %q", out)
	}

	// Only reading, but not as long as a view of one of them needs the other rights. MariaDB looks these up by the address and
	// not by the account, so none from before may count.
	onlyRead := func(r *api.DBRemote) { r.ReadOnly = true }
	stops(set(onlyRead, "198.18.0.8/29"), `needs the other rights: the view "w"`)
	if err := set(onlyRead, clientIP(20)); err != nil {
		t.Errorf("a view of somebody who is gone: %v", err)
	}
	if out := client(t, a, "socket", "a_b", secrets["a_b"], "SELECT COUNT(*) FROM a_b.w;"); strings.TrimSpace(out) != "2" {
		t.Errorf("the view of somebody who is gone, while others only read: %q", out)
	}
	client(t, a, "socket", "a_b", secrets["a_b"], "USE a_b; CREATE OR REPLACE VIEW w AS SELECT n FROM t;")
	insert := func() string {
		return fromAddress(t, clientIP(20), user, password, "INSERT INTO a_b.t VALUES (3)")
	}
	for _, wide := range []string{"198.18.0.0/24", "198.18.0.16/28", "198.18.0.0/16", clientIP(20)} {
		letIn(wide)
		if out := insert(); out != "" {
			t.Errorf("after only reading, %s: %q", wide, out)
		}
		if err := set(onlyRead, clientIP(20)); err != nil {
			t.Fatal(err)
		}
		sql(t, "CREATE USER `"+user+"`@`198.18.0.0/255.255.0.0` ACCOUNT LOCK; GRANT ALL PRIVILEGES ON `a\\_b`.* TO `"+user+"`@`198.18.0.0/255.255.0.0`")
		if err := set(func(r *api.DBRemote) { r.Opens, r.ReadOnly = false, true }, clientIP(20)); err != nil {
			t.Fatal(err)
		}
		if out := in(clientIP(20)); out != "1" {
			t.Errorf("only reading after %s: %q", wide, out)
		}
		if out := insert(); !strings.Contains(out, "denied") {
			t.Errorf("only reading after %s, and it writes: %q", wide, out)
		}
	}
	letIn(nine)
	hold()
	first.Passwords = 1
	fresh, err := ask[api.DBSecret](t, server, api.OpDBRemotePassword, first)
	if err != nil {
		t.Fatal(err)
	}
	if out := <-connected; !strings.Contains(out, "ERROR") {
		t.Errorf("a connection with the old password ended with %q", out)
	}
	if out := in(nine); !strings.Contains(out, "Access denied") {
		t.Errorf("the old password: %q", out)
	}
	if password = fresh.Password; in(nine) != "1" {
		t.Errorf("the new password: %q", in(nine))
	}
	if out := client(t, a, "socket", "a_b", secrets["a_b"], "SELECT 1;"); strings.TrimSpace(out) != "1" {
		t.Errorf("the password of the application: %q", out)
	}

	// The agent of the server deletes it with all accounts.
	if _, err := call[struct{}](t, api.OpDBDrop, api.DBDrop{Site: a.Domain, Name: name, ID: request.ID}); err != nil {
		t.Fatal(err)
	}
	if left := sql(t, "SELECT Host FROM mysql.global_priv WHERE User LIKE 'a\\_b%'; SELECT Host FROM mysql.db WHERE User LIKE 'a\\_b%'"); left != "" {
		t.Errorf("left after the deletion: %q", left)
	}
	if out := client(t, b, "socket", "axb", secrets["axb"], "SELECT n FROM axb.t;"); strings.TrimSpace(out) != "1" {
		t.Errorf("the other site: %q", out)
	}
}
