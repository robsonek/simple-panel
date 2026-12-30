//go:build vm

package vm

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// The namespace "outside" is a computer on the network of this server, with
// several addresses. The firewall treats it like any other, unlike loopback.
const (
	outside    = "outside"
	serverIP   = "198.18.0.1"
	serverIPv6 = "fd00:5::1"
)

func clientIP(n int) string { return fmt.Sprintf("198.18.0.%d", n) }

func outsideNetwork(t *testing.T) {
	t.Helper()
	if exists("/run/netns/" + outside)() {
		return
	}
	commands := []string{
		"netns add outside",
		"link add sp0 type veth peer name sp1 netns outside",
		"addr add " + serverIP + "/24 dev sp0",
		"addr add " + serverIPv6 + "/64 dev sp0 nodad",
		"link set sp0 up",
		"-n outside link set lo up",
		"-n outside addr add fd00:5::2/64 dev sp1 nodad",
		"-n outside link set sp1 up",
	}
	for n := 2; n < 30; n++ {
		commands = append(commands, fmt.Sprintf("-n outside addr add %s/24 dev sp1", clientIP(n)))
	}
	for _, command := range commands {
		output(t, "/usr/sbin/ip", strings.Fields(command)...)
	}
	eventually(t, "the network outside works", func() bool {
		return exec.Command("/usr/sbin/ip", "netns", "exec", outside, "ping", "-c1", "-W1", serverIP).Run() == nil
	})
}

// dialOutside connects from an address in the namespace.
func dialOutside(ctx context.Context, from, network, addr string) (conn net.Conn, err error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Never unlocked, so the thread ends with this goroutine.
		runtime.LockOSThread()
		var ns *os.File
		if ns, err = os.Open("/run/netns/" + outside); err != nil {
			return
		}
		defer ns.Close()
		if err = unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			return
		}
		d := net.Dialer{Timeout: 3 * time.Second}
		if strings.HasPrefix(network, "udp") {
			d.LocalAddr = &net.UDPAddr{IP: net.ParseIP(from)}
		} else {
			d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(from)}
		}
		conn, err = d.DialContext(ctx, network, addr)
	}()
	<-done
	return conn, err
}

// reaches reports whether a TCP port of this server can be reached from outside.
func reaches(from, host string, port int) bool {
	conn, err := dialOutside(context.Background(), from, "tcp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// browser is a client outside of the server.
type browser struct {
	*http.Client
	base, from string
	gate       string // user:password for the gate, or ""
	proto      string // of the last answer
	peer       string // SHA-256 of the certificate

	totp auth.TOTP // of whoever has signed in
	used string    // the last code
}

func newBrowser(from string) *browser {
	jar, _ := cookiejar.New(nil)
	b := &browser{base: "https://" + serverIP, from: from}
	if strings.Contains(from, ":") {
		b.base = "https://[" + serverIPv6 + "]"
	}
	b.Client = &http.Client{
		Timeout: 20 * time.Second,
		Jar:     jar,
		Transport: &http.Transport{
			DisableKeepAlives: true, // a ban must also show
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
				b.peer = fingerprintOf(s.PeerCertificates[0].Raw)
				return nil
			}},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				name, port, _ := net.SplitHostPort(addr)
				if base := strings.TrimPrefix(b.base, "https://"); port == "443" && strings.Trim(base, "[]") == name && panelOfAnEarlierVersion() {
					port = "8443"
				}
				host := serverIP
				if strings.Contains(from, ":") {
					host = serverIPv6
				}
				return dialOutside(ctx, b.from, network, net.JoinHostPort(host, port))
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return b
}

// panelOfAnEarlierVersion reports whether the panel has a port of its own, as before version 0.7. To be deleted after 0.7.0.
func panelOfAnEarlierVersion() bool {
	conf, err := os.ReadFile("/etc/simple-panel/nginx/sites/panel.conf")
	return err == nil && strings.Contains(string(conf), "listen 8443 ")
}

func fingerprintOf(der []byte) string {
	return strings.ReplaceAll(fmt.Sprintf("% X", sha256.Sum256(der)), " ", ":")
}

// try sends a request. The headers are pairs of a name and a value.
func (b *browser) try(method, path string, form url.Values, headers ...string) (answer, error) {
	target := path
	if !strings.Contains(path, "://") {
		target = b.base + path
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		return answer{}, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if b.gate != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(b.gate)))
	}
	for pair := range slices.Chunk(headers, 2) {
		req.Header.Add(pair[0], pair[1])
	}
	res, err := b.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	b.proto = res.Proto
	data, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, string(data), res.Header}, err
}

// send repeats a request once if nginx has closed its new connection without an answer. That happens if simple-panel-refresh
// restarts nginx, half a minute after an installation of packages that brings a newer library which nginx uses. Whether the
// panel had the request is not known then, so the log says it. A code counts only once, so with one, a request that the panel
// had is refused the second time.
func (b *browser) send(t *testing.T, method, path string, form url.Values, headers ...string) answer {
	t.Helper()
	a, err := b.try(method, path, form, headers...)
	if err != nil && (strings.Contains(err.Error(), "server sent GOAWAY") || strings.Contains(err.Error(), "client conn could not be established")) {
		t.Logf("%s %s is sent again: %v", method, path, err)
		a, err = b.try(method, path, form, headers...)
	}
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return a
}

func (b *browser) get(t *testing.T, path string, headers ...string) answer {
	t.Helper()
	return b.send(t, "GET", path, nil, headers...)
}

func (b *browser) post(t *testing.T, path string, form url.Values, headers ...string) answer {
	t.Helper()
	return b.send(t, "POST", path, form, headers...)
}

const accountPassword = "correct horse battery"

// createAccount uses a setup link, given as a path, and returns the TOTP secret.
func (b *browser) createAccount(t *testing.T, link, login string) auth.TOTP {
	t.Helper()
	totp, _ := b.redeemAccountLink(t, link, login, accountPassword)
	return totp
}

