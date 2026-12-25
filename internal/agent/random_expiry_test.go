package agent

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/randomtest"
)

// Whatever backups a site has, the newest and the newest complete one stay, as many days stay as
// promised, and a second look removes nothing more.
func TestRandomExpiry(t *testing.T) {
	const histories = 5_000 // for each seed
	randomtest.Each(t, 5, 1, func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 4))
		now := time.Date(2027, 3, 20, 2, 30, 0, 0, time.UTC)
		bad := 0
		fail := func(format string, args ...any) {
			if bad++; bad < 20 {
				t.Errorf(format, args...)
			}
		}
		for range histories {
			days := 3 + r.IntN(12)
			var snaps []snapshot
			for i := range 1 + r.IntN(40) {
				snap := snapshot{ID: fmt.Sprint(i), Host: "a.test", Time: now.Add(-time.Duration(r.IntN(60*24)) * time.Hour)}
				switch r.IntN(8) {
				case 0:
					snap.Lacking = true
				case 1:
					snap.Reason = api.BackupBeforeRestore
				case 2:
					if r.IntN(4) == 0 {
						snap.Reason = api.BackupBeforeDeletion
					}
				}
				snaps = append(snaps, snap)
			}
			here := r.IntN(2) == 0
			gone := map[string]bool{}
			for _, id := range expired(snaps, func(string) bool { return here }, now, days) {
				gone[id] = true
			}
			var newest, newestWhole snapshot
			all, left, wholeAll, wholeLeft := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
			for _, snap := range snaps {
				if !snap.Time.Before(newest.Time) {
					newest = snap
				}
				if !snap.Lacking && !snap.Time.Before(newestWhole.Time) {
					newestWhole = snap
				}
				day := snap.Time.Format(time.DateOnly)
				all[day] = true
				left[day] = left[day] || !gone[snap.ID]
				if !snap.Lacking {
					wholeAll[day] = true
					wholeLeft[day] = wholeLeft[day] || !gone[snap.ID]
				}
			}
			if newest.deleted() && !here && newest.Time.Before(now.AddDate(0, 0, -days)) {
				if len(gone) != len(snaps) {
					fail("a site that was deleted long ago keeps %d of %d", len(snaps)-len(gone), len(snaps))
				}
				continue
			}
			if gone[newest.ID] || newestWhole.ID != "" && gone[newestWhole.ID] {
				fail("the newest is gone: %v of %+v", gone, snaps)
			}
			count := func(m map[string]bool) (n int) {
				for _, v := range m {
					if v {
						n++
					}
				}
				return n
			}
			if count(left) < min(days, len(all)) || count(wholeLeft) < min(days, len(wholeAll)) {
				fail("%d of %d days are left, %d of %d whole ones, with %d days", count(left), len(all), count(wholeLeft), len(wholeAll), days)
			}
			var rest []snapshot
			for _, snap := range snaps {
				if !gone[snap.ID] {
					rest = append(rest, snap)
				}
			}
			if again := expired(rest, func(string) bool { return here }, now, days); len(again) > 0 {
				fail("a second run removes %v more", again)
			}
		}
		t.Logf("%d odd results", bad)
	})
}
