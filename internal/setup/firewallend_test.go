package setup

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/firewall"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// movesTo gives SSH another port, and sshd knows it already.
func (h *host) movesTo(port string) {
	h.t.Helper()
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port "+port+"\n")
	h.systemctl([]string{"reload", sshService})
}

func (h *host) letsIn(address string, port int) bool {
	return h.connects(h.kernel, address, "eth9", port)
}

// connects reports whether somebody gets in over an interface with these rules in the kernel.
func (h *host) connects(kernel func(ipv6 bool) string, address, on string, port int) bool {
	from := netip.MustParseAddr(address)
	return !h.filtering || firewalltest.Connects(kernel(from.Is6()), map[bool]string{true: "allow", false: "deny"}[h.allows], from, on, port, "tcp")
}

func (h *host) without(rule string) {
	h.rules = slices.DeleteFunc(h.rules, func(r string) bool { return r == rule })
}

// The owner has made each rule of the list himself, so nothing in the firewall tells the port at which they are once SSH has moved. The
// setup has to know it as long as the list is not at the new port, whatever keeps it from there.
func TestTheOldPortIsKnownAsLongAsTheListWaits(t *testing.T) {
	t.Parallel()
	const his4, his6 = "ufw allow from 192.0.2.0/24 to any port 22 proto tcp\n", "ufw allow from 2001:db8::/64 to any port 22 proto tcp\n"
	const deny, denySome = "ufw deny 2222/tcp\n", "ufw deny from 192.0.2.0/24 to any port 2222 proto tcp comment 'mine'\n"
	for name, tt := range map[string]struct{ prevent, allow func(h *host) }{
		"a rule closes the new port":      {func(h *host) { h.rules = append(h.rules, deny) }, func(h *host) { h.without(deny) }},
		"a rule closes it for an address": {func(h *host) { h.rules = append(h.rules, denySome) }, func(h *host) { h.without(denySome) }},
		"the kernel refuses the new rule": {func(h *host) { h.refuses = "from 192.0.2.0/24 to any port 2222" }, func(h *host) { h.refuses = "" }},
		"the firewall cannot be read":     {func(h *host) { h.fail[ufw+" show added"] = "broken" }, func(h *host) { delete(h.fail, ufw+" show added") }},
		"an earlier change was cut off, and ufw is busy": {func(h *host) {
			h.write("/etc/simple-panel/setup.json", strings.Replace(h.read("/etc/simple-panel/setup.json"), "{", `{"Unfinished":["firewall"],`, 1))
			h.fail[ufw+" reload"] = "busy"
		}, func(h *host) { delete(h.fail, ufw+" reload") }},
	} {
		h := limited(t, his4, his6)
		h.mustSetup(answers())
		h.movesTo("2222")
		tt.prevent(h)
		for range 2 {
			_ = h.setup(answers())
			if h.letsIn("203.0.113.9", 2222) {
				t.Errorf("%s: everybody gets in: %q", name, h.rules)
			}
		}
		tt.allow(h)
		h.mustSetup(answers())
		if !h.letsIn("192.0.2.7", 2222) || !h.letsIn("2001:db8::9", 2222) || h.letsIn("203.0.113.9", 2222) {
			t.Errorf("%s: %q", name, h.rules)
		}
		if record := h.read(firewall.SSHAccessPath); !strings.Contains(record, "2222/tcp") || strings.Contains(record, `"22/tcp"`) {
			t.Errorf("%s: %s", name, record)
		}
	}
}

// sshdStops has the running sshd end, and a mistake in its files keep it from starting. Sessions go on. The next reload of sshd is after
// somebody has corrected that.
func (h *host) sshdStops() {
	h.t.Helper()
	h.sshdListens(650, 0, "/usr/sbin/sshd")
	h.units[sshService] = "failed"
	h.fail["/usr/sbin/sshd -T"] = "Bad configuration option: Prot"
}

func (h *host) sshdStarts() {
	h.t.Helper()
	delete(h.fail, "/usr/sbin/sshd -T")
	h.systemctl([]string{"restart", sshService})
}

