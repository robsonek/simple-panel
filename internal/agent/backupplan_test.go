package agent

import (
	"fmt"
	"os"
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
	if week, month := got.one(7)/mb, got.one(31)/mb; week < 63 || week > 84 || month < 270 || month > 360 {
		t.Errorf("%.0f MB for a week, %.0f MB for a month", week, month)
	}
	// All of it can never need more than what is added until then.
	if most := got.most(keeping{Days: 14, Weeks: 4, Months: 2}); most > got.daily*62 {
		t.Errorf("4 weeks and 2 months need %.0f MB, more than all of 62 days", most/mb)
	}
	if most := got.most(keeping{Days: 14, Months: 1}); most > got.one(31) {
		t.Errorf("one month needs %.0f MB", most/mb)
	}
	// A site whose files are all new every day: one more backup has at most everything.
	for i := range nights {
		nights[i].Added = 400 * mb
	}
	if got := growthOf(nights, now, 14); got.one(31) != 500*mb {
		t.Errorf("a month needs %.0f MB, more than the whole site", got.one(31)/mb)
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
		if got := growthOf(snaps, now, 14); got.daily != 0 || got.whole != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// asked is the whole question of the command.
func asked(places []RetentionPlace) string {
	var all []string
	for _, place := range places {
		if place.NeedsAnswer() {
			all = append(all, place.Question())
		}
	}
	return strings.Join(all, "\n")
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
		if place.Gone != 0 || place.Due == 0 {
			t.Errorf("%s: %d go because of a change that changes nothing, and %d are due", place.Name, place.Gone, place.Due)
		}
		has(place.Going(), "86 backups", "because of what was kept until now")
	}

	// More: no question, and what it needs.
	more := RetentionChange{Days: times(14), Weeks: times(8), Months: times(3)}
	places := plan(more)
	if text := asked(places); text != "" {
		t.Errorf("more is asked about: %s", text)
	}
	has(strings.Join(places[0].More(), "\n"), "The backups on this server will need at most about", "does not come back")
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
	has(asked(places), "Backups on this server are to be kept for 14 days, and the newest one of each of the last 2 weeks that have one. Until now it is 14 days, and the newest one of each of the last 8 weeks and 3 months that have one", "at once", "at least", "with the next backup of everything", "for good")
	if places[0].Gone == 0 || places[0].Gone != places[1].Gone {
		t.Errorf("%d go here and %d there", places[0].Gone, places[1].Gone)
	}
	if err := s.SetRetention(t.Context(), fewer, quiet); err != nil {
		t.Fatal(err)
	}
	if gone := before[0] - len(r.repos[localAddress].snapshots); gone != places[0].Gone+places[0].Due {
		t.Errorf("%d have gone, and the question said %d", gone, places[0].Gone)
	}
	if len(r.repos[remote].snapshots) != before[1] {
		t.Error("something has gone in the remote place at once")
	}

	// A place that does not answer: that is said, and is no "none".
	r.fail["cat "+remote] = "Fatal: network is unreachable"
	places = plan(RetentionChange{Weeks: times(0)})
	has(asked(places), "in the remote place", "How many backups are deleted in the remote place because of that is not known: ", "network is unreachable")
	has(strings.Join(places[1].Describe(), "\n"), "What is there is not known: ")
	delete(r.fail, "cat "+remote)

	// Only one place is asked about, and only that one is told.
	places = plan(RetentionChange{Weeks: times(0), Only: api.BackupLocal})
	if text := asked(places); len(places) != 1 || strings.Contains(text, "remote") {
		t.Errorf("%d places: %s", len(places), text)
	}

	// Whatever a file that cannot be read has had, this may be less.
	s.write(retentionPath, "local 14 days 8 wee")
	if _, err := s.PlanRetention(t.Context(), RetentionChange{Weeks: times(9)}); err == nil || !strings.Contains(err.Error(), "say everything") {
		t.Errorf("error %v", err)
	}
	has(asked(plan(more)), "What was kept until now is not known")
}

// A new server is connected to the place of a lost one, where nothing has gone until now. Whatever root says, that is
// the moment in which most of them go, so it is asked, with the number.
func TestTheFirstAnswerForTheBackupsOfAnotherServer(t *testing.T) {
	for name, test := range map[string]struct {
		change RetentionChange
		hint   bool
	}{
		"days alone":             {forDays(14), true},
		"many days":              {forDays(100), true},
		"weeks":                  {RetentionChange{Days: times(14), Weeks: times(8)}, false},
		"in this place":          {RetentionChange{Days: times(14), Months: times(12), Only: api.BackupRemote}, false},
		"more than there is any": {forDays(1000), true},
	} {
		s, r, _ := backupServer(t)
		r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 400, 1)}
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
			t.Fatal(err)
		}
		s.backUp(t)
		places, err := s.PlanRetention(t.Context(), test.change)
		if err != nil {
			t.Fatal(err)
		}
		place := places[len(places)-1]
		question := place.Question()
		if !place.Asks || !place.NeedsAnswer() || !strings.Contains(question, "until now none of them was deleted") || strings.Contains(question, "--months N") != test.hint {
			t.Errorf("%s: %+v, asked %v: %s", name, place, place.NeedsAnswer(), question)
		}
		if place.Gone > 0 != strings.Contains(question, fmt.Sprintf("at least %d backups in the remote place, the oldest from", place.Gone)) {
			t.Errorf("%s: %d go: %s", name, place.Gone, question)
		}
		var said []string
		if err := s.SetRetention(t.Context(), test.change, func(line string) { said = append(said, line) }); err != nil {
			t.Fatal(err)
		}
		if text := strings.Join(said, "\n"); !strings.Contains(text, ". Until now, none was deleted there") {
			t.Errorf("%s: %s", name, text)
		}
		for range 2 {
			s.setClock(r, s.now().AddDate(0, 0, 1))
			s.backUp(t)
		}
		if gone := 400 - count(r.repos[remoteAddress], "shop.test"); gone < place.Gone || place.Gone == 0 && gone > 0 {
			t.Errorf("%s: %d have gone, and the question said %d", name, gone, place.Gone)
		}
	}
}

