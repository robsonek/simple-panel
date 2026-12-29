package reach

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
	"github.com/robsonek/simple-panel/internal/ident"
)

func rule(t *testing.T, port, from string) api.FirewallRule {
	t.Helper()
	number, err := ident.ParsePort(port)
	if err != nil {
		t.Fatal(err)
	}
	r := api.FirewallRule{Port: number, Proto: "tcp"}
	if from != "" {
		network := netip.MustParsePrefix(from)
		r.From = &network
	}
	return r
}

// state is a firewall with these rules, as ufw prints them.
func state(t *testing.T, incoming string, rules ...string) api.FirewallStatus {
	t.Helper()
	text := ""
	for _, r := range rules {
		text += "ufw " + r + "\n"
	}
	return api.FirewallStatus{Installed: true, Active: true, Incoming: incoming, IPv6: true, Rules: firewalltest.Parse(t, text, nil).Entries()}
}

func TestWhoGetsIn(t *testing.T) {
	const inOut, all = "in or out", "all: "
	off := func(s *api.FirewallStatus) { s.Active = false }
	for name, tt := range map[string]struct {
		incoming string
		rules    []string
		change   func(*api.FirewallStatus)
		want     string // for 3000/tcp, by the first address of each range
	}{
		"nothing":               {"deny", nil, nil, all + "out"},
		"reject":                {"reject", nil, nil, all + "out"},
		"no policy":             {"allow", nil, nil, all + "in"},
		"a policy of its own":   {"", nil, nil, all + inOut},
		"off":                   {"deny", []string{"deny 3000"}, off, all + "in"},
		"no firewall":           {"deny", nil, func(s *api.FirewallStatus) { s.Installed = false }, all + "in"},
		"without IPv6":          {"deny", []string{"allow 3000/tcp"}, func(s *api.FirewallStatus) { s.IPv6 = false }, "0.0.0.0 in, :: out"},
		"without IPv6, off":     {"deny", nil, func(s *api.FirewallStatus) { s.IPv6 = false; off(s) }, all + "in"},
		"everybody":             {"deny", []string{"allow 3000/tcp"}, nil, all + "in"},
		"not too often":         {"deny", []string{"limit 3000/tcp"}, nil, all + "limited"},
		"other ports":           {"deny", []string{"allow 3001/tcp", "allow 3000/udp", "allow 1:2999/tcp", "allow out 3000"}, nil, all + "out"},
		"a range":               {"deny", []string{"allow 2990:3010/tcp"}, nil, all + "in"},
		"the first one counts":  {"deny", []string{"deny 3000", "allow 3000/tcp"}, nil, all + "out"},
		"and no other":          {"deny", []string{"allow 3000/tcp", "deny 3000"}, nil, all + "in"},
		"an address":            {"deny", []string{"allow from 192.0.2.7 to any port 3000 proto tcp"}, nil, "0.0.0.0 out, 192.0.2.7 in, 192.0.2.8 out, :: out"},
		"all but an address":    {"allow", []string{"deny from 192.0.2.7"}, nil, "0.0.0.0 in, 192.0.2.7 out, 192.0.2.8 in, :: in"},
		"a network in another":  {"deny", []string{"deny from 192.0.2.0/25", "allow from 192.0.2.0/24"}, nil, "0.0.0.0 out, 192.0.2.0 out, 192.0.2.128 in, 192.0.3.0 out, :: out"},
		"the last addresses":    {"deny", []string{"allow from 255.255.255.0/24", "allow from ff00::/8"}, nil, "0.0.0.0 out, 255.255.255.0 in, :: out, ff00:: in"},
		"an interface":          {"deny", []string{"allow in on wg0"}, nil, all + inOut},
		"an interface, then no": {"deny", []string{"deny in on wg0", "allow 3000/tcp"}, nil, all + inOut},
		"a place not known": {"deny", []string{"allow 3000/tcp", "deny 3000"}, func(s *api.FirewallStatus) {
			s.Rules[1].IPv4, s.Rules[1].IPv6 = 0, 0
		}, all + inOut},
		"one half": {"deny", []string{"allow 3000/tcp"}, func(s *api.FirewallStatus) { s.Rules[0].IPv6 = 0 }, "0.0.0.0 in, :: out"},
	} {
		s := state(t, tt.incoming, tt.rules...)
		if tt.change != nil {
			tt.change(&s)
		}
		words := map[Outcome]string{In: "in", Limited: "limited", Out: "out", In | Out: inOut}
		var got, kinds []string
		for _, span := range Compare(s, s, rule(t, "3000", "")) {
			got = append(got, span.First.String()+" "+words[span.After])
			kinds = append(kinds, words[span.After])
			if span.Before != span.After || span.Loses() || span.Gains() {
				t.Errorf("%s: a change from nothing: %+v", name, span)
			}
		}
		if want := tt.want; strings.Join(got, ", ") != want && (!strings.HasPrefix(want, all) || len(slices.Compact(kinds)) != 1 || all+kinds[0] != want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestWhoGetsInAfterAChange(t *testing.T) {
	mine, some := rule(t, "3000", ""), rule(t, "3000", "192.0.2.7/32")
	own := func(s api.FirewallStatus) api.FirewallStatus {
		for i := range s.Rules {
			s.Rules[i].Own = s.Rules[i].Is(mine)
		}
		return s
	}
	for name, tt := range map[string]struct {
		before api.FirewallStatus
		loses  string // the first addresses of those who may get in now and not afterwards, once the rule for everybody is gone
	}{
		"nothing else":              {own(state(t, "deny", "allow 3000/tcp")), "0.0.0.0 ::"},
		"another for an address":    {own(state(t, "deny", "allow 3000/tcp", "allow from 192.0.2.7 to any port 3000 proto tcp")), "0.0.0.0 192.0.2.8 ::"},
		"another for the interface": {own(state(t, "deny", "allow 3000/tcp", "allow in on wg0")), "0.0.0.0 ::"},
		"the same behind it":        {own(state(t, "deny", "allow 3000/tcp", "allow 2990:3010/tcp")), ""},
		"the same but limited":      {own(state(t, "deny", "allow 3000/tcp", "limit 2990:3010/tcp")), ""},
		"closed for some first":     {own(state(t, "deny", "deny from 192.0.2.0/24", "allow 3000/tcp")), "0.0.0.0 192.0.3.0 ::"},
		"closed for all first":      {own(state(t, "deny", "deny 3000", "allow 3000/tcp")), ""},
		"perhaps closed first":      {own(state(t, "deny", "deny in on eth0", "allow 3000/tcp")), "0.0.0.0 ::"},
		"no policy":                 {own(state(t, "allow", "allow 3000/tcp")), ""},
		"policy not known":          {own(state(t, "", "allow 3000/tcp")), "0.0.0.0 ::"},
	} {
		after, change := After(tt.before, nil, []api.FirewallRule{mine})
		var loses []string
		for _, span := range Compare(tt.before, after, mine) {
			if span.Loses() {
				loses = append(loses, span.First.String())
			}
			if span.Gains() {
				t.Errorf("%s: somebody gets in: %+v", name, span)
			}
		}
		if strings.Join(loses, " ") != tt.loses || len(change.Removed) != 1 {
			t.Errorf("%s: %q lose it, want %q; %+v", name, loses, tt.loses, change)
		}
		if again, change := After(after, []api.FirewallRule{mine, some}, nil); len(change.Added) == 0 && len(change.Refused) == 0 || len(again.Rules) < len(after.Rules) {
			t.Errorf("%s: adding it again: %+v", name, change)
		}
	}
	// What was limited is not any more, which is no loss.
	before := own(state(t, "deny", "limit 3000/tcp"))
	after, change := After(before, []api.FirewallRule{mine}, nil)
	if got := fmt.Sprint(len(change.Added), len(change.Unlimited)); got != "1 1" {
		t.Errorf("limited: %+v", change)
	}
	for _, span := range Compare(before, after, mine) {
		if span.Loses() || span.After != In || span.Before != Limited || !span.GetsIn() || span.StaysOut() {
			t.Errorf("limited: %+v", span)
		}
	}
	if before.Rules[0].Action != "limit" {
		t.Error("After has changed the state that it was given")
	}
}
