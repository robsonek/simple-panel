package store

import (
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func firewallRule(t *testing.T, port, proto, from, note string) api.FirewallRule {
	t.Helper()
	p, err := ident.ParsePort(port)
	if err != nil {
		t.Fatal(err)
	}
	r := api.FirewallRule{Port: p, Proto: proto, Note: note}
	if from != "" {
		network := netip.MustParsePrefix(from)
		r.From = &network
	}
	return r
}

func TestFirewallRulesAreStoredWithTheJobThatAppliesThem(t *testing.T) {
	s := openTemp(t)
	list := func() FirewallPorts {
		t.Helper()
		list, err := s.Firewall(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	applied := func(id int64) []api.FirewallRule {
		t.Helper()
		job, _, err := s.JobWithLog(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		var req api.FirewallApply
		if err := json.Unmarshal(job.Payload, &req); err != nil || job.Op != api.OpFirewallApply || job.Title != "x" {
			t.Fatalf("%+v %v", job, err)
		}
		return req.Rules
	}
	if got := list(); len(got.Ports) > 0 || got.Version() != 0 || got.Apply != nil {
		t.Errorf("%+v", got)
	}
	app, db, office := firewallRule(t, "3000", "tcp", "", "App"), firewallRule(t, "3306", "tcp", "2001:db8::/32", "DB"), firewallRule(t, "3306", "tcp", "192.0.2.0/24", "DB")
	change := func(version int64, port api.FirewallRule, rules ...api.FirewallRule) (int64, error) {
		to := FirewallPort{Port: port.Port, Proto: port.Proto, Note: port.Note}
		for _, rule := range rules {
			if rule.From != nil {
				to.From = append(to.From, *rule.From)
			}
		}
		if len(rules) == 0 {
			return s.ClosePort(t.Context(), version, to, nil, "x", 0, testTime)
		}
		return s.ChangePort(t.Context(), version, to, nil, "x", 0, testTime)
	}
	// A list that somebody could take for another one than it is never gets in.
	for _, from := range [][]string{{"192.0.2.0/25", "192.0.2.128/25"}, {"192.0.2.0/24", "192.0.2.7/32"}, {"192.0.2.7/32", "192.0.2.7/32"}, {"2001:db8::/32", "192.0.2.0/24"}, {"0.0.0.0/1", "128.0.0.0/1"}, {"0.0.0.0/0"}} {
		to := FirewallPort{Port: db.Port, Proto: "tcp"}
		for _, network := range from {
			to.From = append(to.From, netip.MustParsePrefix(network))
		}
		if _, err := s.ChangePort(t.Context(), 0, to, nil, "x", 0, testTime); err == nil || list().Version() != 0 {
			t.Errorf("%q: %v", from, err)
		}
	}
	id, err := change(0, db, office, db)
	if err != nil {
		t.Fatal(err)
	}
	if rules := applied(id); len(rules) != 2 || !rules[0].Same(office) || !rules[1].Same(db) || rules[1].Note != "DB" || list().Version() != id {
		t.Errorf("%+v", rules)
	}
	if _, err := change(0, app, app); !errors.Is(err, ErrFirewallChanged) {
		t.Errorf("an old version: %v", err)
	}
	if id, err = change(id, app, app); err != nil {
		t.Fatal(err)
	}
	// By port, whatever was there first.
	if got := list(); len(got.Ports) != 2 || !got.Rules()[0].Same(app) || !got.Rules()[1].Same(office) || len(applied(id)) != 3 {
		t.Errorf("%+v", got)
	}
	// Another protocol is another port.
	if id, err = change(id, firewallRule(t, "3306", "udp", "", "")); err != nil || len(applied(id)) != 3 {
		t.Errorf("%v %+v", err, list())
	}
	if id, err = change(id, db, office); err != nil || len(applied(id)) != 2 || !list().Rules()[1].Same(office) {
		t.Errorf("%v %+v", err, list())
	}
	if id, err = change(id, app); err != nil {
		t.Fatal(err)
	}
	if rules := applied(id); len(rules) != 1 || !rules[0].Same(office) {
		t.Errorf("%+v", rules)
	}
	if _, err := s.StartJob(t.Context(), id, testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(t.Context(), id, JobSucceeded, "", testTime); err != nil {
		t.Fatal(err)
	}
	for _, others := range [][]string{nil, {"ufw allow 8080/tcp"}} {
		var ssh *api.FirewallSSH
		if len(others) > 0 {
			ssh = &api.FirewallSSH{From: []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32")}}
		}
		if id, err = s.ApplyFirewall(t.Context(), id, ssh, others, "x", 0, testTime); err != nil || len(applied(id)) != 1 || list().Version() != id {
			t.Errorf("%v %+v", err, list())
		}
		var req api.FirewallApply
		if err := json.Unmarshal(list().Apply.Payload, &req); err != nil || req.Others == nil || !slices.Equal(req.Others, others) || !reflect.DeepEqual(req.SSH, ssh) {
			t.Errorf("the job has %+v, %v", req, err)
		}
	}
}

func TestAtMostAHundredFirewallRules(t *testing.T) {
	s := openTemp(t)
	version := int64(0)
	for i := range api.MaxFirewallRules + 1 {
		port, err := ident.ParsePort(string(rune('1'+i/100)) + string(rune('0'+i/10%10)) + string(rune('0'+i%10)))
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.ChangePort(t.Context(), version, FirewallPort{Port: port, Proto: "udp"}, nil, "x", 0, testTime)
		if i < api.MaxFirewallRules && err != nil || i == api.MaxFirewallRules && !errors.Is(err, ErrTooManyFirewallRules) {
			t.Fatalf("rule %d: %v", i+1, err)
		}
		version = id
	}
}