// Nobody knows a port of SSH while sshd does not start. That is not the same as that there is no list: once the mistake is corrected, the
// list goes to the new port.
func TestTheListIsKnownWhileSSHDoesNotStart(t *testing.T) {
	t.Parallel()
	for name, rules := range map[string][]string{
		"made by the owner": {officeRule, "ufw allow from 2001:db8::/64 to any port 22 proto tcp\n"},
		"made by the panel": {listed4, listed6},
	} {
		h := limited(t, rules...)
		h.mustSetup(answers())
		h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 2222\n")
		h.sshdStops()
		for range 2 {
			if err := h.setup(answers()); err == nil {
				t.Errorf("%s: no error, although sshd does not start", name)
			}
			if !strings.Contains(h.read(firewall.SSHAccessPath), `"22/tcp"`) || !slices.Contains(h.rules, rules[0]) || !slices.Contains(h.rules, rules[1]) {
				t.Errorf("%s: the list is forgotten: %q, %s", name, h.rules, h.read(firewall.SSHAccessPath))
			}
		}
		h.sshdStarts()
		h.mustSetup(answers())
		if h.letsIn("203.0.113.9", 2222) || !h.letsIn("192.0.2.7", 2222) || !h.letsIn("2001:db8::9", 2222) {
			t.Errorf("%s: %q", name, h.rules)
		}
	}
}

// A reload has left the firewall off, so somebody has got in who is not in the list. The setup says that before it turns it on.
func TestTheSetupLocksNobodyOutAfterAReloadThatFailed(t *testing.T) {
	t.Parallel()
	h := limited(t, listed4)
	h.write("/etc/simple-panel/setup.json", strings.Replace(h.read("/etc/simple-panel/setup.json"), "{", `{"Unfinished":["firewall","firewall-reload"],`, 1))
	h.filtering = false
	h.write("/etc/ufw/ufw.conf", "ENABLED=no\n")
	h.inSession("203.0.113.9", 22)
	for range 2 {
		if err := h.setup(answers()); err == nil || h.filtering || !strings.Contains(err.Error(), "you could lock yourself out: this session comes from 203.0.113.9") {
			t.Errorf("on: %v, %v", h.filtering, err)
		}
	}
	h.rules = append(h.rules, "ufw allow from 203.0.113.9 to any port 22 proto tcp\n")
	h.mustSetup(answers())
	if !h.filtering || strings.Contains(h.read("/etc/simple-panel/setup.json"), firewallReloadPart) {
		t.Errorf("on: %v, %s", h.filtering, h.read("/etc/simple-panel/setup.json"))
	}
	// SSH has moved meanwhile. The port before is closed in the same run, once the firewall is on and the kernel can be asked.
	h.filtering = false
	h.write("/etc/simple-panel/setup.json", strings.Replace(h.read("/etc/simple-panel/setup.json"), "{", `{"Unfinished":["firewall","firewall-reload"],`, 1))
	h.movesTo("2222")
	h.mustSetup(answers())
	if got := strings.Join(h.sshRules(), ""); !h.filtering || strings.Contains(got, " port 22 ") || !h.letsIn("192.0.2.7", 2222) {
		t.Errorf("on: %v, %q", h.filtering, got)
	}
}

// What ufw says about itself is neither on nor off. That is no firewall that is off, which the setup would turn on.
func TestAStateOfTheFirewallThatNobodyKnowsIsAnError(t *testing.T) {
	t.Parallel()
	h := limited(t, listed4)
	h.strange = true
	calls := len(h.lines())
	if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "ufw does not say whether the firewall is on") {
		t.Errorf("%v", err)
	}
	if slices.Contains(h.lines()[calls:], ufw+" --force enable") || !slices.Equal(h.sshRules(), []string{listed4}) {
		t.Errorf("%q", h.rules)
	}
}

// ufw has one rule for the same connections, and that one is of the owner. The setup names it, leaves the port and keeps the list where it
// is, or the port would open to somebody whom he keeps out.
func TestARuleOfTheOwnerForAnAddressOfTheListIsNotReplaced(t *testing.T) {
	t.Parallel()
	for _, his := range []string{
		"ufw deny from 192.0.2.0/24 to any port 2222 proto tcp\n",
		"ufw reject from 192.0.2.0/24 to any port 2222 proto tcp comment 'no'\n",
		"ufw deny log from 2001:db8::/64 to any port 2222 proto tcp\n",
	} {
		h := limited(t, listed4, listed6, his)
		h.movesTo("2222")
		for range 2 {
			err := h.setup(answers())
			if err == nil || !strings.Contains(err.Error(), "the firewall does not let in port 2222/tcp of SSH") || !strings.Contains(err.Error(), "opened port 2222/tcp to nobody of that list") {
				t.Errorf("%q: nobody of the list gets in, and the setup says %v", his, err)
			}
			if !slices.Contains(h.rules, his) || !slices.Equal(h.sshRules(), []string{listed4, listed6}) || err != nil && !strings.Contains(err.Error(), "run: "+strings.Replace(strings.TrimSpace(his), "ufw ", "ufw delete ", 1)[:20]) {
				t.Errorf("%q: %q\n%s", his, h.rules, h.out)
			}
		}
		h.without(his)
		h.mustSetup(answers())
		if got := strings.Join(h.sshRules(), ""); len(h.sshRules()) != 2 || strings.Count(got, " port 2222 ") != 2 {
			t.Errorf("%q", h.sshRules())
		}
	}
	// One of them opens it to the same address in another way. That is as good.
	const limit = "ufw limit from 192.0.2.0/24 to any port 2222 proto tcp\n"
	h := limited(t, listed4, listed6, limit)
	h.movesTo("2222")
	h.mustSetup(answers())
	if !slices.Contains(h.rules, limit) || len(h.sshRules()) != 1 {
		t.Errorf("%q", h.rules)
	}
	// If the firewall was off, it does not turn on with a port of SSH that nobody of the list reaches.
	const deny = "ufw deny from 192.0.2.0/24 to any port 2222 proto tcp\n"
	h = limited(t, listed4, deny)
	h.movesTo("2222")
	h.filtering = false
	if err := h.setup(answers()); err == nil || h.filtering || !strings.Contains(err.Error(), "ufw delete deny from 192.0.2.0/24") {
		t.Errorf("on: %v, %v", h.filtering, err)
	}
}

