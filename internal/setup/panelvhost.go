package setup

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/cloudflare"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	gateUser = "panel"

	panelConf = agent.PanelVhost

	// panelCertificate has the certificate and its key. nginx only needs a reload
	// after another one was put in its place.
	panelCertificate = agent.PanelCertificate

	gatePasswords = agent.PanelPasswords
	allowList     = agent.PanelAllowList

	// panelSocket is where the panel answers nginx.
	panelSocket = "/run/simple-panel-web/web.sock"

	// panelPart is the name of all that nginx has of the panel, for mark.
	panelPart = "panel"
)

// panel makes nginx answer for the panel, on port 443 like the websites. If it has to ask for a password, it lets nobody in until
// there is a file with one.
func (s *Setup) panel(ctx context.Context) error {
	timer, err := s.mails()
	if err != nil {
		return err
	}
	for _, u := range append(timer, panelUnits...) {
		if _, err := s.keep(ctx, u); err != nil {
			return err
		}
	}
	return s.exclusively(ctx, s.run, func() error {
		conf := s.panelHost()
		if err := s.panelFiles(); err != nil {
			return err
		}
		changed, err := s.differs(panelConf, conf, 0o644, 0)
		if err != nil {
			return err
		}
		if !s.due(panelPart, !s.usableCertificate() || changed) {
			return nil
		}
		if err := s.mark(panelPart); err != nil {
			return err
		}
		if err := s.certificate(); err != nil {
			return err
		}
		byHand, err := agent.ChangedByHand(s.root, panelConf)
		if err != nil {
			return err
		}
		_, err = s.changeNginx(ctx, s.run, func(txn *sysrun.Txn) error {
			uid, gid := s.owner(0, 0)
			return errors.Join(s.wrote(panelConf, conf), txn.WriteOwned(s.at(panelConf), conf, 0o644, uid, gid))
		})
		if err != nil {
			return err
		}
		s.tellReplaced(byHand)
		return s.done(panelPart)
	})
}

func (s *Setup) panelHost() []byte {
	return agent.PanelVhostConf(agent.PanelHost{Domain: s.record.Domain, NoGate: s.record.NoGate, Ungated: s.record.Ungated, Trusted: !s.answersAtAddress()})
}

// answersAtAddress reports whether the panel also answers at the address of the server, which it does
// as long as it has no certificate for a domain that browsers trust.
func (s *Setup) answersAtAddress() bool {
	pair, err := s.loadCertificate()
	return err != nil || !agent.CertificateLeads(pair.Leaf, s.record.Domain, time.Now())
}

// repairPanelHost puts the virtual host of the panel and its certificate back, if an
// earlier run had made them. nginx refuses all of its configuration if one of them is
// broken, and then the step that would repair them never comes. That step still has nginx
// read them.
func (s *Setup) repairPanelHost() error {
	if ok, err := s.exists(panelConf); err != nil || !ok {
		return err
	}
	conf := s.panelHost()
	changed, err := s.differs(panelConf, conf, 0o644, 0)
	if err != nil || !changed && s.usableCertificate() {
		return err
	}
	if err := s.mark(panelPart); err != nil {
		return err
	}
	if err := s.certificate(); err != nil {
		return err
	}
	byHand, err := agent.ChangedByHand(s.root, panelConf)
	if err != nil {
		return err
	}
	if _, err = s.ensure(panelConf, conf, 0o644, 0); err == nil {
		s.tellReplaced(byHand)
	}
	return err
}

