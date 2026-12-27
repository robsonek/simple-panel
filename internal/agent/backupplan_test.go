package agent

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

func TestGrowth(t *testing.T) {
	now := time.Date(2026, 12, 23, 2, 10, 0, 0, time.UTC)
	const mb = 1 << 20
	at := func(host string, days int, added int64) snapshot {
		return snapshot{ID: fmt.Sprintf("%s-%d", host, days), Host: host, Time: now.AddDate(0, 0, -days), Size: 500 * mb, Added: added}
	}
	var nights []snapshot
	for days := 60; days >= 0; days-- {
		nights = append(nights, at("a.test", days, 10*mb))
	}
	nights[0].Added = 500 * mb // the first one has everything
	got := growthOf(nights, now, 14)
	if perDay := got.daily / mb; perDay < 9 || perDay > 12 {
		t.Errorf("%.1f MB a day, want about 10", perDay)
	}
	if week, month := got.one(7)/mb, got.one(30)/mb; week < 63 || week > 84 || month < 270 || month > 360 {
		t.Errorf("%.0f MB for a week, %.0f MB for a month", week, month)
	}
	// All of it can never need more than what is added until then.
	if most := got.most(keeping{Weeks: 4, Months: 2}); most > got.daily*60 {
		t.Errorf("4 weeks and 2 months need %.0f MB, more than all of 60 days", most/mb)
	}
	if most := got.most(keeping{Months: 1}); most > got.one(30) {
		t.Errorf("one month needs %.0f MB", most/mb)
	}
	// A site whose files are all new every day: one more backup has at most everything.
	for i := range nights {
		nights[i].Added = 400 * mb
	}
	if got := growthOf(nights, now, 14); got.one(30) != 500*mb {
		t.Errorf("a month needs %.0f MB, more than the whole site", got.one(30)/mb)
	}
	// A site that has come yesterday has added all of itself once.
	young := append(slices.Clone(nights[50:]), at("new.test", 1, 5000*mb), at("new.test", 0, mb))
	for i := range young[:len(young)-2] {
		young[i].Added = 10 * mb
	}
	if got := growthOf(young, now, 14); got.daily > 12*mb {
		t.Errorf("%.1f MB a day with a new site", got.daily/mb)
	}
	for name, snaps := range map[string][]snapshot{
		"none":            nil,
		"of two days":     nights[59:],
		"only one":        {at("a.test", 20, 10*mb)},
		"nothing known":   {at("a.test", 9, 0), at("a.test", 5, 0), at("a.test", 0, 0)},
		"from the future": {at("a.test", -9, 10*mb), at("a.test", -5, 10*mb)},
	} {
		if got := growthOf(snaps, now, 14); got != (growth{}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestPlanRetention(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	fill := func(address string) {
		r.repos[address].snapshots = daily(s, "a.test", 100, 0)
		for i := range r.repos[address].snapshots {
			r.repos[address].snapshots[i].Added = 10 << 20
			r.repos[address].snapshots[i].files = map[string]string{"/files/x": strings.Repeat("x", 1000)}
		}
	}
	fill(localAddress)
	fill(remote)
	plan := func(change RetentionChange) []RetentionPlace {
		t.Helper()
		places, err := s.PlanRetention(t.Context(), change)
		if err != nil {
			t.Fatal(err)
		}
		return places
	}
	has := func(text string, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(text, part) {
				t.Errorf("%q is missing in\n%s", part, text)
			}
		}
	}

	// Nothing said: how it is.
	now := plan(RetentionChange{})
	has(strings.Join(now[0].Describe(), "\n"), "On this server, backups are kept for 14 days", "There are 101, the oldest from", "Each week to keep one of needs at most about", "free")
	has(strings.Join(now[1].Describe(), "\n"), "In the remote place, backups are kept for 14 days", "There are 101")
	if ok, err := s.exists(retentionPath); ok || err != nil || count(r.repos[localAddress], "a.test") != 101 {
		t.Errorf("a look has changed something: %v, %v", ok, err)
	}

	// What goes with the next backup in any case is not because of the change.
	for _, place := range plan(RetentionChange{Days: times(14), Weeks: times(0), Months: times(0)}) {
		if place.Gone != 0 {
			t.Errorf("%s: %d go because of a change that changes nothing", place.Name, place.Gone)
		}
	}

	// More: no question, and what it needs.
	more := RetentionChange{Days: times(14), Weeks: times(8), Months: times(3)}
	places := plan(more)
	if text := RetentionQuestion(places); text != "" {
		t.Errorf("more is asked about: %s", text)
	}
	has(strings.Join(places[0].More(), "\n"), "The weekly and monthly backups on this server will need at most about", "does not come back")
	if err := s.SetRetention(t.Context(), more, quiet); err != nil {
		t.Fatal(err)
	}
	s.backUp(t)
	s.setClock(r, s.now().AddDate(0, 0, 1))
	s.backUp(t)

	// Fewer: what the question says is what then goes, here and with the next night there.
	before := []int{len(r.repos[localAddress].snapshots), len(r.repos[remote].snapshots)}
	fewer := RetentionChange{Weeks: times(2), Months: times(0)}
	places = plan(fewer)
	has(RetentionQuestion(places), "Backups on this server are to be kept for 14 days, and the last one of each of the last 2 weeks. Until now it is 14 days, and the last one of each of the last 8 weeks and 3 months", "at once", "with the next backup of everything", "for good")
	if places[0].Gone == 0 || places[0].Gone != places[1].Gone {
		t.Errorf("%d go here and %d there", places[0].Gone, places[1].Gone)
	}
	if err := s.SetRetention(t.Context(), fewer, quiet); err != nil {
		t.Fatal(err)
	}
	if gone := before[0] - len(r.repos[localAddress].snapshots); gone != places[0].Gone {
		t.Errorf("%d have gone, and the question said %d", gone, places[0].Gone)
	}
	if len(r.repos[remote].snapshots) != before[1] {
		t.Error("something has gone in the remote place at once")
	}

	// A place that does not answer: that is said, and is no "none".
	r.fail["cat "+remote] = "Fatal: network is unreachable"
	places = plan(RetentionChange{Weeks: times(0)})
	has(RetentionQuestion(places), "in the remote place", "How many are deleted because of that is not known: ", "network is unreachable")
	has(strings.Join(places[1].Describe(), "\n"), "What is there is not known: ")
	delete(r.fail, "cat "+remote)

	// Only one place is asked about, and only that one is told.
	places = plan(RetentionChange{Weeks: times(0), Only: api.BackupLocal})
	if text := RetentionQuestion(places); len(places) != 1 || strings.Contains(text, "remote") {
		t.Errorf("%d places: %s", len(places), text)
	}

	// Whatever a file that cannot be read has had, this may be less.
	s.write(retentionPath, "local 14 days 8 wee")
	if _, err := s.PlanRetention(t.Context(), RetentionChange{Weeks: times(9)}); err == nil || !strings.Contains(err.Error(), "say everything") {
		t.Errorf("error %v", err)
	}
	has(RetentionQuestion(plan(more)), "Until now it is a time that is not known")
}

// Weekly backups that need more than there is would end all backups one day, so that is said before.
func TestMoreThanTheDiskHas(t *testing.T) {
	keep := keeping{Days: 14, Weeks: 8, Months: 12}
	place := RetentionPlace{Name: api.BackupLocal, Now: keeping{Days: 14}, Then: keep, Growth: growth{daily: 1 << 30, whole: 20 << 30}, Free: 10 << 30}
	if text := strings.Join(place.More(), "\n"); !strings.Contains(text, "Warning: the disk has only 10.0 GB free") {
		t.Errorf("a disk that is too small: %s", text)
	}
	place.Name = api.BackupRemote
	if text := strings.Join(place.More(), "\n"); strings.Contains(text, "Warning") || !strings.Contains(text, "in the remote place will need at most about") {
		t.Errorf("the remote place: %s", text)
	}
	place.Growth = growth{}
	if text := strings.Join(place.More(), "\n"); !strings.Contains(text, "is not known yet") {
		t.Errorf("a new server: %s", text)
	}
	place.KeepsAll = true
	if text := strings.Join(place.More(), "\n"); text != "" || RetentionQuestion([]RetentionPlace{place}) != "" {
		t.Errorf("append-only: %s", text)
	}
}
