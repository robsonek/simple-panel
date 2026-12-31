package agent

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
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
)

const (
	challengeDir = "/.well-known/acme-challenge" // below acmeDir, and in URLs
	testPrefix   = "simple-panel-test-"          // of the files that checks put there

	parallelChecks = 8
	fetchTimeout   = 5 * time.Second
	maxFetch       = 4096 // bytes
)

// Replaced by tests.
var (
	// selfTestLimit is how long nginx has to begin to answer for a new site.
	selfTestLimit = 10 * time.Second

	// workersEnd is how long after nginx answers for a new site its previous workers
	// may still get requests, which do not know the site.
	workersEnd = 300 * time.Millisecond

	// inspectTime is how long looking up and trying the domain may take, and as long
	// again all aliases together.
	inspectTime = 30 * time.Second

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
	NoCloudflare    bool   // see api.TLSName, and then Warning says it
	// CloudflareUnknown: Cloudflare did not say at this check whether it has a certificate for the name.
	CloudflareUnknown bool `json:",omitzero"`

	cloudflare []netip.Addr // where the name leads, those of Cloudflare
}

// inspectNames looks up all names, the domain first, and fetches a file through
// those that do not lead to an address of this server.
func (a *Agent) inspectNames(ctx context.Context, names []string) ([]nameCheck, error) {
	own, err := a.addresses()
	if err != nil {
		slog.Warn("cannot read the addresses of this server", "error", err)
	}
	file, content, remove, err := a.challengeFile()
	if err != nil {
		return nil, err
	}
	defer remove()

	// The aliases share their time. The domain, which matters most, has its own, and
	// so has each test of nginx.
	aliases, cancel := context.WithTimeout(ctx, inspectTime)
	defer cancel()
	checks := make([]nameCheck, len(names))
	slots := make(chan struct{}, parallelChecks)
	var running sync.WaitGroup
	running.Go(func() {
		domain, cancel := context.WithTimeout(ctx, inspectTime)
		defer cancel()
		checks[0] = a.inspectName(domain, names[0], own, file, content)
		a.testHere(ctx, &checks[0], file, content)
	})
	for i, name := range names[1:] {
		running.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			checks[i+1] = a.inspectName(aliases, name, own, file, content)
			a.testHere(ctx, &checks[i+1], file, content)
		})
	}
	running.Wait()
	return checks, ctx.Err()
}

// testHere makes sure that nginx answers for a name.
func (a *Agent) testHere(ctx context.Context, check *nameCheck, file, content string) {
	if check.Problem == "" && !a.waitHere(ctx, check.Name, file, content) {
		check.silentHere()
	}
}

// silentHere notes that this server is the problem, whatever the DNS says.
func (check *nameCheck) silentHere() {
	check.Problem = "the web server of this server does not answer for " + check.Name + " on port 80"
	check.Advice = "Apply the settings of the site again. If you have directives of your own in " + customDir + ", look at them as well."
	check.Unsure = true
}

// waitHere waits until nginx, which reloads in the background, answers for a name.
// It returns false if that does not happen.
func (a *Agent) waitHere(ctx context.Context, name, file, content string) bool {
	ctx, cancel := context.WithTimeout(ctx, selfTestLimit)
	defer cancel()
	for !a.answersHere(ctx, name, file, content) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(200*time.Millisecond, selfTestLimit/8)):
		}
	}
	return true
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
		_ = os.Remove(path) // the next check tries again
	}
	urlPath, content = challengeDir+"/"+testPrefix+strings.ToLower(rand.Text()), rand.Text()
	if err := a.writeFile(file{path: acmeDir + urlPath, data: []byte(content), mode: 0o644}); err != nil {
		return "", "", nil, err
	}
	return urlPath, content, func() { _ = a.remove(acmeDir + urlPath) }, nil // or the next check does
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

	// What is not an address of this server may still lead to it: a provider can map
	// one to the server that it does not know, a router does so with NAT, and a proxy
	// passes requests on. The file shows whether it does. Nobody asks internal
	// addresses, to which an authority could not connect either.
	if slices.ContainsFunc(addresses, func(address netip.Addr) bool { return !slices.Contains(own, address) && isPublic(address) }) {
		if !a.waitHere(ctx, name, file, content) && ctx.Err() == nil {
			check.silentHere()
			return check
		}
		time.Sleep(workersEnd)
	}
	var wrong []netip.Addr
	var foreign netip.Addr // of another server
	proxies := a.cloudflare()
	proxied, unclear, failed := false, false, 0
	for _, address := range addresses {
		if slices.Contains(own, address) {
			continue
		}
		if !isPublic(address) {
			wrong = append(wrong, address)
			continue
		}
		status, body, err := a.fetch(ctx, address, name, file)
		failure := err != nil || status >= 500
		switch {
		case !failure && status == http.StatusOK && body == content:
		case proxies.Contains(address):
			proxied = true
		case hasLike(address, own):
			wrong = append(wrong, address)
			if failure {
				failed++
			}
		case failure || status >= 300 && status < 400:
			unclear = true
		default:
			foreign = address
		}
	}
	switch {
	case len(wrong) > 0:
		check.Problem, check.Advice = mismatch(name, wrong, own)
		// An address that leads here can fail to do so for a moment.
		check.Unsure = failed == len(wrong)
	case foreign.IsValid():
		check.Problem = fmt.Sprintf("%s points to %s, where another server answers", name, foreign)
		check.Advice = "Change " + recordOf(foreign) + " of the name to " + target(nil) + ". If that is this address, make sure that port 80 is passed on to this server."
	case unclear:
		check.Warning = fmt.Sprintf("This server has no public address of its own, for example because it is behind NAT, and the panel could not check whether %s leads to it.", name)
	case proxied:
		check.Warning = fmt.Sprintf("%s is behind Cloudflare, and the panel could not reach this server through it. If the certificate is refused, look at the settings there.", name)
	}
	if check.Problem == "" {
		check.cloudflare = slices.DeleteFunc(slices.Clone(addresses), func(address netip.Addr) bool { return !proxies.Contains(address) })
	}
	return check
}

