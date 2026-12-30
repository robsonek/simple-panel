package api

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
)

func TestWhatANetworkCanBe(t *testing.T) {
	for network, want := range map[string]string{
		"10.0.0.5/32": "", "10.0.0.0/8": "", "172.31.0.0/16": "", "192.168.1.0/24": "", "100.100.100.201/32": "", "100.100.100.0/24": "", "fd00:1::/64": "", "fec0::/16": "", "fc00::/7": "",
		"10.0.0.5/24":            "not a network",
		"0.0.0.0/0":              "every address",
		"8.0.0.0/6":              "not within a private network", // with all of 10.0.0.0/8
		"172.0.0.0/11":           "not within a private network",
		"203.0.113.7/32":         "not within a private network",
		"2001:db8::/32":          "not within a private network",
		"224.0.0.1/32":           "not within a private network",
		"255.255.255.255/32":     "not within a private network",
		"ff02::1/128":            "not within a private network",
		"64:ff9b::a00:0/104":     "not within a private network",
		"2002:a00::/24":          "not within a private network",
		"127.0.0.1/32":           "this server itself",
		"127.0.0.0/8":            "this server itself",
		"::1/128":                "this server itself",
		"0.0.0.0/8":              "this server itself",
		"169.254.169.254/32":     "secrets",
		"fe80::/10":              "secrets",
		"fd00:ec2::254/128":      "secrets",
		"100.100.100.200/32":     "secrets",
		"168.63.129.16/32":       "only reaches the name server",
		"168.63.129.0/24":        "not within a private network",
		"fd20:ce::254/128":       "secrets",
		"fd00:c1::a9fe:a9fe/128": "secrets",
		"fd00:42::42/128":        "secrets",
		"fd00:a9fe:a9fe::1/128":  "secrets",
		"::ffff:10.0.0.5/128":    "not a network",
		"::ffff:169.254.1.1/128": "not a network",
	} {
		err := NetworkAccess{Network: netip.MustParsePrefix(network)}.Check()
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", network, err, want)
		}
	}
	if err := (NetworkAccess{}).Check(); err == nil {
		t.Error("no network at all is one")
	}
}

func TestTheNetworkOfASite(t *testing.T) {
	port := func(n string) ident.Port {
		p, err := ident.ParsePort(n)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	var many NetworkSpec
	for i := range MaxNetworkExceptions + 1 {
		many.Networks = append(many.Networks, NetworkAccess{Network: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}), 32)})
	}
	five, database := NetworkAccess{Network: netip.MustParsePrefix("10.0.0.5/32")}, port("5432")
	six := NetworkAccess{Network: netip.MustParsePrefix("10.0.0.0/24"), Port: &database}
	same := port("5432")
	for want, spec := range map[string]NetworkSpec{
		"":                                     {Ports: []ident.Port{port("25")}, Networks: []NetworkAccess{five, six}},
		"at most 20":                           many,
		"port 25 of this se":                   {Ports: []ident.Port{port("25"), port("25")}},
		"10.0.0.0/24 port 5432 is given twice": {Networks: []NetworkAccess{six, {Network: six.Network, Port: &same}}},
	} {
		if err := spec.Check(); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	spec := NetworkSpec{Ports: []ident.Port{port("25")}, Networks: []NetworkAccess{five, six}}
	if got := strings.Join(spec.Texts(), "; "); got != "port 25 of this server; 10.0.0.5; 10.0.0.0/24 port 5432" {
		t.Error(got)
	}
	data, err := json.Marshal(spec)
	if err != nil || string(data) != `{"Ports":["25"],"Networks":[{"Network":"10.0.0.5/32"},{"Network":"10.0.0.0/24","Port":"5432"}]}` {
		t.Errorf("%s, %v", data, err)
	}
	// A port that is missing in a list is no exception for every port.
	for _, wrong := range []string{`{"Networks":[{"Network":"10.0.0.0/24","Port":""}]}`, `{"Networks":[{"Network":"10.0.0.0/24","Port":"0"}]}`, `{"Ports":["70000"]}`} {
		if err := json.Unmarshal([]byte(wrong), new(NetworkSpec)); err == nil {
			t.Errorf("%s was accepted", wrong)
		}
	}
}

// Whoever builds a page works with this example.
func TestTheExampleOfASiteNetworkIsRight(t *testing.T) {
	want, err := os.ReadFile("testdata/site-network.json")
	if err != nil {
		t.Fatal(err)
	}
	var answer SiteNetwork
	strict := json.NewDecoder(bytes.NewReader(want))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&answer); err != nil {
		t.Fatal(err)
	}
	if got, err := json.MarshalIndent(answer, "", "  "); err != nil || string(got) != strings.TrimSpace(string(want)) {
		t.Errorf("the example is written as (%v)\n%s", err, got)
	}
}

func TestANetworkWithinAnotherOne(t *testing.T) {
	with := func(ports, networks string) NetworkSpec {
		var s NetworkSpec
		for text := range strings.FieldsSeq(ports) {
			port, err := ident.ParsePort(text)
			if err != nil {
				t.Fatal(err)
			}
			s.Ports = append(s.Ports, port)
		}
		for text := range strings.FieldsSeq(networks) {
			network, number, found := strings.Cut(text, "+")
			access := NetworkAccess{Network: netip.MustParsePrefix(network)}
			if found {
				port, err := ident.ParsePort(number)
				if err != nil {
					t.Fatal(err)
				}
				access.Port = &port
			}
			s.Networks = append(s.Networks, access)
		}
		return s
	}
	for name, tt := range map[string]struct {
		asked, limit, want NetworkSpec
		wider              string
	}{
		"nothing":                   {},
		"there was nothing":         {asked: with("25", "10.0.0.0/8"), wider: "port 25 of this server, 10.0.0.0/8"},
		"a port more":               {with("25 3000", ""), with("25", ""), with("25", ""), "port 3000 of this server"},
		"a port less":               {with("", ""), with("25", ""), with("", ""), ""},
		"another port":              {with("3000", ""), with("25", ""), with("", ""), "port 3000 of this server"},
		"a network more":            {with("", "10.0.0.0/8 192.168.1.7/32"), with("", "192.168.1.7/32"), with("", "192.168.1.7/32"), "10.0.0.0/8"},
		"a part of a network":       {with("", "10.0.0.5/32+5432"), with("", "10.0.0.0/8"), with("", "10.0.0.5/32+5432"), ""},
		"a larger network":          {with("", "10.0.0.0/8"), with("", "10.0.0.0/16"), with("", ""), "10.0.0.0/8"},
		"every port, was one":       {with("", "10.0.0.5/32"), with("", "10.0.0.5/32+5432"), with("", ""), "10.0.0.5"},
		"another port of a network": {with("", "10.0.0.5/32+80"), with("", "10.0.0.5/32+5432"), with("", ""), "10.0.0.5 port 80"},
	} {
		got, wider := tt.asked.Within(tt.limit)
		if !slices.Equal(got.Texts(), tt.want.Texts()) || strings.Join(wider, ", ") != tt.wider {
			t.Errorf("%s: %+v without %q", name, got, wider)
		}
	}
}
