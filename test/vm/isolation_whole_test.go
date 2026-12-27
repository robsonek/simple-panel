//go:build vm

package vm

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const searchPath = "/usr/local/lib/sp-test-search.py"

// searchScript goes through all that a process can see, and tells as JSON where the marker of another
// site is, what can be written, and which sockets and ports answer. It knows no list of places: what a later
// version adds is found without a change here.
const searchScript = `
import json, os, re, socket, stat, sys
marker, sandbox = sys.argv[1].encode(), sys.argv[2] == "sandbox"
found, writable, sockets, ports, files = set(), set(), set(), set(), 0

def look(path):
    global files
    try:
        with open(path, "rb") as f: data = f.read(32 << 20)
    except OSError: return
    files += 1
    for word in re.findall(marker + rb"-[a-z]+", data): found.add(word.decode() + " in " + path)

# A directory can be one that only this process has. So root looks afterwards where the file really is.
def write(top):
    if sandbox:
        try: open(os.path.join(top, "wrote-by-a"), "w").close()
        except OSError: return
    writable.add(top)

def reach(address, path):
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(2)
    try: s.connect(address)
    except OSError as e:
        if e.errno != 91: return # EPROTOTYPE: it answers, but to datagrams
    sockets.add(path)

# What the packages of Debian have brought says nothing about a site. The kernel comes below.
for top, dirs, names in os.walk("/"):
    if top == "/": dirs[:] = [d for d in dirs if d not in ("proc", "sys", "usr", "boot")]
    if os.access(top, os.W_OK): write(top)
    for name in names:
        path = os.path.join(top, name)
        try: mode = os.lstat(path).st_mode
        except OSError: continue
        if marker in os.fsencode(name): found.add("name " + path)
        if stat.S_ISSOCK(mode):
            if os.getuid() != 0: reach(path, path) # root would have a site reload its PHP this way
        elif not stat.S_ISLNK(mode) and not stat.S_ISCHR(mode) and os.access(path, os.W_OK): writable.add(path)
        if stat.S_ISREG(mode): look(path)
for pid in filter(str.isdigit, os.listdir("/proc")):
    if int(pid) in (os.getpid(), os.getppid()): continue # they have the marker as an argument
    for name in ("cmdline", "environ"): look("/proc/%s/%s" % (pid, name))
for line in open("/proc/net/unix"):
    name = line.split()[-1]
    if name.startswith("@"): reach(b"\0" + name[1:].encode(), name)
for path, host in (("/proc/net/tcp", "127.0.0.1"), ("/proc/net/tcp6", "::1")):
    for line in list(open(path))[1:]:
        words = line.split()
        if words[3] != "0A": continue
        port = int(words[1].split(":")[1], 16)
        for h in (host, "127.0.0.1"):
            try: socket.create_connection((h, port), 2).close()
            except OSError: continue
            ports.add(port)
print("ANSWER " + json.dumps({"files": files, "found": sorted(found), "writable": sorted(writable), "sockets": sorted(sockets), "ports": sorted(ports)}))
`

type reachable struct {
	Files                    int
	Found, Writable, Sockets []string
	Ports                    []int
}

