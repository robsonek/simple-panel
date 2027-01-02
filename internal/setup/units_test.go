package setup

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/notify"
)

// notKept are the units that no setup turns on again, each with the reason.
var notKept = map[string]string{
	"nftables.service":          "it is masked, see otherFirewalls",
	"firewalld.service":         "it is masked, see otherFirewalls",
	"ssh.socket":                "Debian 13 has ssh.service listen, and the agent only asks whether somebody has turned this on",
	"redis-server.service":      "it is masked: each site has an instance of its own",
	"systemd-timedated.service": "D-Bus starts it, and timedatectl turns on whatever sets the clock, see clock",
	"systemd-networkd.service":  aboutNetwork,
	"networking.service":        aboutNetwork,
	"NetworkManager.service":    aboutNetwork,
	"dhcpcd.service":            aboutNetwork,
	"connman.service":           aboutNetwork,
	"wicked.service":            aboutNetwork,
}

const aboutNetwork = "it is one of several that can bring up the network: the agent only asks which one does"

// ofASite are the templates of units that belong to one site. The panel turns them on and off with the site, and "Apply the settings
// again" brings them back.
var ofASite = []string{
	"cron.service", "fpm.service", "fpm.socket", "postgresql.service", "postgresql.slice", "program.service", "redis.service", "reload.service", "reload.socket",
	"site.slice", "status.service", "status.socket", "user.slice",
}

// Whatever the panel writes or needs has to come back with a later setup, or there is a reason why not. A new unit belongs into kept or
// startedUnits.
func TestEveryUnitIsKept(t *testing.T) {
	h := newHost(t)
	h.write(notify.SettingsPath, "{}")
	h.wantedServers = []agent.DatabaseServer{{Kind: api.MariaDB, Unit: "mariadb.service"}, {Kind: api.PostgreSQL}}
	kept, err := h.kept(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	known := slices.Clone(startedUnits)
	for _, unit := range kept {
		known = append(known, unit.unit)
	}
	kind := regexp.MustCompile(`\.(service|socket|timer|swap|path|mount|target)$`)
	found := map[string]string{} // where a unit is, by its name
	for _, path := range must(filepath.Glob("../../packaging/*")) {
		if name := filepath.Base(path); kind.MatchString(name) {
			found[name] = path
		}
	}
	const template = "network.service" // of simple-panel-network.service
	for _, path := range must(filepath.Glob("../agent/templates/*.tmpl")) {
		name := strings.TrimSuffix(filepath.Base(path), ".tmpl")
		if kind.MatchString(name) && !slices.Contains(ofASite, name) {
			if name == template {
				name = networkUnit.unit
			}
			found[name] = path
		}
	}
	quoted := regexp.MustCompile(`"([A-Za-z][\w@.-]*\.(?:service|socket|timer|swap|path|mount))"`)
	for _, dir := range []string{"../*", "../../cmd/*"} {
		for _, path := range must(filepath.Glob(dir + "/*.go")) {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			for _, m := range quoted.FindAllStringSubmatch(string(must(os.ReadFile(path))), -1) {
				if name := m[1]; (!slices.Contains(ofASite, name) || name == cronUnit.unit) && name != template && name != "unchecked.service" { // a text
					found[m[1]] = path
				}
			}
		}
	}
	if len(found) < 25 {
		t.Errorf("only %d units: %v", len(found), found)
	}
	for name := range notKept {
		if found[name] == "" {
			t.Errorf("nothing needs %s any more", name)
		}
	}
	for name, path := range found {
		if !slices.Contains(known, name) && notKept[name] == "" {
			t.Errorf("%s in %s is neither in kept nor in startedUnits nor in notKept", name, path)
		}
	}
}

// Somebody has disabled, masked or stopped any of them.
func TestLaterSetupTurnsEveryUnitOnAgain(t *testing.T) {
	h := newHost(t)
	h.write(notify.SettingsPath, "{}")
	h.wantedServers = []agent.DatabaseServer{{Kind: api.MariaDB, Unit: "mariadb.service"}, {Kind: api.PostgreSQL}}
	h.mustSetup(answers())
	for _, unit := range must(h.kept(t.Context())) {
		if unit == backupTimer { // it stays off, see TestOnlyBackupsStayOff
			continue
		}
		for _, state := range []string{"disabled", "masked"} {
			h.enabled[unit.unit] = state
			h.stop(unit.unit)
			if h.mustSetup(answers()); h.enabled[unit.unit] != "" || h.active(unit.unit) != "active" && !unit.once {
				t.Errorf("%s was %s, and is %q and %s", unit.unit, state, h.enabled[unit.unit], h.active(unit.unit))
			}
		}
	}
	for _, unit := range startedUnits {
		path := "/etc/systemd/system/" + unit
		h.remove(path)
		if err := os.Symlink("/dev/null", h.at(path)); err != nil {
			t.Fatal(err)
		}
		if h.mustSetup(answers()); h.isMask(path) || strings.Count(h.out.String(), "Unmasking "+unit+"\n") != 1 {
			t.Errorf("%s is masked\n%s", unit, h.out)
		}
	}
	if h.mustSetup(answers()); strings.Contains(h.out.String(), "Unmasking") || strings.Contains(h.out.String(), "on again") {
		t.Errorf("once more:\n%s", h.out)
	}
}
