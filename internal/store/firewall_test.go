package store

import (
	"encoding/json"
	"errors"
	"net/netip"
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
	list := func() FirewallRules {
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
	if got := list(); len(got.Rules) > 0 || got.Version() != 0 || got.Apply != nil {
		t.Errorf("%+v", got)
	}
	app, db := firewallRule(t, "3000", "tcp", "", "App"), firewallRule(t, "3306", "tcp", "2001:db8::/32", "")
	id, err := s.AddFirewallRule(t.Context(), 0, app, nil, "x", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if rules := applied(id); len(rules) != 1 || rules[0] != app || list().Version() != id {
		t.Errorf("%+v", rules)
	}
	if _, err := s.AddFirewallRule(t.Context(), 0, db, nil, "x", 0, testTime); !errors.Is(err, ErrFirewallChanged) {
		t.Errorf("an old version: %v", err)
	}
	if _, err := s.AddFirewallRule(t.Context(), id, firewallRule(t, "3000", "tcp", "", "Again"), nil, "x", 0, testTime); !errors.Is(err, ErrFirewallRuleExists) {
		t.Errorf("the same rule: %v", err)
	}
	if id, err = s.AddFirewallRule(t.Context(), id, db, nil, "x", 0, testTime); err != nil {
		t.Fatal(err)
	}
	got := list()
	if len(got.Rules) != 2 || !got.Rules[1].Same(db) || !got.Rules[1].AddedAt.Equal(testTime) || len(applied(id)) != 2 {
		t.Errorf("%+v", got)
	}
	if _, err := s.DeleteFirewallRule(t.Context(), id, 999, nil, "x", 0, testTime); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such rule: %v", err)
	}
	if id, err = s.DeleteFirewallRule(t.Context(), id, got.Rules[0].ID, nil, "x", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if rules := applied(id); len(rules) != 1 || !rules[0].Same(db) {
		t.Errorf("%+v", rules)
	}
	if _, err := s.StartJob(t.Context(), id, testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(t.Context(), id, JobSucceeded, "", testTime); err != nil {
		t.Fatal(err)
	}
	for _, others := range [][]string{nil, {"ufw allow 8080/tcp"}} {
		if id, err = s.ApplyFirewall(t.Context(), id, others, "x", 0, testTime); err != nil || len(applied(id)) != 1 || list().Version() != id {
			t.Errorf("%v %+v", err, list())
		}
		var req api.FirewallApply
		if err := json.Unmarshal(list().Apply.Payload, &req); err != nil || req.Others == nil || !slices.Equal(req.Others, others) {
			t.Errorf("the job names %#v, %v", req.Others, err)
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
		id, err := s.AddFirewallRule(t.Context(), version, api.FirewallRule{Port: port, Proto: "udp"}, nil, "x", 0, testTime)
		if i < api.MaxFirewallRules && err != nil || i == api.MaxFirewallRules && !errors.Is(err, ErrTooManyFirewallRules) {
			t.Fatalf("rule %d: %v", i+1, err)
		}
		version = id
	}
}
