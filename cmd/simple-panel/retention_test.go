package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// fakeKeeper has one place, and one more backup goes at each look but the first ones.
type fakeKeeper struct {
	place   operations.RetentionPlace
	grows   int // at this look
	looks   int
	changed bool
}

func (k *fakeKeeper) PlanRetention(context.Context, operations.RetentionChange) ([]operations.RetentionPlace, error) {
	if k.looks++; k.looks == k.grows {
		k.place.Gone++
	}
	return []operations.RetentionPlace{k.place}, nil
}

func (k *fakeKeeper) SetRetention(context.Context, operations.RetentionChange, rpc.Progress) error {
	k.changed = true
	return nil
}

// Backups go for good, so the command asks whenever weekly or monthly ones may go, or those of another server.
func TestRetentionAsks(t *testing.T) {
	keep := func(days, weeks, months int) api.BackupKeep {
		return api.BackupKeep{Days: days, Weeks: weeks, Months: months}
	}
	oldest := time.Date(2026, 1, 31, 2, 0, 0, 0, time.UTC)
	refused := errors.New("no")
	for name, test := range map[string]struct {
		place   operations.RetentionPlace
		sure    bool
		answer  error
		grows   int
		asked   int
		changed bool
		said    string
	}{
		"fewer weeks":              {place: operations.RetentionPlace{Now: keep(14, 8, 0), Then: keep(14, 2, 0), Gone: 6}, asked: 1, changed: true, said: "6 backups"},
		"fewer months, more weeks": {place: operations.RetentionPlace{Now: keep(14, 0, 12), Then: keep(14, 50, 2), Gone: 9}, asked: 1, changed: true, said: "9 backups"},
		"refused":                  {place: operations.RetentionPlace{Now: keep(14, 8, 0), Then: keep(14, 2, 0), Gone: 6}, answer: refused, asked: 1, said: "6 backups"},
		"another server":           {place: operations.RetentionPlace{Now: keep(14, 0, 0), Then: keep(14, 0, 0), Asks: true, Gone: 380}, answer: refused, asked: 1, said: "380 backups"},
		"another server, more":     {place: operations.RetentionPlace{Now: keep(14, 0, 0), Then: keep(90, 8, 12), Asks: true, Gone: 300}, asked: 1, changed: true, said: "300 backups"},
		"a damaged file":           {place: operations.RetentionPlace{Then: keep(14, 8, 12), Gone: 1}, asked: 1, changed: true, said: "1 backup"},
		"with --yes":               {place: operations.RetentionPlace{Now: keep(14, 8, 0), Then: keep(14, 2, 0), Gone: 6}, sure: true, changed: true, said: "6 backups"},
		"more go after the answer": {place: operations.RetentionPlace{Now: keep(14, 8, 0), Then: keep(14, 2, 0), Gone: 6}, grows: 2, asked: 2, changed: true, said: "7 backups"},
		"fewer days":               {place: operations.RetentionPlace{Now: keep(14, 0, 0), Then: keep(7, 0, 0), Gone: 7}, changed: true, said: "7 backups"},
		"more weeks":               {place: operations.RetentionPlace{Now: keep(14, 0, 0), Then: keep(14, 8, 0)}, changed: true, said: "not known yet"},
		"append-only":              {place: operations.RetentionPlace{Now: keep(14, 8, 0), Then: keep(14, 0, 0), KeepsAll: true}, changed: true},
	} {
		test.place.Name, test.place.GoneOldest = api.BackupLocal, oldest
		k := &fakeKeeper{place: test.place, grows: test.grows}
		var out strings.Builder
		asked := 0
		confirm := func(string) error {
			asked++
			if k.changed {
				t.Errorf("%s: asked after the change", name)
			}
			return test.answer
		}
		err := changeRetention(t.Context(), k, operations.RetentionChange{}, test.sure, confirm, &out)
		if !errors.Is(err, test.answer) || asked != test.asked || k.changed != test.changed || !strings.Contains(out.String(), test.said) {
			t.Errorf("%s: error %v, asked %d times, changed %v:\n%s", name, err, asked, k.changed, out.String())
		}
		if test.place.Gone > 0 && !strings.Contains(out.String(), "the oldest from 31 Jan 2026") {
			t.Errorf("%s: from when they are is missing:\n%s", name, out.String())
		}
	}
}
