//go:build vm

package vm

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
)

// offerPanel puts a package into a repository of the panel, as install.sh sets one up, so that the panel finds it as its update.
func offerPanel(t *testing.T, deb string) {
	t.Helper()
	const dir, address = "/srv/sp-panel", "127.0.0.1:8089"
	data, err := os.ReadFile(deb)
	if err != nil {
		t.Fatal(err)
	}
	index := output(t, "/usr/bin/dpkg-deb", "--field", deb) + fmt.Sprintf("Filename: ./panel.deb\nSize: %d\nSHA256: %x\n\n", len(data), sha256.Sum256(data))
	if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(dir+"/panel.deb", data, 0o644), os.WriteFile(dir+"/Packages", []byte(index), 0o644),
		os.WriteFile(apt.PanelSource, []byte("Types: deb\nURIs: http://"+address+"\nSuites: ./\nTrusted: yes\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	serves(t, address, http.FileServer(http.Dir(dir)))
	aptGet(t, "update", "-o", "Dir::Etc::sourcelist="+apt.PanelSource, "-o", "Dir::Etc::sourceparts=-", "-o", "APT::Get::List-Cleanup=0", "-o", "APT::Update::Error-Mode=any")
}

// serves answers at an address of this server until the test ends.
func serves(t *testing.T, address string, handler http.Handler) {
	t.Helper()
	ln, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	var done sync.WaitGroup
	done.Go(func() { server.Serve(ln) })
	t.Cleanup(func() {
		server.Close()
		done.Wait()
	})
}

// asked is one request, login or call during the update.
type asked struct {
	what       string
	begin, end time.Time
	wrong      string // "" if it was answered as it has to be
}

func (a asked) String() string {
	return fmt.Sprintf("%s from %s for %s: %s", a.what, a.begin.Format("15:04:05.0"), a.end.Sub(a.begin).Round(100*time.Millisecond), a.wrong)
}

// watch does the same again and again until it is stopped, each one pause after the last has begun, and notes what goes wrong.
type watch struct {
	mu   sync.Mutex
	all  []asked
	stop context.CancelFunc
	done sync.WaitGroup
}

// If the test ends before somebody asks for the result, nothing goes on: do gets a context that is done then.
//
// takes is how long one takes by itself. A reload of PHP lets new requests wait for up to ten seconds, and the rest is room for a
// busy machine.
func startWatch(t *testing.T, what string, pause, takes time.Duration, do func(ctx context.Context, n int) (wrong string)) *watch {
	running, abort := context.WithCancel(context.Background())
	ctx, cancel := context.WithCancel(running) // starts no more, and lets those end that are under way
	w := &watch{stop: cancel}
	t.Cleanup(func() {
		abort()
		w.done.Wait()
	})
	w.done.Go(func() {
		every := time.NewTicker(pause)
		defer every.Stop()
		for n := 0; ; n++ {
			w.done.Go(func() {
				one := asked{what: what, begin: time.Now()}
				one.wrong = do(running, n)
				one.end = time.Now()
				if one.wrong == "" && one.end.Sub(one.begin) > takes+15*time.Second {
					one.wrong = "it took too long"
				}
				w.mu.Lock()
				defer w.mu.Unlock()
				w.all = append(w.all, one)
			})
			select {
			case <-ctx.Done():
				return
			case <-every.C:
			}
		}
	})
	return w
}

// ends waits for the last ones, and returns how many there were and those that went wrong.
func (w *watch) ends(t *testing.T) (n int, wrong []asked) {
	t.Helper()
	w.stop()
	w.done.Wait()
	longest := time.Duration(0)
	for _, one := range w.all {
		longest = max(longest, one.end.Sub(one.begin))
		if one.wrong != "" {
			wrong = append(wrong, one)
		}
	}
	t.Logf("%s: %d times, %d wrong, the longest took %s: %v", w.all[0].what, len(w.all), len(wrong), longest.Round(100*time.Millisecond), wrong)
	return len(w.all), wrong
}

// patient is a visitor who waits for longer than the slowest page takes.
var patient = func() *http.Client { c := *httpClient; c.Timeout = 90 * time.Second; return &c }()

// visits asks for a page and says what is wrong with the answer.
func visits(ctx context.Context, address, want string, body io.Reader) string {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return err.Error()
	}
	res, err := patient.Do(req)
	if err != nil {
		return err.Error()
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || !strings.HasPrefix(string(got), want) {
		return fmt.Sprintf("%d %.80q %v", res.StatusCode, got, err)
	}
	return ""
}

// enters logs in to the site and says what is wrong with that.
func (v visitorOf) enters(ctx context.Context) string {
	cmd := v.client("echo in")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return err.Error()
	}
	stop := context.AfterFunc(ctx, func() { cmd.Process.Kill() })
	defer stop()
	if err := cmd.Wait(); err != nil || out.String() != "in\n" {
		return fmt.Sprintf("%v %q", err, out.String())
	}
	return ""
}

// session opens a shell that ends with the test at the latest.
func (v visitorOf) session() (*exec.Cmd, io.WriteCloser, *lockedBuffer) {
	v.t.Helper()
	cmd, in, out := v.start("bash")
	v.t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait() // an error if the test has waited for it already
	})
	return cmd, in, out
}

