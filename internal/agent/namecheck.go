package agent

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/cloudflare"
)

const (
	challengeDir = "/.well-known/acme-challenge" // below acmeDir, and in URLs
	testPrefix   = "simple-panel-test-"          // of the files that checks put there

	parallelChecks = 8
	inspectTime    = 30 * time.Second
	fetchTimeout   = 5 * time.Second
	maxFetch       = 4096 // bytes
)

// Replaced by tests.
var (
	// selfTestLimit is how long nginx has to begin to answer for a new site.
	selfTestLimit = 10 * time.Second

	dialWeb = new(net.Dialer).DialContext
)

// nameCheck says whether a name leads to this server.
type nameCheck struct {
	Name string
	// Problem is why it cannot be in a certificate. Unsure means that this may
	// have passed at the next check.
	Problem, Advice string
	Unsure          bool
	Warning         string // a doubt
}

// inspectNames looks up all names, and fetches a file through those whose addresses
// cannot be compared with those of the server.
func (a *Agent) inspectNames(ctx context.Context, names []string) ([]nameCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, inspectTime)
	defer cancel()
	own, err := a.addresses()
	if err != nil {
		slog.Warn("cannot read the addresses of this server", "error", err)
	}
	file, content, remove, err := a.challengeFile()
	if err != nil {
		return nil, err
	}
	defer remove()

	checks := make([]nameCheck, len(names))
	slots := make(chan struct{}, parallelChecks)
	var running sync.WaitGroup
	for i, name := range names {
		slots <- struct{}{}
		running.Go(func() {
			defer func() { <-slots }()
			checks[i] = a.inspectName(ctx, name, own, file, content)
		})
	}
	running.Wait()
	if ctx.Err() == context.Canceled {
		return nil, ctx.Err()
	}

	// Whether nginx answers at all. A reload takes a moment.
	deadline := time.Now().Add(selfTestLimit)
	for i := range checks {
		if checks[i].Problem != "" {
			continue
		}
		for !a.answersHere(ctx, checks[i].Name, file, content) {
			if time.Now().After(deadline) || ctx.Err() != nil {
				checks[i].Problem = "the web server of this server does not answer for " + checks[i].Name + " on port 80"
				checks[i].Advice = "Apply the site again. If you have directives of your own in " + customDir + ", look at them as well."
				checks[i].Unsure = true
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(min(200*time.Millisecond, selfTestLimit/4)):
			}
		}
	}
	return checks, nil
}

func (a *Agent) answersHere(ctx context.Context, name, file, content string) bool {
	status, body, err := a.fetch(ctx, netip.MustParseAddr("127.0.0.1"), name, file)
	return err == nil && status == http.StatusOK && body == content
}

// challengeFile puts a file with random content where an authority would look for
// the answer to its challenge. Those of interrupted checks are deleted.
func (a *Agent) challengeFile() (urlPath, content string, remove func(), err error) {
	for _, dir := range []string{filepath.Dir(acmeDir + challengeDir), acmeDir + challengeDir} {
		if err := a.ensureDir(dir, 0o755, 0, 0); err != nil {
			return "", "", nil, err
		}
	}
	old, err := filepath.Glob(a.at(acmeDir + challengeDir + "/" + testPrefix + "*"))
	if err != nil {
		return "", "", nil, err
	}
	for _, path := range old {
		os.Remove(path)
	}
	urlPath, content = challengeDir+"/"+testPrefix+strings.ToLower(rand.Text()), rand.Text()
	if err := a.writeFile(file{path: acmeDir + urlPath, data: []byte(content), mode: 0o644}); err != nil {
		return "", "", nil, err
	}
	return urlPath, content, func() { a.remove(acmeDir + urlPath) }, nil
}