// The place does not answer in the moment in which root says something about it. Then the command knows least, and it
// asks by what it has noted.
func TestTheFirstAnswerWhileThePlaceIsAway(t *testing.T) {
	const away = "is not known: "
	plan := func(s *server, r *fakeRestic, change RetentionChange) RetentionPlace {
		t.Helper()
		r.fail["cat "+remoteAddress] = "Fatal: network is unreachable"
		defer delete(r.fail, "cat "+remoteAddress)
		places, err := s.PlanRetention(t.Context(), change)
		if err != nil {
			t.Fatal(err)
		}
		return places[len(places)-1]
	}
	change := RetentionChange{Days: times(14), Weeks: times(8)}
	for _, nights := range []int{0, 1} { // the setup has noted it, and then each run says it
		s, r, _ := backupServer(t)
		r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 400, 1)}
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(s.at(retentionPath)); err != nil { // a version up to 0.4 has connected it
			t.Fatal(err)
		}
		for range nights {
			s.backUp(t)
		}
		place := plan(s, r, change)
		if text := place.Question(); !place.Asks || !place.NeedsAnswer() || !strings.Contains(text, "until now none of them was deleted") || !strings.Contains(text, away) || !strings.Contains(text, "network is unreachable") {
			t.Errorf("after %d nights: %+v, asked %v: %s", nights, place, place.NeedsAnswer(), text)
		}
	}

	// Its own place, about which nobody has ever said anything. It may be one that the records know nothing about.
	s, r, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	if place := plan(s, r, change); !place.NeedsAnswer() || !strings.Contains(place.Question(), "Nobody has said that before") || !strings.Contains(place.Question(), away) {
		t.Errorf("its own place: %+v: %s", place, place.Question())
	}
	if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
		t.Fatal(err)
	}
	if place := plan(s, r, change); place.NeedsAnswer() || !strings.Contains(place.Going(), away) {
		t.Errorf("its own place, with an answer: %+v: %s", place, place.Going())
	}
}

// The number that is said is the one that goes, also of a deleted site and if some have expired already.
func TestTheNumberThatIsSaidGoes(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	for _, one := range daily(s, "gone.test", 60, 8) {
		if one.Time.Equal(s.now().AddDate(0, 0, -8)) {
			one = madeAt("gone.test", api.BackupBeforeDeletion, one.Time)
		}
		repo.snapshots = append(repo.snapshots, one)
	}
	repo.snapshots = append(repo.snapshots, daily(s, "a.test", 60, 1)...)
	s.write(retentionPath, "local 40 days 8 weeks\nremote not said\n")
	change := RetentionChange{Days: times(5), Weeks: times(0), Only: api.BackupLocal}
	places, err := s.PlanRetention(t.Context(), change)
	if err != nil {
		t.Fatal(err)
	}
	before := len(repo.snapshots)
	if err := s.SetRetention(t.Context(), change, quiet); err != nil {
		t.Fatal(err)
	}
	if gone := before - len(repo.snapshots); places[0].Gone == 0 || places[0].Due == 0 || gone != places[0].Gone+places[0].Due {
		t.Errorf("%d have gone, and the question said %d and %d", gone, places[0].Gone, places[0].Due)
	}
}

