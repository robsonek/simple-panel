package agent

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/randomtest"
)

// history makes the backups of a site, none at the same time as another one. Most are of regular
// nights or hours, with gaps, and all are from before now.
func history(r *rand.Rand, host string, now time.Time) []snapshot {
	var snaps []snapshot
	kinds := []int{12, 12, 3}[r.IntN(3)] // the fewer, the more are not ordinary ones
	add := func(at time.Time) {
		if at.After(now) {
			return
		}
		n := len(snaps)
		// Two servers or a restore can make two within a minute, but not within a nanosecond.
		snap := snapshot{ID: fmt.Sprintf("%s-%d", host, n), Host: host, Time: at.Add(-time.Duration(n))}
		switch r.IntN(kinds) {
		case 0:
			snap.Lacking = true
		case 1:
			snap.Reason = api.BackupBeforeRestore
		case 2:
			if r.IntN(8) == 0 {
				snap.Reason = api.BackupBeforeDeletion
			}
		}
		snaps = append(snaps, snap)
	}
	for range 1 + r.IntN(4) { // each a time without a break
		step := []time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour, 24 * time.Hour, 9 * 24 * time.Hour, 40 * 24 * time.Hour}[r.IntN(6)]
		at := now.Add(-time.Duration(r.IntN(500*24)) * time.Hour)
		for range 1 + r.IntN(60) {
			add(at)
			at = at.Add(step + time.Duration(r.IntN(3600))*time.Second)
		}
	}
	return snaps
}

// forDays keeps nothing for weeks and months.
func forDays(days int) RetentionChange {
	return RetentionChange{Days: &days, Weeks: times(0), Months: times(0)}
}

func someKeeping(r *rand.Rand) keeping {
	keep := keeping{Days: minRetention + r.IntN(12)}
	if r.IntN(3) > 0 {
		keep.Weeks = r.IntN(12)
	}
	if r.IntN(3) > 0 {
		keep.Months = r.IntN(15)
	}
	return keep
}

// stays is the rule in other words than those of expired, for one backup of a single site: it asks
// about each one by itself, and counts nothing in advance.
func stays(snap snapshot, all []snapshot, here bool, now time.Time, keep keeping) bool {
	if snap.Time.After(now) {
		return true
	}
	all = slices.DeleteFunc(slices.Clone(all), func(s snapshot) bool { return s.Time.After(now) })
	last := slices.MaxFunc(all, func(a, b snapshot) int { return a.Time.Compare(b.Time) })
	if last.Reason == api.BackupBeforeDeletion && !here && now.AddDate(0, 0, -keep.Days).After(last.Time) {
		return false
	}
	groups := [][]snapshot{all}
	if !snap.Lacking {
		groups = append(groups, slices.DeleteFunc(slices.Clone(all), func(s snapshot) bool { return s.Lacking }))
	}
	for i, group := range groups {
		if i == len(groups)-1 { // that of those like it
			newest := slices.MaxFunc(group, func(a, b snapshot) int { return a.Time.Compare(b.Time) })
			if !snap.Time.Before(newest.Time.AddDate(0, 0, -keep.Days)) {
				return true
			}
		}
		for _, rule := range []struct {
			count int
			first func(time.Time) time.Time // moment of the period
		}{{keep.Days, midnight}, {keep.Weeks, monday}, {keep.Months, firstOfMonth}} {
			own := rule.first(snap.Time)
			chosen, later := true, map[time.Time]bool{}
			for _, other := range group {
				switch of := rule.first(other.Time); {
				case of.After(own):
					later[of] = true
				case of.Equal(own) && other.ID != snap.ID:
					saved, before := other.Reason == api.BackupBeforeRestore, snap.Reason == api.BackupBeforeRestore
					if saved == before && other.Time.After(snap.Time) || before && !saved {
						chosen = false
					}
				}
			}
			if chosen && len(later) < rule.count {
				return true
			}
		}
	}
	return false
}

func midnight(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

func monday(t time.Time) time.Time {
	day := midnight(t)
	for day.Weekday() != time.Monday {
		day = day.AddDate(0, 0, -1)
	}
	return day
}

func firstOfMonth(t time.Time) time.Time {
	day := midnight(t)
	return day.AddDate(0, 0, 1-day.Day())
}

func idsOf(snaps []snapshot) []string {
	ids := []string{}
	for _, snap := range snaps {
		ids = append(ids, snap.ID)
	}
	return ids
}

func without(snaps []snapshot, ids []string) []snapshot {
	return slices.DeleteFunc(slices.Clone(snaps), func(s snapshot) bool { return slices.Contains(ids, s.ID) })
}

// goingFirst and goingLast are the two calls in which forgetExpired deletes what has expired.
func goingFirst(snaps []snapshot, ids []string) []string {
	return idsOf(slices.DeleteFunc(slices.Clone(snaps), func(s snapshot) bool { return s.deleted() || !slices.Contains(ids, s.ID) }))
}

func goingLast(snaps []snapshot, ids []string) []string {
	return idsOf(slices.DeleteFunc(slices.Clone(snaps), func(s snapshot) bool { return !s.deleted() || !slices.Contains(ids, s.ID) }))
}

func someOf(r *rand.Rand, ids []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(string) bool { return r.IntN(2) == 0 })
}