// inspectCloudflare finds out for the names behind Cloudflare whether visitors get a certificate there. It has time of its own, so that
// Cloudflare never keeps a name from being looked up. before are the names as the check before has found them: what they say about
// Cloudflare stays until there is an answer.
func (a *Agent) inspectCloudflare(ctx context.Context, checks, before []nameCheck) {
	ctx, cancel := context.WithTimeout(ctx, inspectTime)
	defer cancel()
	slots := make(chan struct{}, parallelChecks)
	var running sync.WaitGroup
	for i := range checks {
		check := &checks[i]
		lacked := slices.ContainsFunc(before, func(b nameCheck) bool { return b.Name == check.Name && b.NoCloudflare })
		running.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			answer := edgeUnknown
			if len(check.cloudflare) > 0 {
				answer = a.askEdge(ctx, check.cloudflare, check.Name)
				check.CloudflareUnknown = answer == edgeUnknown
			} else if !check.Unsure {
				return // it does not lead there, for certain
			}
			if check.NoCloudflare = answer == edgeRefuses || answer == edgeUnknown && lacked; check.NoCloudflare {
				check.Warning = fmt.Sprintf("Cloudflare has no certificate for %s, so nobody can open it with https. The free one there is only for the domain itself and names one level below it, such as shop.example.com but not www.shop.example.com. If you have only just added the name there, wait a few minutes.", check.Name)
				return
			}
			if len(check.cloudflare) > 0 {
				// With "Flexible" it asks this server over http, and is sent to https each time.
				check.Warning = strings.TrimSpace(check.Warning + fmt.Sprintf(" %s is behind Cloudflare: choose \"Full (strict)\" there for SSL/TLS. With \"Flexible\" visitors only see an error about too many redirects.", check.Name))
			}
			if check.CloudflareUnknown {
				check.Warning += " It could not be checked whether Cloudflare has a certificate for the name. The panel tries that again every 15 minutes."
			}
		})
	}
	running.Wait()
}

// settled reports whether there is nothing about a name that can be over by the next check.
func (check nameCheck) settled() bool {
	return check.Problem == "" && !check.NoCloudflare && !check.CloudflareUnknown
}

// edgeAnswer is what Cloudflare says to a visitor who asks for a name with https.
type edgeAnswer int

const (
	edgeUnknown edgeAnswer = iota // there was no answer, or one that says nothing about this
	edgeRefuses                   // it has no certificate for the name
	edgeServes
)

// hasLike reports whether the addresses of the server tell that this is none of
// them. One with a public address of IPv4 only has no other. One with IPv6 only may
// have an address of IPv4 that it does not know, at a router.
func hasLike(address netip.Addr, own []netip.Addr) bool {
	return len(own) > 0 && (address.Is6() || slices.ContainsFunc(own, netip.Addr.Is4))
}

// askEdge begins https for a name at these addresses, one after the other until one says something. The addresses of IPv4 come first,
// because not every server reaches others.
func askEdge(ctx context.Context, at []netip.Addr, name string) edgeAnswer {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	for _, address := range slices.SortedStableFunc(slices.Values(at), netip.Addr.Compare) {
		if answer := handshake(ctx, address, name); answer != edgeUnknown {
			return answer
		}
	}
	return edgeUnknown
}

func handshake(ctx context.Context, to netip.Addr, name string) edgeAnswer {
	raw, err := dialWeb(ctx, "tcp", net.JoinHostPort(to.String(), "443"))
	if err != nil {
		return edgeUnknown
	}
	defer raw.Close()
	if err = tls.Client(raw, &tls.Config{ServerName: name, InsecureSkipVerify: true}).HandshakeContext(ctx); err == nil { //nolint:gosec // nothing is sent
		return edgeServes
	}
	if answer, ok := errors.AsType[*net.OpError](err); ok && answer.Op == "remote error" && strings.HasSuffix(answer.Err.Error(), "handshake failure") {
		return edgeRefuses // alert 40, whose type is not exported
	}
	return edgeUnknown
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
		"Change " + record + " of the name to " + target(same) + " where the DNS of the domain is managed, and delete others of the same kind. It can take some hours until everybody sees the change. If the name leads here through another address, make sure that port 80 is passed on."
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
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // nothing secret is sent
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
