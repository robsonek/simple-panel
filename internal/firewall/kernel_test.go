package firewall

import (
	"net/netip"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func TestKernelOpens(t *testing.T) {
	const chain = "-N ufw-user-input\n-A ufw-user-input "
	for rule, want := range map[string][2]bool{ // for everybody, for some
		"-p tcp -m tcp --dport 22 -j ACCEPT":                                            {true, true},
		"-p tcp -m tcp --dport 22 -m comment --comment \"'dapp_OpenSSH'\" -j ACCEPT":    {true, true},
		"-p tcp -m multiport --dports 20:30,80 -j ACCEPT":                               {true, true},
		"-p tcp -m tcp --dport 22 -j ufw-user-limit-accept":                             {true, true},
		"-p tcp -m tcp --dport 22 -j ufw6-user-limit-accept":                            {true, true},
		"-s 192.0.2.0/24 -j ACCEPT":                                                     {false, true},
		"-s 192.0.2.0/24 -p tcp -m tcp --dport 22 -j ACCEPT":                            {false, true},
		"-i eth0 -p tcp -m tcp --dport 22 -j ACCEPT":                                    {false, true},
		"-p tcp -m tcp --dport 22 -j DROP":                                              {},
		"-p tcp -m tcp --dport 22 -j ufw-user-logging-input":                            {},
		"-p tcp -m tcp --dport 22 -m conntrack --ctstate NEW -m recent --set -j RETURN": {},
		"-p udp -m udp --dport 22 -j ACCEPT":                                            {},
		"-p tcp -m tcp --dport 2222 -j ACCEPT":                                          {},
	} {
		for i, everybody := range []bool{true, false} {
			if got := kernelOpens(chain+rule+"\n", 22, "tcp", everybody); got != want[i] {
				t.Errorf("%s: %v for everybody %v", rule, got, everybody)
			}
		}
	}
}

// A rule for several ports is one line in the kernel. It stands for none of its ports alone, but if it is still there after it was
// deleted, the port is still open.
func TestKernelHasARuleForSeveralPorts(t *testing.T) {
	const line = "-A ufw-user-input -p tcp -m multiport --dports 22,2222 -j ACCEPT\n"
	port, err := ident.ParsePort("2222")
	if err != nil {
		t.Fatal(err)
	}
	r := api.FirewallRule{Port: port, Proto: "tcp"}
	if kernelHas(line, r, false) || !kernelHas(line, r, true) || !kernelHas("-A ufw-user-input -p tcp -m tcp --dport 2222 -j ACCEPT\n", r, false) {
		t.Error("it does not tell them apart")
	}
	network := netip.MustParsePrefix("192.0.2.0/24")
	if r.From = &network; kernelHas(line, r, true) {
		t.Error("a rule for everybody is taken for one of some")
	}
	r.From = nil
	kernel := Kernel{map[string]string{"IPv4": line}}
	if kernel.agrees(Rules{}, r) {
		t.Error("the files do not have it any more, and the kernel does")
	}
}

// A rule for an application, or for this port and others, is another line than one of the panel. If the kernel lacks it, somebody whom
// the files let in does not get in.
func TestKernelLacksARuleOfAnotherForm(t *testing.T) {
	port, err := ident.ParsePort("22")
	if err != nil {
		t.Fatal(err)
	}
	network := netip.MustParsePrefix("192.0.2.7/32")
	r := api.FirewallRule{Port: port, Proto: "tcp", From: &network}
	entry := api.FirewallEntry{Action: "allow", IPv4: 1, Match: &api.FirewallMatch{Ports: []api.PortRange{{First: 22, Last: 22}, {First: 2222, Last: 2222}}, Proto: "tcp", From: &network}}
	files := Rules{All: []Rule{{FirewallEntry: entry}}}
	for line, want := range map[string]int{
		"-A ufw-user-input -s 192.0.2.7/32 -p tcp -m multiport --dports 22,2222 -j ACCEPT\n": 0,
		"-A ufw-user-input -s 192.0.2.8/32 -p tcp -m multiport --dports 22,2222 -j ACCEPT\n": 1,
		"": 1,
	} {
		if got := (Kernel{map[string]string{"IPv4": line}}).Differs(files, []api.FirewallRule{r, r}); len(got) != want || want > 0 && got[0] != "22/tcp for 192.0.2.7" {
			t.Errorf("%q: %q", line, got)
		}
	}
}