// slowBody is an upload over a poor connection, of so many bytes in a second.
type slowBody struct{ left, second, sent int }

func (s *slowBody) Read(p []byte) (int, error) {
	if s.left == 0 {
		return 0, io.EOF
	}
	if s.sent >= s.second {
		time.Sleep(time.Second)
		s.sent = 0
	}
	n := min(len(p), s.second-s.sent, s.left)
	for i := range p[:n] {
		p[i] = 'x'
	}
	s.left, s.sent = s.left-n, s.sent+n
	return n, nil
}

// seen counts what the services of the server have said about themselves since the server has started.
func seen(t *testing.T, spec api.SiteSpec) map[string]int {
	t.Helper()
	journal := func(unit, text string) int {
		out := output(t, "/usr/bin/journalctl", "--boot", "--no-pager", "--output=cat", "--unit="+unit)
		return strings.Count(out, text)
	}
	return map[string]int{
		"reloads of nginx": journal("nginx.service", "Reloaded nginx.service"),
		"reloads of sshd":  journal("ssh.service", "Received SIGHUP"),
		"reloads of PHP":   reloadsOf(spec),
	}
}

// reloadTimes says when the PHP of a site was reloaded, to the second, as its log has it.
func reloadTimes(t *testing.T, spec api.SiteSpec) (times []time.Time) {
	t.Helper()
	log := string(readOptional("/var/log/simple-panel/sites/" + spec.Domain.String() + "/php.log"))
	for _, m := range regexp.MustCompile(`(?m)^\[([^]]+)\] NOTICE: Reloading in progress`).FindAllStringSubmatch(log, -1) {
		at, err := time.ParseInLocation("02-Jan-2006 15:04:05", m[1], time.Local)
		if err != nil {
			t.Fatal(err)
		}
		times = append(times, at)
	}
	return times
}

// cutOff reports whether a reload of PHP has ended this request: it ran when the reload began, and was given ten seconds more. One
// that went wrong at another time, sooner or much later has another reason.
func (a asked) cutOff(reloads []time.Time) bool {
	return slices.ContainsFunc(reloads, func(at time.Time) bool {
		return a.begin.Before(at.Add(time.Second)) && a.end.After(at.Add(9*time.Second)) && a.end.Before(at.Add(15*time.Second))
	})
}

func networkClosed(t *testing.T, name string) bool {
	t.Helper()
	var spec api.SiteSpec
	if err := json.Unmarshal(readOptional("/etc/simple-panel/sites/"+name+".json"), &spec); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return spec.Network.Closed
}