// Whatever backups there are and whatever is to be kept, what goes is what the rule says. Then the
// same must come out however the list is sorted, after an expiry that was cut off, and once more.
func TestRandomExpiry(t *testing.T) {
	const histories = 150 // for each seed
	randomtest.Each(t, 5, 1, func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 4))
		for range histories {
			now := time.Date(2027, 1, 1, 2, 30, 0, 0, time.UTC).Add(time.Duration(r.IntN(400*24)) * time.Hour)
			keep, snaps := someKeeping(r), history(r, "a.test", now)
			if r.IntN(10) == 0 {
				snaps = append(snaps, snapshot{ID: "future", Host: "a.test", Time: now.AddDate(0, 0, 1+r.IntN(1000))})
			}
			here := r.IntN(2) == 0
			if r.IntN(4) == 0 { // somebody has deleted the site, maybe so long ago that all go
				here, now = false, now.Add(time.Second) // later than all others
				snaps = append(snaps, snapshot{ID: "deletion", Host: "a.test", Time: now, Reason: api.BackupBeforeDeletion})
				now = now.AddDate(0, 0, r.IntN(2*keep.Days))
			}
			present := func(string) bool { return here }
			got := expired(snaps, present, now, keep)
			want := idsOf(slices.DeleteFunc(slices.Clone(snaps), func(s snapshot) bool { return stays(s, snaps, here, now, keep) }))
			if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
				t.Fatalf("%+v at %v, here %v: expired %q, want %q of\n%+v", keep, now, here, got, want, snaps)
			}

			mixed := slices.Clone(snaps)
			r.Shuffle(len(mixed), func(i, j int) { mixed[i], mixed[j] = mixed[j], mixed[i] })
			if again := expired(mixed, present, now, keep); !slices.Equal(slices.Sorted(slices.Values(again)), slices.Sorted(slices.Values(got))) {
				t.Fatalf("%+v: in another order %q, before %q", keep, again, got)
			}

			// forgetExpired deletes those of deletions last, in a call of their own. If one of the two is cut
			// off, any of its backups can have gone.
			first, last := goingFirst(snaps, got), goingLast(snaps, got)
			var done []string
			if r.IntN(2) == 0 {
				done = someOf(r, first)
			} else {
				done = slices.Concat(first, someOf(r, last))
			}
			rest := slices.Concat(expired(without(snaps, done), present, now, keep), done)
			if !slices.Equal(slices.Sorted(slices.Values(rest)), slices.Sorted(slices.Values(got))) {
				t.Fatalf("%+v: cut off after %q of %q, and with the next one %q have gone", keep, done, got, rest)
			}

			// More days, weeks or months never delete anything that fewer would have kept.
			more := keep
			more.Days, more.Weeks, more.Months = keep.Days+r.IntN(5), keep.Weeks+r.IntN(3), keep.Months+r.IntN(3)
			for _, id := range expired(snaps, present, now, more) {
				if !slices.Contains(got, id) {
					t.Fatalf("%+v deletes %s, which %+v has kept", more, id, keep)
				}
			}
		}
	})
}

// All backups of a place are in one list. What goes of a site, or of the panel of one server, is what would
// go if it had the place alone: no other one takes its weeks and months.
func TestRandomExpiryOfSeveral(t *testing.T) {
	const histories = 150 // for each seed
	randomtest.Each(t, 5, 1, func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 8))
		present := func(host string) bool { return host != "b.test" }
		for range histories {
			now := time.Date(2027, 1, 1, 2, 30, 0, 0, time.UTC).Add(time.Duration(r.IntN(400*24)) * time.Hour)
			keep := someKeeping(r)
			var all []snapshot
			want := []string{}
			for _, of := range []struct{ host, server string }{{"a.test", ""}, {"b.test", ""}, {"c.test", ""}, {panelHost, ""}, {panelHost, "one"}, {panelHost, "two"}} {
				snaps := history(r, of.host, now)
				for i := range snaps {
					snaps[i].Server, snaps[i].ID = of.server, snaps[i].ID+of.server
				}
				want = append(want, expired(snaps, present, now, keep)...)
				all = append(all, snaps...)
			}
			r.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
			if got := expired(all, present, now, keep); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
				t.Fatalf("%+v: together %d of %d go, each alone %d", keep, len(got), len(all), len(want))
			}
		}
	})
}

