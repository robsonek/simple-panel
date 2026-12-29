package ident

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// cronItem is one element of a comma-separated field: "*", "n" or "n-m", where
// only "*" and ranges may carry a step.
var cronItem = regexp.MustCompile(`^(?:(\*)|([0-9]{1,2})(?:-([0-9]{1,2}))?)(?:/([0-9]{1,2}))?$`)

var cronFields = [5]struct{ min, max int }{
	{0, 59}, // minute
	{0, 23}, // hour
	{1, 31}, // day of month
	{1, 12}, // month
	{0, 7},  // day of week, 0 and 7 are Sunday
}

const maxCronLen = 256

// CronExpr is a cron schedule: five numeric fields separated by single spaces,
// or one of @hourly, @daily, @weekly and @monthly.
type CronExpr struct{ expr string }

func ParseCronExpr(s string) (CronExpr, error) {
	fail := func(reason string, values ...any) (CronExpr, error) {
		return CronExpr{}, invalid("schedule", s, reason, values...)
	}
	if len(s) > maxCronLen {
		return fail("the schedule is too long")
	}
	// Anything outside printable ASCII could add lines or fields to a crontab.
	if strings.IndexFunc(s, func(r rune) bool { return r < ' ' || r > '~' }) >= 0 {
		return fail("control and non-ASCII characters are not allowed")
	}
	fields := strings.Fields(s)
	if len(fields) == 1 {
		switch fields[0] {
		case "@hourly", "@daily", "@weekly", "@monthly":
			return CronExpr{fields[0]}, nil
		}
	}
	if len(fields) != len(cronFields) {
		return fail("use five fields, or @hourly, @daily, @weekly or @monthly")
	}
	for i, field := range fields {
		for item := range strings.SplitSeq(field, ",") {
			if !validCronItem(item, cronFields[i].min, cronFields[i].max) {
				return fail("field %d is not a valid number, range or step", i+1)
			}
		}
	}
	return CronExpr{strings.Join(fields, " ")}, nil
}

func validCronItem(item string, lo, hi int) bool {
	m := cronItem.FindStringSubmatch(item)
	if m == nil {
		return false
	}
	star, from, to, step := m[1], m[2], m[3], m[4]
	// The pattern admits at most two digits, so Atoi cannot fail.
	number := func(s string) int { n, _ := strconv.Atoi(s); return n }
	if step != "" && (number(step) < 1 || number(step) > hi || (star == "" && to == "")) {
		return false
	}
	if star != "" {
		return true
	}
	first, last := number(from), number(from)
	if to != "" {
		last = number(to)
	}
	return first >= lo && last <= hi && first <= last
}

func (c CronExpr) String() string { return c.expr }

// cronNames are what the fields of the named schedules stand for.
var cronNames = map[string]string{
	"@hourly":  "0 * * * *",
	"@daily":   "0 0 * * *",
	"@weekly":  "0 0 * * 0",
	"@monthly": "0 0 1 * *",
}

// Fields returns the five fields of the schedule, or nil if it is unset.
func (c CronExpr) Fields() []string {
	if named, ok := cronNames[c.expr]; ok {
		return strings.Fields(named)
	}
	return strings.Fields(c.expr)
}

// Next returns the first minute after t at which cron starts a job with this
// schedule, in the time zone of t. It returns false if there is none, as for the
// 30th of February, and if it falls on a day on which the clocks change: cron
// then makes up for some skipped times and does not repeat others. The time is
// zero then, so that nobody takes it for one that is certain.
func (c CronExpr) Next(t time.Time) (time.Time, bool) {
	next, changes, ok := c.search(t, cronDays, false)
	if !ok || changes {
		return time.Time{}, false
	}
	return next, true
}

// DueBy returns the first minute after t and not after until at which cron starts a job with this schedule, in the time zone
// of t, or zero and false. Days on which the clocks change are left out, because of them nobody can say it.
func (c CronExpr) DueBy(t, until time.Time) (time.Time, bool) {
	if !until.After(t) {
		return time.Time{}, false
	}
	days := cronDays
	if between := until.Sub(t) / (24 * time.Hour); between < cronDays-3 {
		days = int(between) + 3 // both ends can be in the middle of a day, and one between them can have only 23 hours
	}
	next, _, ok := c.search(t, days, true)
	if !ok || next.After(until) {
		return time.Time{}, false
	}
	return next, true
}

// cronDays is how far search goes at most. A 29th of February is at most eight years away.
const cronDays = 9 * 366