func (a *Agent) inspectName(ctx context.Context, name string, own []netip.Addr, file, content string) nameCheck {
	check := nameCheck{Name: name}
	addresses, err := a.lookup(ctx, name)
	if err != nil {
		slog.Info("DNS lookup failed", "name", name, "error", err)
		check.Problem, check.Unsure = name+" could not be looked up, because the DNS servers gave no answer", true
		check.Advice = "This often passes by itself. If it does not, look at the name servers of the domain."
		return check
	}
	if len(addresses) == 0 {
		check.Problem = name + " has no DNS record"
		check.Advice = "Create an A record with " + target(own) + " where the DNS of the domain is managed."
		return check
	}

	// An address can be compared only with those of its own kind. A server that has
	// a public one of IPv4 only has no other, but one with IPv6 may have a public
	// one of IPv4 outside, at a router.
	has4 := slices.ContainsFunc(own, netip.Addr.Is4)
	var wrong, unknown []netip.Addr
	proxied := false
	for _, address := range addresses {
		switch {
		case slices.Contains(own, address):
		case cloudflare.Contains(address):
			proxied = true
		case !isPublic(address):
			wrong = append(wrong, address)
		case len(own) == 0 || address.Is4() && !has4:
			unknown = append(unknown, address)
		default:
			wrong = append(wrong, address)
		}
	}
	if len(wrong) > 0 {
		check.Problem, check.Advice = mismatch(name, wrong, own)
		return check
	}
	unclear := false
	for _, address := range unknown {
		status, body, err := a.fetch(ctx, address, name, file)
		switch {
		case err == nil && status == http.StatusOK && body == content:
		case err != nil || status >= 500 || status >= 300 && status < 400:
			unclear = true
		default:
			check.Problem = fmt.Sprintf("%s points to %s, where another server answers", name, address)
			check.Advice = "Change " + recordOf(address) + " of the name to " + target(nil) + ". If that is this address, make sure that port 80 is passed on to this server."
			return check
		}
	}
	switch {
	case unclear:
		check.Warning = fmt.Sprintf("This server has no public address of its own, for example because it is behind NAT, and the panel could not check whether %s leads to it.", name)
	case proxied:
		check.Warning = fmt.Sprintf("%s is behind Cloudflare, so the panel cannot tell whether it leads to this server.", name)
	}
	return check
}

// target is what a record has to contain.
func target(own []netip.Addr) string {
	if len(own) == 0 {
		return "the public address of this server"
	}
	return joinAddresses(own[:1])
}

func recordOf(address netip.Addr) string {
	if address.Is4() {
		return "the A record"
	}
	return "the AAAA record"
}

func joinAddresses(addresses []netip.Addr) string {
	words := make([]string, len(addresses))
	for i, address := range addresses {
		words[i] = address.String()
	}
	return strings.Join(words, ", ")
}

// mismatch says that a name points elsewhere, and what to do about it. If the
// server has addresses of the same kind, it names only those.
func mismatch(name string, wrong, own []netip.Addr) (problem, advice string) {
	record := recordOf(wrong[0])
	if len(own) == 0 {
		return fmt.Sprintf("%s points to %s, which cannot be reached from the internet", name, joinAddresses(wrong)),
			"Change " + record + " of the name to " + target(nil) + "."
	}
	same := slices.DeleteFunc(slices.Clone(own), func(address netip.Addr) bool { return address.Is4() != wrong[0].Is4() })
	if len(same) == 0 {
		return fmt.Sprintf("%s points to %s, this server is %s", name, joinAddresses(wrong), joinAddresses(own)),
			"Delete " + record + " of the name, because this server has no address of that kind."
	}
	return fmt.Sprintf("%s points to %s, this server is %s", name, joinAddresses(wrong), joinAddresses(same)),
		"Change " + record + " of the name to " + target(same) + " where the DNS of the domain is managed, and delete others of the same kind. It can take some hours until everybody sees the change."
}

// fetchFrom gets http://name/path from the server at an address, whatever the DNS
// says. Like an authority it follows redirects to https and does not mind the
// certificate there, but only within the name and always to the same address, so
// nobody can have it look at another one.
func fetchFrom(ctx context.Context, to netip.Addr, name, path string) (status int, body string, err error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	client := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // nothing secret is sent
			DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				return dialWeb(ctx, "tcp", net.JoinHostPort(to.String(), port))
			},
		},
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if next.URL.Hostname() != name || next.URL.Port() != "" || len(via) > 3 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+name+path, nil)
	if err != nil {
		return 0, "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxFetch))
	return res.StatusCode, string(data), err
}
