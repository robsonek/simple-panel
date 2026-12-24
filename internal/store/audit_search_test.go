package store

import (
	"slices"
	"testing"
)

func TestSearchAudit(t *testing.T) {
	s := openTemp(t)
	for _, e := range []AuditEntry{
		{Actor: "admin", Action: "login", Target: "admin", Addr: "192.0.2.1", Result: "ok"},
		{Actor: "root", Action: "ssh.confirm", Target: "ola_nowak"},
		{Actor: "admin", Action: "x", Target: "100% done", Addr: "192.0.2.1", Result: "ok"},
	} {
		e.At = testTime
		if err := s.AppendAudit(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	for text, want := range map[string][]int64{
		"":                      {3, 2, 1},
		" ADMIN  ok ":           {3, 1},
		"admin login":           {1},
		"100%":                  {3},
		"1_0":                   nil, // no wildcard
		"ola_":                  {2},
		`\`:                     nil,
		"' OR 1=1 --":           nil,
		"admin login 192.0.2.1": {1},
	} {
		entries, err := s.SearchAudit(t.Context(), text, 0, 10)
		var got []int64
		for _, e := range entries {
			got = append(got, e.ID)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %v, %v, want %v", text, got, err, want)
		}
	}
	if entries, err := s.SearchAudit(t.Context(), "admin", 3, 10); err != nil || len(entries) != 1 || entries[0].ID != 1 {
		t.Errorf("before the third: %+v, %v", entries, err)
	}
}

func TestKnownJobs(t *testing.T) {
	s := openTemp(t)
	id := createJob(t, s, "op")
	known, err := s.KnownJobs(t.Context(), []int64{id, id + 1, 0})
	if err != nil || len(known) != 1 || !known[id] {
		t.Errorf("%v, %v", known, err)
	}
	if known, err := s.KnownJobs(t.Context(), nil); err != nil || len(known) != 0 {
		t.Errorf("none: %v, %v", known, err)
	}
}