// ufw has one rule for the same connections, so one of the setup would take the place of one of the owner, whatever that does.
func TestTheSetupReplacesNoRuleOfTheOwner(t *testing.T) {
	t.Parallel()
	for _, port := range []string{"22", "80"} {
		beside := []string{"", "ufw allow " + port, "ufw allow in on eth0 to any port " + port + " proto tcp", "ufw deny from 192.0.2.0/24"}
		for _, action := range []string{"allow", "limit", "deny", "reject log"} {
			for _, half := range []string{"", "4", "6"} {
				for _, other := range beside {
					h := newHost(t)
					h.write(ufw, "")
					h.begun()
					his := fmt.Sprintf("ufw %s %s/tcp", action, port)
					h.rules = []string{his + "\n"}
					if other != "" {
						h.rules = []string{other + "\n", his + "\n"}
					}
					if half != "" {
						h.halves = map[string]string{his: half}
					}
					before := slices.Clone(h.rules)
					_ = h.firewall(t.Context()) // it can end with the name of a rule
					for _, r := range before {
						mended := h.halves[his] == "" && (action == "allow" || action == "limit") // as his other half is
						if !slices.Contains(h.rules, r) || h.halves[his] != half && !mended {
							t.Errorf("%q, half %q: %q %v", before, half, h.rules, h.halves)
						}
					}
				}
			}
		}
	}
}

// Whatever opens the new port in the files, the old one stays until the kernel has that rule.
func TestTheOldPortOfSSHStaysUntilTheKernelHasTheNewOne(t *testing.T) {
	t.Parallel()
	const own = "ufw allow 2222/tcp comment 'simple-panel: SSH'\n"
	for _, opens := range []string{"ufw allow 2222/tcp\n", "ufw allow 2200:2300/tcp\n", "ufw allow 2222\n", own} {
		h := ready(t)
		h.rules = append(h.rules, opens)
		h.movesTo("2222")
		h.unloaded, h.deadRules = map[string]bool{strings.TrimSpace(strings.TrimSuffix(opens, " comment 'simple-panel: SSH'\n")): true}, true
		for range 2 {
			if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "port 2222/tcp") {
				t.Errorf("%q: %v", opens, err)
			}
			if !h.letsIn("203.0.113.9", 22) {
				t.Errorf("%q: nobody gets in at either port: %q", opens, h.rules)
			}
		}
		h.deadRules = false
		h.mustSetup(answers())
		if h.letsIn("203.0.113.9", 22) || !h.letsIn("203.0.113.9", 2222) {
			t.Errorf("%q: %q", opens, h.rules)
		}
	}
}

// The setup is killed while it closes the port that SSH has left, and SSH comes back to that one. It has only a part of the list by then,
// and the whole is at the port that SSH leaves now.
func TestSSHComesBackToAPortThatWasBeingClosed(t *testing.T) {
	t.Parallel()
	h := limited(t, listed4, listed6)
	h.movesTo("2222")
	deletions := 0
	h.disturb = func(args []string) error {
		if args[0] == "delete" {
			if deletions++; deletions == 2 {
				panic(killed{})
			}
		}
		return nil
	}
	func() {
		defer func() {
			if recover() != (killed{}) {
				t.Fatal("it was not killed")
			}
		}()
		_ = h.setup(answers())
	}()
	h.disturb = nil
	h.movesTo("22")
	h.mustSetup(answers())
	if len(h.sshRules()) != 2 || !h.letsIn("192.0.2.7", 22) || !h.letsIn("2001:db8::9", 22) || h.letsIn("203.0.113.9", 22) {
		t.Errorf("%q", h.sshRules())
	}
}