// The next run only sees what the one before has left. Night after night, that must come to the same
// as one look at everything that there ever was, or a week or a month would be lost on the way.
func TestRandomNights(t *testing.T) {
	const histories = 40 // for each seed
	randomtest.Each(t, 5, 1, func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 5))
		present := func(string) bool { return true }
		for range histories {
			end := time.Date(2027, 1, 1, 2, 30, 0, 0, time.UTC).Add(time.Duration(r.IntN(400*24)) * time.Hour)
			keep, all := someKeeping(r), history(r, "a.test", end)
			slices.SortFunc(all, func(a, b snapshot) int { return a.Time.Compare(b.Time) })
			var left []snapshot
			for i, snap := range all {
				left = append(left, snap)
				if r.IntN(3) == 0 && i < len(all)-1 {
					continue // no expiry this time
				}
				before := left
				left = without(left, expired(left, present, snap.Time.Add(time.Minute), keep))
				lost := map[time.Time]bool{}
				for _, old := range before {
					lost[monday(old.Time)] = true
				}
				for _, old := range left {
					delete(lost, monday(old.Time))
				}
				weeks := map[time.Time]bool{}
				for _, old := range left {
					weeks[monday(old.Time)] = true
				}
				if len(lost) > 0 && len(weeks) < keep.Weeks {
					t.Fatalf("%+v: %d weeks went, and only %d are left", keep, len(lost), len(weeks))
				}
			}
			if want := without(all, expired(all, present, all[len(all)-1].Time.Add(time.Minute), keep)); !slices.Equal(idsOf(left), idsOf(want)) {
				t.Fatalf("%+v: night after night %q are left, at once %q", keep, idsOf(left), idsOf(want))
			}
		}
	})
}

// Without weeks and months, what goes is what has gone in all versions before there were any.
func TestExpiryWithDaysAloneIsAsBefore(t *testing.T) {
	const histories = 200 // for each seed
	randomtest.Each(t, 5, 1, func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 6))
		for range histories {
			now := time.Date(2027, 1, 1, 2, 30, 0, 0, time.UTC).Add(time.Duration(r.IntN(400*24)) * time.Hour)
			var snaps []snapshot
			for _, host := range []string{"a.test", "b.test", panelHost} {
				snaps = append(snaps, history(r, host, now)...)
			}
			for i := range snaps {
				if snaps[i].Host == panelHost {
					snaps[i].Server = []string{"", "one", "two"}[r.IntN(3)]
				}
			}
			present, days := func(host string) bool { return host != "b.test" }, minRetention+r.IntN(20)
			if got, want := expired(snaps, present, now, keeping{Days: days}), expiredByDays(snaps, present, now, days); !slices.Equal(got, want) {
				t.Fatalf("%d days: expired %q, before %q", days, got, want)
			}
		}
	})
}

// expiredByDays is the rule of the versions up to 0.4, with the same result as there. It is never to be changed.
func expiredByDays(snaps []snapshot, present func(host string) bool, now time.Time, days int) []string {
	type group struct {
		host, server string
		complete     bool
	}
	newest := map[group]snapshot{}
	daily := map[group]map[string]snapshot{}
	for _, snap := range snaps {
		if snap.Time.After(now) {
			continue
		}
		groups := []group{{snap.Host, snap.Server, false}}
		if !snap.Lacking {
			groups = append(groups, group{snap.Host, snap.Server, true})
		}
		for _, of := range groups {
			if !snap.Time.Before(newest[of].Time) {
				newest[of] = snap
			}
			if daily[of] == nil {
				daily[of] = map[string]snapshot{}
			}
			day := snap.Time.UTC().Format(time.DateOnly)
			if other, ok := daily[of][day]; !ok || preferred(snap, other) {
				daily[of][day] = snap
			}
		}
	}
	oldest := now.AddDate(0, 0, -days)
	gone := func(snap snapshot) bool {
		last := newest[group{snap.Host, snap.Server, false}]
		return last.deleted() && last.Time.Before(oldest) && !present(snap.Host)
	}
	kept := map[string]bool{}
	for _, byDay := range daily {
		last := slices.SortedFunc(maps.Values(byDay), func(a, b snapshot) int { return b.Time.Compare(a.Time) })
		for _, snap := range last[:min(len(last), days)] {
			kept[snap.ID] = true
		}
	}
	var ids []string
	for _, snap := range snaps {
		end := newest[group{snap.Host, snap.Server, !snap.Lacking}].Time
		if gone(snap) && !snap.Time.After(now) || snap.Time.Before(end.AddDate(0, 0, -days)) && !kept[snap.ID] {
			ids = append(ids, snap.ID)
		}
	}
	return ids
}
