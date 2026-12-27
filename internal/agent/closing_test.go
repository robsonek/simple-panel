package agent

import (
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func ports(t *testing.T, texts ...string) (ports []ident.Port) {
	t.Helper()
	for _, text := range texts {
		port, err := ident.ParsePort(text)
		if err != nil {
			t.Fatal(err)
		}
		ports = append(ports, port)
	}
	return ports
}

// networks reads exceptions such as "10.0.0.0/8" and "10.0.0.5 5432".
func networks(t *testing.T, texts ...string) (networks []api.NetworkAccess) {
	t.Helper()
	for _, text := range texts {
		network, port, found := strings.Cut(text, " ")
		prefix, err := ident.ParseNetwork(network)
		if err != nil {
			t.Fatal(err)
		}
		access := api.NetworkAccess{Network: prefix}
		if found {
			access.Port = &ports(t, port)[0]
		}
		networks = append(networks, access)
	}
	return networks
}

func closedSpec(spec api.SiteSpec, ports []ident.Port, networks []api.NetworkAccess) api.SiteSpec {
	spec.Network = api.NetworkSpec{Closed: true, Ports: ports, Networks: networks}
	return spec
}

// What an exception covers that another one has as well is left out: nft refuses the whole file otherwise.
func TestTheExceptionsOfSites(t *testing.T) {
	n := newNetKernel(t)
	a := closedSpec(phpSite(t, "a.test"), ports(t, "3000", "25"), networks(t,
		"10.0.0.0/8 5432", "10.0.0.5 5432", "10.0.0.5 6379", "192.168.1.0/24", "192.168.1.7", "192.168.1.7 22", "192.168.0.0/16 22", "fd00:1::/64", "fd00:1::5 80", "fd00:2::1 5432", "100.64.0.9"))
	b := closedSpec(proxySite(t, "b.test", "http://localhost:3100"), nil, nil)
	c := closedSpec(proxySite(t, "c.test", "http://10.0.0.9:8080"), nil, networks(t, "10.0.0.9 8080"))
	d := closedSpec(proxySite(t, "d.test", "http://app.example.com:8080"), nil, nil)
	e := closedSpec(proxySite(t, "e.test", "http://[fd00:3::1]:8080"), nil, nil)
	f := proxySite(t, "f.test", "http://127.0.0.1:3200") // open
	for _, spec := range []api.SiteSpec{a, b, c, d, e, f} {
		open := spec
		open.Network = api.NetworkSpec{}
		n.apply(open)
		// No operation closes a site yet.
		record, err := specFile(spec)
		if err != nil {
			t.Fatal(err)
		}
		n.write(record.path, string(record.data))
	}
	n.mustEnsure()
	golden(t, "network-exceptions.nft", []byte(n.read(networkRules)))
}

func TestWhereAProxySiteReachesItsTarget(t *testing.T) {
	for target, want := range map[string]string{
		"http://localhost:3000":              "127.0.0.1 ::1",
		"http://127.0.0.1:3000":              "127.0.0.1",
		"http://[::1]:3000":                  "::1",
		"http://0.0.0.0:3000":                "127.0.0.1 ::1",
		"http://[::]:3000":                   "127.0.0.1 ::1",
		"http://[::ffff:10.0.0.5]:3000":      "10.0.0.5",
		"https://10.0.0.5:3000":              "10.0.0.5",
		"http://app.example.com:3000":        "",
		"http://[64:ff9b::a9fe:a9fe]:3000":   "", // the secrets of a cloud, by NAT64
		"http://[2002:a9fe:a9fe::1]:3000":    "",
		"http://100.100.100.200:80":          "", // the secrets of clouds, from before they were refused
		"http://[::ffff:100.100.100.200]:80": "",
		"http://[fd20:ce::254]:80":           "",
		"http://[2001:db8::1]:3000":          "2001:db8::1",
		"http://203.0.113.7:3000":            "203.0.113.7",
		"http://[64:ff9b::203.0.113.7]:300":  "64:ff9b::cb00:7107",
	} {
		addresses, port, err := reachableTarget(proxySite(t, "a.test", target))
		var got []string
		for _, address := range addresses {
			got = append(got, address.String())
		}
		if err != nil || strings.Join(got, " ") != want || want != "" && port.String() == "" {
			t.Errorf("%s: %q, port %s, %v", target, got, port, err)
		}
	}
}
