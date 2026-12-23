package store

import (
	"testing"
	"time"
)

func TestAudit(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	want := AuditEntry{At: testTime, Actor: "admin", Action: "site.create", Target: "a.example", Addr: "192.0.2.1", Result: "ok"}
	if err := s.AppendAudit(ctx, want); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if err := s.AppendAudit(ctx, AuditEntry{At: testTime.Add(time.Duration(i) * time.Second), Actor: "root", Action: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.ListAudit(ctx, 0, 3)
	if err != nil || len(page) != 3 || page[0].ID != 5 || page[2].ID != 3 {
		t.Fatalf("first page %+v, %v", page, err)
	}
	page, err = s.ListAudit(ctx, page[2].ID, 3)
	if err != nil || len(page) != 2 {
		t.Fatalf("second page %+v, %v", page, err)
	}
	want.ID = 1
	if page[1] != want {
		t.Errorf("got %+v, want %+v", page[1], want)
	}
}
