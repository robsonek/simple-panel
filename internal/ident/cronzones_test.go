package ident

import (
	"archive/zip"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // so that the zones are the same everywhere
)

// zoneNames returns all zones that Go knows.
func zoneNames(t *testing.T) (names []string) {
	t.Helper()
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	files, err := zip.OpenReader(filepath.Join(strings.TrimSpace(string(root)), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	for _, file := range files.File {
		if !strings.HasSuffix(file.Name, "/") {
			names = append(names, file.Name)
		}
	}
	return names
}

// quarter is a quarter of an hour, as a clock on the wall shows it.
type quarter struct {
	at   time.Time
	day  string
	slot int // of the day
}

const quarters = 24 * 4

// A calendar that goes from one quarter of an hour to the next in UTC and asks what the clock on the wall shows is slow, and
// has no days to add. The other one has to agree with it in each time zone, above all where the clocks change at midnight.
func TestStartsOfCronJobsInAllTimeZones(t *testing.T) {
	const layout = "2006-01-02"
	matches := map[string]func(at time.Time, slot int) bool{
		"0 0 * * *":    func(_ time.Time, slot int) bool { return slot == 0 },
		"30 20 * * *":  func(_ time.Time, slot int) bool { return slot == 82 },
		"30 2 * * *":   func(_ time.Time, slot int) bool { return slot == 10 },
		"*/15 * * * *": func(time.Time, int) bool { return true },
		"0 0 * * 0":    func(day time.Time, slot int) bool { return slot == 0 && day.Weekday() == time.Sunday },
		"0 12 13 * 5": func(day time.Time, slot int) bool {
			return slot == 48 && (day.Day() == 13 || day.Weekday() == time.Friday)
		},
		"45 23 1 * *": func(day time.Time, slot int) bool { return slot == 95 && day.Day() == 1 },
	}
	parsed := map[string]CronExpr{}
	for text := range matches {
		c, err := ParseCronExpr(text)
		if err != nil {
			t.Fatal(err)
		}
		parsed[text] = c
	}
	seen, compared, changing := map[string]bool{}, 0, 0
	names := zoneNames(t)
	for n := range 3 * len(names) {
		name, year := names[n%len(names)], []int{2011, 2018, 2026}[n/len(names)] // in 2011, Samoa has left out a day
		first, last := time.Date(year-1, 12, 31, 0, 0, 0, 0, time.UTC), time.Date(year+1, 1, 6, 0, 0, 0, 0, time.UTC)
		zone, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		// Many zones are the same in this year.
		var changes []time.Time
		_, offset := first.In(zone).Zone()
		same := fmt.Sprint(year, offset)
		for at := first; ; {
			_, end := at.In(zone).ZoneBounds()
			if end.IsZero() || end.After(last) {
				break
			}
			_, offset := end.In(zone).Zone()
			same += fmt.Sprint(" ", end.Unix(), offset)
			changes, at = append(changes, end), end
		}
		if seen[same] {
			continue
		}
		if seen[same] = true; len(changes) == 0 {
			changes = []time.Time{first.AddDate(0, 6, 0)}
		} else {
			changing++
		}

		var all []quarter
		var days []string
		shown := map[string]map[int]int{} // how often each slot of a day comes, none of them for a day that is left out
		for day := first.AddDate(0, 0, -1); !day.After(last); day = day.AddDate(0, 0, 1) {
			days = append(days, day.Format(layout))
			shown[days[len(days)-1]] = map[int]int{}
		}
		for at := first; at.Before(last); at = at.Add(15 * time.Minute) {
			local := at.In(zone)
			one := quarter{at, local.Format(layout), local.Hour()*4 + local.Minute()/15}
			shown[one.day][one.slot]++
			all = append(all, one)
		}
		strange := func(day string) bool {
			for slot := range quarters {
				if shown[day][slot] != 1 {
					return true
				}
			}
			return false
		}
		for _, change := range changes {
			for hours := -60; hours <= 36; hours += 3 {
				from := change.Add(time.Duration(hours) * time.Hour).In(zone)
				// The last days are not here as a whole.
				if from.Before(first.AddDate(0, 0, 2)) || from.After(last.AddDate(0, 0, -6)) {
					continue
				}
				until := from.Add([]time.Duration{80 * time.Hour, 23*time.Hour + 45*time.Minute, 30 * time.Hour, 26 * time.Hour}[compared/len(matches)%4])
				begin := int(from.Sub(first) / (15 * time.Minute))
				for text, match := range matches {
					compared++
					day := func(one quarter) time.Time {
						at, err := time.Parse(layout, one.day)
						if err != nil {
							t.Fatal(err)
						}
						return at
					}
					var due, next time.Time
					for _, one := range all[begin:] {
						if !one.at.After(from) || !match(day(one), one.slot) || strange(one.day) {
							continue
						}
						if one.at.After(until) {
							break
						}
						due = one.at
						break
					}
					if got, ok := parsed[text].DueBy(from, until); ok != !due.IsZero() || ok && !got.Equal(due) {
						t.Errorf("%s, %s, from %v until %v: due %v, %v, want %v", name, text, from, until, got, ok, due.In(zone))
					}
					// Nothing is said once one of the times is on a day on which the clocks change, whether it comes or not.
					today := from.Format(layout)
					for i := range days[:len(days)-3] {
						if days[i] < today || !next.IsZero() {
							continue
						}
						for slot := range quarters {
							if days[i] == today && slot <= from.Hour()*4+from.Minute()/15 || !match(day(quarter{day: days[i]}), slot) {
								continue
							}
							if strange(days[i]) {
								next = time.Unix(1, 0)
								break
							}
							for _, one := range all[begin:] {
								if one.day == days[i] && one.slot == slot {
									next = one.at
									break
								}
							}
							break
						}
					}
					if next.IsZero() {
						continue // after the days that are here
					}
					if got, ok := parsed[text].Next(from); ok != (next.Unix() != 1) || ok && !got.Equal(next) {
						t.Errorf("%s, %s, after %v: next %v, %v, want %v", name, text, from, got, ok, next.In(zone))
					}
				}
			}
		}
	}
	if compared < 10_000 || changing < 20 {
		t.Errorf("only %d times in %d zones that change", compared, changing)
	}
	t.Logf("%d times in %d zones, %d of which change", compared, len(seen), changing)
}

// However long ago and however far, it ends.
func TestDueByEnds(t *testing.T) {
	never, err := ParseCronExpr("0 0 30 2 *")
	if err != nil {
		t.Fatal(err)
	}
	santiago, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 5, 23, 30, 0, 0, santiago)
	for _, from := range []time.Time{{}, time.Unix(0, 0), now.AddDate(-3, 0, 0), now, now.Add(time.Minute)} {
		if due, ok := never.DueBy(from.In(santiago), now); ok {
			t.Errorf("from %v: %v", from, due)
		}
	}
	yearly, err := ParseCronExpr("0 0 29 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if due, ok := yearly.DueBy(now.AddDate(-4, 0, 0), now); !ok || due.Year() != 2024 {
		t.Errorf("%v, %v", due, ok)
	}
}

// Less than a day can touch three days of the calendar, if one of them has only 23 hours.
func TestDueByOverAShortDay(t *testing.T) {
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	daily, err := ParseCronExpr("@daily")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 3, 30, 0, 0, 0, 0, warsaw)
	if due, ok := daily.DueBy(time.Date(2026, 3, 28, 23, 30, 0, 0, warsaw), want.Add(15*time.Minute)); !ok || !due.Equal(want) {
		t.Errorf("%v, %v", due, ok)
	}
}