// ufw turns the firewall off to load its rules, and cannot turn it on again because of one that the kernel refuses.
func TestAReloadThatLeavesTheFirewallOffIsAnError(t *testing.T) {
	t.Parallel()
	const bad = "ufw allow from 198.51.100.9 to any port 3000 proto tcp\n"
	h := limited(t, listed4, bad)
	h.write("/etc/simple-panel/setup.json", strings.Replace(h.read("/etc/simple-panel/setup.json"), "{", `{"Unfinished":["firewall"],`, 1))
	h.refuses, h.offAfter = "from 198.51.100.9", true
	for try := range 3 {
		err := h.setup(answers())
		if err == nil || h.filtering || !strings.Contains(err.Error(), "the firewall is off, and ufw has not turned it on again") || !strings.Contains(err.Error(), "run: ufw enable") {
			t.Errorf("try %d: on: %v, %v", try, h.filtering, err)
		}
		if !slices.Contains(h.rules, bad) || !slices.Contains(h.rules, listed4) {
			t.Fatalf("%q", h.rules)
		}
	}
	h.without(bad)
	h.mustSetup(answers())
	if !h.filtering || h.letsIn("203.0.113.9", 22) || !h.letsIn("192.0.2.7", 22) {
		t.Errorf("on: %v, %q", h.filtering, h.rules)
	}

	// It is one that the setup has added. It goes again, and the firewall is on as before.
	h = limited(t, listed4, listed6)
	h.movesTo("2222")
	h.refuses, h.offAfter = "from 192.0.2.0/24 to any port 2222", true
	for range 2 {
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "so they were taken out again") || !h.filtering {
			t.Errorf("on: %v, %v", h.filtering, err)
		}
		if !slices.Equal(h.sshRules(), []string{listed4, listed6}) {
			t.Errorf("%q", h.sshRules())
		}
	}
	h.refuses = ""
	h.mustSetup(answers())
	if len(h.sshRules()) != 2 || !h.letsIn("192.0.2.7", 2222) {
		t.Errorf("%q", h.sshRules())
	}
}

// The firewall is on and lets in whatever no rule is about. To close that loads all rules, as a reload does, and can leave it off as well.
func TestClosingTheRestThatLeavesTheFirewallOffIsAnError(t *testing.T) {
	t.Parallel()
	h := limited(t, listed4, "ufw allow from 198.51.100.9 to any port 3000 proto tcp\n")
	h.allows, h.refuses, h.offAfter = true, "from 198.51.100.9", true
	for try := range 2 {
		h.out.Reset()
		err := h.setup(answers())
		if err == nil || h.filtering || !strings.Contains(err.Error(), "the firewall is off, and ufw has not turned it on again") || strings.Contains(h.out.String()+err.Error(), "Only these addresses") {
			t.Errorf("try %d: on: %v, %v\n%s", try, h.filtering, err, h.out)
		}
	}
	h.refuses = ""
	h.out.Reset()
	h.mustSetup(answers())
	if !h.filtering || h.allows || h.letsIn("203.0.113.9", 22) || !strings.Contains(h.out.String(), "Only these addresses can reach SSH at port 22: 192.0.2.0/24") {
		t.Errorf("on: %v, lets in the rest: %v\n%s", h.filtering, h.allows, h.out)
	}
}

// A rule for an interface closes the new port as well, if somebody comes that way. The setup says it, although it is not certain.
func TestARuleThatMayKeepOutSomebodyOfTheListIsNamed(t *testing.T) {
	t.Parallel()
	h := limited(t, "ufw reject in on eth0 to any port 2222\n", listed4)
	h.movesTo("2222")
	h.mustSetup(answers())
	if want := `the firewall rule "ufw reject in on eth0 to any port 2222" may keep some out of SSH at port 2222/tcp who are to reach it`; !strings.Contains(h.out.String(), want) {
		t.Errorf("no %q in\n%s", want, h.out)
	}
}

// The setup only says "only" if nobody else gets in for another reason.
func TestTheSetupNamesWhoElseReachesSSH(t *testing.T) {
	t.Parallel()
	const only, others = "Only these addresses can reach SSH at port 22: 192.0.2.0/24", "These addresses can reach SSH at port 22: 192.0.2.0/24. Others can as well, or may, because of your firewall rules: "
	for rule, named := range map[string]bool{
		"ufw allow in on eth0 to any port 22\n":                  true,
		"ufw allow in on wg0\n":                                  true,
		"ufw allow to 203.0.113.5 port 22 proto tcp\n":           true,
		"ufw allow from 10.0.0.0/8\n":                            true,
		"ufw deny from 192.0.2.9\n":                              false,
		"ufw allow from 10.0.0.0/8 to any port 3000 proto tcp\n": false,
	} {
		h := limited(t, listed4, rule)
		h.mustSetup(answers())
		out := h.out.String()
		if strings.Contains(out, only) == named || strings.Contains(out, others) != named || named && !strings.Contains(out, strings.TrimSpace(rule)) {
			t.Errorf("%q:\n%s", rule, out)
		}
	}
}

