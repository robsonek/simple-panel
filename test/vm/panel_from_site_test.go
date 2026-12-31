//go:build vm

package vm

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// Somebody has taken over a site, and tries the panel from there: it has the port of the websites, which every site reaches.
func TestSetupPanelFromInsideASite(t *testing.T) {
	needCleanBase(t)
	freshInstall(t)
	stopDailyApt(t)
	outsideNetwork(t)
	const name = "panel.example.com"
	_, public := newKey(t, "admin")
	mustRun(t, "setup", "--non-interactive", "--domain", name, "--admin-key", public)
	refreshed(t)

	// Further addresses of the server: two that an interface has, and a whole network that only the kernel knows.
	const second, second6, inNetwork = "198.51.100.99", "2001:db8:99::1", "10.77.0.5"
	output(t, "/usr/sbin/ip", "address", "add", second+"/32", "dev", "lo")
	output(t, "/usr/sbin/ip", "address", "add", second6+"/128", "dev", "lo")
	output(t, "/usr/sbin/ip", "route", "add", "local", "10.77.0.0/24", "dev", "lo")

	closed, open := phpSpec(t, "closed.test", setupPHP), allowing(t, phpSpec(t, "open.test", setupPHP), "443")
	for _, spec := range []api.SiteSpec{closed, open} {
		mustApply(t, spec)
		put(t, spec, "public/shell.php", shell)
		put(t, spec, "public/index.php", "<?php echo 'a site';")
	}
	ask := func(host, at, from, path string) string {
		if strings.Contains(at, ":") {
			at = "[" + at + "]"
		}
		command := fmt.Sprintf("curl -sk --max-time 10 --resolve '%s:443:%s' -w '\\nstatus %%{http_code}' 'https://%s%s'", host, at, host, path)
		if from != "" {
			command += " --interface " + from
		}
		return command
	}
	refused := func(when string, spec api.SiteSpec) {
		t.Helper()
		if got := php(t, spec, ask("open.test", "127.0.0.1", "", "/")); !strings.Contains(got, "a site") {
			t.Fatalf("%s, %s: it does not reach the other site, so this proves nothing: %s", when, spec.Domain, got)
		}
		for _, way := range [][2]string{
			{"127.0.0.1", ""}, {"127.0.0.1", "127.9.9.9"}, {"::1", ""},
			{serverIP, ""}, {serverIP, "127.0.0.1"}, {serverIP, second}, {serverIP, inNetwork}, {second, serverIP}, {inNetwork, second},
			{serverIPv6, ""}, {serverIPv6, second6}, {second6, serverIPv6},
		} {
			for _, path := range []string{"/login", "/setup/x", "/static/x"} {
				got := php(t, spec, ask(name, way[0], way[1], path))
				if !strings.Contains(got, "status 403") || !strings.Contains(got, "does not answer this server itself") || strings.Contains(got, "<") {
					t.Errorf("%s, %s: the panel at %s, from %q: %s", when, spec.Domain, way[0], way[1], got)
				}
			}
		}
	}
	visitor := newBrowser(clientIP(2))
	outside := func(when string, want int) {
		t.Helper()
		eventually(t, when+", the panel answers somebody else", func() bool {
			a, err := visitor.try("GET", "/login", nil)
			return err == nil && a.status == want
		})
	}
	outside("at the beginning", 200)
	for _, header := range []string{"CF-Connecting-IP", "X-Real-IP", "X-Server-IP", "X-Forwarded-For"} {
		if got := php(t, open, ask(name, serverIP, "", "/login")+" -H '"+header+": "+clientIP(2)+"'"); !strings.Contains(got, "does not answer this server itself") {
			t.Errorf("with a %s of somebody else: %s", header, got)
		}
	}
	refused("at the beginning", closed)
	refused("at the beginning", open)

	// The list of addresses does not help a site if there is one of the server in it.
	mustRun(t, "access", "allow", clientIP(2), "127.0.0.0/8", serverIP, second, "::1")
	outside("with a list", 200)
	if got := php(t, open, ask(name, serverIP, second, "/login")); !strings.Contains(got, "does not answer this server itself") {
		t.Errorf("from an address on the list: %s", got)
	}
	mustRun(t, "access", "allow", "--any")

	// A site that leads to the panel.
	for i, target := range []string{"https://127.0.0.1", "https://" + serverIP, "https://[" + serverIPv6 + "]"} {
		at := parse(t, ident.ParseProxyTarget, target)
		spec := phpSpec(t, fmt.Sprintf("proxy%d.test", i), setupPHP)
		spec.Kind, spec.PHP, spec.PublicDir, spec.Proxy, spec.AnyCertificate = api.KindProxy, nil, ident.PublicDir{}, &at, true
		if _, err := call[struct{}](t, api.OpSiteApply, spec); err != nil {
			var reported *rpc.Error
			if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict {
				t.Errorf("a proxy to %s: %v", target, err)
			}
			t.Logf("a proxy to %s is refused: %v", target, err)
			continue
		}
		// nginx passes the name of the site on, so it finds the site once more and not the panel, until the limit of the site
		// for connections ends that.
		a, err := visitor.try("GET", "http://"+spec.Domain.String()+"/login", nil)
		if err == nil && (a.status < 400 || strings.Contains(a.body, "<form")) {
			t.Errorf("a proxy to %s: %d %.300s", target, a.status, a.body)
		}
		t.Logf("a proxy to %s: %d, %v", target, a.status, err)
		spec.Enabled = false
		mustApply(t, spec)
	}

	// The panel starts again and has no agent to ask. It goes by what it knew before.
	output(t, "/usr/bin/systemctl", "stop", agentSock, agentUnit)
	output(t, "/usr/bin/systemctl", "mask", "--runtime", agentSock, agentUnit) // the panel would start them
	output(t, "/usr/bin/systemctl", "restart", serveUnit)
	outside("started again without the agent", 200)
	if got := php(t, open, ask(name, serverIP, second, "/login")); !strings.Contains(got, "status 403") {
		t.Errorf("started again without the agent, from another address of the server: %s", got)
	}
	// After a stop it knows nothing any more, and answers nobody until the agent does.
	output(t, "/usr/bin/systemctl", "stop", serveSock, serveUnit)
	output(t, "/usr/bin/systemctl", "start", serveSock, serveUnit)
	outside("without the agent", 503)
	if got := php(t, open, ask(name, serverIP, second, "/login")); !strings.Contains(got, "status 503") {
		t.Errorf("without the agent, from another address of the server: %s", got)
	}
	refusedAtOnce := php(t, open, ask(name, serverIP, "", "/login"))
	if !strings.Contains(refusedAtOnce, "status 403") {
		t.Errorf("without the agent, at its own address: %s", refusedAtOnce)
	}
	output(t, "/usr/bin/systemctl", "unmask", "--runtime", agentSock, agentUnit)
	output(t, "/usr/bin/systemctl", "start", agentSock, agentUnit)
	outside("with the agent again", 200)

	// Names that nobody has, and those of a site, never lead to the panel; and it has no HTTP/3.
	if a := visitor.get(t, "https://open.test/"); a.body != "a site" {
		t.Errorf("the site: %d %.200s", a.status, a.body)
	}
	if a, err := visitor.try("GET", "https://nobody.test/login", nil); err == nil && (a.status != 421 || strings.Contains(a.body, "<form")) {
		t.Errorf("a name that nobody has: %d", a.status)
	}
}
