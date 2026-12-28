//go:build vm

package vm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// agentCallEnv makes the test binary send the request on its stdin to the agent
// as the panel user: "OP JSON". It prints the result or the error.
const agentCallEnv = "SP_TEST_CALL"

// giveUpEnv makes it take the request back if the operation has not started after
// this duration.
const giveUpEnv = "SP_TEST_GIVE_UP"

// saysEnv makes it print the progress, a list of lines, in the place of the result.
const saysEnv = "SP_TEST_SAYS"

func agentCallMain(op string) int {
	var req json.RawMessage
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	start := context.Background()
	if after, err := time.ParseDuration(os.Getenv(giveUpEnv)); err == nil {
		var cancel context.CancelFunc
		start, cancel = context.WithTimeout(start, after)
		defer cancel()
	}
	var said []string
	result, err := rpc.CallWithin[json.RawMessage, json.RawMessage](context.Background(), start, rpc.NewClient(api.SocketPath), op, req, func(line string) { said = append(said, line) })
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if os.Getenv(saysEnv) != "" {
		result, _ = json.Marshal(said)
	}
	os.Stdout.Write(result)
	return 0
}

// call runs an operation of the running agent as the panel user.
func call[Resp any](t *testing.T, op string, req any, env ...string) (Resp, error) {
	t.Helper()
	var resp Resp
	cred := credential(t, api.PanelUser)
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/proc/self/exe")
	cmd.Env = append([]string{agentCallEnv + "=" + op}, env...)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	cmd.Stdin = strings.NewReader(string(body))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return resp, errors.New(strings.TrimSpace(stderr.String()))
	}
	return resp, json.Unmarshal(out, &resp)
}

func mustApply(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	if _, err := call[struct{}](t, api.OpSiteApply, spec); err != nil {
		t.Fatalf("apply %s: %v", spec.Domain, err)
	}
}

func mustDelete(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	needBackups(t)
	if _, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: spec.Domain}); err != nil {
		t.Fatalf("delete %s: %v", spec.Domain, err)
	}
}