// SSH has moved, and the port before is closed or used for something else, before a setup has run. The rules do not tell any more who is to
// reach SSH, and the file does.
func TestTheFileSaysWhoIsToReachSSH(t *testing.T) {
	t.Parallel()
	const his, all22, stranger = "ufw allow from 192.0.2.0/24 to any port 22 proto tcp\n", "ufw allow 22/tcp comment 'simple-panel: SSH'\n", "203.0.113.9"
	at := func(rule string) string { return strings.Replace(rule, "port 22 ", "port 2222 ", 1) }
	const phone = "ufw allow from 198.51.100.9 to any port 22 proto tcp comment 'simple-panel: SSH'\n"

	// Somebody takes the office off the list in the panel once SSH has moved. The rule of the owner at the port before is no reason to let it
	// in again.
	h := limited(t, his)
	h.mustSetup(answers())
	h.movesTo("2222")
	h.rules = append(h.rules, at(phone))
	h.agentLooks("2222/tcp", true)
	for range 2 {
		h.mustSetup(answers())
		if h.letsIn("192.0.2.7", 2222) || !h.letsIn("198.51.100.9", 2222) || h.letsIn(stranger, 2222) {
			t.Errorf("taken off: %q", h.rules)
		}
	}

	// The port before is open for everybody, for something else.
	h = limited(t, listed4)
	h.mustSetup(answers())
	h.movesTo("2222")
	h.rules = append(h.rules, "ufw allow 22/tcp\n")
	h.mustSetup(answers())
	if !h.letsIn("192.0.2.7", 2222) || h.letsIn(stranger, 2222) || !h.letsIn(stranger, 22) {
		t.Errorf("used for something else: %q", h.rules)
	}
	h.movesTo("22")
	h.mustSetup(answers())
	h.movesTo("3333")
	h.mustSetup(answers())
	if !h.letsIn("192.0.2.7", 3333) || h.letsIn(stranger, 3333) {
		t.Errorf("SSH was there again: %q", h.rules)
	}

	// Everybody reaches SSH. A rule that names no port is no decision about the new one.
	for _, rule := range []string{"ufw allow from 10.0.0.0/8\n", "ufw allow in on wg0\n"} {
		h = limited(t, all22, rule)
		h.mustSetup(answers())
		h.movesTo("2222")
		h.mustSetup(answers())
		if !h.letsIn(stranger, 2222) || h.letsIn(stranger, 22) {
			t.Errorf("%q: %q", rule, h.rules)
		}
		// But if he deletes the one for everybody at the port that SSH has, only those of the other one are to get in.
		h.without("ufw allow 2222/tcp comment 'simple-panel: SSH'\n")
		h.mustSetup(answers())
		h.movesTo("3333")
		h.mustSetup(answers())
		if h.letsIn(stranger, 2222) || h.letsIn(stranger, 3333) {
			t.Errorf("%q is all that is left: %q", rule, h.rules)
		}
	}
	// One that names the new port is.
	h = limited(t, all22, at(his))
	h.movesTo("2222")
	h.mustSetup(answers())
	h.movesTo("3333")
	h.mustSetup(answers())
	if h.letsIn(stranger, 3333) || !h.letsIn("192.0.2.7", 3333) {
		t.Errorf("his decision: %q", h.rules)
	}

	// The panel had the new port open for everybody. The setup leaves the rule, says so each time, and has not forgotten the list.
	const own = "ufw allow 2222/tcp comment 'simple-panel rule'\n"
	h = limited(t, listed4, own)
	h.movesTo("2222")
	for range 2 {
		h.out.Reset()
		h.mustSetup(answers())
		if !slices.Contains(h.rules, own) || !strings.Contains(h.out.String(), "a rule that was there before opens port 2222/tcp for everybody") {
			t.Errorf("%q\n%s", h.rules, h.out)
		}
	}
	h.without(own)
	h.mustSetup(answers())
	if h.letsIn(stranger, 2222) || !h.letsIn("192.0.2.7", 2222) {
		t.Errorf("open before: %q", h.rules)
	}

	// Everybody is let in only behind a rule that keeps everybody out. So the list is all there is.
	h = limited(t, listed4, "ufw deny 22/tcp\n", "ufw allow 20:30/tcp\n")
	h.movesTo("2222")
	h.mustSetup(answers())
	if h.letsIn(stranger, 2222) || !h.letsIn("192.0.2.7", 2222) {
		t.Errorf("behind another rule: %q", h.rules)
	}

	// He takes an address off with ufw while SSH gets a second port.
	h = limited(t, listed4, listed6)
	h.without(listed6)
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 22\nPort 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if h.letsIn("2001:db8::9", 2222) || !h.letsIn("192.0.2.7", 2222) {
		t.Errorf("a second port: %q", h.rules)
	}

	// The agent has not finished a change, so the rules at the port have more than the list.
	h = limited(t, listed4)
	h.rules = append(h.rules, listed6)
	h.write(agent.FirewallCutPath, "{}")
	h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 22\nPort 2222\n")
	h.systemctl([]string{"reload", sshService})
	h.mustSetup(answers())
	if h.letsIn("2001:db8::9", 2222) || !h.letsIn("192.0.2.7", 2222) {
		t.Errorf("a change that was cut off: %q", h.rules)
	}
}

