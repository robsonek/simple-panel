package agent

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/randomtest"
)

// siteSets are the sets of the rules that have users of sites in them, and what an element does for its site. A new one belongs
// here, and into withinReach if it gives a site something of its own.
var siteSets = map[string]func(rest []string, to netip.AddrPort, here bool) bool{
	"open": func([]string, netip.AddrPort, bool) bool { return true },
	"own":  func([]string, netip.AddrPort, bool) bool { return false }, // only its mark
	"ports": func(rest []string, to netip.AddrPort, here bool) bool {
		return here && rest[0] == fmt.Sprint(to.Port())
	},
	"nets4": inNetwork, "nets6": inNetwork, "netports4": inNetwork, "netports6": inNetwork,
	"targets4": isTarget, "targets6": isTarget,
}

func inNetwork(rest []string, to netip.AddrPort, here bool) bool {
	return !here && netip.MustParsePrefix(rest[0]).Contains(to.Addr()) && (len(rest) == 1 || rest[1] == fmt.Sprint(to.Port()))
}

func isTarget(rest []string, to netip.AddrPort, _ bool) bool {
	return rest[0] == to.Addr().String() && rest[1] == fmt.Sprint(to.Port())
}

// opens reports whether the rules that are loaded let a site reach this over TCP by something that only it has. here is whether
// the address is one of this server.
func (n *netKernel) opens(uid int, to netip.AddrPort, here bool) bool {
	n.t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	for set, elements := range n.elements {
		for _, element := range elements {
			fields := strings.Split(element, " . ")
			if fields[0] != fmt.Sprint(uid) {
				continue
			}
			does := siteSets[set]
			if does == nil {
				n.t.Fatalf("the set %s is new: %s", set, element)
			}
			if does(fields[1:], to, here) {
				return true
			}
		}
	}
	return false
}

// Whoever turns a site off is not asked about its network, and an SSH session goes on. So with any settings on the server and
// any others in the panel, the site reaches nothing afterwards that it did not reach before: looked at in the rules, and not in
// what the settings say.
func TestRandomSitesThatAreTurnedOffReachNoMore(t *testing.T) {
	randomtest.Each(t, 40, 12, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 105))
		some := func(all ...string) (chosen []string) {
			for _, one := range all {
				if random.IntN(3) == 0 {
					chosen = append(chosen, one)
				}
			}
			return chosen
		}
		targets := []string{"http://127.0.0.1:3000", "http://localhost:3000", "http://[::1]:3000", "http://0.0.0.0:3000", "http://127.0.0.1:4000", "http://10.0.0.5:3000",
			"http://10.0.0.5:5432", "https://10.1.0.5:8443", "http://203.0.113.7:3000", "http://[fd00:1::5]:3000", "http://app.example.com:3000", "http://127.0.0.1"}
		settings := func(enabled bool) api.SiteSpec {
			spec := map[int]func() api.SiteSpec{
				0: func() api.SiteSpec { return phpSite(t, "a.test") },
				1: func() api.SiteSpec { return staticSite(t, "a.test") },
			}[random.IntN(5)]
			made := proxySite(t, "a.test", targets[random.IntN(len(targets))])
			if spec != nil {
				made = spec()
			}
			if made.Enabled = enabled; random.IntN(4) > 0 {
				made = closedSpec(made, ports(t, some("25", "3000", "4000")...), networks(t, some("10.0.0.0/8", "10.0.0.5", "10.0.0.5 5432", "10.1.0.0/16 8443", "fd00:1::/64 3000")...))
			}
			return made
		}
		var probes []netip.AddrPort
		for _, address := range []string{"127.0.0.1", "::1", "10.0.0.5", "10.1.0.5", "10.9.9.9", "203.0.113.7", "fd00:1::5"} {
			for _, port := range []uint16{25, 3000, 4000, 5432, 8443, 9999} {
				probes = append(probes, netip.AddrPortFrom(netip.MustParseAddr(address), port))
			}
		}

		n := newNetKernel(t)
		n.mustRequest(closedSpec(phpSite(t, "other.test"), nil, nil)) // so that there always are rules, and a.test is 20001
		there := settings(random.IntN(4) > 0)
		n.mustRequest(there)
		n.mustEnsure()
		reaches := func() map[string]bool {
			reached := map[string]bool{}
			for _, to := range probes {
				for _, here := range []bool{true, false} { // an address of a private network can be one of this server
					if to.Addr().IsLoopback() == here || to.Addr().IsPrivate() {
						reached[fmt.Sprint(to, " here: ", here)] = n.opens(20001, to, here)
					}
				}
			}
			return reached
		}
		before := reaches()
		for turn := range 3 { // one form after the other, while it is off
			asked := settings(false)
			if _, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: asked, Existing: true, NoWiderNetwork: true}, quiet); err != nil {
				t.Fatalf("%d: %v", turn, err)
			}
			n.mustEnsure()
			after := reaches()
			for _, what := range slices.Sorted(maps.Keys(after)) {
				if after[what] && !before[what] {
					t.Fatalf("%d: %s is open now.\nit was %+v %v\nasked for %+v %v", turn, what, there.Network, there.Proxy, asked.Network, asked.Proxy)
				}
			}
			before = after
			record, err := n.loadSpec(specPath(asked.Domain))
			if err != nil {
				t.Fatal(err)
			}
			if record.Kind != asked.Kind || (record.Proxy == nil) != (asked.Proxy == nil) || record.Enabled {
				t.Errorf("%d: the rest did not come: %+v", turn, record)
			}
			// With the question that enabling has, all of it opens.
			if turn == 2 {
				asked.Enabled = true
				n.mustRequest(asked)
				if record, err = n.loadSpec(specPath(asked.Domain)); err != nil || record.Fingerprint() != asked.Fingerprint() {
					t.Errorf("enabled: %+v, %v", record, err)
				}
			}
		}
	})
}