// panelFiles gives the certificate and the password of the gate their owners and modes
// back. nginx reads the first as root and the second as its own user.
func (s *Setup) panelFiles() error {
	gid, err := s.group(webGroup)
	if err != nil {
		return err
	}
	for path, want := range map[string]struct {
		mode fs.FileMode
		gid  int
	}{panelCertificate: {0o600, 0}, gatePasswords: {0o640, max(gid, 0)}} {
		info, err := os.Lstat(s.at(path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() { // for example a link to a certificate that the owner renews
			s.named["file "+path] = path + " is not a file of the setup but a link, so its owner and mode are not looked at"
			continue
		}
		data, err := os.ReadFile(s.at(path))
		if err != nil {
			return err
		}
		if changed, err := s.ensure(path, data, want.mode, want.gid); err != nil {
			return err
		} else if changed {
			s.note("Correcting the owner and the mode of " + path)
		}
	}
	return nil
}

// gateLine is a user, whose name is its group, with a password, however that is stored. nginx takes more than what
// the setup writes, and the owner may have added others.
var gateLine = regexp.MustCompile(`(?m)^([^#:\s][^:\n]*):\S`)

// gateHasPassword reports whether there is a password for the gate. Without one it lets
// nobody in.
func (s *Setup) gateHasPassword() bool { return len(s.gateUsers()) > 0 }

// gateUsers returns the names that the gate takes: the one of the setup, one that somebody has chosen in the
// panel, or several that root has added.
func (s *Setup) gateUsers() (names []string) {
	data, err := os.ReadFile(s.at(gatePasswords))
	if err != nil {
		return nil
	}
	for _, m := range gateLine.FindAllSubmatch(data, -1) {
		names = append(names, string(m[1]))
	}
	return names
}

// certificate makes sure that the panel has one. Any that is valid is kept, also
// if it is not self-signed.
func (s *Setup) certificate() error {
	if s.usableCertificate() {
		return nil
	}
	s.note("Creating a self-signed certificate")
	data, err := s.selfSigned()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.at(filepath.Dir(panelCertificate)), 0o700); err != nil {
		return err
	}
	_, err = s.ensure(panelCertificate, data, 0o600, 0)
	return err
}

// selfSigned returns a new certificate for the domain and the address.
func (s *Setup) selfSigned() ([]byte, error) {
	var names []string
	if domain := s.record.Domain.String(); domain != "" {
		names = []string{domain}
	}
	var addresses []net.IP
	if address, err := s.address(); err == nil {
		addresses = []net.IP{address.AsSlice()}
	} else if len(names) == 0 {
		return nil, err
	}
	return agent.SelfSigned(names, addresses, time.Now())
}

func (s *Setup) usableCertificate() bool {
	pair, err := s.loadCertificate()
	if err != nil || time.Now().Before(pair.Leaf.NotBefore) || time.Now().After(pair.Leaf.NotAfter) {
		return false
	}
	domain := s.record.Domain.String()
	return domain == "" || pair.Leaf.VerifyHostname(domain) == nil
}

func (s *Setup) loadCertificate() (tls.Certificate, error) {
	path := s.at(panelCertificate)
	return tls.LoadX509KeyPair(path, path)
}

// serverAddress returns the address that the server uses for connections to the
// internet. Nothing is sent: this only asks the kernel for the route.
func serverAddress() (netip.Addr, error) {
	// Addresses for documentation, which only the default route covers.
	for _, target := range []string{"192.0.2.1:9", "[2001:db8::1]:9"} {
		conn, err := net.Dial("udp", target)
		if err != nil {
			continue
		}
		address := conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		conn.Close()
		return address.WithZone(""), nil
	}
	return netip.Addr{}, errors.New("the server has no default route, so its address is not known")
}

// proxyAdvice says that the name of the panel must not lead to the proxy of Cloudflare,
// or returns "" if it has no name.
func (s *Setup) proxyAdvice(ctx context.Context) string {
	domain := s.record.Domain.String()
	if domain == "" {
		return ""
	}
	const why = "everybody would come from the addresses of Cloudflare, so the wrong passwords of strangers would block you as well, and \"simple-panel access allow\" with your address would keep you out"
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addresses, _ := s.addresses(ctx, domain) // it need not have a DNS record yet
	if slices.ContainsFunc(addresses, cloudflare.BuiltIn().Contains) {
		return fmt.Sprintf("Warning: %s leads to the proxy of Cloudflare. Turn that off for this name (\"DNS only\"): %s.", domain, why)
	}
	return fmt.Sprintf("If the DNS of %s is at Cloudflare, leave its proxy off for this name (\"DNS only\"): %s.", domain, why)
}

// unknownAddress stands for the address of a server that has no default route now.
const unknownAddress = "ADDRESS"

// hosts returns the names of this server, the best one first. There is always one.
func (s *Setup) hosts() []string {
	var hosts []string
	if domain := s.record.Domain.String(); domain != "" {
		hosts = append(hosts, domain)
	}
	if address, err := s.address(); err == nil {
		hosts = append(hosts, address.String())
	}
	if len(hosts) == 0 {
		hosts = []string{unknownAddress}
	}
	return hosts
}

// panelURLs returns the addresses of the panel, the best one first. There is always one.
func (s *Setup) panelURLs() []string {
	hosts := s.hosts()
	if !s.answersAtAddress() {
		hosts = hosts[:1] // its domain
	}
	var urls []string
	for _, host := range hosts {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		urls = append(urls, "https://"+host)
	}
	return urls
}

// urlAdvice says what is missing in the result of panelURLs, or returns "".
func (s *Setup) urlAdvice() string {
	if s.record.Domain.String() != "" {
		return ""
	}
	if _, err := s.address(); err != nil {
		return "The address of this server is not known, because it has no default route now. Put it in the place of " + unknownAddress + "."
	}
	return ""
}

// requestPanel asks nginx for the login page and returns the status. If there is a gate, it has to
// refuse that without a password.
func (s *Setup) requestPanel(ctx context.Context, password string) (int, error) {
	pair, err := s.loadCertificate()
	if err != nil {
		return 0, err
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				ServerName:         s.record.Domain.String(), // without it, nginx may not know who is meant
				InsecureSkipVerify: true,                     //nolint:gosec // it has to be exactly this certificate instead
				VerifyConnection: func(state tls.ConnectionState) error {
					if !state.PeerCertificates[0].Equal(pair.Leaf) {
						return errors.New("the panel has another certificate")
					}
					return nil
				},
			},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://127.0.0.1/login", nil)
	if err != nil {
		return 0, err
	}
	// Under the name that everybody uses, if there is one: nginx refuses all others.
	if domain := s.record.Domain.String(); domain != "" {
		req.Host = domain
	}
	if password != "" {
		req.SetBasicAuth(gateUser, password)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	if res.StatusCode == http.StatusForbidden && res.Header.Get(api.FromHereHeader) != "" {
		return http.StatusOK, nil // nginx has let it through, and the panel only refuses where it comes from
	}
	return res.StatusCode, nil
}

// requestSocket asks the panel itself for its login page, in the way of nginx, and returns
// the status. Nobody knows the password of the gate later on.
func (s *Setup) requestSocket(ctx context.Context) (int, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", panelSocket)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/login", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Real-IP", "192.0.2.1") // it answers nobody on this server
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	return res.StatusCode, nil
}

// gateAsksHere reports whether nginx asks a request from this server, such as those of the setup, for
// the password in front of the panel. Somebody can have left 127.0.0.1 out as well.
func (s *Setup) gateAsksHere() bool {
	return !s.record.NoGate && !slices.ContainsFunc(s.record.Ungated, func(n netip.Prefix) bool { return n.Contains(netip.AddrFrom4([4]byte{127, 0, 0, 1})) })
}

// checkPanel makes sure that the panel answers. If there is a gate, it has to be closed without the
// password, which may be empty if nobody knows it.
func (s *Setup) checkPanel(ctx context.Context, password string) error {
	restricted, err := s.exists(allowList)
	if err != nil {
		return err
	}
	type try struct {
		password string
		want     int
	}
	tries := []try{{"", http.StatusUnauthorized}, {password, http.StatusOK}}
	if !s.gateAsksHere() {
		tries = []try{{"", http.StatusOK}}
	}
	return poll(ctx, func() error {
		for _, try := range tries {
			if try.want == http.StatusOK && password == "" && s.gateAsksHere() {
				continue
			}
			status, err := s.request(ctx, try.password)
			if err != nil {
				return fmt.Errorf("the panel does not answer: %w", err)
			}
			// This server need not be on the list.
			if status != try.want && !(restricted && status == http.StatusForbidden) {
				return fmt.Errorf("the panel answers with status %d instead of %d; look at \"journalctl -u simple-panel\"", status, try.want)
			}
		}
		return nil
	})
}

// askAgent finds out if the agent answers, as the panel asks it.
func (s *Setup) askAgent(ctx context.Context) error {
	_, err := s.asPanel(ctx, "ask-agent")
	return err
}

// asPanel runs this program as the user of the panel, who owns the database.
// Files that root creates there would keep the panel out.
func (s *Setup) asPanel(ctx context.Context, args ...string) (string, error) {
	user, err := s.lookup(api.PanelUser)
	if err != nil {
		return "", err
	}
	if user == nil {
		return "", fmt.Errorf("there is no user %s; is the package simple-panel installed?", api.PanelUser)
	}
	res, err := s.run.Run(ctx, sysrun.Cmd{
		Path: "/usr/bin/simple-panel", Args: args, As: &sysrun.Cred{UID: uint32(user.uid), GID: uint32(user.gid)},
	})
	return strings.TrimSpace(res.Stdout), withStderr(err)
}