// Two sites have all that a site can have. Whatever code of one of them runs, and wherever that is, finds
// nothing of the other one, and changes nothing but its own.
func TestNothingOfAnotherSiteIsInReach(t *testing.T) {
	webServer(t)
	stopDailyApt(t)
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	key, public := newKey(t, "ola")
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	aptGet(t, "install", "nftables")
	a.Network.Closed = true
	marker := "canary" + strings.ToLower(rand.Text()[:10])
	secrets := map[string]api.DBSecret{}
	for name, spec := range map[string]api.SiteSpec{"shopa": a, "shopb": b} {
		mustApply(t, spec)
		put(t, spec, "public/shell.php", shell)
		applyKeys(t, spec, public)
		mustSetRedis(t, spec, []string{"main 64", "second 64 refuse"})
		secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: spec.Domain, Name: parse(t, ident.ParseDBName, name), User: parse(t, ident.ParseDBName, name)})
		if err != nil {
			t.Fatal(err)
		}
		secrets[name] = secret
	}

	// One in each place, so that a failure says which.
	put(t, b, ".env", marker+"-env")
	put(t, b, "public/index.html", marker+"-page")
	if out := client(t, b, "socket", "shopb", secrets["shopb"].Password, "CREATE TABLE shopb.t (v TEXT); INSERT INTO shopb.t VALUES ('"+marker+"-table');"); out != "" {
		t.Fatalf("the database of b: %s", out)
	}
	for _, name := range []string{"main", "second"} {
		inRedis(t, b, name, "SET", "secret", marker+"-redis")
		inRedis(t, b, name, "SAVE")
	}
	applyCron(t, b, cronJobSpec(t, 1, never, "echo "+marker+"-cron"))
	runNow(t, b, 1)
	mustSetPrograms(t, b, []string{"secret 10 echo " + marker + "-program; exec sleep 3000"})
	php(t, b, "echo "+marker+"-tmp >/tmp/x; echo "+marker+"-session >~/.sp/sessions/sess_x; echo "+marker+"-shared >/dev/shm/x")
	if x := get(t, "http://b.test/index.html?"+marker+"-request"); x.status != 200 {
		t.Fatalf("b answers %d", x.status)
	}
	// It has opened to everybody what it can, as many a guide on the web tells people to do.
	asSite(t, b, "chmod -R a+rwX /var/www/b.test")

	if err := os.WriteFile(searchPath, []byte(searchScript), 0o644); err != nil {
		t.Fatal(err)
	}
	command := func(how string) []string { return []string{"/usr/bin/python3", searchPath, marker, how} }
	read := func(where, out string) (all reachable) {
		t.Helper()
		_, answer, ok := strings.Cut(out, "ANSWER ")
		if err := json.NewDecoder(strings.NewReader(answer)).Decode(&all); !ok || err != nil {
			t.Fatalf("%s: %v: %.2000q", where, err, out)
		}
		return all
	}

	// Root finds all of it, so the search proves something.
	words := command("free")
	everything := read("root", output(t, words[0], words[1:]...))
	for _, kind := range []string{"env", "page", "table", "redis", "cron", "program", "tmp", "session", "request"} {
		if !slices.ContainsFunc(everything.Found, func(s string) bool { return strings.Contains(s, marker+"-"+kind+" ") }) {
			t.Errorf("not even root finds the marker of %s: %q", kind, everything.Found)
		}
	}

	ola, round := visitorOf{t, clientIP(2), a, key}, 0
	ways := []struct {
		where   string
		sandbox bool
		run     func(command string) string
	}{
		{"PHP", true, func(command string) string { return php(t, a, command) }},
		{"a cron job", true, func(command string) string {
			applyCron(t, a, cronJobSpec(t, 1, never, command))
			return string(runNow(t, a, 1).Output)
		}},
		{"a program", true, func(command string) string {
			round++
			answer := fmt.Sprintf("answer%d.txt", round)
			put(t, a, "once.sh", command+"\n")
			mustSetPrograms(t, a, []string{fmt.Sprintf("probe 1 bash once.sh >%s.new 2>&1; mv %s.new %s; exec sleep 900", answer, answer, answer)})
			within(t, 3*time.Minute, "the program has an answer", exists("/var/www/a.test/"+answer))
			mustSetPrograms(t, a, nil, "probe") // or it would do the same again after the next simple-panel site reload
			return string(readOptional("/var/www/a.test/" + answer))
		}},
		{"SSH", true, func(command string) string { out, _ := ola.run(command); return out }},
		// Nothing of a site runs there. The permissions of files alone have to keep it out as well, but for what
		// the other site has opened itself.
		{"outside of a sandbox", false, func(command string) string { return asSite(t, a, command) }},
	}
	user := regexp.QuoteMeta(a.User.String())
	// The files that it can write, and the directories in which root finds what it has written: its own, and
	// what systemd has made for one of its services alone.
	mayWrite := regexp.MustCompile(`^/(var/www/a\.test|tmp|var/tmp|dev/shm|run/lock|dev/mqueue)/|^/var/log/simple-panel/sites/a\.test/`)
	mayLand := regexp.MustCompile(`^/var/www/a\.test/|^(/var)?/tmp/systemd-private-[0-9a-f]+-sp-(fpm|cron|program)-` + user + `[^/]*/tmp/`)
	// The database and the DNS are for everybody. The journal takes lines from everybody, and who has sent one is
	// known. systemd listens only to the units that it has started when they tell it something, and only about
	// themselves. uuidd counts numbers.
	mayReach := regexp.MustCompile(`^/run/(mysqld/mysqld\.sock|systemd/journal/.*|systemd/notify|systemd/resolve/io\.systemd\.Resolve(\.Monitor)?|uuidd/request|sp-(reload|status)-` + user + `\.sock)$|` +
		`^/var/lib/simple-panel/redis/` + user + `-(main|second)/redis\.sock$`)
	mayConnect := []int{80, 443, 3306} // its network is closed
	for _, way := range ways {
		how := "free"
		if way.sandbox {
			how = "sandbox"
		}
		all := read(way.where, way.run(strings.Join(command(how), " ")+" 2>&1"))
		t.Logf("%s: %d files, %d places to write, sockets %q, ports %v", way.where, all.Files, len(all.Writable), all.Sockets, all.Ports)
		if all.Files < 100 {
			t.Errorf("%s has read only %d files, so this proves little", way.where, all.Files)
		}
		for _, found := range all.Found {
			if way.sandbox || !strings.Contains(found, "/var/www/b.test/") && !strings.Contains(found, " in /dev/shm/x") {
				t.Errorf("%s: %s", way.where, found)
			}
		}
		if !way.sandbox {
			continue
		}
		for _, path := range all.Writable {
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && !mayWrite.MatchString(path) {
				t.Errorf("%s can write to %s", way.where, path)
			}
		}
		// Processes end meanwhile, and with them places that find was about to look at.
		out, _ := exec.Command("/usr/bin/find", "/", "-path", "/proc", "-prune", "-o", "-name", "wrote-by-a", "-print").Output()
		landed := strings.Fields(string(out))
		if !slices.Contains(landed, "/var/www/a.test/wrote-by-a") {
			t.Errorf("%s has written nothing in its own site, so this proves nothing: %q", way.where, landed)
		}
		for _, path := range landed {
			if !mayLand.MatchString(path) {
				t.Errorf("%s has written %s", way.where, path)
			}
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		}
		for _, path := range all.Sockets {
			if !mayReach.MatchString(path) {
				t.Errorf("%s reaches %s", way.where, path)
			}
		}
		for _, port := range all.Ports {
			if !slices.Contains(mayConnect, port) {
				t.Errorf("%s reaches port %d", way.where, port)
			}
		}
	}

	checkOtherDatabase(t, a, marker, secrets["shopa"].Password)
	checkLinksInRedis(t, a, b, marker)

	// The other site is as it was.
	for _, name := range []string{"main", "second"} {
		wantInRedis(t, "at the end", b, name, marker+"-redis", "GET", "secret")
	}
	if out := client(t, b, "socket", "shopb", secrets["shopb"].Password, "SELECT v FROM shopb.t"); strings.TrimSpace(out) != marker+"-table" {
		t.Errorf("the database of b: %q", out)
	}
	if out := string(programOutput(t, b, "secret").Output); out != marker+"-program\n" {
		t.Errorf("the program of b: %q", out)
	}
	mustApply(t, b) // its directory is open to everybody, which counts as a difference
	checkHealthy(t, a)
	checkHealthy(t, b)
}

