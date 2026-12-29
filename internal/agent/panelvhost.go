package agent

import (
	"net/netip"
	"os"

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
	PanelGateLog   = nginxLogDir + "/panel-gate.log"

	// panelAllowListPattern matches PanelAllowList and nothing else.
	panelAllowListPattern = nginxDir + "/panel-access.con[f]"

	panelAccessLog = nginxLogDir + "/panel-access.log"
	panelSocket    = "/run/simple-panel-web/web.sock"
)

// PanelHost is what PanelVhost depends on.
type PanelHost struct {
	Domain ident.Domain // or unset
	NoGate bool         // nginx asks for no password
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
		"GateLog":          PanelGateLog,
		"CloudflareTrust":  cloudflareTrust,
		"AllowListPattern": panelAllowListPattern,
		"Passwords":        PanelPasswords,
		"Socket":           panelSocket,
		"ACMEDir":          acmeDir,
	})
}

func panelVhostFile(setup panelSetup) file {
	return file{path: PanelVhost, data: PanelVhostConf(PanelHost{Domain: setup.Domain, NoGate: setup.NoGate, Ungated: setup.Ungated}), mode: 0o644}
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
	outdated, err := a.check(panelVhostFile(setup))
	if err != nil {
		return "", err
	}
	if outdated != "" {
		if same, err := a.untouched(panelVhostFile(setup)); err != nil {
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