// The application behind a site is one more thing that a closed site reaches, and the job says that it does not now.
func TestATurnedOffSiteDoesNotReachANewApplication(t *testing.T) {
	for name, tt := range map[string]struct {
		there, asked api.SiteSpec
		opens        bool
		says         string
	}{
		"another port":        {there: proxySite(t, "a.test", "http://127.0.0.1:4000"), asked: proxySite(t, "a.test", "http://127.0.0.1:3000"), says: "the application at http://127.0.0.1:3000"},
		"was a static site":   {there: staticSite(t, "a.test"), asked: proxySite(t, "a.test", "http://127.0.0.1:3000"), says: "the application at http://127.0.0.1:3000"},
		"the same":            {there: proxySite(t, "a.test", "http://127.0.0.1:3000"), asked: proxySite(t, "a.test", "http://127.0.0.1:3000"), opens: true},
		"the same, by a name": {there: proxySite(t, "a.test", "http://localhost:3000"), asked: proxySite(t, "a.test", "http://127.0.0.1:3000"), opens: true},
		"a name that is ours": {there: proxySite(t, "a.test", "http://127.0.0.1:3000"), asked: proxySite(t, "a.test", "http://localhost:3000"), says: "the application at http://localhost:3000"},
	} {
		n := newNetKernel(t)
		n.mustRequest(closedSpec(tt.there, nil, nil))
		off := closedSpec(tt.asked, nil, nil)
		off.Enabled = false
		var said []string
		if _, err := n.applyRequested(t.Context(), api.SiteApply{SiteSpec: off, Existing: true, NoWiderNetwork: true}, func(m string) { said = append(said, m) }); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		n.mustEnsure()
		if got := n.opens(20000, netip.MustParseAddrPort("127.0.0.1:3000"), true); got != tt.opens {
			t.Errorf("%s: it reaches the application: %t", name, got)
		}
		if all := strings.Join(said, "|"); strings.Contains(all, "Not opened in the network: "+tt.says+". ") != (tt.says != "") || tt.says == "" && strings.Contains(all, "Not opened") {
			t.Errorf("%s: it says %s", name, all)
		}
		record, err := n.loadSpec(specPath(off.Domain))
		if err != nil {
			t.Fatal(err)
		}
		if same := record.Fingerprint() == off.Fingerprint(); same != tt.opens {
			t.Errorf("%s: the panel sees no difference: %t", name, same)
		}
		if state := n.status(off); len(state.Drift) > 0 || state.Attention != "" {
			t.Errorf("%s: %+v", name, state)
		}
	}
}