// TestUpgradeFrom040UnderLoad has a server of 0.4.0 with all that an owner can have, all of it in use, and installs the present
// version as the panel does it by itself. Nobody may notice more than the notes of the release say.
func TestUpgradeFrom040UnderLoad(t *testing.T) {
	b := setUpBy(t, "0.4.0")
	needCron(t)
	waitForClock(t)
	post := func(form url.Values) { t.Helper(); b.jobSucceeds(t, form.Get("domain"), b.post(t, "/sites", form)) }
	post(url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}})
	post(url.Values{"domain": {"deployed.test"}, "kind": {"laravel"}, "php": {setupPHP}, "laravel_dir": {"current/public"}})
	proxy := url.Values{"domain": {"app.test"}, "kind": {"proxy"}, "proxy": {"http://127.0.0.1:3000"}}
	b.jobSucceeds(t, "app.test", b.confirm(t, "/sites", b.post(t, "/sites", proxy), "All requests for app.test"))
	shop, deployed := openSpec(t, "shop.test", setupPHP), openSpec(t, "deployed.test", setupPHP)

	// The sites.
	put(t, shop, "public/index.php", slowly)
	put(t, shop, "public/upload.php", `<?php echo strlen(file_get_contents('php://input'));`)
	put(t, shop, "public/shell.php", shell)
	put(t, shop, "public/reach.php", `<?php foreach ([22, 25, 3306] as $port) { $c = @fsockopen('127.0.0.1', $port, $n, $e, 3); echo $port, $c ? ' ' : " $e ", "\n"; }`)
	for _, n := range []string{"1", "2"} {
		put(t, deployed, "releases/"+n+"/public/index.php", "<?php echo 'release "+n+"';")
	}
	asSite(t, deployed, "ln -s releases/1 /var/www/deployed.test/current")
	application := http.NewServeMux()
	application.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "app") })
	application.HandleFunc("/ws", echoSocket(t))
	serves(t, "127.0.0.1:3000", application)

	// A mail server of the owner, a Redis with a program that uses it, cron jobs, a key.
	answers := exec.Command("/usr/bin/debconf-set-selections")
	answers.Stdin = strings.NewReader("postfix postfix/main_mailer_type select Internet Site\npostfix postfix/mailname string mail.example.com\n")
	if out, err := answers.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	aptGet(t, "install", "postfix")
	output(t, "/usr/sbin/postconf", "-e", "inet_interfaces = loopback-only", "default_transport = discard", "relay_transport = discard")
	output(t, "/usr/bin/systemctl", "restart", "postfix")
	redis := redisPageOf(t, b, shop)
	redis.add(t, "main", "64", "refuse")
	put(t, shop, "worker.php", `<?php while (true) { try { $r = new Redis; $r->connect('`+redisSocket(t, shop, "main")+`'); $r->incr('done'); } catch (Throwable $e) { file_put_contents('worker.errors', date('H:i:s ') . $e->getMessage() . "\n", FILE_APPEND); } usleep(200000); }`)
	pages := programsPageOf(t, b, shop)
	b.jobSucceeds(t, "a program", b.confirm(t, pages.path(), pages.send(t, pages.path(), pages.path(), "name", "worker", "command", "php worker.php"), "This adds the program worker"))
	b.addCronJob(t, redis.path[:strings.LastIndex(redis.path, "/")], "* * * * *", "date +%s >>ticks")
	long := b.addCronJob(t, redis.path[:strings.LastIndex(redis.path, "/")], never, "echo begun >>long; sleep 240; echo ended >>long")
	key, public := newKey(t, "ola")
	applyKeys(t, shop, public)
	ola := visitorOf{t, clientIP(2), shop, key}

	day := time.Now().UTC().YearDay() // with a new one, the numbers below do not hold
	// Backups of the last days, with today of 13 days. The one of 20 days ago is the fourteenth and stays only for that, and that of
	// 40 days ago goes with the next backup, which shows that something goes at all.
	mustRun(t, "backup", "run")
	password := strings.TrimSpace(string(readOptional(localKey)))
	restic := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/restic", append([]string{"-r", localRepo, "--no-cache"}, args...)...)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+password, "TZ=UTC")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("restic %q: %v\n%s", args, err, out)
		}
		return string(out)
	}
	for _, days := range []int{40, 20, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1} {
		restic("backup", "--quiet", "--host", "shop.test", "--time", time.Now().UTC().AddDate(0, 0, -days).Format(time.DateTime), "/var/www/shop.test/public")
	}
	backups := func() (ids []string) {
		t.Helper()
		var all []struct{ ID string }
		if err := json.Unmarshal([]byte(restic("snapshots", "--json")), &all); err != nil {
			t.Fatal(err)
		}
		for _, one := range all {
			ids = append(ids, one.ID)
		}
		return ids
	}
	made := backups()
	mustRun(t, "backup", "run")
	kept := backups()
	gone := slices.DeleteFunc(slices.Clone(made), func(id string) bool { return slices.Contains(kept, id) })
	if len(gone) != 1 && time.Now().UTC().YearDay() == day {
		t.Errorf("0.4.0 has deleted %d of %d backups, want that of 40 days ago", len(gone), len(made))
	}

	offerPanel(t, newDeb)
	within(t, 2*time.Minute, "the panel knows its update", func() bool { return pendingOf(updates(t), "simple-panel") != nil })
	reaches := visitsBody(t, "http://shop.test/reach.php")
	var asBefore statusAsked
	within(t, 3*time.Minute, "the release has looked at everything", func() bool { asBefore = asksAsRoot(t); return len(asBefore.Unknown) == 0 })
	t.Logf("0.4.0 says: exit code %d, %q", asBefore.code, asBefore.keys())

	// From here on everything is in use.
	startCron(t, shop, long)
	session, in, out := ola.session()
	io.WriteString(in, "echo first $$\n")
	within(t, 20*time.Second, "the open session answers", func() bool { return strings.Contains(out.String(), "first ") })
	socket := openSocket(t, "app.test")
	const upload = 8 << 20
	watches := map[string]*watch{
		"shop": startWatch(t, "a page", 200*time.Millisecond, 0, func(ctx context.Context, n int) string {
			return visits(ctx, fmt.Sprintf("http://shop.test/?n=%d", n), "done", nil)
		}),
		"5 s":  startWatch(t, "a page of 5 s", 5*time.Second, 5*time.Second, func(ctx context.Context, _ int) string { return visits(ctx, "http://shop.test/?s=5", "done", nil) }),
		"20 s": startWatch(t, "a page of 20 s", 20*time.Second, 20*time.Second, func(ctx context.Context, _ int) string { return visits(ctx, "http://shop.test/?s=20", "done", nil) }),
		"upload": startWatch(t, "an upload of 8 s", 10*time.Second, 8*time.Second, func(ctx context.Context, _ int) string {
			return visits(ctx, "https://shop.test/upload.php", strconv.Itoa(upload), &slowBody{left: upload, second: 1 << 20})
		}),
		"deployed": startWatch(t, "a page of the deployment", 200*time.Millisecond, 0, func(ctx context.Context, _ int) string { return visits(ctx, "http://deployed.test/", "release ", nil) }),
		"app":      startWatch(t, "a page of the application", 200*time.Millisecond, 0, func(ctx context.Context, _ int) string { return visits(ctx, "https://app.test/", "app", nil) }),
		"socket":   startWatch(t, "the open websocket", time.Second, 0, func(ctx context.Context, n int) string { return socket.says(ctx, fmt.Sprintf("hello %d", n)) }),
		"login":    startWatch(t, "a login over SSH", 2*time.Second, 0, func(ctx context.Context, _ int) string { return ola.enters(ctx) }),
	}
	time.Sleep(25 * time.Second) // so that each kind is under way

	units := []string{"nginx.service", "mariadb.service", "cron.service", "fail2ban.service", "ssh.service", "postfix.service", fpmUnit(shop) + ".service", fpmUnit(deployed) + ".service",
		programUnit(shop, "worker"), "sp-redis-" + shop.User.String() + "-main.service"}
	pids, countsBefore, deployedBefore, began := mainPIDs(t, units...), seen(t, shop), reloadsOf(deployed), time.Now()
	log := b.does(t, "the update", "/server/updates/install", b.installs(t, "panel"))
	t.Logf("the update took %s: %q", time.Since(began).Round(time.Second), log)
	ended := time.Now()
	checkInstalled(t, newVersion)
	for _, unit := range panelUnits {
		waitActive(t, unit)
	}
	// Somebody deploys right after it.
	asSite(t, deployed, "cd /var/www/deployed.test && ln -s releases/2 next && mv -T next current")
	within(t, time.Minute, "the site can reload its PHP", func() bool { return strings.HasPrefix(asSite(t, deployed, reloadCommand), reloaded) })
	if times := reloadTimes(t, deployed); len(times) > deployedBefore { // nobody else has the time of a reload to compare
		if last := times[len(times)-1]; last.Before(began.Add(-time.Second)) || last.After(time.Now()) {
			t.Errorf("the log of PHP has a reload at %s, and the update began at %s", last, began)
		}
	}
	within(t, 30*time.Second, "visitors get the new release", func() bool { return visitsBody(t, "http://deployed.test/") == "release 2" })
	within(t, 3*time.Minute, "the agent has looked at all files", func() bool {
		list, err := call[api.FileList](t, api.OpFileList, struct{}{})
		return err == nil && !list.Looking && len(list.Changed)+len(list.Problems)+len(list.Notes) == 0
	})
	time.Sleep(40 * time.Second) // the slowest pages have ended, and nothing comes later

	// 1. What was noticed.
	counts := seen(t, shop)
	for what, n := range counts {
		t.Logf("%s: %d", what, n-countsBefore[what])
	}
	for unit, pid := range mainPIDs(t, units...) {
		if pid != pids[unit] {
			t.Errorf("the update has restarted %s", unit)
		}
	}
	if n := counts["reloads of PHP"] - countsBefore["reloads of PHP"]; n > 1 {
		t.Errorf("the update has reloaded the PHP of a site %d times", n)
	}
	if n := reloadsOf(deployed) - deployedBefore; n > 2 { // one of them is that of the deployment
		t.Errorf("the PHP of the deployed site was reloaded %d times", n)
	}
	for _, what := range []string{"reloads of nginx", "reloads of sshd"} {
		if n := counts[what] - countsBefore[what]; n > 1 {
			t.Errorf("%s: %d", what, n)
		}
	}
	reloads := reloadTimes(t, shop)
	for _, name := range slices.Sorted(maps.Keys(watches)) {
		n, wrong := watches[name].ends(t)
		if name == "20 s" { // all others end within the ten seconds that a reload of PHP lets them have
			wrong = slices.DeleteFunc(wrong, func(one asked) bool { return one.cutOff(reloads) })
		}
		if len(wrong) > 0 || n < 3 {
			t.Errorf("%s: %d of %d went wrong", name, len(wrong), n)
		}
	}
	if errs := readOptional("/var/www/shop.test/worker.errors"); len(errs) > 0 {
		t.Errorf("the program has lost its Redis: %s", errs)
	}
	io.WriteString(in, "echo second $$\nexit\n")
	if err := session.Wait(); err != nil || !strings.Contains(out.String(), "second ") {
		t.Errorf("the open session: %v, %q", err, out.String())
	}
	within(t, 2*time.Minute, "the cron job runs after the update", func() bool {
		ticks := ticksOf(t, shop)
		return len(ticks) > 0 && int64(ticks[len(ticks)-1])*60 > ended.Unix()
	})
	ticks := ticksOf(t, shop)
	for i, minute := range ticks {
		if minute != ticks[0]+i {
			t.Errorf("the cron job ran in the minutes %v", ticks)
			break
		}
	}
	within(t, 4*time.Minute, "the long cron job ends", func() bool { return string(readOptional("/var/www/shop.test/long")) == "begun\nended\n" })

	// 2. How the server is afterwards.
	for _, name := range []string{"shop.test", "deployed.test", "app.test"} {
		if networkClosed(t, name) {
			t.Errorf("the update has closed the network of %s", name)
		}
	}
	if now := visitsBody(t, "http://shop.test/reach.php"); now != reaches || strings.Contains(now, "refused") {
		t.Errorf("a site reaches %q, and before %q", now, reaches)
	}
	var asAfter statusAsked
	within(t, 5*time.Minute, "the new version has looked at everything", func() bool { asAfter = asksAsRoot(t); return len(asAfter.Unknown) == 0 })
	t.Logf("the new version says: exit code %d, %q", asAfter.code, asAfter.keys())
	for _, one := range asBefore.Problems {
		if !slices.Contains(asAfter.keys(), one.Key) {
			t.Logf("not there any more: %s: %s: %.300s", one.Key, one.Title, one.Text)
		}
	}
	if asAfter.code != asBefore.code || slices.ContainsFunc(asAfter.keys(), func(key string) bool { return !slices.Contains(asBefore.keys(), key) }) {
		t.Errorf("the update brings warnings: exit code %d and %q, before %d and %q: %s", asAfter.code, asAfter.keys(), asBefore.code, asBefore.keys(), asAfter.out)
	}
	var recommended []string
	for _, one := range asAfter.Server.Recommendations {
		recommended = append(recommended, one.Key)
	}
	if !slices.Contains(recommended, "open-sites") {
		t.Errorf("the panel recommends %q", recommended)
	}
	post(url.Values{"domain": {"new.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}})
	if !networkClosed(t, "new.test") {
		t.Error("a new site is open")
	}

	// 4. Backups.
	mustRun(t, "backup", "run")
	now := backups()
	for _, id := range kept {
		if !slices.Contains(now, id) && time.Now().UTC().YearDay() == day { // a new day takes the place of one
			t.Errorf("the backup %s has gone", id)
		}
	}
	for _, spec := range []api.SiteSpec{shop, deployed} {
		checkHealthy(t, spec)
	}
	if failed := output(t, "/usr/bin/systemctl", "list-units", "--state=failed", "--plain", "--no-legend"); failed != "" {
		t.Errorf("failed units:\n%s", failed)
	}
}

func visitsBody(t *testing.T, address string) string {
	t.Helper()
	return get(t, address).body
}

// echoSocket is a websocket that sends back each line, until the test ends.
func echoSocket(t *testing.T) http.HandlerFunc {
	ctx, end := context.WithCancel(context.Background())
	var open sync.WaitGroup
	t.Cleanup(func() {
		end()
		open.Wait()
	})
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		open.Go(func() {
			defer conn.Close()
			defer context.AfterFunc(ctx, func() { conn.Close() })()
			rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			rw.Flush()
			for {
				line, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				rw.WriteString("echo " + line)
				rw.Flush()
			}
		})
	}
}

// openedSocket is a websocket of a visitor.
type openedSocket struct {
	mu   sync.Mutex
	conn net.Conn
	from *bufio.Reader // an answer can come in several parts
}

func openSocket(t *testing.T, host string) *openedSocket {
	t.Helper()
	conn, err := net.Dial("tcp", "127.0.0.1:80")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n", host)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	s := &openedSocket{conn: conn, from: bufio.NewReader(conn)}
	header := ""
	for !strings.HasSuffix(header, "\r\n\r\n") {
		line, err := s.from.ReadString('\n')
		if header += line; err != nil {
			t.Fatalf("the websocket: %q, %v", header, err)
		}
	}
	if !strings.HasPrefix(header, "HTTP/1.1 101 ") {
		t.Fatalf("the websocket: %q", header)
	}
	return s
}

// says sends a line and wants it back. After an answer that is missing or wrong, the socket is closed, so that nobody waits for it again.
func (s *openedSocket) says(ctx context.Context, line string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer context.AfterFunc(ctx, func() { s.conn.Close() })()
	s.conn.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintln(s.conn, line)
	if got, err := s.from.ReadString('\n'); err != nil || got != "echo "+line+"\n" {
		s.conn.Close()
		return fmt.Sprintf("%q, %v", got, err)
	}
	return ""
}

// TestUpgradeFrom040WithAnUnreadSSHFile: the owner has changed a file of the SSH server and has not activated it. The update must
// not do that for him, and says so. His own access stays, and the sites have theirs again after his reload.
func TestUpgradeFrom040WithAnUnreadSSHFile(t *testing.T) {
	b, shop := shopOf040(t)
	key, public := newKey(t, "ola")
	applyKeys(t, shop, public)
	ola := visitorOf{t, clientIP(2), shop, key}
	adminKey, adminPublic := newKey(t, "me")
	appendTo(t, "/home/admin/.ssh/authorized_keys", adminPublic+"\n")
	gets := func(login func() (string, int)) func() bool {
		return func() bool { out, code := login(); return code == 0 && out == "in\n" }
	}
	site := gets(func() (string, int) { return ola.run("echo in") })
	admin := gets(func() (string, int) {
		out, err := sshClient(t, clientIP(3), "admin@"+serverIP, proof{key: adminKey}, "echo in").CombinedOutput()
		return string(out), exitCodeOf(t, err)
	})
	if !site() || !admin() {
		t.Fatal("nobody gets in before the update")
	}
	session, in, out := ola.session()
	const file = "/etc/ssh/sshd_config.d/99-own.conf"
	write(t, file, "MaxAuthTries 4\n")
	reloads := seen(t, shop)["reloads of sshd"]
	tab := siteAddress(t, b, "shop.test") + "/ssh"
	page := func() string { return b.get(t, tab).body }

	installDeb(t, newDeb)
	refused := becomes(3*time.Minute, func() bool { return !site() })
	t.Logf("SSH of the site after the update: refused %t", refused)
	if !refused {
		t.Error("the sites still get in, although nobody knows whether sshd has their rules")
	}
	if n := seen(t, shop)["reloads of sshd"]; n != reloads {
		t.Errorf("the update has activated the file of the owner: %d reloads", n-reloads)
	}
	if !admin() {
		t.Error("the owner does not get in")
	}
	if a := visits(t.Context(), "http://shop.test/", "shop", nil); a != "" {
		t.Errorf("the website: %s", a)
	}
	if !becomes(time.Minute, func() bool { return strings.Contains(page(), file) && strings.Contains(page(), "systemctl reload ssh") }) {
		t.Errorf("the tab SSH does not say why: %s", page())
	}
	asked := asksAsRoot(t)
	t.Logf("the status: %q", asked.keys())
	for _, key := range []string{"ssh-old-config", "ssh-sites"} {
		if !slices.Contains(asked.keys(), key) {
			t.Errorf("the status does not have %s: %s", key, asked.out)
		}
	}
	// Nobody knows how a session was let in while it is not certain that sshd has the rules, so those that are open end.
	io.WriteString(in, "echo goes on\nexit\n")
	if err := session.Wait(); err == nil || strings.Contains(out.String(), "goes on") {
		t.Errorf("the open session of a site that nobody may enter goes on: %v, %q", err, out.String())
	}

	output(t, "/usr/sbin/sshd", "-t")
	output(t, "/usr/bin/systemctl", "reload", "ssh") // what the tab says, once the files are right
	began := time.Now()
	within(t, 6*time.Minute, "the site gets in again", site)
	t.Logf("the site gets in again after %s", time.Since(began).Round(time.Second))
	if took := time.Since(began); took > 5*time.Minute+30*time.Second {
		t.Errorf("that took %s, and the notes say five minutes", took)
	}
	if !admin() {
		t.Error("the owner does not get in after his reload")
	}
	if !becomes(time.Minute, func() bool {
		asked = asksAsRoot(t)
		return !slices.Contains(asked.keys(), "ssh-old-config") && !slices.Contains(asked.keys(), "ssh-sites")
	}) {
		t.Errorf("the status still has %q: %s", asked.keys(), asked.out)
	}
}

// TestUpgradeFrom040WithKnownSSHRules: sshd and the agent were started after the panel had written the rules for sites, as with each
// restart of the server. So 0.4.0 has recorded that this sshd knows them, whatever file it has not read since. The site stays open
// over the update, and so does a session.
func TestUpgradeFrom040WithKnownSSHRules(t *testing.T) {
	_, shop := shopOf040(t)
	key, public := newKey(t, "ola")
	applyKeys(t, shop, public)
	ola := visitorOf{t, clientIP(2), shop, key}
	time.Sleep(12 * time.Second) // with less between the rules and the start, nobody can tell which came first
	output(t, "/usr/bin/systemctl", "restart", "ssh")
	output(t, "/usr/bin/systemctl", "restart", agentUnit)
	within(t, time.Minute, "0.4.0 has recorded the sshd that runs", func() bool {
		pid, err := os.Stat("/run/sshd.pid")
		return err == nil && strings.Contains(string(readOptional("/var/lib/simple-panel/sshd.json")), pid.ModTime().Format(time.RFC3339Nano))
	})
	within(t, 20*time.Second, "the site gets in after the restart of sshd", func() bool { return ola.enters(t.Context()) == "" })
	session, in, out := ola.session()
	io.WriteString(in, "echo first\n")
	within(t, 20*time.Second, "the open session answers", func() bool { return strings.Contains(out.String(), "first\n") })
	write(t, "/etc/ssh/sshd_config.d/99-own.conf", "MaxAuthTries 4\n")
	reloads := seen(t, shop)["reloads of sshd"]

	logins := startWatch(t, "a login over SSH", 2*time.Second, 0, func(ctx context.Context, _ int) string { return ola.enters(ctx) })
	installDeb(t, newDeb)
	within(t, 2*time.Minute, "the panel runs again", func() bool { return asksAsRoot(t).code != 2 })
	time.Sleep(6 * time.Minute) // the agent looks at it every five
	if n, wrong := logins.ends(t); len(wrong) > 0 || n < 100 {
		t.Errorf("%d of %d logins went wrong", len(wrong), n)
	}
	if n := seen(t, shop)["reloads of sshd"]; n != reloads {
		t.Errorf("the update has activated the file of the owner: %d reloads", n-reloads)
	}
	if asked := asksAsRoot(t); slices.Contains(asked.keys(), "ssh-sites") {
		t.Errorf("the status says that nobody gets in: %s", asked.out)
	}
	io.WriteString(in, "echo second\nexit\n")
	if err := session.Wait(); err != nil || !strings.Contains(out.String(), "second\n") {
		t.Errorf("the open session: %v, %q", err, out.String())
	}
}

// shopOf040 sets up a server with 0.4.0 and a site.
func shopOf040(t *testing.T) (*browser, api.SiteSpec) {
	t.Helper()
	b := setUpBy(t, "0.4.0")
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	shop := openSpec(t, "shop.test", setupPHP)
	put(t, shop, "public/index.php", "<?php echo 'shop';")
	return b, shop
}

func siteAddress(t *testing.T, b *browser, name string) string {
	t.Helper()
	list := b.get(t, "/sites").body
	m := regexp.MustCompile(`<a href="(/sites/\d+)">` + regexp.QuoteMeta(name) + `</a>`).FindStringSubmatch(list)
	if m == nil {
		t.Fatalf("the panel does not list %s", name)
	}
	return m[1]
}

// resticHere runs restic on the backups of this server.
func resticHere(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("/usr/bin/restic", append([]string{"-r", localRepo, "--no-cache"}, args...)...)
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+strings.TrimSpace(string(readOptional(localKey))), "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("restic %q: %v\n%s", args, err, out)
	}
	return string(out)
}