func (b *browser) redeemAccountLink(t *testing.T, link, login, password string) (auth.TOTP, answer) {
	t.Helper()
	refreshed(t) // the setup installs packages, and nginx can restart half a minute later, which cuts off a request
	page := b.get(t, link)
	m := regexp.MustCompile(`id="secret">([A-Z2-7 ]+)<`).FindStringSubmatch(page.body)
	if page.status != 200 || m == nil {
		t.Fatalf("setup page missing or without a TOTP secret: %d", page.status)
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(m[1], " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	totp := auth.TOTP{Secret: secret}
	a := b.post(t, link, url.Values{"login": {login}, "password": {password}, "password2": {password}, "code": {totp.Code(time.Now())}})
	if a.status != 200 || !strings.Contains(a.body, "recovery codes") {
		t.Fatalf("missing recovery codes after account setup: %d", a.status)
	}
	return totp, a
}

// signIn waits for the next code, because each works once.
func (b *browser) signIn(t *testing.T, login string, totp auth.TOTP) answer {
	t.Helper()
	return b.signInWithPassword(t, login, accountPassword, totp)
}

func (b *browser) signInWithPassword(t *testing.T, login, password string, totp auth.TOTP) answer {
	t.Helper()
	b.totp, b.used = totp, totp.Code(time.Now().Add(30*time.Second))
	a := b.post(t, "/login", url.Values{"login": {login}, "password": {password}, "code": {b.used}})
	if a.status != http.StatusSeeOther {
		t.Fatalf("login: %d", a.status)
	}
	return a
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

// confirm answers the question that a page asks before it does something, with a new code. It
// waits for that, because each works once. want is what the question has to say.
func (b *browser) confirm(t *testing.T, path string, question answer, want string) answer {
	t.Helper()
	if question.status != 200 || !strings.Contains(question.body, `name="confirm_code"`) || !strings.Contains(html.UnescapeString(question.body), want) {
		t.Fatalf("no question with %q: %d %s", want, question.status, question.body)
	}
	form := url.Values{}
	for _, field := range hiddenField.FindAllStringSubmatch(question.body, -1) {
		form.Add(html.UnescapeString(field[1]), html.UnescapeString(field[2]))
	}
	form.Set("confirm_code", b.freshCode(t))
	return b.post(t, path, form)
}

// agree answers a question that needs no code.
func (b *browser) agree(t *testing.T, path string, question answer, want string) answer {
	t.Helper()
	if question.status != 200 || strings.Contains(question.body, `name="confirm_code"`) || !strings.Contains(html.UnescapeString(question.body), want) {
		t.Fatalf("no question without a code, with %q: %d %s", want, question.status, question.body)
	}
	form := url.Values{}
	for _, field := range hiddenField.FindAllStringSubmatch(question.body, -1) {
		form.Add(html.UnescapeString(field[1]), html.UnescapeString(field[2]))
	}
	return b.post(t, path, form)
}

// freshCode waits for a code that was not used yet.
func (b *browser) freshCode(t *testing.T) string {
	t.Helper()
	code := func() string { return b.totp.Code(time.Now().Add(30 * time.Second)) }
	within(t, time.Minute, "there is a new code", func() bool { return code() != b.used })
	b.used = code()
	return b.used
}

// setupOutput is what "simple-panel setup" printed.
type setupOutput string

func (o setupOutput) find(t *testing.T, pattern string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)` + pattern).FindStringSubmatch(string(o))
	if m == nil {
		t.Fatalf("no %s in:\n%s", pattern, o)
	}
	return m[1]
}

// gate returns what nginx asks for in front of the panel, or "" if it asks for nothing: a server that an earlier version has
// set up has a password there.
func (o setupOutput) gate(t *testing.T) string {
	if !strings.Contains(string(o), "\n  User name: ") {
		return ""
	}
	return "panel:" + o.find(t, `^  Password: +([A-Za-z0-9]{28})\r?$`)
}

// withGate has nginx ask for a password in front of the panel, and returns what it wants.
func withGate(t *testing.T) string {
	t.Helper()
	return mustRun(t, "access", "reset").gate(t)
}
func (o setupOutput) link(t *testing.T) string {
	return o.find(t, `^  First account: https://[^/]+(/setup/\S+)\r?$`)
}
func (o setupOutput) emergency(t *testing.T) string {
	return o.find(t, `^  Emergency password of [^\n]*\n +([A-Za-z0-9]{28})\r?$`)
}

// simplePanel runs a command of the program as root.
func simplePanel(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/simple-panel", args...).CombinedOutput()
	return string(out), err
}

// startedByAdmin makes the user admin as a cloud provider does, and has every setup from now on be started by him with sudo.
func startedByAdmin(t *testing.T) {
	t.Helper()
	if exec.Command("/usr/bin/getent", "passwd", "admin").Run() != nil {
		output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "admin")
		if err := os.WriteFile("/etc/sudoers.d/admin", []byte("admin ALL=(ALL:ALL) NOPASSWD: ALL\n"), 0o440); err != nil {
			t.Fatal(err)
		}
	}
	startedBy(t, "admin")
}

// startedBy has every setup from now on be started by this user with sudo, or by root himself if it is "".
func startedBy(t *testing.T, name string) {
	t.Helper()
	uid := ""
	if name != "" {
		uid = fmt.Sprint(credential(t, name).Uid)
	}
	t.Setenv("SUDO_USER", name)
	t.Setenv("SUDO_UID", uid)
}

func mustRun(t *testing.T, args ...string) setupOutput {
	t.Helper()
	out, err := simplePanel(args...)
	if err != nil {
		t.Fatalf("simple-panel %v: %v\n%s", args, err, out)
	}
	if strings.Contains(out, "not in the audit log") {
		t.Errorf("simple-panel %v:\n%s", args, out)
	}
	return setupOutput(out)
}

// newKey creates an SSH key and returns the path of the private one.
func newKey(t *testing.T, name string) (path, public string) {
	t.Helper()
	path = "/root/sp-test-" + name
	output(t, "/usr/bin/ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", name+"@test", "-f", path)
	data, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return path, strings.TrimSpace(string(data))
}

// etc returns what a second setup must not touch. The agent looks for updates by itself, two minutes after its start, and counts
// what the sites use a minute later. So what it writes then is not in it, and neither is the time of the directory in which it
// makes the ones for that: whatever is new or gone there is found by its name.
func etc(t *testing.T) map[string]string {
	t.Helper()
	const agentDir = "/var/lib/simple-panel"
	files := map[string]string{}
	for _, dir := range []string{"/etc", "/usr/share/keyrings", agentDir, "/home", "/root/.ssh"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) || path == panelDir || path == agentDir+"/updates" || path == agentDir+"/usage" {
				return fs.SkipDir
			}
			if path == agentDir+"/usage.json" { // the agent counts the disks whenever it is time
				return nil
			}
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			st := info.Sys().(*syscall.Stat_t)
			files[path] = fmt.Sprintf("%v %d:%d", info.Mode(), st.Uid, st.Gid)
			if path != agentDir {
				files[path] += " " + info.ModTime().String()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func different(before, after map[string]string) []string {
	var paths []string
	for path := range maps.Keys(before) {
		if after[path] != before[path] {
			paths = append(paths, path)
		}
	}
	for path := range maps.Keys(after) {
		if _, ok := before[path]; !ok {
			paths = append(paths, path+" (new)")
		}
	}
	slices.Sort(paths)
	return paths
}

// journalOf returns what a unit has logged.
func journalOf(t *testing.T, unit string) string {
	t.Helper()
	exec.Command("/usr/bin/journalctl", "--sync").Run()
	return output(t, "/usr/bin/journalctl", "--no-pager", "--output=cat", "--unit="+unit)
}

// checkOwnedByPanel makes sure that no command of root left files next to the
// database.
func checkOwnedByPanel(t *testing.T) {
	t.Helper()
	cred := credential(t, api.PanelUser)
	entries, err := os.ReadDir(panelDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		checkOwner(t, filepath.Join(panelDir, entry.Name()), cred.Uid, cred.Gid, 0o600)
	}
}

// checkGate makes sure that nothing gets through the gate without its password.
func checkGate(t *testing.T, from string) {
	t.Helper()
	b := newBrowser(from)
	for _, path := range []string{"/", "/static/", "/static/x/app.css", "/login", "/setup/x", "/no/such/page", "/.well-known/acme-challenge/x", "/x/%2e%2e/login", "//login"} {
		for _, method := range []string{"GET", "POST", "HEAD", "OPTIONS", "DELETE"} {
			time.Sleep(60 * time.Millisecond) // more would be too many requests
			a, err := b.try(method, path, nil)
			if err != nil || a.status != 401 || a.header.Get("WWW-Authenticate") == "" || strings.Contains(a.body, "<form") {
				t.Errorf("%s %s without the password: %d %v", method, path, a.status, err)
			}
		}
	}
	if b.proto != "HTTP/2.0" {
		t.Errorf("the panel speaks %s", b.proto)
	}
}

// checkOpen makes sure that the panel itself answers, and that it shows nothing but the sign-in to somebody without an account.
func checkOpen(t *testing.T, from string) {
	t.Helper()
	b := newBrowser(from)
	for path, want := range map[string]int{"/": 303, "/login": 200, "/setup/x": 404, "/no/such/page": 303, "/docs": 303, "/server": 303} {
		time.Sleep(60 * time.Millisecond)
		a, err := b.try("GET", path, nil)
		if err != nil || a.status != want || a.header.Get("WWW-Authenticate") != "" || want == 303 && a.header.Get("Location") != "/login" {
			t.Errorf("%s without an account: %d %q %v, want %d", path, a.status, a.header.Get("Location"), err, want)
		}
	}
	if b.proto != "HTTP/2.0" {
		t.Errorf("the panel speaks %s", b.proto)
	}
}

// checkGateSwitch turns the password in front of the panel on and off in the panel. b has signed in.
func checkGateSwitch(t *testing.T, b *browser) {
	t.Helper()
	const password = "in front of the panel 7"
	a := b.post(t, "/server/gate", url.Values{"user": {"team"}, "password": {password}, "except": {clientIP(11) + " 2001:db8::/32"}, "confirm_code": {b.freshCode(t)}})
	if a.status != 303 {
		t.Fatalf("turn the password on: %d %s", a.status, a.body)
	}
	visitor := newBrowser(clientIP(9))
	eventually(t, "nginx asks for the password", func() bool { return visitor.get(t, "/login").status == 401 })
	checkGate(t, clientIP(9))
	b.gate = "team:" + password
	b.jobSucceeds(t, "the password in front of the panel", a)
	wantPage(t, "server page", b.get(t, "/server"), "On, user name: team")
	checkOwner(t, "/etc/simple-panel/gate.htpasswd", 0, uint32(gidOf(t, "www-data")), 0o640)
	if out, err := exec.Command("/usr/bin/grep", "-rlF", password, "/var/log", "/etc/simple-panel", "/var/lib/simple-panel", "/run/log").Output(); len(out) > 0 {
		t.Errorf("the password is in %s, %v", out, err)
	}
	mustRun(t, "setup", "--non-interactive")
	if a := visitor.get(t, "/login"); a.status != 401 {
		t.Errorf("after another setup: %d", a.status)
	}
	checkGateExcept(t, b)
	a = b.confirm(t, "/server/gate/remove", b.post(t, "/server/gate/remove", url.Values{}), "removes the password in front of the panel")
	eventually(t, "nginx asks for no password", func() bool { return visitor.get(t, "/login").status == 200 })
	b.gate = ""
	b.jobSucceeds(t, "no password in front of the panel", a)
	if exists("/etc/simple-panel/gate.htpasswd")() {
		t.Error("the password is still there")
	}
	checkOpen(t, clientIP(9))
	mustRun(t, "setup", "--non-interactive") // the agent and the setup write the same record in another order
	checkOpen(t, clientIP(9))
}

// checkGateExcept looks from which addresses nginx asks for the password in front of the panel. One is on the list already.
func checkGateExcept(t *testing.T, b *browser) {
	t.Helper()
	first, second, other, other6 := newBrowser(clientIP(11)), newBrowser(clientIP(13)), newBrowser(clientIP(14)), newBrowser("fd00:5::2")
	look := func(when string, want map[*browser]int) {
		t.Helper()
		for visitor, status := range want {
			eventually(t, fmt.Sprintf("%s: %s gets the status %d", when, visitor.from, status), func() bool {
				a, err := visitor.try("GET", "/login", nil)
				return err == nil && a.status == status && (status == 401) == (a.header.Get("WWW-Authenticate") != "")
			})
		}
	}
	look("one address", map[*browser]int{first: 200, second: 401, other: 401, other6: 401})
	if a := first.get(t, "/server"); a.status != 303 || a.header.Get("Location") != "/login" {
		t.Errorf("without the password in front of it, the panel asks for no sign-in: %d", a.status)
	}
	form := url.Values{"user": {"team"}, "except": {clientIP(11) + " " + clientIP(13) + " fd00:5::/64"}}
	question := b.post(t, "/server/gate", form)
	read := regexp.MustCompile(`name="confirm_read" value="([^"]+)"`).FindStringSubmatch(question.body)
	if question.status != 409 || read == nil || !strings.Contains(question.body, clientIP(13)+" and fd00:5::/64") {
		t.Fatalf("the form does not say which addresses are new: %d", question.status)
	}
	form.Set("confirm_read", read[1])
	form.Set("confirm_code", b.freshCode(t))
	a := b.post(t, "/server/gate", form)
	look("two addresses", map[*browser]int{first: 200, second: 200, other: 401, other6: 200})
	b.jobSucceeds(t, "more addresses", a) // whose password still counts
	// Only the connection counts, whatever somebody says about himself.
	for _, header := range []string{"CF-Connecting-IP", "X-Real-IP", "X-Forwarded-For"} {
		if a := other.get(t, "/login", header, clientIP(11)); a.status != 401 {
			t.Errorf("with a %s of somebody who is not asked: %d", header, a.status)
		}
	}
	other.gate = b.gate
	look("with the password", map[*browser]int{other: 200})
}

// setupState is what the test needs again after the reboot.
type setupState struct {
	Gate, Login string
	Secret      []byte
	Key         string
}

func TestSetupFromScratch(t *testing.T) {
	var state setupState
	if data, err := os.ReadFile(rebootFile); err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(rebootFile); err != nil {
			t.Fatal(err)
		}
		afterReboot(t, state)
		return
	}
	freshInstall(t)
	outsideNetwork(t)
	// Somebody has deleted one half of two rules. What is left looks like the whole, and
	// checkOpenPorts tries both kinds of addresses.
	exec.Command("cloud-init", "status", "--wait").Run()
	aptGet(t, "update")
	aptGet(t, "install", "ufw")
	const logged = "\nufw allow log 80/tcp comment 'mine'\n"
	for _, args := range []string{"allow 22/tcp", "allow log 80/tcp comment mine", "--force delete 4", "--force delete 1"} {
		output(t, "/usr/sbin/ufw", strings.Fields(args)...)
	}
	if left := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(left, "\nufw allow 22/tcp\n") || !strings.Contains(left, logged) {
		t.Fatalf("rules %s", left)
	}
	key, public := newKey(t, "admin")
	out := mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)
	t.Logf("simple-panel setup:\n%s", out)
	link, token := out.link(t), strings.TrimPrefix(out.link(t), "/setup/")
	refreshed(t) // PHP brings a newer library that nginx uses, so nginx starts once more

	checkOpen(t, clientIP(2))
	if strings.Contains(string(out), "User name:") || exists("/etc/simple-panel/gate.htpasswd")() {
		t.Errorf("a new server has a password in front of the panel")
	}
	b := newBrowser(clientIP(2))
	b.get(t, "/")
	if want := out.find(t, `^ +((?:[0-9A-F]{2}:){31}[0-9A-F]{2})$`); b.peer != want {
		t.Errorf("the certificate has the fingerprint %s, the setup shows %s", b.peer, want)
	}
	output(t, "/usr/bin/systemctl", "stop", serveSock, serveUnit)
	if a := b.get(t, "/login"); a.status != 502 {
		t.Errorf("without the panel: %d", a.status)
	}
	output(t, "/usr/bin/systemctl", "start", serveSock, serveUnit)
	waitActive(t, serveUnit)

	checkTLSVersions(t)
	checkOpenPorts(t)
	checkPanelNames(t, "")
	if rules := output(t, "/usr/sbin/ufw", "show", "added"); !strings.Contains(rules, logged) {
		t.Errorf("the setup has replaced a rule of the owner:\n%s", rules)
	}
	checkSetupLinkIsNotLogged(t, b, link, token)
	totp := b.createAccount(t, link, "admin")
	b.signIn(t, "admin", totp)
	checkRequests(t, b)
	checkInstalledServices(t)
	checkOwnedByPanel(t)
	checkGateSwitch(t, b)

	before, active := etc(t), activations(t)
	again := mustRun(t, "setup", "--non-interactive")
	t.Logf("simple-panel setup, the second time:\n%s", again)
	if changed := different(before, etc(t)); len(changed) > 0 {
		t.Errorf("the second setup changed %v", changed)
	}
	if changed := different(active, activations(t)); len(changed) > 0 {
		t.Errorf("the second setup restarted %v", changed)
	}
	if strings.Contains(string(again), "/setup/") || strings.Contains(string(again), "Emergency") {
		t.Errorf("the second setup shows secrets:\n%s", again)
	}

	gate := withGate(t)
	checkGate(t, clientIP(2))
	// The same without the panel: none of these requests is for it.
	output(t, "/usr/bin/systemctl", "stop", serveSock, serveUnit)
	checkGate(t, clientIP(3))
	output(t, "/usr/bin/systemctl", "start", serveSock, serveUnit)
	waitActive(t, serveUnit)
	gate = checkAccessCommands(t, gate)
	checkUserReset(t, gate)
	checkLoginOverSSH(t, key)

	state = setupState{Gate: gate, Login: "admin", Key: key, Secret: totp.Secret}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if !t.Failed() {
		if err := os.WriteFile(rebootFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// afterReboot makes sure that the whole server comes back by itself.
func afterReboot(t *testing.T, state setupState) {
	for _, unit := range append([]string{"nginx.service", "mariadb.service", "fail2ban.service", "ssh.service", "cron.service", "ufw.service"}, panelUnits...) {
		waitActive(t, unit)
	}
	outsideNetwork(t)
	b := newBrowser(clientIP(2))
	eventually(t, "the panel answers", func() bool { a, err := b.try("GET", "/", nil); return err == nil && a.status == 401 })
	checkGate(t, clientIP(2))
	b.gate = state.Gate
	if a := b.get(t, "/login"); a.status != 200 {
		t.Errorf("login page after the reboot: %d", a.status)
	}
	checkOpenPorts(t)
	checkLoginOverSSH(t, state.Key)
	eventually(t, "fail2ban has all jails", func() bool {
		out, _ := exec.Command("/usr/bin/fail2ban-client", "status").Output()
		return strings.Contains(string(out), "Jail list:\tsshd\n")
	})
	if state := property(t, stockFPM, "ActiveState"); state != "inactive" {
		t.Errorf("the stock PHP service is %s", state)
	}
}

// What the setup finds out about a server before it changes anything, with the real
// programs: the session that it runs in, the rules of ufw and the settings of sshd.
func TestSetupLooksAtSSHFirst(t *testing.T) {
	exec.Command("cloud-init", "status", "--wait").Run()
	output(t, "/usr/bin/apt-get", "update")
	aptGet(t, "install", "ufw")
	startedByAdmin(t)
	outsideNetwork(t)
	_, key := newKey(t, "admin")
	rootKey, public := newKey(t, "root")
	if err := os.MkdirAll("/root/.ssh", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/root/.ssh/authorized_keys", []byte(public+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := clientIP(5)
	setup := func() string {
		t.Helper()
		out, err := ssh(t, client, "root@"+serverIP, proof{key: rootKey},
			"SUDO_USER=admin simple-panel setup --non-interactive --domain=panel.test --email=a@example.com --admin-key='"+key+"'")
		if err == nil {
			t.Fatalf("the setup went through:\n%s", out)
		}
		return out
	}
	const dropIn = "/etc/ssh/sshd_config.d/10-test.conf"
	configure := func(conf string) {
		t.Helper()
		if err := os.WriteFile(dropIn, []byte(conf+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The key would be put where sshd does not look. sshd itself is not told, so that
	// this test can still log in.
	for conf, want := range map[string]string{
		"AuthorizedKeysFile /etc/ssh/keys/%u": "reads /etc/ssh/keys/%u",
		"PubkeyAuthentication no":             "accepts no keys",
		"PasswordAuthentication yes\nAuthenticationMethods publickey,password password":          "wants more than a key",
		"PasswordAuthentication yes\nMatch User admin\nAuthenticationMethods publickey,password": "wants more than a key",
		"Match User admin\nAuthorizedKeysFile none":                                              "reads none",
		// It may not let him in at all, which only sshd can tell for a Match block.
		"Match User admin\nDenyUsers admin":                                        `"DenyUsers admin" below "Match User admin"`,
		"AllowUsers root admin\nMatch User admin\nAllowGroups wheel":               `"AllowGroups wheel" below "Match User admin"`,
		"Match Address " + client + "/32\nAllowGroups root":                        `"AllowGroups root" below "Match Address`,
		"Match Address " + client + "/32\nPubkeyAuthentication no":                 `"PubkeyAuthentication no" below "Match Address`,
		"DenyUsers bob\nMatch Address 0.0.0.0/0 User admin\nDenyUsers x@y admin\n": `"DenyUsers x@y"`,
	} {
		configure(conf)
		if out := setup(); !strings.Contains(out, want) || !strings.Contains(out, "10-test.conf") {
			t.Errorf("%q:\n%s", conf, out)
		}
	}

	// It gets as far as that if the rules do not lock this session out.
	const goesOn = "reads none"
	configure("Match User admin\nAuthorizedKeysFile none")
	refused := "this session comes from " + client + ", and the rules of the firewall"
	const office = "allow from 203.0.113.0/24 to any port 22 proto tcp"
	rules := func() string { return output(t, "/usr/sbin/ufw", "show", "added") }
	output(t, "/usr/sbin/ufw", strings.Fields(office)...)
	before := etc(t)
	if out := setup(); !strings.Contains(out, refused) || !strings.Contains(out, "Nothing was changed") {
		t.Errorf("%s:\n%s", office, out)
	}
	if changed := different(before, etc(t)); len(changed) > 0 {
		t.Errorf("changed: %v", changed)
	}
	for rule, want := range map[string]string{
		"allow from " + client + " to any port 22 proto tcp": goesOn,
		"prepend deny from " + client:                        refused,
		"limit from 198.18.0.0/24 to any port 22 proto tcp":  goesOn,
		"allow from " + client:                               goesOn,
		"allow from " + client + " to any app OpenSSH":       goesOn,
		"allow 22":                        goesOn,
		"limit 22/tcp":                    goesOn,
		"allow OpenSSH":                   goesOn,
		"allow log 20:30/tcp":             goesOn,
		"allow in on eth9 to any port 22": refused,
		"allow 22/udp":                    refused,
		"allow out 22/tcp":                refused,
		"allow from " + client + " port 1000 to any port 22 proto tcp": refused,
	} {
		output(t, "/usr/sbin/ufw", strings.Fields(rule)...)
		// Its files say the same as its output.
		stored, err := firewall.ReadStored("/")
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(rules()) {
			text, _, _ := strings.Cut(strings.TrimSpace(line), " comment ")
			if v4, v6 := stored.Places(text); strings.HasPrefix(text, "ufw ") && v4 < 0 && v6 < 0 {
				t.Errorf("%q is in no file of ufw", text)
			}
		}
		if out := setup(); !strings.Contains(out, want) {
			t.Errorf("%s:\n%s\n%s", rule, out, rules())
		}
		output(t, "/usr/sbin/ufw", append([]string{"delete"}, strings.Fields(strings.TrimPrefix(rule, "prepend "))...)...)
	}
	// A rule of the owner against one kind of addresses is not replaced.
	output(t, "/usr/sbin/ufw", "allow", "from", "0.0.0.0/0", "to", "any", "port", "22", "proto", "tcp")
	output(t, "/usr/sbin/ufw", "deny", "from", "::/0", "to", "any", "port", "22", "proto", "tcp")
	halves := rules()
	out := setup()
	_, remove, found := strings.Cut(out, `the firewall rule "ufw deny 22/tcp" closes port 22/tcp for IPv6, which this server needs; to remove it, run: ufw `)
	if !found || rules() != halves {
		t.Errorf("IPv6 is denied:\n%s\n%s", out, rules())
	}
	remove, _, _ = strings.Cut(remove, "\n")
	output(t, "/usr/sbin/ufw", strings.Fields(remove)...)
	if left := rules(); strings.Contains(left, "deny") || !strings.Contains(left, "\nufw allow 22/tcp\n") {
		t.Errorf("after %q:\n%s", remove, left)
	}
	if out := setup(); !strings.Contains(out, goesOn) {
		t.Errorf("after %q:\n%s", remove, out)
	}
	output(t, "/usr/sbin/ufw", "delete", "allow", "22/tcp")

	// The firewall is on, and lets in whatever no rule is about. That is how this session
	// got in, and the setup would end it.
	for _, args := range []string{"allow in on eth9 to any port 22", "default allow incoming", "--force enable"} {
		output(t, "/usr/sbin/ufw", strings.Fields(args)...)
	}
	if out := setup(); !strings.Contains(out, refused) {
		t.Errorf("a firewall that lets everybody in:\n%s\n%s", out, rules())
	}
	for _, args := range []string{"disable", "default deny incoming", "delete allow in on eth9 to any port 22"} {
		output(t, "/usr/sbin/ufw", strings.Fields(args)...)
	}
	// The advice, for a rule against this address, lets it in.
	output(t, "/usr/sbin/ufw", "deny", "from", client)
	_, advice, _ := strings.Cut(setup(), "To let it in, run: ")
	advice, _, _ = strings.Cut(advice, ".\n")
	advice = strings.TrimSuffix(strings.TrimSpace(advice), ".")
	if !strings.HasPrefix(advice, "ufw prepend allow from "+client+" to any port 22") {
		t.Fatalf("advice %q", advice)
	}
	output(t, "/usr/sbin/ufw", strings.Fields(advice)[1:]...)
	if out := setup(); !strings.Contains(out, goesOn) {
		t.Errorf("after %q:\n%s\n%s", advice, out, rules())
	}
	if _, err := os.Stat("/home/admin/.ssh"); err == nil {
		t.Error("the administrator has got the key")
	}
}

// checkPanelNames makes sure that the panel answers at its addresses and at its domain, if
// it has one. For any other name, for example that of a site, nginx does not even show the certificate
// of the panel: the site would get the cookie of the session.
func checkPanelNames(t *testing.T, domain string) {
	t.Helper()
	b := newBrowser(clientIP(6))
	names := map[string]bool{
		serverIP: true, "[" + serverIPv6 + "]": true, "192.0.2.77": true, // behind NAT it does not know its own
		"shop.example.com": false, "SHOP.example.com": false, "shop.example.com.": false, "localhost": false, "1.2.3.4.example.com": false, "panel-test": false,
	}
	if domain != "" {
		names[domain], names[strings.ToUpper(domain)], names[domain+"."] = true, true, true
		names["x"+domain], names[domain+".example.com"], names[strings.Replace(domain, ".", "-", 1)] = false, false, false
	}
	for name, answers := range names {
		a, err := b.try("GET", "https://"+name+"/login", nil)
		if answers && (err != nil || a.status != 200) || !answers && !isUnknownName(err) {
			t.Errorf("the panel as %s: %d, %v, want an answer: %v\n%.200s", name, a.status, err, answers, a.body)
		}
		time.Sleep(150 * time.Millisecond) // nginx limits the rate
	}
}

// isUnknownName reports whether nginx has ended a connection because it has no server with the name.
func isUnknownName(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unrecognized name")
}

func checkTLSVersions(t *testing.T) {
	t.Helper()
	for version, want := range map[uint16]bool{tls.VersionTLS10: false, tls.VersionTLS11: false, tls.VersionTLS12: true, tls.VersionTLS13: true} {
		conn, err := dialOutside(t.Context(), clientIP(2), "tcp", serverIP+":443")
		if err != nil {
			t.Fatal(err)
		}
		err = tls.Client(conn, &tls.Config{InsecureSkipVerify: true, MinVersion: version, MaxVersion: version}).HandshakeContext(t.Context())
		conn.Close()
		if (err == nil) != want {
			t.Errorf("%s: %v", tls.VersionName(version), err)
		}
	}
}

// checkOpenPorts tries ports on which something listens.
func checkOpenPorts(t *testing.T) {
	t.Helper()
	const tcpProbe, udpProbe = 9100, 9101
	probe, err := net.Listen("tcp", fmt.Sprintf(":%d", tcpProbe))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	for _, host := range []string{serverIP, serverIPv6} {
		from := clientIP(2)
		if host == serverIPv6 {
			from = "fd00:5::2"
		}
		for port, want := range map[int]bool{22: true, 80: true, 443: true, 3306: false, tcpProbe: false} {
			if got := reaches(from, host, port); got != want {
				t.Errorf("port %d of %s can be reached from outside: %v, want %v", port, host, got, want)
			}
		}
		if !answersQUIC(t, from, host) {
			t.Errorf("nginx does not answer from outside on UDP port 443 of %s", host)
		}
		if reachesUDP(t, from, host, udpProbe) {
			t.Errorf("UDP port %d of %s can be reached from outside", udpProbe, host)
		}
	}
	rules := output(t, "/usr/sbin/ufw", "show", "added")
	if n := strings.Count(rules, "\nufw "); n != 4 {
		t.Errorf("%d firewall rules, want 4:\n%s", n, rules)
	}
	if n := sql(t, "SELECT @@max_connections"); n != "400" {
		t.Errorf("max_connections = %s", n)
	}
	for _, line := range strings.Split(output(t, "/usr/bin/ss", "-Hltn", "sport = :3306"), "\n") {
		if line != "" && !strings.Contains(line, "127.0.0.1:3306") {
			t.Errorf("MariaDB listens at %s", line)
		}
	}
}

// answersQUIC asks for a version of QUIC that does not exist. The answer lists those
// that the server knows (RFC 9000, section 6).
func answersQUIC(t *testing.T, from, host string) bool {
	t.Helper()
	conn, err := dialOutside(t.Context(), from, "udp", net.JoinHostPort(host, "443"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	packet := make([]byte, 1200)
	copy(packet, "\xc0\x0a\x0a\x0a\x0a\x08clientid\x08serverid")
	answer := make([]byte, 1500)
	for range 3 {
		conn.Write(packet)
		conn.SetReadDeadline(time.Now().Add(time.Second))
		if n, err := conn.Read(answer); err == nil {
			return n > 5 && string(answer[1:5]) == "\x00\x00\x00\x00"
		}
	}
	return false
}

func reachesUDP(t *testing.T, from, host string, port int) bool {
	t.Helper()
	server, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(host), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	conn, err := dialOutside(t.Context(), from, "udp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for range 3 {
		conn.Write([]byte("x"))
	}
	server.SetReadDeadline(time.Now().Add(time.Second))
	_, _, err = server.ReadFromUDP(make([]byte, 8))
	return err == nil
}

// checkSetupLinkIsNotLogged asks for a setup link in every way that nginx might
// log, before it is used.
func checkSetupLinkIsNotLogged(t *testing.T, b *browser, link, token string) {
	t.Helper()
	page := b.get(t, link)
	if got := page.header.Values("Referrer-Policy"); !slices.Equal(got, []string{"strict-origin"}) {
		t.Errorf("Referrer-Policy of the setup page through nginx = %q", got)
	}
	static := regexp.MustCompile(`/static/[^"]+/app\.css`).FindString(page.body)
	if static == "" {
		t.Fatal("the setup page has no stylesheet")
	}
	anonymous, wrong := newBrowser(clientIP(4)), newBrowser(clientIP(4))
	wrong.gate = "panel:wrong"
	for _, client := range []*browser{b, anonymous, wrong} {
		client.get(t, link)
		client.get(t, "/%73etup/"+token)
		client.get(t, "//setup//"+token)
		client.get(t, static, "Referer", client.base+link)
	}
	b.get(t, "/SETUP/"+token)
	// The error log has the request when the panel does not answer.
	output(t, "/usr/bin/systemctl", "stop", serveSock, serveUnit)
	b.get(t, link)
	b.get(t, static, "Referer", b.base+link)
	output(t, "/usr/bin/systemctl", "start", serveSock, serveUnit)
	waitActive(t, serveUnit)
	logs, _ := exec.Command("/usr/bin/grep", "-rl", token, "/var/log", "/etc", "/run/log").Output()
	if len(logs) > 0 {
		t.Errorf("the setup link is in %s", logs)
	}
	exec.Command("/usr/bin/journalctl", "--sync").Run()
	if strings.Contains(output(t, "/usr/bin/journalctl", "--no-pager"), token) {
		t.Error("the setup link is in the journal")
	}
	access, err := os.ReadFile("/var/log/simple-panel/nginx/panel-access.log")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(access), `"GET [setup link]" 200`) || !strings.Contains(string(access), `"GET `+static+`" 200`) {
		t.Errorf("the access log misses requests:\n%s", access)
	}
}

// checkRequests looks at what nginx makes of the requests of a user.
func checkRequests(t *testing.T, b *browser) {
	t.Helper()
	page := b.get(t, "/sites")
	if page.status != 200 {
		t.Errorf("the list of sites: %d", page.status)
	}
	// Several pages at once, with all their files.
	files := regexp.MustCompile(`/static/[^"]+`).FindAllString(page.body, -1)
	if len(files) < 4 {
		t.Fatalf("files of the page: %v", files)
	}
	results := make(chan int)
	for range 3 {
		for _, path := range append([]string{"/sites"}, files...) {
			go func() {
				a, _ := b.try("GET", path, nil)
				results <- a.status
			}()
		}
	}
	for range 3 * (len(files) + 1) {
		if status := <-results; status != 200 {
			t.Errorf("status %d while a few pages load", status)
		}
	}
	// Far too many.
	for range 120 {
		go func() {
			a, _ := b.try("GET", "/login", nil)
			results <- a.status
		}()
	}
	refused := 0
	for range 120 {
		if <-results == http.StatusTooManyRequests {
			refused++
		}
	}
	if refused < 30 {
		t.Errorf("only %d of 120 requests at once were refused", refused)
	}
	time.Sleep(5 * time.Second)

	checkForms(t, b)

	// The panel sees the real address, whatever the client says, and only it.
	stranger := newBrowser(clientIP(5))
	stranger.gate = b.gate
	form := url.Values{"login": {"nobody"}, "password": {"x"}, "code": {"1"}}
	a := stranger.post(t, "/login", form, "X-Real-IP", "8.8.8.8", "X-Real-IP", "8.8.4.4", "X-Forwarded-For", "8.8.8.8")
	if a.status != 422 {
		t.Errorf("failed login: %d", a.status)
	}
	eventually(t, "the failed login has the address", func() bool {
		return strings.Contains(journalOf(t, serveUnit), clientIP(5)+" login failed")
	})
	if strings.Contains(journalOf(t, serveUnit), "8.8.") {
		t.Error("the panel believed the client")
	}
	// The check of the panel compares the name and the port.
	if a := stranger.post(t, "/login", form, "Origin", stranger.base); a.status != 422 {
		t.Errorf("form from the panel: %d", a.status)
	}
	for _, origin := range []string{"https://" + serverIP + ":8443", "https://evil.example"} {
		if a := stranger.post(t, "/login", form, "Origin", origin); a.status != 403 {
			t.Errorf("form from %s: %d", origin, a.status)
		}
	}
}

// setupPHP is the version that the setup installs, and stockFPM the service that comes with it.
var (
	setupPHP = ident.DefaultPHP().String()
	stockFPM = "php" + setupPHP + "-fpm.service"
)

func checkInstalledServices(t *testing.T) {
	t.Helper()
	if state := property(t, stockFPM, "LoadState"); state != "masked" {
		t.Errorf("the stock PHP service is %s", state)
	}
	if log := output(t, "/usr/bin/journalctl", "--no-pager", "--quiet", "--unit="+stockFPM); strings.Contains(log, "Started") {
		t.Errorf("the stock PHP service ran:\n%s", log)
	}
	if list, err := call[api.PHPList](t, api.OpPHPList, struct{}{}); err != nil || fmt.Sprint(list.Versions) != "["+setupPHP+"]" {
		t.Errorf("php.list = %v, %v", list.Versions, err)
	}
	for _, name := range []string{"nginx", "mariadb-server", "php" + setupPHP + "-fpm", "certbot", "restic", "cron", "unattended-upgrades"} {
		if version(t, name) == "" {
			t.Errorf("%s is not installed", name)
		}
	}
	// Nothing else came along that listens, such as a mail server.
	for line := range strings.Lines(output(t, "/usr/bin/ss", "-Hltnp")) {
		if !regexp.MustCompile(`"(sshd|nginx|mariadbd|systemd-resolve|systemd)"`).MatchString(line) {
			t.Errorf("something else listens: %s", line)
		}
	}
	debug := unattendedUpgrade(t, "--dry-run", "--debug")
	for _, origin := range []string{"origin=Debian,codename=trixie-security", "site=packages.sury.org", "site=nginx.org", "site=dlm.mariadb.com"} {
		_, allowed, _ := strings.Cut(debug, "Allowed origins are: ")
		if allowed, _, _ = strings.Cut(allowed, "\n"); !strings.Contains(strings.ReplaceAll(allowed, "${distro_codename}", "trixie"), origin) {
			t.Errorf("unattended-upgrades does not cover %s: %s", origin, allowed)
		}
	}
	dump := output(t, "/usr/bin/apt-config", "dump")
	for _, want := range []string{`APT::Periodic::Unattended-Upgrade "1";`, `APT::Periodic::Update-Package-Lists "1";`} {
		if !strings.Contains(dump, want) {
			t.Errorf("apt has no %s", want)
		}
	}
	checkOwner(t, "/etc/simple-panel/setup.json", 0, 0, 0o600)
	checkOwner(t, "/etc/simple-panel/tls/panel/certificate.pem", 0, 0, 0o600)
	checkOwner(t, "/etc/sudoers.d/simple-panel", 0, 0, 0o440)
	output(t, "/usr/sbin/visudo", "-c")
}

func checkAccessCommands(t *testing.T, gate string) (newGate string) {
	t.Helper()
	status := func(from, gate string, want int) {
		t.Helper()
		b := newBrowser(from)
		b.gate = gate
		var a answer
		eventually(t, fmt.Sprintf("%s gets the status %d", from, want), func() bool {
			var err error
			a, err = b.try("GET", "/login", nil)
			return err == nil && a.status == want
		})
		if want == 403 && a.header.Get("WWW-Authenticate") != "" {
			t.Error("an address that is not allowed is asked for the password")
		}
	}
	mustRun(t, "access", "allow", "192.0.2.0/24")
	status(clientIP(2), "", 403)
	status(clientIP(2), gate, 403)
	status("fd00:5::2", gate, 403)
	mustRun(t, "access", "allow", clientIP(2), "fd00:5::/64")
	status(clientIP(2), "", 401)
	status(clientIP(2), gate, 200)
	status("fd00:5::2", gate, 200)
	status(clientIP(3), gate, 403)

	// A broken configuration elsewhere: nothing changes.
	broken := "/etc/simple-panel/nginx/sites/broken.conf"
	if err := os.WriteFile(broken, []byte("nonsense;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := etc(t)
	for _, args := range [][]string{{"access", "allow", "--any"}, {"access", "allow", "192.0.2.1"}, {"access", "reset"}, {"access", "off"}} {
		if out, err := simplePanel(args...); err == nil || !strings.Contains(out, "nonsense") {
			t.Errorf("%v with a broken configuration: %v\n%s", args, err, out)
		}
	}
	for path := range before {
		// Files that were put back have a new time, and so have their directories.
		if a, b := fields(before[path]), fields(etcOf(path)); a != b {
			t.Errorf("%s is %s, was %s", path, b, a)
		}
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	status(clientIP(2), gate, 200)
	status(clientIP(3), gate, 403)
	mustRun(t, "access", "allow", "--any")
	status(clientIP(3), gate, 200)

	// Copies that an editor or the owner left do not count.
	for _, name := range []string{".old", "~"} {
		if err := os.WriteFile("/etc/simple-panel/nginx/panel-access.conf"+name, []byte("deny all;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// One command at a time.
	hold := exec.Command("/usr/bin/flock", "/run/simple-panel-setup.lock", "/usr/bin/sleep", "60")
	hold.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := hold.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the lock is taken", func() bool {
		return exec.Command("/usr/bin/flock", "--nonblock", "/run/simple-panel-setup.lock", "/usr/bin/true").Run() != nil
	})
	for _, args := range [][]string{{"setup", "--non-interactive"}, {"ssh", "confirm"}, {"access", "reset"}, {"access", "off"}, {"access", "allow", "192.0.2.1"}} {
		if out, err := simplePanel(args...); err == nil || !strings.Contains(out, "another simple-panel command") {
			t.Errorf("%v while another command runs: %v\n%s", args, err, out)
		}
	}
	syscall.Kill(-hold.Process.Pid, syscall.SIGKILL)
	hold.Wait()

	mustRun(t, "access", "off")
	status(clientIP(6), "", 200)
	newGate = withGate(t)
	status(clientIP(6), gate, 401)
	status(clientIP(6), newGate, 200)
	return newGate
}

// fields leaves out the time.
func fields(state string) string { return strings.Join(strings.Fields(state)[:2], " ") }

func etcOf(path string) string {
	info, err := os.Lstat(path)
	if err != nil {
		return "- -"
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%v %d:%d", info.Mode(), st.Uid, st.Gid)
}

func checkUserReset(t *testing.T, gate string) {
	t.Helper()
	if out, err := simplePanel("user", "reset", "nobody"); err == nil || !strings.Contains(out, "there is no account with this login") {
		t.Errorf("reset of an unknown account: %v\n%s", err, out)
	}
	link := mustRun(t, "user", "reset", "admin").find(t, `^  https://[^/]+(/setup/\S+)$`)
	b := newBrowser(clientIP(7))
	b.gate = gate
	b.signIn(t, "admin", b.createAccount(t, link, "admin"))

	// Another one, which is deleted while it is signed in.
	other := newBrowser(clientIP(7))
	other.gate = gate
	other.signIn(t, "anna", other.createAccount(t, mustRun(t, "user", "add", "anna").find(t, `^  https://[^/]+(/setup/\S+)$`), "anna"))
	if list := string(mustRun(t, "user", "list")); !strings.Contains(list, "\nadmin ") || !strings.Contains(list, "\nanna ") {
		t.Errorf("accounts:\n%s", list)
	}
	if a := other.get(t, "/account"); a.status != 200 || !strings.Contains(a.body, "All accounts of this panel") {
		t.Errorf("the page of the new account: %d", a.status)
	}
	mustRun(t, "user", "delete", "anna")
	if a := other.get(t, "/account"); a.status != 303 {
		t.Errorf("the session of the deleted account goes on: %d", a.status)
	}
	if out, err := simplePanel("user", "delete", "admin"); err == nil || !strings.Contains(out, "the last account") {
		t.Errorf("the last account was deleted: %v\n%s", err, out)
	}
	checkOwnedByPanel(t)
}

// proof is how somebody logs in over SSH: with a key, or with a password that is
// typed so many times.
type proof struct {
	key, password string
	tries         int
}

// sshClient is the OpenSSH client outside, for this server.
func sshClient(t *testing.T, from, target string, by proof, command string, options ...string) *exec.Cmd {
	t.Helper()
	args := []string{"netns", "exec", outside, "/usr/bin/ssh", "-b", from,
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "-o", "ConnectTimeout=5"}
	env := os.Environ()
	if by.key != "" {
		args = append(args, "-i", by.key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes")
	} else {
		answer := filepath.Join(t.TempDir(), "askpass")
		if err := sysruntest.WriteProgram(answer, []byte("#!/bin/sh\necho '"+by.password+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-o", "PubkeyAuthentication=no", "-o", fmt.Sprintf("NumberOfPasswordPrompts=%d", max(by.tries, 1)))
		env = append(env, "SSH_ASKPASS="+answer, "SSH_ASKPASS_REQUIRE=force")
	}
	cmd := exec.Command("/usr/sbin/ip", append(append(args, options...), target, command)...)
	cmd.Env = env
	return cmd
}

func ssh(t *testing.T, from, target string, by proof, command string, options ...string) (string, error) {
	t.Helper()
	out, err := sshClient(t, from, target, by, command, options...).CombinedOutput()
	return string(out), err
}

func checkLoginOverSSH(t *testing.T, key string) {
	t.Helper()
	out, err := ssh(t, clientIP(2), "admin@"+serverIP, proof{key: key}, "sudo -n id -u")
	if err != nil || strings.TrimSpace(out) != "0" {
		t.Errorf("the administrator over SSH: %v %s", err, out)
	}
}

// lockedBuffer is the output of a program that is still running.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}