// Nobody can tell from a rule for an interface who is to reach SSH. The setup opens nothing, and leaves the port before.
func TestTheSetupDoesNotGuessWhoReachesSSH(t *testing.T) {
	t.Parallel()
	const vpn = "ufw allow in on wg0 to any port 22 proto tcp\n"
	h := limited(t, vpn)
	h.mustSetup(answers())
	h.movesTo("2222")
	for range 2 {
		before := slices.Clone(h.rules)
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "SSH uses port 2222/tcp now, and the setup does not know who is to reach it, because the present rule is about more than addresses") || !slices.Equal(h.rules, before) {
			t.Errorf("%v, %q", err, h.rules)
		}
	}
	h.rules = append(h.rules, "ufw allow in on wg0 to any port 2222 proto tcp\n")
	h.mustSetup(answers())
	if h.letsIn("203.0.113.9", 2222) || !h.connects(h.kernel, "203.0.113.9", "wg0", 2222) {
		t.Errorf("%q", h.rules)
	}
}

// A server has no file after an update from a version that did not know it, and one that nobody can read counts as none. Then the rules say
// it, and if they do not, nobody is let in.
func TestAServerWithoutTheFileForSSH(t *testing.T) {
	t.Parallel()
	const stranger, all = "203.0.113.9", "ufw allow 22/tcp comment 'simple-panel: SSH'\n"
	for _, broken := range []string{"", "{", "[]", `{"Ports":["22/tcp"],"List":[{"From":"","Action":"allow"}]}`, `{"Ports":["22/tcp"],"List":[{"From":"0.0.0.0/0","Action":"deny"}]}`} {
		without := func(rules ...string) *host {
			h := limited(t, rules...)
			h.remove(firewall.SSHAccessPath)
			if broken != "" {
				h.write(firewall.SSHAccessPath, broken)
			}
			return h
		}
		for name, tt := range map[string]struct {
			rules      []string
			move       bool
			port       int
			lets, some bool // a stranger, and somebody of the list
		}{
			"everybody":                    {[]string{all}, false, 22, true, true},
			"everybody, and SSH has moved": {[]string{all, "ufw allow in on wg0\n"}, true, 2222, true, true},
			"some":                         {[]string{officeRule}, false, 22, false, true},
			"some that the panel has, and SSH has moved": {[]string{listed4}, true, 2222, false, true},
		} {
			h := without(tt.rules...)
			if tt.move {
				h.movesTo("2222")
			}
			h.mustSetup(answers())
			if h.letsIn(stranger, tt.port) != tt.lets || h.letsIn("192.0.2.7", tt.port) != tt.some {
				t.Errorf("%q, %s: %q", broken, name, h.rules)
			}
			if access, there, err := firewall.ReadSSHAccess(h.root); err != nil || !there || !slices.Equal(access.Ports, []string{fmt.Sprintf("%d/tcp", tt.port)}) || access.Everybody != tt.lets {
				t.Errorf("%q, %s: %+v, %v, %v", broken, name, access, there, err)
			}
		}
		// The new port has a rule of the owner, and the one before the list.
		h := without(listed4, "ufw allow from 198.51.100.9 to any port 2222 proto tcp\n")
		h.movesTo("2222")
		h.mustSetup(answers())
		if !h.letsIn("192.0.2.7", 2222) || !h.letsIn("198.51.100.9", 2222) || h.letsIn(stranger, 2222) {
			t.Errorf("%q, a rule at the new port: %q", broken, h.rules)
		}
		// A list that the owner has made himself, and SSH has moved. No rule of the setup says where it was.
		h = without(officeRule)
		h.movesTo("2222")
		before := slices.Clone(h.rules)
		if err := h.setup(answers()); err == nil || !strings.Contains(err.Error(), "because no rule of the firewall says it") || !slices.Equal(h.rules, before) {
			t.Errorf("%q: %v, %q", broken, err, h.rules)
		}
		h.rules = append(h.rules, "ufw allow 2222/tcp\n")
		h.mustSetup(answers())
	}
}

