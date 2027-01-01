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
	plan    operations.RetentionPlan
	grows   int // at this look
	looks   int
	changed bool
}

func (k *fakeKeeper) PlanRetention(context.Context, operations.RetentionChange) (operations.RetentionPlan, error) {
	if k.looks++; k.looks == k.grows {
		k.plan.Places[0].Gone++
	}
	return k.plan, nil
}

func (k *fakeKeeper) SetRetention(context.Context, operations.RetentionChange, rpc.Progress) error {
	k.changed = true
	return nil
}

// Backups go for good, so the command says how many and asks, whenever some go that were to be kept.
func TestRetentionAsks(t *testing.T) {
	keep := func(days, weeks, months int) api.BackupKeep {
		return api.BackupKeep{Days: days, Weeks: weeks, Months: months}
	}
	oldest := time.Date(2026, 1, 31, 2, 0, 0, 0, time.UTC)
	refused, away := errors.New("no"), errors.New("no route")
	for name, test := range map[string]struct {
		now, then api.BackupKeep
		place     operations.RetentionPlace
		sure      bool
		answer    error
		grows     int
		asked     int
		changed   bool
		said      string
	}{
		"fewer weeks":                 {now: keep(14, 8, 0), then: keep(14, 2, 0), place: operations.RetentionPlace{Gone: 6}, asked: 1, changed: true, said: "6 backups"},
		"fewer months, more weeks":    {now: keep(14, 0, 12), then: keep(14, 50, 2), place: operations.RetentionPlace{Gone: 9}, asked: 1, changed: true, said: "9 backups"},
		"fewer days":                  {now: keep(14, 0, 0), then: keep(7, 0, 0), place: operations.RetentionPlace{Gone: 7}, asked: 1, changed: true, said: "7 backups"},
		"refused":                     {now: keep(14, 8, 0), then: keep(14, 2, 0), place: operations.RetentionPlace{Gone: 6}, answer: refused, asked: 1, said: "6 backups"},
		"another server":              {now: keep(14, 0, 0), then: keep(14, 0, 0), place: operations.RetentionPlace{Asks: true, Gone: 380}, answer: refused, asked: 1, said: "380 backups"},
		"another server, more":        {now: keep(14, 0, 0), then: keep(90, 8, 12), place: operations.RetentionPlace{Asks: true, Gone: 300}, asked: 1, changed: true, said: "300 backups"},
		"a damaged file":              {then: keep(14, 8, 12), place: operations.RetentionPlace{Gone: 1}, asked: 1, changed: true, said: "1 backup"},
		"with --yes":                  {now: keep(14, 8, 0), then: keep(14, 2, 0), place: operations.RetentionPlace{Gone: 6}, sure: true, changed: true, said: "6 backups"},
		"more go after the answer":    {now: keep(14, 8, 0), then: keep(14, 2, 0), place: operations.RetentionPlace{Gone: 6}, grows: 2, asked: 2, changed: true, said: "7 backups"},
		"fewer, and no answer":        {now: keep(14, 8, 0), then: keep(14, 2, 0), place: operations.RetentionPlace{Err: away}, asked: 1, changed: true, said: "is not known: no route"},
		"fewer, and there is nothing": {now: keep(14, 8, 0), then: keep(14, 2, 0), changed: true},
		"more, and some go":           {now: keep(14, 0, 0), then: keep(14, 8, 0), place: operations.RetentionPlace{Gone: 3}, asked: 1, changed: true, said: "3 backups"},
		"more, and no answer":         {now: keep(14, 0, 0), then: keep(14, 8, 0), place: operations.RetentionPlace{Err: away}, asked: 1, changed: true, said: "is not known: no route"},
		"an answer with signs":        {now: keep(14, 8, 0), then: keep(14, 2, 0), place: operations.RetentionPlace{Err: errors.New("no\x1b[2J \u202eroute")}, asked: 1, changed: true, said: "is not known: no[2J route"},
		"append-only":                 {now: keep(14, 8, 0), then: keep(14, 0, 0), place: operations.RetentionPlace{KeepsAll: true}, changed: true},
	} {
		test.place.Name, test.place.GoneOldest = api.BackupLocal, oldest
		k := &fakeKeeper{plan: operations.RetentionPlan{Now: test.now, Then: test.then, Places: []operations.RetentionPlace{test.place}}, grows: test.grows}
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
		if test.asked > 0 && test.place.Gone > 0 && !strings.Contains(out.String(), "the oldest from 31 Jan 2026") {
			t.Errorf("%s: from when they are is missing:\n%s", name, out.String())
		}
	}
}
