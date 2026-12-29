package store

import (
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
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
	removes := func() string {
		_, after, _ := strings.Cut(string(list().Apply.Payload), `"Remove":`)
		return after
	}
	if got := removes(); !strings.HasPrefix(got, `[{"Port":"`+app.Port.String()) {
		t.Errorf("the job of a deletion deletes %s", got)
	}
	if _, err := s.StartJob(t.Context(), id, testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(t.Context(), id, JobSucceeded, "", testTime); err != nil {
		t.Fatal(err)
	}
	if id, err = s.ApplyFirewall(t.Context(), id, nil, nil, "x", 0, testTime); err != nil || removes() != `[],"Kept":null}` {
		t.Errorf("applying the rules again deletes %s, %v", removes(), err)
	}
	if id, err = s.ApplyFirewall(t.Context(), id, nil, nil, "x", 0, testTime); err != nil || len(applied(id)) != 1 || list().Version() != id {
		t.Errorf("%v %+v", err, list())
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

// Somebody has decided to close a port, and the job has failed. Whatever comes next does it.
func TestAPortThatWasNotClosedIsNotForgotten(t *testing.T) {
	s := openTemp(t)
	app, db, mail := firewallRule(t, "3000", "tcp", "", ""), firewallRule(t, "5432", "tcp", "192.0.2.0/24", "DB"), firewallRule(t, "2525", "tcp", "", "")
	end := func(id int64, status JobStatus) {
		t.Helper()
		if _, err := s.StartJob(t.Context(), id, testTime); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishJob(t.Context(), id, status, "", testTime); err != nil {
			t.Fatal(err)
		}
	}
	removes := func(id int64, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		job, _, err := s.JobWithLog(t.Context(), id)
		var req api.FirewallApply
		if err := errors.Join(err, json.Unmarshal(job.Payload, &req)); err != nil || req.Remove == nil {
			t.Fatalf("%v: %s", err, job.Payload)
		}
		var ports []string
		for _, rule := range req.Remove {
			ports = append(ports, rule.Port.String())
		}
		return strings.Join(ports, " ")
	}
	id := int64(0)
	for _, rule := range []api.FirewallRule{app, db} {
		var err error
		if id, err = s.AddFirewallRule(t.Context(), id, rule, nil, "x", 0, testTime); err != nil {
			t.Fatal(err)
		}
		end(id, JobSucceeded)
	}
	list, err := s.Firewall(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next := func(what, want string, status JobStatus, change func(version int64) (int64, error)) {
		t.Helper()
		var err error
		id, err = change(id)
		if got := removes(id, err); got != want {
			t.Errorf("%s removes %q, want %q", what, got, want)
		}
		end(id, status)
	}
	next("the deletion", "3000", JobFailed, func(v int64) (int64, error) {
		return s.DeleteFirewallRule(t.Context(), v, list.Rules[0].ID, nil, "x", 0, testTime)
	})
	next("applying again", "3000", JobInterrupted, func(v int64) (int64, error) { return s.ApplyFirewall(t.Context(), v, nil, nil, "x", 0, testTime) })
	next("another port", "3000", JobFailed, func(v int64) (int64, error) { return s.AddFirewallRule(t.Context(), v, mail, nil, "x", 0, testTime) })
	next("the same by name", "3000", JobFailed, func(v int64) (int64, error) {
		return s.ApplyFirewall(t.Context(), v, []api.FirewallRule{app}, nil, "x", 0, testTime)
	})
	next("the second deletion", "5432 3000", JobFailed, func(v int64) (int64, error) {
		return s.DeleteFirewallRule(t.Context(), v, list.Rules[1].ID, nil, "x", 0, testTime)
	})
	next("opening the port again", "5432", JobSucceeded, func(v int64) (int64, error) { return s.AddFirewallRule(t.Context(), v, app, nil, "x", 0, testTime) })
	next("after it has worked", "", JobSucceeded, func(v int64) (int64, error) { return s.ApplyFirewall(t.Context(), v, nil, nil, "x", 0, testTime) })
}
