//go:build vm

package vm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// opensAllTheTime opens https://NAME/ at this interval, as a browser that knows the authority does. stop returns how often it got each
// answer: a status with where it leads, or what was wrong.
func opensAllTheTime(roots *x509.CertPool, name string, every time.Duration) (stop func() map[string]int) {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", publicIP+":443")
		}}}
	got, end := map[string]int{}, make(chan struct{})
	var mu sync.Mutex
	var all sync.WaitGroup
	all.Go(func() {
		for {
			select {
			case <-end:
				return
			case <-time.After(every):
			}
			all.Go(func() {
				res, err := client.Get("https://" + name + "/")
				answer := fmt.Sprint(err)
				if err == nil {
					res.Body.Close()
					answer = strings.TrimSpace(fmt.Sprint(res.StatusCode, " ", res.Header.Get("Location")))
				}
				mu.Lock()
				defer mu.Unlock()
				got[answer]++
			})
		}
	})
	return func() map[string]int { close(end); all.Wait(); return got }
}

// proxyToHTTPS stands in front of this server for a name. It sends everybody from http to https, also Let's Encrypt, asks this server
// over https as well, and believes any certificate. Its address is one that the agent takes for that of a proxy.
func proxyToHTTPS(t *testing.T, name string) {
	t.Helper()
	const address = "104.16.0.10"
	self, err := agent.SelfSigned([]string{name}, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	both := filepath.Join(t.TempDir(), "edge.pem")
	if err := os.WriteFile(both, self, 0o600); err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "https", Host: publicIP + ":443"})
			r.Out.Host = name
		},
		Transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: name, InsecureSkipVerify: true}},
	}
	plain := &http.Server{Addr: "127.0.0.1:18080", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+name+r.URL.RequestURI(), http.StatusMovedPermanently)
	})}
	edge := &http.Server{Addr: "127.0.0.1:18443", Handler: proxy}
	go func() { _ = plain.ListenAndServe() }()
	go func() { _ = edge.ListenAndServeTLS(both, both) }()
	output(t, "/usr/sbin/nft", "add table ip sp_test_edge; add chain ip sp_test_edge out { type nat hook output priority -100; }; "+
		"add rule ip sp_test_edge out ip daddr "+address+" tcp dport 80 redirect to :18080; add rule ip sp_test_edge out ip daddr "+address+" tcp dport 443 redirect to :18443")
	t.Cleanup(func() {
		plain.Close()
		edge.Close()
		output(t, "/usr/sbin/nft", "delete table ip sp_test_edge")
	})
	points(t, name, address)
	eventually(t, "the proxy sends everybody to https", func() bool {
		x, err := http.DefaultTransport.RoundTrip(&http.Request{Method: "GET", URL: &url.URL{Scheme: "http", Host: address, Path: "/"}, Host: name, Header: http.Header{}})
		if err != nil {
			return false
		}
		x.Body.Close()
		return x.Header.Get("Location") == "https://"+name+"/"
	})
}