// search goes through the days of the calendar from that of t on, at most so many, and never by a time that came out of the
// one before: where the clocks change at midnight, such a time can lead back to the day that it has come from. It ends at a day
// on which the clocks change and the job may start, and says so, or leaves these days out.
func (c CronExpr) search(t time.Time, days int, leaveOut bool) (next time.Time, changes, ok bool) {
	fields := c.Fields()
	if len(fields) != len(cronFields) {
		return time.Time{}, false, false
	}
	var sets [5]uint64 // bit n is set if the value n matches
	for i, field := range fields {
		sets[i] = cronSet(field, cronFields[i].min, cronFields[i].max)
	}
	minutes, hours, inDays, months, weekdays := sets[0], sets[1], sets[2], sets[3], sets[4]
	weekdays |= weekdays >> 7 // 7 is Sunday, as 0 is
	// Like cron: if both kinds of day are restricted, either is enough.
	either := !strings.HasPrefix(fields[2], "*") && !strings.HasPrefix(fields[4], "*")
	has := func(set uint64, n int) bool { return set&(1<<n) != 0 }
	year, month, day := t.Date()
	for i := range days {
		date := time.Date(year, month, day+i, 12, 0, 0, 0, time.UTC) // the day alone counts
		y, m, d := date.Date()
		inMonth, inWeek := has(inDays, d), has(weekdays, int(date.Weekday()))
		if !has(months, int(m)) || either && !inMonth && !inWeek || !either && !(inMonth && inWeek) {
			continue
		}
		change := clocksChange(y, m, d, t.Location())
		if change && leaveOut {
			continue
		}
		over := -1 // the minute of this day that is over
		if i == 0 {
			over = t.Hour()*60 + t.Minute()
		}
		for minute := over + 1; minute < 24*60; minute++ {
			if !has(hours, minute/60) || !has(minutes, minute%60) {
				continue
			}
			return time.Date(y, m, d, minute/60, minute%60, 0, 0, t.Location()), change, true
		}
	}
	return time.Time{}, false, false
}

// clocksChange reports whether a time of a day is left out or comes twice in a time zone.
func clocksChange(year int, month time.Month, day int, loc *time.Location) bool {
	noon := time.Date(year, month, day, 12, 0, 0, 0, loc)
	if y, m, d := noon.Date(); y != year || m != month || d != day {
		return true // the zone has left out all of it
	}
	begin := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	// What a clock on the wall shows, as if that was UTC.
	wall := func(t, offset time.Time) time.Time {
		_, seconds := offset.In(loc).Zone()
		return t.Add(time.Duration(seconds) * time.Second)
	}
	from, until := noon.ZoneBounds()
	for _, change := range []time.Time{from, until} {
		if change.IsZero() {
			continue
		}
		before, after := wall(change, change.Add(-time.Nanosecond)), wall(change, change)
		if after.Before(before) {
			before, after = after, before // these times come twice, and otherwise none of them comes
		}
		if before.Before(after) && before.Before(begin.AddDate(0, 0, 1)) && after.After(begin) {
			return true
		}
	}
	return false
}

// cronSet returns the values that a valid field matches.
func cronSet(field string, lo, hi int) (set uint64) {
	number := func(s string) int { n, _ := strconv.Atoi(s); return n }
	for item := range strings.SplitSeq(field, ",") {
		m := cronItem.FindStringSubmatch(item)
		if m == nil {
			continue
		}
		star, from, to, step := m[1], m[2], m[3], m[4]
		first, last, by := lo, hi, 1
		if star == "" {
			first = number(from)
			if last = first; to != "" {
				last = number(to)
			}
		}
		if step != "" {
			by = number(step)
		}
		for n := first; n <= last; n += by {
			set |= 1 << n
		}
	}
	return set
}

// MaxCronCommand is the longest command of a cron job, in bytes.
const MaxCronCommand = 4096

// CheckCronCommand checks a command of a cron job: one line that bash runs. The
// error is safe to show next to a form field.
func CheckCronCommand(s string) error {
	fail := func(reason string, values ...any) error { return invalid("command", s, reason, values...) }
	switch {
	case strings.TrimSpace(s) == "":
		return fail("it is empty")
	case len(s) > MaxCronCommand:
		return fail("it is longer than %d bytes; put longer ones into a script of the site", MaxCronCommand)
	case hasControl(s):
		return fail("use one line without tabs or other control characters")
	}
	return nil
}

func (c CronExpr) MarshalJSON() ([]byte, error) { return marshalString("schedule", c.expr) }

func (c *CronExpr) UnmarshalJSON(data []byte) error {
	return unmarshalString(c, data, ParseCronExpr)
}
