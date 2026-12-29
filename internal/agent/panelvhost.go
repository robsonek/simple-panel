package agent

import (
	"crypto/x509"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// The virtual host of the panel. The setup writes it, and the agent brings it up to
// date after an upgrade, together with the main configuration of nginx.
const (
	// PanelVhost is its file. No domain is called "panel", because it has no dot,
	// so this is never in the way of a site.
	PanelVhost = vhostDir + "/panel.conf"

	PanelPasswords = configDir + "/gate.htpasswd"
	PanelAllowList = nginxDir + "/panel-access.conf"

	// panelAllowListPattern matches PanelAllowList and nothing else.
	panelAllowListPattern = nginxDir + "/panel-access.con[f]"

	panelAccessLog = nginxLogDir + "/panel-access.log"
	panelSocket    = "/run/simple-panel-web/web.sock"
)

// PanelHost is what PanelVhost depends on.
type PanelHost struct {
	Domain ident.Domain // or unset
	NoGate bool         // nginx asks for no password
	// Trusted: the panel has a certificate for its domain that browsers trust, see CertificateLeads. As long as it has none,
	// it answers at every address of the server as well, or nobody could get in whose DNS is not right yet, or not any more.
	Trusted bool
	// Ungated are the addresses that it does not ask for one.
	Ungated []netip.Prefix
}

// PanelVhostConf returns the content of PanelVhost.
func PanelVhostConf(host PanelHost) []byte {
	return render("panel.conf", map[string]any{
		"Domain":           host.Domain.String(),
		"Gate":             !host.NoGate,
		"Ungated":          host.Ungated,
		"Certificate":      PanelCertificate,
		"AccessLog":        panelAccessLog,
		"AtAddress":        !host.Trusted,
		"CloudflareTrust":  cloudflareTrust,
		"AllowListPattern": panelAllowListPattern,
		"Passwords":        PanelPasswords,
		"Socket":           panelSocket,
		"ACMEDir":          acmeDir,
	})
}

// panelNames returns the names of the panel: that in the record of the setup, and those in the virtual
// host that nginx has. They only differ if something was cut off, or if the record is gone. nginx
// takes the first of two virtual hosts with the same name, so no site may have either.
func (a *Agent) panelNames() ([]string, error) {
	setup, err := a.panelSetup()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(a.at(PanelVhost))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var names []string
	if setup.Domain != (ident.Domain{}) {
		names = append(names, setup.Domain.String())
	}
	for _, m := range serverNames.FindAllSubmatch(data, -1) {
		for _, name := range strings.Fields(string(m[1])) {
			if name = strings.ToLower(strings.Trim(name, `"'`)); name != "_" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names, nil
}

// CertificateLeads reports whether a certificate, or nil, is one with which browsers open the panel at
// its domain.
func CertificateLeads(cert *x509.Certificate, domain ident.Domain, now time.Time) bool {
	return cert != nil && domain != (ident.Domain{}) && cert.Issuer.String() != cert.Subject.String() &&
		!now.Before(cert.NotBefore) && !now.After(cert.NotAfter) && cert.VerifyHostname(domain.String()) == nil
}

// panelVhostFile is PanelVhost for the present certificate, or for the one in fresh.
func (a *Agent) panelVhostFile(setup panelSetup, fresh ...file) file {
	trusted := CertificateLeads(a.loadCertificate(PanelCertificate, fresh...), setup.Domain, a.now())
	return file{path: PanelVhost, data: PanelVhostConf(PanelHost{Domain: setup.Domain, NoGate: setup.NoGate, Ungated: setup.Ungated, Trusted: trusted}), mode: 0o644}
}

// uploadsBlocked says why the panel must not be sent a private key now, or returns
// "". The virtual host of an earlier version lets nginx write a large request to a
// temporary file before it passes it on.
func (a *Agent) uploadsBlocked() (string, error) {
	// Before the setup has written it, nginx passes nothing on to the panel.
	if _, err := os.Lstat(a.at(PanelVhost)); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	setup, err := a.panelSetup()
	if err != nil {
		return "", err
	}
	outdated, err := a.check(a.panelVhostFile(setup))
	if err != nil {
		return "", err
	}
	if outdated != "" {
		if same, err := a.untouched(a.panelVhostFile(setup)); err != nil {
			return "", err
		} else if !same {
			return "Somebody has changed " + PanelVhost + ", so it is not certain that nginx keeps a private key out of its temporary files, and nothing can be uploaded. The page Server can write the file again.", nil
		}
	}
	// The file may be new while nginx has not read it.
	unfinished, err := a.unfinished(nginxMarker)
	if err != nil {
		return "", err
	}
	if outdated == "" && unfinished == "" {
		return "", nil
	}
	return "nginx still has the settings of an earlier version for the panel, with which it could write a private key to a temporary file, so nothing can be uploaded yet. " +
		"The agent updates them when it starts, so try again in a minute. If that does not help, the page Server says why.", nil
}