// savedHere returns the backups of a site, or of all if there is no name, the oldest first.
func savedHere(t *testing.T, name string) (ids []string) {
	t.Helper()
	args := []string{"snapshots", "--json"}
	if name != "" {
		args = append(args, "--host", name)
	}
	var all []struct {
		ID   string
		Time time.Time
	}
	if err := json.Unmarshal([]byte(resticHere(t, args...)), &all); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(all, func(a, b struct {
		ID   string
		Time time.Time
	}) int {
		return a.Time.Compare(b.Time)
	})
	for _, one := range all {
		ids = append(ids, one.ID)
	}
	return ids
}

// oldBackup makes a backup of some files of a site that is this many days old.
func oldBackup(t *testing.T, name string, days int) {
	t.Helper()
	resticHere(t, "backup", "--quiet", "--host", name, "--time", time.Now().UTC().AddDate(0, 0, -days).Format(time.DateTime), "/var/www/"+name+"/public")
}

// tries runs a command of the panel and returns what it says and its exit code.
func tries(t *testing.T, args ...string) (string, int) {
	t.Helper()
	out, err := exec.Command("/usr/bin/simple-panel", args...).CombinedOutput()
	code := exitCodeOf(t, err)
	t.Logf("simple-panel %s: exit code %d\n%s", strings.Join(args, " "), code, out)
	return string(out), code
}