// SSH moves again and again. The owner has rules of his own there, the kernel refuses one, ufw is busy or leaves the firewall off, and the
// setup is killed. Whenever it is content, the kernel has what the files say, and all of the list get in or it has named the rule that
// keeps them out. A stranger never does.
func TestRandomSetupsSayWhatIsSo(t *testing.T) {
	const stranger = "203.0.113.9"
	randomtest.Each(t, 40, 8, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 1737))
		var list, rules []string
		mark := []string{"", " comment 'simple-panel: SSH'"}[random.IntN(2)] // the owner has made each rule himself, or the panel
		for _, network := range []string{"192.0.2.0/24", "198.51.100.9", "2001:db8::/64"} {
			if random.IntN(2) == 0 {
				list = append(list, network)
				rules = append(rules, fmt.Sprintf("ufw allow from %s to any port 22 proto tcp%s\n", network, mark))
			}
		}
		if len(list) == 0 {
			rules = []string{"ufw allow 22/tcp comment 'simple-panel: SSH'\n"}
		}
		h := limited(t, rules...)
		if len(list) > 0 && random.IntN(3) == 0 { // SSH has two ports, and he has a rule for both of them together
			h.write("/etc/ssh/sshd_config.d/10-port.conf", "Port 22\nPort 2222\n")
			h.systemctl([]string{"reload", sshService})
			h.without(rules[0])
			h.rules = append(h.rules, fmt.Sprintf("ufw allow from %s to any port 22,2222 proto tcp\n", list[0]))
			for _, network := range list[1:] {
				h.rules = append(h.rules, fmt.Sprintf("ufw allow from %s to any port 2222 proto tcp%s\n", network, mark))
			}
			rules = slices.Clone(h.rules)
		}
		h.mustSetup(answers())
		var his []string
		for range random.IntN(4) {
			r := []string{
				"ufw deny 2222/tcp\n", "ufw deny from 192.0.2.0/24 to any port 2222 proto tcp\n", "ufw reject from 2001:db8::/64 to any port 3333 proto tcp comment 'no'\n",
				"ufw allow from 10.0.0.0/8 to any port 3333 proto tcp\n", "ufw deny from 192.0.2.128/25 to any port 3333 proto tcp\n", "ufw deny from 203.0.113.0/24\n",
				// Others who get in for every other reason.
				"ufw allow from 10.0.0.0/8\n", "ufw limit from 10.0.0.0/8\n", "ufw allow from 10.0.0.0/8 to any port 2000:4000 proto tcp\n", "ufw allow from 10.0.0.0/8 to any app OpenSSH\n", "ufw allow in on wg0\n", "ufw allow in on wg0 to any port 2222\n",
			}[random.IntN(12)]
			names := strings.Contains(r, " port ") || strings.Contains(r, " app ")
			if !slices.Contains(his, r) && !(strings.HasPrefix(r, "ufw allow") && names && len(list) == 0) { // or SSH would only be for some there
				his = append(his, r)
			}
		}
		h.rules = slices.Concat(his, h.rules)
		reached := func(address string) bool { // by the list
			for _, network := range list {
				if network == address || strings.Contains(network, "/") && netip.MustParsePrefix(network).Contains(netip.MustParseAddr(address)) {
					return true
				}
			}
			return len(list) == 0
		}
		samples := []string{"192.0.2.7", "192.0.2.200", "198.51.100.9", "2001:db8::9", stranger, "2001:db9::9"}

		var walk []string
		port, named := "22", false
		for range 2 + random.IntN(4) {
			port = []string{"22", "2222", "3333"}[random.IntN(3)]
			h.movesTo(port)
			h.refuses, h.offAfter, h.disturb = "", false, nil
			n, halfway, what := random.IntN(4), random.IntN(2) == 0, ""
			if random.IntN(4) == 0 { // somebody has changed what happens to connections that no rule is about
				h.allows = true
				walk = append(walk, "everybody gets in without a rule")
			}
			if random.IntN(4) == 0 { // the kernel has lost a rule, whoever has made it
				text, _, _ := strings.Cut(strings.TrimSpace(h.rules[random.IntN(len(h.rules))]), " comment ")
				h.unloaded = map[string]bool{text: true}
				walk = append(walk, "without "+text)
			}
			h.out.Reset()
			switch random.IntN(6) {
			case 5:
				what = "sshd does not start"
				h.sshdStops()
			case 0:
				what = "busy"
				h.disturb = func(args []string) error {
					if n--; n < 0 && n > -3 {
						h.filtering = h.filtering && (args[0] != "reload" || halfway)
						return &sysrun.ExitError{Cmd: ufw, Code: 1, Stderr: "ERROR: busy"}
					}
					return nil
				}
			case 1:
				what = "killed"
				h.disturb = func(args []string) error {
					if n--; n != -1 {
						return nil
					}
					if halfway {
						h.disturb = nil
						was := slices.Clone(h.rules)
						_, _ = h.ufw(args)
						for _, r := range was {
							if !slices.Contains(h.rules, r) {
								text, _, _ := strings.Cut(strings.TrimSpace(r), " comment ")
								h.kept = append(h.kept, text)
							}
						}
						for _, r := range h.rules {
							if text, _, _ := strings.Cut(strings.TrimSpace(r), " comment "); !slices.Contains(was, r) {
								h.unloaded = map[string]bool{text: true}
							}
						}
					}
					panic(killed{})
				}
			case 2:
				h.refuses, h.offAfter = "allow from "+[]string{"192.0.2.0/24", "2001:db8::/64"}[random.IntN(2)]+" to any port "+port, halfway
				what = "refuses " + h.refuses
			}
			err := func() (err error) {
				defer func() {
					if v := recover(); v == (killed{}) {
						err = errors.New("killed")
					} else if v != nil {
						panic(v)
					}
				}()
				return h.setup(answers())
			}()
			walk = append(walk, strings.TrimSpace(fmt.Sprint(port, " ", what, " ", err)))
			said := h.out.String() + fmt.Sprint(err)
			named = named || strings.Contains(said, "ufw delete deny") || strings.Contains(said, "ufw delete reject")
			if len(h.fail) > 0 {
				if h.sshdStarts(); err == nil {
					t.Fatalf("%q: content, although sshd does not start", walk)
				}
			}
			number, _ := strconv.Atoi(port)
			const says = "Only these addresses can reach SSH at port "
			if strings.Contains(h.out.String(), says+port+":") && (!h.filtering || h.letsIn(stranger, number)) {
				t.Fatalf("%q: it says that only some get in, and everybody does", walk)
			}
			if h.filtering && !h.allows && len(list) > 0 && h.letsIn(stranger, number) {
				t.Fatalf("%q: a stranger gets in: %q", walk, h.rules)
			}
			for _, r := range his {
				if !slices.Contains(h.rules, r) {
					t.Fatalf("%q: %q of the owner is gone", walk, r)
				}
			}
			if err != nil {
				continue
			}
			if !h.filtering {
				t.Fatalf("%q: content, and the firewall is off", walk)
			}
			for _, address := range samples {
				// He may keep out some of everybody, and the setup need not say it.
				if reached(address) && !h.letsIn(address, number) && !named && (len(list) > 0 || !slices.ContainsFunc(his, func(r string) bool { return !strings.Contains(r, "ufw allow") && !strings.Contains(r, "ufw limit") })) {
					t.Fatalf("%q: content, and %s does not get in at port %s: %q", walk, address, port, h.rules)
				}
			}
			if h.allows {
				t.Fatalf("%q: content, and the firewall lets in whatever no rule is about", walk)
			}
			loaded := func(ipv6 bool) string { return h.stored().Kernel(ipv6, nil) } // the kernel once it has all that the files have
			for _, at := range []int{number, 80, 443} {
				for _, address := range append(samples, "10.0.0.1") {
					for _, on := range []string{"eth0", "wg0", "eth9"} {
						if in, files := h.connects(h.kernel, address, on, at), h.connects(loaded, address, on, at); in != files {
							t.Fatalf("%q: content, and %s over %s gets in at port %d: %t, by the files: %t; the kernel lacks %v and still has %q", walk, address, on, at, in, files, h.unloaded, h.kept)
						}
					}
				}
			}
		}
		// The owner deletes what is in the way.
		h.refuses, h.disturb, h.unloaded = "", nil, nil
		for _, r := range his {
			if !strings.HasPrefix(r, "ufw allow") {
				h.without(r)
			}
		}
		if err := h.setup(answers()); err != nil {
			t.Fatalf("%q: from %q and %q: nothing is in the way any more, and still: %v", walk, rules, his, err)
		}
		number, _ := strconv.Atoi(port)
		for _, address := range samples {
			if in := h.letsIn(address, number); in != reached(address) {
				t.Errorf("%q: from %q and %q, in the end %s gets in at port %s: %v\n%q", walk, rules, his, address, port, in, h.rules)
			}
		}
	})
}