// A site gets another name while people visit it. Whoever comes by the present one notices nothing, whatever happens to the agent.
func TestTLSAnotherName(t *testing.T) {
	needWebBase(t)
	installCertbot(t)
	a := webServer(t)
	needBackups(t)
	roots := internet(t)
	name := func(s string) ident.Domain { return parse(t, ident.ParseDomain, s) }
	called := func(spec api.SiteSpec, main string, former ...string) api.SiteSpec {
		spec.Main, spec.Former = name(main), nil
		if spec.Main == spec.Domain {
			spec.Main = ident.Domain{}
		}
		for _, one := range former {
			spec.Former = append(spec.Former, name(one))
		}
		return spec
	}
	apply := func(spec api.SiteSpec) error { _, err := call[struct{}](t, api.OpSiteApply, spec); return err }
	wants := func(when string, got map[string]int, answers ...string) {
		t.Helper()
		t.Logf("%s: %v", when, got)
		for answer := range got {
			if !slices.Contains(answers, answer) {
				t.Errorf("%s: %q", when, answer)
			}
		}
		for _, answer := range answers {
			if got[answer] == 0 {
				t.Errorf("%s: never %q", when, answer)
			}
		}
	}

	spec := phpSpec(t, "old.test", "8.4")
	spec.TLS.Mode = api.TLSLetsEncrypt
	points(t, "old.test", publicIP)
	points(t, "new.test", elsewhere)
	mustApply(t, spec)
	put(t, spec, "public/index.php", "<?php echo $_SERVER['HTTP_HOST'], ' ', __DIR__;")
	eventually(t, "the first name is trusted", func() bool { return trusts(roots, "old.test", "443") })
	eventually(t, "the site answers", func() bool { x, err := request("https://old.test/", nil); return err == nil && x.status == 200 })
	mustRun(t, "backup", "run", "--site", "old.test")
	php := func() string {
		return output(t, "/usr/bin/systemctl", "show", "--property=MainPID", "sp-fpm-"+spec.User.String()+".service")
	}
	pid := php()

	// The new name does not lead here: the site stays as it is.
	stop := opensAllTheTime(roots, "old.test", 25*time.Millisecond)
	if err := apply(called(spec, "new.test", "old.test")); err == nil || !strings.Contains(err.Error(), "the site keeps the name old.test") {
		t.Errorf("a name that leads elsewhere: %v", err)
	}
	wants("a name that leads elsewhere", stop(), "200")

	points(t, "new.test", publicIP)
	stop = opensAllTheTime(roots, "old.test", 25*time.Millisecond)
	if err := apply(called(spec, "new.test", "old.test")); err != nil {
		t.Fatalf("%v\n%s", err, a.logged())
	}
	time.Sleep(time.Second)
	wants("another name", stop(), "200", "308 https://new.test/")
	if x := get(t, "https://new.test/"); x.body != "new.test /var/www/old.test/public" || !trusts(roots, "new.test", "443") {
		t.Errorf("the new name: %d %q", x.status, x.body)
	}
	if x := get(t, "http://old.test/a?b=c"); x.status != 308 || x.header.Get("Location") != "https://new.test/a?b=c" || !strings.Contains(x.header.Get("Cache-Control"), "max-age=3600") {
		t.Errorf("the old name over http: %+v", x)
	}
	if now := php(); now != pid {
		t.Errorf("PHP has started again: %s and then %s", pid, now)
	}
	checkHealthy(t, spec)

	// Root says the present name. The backups go on, and one from before does not bring the old name back.
	if out, err := simplePanel("backup", "run", "--site", "old.test"); err == nil || !strings.Contains(out, "old.test is called new.test now") {
		t.Errorf("the first name in a command: %v %s", err, out)
	}
	mustRun(t, "backup", "run", "--site", "new.test")
	if list := string(mustRun(t, "backup", "list", "--site", "new.test")); strings.Count(list, "old.test") != 2 || strings.Count(list, "called new.test") != 1 {
		t.Errorf("the backups: %s", list)
	}
	first := siteBackups(t, spec).Snapshots
	mustRun(t, "backup", "restore", "--site", "new.test", "--snapshot", first[len(first)-1].ID, "--files", "--no-safety-backup")
	if x := get(t, "https://new.test/"); x.status != 200 || !trusts(roots, "new.test", "443") {
		t.Errorf("after a restore: %d %q", x.status, x.body)
	}

	// Let's Encrypt follows a proxy to https at a name that has no certificate yet.
	proxyToHTTPS(t, "cdn.test")
	if err := apply(called(spec, "cdn.test", "old.test")); err != nil {
		t.Fatalf("behind a proxy: %v\n%s", err, a.logged())
	}
	if !trusts(roots, "cdn.test", "443") {
		t.Error("the name behind the proxy is not trusted")
	}

	// The present name has gone from the DNS, and the agent is killed on the way.
	points(t, "cdn.test")
	present := "cdn.test"
	for i, wait := range []time.Duration{100 * time.Millisecond, time.Second, 2500 * time.Millisecond} {
		to := fmt.Sprintf("n%d.test", i)
		points(t, to, publicIP)
		stop, done := opensAllTheTime(roots, "old.test", 25*time.Millisecond), make(chan error, 1)
		renamed := called(spec, to, "old.test")
		go func() { done <- apply(renamed) }()
		time.Sleep(wait)
		a.signal(t, syscall.SIGKILL)
		err := <-done
		a = startAgent(t)
		if err := apply(renamed); err != nil {
			t.Errorf("killed after %s, and asked again: %v\n%s", wait, err, a.logged())
		}
		got := stop()
		t.Logf("killed after %s (%v): %v", wait, err, got)
		for answer := range got {
			if !slices.Contains([]string{"308 https://" + present + "/", "308 https://" + to + "/"}, answer) {
				t.Errorf("killed after %s: %q", wait, answer)
			}
		}
		present = to
		if !trusts(roots, to, "443") {
			t.Errorf("killed after %s: %s is not trusted", wait, to)
		}
		if left, _ := filepath.Glob("/etc/simple-panel/nginx/sites/new~*"); len(left) > 0 {
			t.Errorf("killed after %s: nginx goes on answering for names that nobody has: %q", wait, left)
		}
		checkHealthy(t, spec)
	}

	// The first name goes to another site, which had one of its own.
	mustApply(t, called(spec, "n2.test"))
	other := phpSpec(t, "other.test", "8.4")
	other.TLS.Mode = api.TLSLetsEncrypt
	points(t, "other.test", publicIP)
	mustApply(t, other)
	put(t, other, "public/index.php", "<?php echo 'the other one';")
	mustApply(t, called(other, "old.test"))
	eventually(t, "the other site has the name", func() bool {
		x, err := request("https://old.test/", nil)
		return err == nil && x.body == "the other one" && trusts(roots, "old.test", "443")
	})
	if x := get(t, "https://n2.test/"); x.body != "n2.test /var/www/old.test/public" {
		t.Errorf("the first site: %q", x.body)
	}
	mustRun(t, "site", "delete", "--first-name", "old.test", "--yes") // which is not the one that is called so
	if exists("/var/www/old.test")() || !exists("/var/www/other.test")() {
		t.Error("the wrong site was deleted")
	}
	if list := string(mustRun(t, "backup", "list", "--first-name", "old.test")); !strings.Contains(list, "before its deletion, called n2.test") {
		t.Errorf("the backups of the deleted site: %s", list)
	}
	mustRun(t, "site", "delete", "old.test", "--yes")
	if exists("/var/www/other.test")() {
		t.Error("the site that is called old.test is still there")
	}
	if left, _ := simplePanel("backup", "list", "--site", "n2.test"); !strings.Contains(left, "There is no backup") && !strings.Contains(left, "called n2.test") {
		t.Errorf("after the deletion: %s", left)
	}
}