const reachesSSH = `<?php echo @fsockopen('127.0.0.1', 22, $n, $e, 3) ? 'reached' : $e;`

// TestUpgradeFrom040AndBack holds what an owner has who installs 0.4.0 over the present version, which nobody should do: the
// websites, closed sites and their rules, the backups, and that the present version ends all of it. run.sh restarts the server in
// between.
func TestUpgradeFrom040AndBack(t *testing.T) {
	if exists(rebootFile)() {
		if err := os.Remove(rebootFile); err != nil {
			t.Fatal(err)
		}
		backAfterARestart(t)
		return
	}
	b := setUpBy(t, "0.4.0")
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"open.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	installDeb(t, newDeb)
	within(t, 2*time.Minute, "the panel runs again", func() bool { return asksAsRoot(t).code != 2 })
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"closed.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	for _, name := range []string{"open.test", "closed.test"} {
		put(t, openSpec(t, name, setupPHP), "public/index.php", reachesSSH)
	}
	mustRun(t, "backup", "run")
	mustRun(t, "backup", "retention", "--days", "3", "--weeks", "2", "--yes")
	// There are three newer days and two newer weeks, so the first two go with the next backup, unless nothing is deleted.
	for _, days := range []int{60, 40, 20, 2, 1} {
		oldBackup(t, "open.test", days)
	}

	installDeb(t, releasedDeb("0.4.0"))
	checkGoneBack(t, "after the step back")

	// If something removes the rules, nothing brings them back before the server starts again.
	output(t, nft, "flush", "ruleset")
	if becomes(70*time.Second, tableLoaded) {
		t.Error("something brings the rules back, and the documentation says that nothing does")
	}
	if got := visitsBody(t, "http://closed.test/"); got != "reached" {
		t.Errorf("without the rules, the closed site says %q", got)
	}
	write(t, rebootFile, "")
}