// checkOtherDatabase asks MariaDB with the account of one site for what belongs to others.
func checkOtherDatabase(t *testing.T, a api.SiteSpec, marker, password string) {
	t.Helper()
	ask := func(user, password, statements string) string {
		return client(t, a, "socket", user, password, statements)
	}
	if out := ask("shopa", password, "CREATE TABLE shopa.t (v TEXT); INSERT INTO shopa.t VALUES ('mine'); SELECT v FROM shopa.t"); strings.TrimSpace(out) != "mine" {
		t.Fatalf("its own database, so the rest proves nothing: %q", out)
	}
	for _, statement := range []string{
		"SELECT * FROM shopb.t", "INSERT INTO shopb.t VALUES ('x')", "DROP DATABASE shopb", "CREATE DATABASE other", "CREATE USER other@localhost",
		"GRANT ALL ON shopb.* TO shopa@localhost", "SELECT * FROM mysql.global_priv", "SET GLOBAL general_log = 1", "INSTALL SONAME 'x'",
		"SELECT 'x' INTO OUTFILE '/var/www/a.test/x'", "LOAD DATA INFILE '/etc/passwd' INTO TABLE shopa.t",
	} {
		if out := ask("shopa", password, statement); !strings.Contains(out, "denied") {
			t.Errorf("%s: %q", statement, out)
		}
	}
	out := ask("shopa", password, "SHOW DATABASES; SELECT user, info FROM information_schema.processlist; SELECT table_schema FROM information_schema.tables; SELECT LOAD_FILE('/etc/passwd'), LOAD_FILE('/var/www/b.test/.env')")
	if strings.Contains(out, "shopb") || strings.Contains(out, marker) || strings.Contains(out, "root") || !strings.Contains(out, "shopa") {
		t.Errorf("it is told about others: %q", out)
	}
	for _, user := range []string{"root", "mysql", "shopb"} {
		if out := ask(user, "", "SELECT 1"); !strings.Contains(out, "denied") {
			t.Errorf("without a password as %s: %q", user, out)
		}
	}
}

