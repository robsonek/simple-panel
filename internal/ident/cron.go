package ident

import (
	"regexp"
	"strconv"
	"strings"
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
	fail := func(reason string) (CronExpr, error) {
		return CronExpr{}, invalid("schedule", s, reason)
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
				return fail("field " + strconv.Itoa(i+1) + " is not a valid number, range or step")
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

func (c CronExpr) MarshalJSON() ([]byte, error) { return marshalString("schedule", c.expr) }

func (c *CronExpr) UnmarshalJSON(data []byte) error {
	return unmarshalString(c, data, ParseCronExpr)
}