// checkGoneBack looks at the sites and the panel with 0.4.0 after the present version.
func checkGoneBack(t *testing.T, when string) {
	t.Helper()
	checkInstalled(t, "0.4.0")
	within(t, time.Minute, when+", the web interface has tried to start", func() bool { return property(t, serveUnit, "Result") == "exit-code" })
	if log := output(t, "/usr/bin/journalctl", "--boot", "--no-pager", "--output=cat", "--unit="+serveUnit); !strings.Contains(log, "newer than this program") {
		t.Errorf("%s, the web interface of 0.4.0 does not say why it does not start: %s", when, log)
	}
	for name, want := range map[string]string{"open.test": "reached", "closed.test": "Connection refused"} {
		got := ""
		if !becomes(30*time.Second, func() bool {
			a, err := request("http://"+name+"/", nil)
			got = a.body
			return err == nil && got == want
		}) {
			t.Errorf("%s, %s: a site says %q about a port of this server, want %q", when, name, got, want)
		}
	}
	waitActive(t, agentUnit)
}

func backAfterARestart(t *testing.T) {
	// The restart has emptied /run, and the clock is not certain at first: 0.5 deletes no old backup then.
	idleDailyApt(t)
	noNightlyBackup(t)
	outsideNetwork(t)
	waitForClock(t)
	checkGoneBack(t, "after a restart of the server")

	// Nothing deletes an old backup any more.
	before := savedHere(t, "")
	out, code := tries(t, "backup", "run")
	now := savedHere(t, "")
	for _, id := range before {
		if !slices.Contains(now, id) {
			t.Errorf("0.4.0 has deleted the backup %s", id)
		}
	}
	if len(now) <= len(before) {
		t.Errorf("no new backup was made: exit code %d, %s", code, out)
	}

	// The backups of the present version.
	open, closed := savedHere(t, "open.test"), savedHere(t, "closed.test")
	deleteWithoutLog(t, "closed.test")
	if out, code := tries(t, "backup", "restore", "--site", "closed.test", "--snapshot", closed[0], "--from", "local"); code == 0 || exists("/etc/simple-panel/sites/closed.test.json")() {
		t.Errorf("0.4.0 restores a closed site: %s", out)
	}
	deleteWithoutLog(t, "open.test")
	afterRestoreBackup(t)
	if out, code := tries(t, "backup", "restore", "--site", "open.test", "--snapshot", open[5], "--from", "local"); code != 0 {
		t.Errorf("0.4.0 does not restore an open site: %s", out)
	}
	// It has a new number, and 0.4.0 does not know that the rules take a site for closed that is not in their list.
	if got := visitsBody(t, "http://open.test/"); got != "Connection refused" || amongOpen(t, "open.test") {
		t.Errorf("the open site after its restore: %q, in the list of the open ones: %t", got, amongOpen(t, "open.test"))
	}

	// The present version again: it goes on where it was.
	installDeb(t, newDeb)
	within(t, 2*time.Minute, "the panel runs again", func() bool {
		return property(t, serveUnit, "ActiveState") == "active" && property(t, serveUnit, "Result") == "success" && asksAsRoot(t).code != 2
	})
	if !becomes(time.Minute, func() bool { return amongOpen(t, "open.test") && visitsBody(t, "http://open.test/") == "reached" }) {
		t.Error("the open site is still closed with the present version")
	}
	afterRestoreBackup(t)
	if out, code := tries(t, "backup", "restore", "--site", "closed.test", "--snapshot", closed[0], "--from", "local"); code != 0 {
		t.Fatalf("the present version does not restore it either: %s", out)
	}
	if got := visitsBody(t, "http://closed.test/"); got != "Connection refused" || !networkClosed(t, "closed.test") {
		t.Errorf("the closed site after its restore: %q", got)
	}
	afterRestoreBackup(t)
	made := savedHere(t, "open.test")
	said, code := tries(t, "backup", "run")
	if code == 0 && strings.Contains(said, "The expired backups of open.test stay for now") { // something was at work on the site just then
		said, code = tries(t, "backup", "run")
	}
	if left := savedHere(t, "open.test"); code != 0 || slices.Contains(made, left[len(left)-1]) {
		t.Errorf("the present version makes no new backup: exit code %d, %s", code, said)
	}
	if left := savedHere(t, "open.test"); slices.Contains(left, open[0]) || slices.Contains(left, open[1]) {
		t.Errorf("the old backups stay: %s", said)
	}
}

// deleteWithoutLog deletes a site with 0.4.0, which cannot open the audit log of a later version, and says so.
func deleteWithoutLog(t *testing.T, name string) {
	t.Helper()
	if out, code := tries(t, "site", "delete", name, "--yes", "--without-backup"); code != 0 || !strings.Contains(out, "not in the audit log") {
		t.Errorf("%s is deleted with exit code %d: %s", name, code, out)
	}
}

// amongOpen reports whether the rules that are loaded know a site as an open one.
func amongOpen(t *testing.T, name string) bool {
	t.Helper()
	info, err := os.Stat("/var/www/" + name)
	if err != nil {
		t.Fatal(err)
	}
	uid := strconv.Itoa(int(info.Sys().(*syscall.Stat_t).Uid))
	set := output(t, nft, "list", "set", "inet", "simple_panel", "open")
	return regexp.MustCompile(`\b` + uid + `\b`).MatchString(set)
}