// What is said to be the most is never less than what is needed, whichever number grows. A server with 14 days
// gets 100 MB every night.
func TestTheEstimateIsEnough(t *testing.T) {
	const mb = 1 << 20
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	for days := 98; days > 14; days -= 7 { // of weeks before that
		repo.snapshots = append(repo.snapshots, daily(s, "a.test", days, days)...)
	}
	repo.snapshots = append(repo.snapshots, daily(s, "a.test", 14, 0)...)
	for i := range repo.snapshots {
		repo.snapshots[i].Added = 100 * mb
		repo.snapshots[i].Size = 40_000 * mb
	}
	for name, test := range map[string]struct {
		now    keeping
		change RetentionChange
		need   float64 // in days
	}{
		"months":          {keeping{Days: 14}, RetentionChange{Months: times(12)}, 11 * 30},
		"days and months": {keeping{Days: 14}, RetentionChange{Days: times(30), Months: times(12)}, 11 * 30},
		"days alone":      {keeping{Days: 14}, forDays(365), 365 - 14},
		"fewer days":      {keeping{Days: 60}, RetentionChange{Days: times(14), Weeks: times(8)}, 7 * 7},
		// Root has said 60 days a while ago, and there are not as many yet.
		"days that are missing": {keeping{Days: 60, Weeks: 8}, RetentionChange{Weeks: times(9)}, 60 - 15 - 7},
		"with weeks":            {keeping{Days: 14, Weeks: 8}, RetentionChange{Days: times(30), Months: times(12)}, 11 * 30},
	} {
		s.write(retentionPath, string(answers{api.BackupLocal: {keep: test.now, said: true}, api.BackupRemote: {keep: test.now, said: true}}.format()))
		places, err := s.PlanRetention(t.Context(), test.change)
		if err != nil {
			t.Fatal(err)
		}
		most := places[0].Growth.most(places[0].Then) / (100 * mb)
		if most < test.need || most > 1.5*test.need+60 {
			t.Errorf("%s: what is added in %.0f days, want at least that of %.0f", name, most, test.need)
		}
		if up := places[0].Then.Days > test.now.Days || places[0].Then.Weeks+places[0].Then.Months > 0; up != (len(places[0].More()) > 0) {
			t.Errorf("%s: %q", name, places[0].More())
		}
	}
}

// Which backups are there depends on what was kept until now. Before the last days there is only one of each
// week, which has added no more than one night.
func TestTheEstimateLooksAtWholeDays(t *testing.T) {
	const mb = 1 << 20
	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	at := func(days int, added int64) snapshot {
		return snapshot{ID: fmt.Sprint(days), Host: "a.test", Time: now.AddDate(0, 0, -days).Add(-time.Duration(days%2) * 20 * time.Minute), Size: 40_000 * mb, Added: added * mb}
	}
	var weeks, more []snapshot
	for days := 100; days > 14; days -= 7 {
		weeks = append(weeks, at(days, 100))
	}
	few := append(slices.Clone(weeks), at(9, 100))
	for days := 14; days >= 0; days-- {
		weeks = append(weeks, at(days, 100))
	}
	for days := 3; days >= 0; days-- {
		few = append(few, at(days, 100))
	}
	for days := 60; days >= 0; days-- {
		if days > 14 {
			more = append(more, at(days, 1))
		} else {
			more = append(more, at(days, 100))
		}
	}
	// Every hour, and only the last three days are whole: root has said more days only now.
	var hours []snapshot
	for i := range 40 * 24 {
		if i < 3*24 || i%24 == 0 {
			hours = append(hours, snapshot{ID: fmt.Sprint(i), Host: "a.test", Time: now.Add(-time.Duration(i) * time.Hour), Size: 40_000 * mb, Added: 100 * mb / 24})
		}
	}
	for name, test := range map[string]struct {
		snaps         []snapshot
		before, after int
	}{"every hour": {hours, 30, 60}, "nights that are missing": {few, 60, 60}, "more days": {weeks, 14, 30}, "more than the fewest days": {few, 3, 14}, "fewer days, and more every night lately": {more, 60, 14}} {
		if got := growthFor(test.snaps, now, test.before, test.after).daily / mb; got < 99 || got > 160 {
			t.Errorf("%s: %.0f MB a day, want at least 100", name, got)
		}
	}
}

// Backups that need more than there is would end all new ones one day, so that is said before.
func TestMoreThanTheDiskHas(t *testing.T) {
	keep := keeping{Days: 14, Weeks: 8, Months: 12}
	place := RetentionPlace{Name: api.BackupLocal, Now: keeping{Days: 14}, Then: keep, Growth: growth{daily: 1 << 30, whole: 20 << 30, days: 14}, Free: 500 << 30, Room: 100 << 30}
	if text := strings.Join(place.More(), "\n"); !strings.Contains(text, "Backups can use 100.0 GB more of this disk") {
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
	if text := strings.Join(place.More(), "\n"); text != "" || asked([]RetentionPlace{place}) != "" {
		t.Errorf("append-only: %s", text)
	}
}