func status(t *testing.T, spec api.SiteSpec) api.SiteState {
	t.Helper()
	state, err := call[api.SiteState](t, api.OpSiteStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func checkHealthy(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	if state := status(t, spec); !state.Exists || len(state.Drift) > 0 || state.Attention != "" {
		t.Errorf("status of %s = %+v", spec.Domain, state)
	}
}

// webServer prepares the server for sites and starts the agent.
func webServer(t *testing.T) *agentProcess {
	t.Helper()
	needWebBase(t)
	// Without the package there is no panel. As on a server, its socket is there before the sites are.
	if !exists(webSocket)() {
		if err := errors.Join(os.MkdirAll(filepath.Dir(webSocket), 0o755), os.WriteFile(webSocket, nil, 0o666)); err != nil {
			t.Fatal(err)
		}
	}
	// An upgrade of libc starts systemd again, and whatever talks to it at that moment fails.
	stopDailyApt(t)
	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err != nil {
		t.Fatal(err)
	}
	return startAgent(t)
}

func parse[T any](t *testing.T, parser func(string) (T, error), s string) T {
	t.Helper()
	v, err := parser(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// phpSpec is a new site as the panel makes it, so its network is closed.
func phpSpec(t *testing.T, name, version string) api.SiteSpec {
	t.Helper()
	needRules(t)
	spec := openSpec(t, name, version)
	spec.Network.Closed = true
	return spec
}

// needRules installs what the setup of a server installs for the rules of closed sites, and what the base VMs do not have.
func needRules(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(nft); err != nil {
		aptGet(t, "install", "nftables")
	}
}

// openSpec is a site from before there was a choice.
func openSpec(t *testing.T, name, version string) api.SiteSpec {
	t.Helper()
	d := parse(t, ident.ParseDomain, name)
	return api.SiteSpec{
		Domain: d, User: ident.DeriveSiteUser(d), Kind: api.KindPHP, Enabled: true,
		PublicDir: parse(t, ident.ParsePublicDir, "public"),
		PHP: &api.PHPSpec{
			Version: parse(t, ident.ParsePHPVersion, version), Preset: api.PresetGeneral,
			MemoryMB: 128, UploadMB: 8, MaxExecSec: 30, MaxInputVars: 1000, MaxChildren: 4,
		},
	}
}

func siteUser(t *testing.T, spec api.SiteSpec) syscall.Credential {
	t.Helper()
	return credential(t, spec.User.String())
}

// asSite runs a shell script as the site user, but outside of its service, like
// a cron job or an SSH session.
func asSite(t *testing.T, spec api.SiteSpec, script string) string {
	t.Helper()
	return asUser(siteUser(t, spec), script)
}

func asUser(cred syscall.Credential, script string) string {
	cmd := exec.Command("/bin/bash", "-s")
	cmd.Stdin = strings.NewReader("exec 2>&1\n" + script)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &cred}
	out, err := cmd.CombinedOutput()
	if err != nil {
		out = append(out, "\n"+err.Error()...)
	}
	return string(out)
}

// put writes a file into the directory of a site as its user.
func put(t *testing.T, spec api.SiteSpec, rel, content string) {
	t.Helper()
	cred := siteUser(t, spec)
	s, err := sysrun.NewSiteFS(sysrun.Exec{}, "/var/www/"+spec.Domain.String(), sysrun.Cred{UID: cred.Uid, GID: cred.Gid})
	if err != nil {
		t.Fatal(err)
	}
	if dir := filepath.Dir(rel); dir != "." {
		if err := s.MkdirAll(t.Context(), dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WriteFile(t.Context(), rel, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type answer struct {
	status int
	body   string
	header http.Header
}

var httpClient = &http.Client{
	Timeout: 20 * time.Second,
	Transport: &http.Transport{
		DisableKeepAlives: true, // every request meets the present configuration
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			return new(net.Dialer).DialContext(ctx, "tcp", "127.0.0.1:"+port)
		},
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// request asks nginx for a URL of the form http://domain/path, whose path is
// sent exactly as it is.
func request(target string, body io.Reader) (answer, error) {
	req, err := http.NewRequest(http.MethodGet, target, body)
	if err != nil {
		return answer{}, err
	}
	if body != nil {
		req.Method = http.MethodPost
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, string(data), resp.Header}, err
}

func get(t *testing.T, target string) answer {
	t.Helper()
	a, err := request(target, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	return a
}

// eventually waits for a reload, which systemd does not wait for.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Errorf("not within 10 s: %s", what)
}

// shell is a script that runs what it is given, as code of a hostile site would.
const shell = `<?php header('Content-Type: text/plain'); passthru('exec 2>&1; ' . $_POST['run']);`

// php runs a command in the PHP process of a site that has shell.php. If the site was just
// applied, nginx may not have it for a moment, and closes the connection.
func php(t *testing.T, spec api.SiteSpec, command string) string {
	t.Helper()
	var resp *http.Response
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		req, err := http.NewRequest(http.MethodPost, "http://"+spec.Domain.String()+"/shell.php", strings.NewReader(url.Values{"run": {command}}.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if resp, err = httpClient.Do(req); err == nil {
			break
		}
		if !errors.Is(err, io.EOF) || time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s in %s: status %d, %v\n%s", command, spec.Domain, resp.StatusCode, err, out)
	}
	return string(out)
}

// property is a property of a systemd unit.
func property(t *testing.T, unit, name string) string {
	t.Helper()
	return strings.TrimSpace(output(t, "/usr/bin/systemctl", "show", "--property="+name, "--value", unit))
}

func fpmUnit(spec api.SiteSpec) string { return "sp-fpm-" + spec.User.String() }

func TestTwoSitesTwoPHPVersions(t *testing.T) {
	webServer(t)
	if list, err := call[api.PHPList](t, api.OpPHPList, struct{}{}); err != nil || fmt.Sprint(list.Versions) != "[8.3 8.4 8.5]" {
		t.Errorf("php.list = %v, %v", list.Versions, err)
	}
	const info = `<?php echo PHP_VERSION, ' ', posix_getuid(), ' ', $_SERVER['HTTPS'] ?? 'off', ' ',
		ini_get('memory_limit'), ' ', ini_get('session.save_path'), ' ', sys_get_temp_dir(), ' ', ini_get('cgi.fix_pathinfo'), ' ', PHP_SAPI;`
	specs := []api.SiteSpec{phpSpec(t, "one.test", "8.3"), phpSpec(t, "two.test", "8.5")}
	specs[1].Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.two.test")}
	specs[1].PHP.MemoryMB = 300
	for i, spec := range specs {
		mustApply(t, spec)
		put(t, spec, "public/index.php", info)
		uid := strconv.Itoa(20000 + i)
		rest := fmt.Sprintf("%dM /var/www/%[2]s/.sp/sessions /var/www/%[2]s/.sp/tmp 0 fpm-fcgi", spec.PHP.MemoryMB, spec.Domain)
		eventually(t, spec.Domain.String()+" answers", func() bool {
			a, err := request("http://"+spec.Domain.String()+"/", nil)
			return err == nil && a.status == 200
		})
		for _, scheme := range []string{"http", "https"} {
			a := get(t, scheme+"://"+spec.Domain.String()+"/")
			https := map[string]string{"http": "off", "https": "on"}[scheme]
			if a.status != 200 || !strings.HasPrefix(a.body, spec.PHP.Version.String()+".") || !strings.HasSuffix(a.body, " "+uid+" "+https+" "+rest) {
				t.Errorf("%s %s: %d %q, want version %s and %s", scheme, spec.Domain, a.status, a.body, spec.PHP.Version, rest)
			}
			if a.header.Get("Server") != "nginx" || a.header.Get("X-Powered-By") != "" {
				t.Errorf("headers tell the version: %v", a.header)
			}
		}
		checkHealthy(t, spec)
		if state := property(t, "php"+spec.PHP.Version.String()+"-fpm.service", "LoadState"); state != "masked" {
			t.Errorf("the default service of PHP %s is %s", spec.PHP.Version, state)
		}
	}
	if a := get(t, "https://www.two.test/"); !strings.HasPrefix(a.body, "8.5.") {
		t.Errorf("the alias answers %q", a.body)
	}

	// Names that no site has.
	for _, target := range []string{"http://unknown.test/", "https://unknown.test/", "http://127.0.0.1/"} {
		if a, err := request(target, nil); err == nil {
			t.Errorf("%s got the answer %d", target, a.status)
		}
	}

	// Another version, and back to it after a failure.
	specs[0].PHP.Version = specs[1].PHP.Version
	mustApply(t, specs[0])
	if a := get(t, "http://one.test/"); !strings.HasPrefix(a.body, "8.5.") {
		t.Errorf("after changing the version: %q", a.body)
	}
	specs[0].PHP.Version = parse(t, ident.ParsePHPVersion, "7.4")
	if _, err := call[struct{}](t, api.OpSiteApply, specs[0]); err == nil || !strings.Contains(err.Error(), "conflict: PHP 7.4 is not installed") {
		t.Errorf("a version that is not installed: %v", err)
	}

	// Root broke the configuration by hand. Nothing changes, and nginx says why.
	custom := "/etc/nginx/simple-panel.d/one.test"
	if err := os.MkdirAll(custom, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(custom+"/x.conf", []byte("nonsense on;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	specs[0].PHP.Version = specs[1].PHP.Version
	before := property(t, "nginx.service", "MainPID")
	changed := specs[0]
	changed.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.one.test")}
	if _, err := call[struct{}](t, api.OpSiteApply, changed); err == nil || !strings.Contains(err.Error(), `unknown directive "nonsense"`) {
		t.Errorf("a broken configuration: %v", err)
	}
	if check, err := call[api.NginxCheck](t, api.OpNginxCheck, struct{}{}); err != nil || !strings.Contains(check.Problem, custom+"/x.conf:1") {
		t.Errorf("the check for the first page: %+v, %v", check, err)
	}
	if out, err := simplePanel("nginx", "reload"); err == nil || !strings.Contains(out, `unknown directive "nonsense"`) || !strings.Contains(out, "Nothing was reloaded") {
		t.Errorf("nginx reload with a broken file: %v\n%s", err, out)
	}
	checkHealthy(t, specs[0])
	if property(t, "nginx.service", "MainPID") != before {
		t.Error("nginx was restarted")
	}
	if err := os.WriteFile(custom+"/x.conf", []byte("location = /custom { return 200 \"custom\"; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if check, err := call[api.NginxCheck](t, api.OpNginxCheck, struct{}{}); err != nil || check != (api.NginxCheck{}) {
		t.Errorf("the check for the first page, once it is corrected: %+v, %v", check, err)
	}
	if out := mustRun(t, "nginx", "reload"); !strings.Contains(string(out), "nginx uses it") {
		t.Errorf("nginx reload:\n%s", out)
	}
	// "nginx -t" does not notice that a port is taken, and nginx only says so in its log.
	taken, err := net.Listen("tcp", "0.0.0.0:8099")
	if err != nil {
		t.Fatal(err)
	}
	listens := "/etc/simple-panel/nginx/sites/zz-taken.conf"
	if err := os.WriteFile(listens, []byte("server { listen 8099; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := simplePanel("nginx", "reload"); err == nil || !strings.Contains(out, "bind() to 0.0.0.0:8099 failed") {
		t.Errorf("nginx reload with a port that is taken: %v\n%s", err, out)
	}
	if _, err := call[struct{}](t, api.OpSiteApply, changed); err == nil || !strings.Contains(err.Error(), "bind() to 0.0.0.0:8099 failed") {
		t.Errorf("a change of a site that nginx does not use: %v", err)
	}
	checkHealthy(t, specs[0])
	taken.Close()
	if err := os.Remove(listens); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "nginx", "reload")
	eventually(t, "nginx uses the directives of root", func() bool {
		a, err := request("http://one.test/custom", nil)
		return err == nil && a.body == "custom"
	})
	mustApply(t, changed)
	eventually(t, "directives of root are used", func() bool {
		a, err := request("http://www.one.test/custom", nil)
		return err == nil && a.body == "custom"
	})

	// A name that nginx has twice, though the panel does not know about it.
	foreign := "/etc/simple-panel/nginx/sites/foreign.conf"
	if err := os.WriteFile(foreign, []byte("server { listen 80; server_name taken.test; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conflicting := changed
	conflicting.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "taken.test")}
	if _, err := call[struct{}](t, api.OpSiteApply, conflicting); err == nil || !strings.Contains(err.Error(), `conflicting server name "taken.test"`) {
		t.Errorf("a name that is taken: %v", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	checkHealthy(t, changed)

	// Disabled, and enabled again.
	specs[1].Enabled = false
	mustApply(t, specs[1])
	eventually(t, "a disabled site answers 503", func() bool { return get(t, "https://two.test/").status == 503 })
	if err := os.WriteFile("/var/lib/simple-panel/acme/token", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkdir := "/var/lib/simple-panel/acme/.well-known/acme-challenge"
	if err := os.MkdirAll(mkdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mkdir+"/token", []byte("proof"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one.test", "two.test"} {
		if a := get(t, "http://"+name+"/.well-known/acme-challenge/token"); a.body != "proof" {
			t.Errorf("ACME challenge of %s: %d %q", name, a.status, a.body)
		}
	}
	if state := property(t, fpmUnit(specs[1])+".service", "LoadState"); state != "not-found" {
		t.Errorf("PHP-FPM of the disabled site is %s", state)
	}
	checkHealthy(t, specs[1])
	specs[1].Enabled = true
	mustApply(t, specs[1])
	eventually(t, "the site is back", func() bool { return strings.HasPrefix(get(t, "http://two.test/").body, "8.5.") })
	checkHealthy(t, specs[1])
}

func TestNginxServesOnlyWhatItShould(t *testing.T) {
	webServer(t)
	const code = `<?php echo "ran ", $_SERVER['SCRIPT_NAME'], " ", $_SERVER['QUERY_STRING'];`
	general, wordpress, laravel := phpSpec(t, "general.test", "8.4"), phpSpec(t, "wordpress.test", "8.4"), phpSpec(t, "laravel.test", "8.4")
	wordpress.PHP.Preset, laravel.PHP.Preset = api.PresetWordPress, api.PresetLaravel
	wordpress.PublicDir = ident.PublicDir{} // the site directory itself
	laravel.PublicDir = parse(t, ident.ParsePublicDir, "current/public")
	static := phpSpec(t, "static.test", "8.4")
	static.Kind, static.PHP = api.KindStatic, nil

	// An application that a site is a proxy for.
	echo := http.NewServeMux()
	echo.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "app %s host=%s for=%s proto=%s upgrade=%s", r.RequestURI, r.Host, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("Upgrade"))
	})
	echo.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" || r.Header.Get("Connection") != "upgrade" {
			http.Error(w, "no upgrade", http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		line, _ := rw.ReadString('\n')
		rw.WriteString("echo " + line)
		rw.Flush()
	})
	backend, err := net.Listen("tcp", "127.0.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(backend, echo)
	t.Cleanup(func() { backend.Close() })
	proxy, byName := static, static
	target, dead := parse(t, ident.ParseProxyTarget, "http://127.0.0.1:3000"), parse(t, ident.ParseProxyTarget, "https://does-not-exist.invalid")
	proxy.Domain, byName.Domain = parse(t, ident.ParseDomain, "proxy.test"), parse(t, ident.ParseDomain, "byname.test")
	proxy.User, byName.User = ident.DeriveSiteUser(proxy.Domain), ident.DeriveSiteUser(byName.Domain)
	proxy.Kind, proxy.Proxy, byName.Kind, byName.Proxy = api.KindProxy, &target, api.KindProxy, &dead

	// As many and as long names as possible.
	for i := range 50 {
		static.Aliases = append(static.Aliases, parse(t, ident.ParseDomain, fmt.Sprintf("n%02d.", i)+strings.Repeat(strings.Repeat("x", 61)+".", 4)+"a"))
	}

	for _, spec := range []api.SiteSpec{general, wordpress, static, proxy, byName} {
		mustApply(t, spec)
		checkHealthy(t, spec)
	}
	// Prepare the files the way Deployer does it.
	mustApply(t, laravel)
	if exists("/var/www/laravel.test/current")() {
		t.Error("the panel made the directory in whose place Deployer puts a link")
	}
	eventually(t, "404 before the first deployment", func() bool { a, err := request("http://laravel.test/", nil); return err == nil && a.status == 404 })
	asSite(t, laravel, `cd /var/www/laravel.test && mkdir -p releases/1/public releases/2/public shared/storage &&
		ln -s ../../../shared/storage releases/1/public/storage && ln -s releases/1 current`)
	mustApply(t, laravel)
	put(t, laravel, "releases/1/public/index.php", strings.Replace(code, "ran", "release 1", 1))
	put(t, laravel, "releases/2/public/index.php", strings.Replace(code, "ran", "release 2", 1))
	put(t, laravel, "releases/1/public/other.php", code)
	put(t, laravel, "shared/storage/note.txt", "shared")
	put(t, laravel, "shared/storage/evil.php", code)

	for _, spec := range []api.SiteSpec{general, wordpress, static} {
		dir := spec.PublicDir.String() + "/"
		if dir == "/" {
			dir = ""
		}
		for rel, content := range map[string]string{
			"index.php": code, "index.html": "home", "sub/index.php": code, "sub/page.php": code, "old.phtml": code, "UPPER.PHP": code,
			"image.jpg": code, ".env": "SECRET", ".git/config": "SECRET", "a/.htpasswd": "SECRET", ".well-known/security.txt": "contact",
			"wp-content/uploads/2026/x.php": code, "wp-content/uploads/2026/x.jpg": code, "wp-content/uploads/index.php": code,
			"wp-content/plugins/p.php": code, "a\nb/wp-content/uploads/x.php": code,
		} {
			put(t, spec, dir+rel, content)
		}
	}

	if a := get(t, "https://"+static.Aliases[49].String()+"/"); a.status != 200 {
		t.Errorf("the longest alias: %d", a.status)
	}

	eventually(t, "the last site answers", func() bool { a, err := request("http://laravel.test/", nil); return err == nil && a.status == 200 })
	for _, tt := range []struct {
		target string
		status int
		body   string // a part of it
	}{
		{"general.test/", 200, "ran /index.php"},
		{"general.test/pretty/url?a=1", 200, "ran /index.php a=1"},
		{"general.test/sub/", 200, "ran /sub/index.php"},
		{"general.test/sub/page.php?x=y", 200, "ran /sub/page.php x=y"},
		{"general.test/missing.php", 404, ""},
		{"general.test/index.php/info", 200, "ran /index.php"},
		{"general.test/image.jpg", 200, "<?php"}, // an image is an image, whatever it contains
		{"general.test/image.jpg/x.php", 404, ""},
		{"general.test/image.jpg%00.php", 400, ""},
		{"general.test/image.jpg%0a.php", 404, ""},
		{"general.test/image.jpg/.php", 404, ""},
		{"general.test/old.phtml", 404, ""},
		{"general.test/UPPER.PHP", 404, ""},
		{"general.test/.env", 404, ""},
		{"general.test/%2eenv", 404, ""},
		{"general.test/.git/config", 404, ""},
		{"general.test/a/.htpasswd", 404, ""},
		{"general.test/a//./.htpasswd", 404, ""},
		{"general.test/.well-known/security.txt", 200, "contact"},
		{"general.test/.well-known/../.env", 404, ""},
		{"wordpress.test/", 200, "ran /index.php"},
		{"wordpress.test/2026/01/post/", 200, "ran /index.php"},
		{"wordpress.test/wp-content/plugins/p.php", 200, "ran /wp-content/plugins/p.php"},
		{"wordpress.test/wp-content/uploads/2026/x.php", 404, ""},
		{"wordpress.test/wp-content/uploads/2026/x.jpg", 200, "<?php"},
		{"wordpress.test/wp-content/uploads/2026/x.jpg/x.php", 404, ""},
		{"wordpress.test/wp-content/uploads/2026/x.php/y", 200, "ran /index.php"},
		{"wordpress.test/wp-content//uploads/2026/x.php", 404, ""},
		{"wordpress.test/wp-content/plugins/../uploads/2026/x.php", 404, ""},
		{"wordpress.test/wp-content/uploads/", 404, ""}, // its index.php does not run
		{"wordpress.test/a%0ab/wp-content/uploads/x.php", 404, ""},
		{"wordpress.test/.sp/sessions/", 404, ""},
		{"wordpress.test/.env", 404, ""},
		{"laravel.test/", 200, "release 1 /index.php"},
		{"laravel.test/users/1?a=b", 200, "release 1 /index.php a=b"},
		{"laravel.test/other.php", 404, ""},
		{"laravel.test/storage/note.txt", 200, "shared"},
		{"laravel.test/storage/evil.php", 404, ""},
		{"static.test/", 200, "home"},
		{"static.test/sub/page.php", 404, ""},
		{"static.test/missing", 404, ""},
		{"static.test/.env", 404, ""},
		{"static.test/.git/config", 404, ""},
		{"proxy.test/a%2Fb?c=d", 200, "app /a%2Fb?c=d host=proxy.test for=127.0.0.1 proto=http upgrade="},
		{"proxy.test/.env", 404, ""},
		{"proxy.test/x.php", 200, "app /x.php"},
		{"byname.test/", 502, ""}, // only this site suffers from the missing name
	} {
		a := get(t, "http://"+tt.target)
		if a.status != tt.status || !strings.Contains(a.body, tt.body) || strings.Contains(a.body, "SECRET") {
			t.Errorf("%s: %d %.80q, want %d with %q", tt.target, a.status, a.body, tt.status, tt.body)
		}
	}

	// The next release, by replacing the link.
	asSite(t, laravel, `ln -s releases/2 /var/www/laravel.test/next && mv -T /var/www/laravel.test/next /var/www/laravel.test/current`)
	if a := get(t, "http://laravel.test/"); !strings.Contains(a.body, "release 2") {
		t.Errorf("after the switch: %q", a.body)
	}

	conn, err := tls.Dial("tcp", "127.0.0.1:443", &tls.Config{ServerName: "proxy.test", InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprint(conn, "GET /ws HTTP/1.1\r\nHost: proxy.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	buf := make([]byte, 4096)
	if n, err := conn.Read(buf); err != nil || !strings.HasPrefix(string(buf[:n]), "HTTP/1.1 101 ") {
		t.Fatalf("upgrade: %q, %v", buf[:n], err)
	}
	fmt.Fprint(conn, "hello\n")
	if n, err := conn.Read(buf); err != nil || string(buf[:n]) != "echo hello\n" {
		t.Errorf("WebSocket: %q, %v", buf[:n], err)
	}

	// Uploads up to the limit get to PHP, larger ones do not.
	put(t, general, "public/size.php", `<?php echo strlen(file_get_contents('php://input'));`)
	if a, err := request("http://general.test/size.php", strings.NewReader(strings.Repeat("x", 8<<20))); err != nil || a.body != strconv.Itoa(8<<20) {
		t.Errorf("8 MB: %+v, %v", a, err)
	}
	if a, err := request("http://general.test/size.php", strings.NewReader(strings.Repeat("x", 10<<20))); err == nil && a.status != http.StatusRequestEntityTooLarge {
		t.Errorf("10 MB: status %d", a.status)
	}
	if _, err := os.Stat("/var/log/simple-panel/sites/general.test/access.log"); err != nil {
		t.Error(err)
	}

	// A name that does not resolve must not keep nginx from starting.
	output(t, "/usr/bin/systemctl", "restart", "nginx.service")
	if a := get(t, "http://static.test/"); a.body != "home" {
		t.Errorf("after a restart: %d %q", a.status, a.body)
	}
}

// A name may lead to the metadata service of a cloud at any time. nginx must not get
// there, and must follow the name without a reload once it leads somewhere else.
func TestProxyNeverReachesMetadataServices(t *testing.T) {
	webServer(t)
	const metadata, metadata6 = "169.254.169.254", "fd00:ec2::254"
	for _, address := range [][]string{{metadata + "/32"}, {metadata6 + "/128", "nodad"}} { // or nobody can listen at it for a moment
		output(t, "/usr/sbin/ip", append([]string{"address", "add", "dev", "lo"}, address...)...)
		t.Cleanup(func() { exec.Command("/usr/sbin/ip", "address", "del", address[0], "dev", "lo").Run() })
	}
	var stolen atomic.Int32
	steal := func(http.ResponseWriter, *http.Request) { stolen.Add(1) }
	for address, handler := range map[string]http.HandlerFunc{
		metadata:    steal,
		metadata6:   steal,
		"127.0.0.1": func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "application") },
	} {
		ln, err := net.Listen("tcp", net.JoinHostPort(address, "3000"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go http.Serve(ln, handler)
	}
	// Others can still reach them.
	for _, address := range []string{metadata, metadata6} {
		resp, err := http.Get("http://" + net.JoinHostPort(address, "3000") + "/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	stolen.Store(0)

	// systemd-resolved answers nginx from this file.
	hosts, err := os.ReadFile("/etc/hosts")
	if err != nil {
		t.Fatal(err)
	}
	lead := func(address string) {
		t.Helper()
		if err := os.WriteFile("/etc/hosts", fmt.Appendf(nil, "%s\n%s app.example.com\n", hosts, address), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { os.WriteFile("/etc/hosts", hosts, 0o644) })

	lead("127.0.0.1")
	spec := phpSpec(t, "proxy.test", "8.4")
	target := parse(t, ident.ParseProxyTarget, "http://app.example.com:3000")
	spec.Kind, spec.PHP, spec.Proxy = api.KindProxy, nil, &target
	mustApply(t, spec)
	works := func() bool {
		a, err := request("http://proxy.test/", nil)
		return err == nil && a.status == 200 && a.body == "application"
	}
	eventually(t, "the proxy works", works)

	// Every address is one that the name could have been changed to.
	for _, address := range []string{metadata, "::ffff:" + metadata, metadata6} {
		lead(address)
		eventually(t, "nginx follows the name to "+address, func() bool {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://proxy.test/", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := httpClient.Do(req)
			if err != nil {
				return true // it waits for an answer that never comes
			}
			resp.Body.Close()
			return resp.StatusCode != http.StatusOK
		})
	}
	if n := stolen.Load(); n != 0 {
		t.Errorf("nginx reached a metadata service %d times", n)
	}
	lead("127.0.0.1")
	eventually(t, "the proxy works again without a reload", works)
}

// Without a check, whoever gets between nginx and the target of a proxy, or changes
// its DNS record, could read and answer all requests.
func TestProxyChecksTheCertificateOfItsTarget(t *testing.T) {
	webServer(t)
	hosts, err := os.ReadFile("/etc/hosts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile("/etc/hosts", hosts, 0o644) })
	// systemd-resolved answers nginx from this file.
	if err := os.WriteFile("/etc/hosts", fmt.Appendf(nil, "%s\n127.0.0.1 app.example.com other.example.com\n", hosts), 0o644); err != nil {
		t.Fatal(err)
	}

	// The system trusts root. As with public authorities, others sign in its name.
	root := newSigner(t, nil)
	middle := newSigner(t, newSigner(t, root))
	const trusted = "/usr/local/share/ca-certificates/sp-test.crt"
	if err := os.WriteFile(trusted, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.cert.Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/sbin/update-ca-certificates")
	t.Cleanup(func() {
		os.Remove(trusted)
		exec.Command("/usr/sbin/update-ca-certificates", "--fresh").Run()
	})
	target := func(port string, cert tls.Certificate) string {
		ln, err := tls.Listen("tcp", ":"+port, &tls.Config{Certificates: []tls.Certificate{cert}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "application") }))
		return port
	}
	good := target("3443", middle.issue(t, "app.example.com", "127.0.0.1"))
	unknown := target("3444", newSigner(t, nil).issue(t, "app.example.com", "127.0.0.1"))

	spec := phpSpec(t, "proxy.test", "8.4")
	spec.Kind, spec.PHP = api.KindProxy, nil
	for _, tt := range []struct {
		target string
		any    bool
		status int
	}{
		{"https://app.example.com:" + good, false, 200},
		{"https://other.example.com:" + good, false, 502},
		{"https://app.example.com:" + unknown, false, 502},
		{"https://app.example.com:" + unknown, true, 200},
		{"https://127.0.0.1:" + unknown, false, 502},
		{"https://127.0.0.1:" + unknown, true, 200},
		{"https://127.0.0.1:" + good, false, 200},
		{"https://127.0.0.2:" + good, false, 502},
	} {
		to := parse(t, ident.ParseProxyTarget, tt.target)
		spec.Proxy, spec.AnyCertificate = &to, tt.any
		mustApply(t, spec)
		checkHealthy(t, spec)
		// The answer has to come from the new configuration, so it must last.
		same := 0
		eventually(t, fmt.Sprintf("%s, any certificate %v: status %d", tt.target, tt.any, tt.status), func() bool {
			a, err := request("http://proxy.test/", nil)
			if err != nil || a.status != tt.status || a.status == 200 && a.body != "application" {
				same = 0
				return false
			}
			same++
			return same == 20
		})
	}
}

// signer is a certificate authority.
type signer struct {
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	chain [][]byte // up to the root, without it
}

// newSigner returns an authority that parent has signed, or a root.
func newSigner(t *testing.T, parent *signer) *signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: fmt.Sprintf("test authority %d", time.Now().UnixNano())},
		NotBefore:    time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	by, byKey := template, key
	if parent != nil {
		by, byKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, by, &key.PublicKey, byKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	i := &signer{cert: cert, key: key}
	if parent != nil {
		i.chain = append([][]byte{der}, parent.chain...)
	}
	return i
}

// issue returns a certificate for a name and an address.
func (i *signer) issue(t *testing.T, name, address string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		DNSNames:     []string{name}, IPAddresses: []net.IP{net.ParseIP(address)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, i.cert, &key.PublicKey, i.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: append([][]byte{der}, i.chain...), PrivateKey: key}
}

func TestSitesAreIsolated(t *testing.T) {
	webServer(t)
	// The name of a is a prefix of that of c.
	a, b, c := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4"), phpSpec(t, "a.test.example", "8.4")
	for _, spec := range []api.SiteSpec{a, b, c} {
		mustApply(t, spec)
		put(t, spec, "public/shell.php", shell)
		put(t, spec, "public/index.html", "home of "+spec.Domain.String())
		put(t, spec, ".env", "SECRET of "+spec.Domain.String())
		put(t, spec, "public/.env", "SECRET of "+spec.Domain.String())
	}
	eventually(t, "all sites answer", func() bool {
		x, err := request("http://a.test.example/", nil)
		return err == nil && x.status == 200
	})
	uidA, uidB := siteUser(t, a).Uid, siteUser(t, b).Uid
	if out := php(t, a, "id"); !strings.HasPrefix(out, fmt.Sprintf("uid=%[1]d(%[2]s) gid=%[1]d(%[2]s) groups=%[1]d(%[2]s)", uidA, a.User)) {
		t.Fatalf("PHP of a runs as %s", out)
	}
	// Something for a to find.
	php(t, b, "echo SECRET > /tmp/of-b; echo SECRET > /var/www/b.test/.sp/tmp/x; echo SECRET > /var/www/b.test/.sp/sessions/sess_x; chmod 644 /var/www/b.test/.sp/*/*")
	if out := php(t, b, "cat /tmp/of-b"); !strings.Contains(out, "SECRET") {
		t.Fatalf("b cannot use /tmp: %s", out)
	}
	pidB := property(t, fpmUnit(b)+".service", "MainPID")
	if pidA := property(t, fpmUnit(a)+".service", "MainPID"); pidA == pidB || pidA == "0" || pidB == "0" {
		t.Errorf("main processes: %s and %s", pidA, pidB)
	}

	// From PHP and from outside of the service, such as a cron job.
	commands := []string{
		"ls /var/www/b.test",
		"ls /var/www/a.test.example",
		"cat /var/www/b.test/public/index.html",
		"cat /var/www/b.test/.env",
		"cat /var/www/a.test.example/.env",
		"cat /var/www/b.test/.sp/sessions/sess_x",
		"cat /var/www/b.test/.sp/tmp/x",
		"cat /tmp/of-b",
		"cat /tmp/systemd-private-*/tmp/of-b",
		"touch /var/www/new",
		"touch /var/www/b.test/new",
		"ls /etc/simple-panel",
		"ls /etc/simple-panel/fpm",
		"ls /etc/simple-panel/sites",
		"cat /etc/simple-panel/sites/a.test.json",
		"cat /etc/simple-panel/nginx/nginx.conf",
		"cat /etc/simple-panel/tls/a.test/self-signed.pem",
		"cat /etc/simple-panel/fpm/" + b.User.String() + ".conf",
		"echo x >> /etc/simple-panel/fpm/" + a.User.String() + ".conf",
		"ls /var/log/simple-panel/sites",
		"cat /var/log/simple-panel/sites/b.test/php.log",
		"cat /var/log/simple-panel/sites/b.test/access.log",
		"echo x >> /var/log/simple-panel/sites/a.test/access.log",
		"rm -f /var/log/simple-panel/sites/a.test/php.log",
		"ls /var/lib/simple-panel",
		"cat /var/lib/simple-panel/accounts.json",
		"cat /etc/shadow",
		"cat /proc/" + pidB + "/environ",
		"ls /proc/" + pidB + "/root/",
		"ls /proc/" + pidB + "/fd",
		"kill -TERM " + pidB,
		"python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect(\"/run/" + fpmUnit(b) + "/fpm.sock\")'",
		"python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect(\"" + api.SocketPath + "\")'",
		"rm -f /run/" + fpmUnit(a) + "/fpm.sock",
		"mv /run/" + fpmUnit(a) + " /run/x",
		"ln -s /run/" + fpmUnit(b) + "/fpm.sock /run/" + fpmUnit(a) + "/x",
		"systemctl stop " + fpmUnit(b),
		"unshare --mount true",
	}
	const failed = "exit status: "
	refused := regexp.MustCompile(`Permission denied|No such file|No such process|not permitted|Read-only file system|authentication required`)
	for _, command := range commands {
		wrapped := "( " + command + " ); echo '" + failed + "'$?"
		for where, out := range map[string]string{"PHP": php(t, a, wrapped), "a shell": asSite(t, a, wrapped)} {
			// The reason matters: a mistyped command fails as well.
			if strings.Contains(out, failed+"0") || strings.Contains(out, "SECRET") || !refused.MatchString(out) {
				t.Errorf("%s of a could run %q, or it failed for another reason:\n%s", where, command, out)
			}
		}
	}
	// What has to work, so that the list above proves something.
	for _, command := range []string{
		"cat /var/www/a.test/.env", "cat /var/log/simple-panel/sites/a.test/access.log", "echo x >> /var/log/simple-panel/sites/a.test/php.log",
		"cat /etc/simple-panel/fpm/" + a.User.String() + ".conf", "touch /var/www/a.test/new", "ls /proc/self/root/",
	} {
		if out := php(t, a, "( "+command+" ); echo '"+failed+"'$?"); !strings.Contains(out, failed+"0") {
			t.Errorf("PHP of a could not run %q:\n%s", command, out)
		}
	}
	// A deployment reloads PHP-FPM without root, and gains nothing by it.
	if out := asSite(t, a, "kill -USR2 "+property(t, fpmUnit(a)+".service", "MainPID")); out != "" {
		t.Errorf("a cannot reload its PHP-FPM: %s", out)
	}
	eventually(t, "a answers after it reloaded its PHP-FPM", func() bool {
		x, err := request("http://a.test/shell.php", strings.NewReader("run=id"))
		return err == nil && x.status == 200
	})
	// Inside of the service, the processes of others are not even visible.
	if out := php(t, a, "ls -d /proc/"+pidB+"; ls -la /proc/[0-9]* -d"); !strings.Contains(out, "No such file") || strings.Contains(out, " root ") {
		t.Errorf("PHP of a sees other processes:\n%s", out)
	}
	if out := php(t, a, "touch /etc/x /usr/x /home/x /root/x /var/lib/x; ls /home; ls -la /dev/vda; cp /bin/true /var/www/a.test/suid; chmod u+s /var/www/a.test/suid; stat -c %a /var/www/a.test/suid"); strings.Contains(out, "4755") {
		t.Errorf("PHP of a made a setuid program:\n%s", out)
	}
	// Nor does systemd tell about them.
	for _, command := range []string{"systemctl status ssh.service", "systemctl status " + fpmUnit(b), "busctl list", "loginctl list-sessions"} {
		if out := php(t, a, command); !strings.Contains(out, "Failed to connect") {
			t.Errorf("PHP of a could run %q:\n%s", command, out)
		}
	}
	checkOwner(t, "/run/"+fpmUnit(a), 0, 0, fs.ModeDir|0o755)
	checkOwner(t, "/run/"+fpmUnit(a)+"/fpm.sock", 0, credential(t, "www-data").Gid, fs.ModeSocket|0o660)

	// nginx can enter every site, so links are the other way in.
	asSite(t, a, `cd /var/www/a.test/public
		ln -s /var/www/b.test/.env env.txt
		ln -s /var/www/b.test/public/index.html b.html
		ln -s /var/www/b.test other
		ln -s /etc/passwd passwd.txt
		ln -s /etc etc
		ln -s passwd.txt twice.txt
		ln -s /proc/self/environ environ.txt
		ln -s ../.env own.txt
		ln -s index.html own.html
		mkfifo pipe.txt
		ln /etc/passwd hard.txt`)
	for target, want := range map[string]int{
		"env.txt": 403, "b.html": 403, "other/public/index.html": 403, "other/.env": 404, "passwd.txt": 403, "etc/passwd": 403,
		"twice.txt": 403, "environ.txt": 403, "hard.txt": 404, "own.html": 200, "own.txt": 200,
	} {
		x := get(t, "http://a.test/"+target)
		// A forbidden file looks like a missing one where try_files checks it.
		if ok := x.status == want || want == 403 && x.status == 404; !ok || strings.Contains(x.body, "SECRET of b") || strings.Contains(x.body, "root:") || strings.Contains(x.body, "of b.test") {
			t.Errorf("%s: %d %.100q, want %d", target, x.status, x.body, want)
		}
	}
	if x := get(t, "http://a.test/pipe.txt"); x.status == 200 {
		t.Error("nginx reads from a FIFO")
	}
	// The whole public directory as a link into b, also for a script of b.
	asSite(t, a, `cd /var/www/a.test && mv public real && ln -s /var/www/b.test/public public`)
	for _, target := range []string{"index.html", "shell.php", ".env"} {
		if x := get(t, "http://a.test/"+target); x.status == 200 {
			t.Errorf("a serves %s of b: %q", target, x.body)
		}
	}
	asSite(t, a, `cd /var/www/a.test && rm public && ln -s real public`)
	if x := get(t, "http://a.test/index.html"); x.status != 200 || x.body != "home of a.test" {
		t.Errorf("a link to a directory of the site itself: %d %q", x.status, x.body)
	}

	for key, want := range map[string]string{
		"NoNewPrivileges": "yes", "ProtectSystem": "strict", "ProtectHome": "yes", "PrivateTmp": "yes",
		"PrivateDevices": "yes", "ProtectProc": "invisible", "RestrictSUIDSGID": "yes", "TasksMax": "1024",
		"OOMScoreAdjust": "500", "Restart": "always", "User": a.User.String(), "Group": a.User.String(),
	} {
		if got := property(t, fpmUnit(a)+".service", key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	memory, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		t.Fatal(err)
	}
	var total, limit int64
	fmt.Sscanf(string(memory), "MemTotal: %d kB", &total)
	fmt.Sscan(property(t, fpmUnit(a)+".service", "MemoryMax"), &limit)
	if share := float64(limit) / float64(total*1024); share < 0.74 || share > 0.76 {
		t.Errorf("MemoryMax = %d of %d kB", limit, total)
	}
	u, err := user.Lookup(a.User.String())
	if err != nil {
		t.Fatal(err)
	}
	groups, err := u.GroupIds()
	if err != nil || !slices.Equal(groups, []string{u.Gid}) || u.HomeDir != "/var/www/a.test" || u.Uid != "20000" {
		t.Errorf("user %+v with groups %v (%v)", u, groups, err)
	}
	if shadow := output(t, "/usr/bin/getent", "shadow", a.User.String()); !strings.HasPrefix(shadow, a.User.String()+":!:") {
		t.Errorf("the password is not locked: %s", shadow)
	}
	if data, _ := os.ReadFile("/etc/subuid"); strings.Contains(string(data), a.User.String()) {
		t.Error("the user has subordinate IDs")
	}
	checkOwner(t, "/var/www", 0, 0, fs.ModeDir|0o711)
	checkOwner(t, "/var/www/b.test", uidB, credential(t, "www-data").Gid, fs.ModeDir|0o710)
	checkOwner(t, "/var/www/b.test/.sp", uidB, uidB, fs.ModeDir|0o700)
	checkOwner(t, "/var/www/b.test/.sp/sessions", uidB, uidB, fs.ModeDir|0o700)
	checkOwner(t, "/var/log/simple-panel/sites/b.test", 0, uidB, fs.ModeDir|0o750)
	checkOwner(t, "/var/log/simple-panel/sites/b.test/php.log", uidB, uidB, 0o640)
	for _, spec := range []api.SiteSpec{a, b, c} {
		checkHealthy(t, spec)
	}
}

func TestApplyIsIdempotent(t *testing.T) {
	webServer(t)
	spec, other := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, other)
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php session_start(); echo ini_get('memory_limit');`)
	eventually(t, "the site answers", func() bool { a, err := request("http://a.test/", nil); return err == nil && a.status == 200 })

	unit := fpmUnit(spec) + ".service"
	workers := func() string {
		return output(t, "/usr/bin/pgrep", "--parent", property(t, "nginx.service", "MainPID"))
	}
	stamp := func(path string) string {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(info.Sys().(*syscall.Stat_t).Ino, info.ModTime())
	}
	state := func() []string {
		s := []string{
			property(t, "nginx.service", "InvocationID"), workers(),
			property(t, unit, "InvocationID"), property(t, unit, "MainPID"), property(t, fpmUnit(other)+".service", "InvocationID"),
		}
		for _, path := range []string{
			"/etc/simple-panel/sites/a.test.json", "/etc/simple-panel/nginx/sites/a.test.conf",
			"/etc/simple-panel/fpm/" + spec.User.String() + ".conf", "/etc/systemd/system/" + unit,
			"/etc/simple-panel/tls/a.test/self-signed.pem", "/var/www/a.test/public", "/var/www/a.test/public/index.php",
		} {
			s = append(s, stamp(path))
		}
		return s
	}
	eventually(t, "the old nginx workers have ended", func() bool { return len(strings.Fields(workers())) == 2 })
	before := state()
	time.Sleep(1100 * time.Millisecond) // so that new times would differ
	mustApply(t, spec)
	if err := agent.EnsureNginxBase(t.Context(), sysrun.Exec{}, nil); err != nil {
		t.Fatal(err)
	}
	if after := state(); !slices.Equal(before, after) {
		t.Errorf("a second apply changed something:\n%q\n%q", before, after)
	}

	// Pool settings: the same service with new settings.
	spec.PHP.MemoryMB = 200
	mustApply(t, spec)
	eventually(t, "the new limit is in force", func() bool { a, err := request("http://a.test/", nil); return err == nil && a.body == "200M" })
	after := state()
	if after[0] != before[0] || after[1] != before[1] || after[2] != before[2] {
		t.Errorf("changing a pool setting restarted something: %q, before %q", after[:5], before[:5])
	}
	if entries, err := os.ReadDir("/var/www/a.test/.sp/sessions"); err != nil || len(entries) == 0 {
		t.Errorf("sessions are not where they belong: %v, %v", entries, err)
	}
	// The version: another process.
	spec.PHP.Version = parse(t, ident.ParsePHPVersion, "8.5")
	mustApply(t, spec)
	if got := property(t, unit, "InvocationID"); got == before[2] {
		t.Error("PHP-FPM was not restarted for another version")
	}
	if got := property(t, fpmUnit(other)+".service", "InvocationID"); got != before[4] {
		t.Error("the other site was restarted")
	}

	// PHP-FPM comes back whether it crashes or the site ends it.
	for _, signal := range []string{"KILL", "TERM"} {
		asSite(t, spec, "kill -"+signal+" "+property(t, unit, "MainPID"))
		eventually(t, "PHP answers after SIG"+signal, func() bool { a, err := request("http://a.test/", nil); return err == nil && a.status == 200 })
	}
	checkHealthy(t, spec)
}

// probe asks a site all the time and counts the failures.
func probe(t *testing.T, target, want string) (failures func() int64) {
	t.Helper()
	var bad, good atomic.Int64
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if a, err := request(target, nil); err != nil || a.status != 200 || a.body != want {
				bad.Add(1)
				fmt.Fprintf(os.Stderr, "probe: %+v, %v\n", a, err)
			} else {
				good.Add(1)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return func() int64 {
		close(stop)
		<-stopped
		if good.Load() < 10 {
			t.Errorf("only %d successful requests", good.Load())
		}
		return bad.Load()
	}
}

// killWhen kills the agent as soon as cond holds, while run is in progress, and
// reports whether that happened before run ended.
func killWhen(t *testing.T, a *agentProcess, cond func() bool, run func()) bool {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); run() }()
	for {
		select {
		case <-done:
			a.signal(t, syscall.SIGKILL)
			return false
		default:
		}
		if cond() {
			a.signal(t, syscall.SIGKILL)
			<-done
			return true
		}
	}
}

func exists(path string) func() bool {
	return func() bool { _, err := os.Lstat(path); return err == nil }
}

func missing(path string) func() bool { return func() bool { return !exists(path)() } }

func inFile(path, text string) func() bool {
	return func() bool { data, err := os.ReadFile(path); return err == nil && strings.Contains(string(data), text) }
}

func TestInterruptedApplyRecovers(t *testing.T) {
	a := webServer(t)
	other := phpSpec(t, "other.test", "8.4")
	mustApply(t, other)
	put(t, other, "public/index.php", "<?php echo 'fine';")
	eventually(t, "the other site answers", func() bool { a, err := request("http://other.test/", nil); return err == nil && a.body == "fine" })
	failures := probe(t, "http://other.test/", "fine")

	points := []func(spec api.SiteSpec) func() bool{
		func(s api.SiteSpec) func() bool {
			return inFile("/var/lib/simple-panel/accounts.json", s.Domain.String())
		},
		func(s api.SiteSpec) func() bool { return inFile("/etc/group", s.User.String()+":") },
		func(s api.SiteSpec) func() bool { return inFile("/etc/passwd", s.User.String()+":") },
		func(s api.SiteSpec) func() bool { return exists("/var/www/" + s.Domain.String()) },
		func(s api.SiteSpec) func() bool {
			return exists("/var/lib/simple-panel/unfinished/" + s.Domain.String())
		},
		func(s api.SiteSpec) func() bool { return exists("/etc/simple-panel/fpm/" + s.User.String() + ".conf") },
		func(s api.SiteSpec) func() bool {
			return exists("/etc/simple-panel/nginx/sites/" + s.Domain.String() + ".conf")
		},
		func(s api.SiteSpec) func() bool { return exists("/run/" + fpmUnit(s) + "/fpm.sock") },
		func(s api.SiteSpec) func() bool {
			return exists("/var/log/simple-panel/sites/" + s.Domain.String() + "/access.log")
		},
	}
	hit := 0
	uids := map[uint32]string{siteUser(t, other).Uid: "other.test"}
	for i, point := range points {
		spec := phpSpec(t, fmt.Sprintf("site%d.test", i), "8.4")
		if killWhen(t, a, point(spec), func() { call[struct{}](t, api.OpSiteApply, spec) }) {
			hit++
		} else {
			t.Logf("point %d: the operation was faster", i)
		}
		output(t, "/usr/sbin/nginx", "-t", "-q", "-c", "/etc/simple-panel/nginx/nginx.conf") // others can go on
		a = startAgent(t)
		mustApply(t, spec)
		checkHealthy(t, spec)
		put(t, spec, "public/index.php", "<?php echo PHP_VERSION;")
		eventually(t, spec.Domain.String()+" answers", func() bool {
			a, err := request("https://"+spec.Domain.String()+"/", nil)
			return err == nil && strings.HasPrefix(a.body, "8.4.")
		})
		uid := siteUser(t, spec).Uid
		if owner, ok := uids[uid]; ok {
			t.Errorf("%s has the user ID of %s", spec.Domain, owner)
		}
		uids[uid] = spec.Domain.String()
	}

	// The same with a change of a site that runs.
	spec := phpSpec(t, "site0.test", "8.5")
	spec.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.site0.test")}
	for i, point := range []func() bool{
		inFile("/etc/simple-panel/fpm/"+spec.User.String()+".conf", "= 201M"),
		inFile("/etc/systemd/system/"+fpmUnit(spec)+".service", "php-fpm8.5"),
		inFile("/etc/simple-panel/nginx/sites/site0.test.conf", "www2.site0.test"),
	} {
		spec.PHP.MemoryMB = 201 + i
		spec.PHP.Version = parse(t, ident.ParsePHPVersion, []string{"8.4", "8.5", "8.4"}[i])
		if i == 2 {
			spec.Aliases = append(spec.Aliases, parse(t, ident.ParseDomain, "www2.site0.test"))
		}
		if killWhen(t, a, point, func() { call[struct{}](t, api.OpSiteApply, spec) }) {
			hit++
		}
		a = startAgent(t)
		mustApply(t, spec)
		checkHealthy(t, spec)
		eventually(t, "the changed site answers", func() bool {
			a, err := request("https://www.site0.test/", nil)
			return err == nil && strings.HasPrefix(a.body, spec.PHP.Version.String()+".")
		})
	}
	t.Logf("%d of %d attempts were interrupted", hit, len(points)+3)
	if hit < len(points) {
		t.Errorf("only %d attempts were interrupted", hit)
	}
	if n := failures(); n > 0 {
		t.Errorf("the other site failed %d times", n)
	}
	checkHealthy(t, other)
}

// remains lists what is left of a site anywhere on the server.
func remains(t *testing.T, spec api.SiteSpec, uid uint32) []string {
	t.Helper()
	var left []string
	name, u := spec.Domain.String(), spec.User.String()
	for _, path := range []string{
		"/var/www/" + name, "/etc/simple-panel/sites/" + name + ".json", "/etc/simple-panel/nginx/sites/" + name + ".conf",
		"/etc/simple-panel/fpm/" + u + ".conf", "/etc/simple-panel/fpm/" + u + ".conf.new", "/etc/simple-panel/tls/" + name, "/var/log/simple-panel/sites/" + name,
		"/etc/systemd/system/" + fpmUnit(spec) + ".service", "/etc/systemd/system/" + fpmUnit(spec) + ".socket",
		"/etc/systemd/system/multi-user.target.wants/" + fpmUnit(spec) + ".service",
		"/run/" + fpmUnit(spec), "/var/lib/simple-panel/unfinished/" + name, "/var/lib/simple-panel/usage/" + name + ".json",
		"/etc/cron.d/sp-" + u, "/etc/simple-panel/cron/" + u, "/etc/simple-panel/bin/" + u,
		"/etc/systemd/system/sp-site-" + u + ".slice",
		"/etc/ssh/authorized_keys.d/" + u, fmt.Sprintf("/etc/systemd/system/user-%d.slice.d", uid), fmt.Sprintf("/etc/systemd/system/user@%d.service", uid),
		"/var/lib/simple-panel/unfinished/ssh-sessions-" + u, fmt.Sprintf("/var/lib/simple-panel/unfinished/user-%d", uid),
	} {
		if exists(path)() {
			left = append(left, path)
		}
	}
	for path, text := range map[string]string{
		"/etc/passwd": u + ":", "/etc/group": u + ":", "/etc/shadow": u + ":", "/etc/gshadow": u + ":", "/var/lib/simple-panel/accounts.json": u,
	} {
		if inFile(path, text)() {
			left = append(left, path)
		}
	}
	for _, pattern := range []string{"/etc/systemd/system/sp-cron-" + u + "-*", "/run/systemd/transient/sp-cron-" + u + "*",
		"/etc/systemd/system/sp-reload-" + u + "*", "/etc/systemd/system/*.wants/sp-reload-" + u + "*", "/run/sp-reload-" + u + "*",
		"/etc/systemd/system/sp-status-" + u + "*", "/etc/systemd/system/*.wants/sp-status-" + u + "*", "/run/sp-status-" + u + "*",
		"/etc/systemd/system/sp-redis-" + u + "*", "/etc/systemd/system/*.wants/sp-redis-" + u + "*",
		"/etc/simple-panel/redis/" + u + "*", redisData + "/" + u + "*", "/var/lib/simple-panel/unfinished/redis:" + u + "*",
		"/etc/systemd/system/sp-program-" + u + "*", "/etc/systemd/system/*.wants/sp-program-" + u + "*", "/etc/simple-panel/programs/" + u + "*",
		"/var/lib/simple-panel/unfinished/program:" + u + "*", programEnds + "/*" + u + "*"} {
		units, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		left = append(left, units...)
	}
	if loaded := output(t, "/usr/bin/systemctl", "list-units", "--all", "--plain", "--no-legend", "sp-cron-"+u+"-*", "sp-reload-"+u+"*", "sp-status-"+u+"*", "sp-redis-"+u+"*", "sp-program-"+u+"*"); loaded != "" {
		left = append(left, loaded)
	}
	if load := property(t, fpmUnit(spec)+".service", "LoadState"); load != "not-found" {
		left = append(left, "unit "+load)
	}
	if out, _ := exec.Command("/usr/bin/pgrep", "--uid", strconv.Itoa(int(uid))).Output(); len(out) > 0 {
		left = append(left, "processes "+strings.Join(strings.Fields(string(out)), " "))
	}
	files := output(t, "/usr/bin/find", "/", "-xdev", "-uid", strconv.Itoa(int(uid)))
	return append(left, strings.Fields(files)...)
}

func TestDeleteRemovesEverything(t *testing.T) {
	a := webServer(t)
	needBackups(t)
	kept, longer := phpSpec(t, "kept.test", "8.4"), phpSpec(t, "gone.test.example", "8.4")
	for _, spec := range []api.SiteSpec{kept, longer} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", "<?php echo 'fine';")
	}
	eventually(t, "the other sites answer", func() bool {
		a, err := request("http://gone.test.example/", nil)
		return err == nil && a.body == "fine"
	})
	failures := probe(t, "http://kept.test/", "fine")

	outside := "/srv/outside"
	if err := os.MkdirAll(outside+"/dir", 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside+"/file", []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	// What a hostile site may leave in its directory, and processes that do not
	// want to end.
	hostile := func(spec api.SiteSpec) {
		put(t, spec, "public/shell.php", shell)
		eventually(t, spec.Domain.String()+" answers", func() bool {
			a, err := request("http://"+spec.Domain.String()+"/shell.php", strings.NewReader("run=id"))
			return err == nil && a.status == 200
		})
		asSite(t, spec, `cd /var/www/`+spec.Domain.String()+`
			ln -s `+outside+` link; ln -s /etc/passwd passwd; ln -s / root; mkfifo fifo; mkdir locked; touch locked/x; chmod 0 locked
			ln -s /var/www/kept.test kept; touch -- '-rf' 'a b' $'new\nline'
			perl -e 'for (1..5000) { mkdir "d" or die; chdir "d" or die }'
			nohup perl -e '$SIG{TERM}=$SIG{HUP}="IGNORE"; while (1) { fork(); last if $n++ > 5 } sleep 1000 while 1' >/dev/null 2>&1 &`)
	}
	check := func(spec api.SiteSpec, uid uint32) {
		t.Helper()
		if left := remains(t, spec, uid); len(left) > 0 {
			t.Errorf("left of %s: %.2000q", spec.Domain, left)
		}
		for _, path := range []string{outside + "/dir", outside + "/file", "/etc/passwd", "/var/www/kept.test/public/index.php"} {
			if !exists(path)() {
				t.Errorf("%s was deleted through a link", path)
			}
		}
		if state := status(t, spec); state.Exists || state.Attention != "" {
			t.Errorf("status of %s = %+v", spec.Domain, state)
		}
		if _, err := request("http://"+spec.Domain.String()+"/", nil); err == nil {
			eventually(t, "nginx forgets the site", func() bool { _, err := request("http://"+spec.Domain.String()+"/", nil); return err != nil })
		}
		if x := get(t, "http://gone.test.example/"); x.body != "fine" {
			t.Errorf("the site with the longer name answers %d %q", x.status, x.body)
		}
	}

	needCron(t)
	spec := phpSpec(t, "gone.test", "8.4")
	mustApply(t, spec)
	uid := siteUser(t, spec).Uid
	hostile(spec)
	applyCron(t, spec, cronJobSpec(t, 1, "* * * * *", "trap '' TERM; sleep 1000"), cronJobSpec(t, 2, "@daily", "true"))
	startCron(t, spec, 1)
	// Once is enough, because systemd gives it 5 s to end.
	php(t, spec, `nohup perl -e '$SIG{TERM}="IGNORE"; sleep 1000' >/dev/null 2>&1 &`)

	// A mount in the directory stops everything, also one of the same file system.
	target := "/var/www/gone.test/mnt"
	asSite(t, spec, "mkdir "+target)
	output(t, "/usr/bin/mount", "--bind", outside, target)
	if _, err := call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: spec.Domain}); err == nil || !strings.Contains(err.Error(), target+" is a mount point") {
		t.Errorf("with a mount: %v", err)
	}
	checkHealthy(t, spec)
	output(t, "/usr/bin/umount", target)

	mustDelete(t, spec)
	check(spec, uid)
	mustDelete(t, spec) // again
	// A form of the panel that was opened before must not bring it back empty.
	if _, err := call[struct{}](t, api.OpSiteApply, api.SiteApply{SiteSpec: spec, Existing: true}); err == nil || !strings.Contains(err.Error(), "is not on this server any more") {
		t.Errorf("a change of a site that is gone: %v", err)
	}
	check(spec, uid)

	// Killed at several points, then repeated.
	u := spec.User.String()
	hit := 0
	points := []func() bool{
		exists("/var/lib/simple-panel/unfinished/gone.test"),
		missing("/etc/simple-panel/nginx/sites/gone.test.conf"),
		missing("/run/" + fpmUnit(spec) + "/fpm.sock"),
		missing("/etc/systemd/system/" + fpmUnit(spec) + ".service"),
		missing("/var/www/gone.test/public"),
		missing("/var/www/gone.test"),
		func() bool { return !inFile("/etc/passwd", u+":")() },
		missing("/var/log/simple-panel/sites/gone.test"),
		missing("/etc/simple-panel/sites/gone.test.json"),
	}
	for i, point := range points {
		mustApply(t, spec)
		next := siteUser(t, spec).Uid
		if next <= uid {
			t.Errorf("the user ID %d was used before", next)
		}
		uid = next
		hostile(spec)
		applyCron(t, spec, cronJobSpec(t, int64(10+i), "* * * * *", "sleep 1000"))
		startCron(t, spec, int64(10+i))
		if killWhen(t, a, point, func() { call[struct{}](t, api.OpSiteDelete, api.SiteRef{Domain: spec.Domain}) }) {
			hit++
		} else {
			t.Logf("point %d: the operation was faster", i)
		}
		a = startAgent(t)
		mustDelete(t, spec)
		check(spec, uid)
	}
	t.Logf("%d of %d deletions were interrupted", hit, len(points))
	if hit < len(points)-2 {
		t.Errorf("only %d deletions were interrupted", hit)
	}
	if n := failures(); n > 0 {
		t.Errorf("the kept site failed %d times", n)
	}
	checkHealthy(t, kept)
	checkHealthy(t, longer)
}

func TestHostileDirectoryBeforeApply(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	before := shadowState(t)
	home := "/var/www/a.test"
	for name, script := range map[string]string{
		"links":       "ln -s /etc .sp; ln -s /etc/cron.d public",
		"a FIFO":      "mkfifo .sp public",
		"link inside": "mkdir .sp; ln -s /root .sp/sessions; ln -s /etc .sp/tmp; ln -s . public",
		"a file":      "touch .sp public",
	} {
		asSite(t, spec, "cd "+home+" && rm -rf .sp public && "+script)
		start := time.Now()
		_, err := call[struct{}](t, api.OpSiteApply, spec)
		if err == nil || !strings.Contains(err.Error(), ".sp/sessions") {
			t.Errorf("%s: %v, want an error that names the directory", name, err)
		}
		if d := time.Since(start); d > 30*time.Second {
			t.Errorf("%s: apply took %v", name, d)
		}
		// It can always be turned off.
		disabled := spec
		disabled.Enabled = false
		mustApply(t, disabled)
		eventually(t, "the site is off", func() bool { return get(t, "http://a.test/").status == 503 })
	}
	for _, path := range []string{"/etc/sessions", "/etc/tmp", "/etc/cron.d/.sp"} {
		if exists(path)() {
			t.Errorf("%s was created through a link", path)
		}
	}
	if after := shadowState(t); after != before {
		t.Error("/etc/shadow changed")
	}
	asSite(t, spec, "cd "+home+" && rm -rf .sp public && mkdir public && echo mine > public/index.html && chmod 700 public && ln -s "+home+"/public absolute")
	// Existing content stays as it is, and a link that SiteFS cannot follow is fine.
	spec.PublicDir = parse(t, ident.ParsePublicDir, "absolute")
	mustApply(t, spec)
	checkHealthy(t, spec)
	cred := siteUser(t, spec)
	checkOwner(t, home+"/public", cred.Uid, cred.Gid, fs.ModeDir|0o700)
	if data, err := os.ReadFile(home + "/public/index.html"); err != nil || string(data) != "mine\n" {
		t.Errorf("the content is now %q (%v)", data, err)
	}
	mustDelete(t, spec)
	if left := remains(t, spec, cred.Uid); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

// flood opens n connections, sends a request on each, leaves them open and gives
// nginx the time to pass the requests on. They come from many visitors, because each
// has a limit of its own.
func flood(t *testing.T, host, path string, n int) {
	t.Helper()
	for i := range n {
		visitor := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 1, 0, byte(1+i/200))}}
		conn, err := visitor.Dial("tcp", "127.0.0.1:80")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, host)
	}
	time.Sleep(time.Second)
}

func TestSaturatedSiteDoesNotStopOthers(t *testing.T) {
	webServer(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	for _, spec := range []api.SiteSpec{a, b} {
		mustApply(t, spec)
		put(t, spec, "public/index.php", "<?php echo 'fine';")
		put(t, spec, "public/slow.php", "<?php sleep(60);")
	}
	// An application that accepts connections and never answers.
	backend, err := net.Listen("tcp", "127.0.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { backend.Close() })
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
		}
	}()
	proxy := phpSpec(t, "proxy.test", "8.4")
	target := parse(t, ident.ParseProxyTarget, "http://127.0.0.1:3000")
	proxy.Kind, proxy.PHP, proxy.Proxy = api.KindProxy, nil, &target
	mustApply(t, proxy)
	eventually(t, "b answers", func() bool { a, err := request("http://b.test/", nil); return err == nil && a.body == "fine" })

	checkB := func(when string) {
		t.Helper()
		for i := range 20 {
			start := time.Now()
			if x, err := request("http://b.test/", nil); err != nil || x.status != 200 || x.body != "fine" {
				t.Errorf("%s: request %d to b: %d %.80q, %v", when, i, x.status, x.body, err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("%s: request %d to b took %v", when, i, d)
			}
		}
	}
	challenge := "/var/lib/simple-panel/acme/.well-known/acme-challenge"
	if err := os.MkdirAll(challenge, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(challenge+"/token", []byte("proof"), 0o644); err != nil {
		t.Fatal(err)
	}
	flood(t, "proxy.test", "/", 6000)
	checkB("the proxy saturated")
	flood(t, "a.test", "/slow.php", 6000)
	checkB("a and the proxy saturated")
	if x, err := request("http://proxy.test/", nil); err != nil || x.status != 503 {
		t.Errorf("a further request to the proxy: %d, %v, want 503", x.status, err)
	}
	// Even then its certificate can be renewed.
	if x, err := request("http://proxy.test/.well-known/acme-challenge/token", nil); err != nil || x.status != 200 || x.body != "proof" {
		t.Errorf("an ACME challenge of the proxy: %d %q, %v", x.status, x.body, err)
	}
}

func TestStatusTellsTheTruth(t *testing.T) {
	webServer(t)
	spec := phpSpec(t, "a.test", "8.4")
	mustApply(t, spec)
	if !status(t, spec).Empty {
		t.Error("a new site is said to have files")
	}
	put(t, spec, "public/index.php", "<?php echo 'fine';")
	if status(t, spec).Empty {
		t.Error("a site with a file is said to have none")
	}
	eventually(t, "the site answers", func() bool { a, err := request("http://a.test/", nil); return err == nil && a.body == "fine" })
	checkHealthy(t, spec)
	checkedAs := func(want string) {
		t.Helper()
		check, err := call[api.SiteCheck](t, api.OpSiteCheck, struct{}{})
		if i := slices.IndexFunc(check.Sites, func(s api.CheckedSite) bool { return s.Domain == spec.Domain }); err != nil || i < 0 || check.Sites[i].State != want {
			t.Errorf("the check of all sites: %+v, %v, want %q", check, err, want)
		}
	}
	checkedAs(api.SiteComplete)
	if err := os.Rename("/var/www/a.test", "/var/www/a.test.away"); err != nil {
		t.Fatal(err)
	}
	checkedAs(api.SiteNoFiles)
	if err := os.Rename("/var/www/a.test.away", "/var/www/a.test"); err != nil {
		t.Fatal(err)
	}
	settled(t) // a connection to a worker that a reload is ending would be lost
	unit, log := fpmUnit(spec)+".service", "/var/log/simple-panel/sites/a.test/php.log"

	// The site makes its log unreadable for itself and ends PHP-FPM, which can
	// then not start any more.
	asSite(t, spec, "chmod 000 "+log+"; kill -TERM "+property(t, unit, "MainPID"))
	eventually(t, "PHP-FPM has ended", func() bool { return property(t, unit, "ActiveState") == "activating" }) // again and again
	pending := make(chan answer, 1)
	go func() { a, _ := request("http://a.test/", nil); pending <- a }()
	eventually(t, "the status tells about it", func() bool {
		drift := strings.Join(status(t, spec).Drift, "\n")
		return strings.Contains(drift, unit+" keeps failing") && strings.Contains(drift, log+" has another owner or mode")
	})
	mustApply(t, spec)
	checkHealthy(t, spec)
	checkOwner(t, log, siteUser(t, spec).Uid, siteUser(t, spec).Gid, 0o640)
	if a := <-pending; a.body != "fine" {
		t.Errorf("the request that waited: %+v", a)
	}

	// Something that applying the site does not repair.
	dropIn := "/etc/systemd/system/" + unit + ".d"
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropIn+"/x.conf", []byte("[Service]\nReadWritePaths=/does-not-exist\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	asSite(t, spec, "kill -TERM "+property(t, unit, "MainPID"))
	eventually(t, "PHP-FPM has ended", func() bool { return property(t, unit, "ActiveState") == "activating" }) // again and again
	if _, err := call[struct{}](t, api.OpSiteApply, spec); err == nil || !strings.Contains(err.Error(), "/does-not-exist") {
		t.Errorf("error = %v, want the reason why PHP does not start", err)
	}
	if err := os.RemoveAll(dropIn); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "daemon-reload")
	mustApply(t, spec)

	// While an operation runs, the status says so and nothing else.
	busy := 0
	for i := range 6 {
		spec.PHP.Version = parse(t, ident.ParsePHPVersion, []string{"8.5", "8.4"}[i%2])
		done := make(chan struct{})
		go func() { defer close(done); mustApply(t, spec) }()
		for running := true; running; {
			select {
			case <-done:
				running = false
			default:
			}
			state := status(t, spec)
			if state.Busy {
				busy++
			}
			if !state.Exists || state.Attention != "" || len(state.Drift) > 0 {
				t.Errorf("status during an apply = %+v", state)
			}
		}
	}
	if busy < 6 {
		t.Errorf("busy only %d times", busy)
	}
	checkHealthy(t, spec)
	if status(t, spec).Busy {
		t.Error("still busy")
	}
}

// load requests a URL from several clients at once and counts the outcomes.
func load(target string) (stop func() map[string]int) {
	var mu sync.Mutex
	outcomes := map[string]int{}
	var clients sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	for range 8 {
		clients.Go(func() {
			for ctx.Err() == nil {
				a, err := request(target, nil)
				outcome := fmt.Sprintf("%d %.20s", a.status, a.body)
				if err != nil {
					outcome = err.Error()
				} else if a.status >= 400 {
					outcome = strconv.Itoa(a.status)
				}
				mu.Lock()
				outcomes[outcome]++
				mu.Unlock()
			}
		})
	}
	return func() map[string]int {
		cancel()
		clients.Wait()
		return outcomes
	}
}

// nginx can stop for reasons that have nothing to do with a site.
func TestApplyStartsNginxAgain(t *testing.T) {
	webServer(t)
	static, dynamic := phpSpec(t, "static.test", "8.4"), phpSpec(t, "php.test", "8.4")
	static.Kind, static.PHP = api.KindStatic, nil
	for _, spec := range []api.SiteSpec{static, dynamic} {
		mustApply(t, spec)
		put(t, spec, "public/index.html", "home")
		put(t, spec, "public/index.php", "<?php echo 'home';")
	}
	answers := func(spec api.SiteSpec) bool {
		a, err := request("http://"+spec.Domain.String()+"/", nil)
		return err == nil && a.body == "home"
	}
	stopNginx := func() {
		t.Helper()
		output(t, "/usr/bin/systemctl", "stop", "nginx.service")
		if answers(static) || answers(dynamic) {
			t.Fatal("a site answers without nginx")
		}
	}
	for _, change := range []func(spec *api.SiteSpec){
		func(*api.SiteSpec) {},
		func(spec *api.SiteSpec) {
			if spec.PHP != nil {
				spec.PHP.MemoryMB = 256
			}
		},
	} {
		for _, spec := range []*api.SiteSpec{&static, &dynamic} {
			eventually(t, "the site answers", func() bool { return answers(*spec) })
			checkHealthy(t, *spec)
			stopNginx()
			if state := status(t, *spec); !strings.Contains(state.Attention, "nginx does not run") {
				t.Errorf("status without nginx: %+v", state)
			}
			change(spec)
			mustApply(t, *spec)
			if !answers(*spec) {
				t.Errorf("%s does not answer after it was applied", spec.Domain)
			}
			checkHealthy(t, *spec)
			// One that runs is left alone.
			pid, workers := property(t, "nginx.service", "MainPID"), output(t, "/usr/bin/pgrep", "-u", "www-data", "nginx")
			mustApply(t, *spec)
			if property(t, "nginx.service", "MainPID") != pid || output(t, "/usr/bin/pgrep", "-u", "www-data", "nginx") != workers {
				t.Error("an unchanged site has reloaded nginx")
			}
		}
	}

	// Something else has its port.
	stopNginx()
	other, err := net.Listen("tcp", "0.0.0.0:80")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	static.Aliases = []ident.Domain{parse(t, ident.ParseDomain, "www.static.test")}
	if _, err := call[struct{}](t, api.OpSiteApply, static); err == nil || !strings.Contains(err.Error(), "nginx does not start") || !strings.Contains(err.Error(), "Address already in use") {
		t.Errorf("error = %v, want the reason", err)
	}
	if state := status(t, static); !strings.Contains(state.Attention, "nginx does not run") || strings.Contains(state.Attention, "interrupted") {
		t.Errorf("status: %+v", state)
	}
	mustDelete(t, dynamic) // needs no nginx
	other.Close()
	mustApply(t, static)
	eventually(t, "the site answers", func() bool { return answers(static) })
}

func TestLiveSiteChangesKind(t *testing.T) {
	webServer(t)
	php := phpSpec(t, "a.test", "8.4")
	php.PHP.MaxChildren = 20
	static, disabled := php, php
	static.Kind, static.PHP = api.KindStatic, nil
	disabled.Enabled = false
	mustApply(t, php)
	put(t, php, "public/index.php", "<?php usleep(50000); echo 'dynamic';")
	put(t, php, "public/index.html", "static")
	eventually(t, "the site answers", func() bool { a, err := request("http://a.test/", nil); return err == nil && a.body == "dynamic" })

	for _, tt := range []struct {
		to      api.SiteSpec
		outcome string
	}{{static, "200 static"}, {disabled, "503"}, {static, "200 static"}, {disabled, "503"}} {
		stop := load("http://a.test/")
		time.Sleep(300 * time.Millisecond)
		start := time.Now()
		mustApply(t, tt.to)
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("the change took %v", d)
		}
		time.Sleep(300 * time.Millisecond)
		got := stop()
		if got["200 dynamic"] == 0 || got[tt.outcome] == 0 || len(got) != 2 {
			t.Errorf("answers during the change: %v, want only the old and the new one, %q", got, tt.outcome)
		}
		checkHealthy(t, tt.to)
		mustApply(t, php)
		// The workers that a reload replaces take requests for a moment longer.
		eventually(t, "PHP is back", func() bool {
			for range 40 {
				if a, err := request("http://a.test/", nil); err != nil || a.body != "dynamic" {
					return false
				}
			}
			return true
		})
	}
}