// checkLinksInRedis has links in the data of an instance, which is the only directory outside of /var/www with
// files of a site in which root works. Whether the changes succeed is not what counts here.
func checkLinksInRedis(t *testing.T, a, b api.SiteSpec, marker string) {
	t.Helper()
	const file = "/etc/sp-test-canary"
	if err := os.WriteFile(file, []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	other := redisData + "/" + b.User.String() + "-main"
	picture := func() string {
		out, err := exec.Command("/usr/bin/stat", "--format=%n %u %g %a %i", file, other, other+"/dump.rdb", redisData, "/etc", "/etc/shadow").CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		data, err := os.ReadFile(file)
		if err != nil || string(data) != marker {
			t.Errorf("the file of root: %q, %v", data, err)
		}
		return string(out)
	}
	before := picture()
	for _, change := range []struct{ instance, remove string }{{"main 96 refuse", ""}, {"main 64", ""}, {"", "main"}} {
		data := redisData + "/" + a.User.String() + "-main"
		if out := asSite(t, a, "cd "+data+" && rm -rf dump.rdb appendonlydir temp-1.rdb more && ln -s "+file+" dump.rdb && ln -s "+other+" appendonlydir && ln -s "+file+" temp-1.rdb && ln -s "+other+" more"); out != "" {
			t.Fatalf("no links, so this proves nothing: %s", out)
		}
		instances, remove := []string{change.instance}, []string{}
		if change.remove != "" {
			instances, remove = nil, []string{change.remove}
		}
		t.Logf("%q, without %q: %v", instances, remove, setRedis(t, a, instances, remove...))
		if _, err := call[struct{}](t, api.OpSiteApply, a); err != nil {
			t.Logf("the site after that: %v", err)
		}
		if now := picture(); now != before {
			t.Errorf("%+v has changed something that is not of the site:\n%s\nbefore:\n%s", change, now, before)
		}
	}
	if left, _ := filepath.Glob(redisData + "/" + a.User.String() + "-main*"); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}
