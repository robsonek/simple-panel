package agent

import (
	"cmp"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// Whether a disk fills is decided by what the file system says alone, because a site can keep the panel from seeing all
// of its files. The time that is looked at has five spans of the same length. What counts for each is by how much the
// level has risen, and the level at a time is the lowest use from then until now: what is written and deleted again
// does not raise it. The pace is the second smallest of the five, so at least four of them must have grown. An upload or
// a release is over before that, and one span that was skipped by chance ends nothing.
//
// What a backup writes each night and deletes again must neither bring a warning nor end one. So with spans of less than a
// day, only what is above the highest use of the same hours of yesterday counts as growth. With spans of a day, the room
// that is left is that of the fullest moment of the last one, see roomIn.

// growthSpan is a length, and how soon the disk has to be full for it.
type growthSpan struct{ span, within time.Duration }

var growthSpans = []growthSpan{
	{20 * time.Minute, 2 * time.Hour},
	{2 * time.Hour, 24 * time.Hour},
	{24 * time.Hour, 14 * 24 * time.Hour},
}

func (g growthSpan) short() bool { return g.span < 24*time.Hour }

const (
	growthRow = 5 // spans

	// Every look is kept for diskFine, because the fullest moment of a day can be a short one, and one of each hour for
	// diskKept, which is a little more than five days.
	diskFine = growthDay
	diskKept = 6 * 24 * time.Hour

	// growthDay is a day and as long as a nightly backup may take: of one that has begun, that of yesterday still counts.
	growthDay = 30 * time.Hour

	mostGrown = 3 // sites that a warning names
)

// siteParts are those of usagePlaces that can have something of a site.
var siteParts = []string{api.UseFiles, api.UseTemporary, api.UseLogs, api.UseRedis, api.UseDatabases}

// diskSample is what a file system said.
type diskSample struct {
	Time                         time.Time
	Used, Free, Files, FreeFiles uint64 // see api.Disk
}

func (s diskSample) of(files bool) (used, free uint64) {
	if files {
		return s.Files, s.FreeFiles
	}
	return s.Used, s.Free
}

// keepSamples adds a sample and drops what is not needed any more.
func keepSamples(samples []diskSample, now diskSample) []diskSample {
	return append(thinOut(samples, now.Time, func(s diskSample) time.Time { return s.Time }, diskFine, time.Hour, diskKept), now)
}

// diskGrowth is what is known about a disk that fills.
type diskGrowth struct {
	Span  time.Duration
	Files bool      // it runs out of files and not of space. Everything else here is about these then
	From  time.Time // the beginning of the time that was looked at when this began
	Used  uint64    // at that time
	Pace  uint64    // in each span
	Room  uint64    // that is left, see roomIn
	Left  time.Duration
	Held  time.Time // when the rule was last true
}

// lasts sets how long the room lasts.
func (g *diskGrowth) lasts(room uint64) {
	g.Room, g.Left = room, time.Duration(min(float64(room)/float64(g.Pace)*float64(g.Span), float64(365*24*time.Hour)))
}

// fills returns how a disk fills, or nil. before is what it was at the last look. It goes on until there is room for
// twice as long as it takes to begin, or until the rule was not true for two spans:
// with one, steps that are further apart than a span would have it come and go all the time.
func fills(samples []diskSample, before *diskGrowth) *diskGrowth {
	if len(samples) == 0 {
		return nil
	}
	last := samples[len(samples)-1]
	var worst *diskGrowth
	for _, of := range growthSpans {
		for _, files := range []bool{false, true} {
			now := growthIn(samples, of, files)
			if now == nil {
				continue
			}
			within, same := of.within, before != nil && before.Files == files
			if same && before.Span == of.span {
				within *= 2
			}
			if now.Left > within || worst != nil && worst.Left <= now.Left {
				continue
			}
			if worst = now; same { // or the numbers of files and of bytes would be mixed
				worst.From, worst.Used = before.From, before.Used
			}
		}
	}
	if worst != nil || before == nil {
		return worst
	}
	rest := *before
	for _, of := range growthSpans {
		if of.span != before.Span {
			continue
		}
		rest.lasts(roomIn(samples, of, before.Files))
		ago := last.Time.Sub(before.Held)
		if rest.Left <= 2*of.within && ago >= 0 && ago < 2*of.span { // below 0, a clock was ahead
			return &rest
		}
	}
	return nil
}

// roomIn returns how much is left. With spans of a day that is the least of the last one, so that it is the same before,
// during and after a backup that is deleted again. If somebody has made room, so that less is used than at any time of
// that day, it is the least since then.
func roomIn(samples []diskSample, of growthSpan, files bool) uint64 {
	last := samples[len(samples)-1]
	used, free := last.of(files)
	if of.short() {
		return free
	}
	day := samples
	for len(day) > 1 && last.Time.Sub(day[0].Time) > growthDay {
		day = day[1:]
	}
	lowest := used
	for _, s := range day {
		used, _ := s.of(files)
		lowest = min(lowest, used)
	}
	began := false
	for _, s := range day {
		used, left := s.of(files)
		// One percent of the disk more or less is nothing that somebody has done.
		if began = began || used <= lowest+(used+left)/100; began {
			free = min(free, left)
		}
	}
	return free
}

// growthIn looks at the last spans of one length. It returns nil if fewer than four of them have grown.
func growthIn(samples []diskSample, of growthSpan, files bool) *diskGrowth {
	span := of.span
	last := samples[len(samples)-1]
	floor := uint64(0)
	if of.short() {
		for _, s := range samples {
			if ago := last.Time.Sub(s.Time); ago >= 21*time.Hour && ago <= 27*time.Hour {
				used, _ := s.of(files)
				floor = max(floor, used)
			}
		}
	}
	level, known := levelAt(samples, last.Time, files)
	var rises []uint64
	for i := range time.Duration(growthRow) {
		before, ok := levelAt(samples, last.Time.Add(-(i+1)*span), files)
		if !known || !ok {
			rises = append(rises, 0)
		} else {
			rises = append(rises, max(level, floor)-max(before, floor))
		}
		level, known = before, ok
	}
	slices.Sort(rises)
	if rises[1] == 0 {
		return nil
	}
	from := last.Time.Add(-growthRow * span)
	g := &diskGrowth{Span: span, Files: files, From: from, Pace: rises[1], Held: last.Time}
	g.Used, _ = levelAt(samples[:1], samples[0].Time, files)
	if used, ok := levelAt(samples, from, files); ok {
		g.Used = used
	}
	g.lasts(roomIn(samples, of, files))
	return g
}

// levelAt returns the lowest use from a time until now. What was used at that time is what somebody has seen last
// before it. If nobody has looked for longer, for example because the server was off, all growth of that time is in
// one span, which does not count alone.
func levelAt(samples []diskSample, at time.Time, files bool) (level uint64, known bool) {
	first := -1
	for i, s := range samples {
		if !s.Time.After(at) {
			first = i
		}
	}
	if first < 0 {
		return 0, false
	}
	level, _ = samples[first].of(files)
	for _, s := range samples[first+1:] {
		used, _ := s.of(files)
		level = min(level, used)
	}
	return level, true
}

// explain says who has grown on a disk that fills, as far as that is certain: only two complete counts that both lie
// within the time in question say by how much something has grown. It is only about what the disk holds: one with nothing
// but the backups says nothing about sites. others are the last counts of the rest, and before has all that are kept.
func (g *diskGrowth) explain(d api.DiskUse, records map[ident.Domain]*usageRecord, others []api.OtherUse, before map[string][]api.OtherUse, now time.Time) *api.Growing {
	all := &api.Growing{Files: g.Files, Span: g.Span, Pace: g.Pace, Room: g.Room, Left: g.Left}
	used, _ := diskSample{Used: d.Used, Files: d.Files}.of(g.Files)
	// After somebody has made room, less can be used than when it began. Then a thousandth of all is what matters.
	matters := max(1, (int64(min(used, 1<<62))-int64(min(g.Used, 1<<62)))/10, int64(min(used, 1<<62))/1000)
	size := func(a api.Amount) int64 {
		if g.Files {
			return a.Files
		}
		return a.Bytes
	}
	add := func(name string, first, last int64, from, to time.Time) (grown bool) {
		if grown = last-first >= matters; grown {
			all.By = append(all.By, api.Grown{Name: name, More: last - first, From: from, To: to})
		}
		return grown
	}
	// What was counted before that can have grown since.
	lately := now.Add(-max(g.Span, usageEvery))
	type unsure struct {
		name   string
		failed bool
	}
	var unsures []unsure
	for domain, record := range records {
		last, holds := record.last(), d.Holds
		if last != nil {
			holds = last.Here(holds)
		}
		if !slices.ContainsFunc(holds, func(part string) bool { return slices.Contains(siteParts, part) }) {
			continue // nothing of a site can be there
		}
		if record.Failed != "" || last != nil && last.AtLeastOn(holds) {
			unsures = append(unsures, unsure{domain.String(), record.Failed != ""})
			continue
		}
		if last != nil && last.On(holds) == (api.Amount{}) && !last.Time.Before(lately) {
			continue // it has nothing there
		}
		counts := slices.DeleteFunc(slices.Clone(record.Counts), func(c api.SiteCount) bool {
			return c.Time.Before(g.From) || c.AtLeastOn(holds) || c.OwnDisk != last.OwnDisk
		})
		if len(counts) < 2 {
			all.Open++
			continue
		}
		first := counts[0]
		if add(domain.String(), size(first.On(holds)), size(last.On(holds)), first.Time, last.Time) {
			continue
		}
		if last.Time.Before(lately) {
			all.Open++
		} else {
			all.Steady++
		}
	}
	for _, name := range []string{api.UseBackups, api.UseMariaDB} {
		if !slices.Contains(d.Holds, name) {
			continue
		}
		at := slices.IndexFunc(others, func(o api.OtherUse) bool { return o.Name == name })
		if at >= 0 && (others[at].Time.IsZero() || others[at].AtLeast) {
			unsures = append(unsures, unsure{name, others[at].Time.IsZero()})
			continue
		}
		counts := slices.DeleteFunc(slices.Clone(before[name]), func(o api.OtherUse) bool { return o.Time.Before(g.From) || o.AtLeast })
		if len(counts) < 2 {
			all.OpenOthers = append(all.OpenOthers, name)
			continue
		}
		first, last := counts[0], counts[len(counts)-1]
		if !add(name, size(first.Amount), size(last.Amount), first.Time, last.Time) && last.Time.Before(lately) {
			all.OpenOthers = append(all.OpenOthers, name)
		}
	}
	slices.SortFunc(all.By, func(x, y api.Grown) int { return cmp.Or(cmp.Compare(y.More, x.More), cmp.Compare(x.Name, y.Name)) })
	if more := len(all.By) - mostGrown; more > 0 {
		all.By, all.MoreBy = all.By[:mostGrown], more
	}
	slices.SortFunc(unsures, func(x, y unsure) int {
		if x.failed != y.failed {
			return map[bool]int{true: -1, false: 1}[x.failed]
		}
		return cmp.Compare(x.name, y.name)
	})
	for i, one := range unsures {
		if i == mostGrown {
			all.MoreUnsure = len(unsures) - i
			break
		}
		all.Unsure = append(all.Unsure, one.name)
	}
	return all
}
