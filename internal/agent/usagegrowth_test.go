package agent

import (
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/randomtest"
)

const day = 24 * time.Hour

// follow has a disk of 100 GB, of which 60 are used, looked at every ten minutes. used returns how many GB more there are
// after a time in hours, from midnight on. It returns when a warning came and went, as "SPAN +DAY.HOUR -DAY.HOUR", and
// stops when the disk is full.
func follow(days float64, used func(h float64) float64) string {
	var samples []diskSample
	var before *diskGrowth
	var said []string
	begin := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	when := func(at time.Duration) string { return fmt.Sprintf("%dd%02dh", int(at.Hours())/24, int(at.Hours())%24) }
	for i := 0; ; i++ {
		at := time.Duration(i)*usageLook + time.Duration(i%7)*time.Second // the looks are never exactly ten minutes apart
		if at.Hours() > days*24 {
			break
		}
		of := uint64((60 + used(at.Hours())) * gb)
		if of >= 100*gb {
			said = append(said, "full "+when(at))
			break
		}
		samples = keepSamples(samples, diskSample{Time: begin.Add(at), Used: of, Free: 100*gb - of, Files: 1000, FreeFiles: 1000})
		now := fills(samples, before)
		switch {
		case now != nil && before == nil:
			said = append(said, fmt.Sprintf("%s +%s", now.Span, when(at)))
		case now == nil && before != nil:
			said = append(said, "-"+when(at))
		}
		before = now
	}
	return strings.Join(said, " ")
}

// upload is one that takes some hours.
func upload(from, hours, size float64) func(float64) float64 {
	return func(h float64) float64 { return min(max(0, h-from)/hours, 1) * size }
}

// nightly is size GB more from hour to hour each night, and until, if it is not 0, the time at which they are deleted.
func nightly(from, to, until, size float64) func(float64) float64 {
	return func(h float64) float64 {
		nights, hour := math.Floor(h/24), math.Mod(h, 24)
		if until > 0 {
			if hour >= until {
				return 0
			}
			return upload(from, to-from, size)(hour)
		}
		return nights*size + upload(from, to-from, size)(hour)
	}
}

func every(hours, size float64) func(float64) float64 {
	return func(h float64) float64 { return math.Floor(h/hours) * size }
}

func TestWhenADiskFills(t *testing.T) {
	for _, tt := range []struct {
		name string
		days float64
		used func(float64) float64
		want string
	}{
		// The examples of the design.
		{"a nightly backup that stays", 14, nightly(4, 4.2, 0, 3), "24h0m0s +4d00h full 13d04h"},
		{"a nightly backup that is deleted again", 14, nightly(4, 7, 8, 30), "20m0s +0d06h -0d08h"},
		{"0.6 GB that stay and 22 that go", 40, func(h float64) float64 { return nightly(1, 1.1, 0, 0.6)(h) + nightly(2, 2.1, 4, 22)(h) }, "24h0m0s +16d02h full 29d02h"},
		{"a smaller one", 14, nightly(4, 5, 8, 10), ""},
		{"a slow leak", 20, upload(0, 1000, 100), "24h0m0s +4d00h full 16d16h"},
		{"a burst every two hours", 5, every(2, 5), "2h0m0s +0d08h full 0d16h"},
		{"one big upload", 14, upload(30, 40.0/60, 30), ""},
		{"a leak, and 20 GB are deleted", 20, func(h float64) float64 {
			if h > 150 {
				return h/10 - 20
			}
			return h / 10
		}, "24h0m0s +4d00h -8d05h 24h0m0s +11d00h"},
		{"a leak, and 45 GB are deleted", 20, func(h float64) float64 {
			if h > 150 {
				return h/10 - 45
			}
			return h / 10
		}, "24h0m0s +4d00h -6d06h"},
		// And others.
		{"nothing happens", 14, func(float64) float64 { return 0 }, ""},
		{"a release every day", 30, every(24, 0.2), ""},
		{"an import on each of three days", 14, func(h float64) float64 { return min(math.Floor(h/24), 3) * 5 }, ""},
		{"files that come and go", 14, func(h float64) float64 { return float64(int(h) % 2 * 25) }, ""},
		{"a log that runs away", 5, upload(30, 2, 40), "20m0s +1d07h full 1d08h"},
		{"the same, and somebody ends it", 5, upload(30, 1.6, 32), "20m0s +1d07h -1d09h"},
		// Such steps are too far apart for spans of two hours, and five days are longer than they need to fill the disk. The
		// warning about a full disk comes. Smaller ones are found.
		{"steps every three hours", 5, every(3, 3), "2h0m0s +0d12h full 1d18h"},
		{"steps every day and a half", 60, every(36, 2), "24h0m0s +9d00h full 30d00h"},
		{"a burst every four hours", 5, every(4, 5), "full 1d08h"},
		{"a burst every eight hours", 5, every(8, 10), "full 1d08h"},
		{"small bursts every six hours", 14, every(6, 1), "24h0m0s +4d00h full 10d00h"},
		{"a dump every 90 minutes", 5, every(1.5, 4), "2h0m0s +0d08h full 0d15h"},
		{"a sawtooth", 10, func(h float64) float64 { return h*1.2 - math.Floor(h/4)*4 }, "24h0m0s +4d00h full 7d15h"},
		{"2 GB an hour", 5, upload(0, 100, 200), "2h0m0s +0d08h full 0d20h"},
		{"4 GB a day", 14, upload(0, 240, 40), "24h0m0s +4d00h full 10d00h"},
	} {
		if got := follow(tt.days, tt.used); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// A server with a leak, a part of each backup that stays and one that is deleted again, and noise. Whatever they are, a
// warning does not come and go all the time, and no disk fills without one.
func TestRandomDisksAreToldOnce(t *testing.T) {
	randomtest.Each(t, 40, 10, func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 62))
		between := func(from, to float64) float64 { return from + r.Float64()*(to-from) }
		base, leak, stays, goes := between(-30, 15), between(0, 3), between(0, 3), between(0, 30)
		from, takes, lasts := between(0, 18), between(0.3, 4), between(0, 2)
		if r.IntN(3) == 0 {
			goes = 0
		}
		noise := 0.0
		said := follow(40, func(h float64) float64 {
			noise = min(max(noise+between(-0.05, 0.05), -0.4), 0.4)
			used := base + noise + leak*h/24 + nightly(from, from+takes, 0, stays)(h)
			if hour := math.Mod(h, 24); hour >= from && hour < from+takes+lasts { // a backup leaves 5 GB free
				used = max(used, min(used+upload(from, takes, goes)(hour), 35))
			}
			return used
		})
		if n := strings.Count(said, "+"); n > 3 { // the first night, and a leak that is just at the limit
			t.Errorf("%d warnings: %s", n, said)
		}
		if strings.Contains(said, "full") && !regexp.MustCompile(`\+\S+ full`).MatchString(said) {
			t.Errorf("full without a warning: %s", said)
		}
		if t.Failed() {
			t.Logf("60 and %.1f GB, a leak of %.2f, %.2f that stay and %.1f that go, from %.1f for %.1f and %.1f hours", base, leak, stays, goes, from, takes, lasts)
		}
	})
}

// A disk that runs out of files is told in files, and a change from one to the other mixes nothing.
func TestADiskRunsOutOfFiles(t *testing.T) {
	var samples []diskSample
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	add := func(used, files uint64) {
		now = now.Add(usageLook)
		samples = keepSamples(samples, diskSample{Time: now, Used: used, Free: 100*gb - used, Files: files, FreeFiles: 1_000_000 - files})
	}
	for i := range uint64(12) {
		add(gb, 60_000*i)
	}
	g := fills(samples, nil)
	if g == nil || !g.Files || g.Pace != 120_000 || g.Left.Round(time.Minute) != 57*time.Minute {
		t.Fatalf("%+v", g)
	}
	from := g.From
	for i := range uint64(12) {
		add(gb+8*gb*i, 660_000)
		g = fills(samples, g)
	}
	if g == nil || g.Files || g.Used > 10*gb || g.Used < gb || !g.From.After(from) || g.Pace != 16*gb {
		t.Errorf("now it is the space: %+v", g)
	}
	// One that has no fixed number of files says 0.
	for i := range samples {
		samples[i].Files, samples[i].FreeFiles, samples[i].Used = 0, 0, 5
	}
	if g := fills(samples, nil); g != nil || fills(nil, nil) != nil || fills(samples[:1], nil) != nil {
		t.Errorf("%+v", g)
	}
}

// The most urgent one is said, and what is not known is no growth.
func TestTheMostUrgentRuleWins(t *testing.T) {
	var samples []diskSample
	begin := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := range 6 * 24 * 5 { // a leak of 2.4 GB a day, and a log that runs away in the last two hours
		used := 60 + float64(i)/60 + max(0, float64(i-(6*24*5-13)))*2
		samples = keepSamples(samples, diskSample{Time: begin.Add(time.Duration(i) * usageLook), Used: uint64(used * gb), Free: uint64((100 - used) * gb)})
	}
	if g := fills(samples, nil); g == nil || g.Span != 20*time.Minute || g.Left > time.Hour {
		t.Errorf("%+v", g)
	}
	// The server was off, or a clock has jumped: nobody can say what was in between.
	gap := slices.DeleteFunc(slices.Clone(samples), func(s diskSample) bool {
		ago := samples[len(samples)-1].Time.Sub(s.Time)
		return ago > 15*time.Minute && ago < 3*time.Hour
	})
	if g := fills(gap, nil); g != nil && g.Span < day {
		t.Errorf("with a gap of three hours: %+v", g)
	}
}

// course has a sample for each value, that far apart. The disk has 100 GB.
func course(step time.Duration, used ...float64) (samples []diskSample) {
	begin := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, u := range used {
		samples = append(samples, diskSample{Time: begin.Add(time.Duration(i) * step), Used: uint64(u * gb), Free: uint64((100 - u) * gb), Files: 7, FreeFiles: 7})
	}
	return samples
}

func TestThePaceIsTheSecondSmallest(t *testing.T) {
	for name, tt := range map[string]struct {
		used []float64
		want uint64
	}{
		"steady":                   {[]float64{50, 52, 54, 56, 58, 60}, 2 * gb},
		"one span without growth":  {[]float64{50, 53, 53, 56, 59, 62}, 3 * gb},
		"two spans without growth": {[]float64{50, 60, 60, 60, 70, 80}, 0},
		"uneven":                   {[]float64{50, 51, 53, 56, 60, 65}, 2 * gb},
		"too short":                {[]float64{54, 56, 58, 60}, 0},
		"four spans are enough":    {[]float64{52, 54, 56, 58, 60}, 2 * gb},
		"what is deleted again":    {[]float64{50, 52, 70, 54, 56, 58}, 2 * gb},
		"deleted at the end":       {[]float64{50, 52, 54, 56, 58, 40}, 0},
	} {
		g := growthIn(course(24*time.Hour, tt.used...), growthSpan{span: 24 * time.Hour}, false)
		if tt.want == 0 && g != nil || tt.want > 0 && (g == nil || g.Pace != tt.want) {
			t.Errorf("%s: %+v, want %d", name, g, tt.want/gb)
		}
	}
}

// A disk near the limit would otherwise be told and taken back all the time.
func TestAWarningStaysForAWhile(t *testing.T) {
	samples := course(2*time.Hour, 0, 2, 4, 6, 8, 10)
	at := samples[len(samples)-1].Time
	for i := range samples {
		samples[i].Free = 28 * gb // 14 spans: 28 hours
	}
	if g := fills(samples, nil); g != nil {
		t.Errorf("full in 28 hours: %+v", g)
	}
	before := &diskGrowth{Span: 2 * time.Hour, From: at.Add(-5 * day), Used: 7, Pace: 2 * gb, Held: at.Add(-time.Hour)}
	if g := fills(samples, before); g == nil || g.Used != 7 || !g.From.Equal(before.From) || !g.Held.Equal(at) || g.Room != 28*gb {
		t.Errorf("it has gone, or begun anew: %+v", g)
	}
	// From another rule, or about files, it is not the same.
	before.Files = true
	if g := fills(samples, before); g != nil && !g.Files {
		t.Errorf("numbers of files for space: %+v", g)
	}
	for i := range samples {
		samples[i].Free = 20 * gb
	}
	if g := fills(samples, before); g == nil || g.Files || g.Used == 7 || g.From.Equal(before.From) {
		t.Errorf("numbers of files for space: %+v", g)
	}
	// It does not grow any more, but there is not much room either: that ends it after two spans, and at once if the clock was
	// ahead when the rule was last true.
	still := course(8*time.Hour, 80, 80, 80, 80, 80, 80)
	at = still[len(still)-1].Time
	for _, tt := range []struct {
		span, ago time.Duration
		want      bool
	}{{day, 2*day - time.Minute, true}, {day, 2 * day, false}, {2 * time.Hour, 4*time.Hour - time.Minute, true}, {2 * time.Hour, 4 * time.Hour, false}, {day, -time.Hour, false}, {8 * time.Hour, time.Hour, false}} {
		if g := fills(still, &diskGrowth{Span: tt.span, Pace: 2 * gb, Held: at.Add(-tt.ago)}); (g != nil) != tt.want || g != nil && (g.Left != 10*tt.span || g.Room != 20*gb || !g.Held.Equal(at.Add(-tt.ago))) {
			t.Errorf("spans of %s, %s without growth: %+v", tt.span, tt.ago, g)
		}
	}
	if g := fills(still, &diskGrowth{Span: day, Pace: gb / 2, Held: at}); g != nil {
		t.Errorf("room for 40 days: %+v", g)
	}
}

// Only the same hours of yesterday count, so an upload in the afternoon does not hide what begins in the morning.
func TestOnlyTheSameHoursOfYesterdayCount(t *testing.T) {
	peak := func(hour float64) func(float64) float64 {
		return func(h float64) float64 {
			if h >= hour && h < hour+1 {
				return 38
			}
			return upload(34, 2, 40)(h)
		}
	}
	// That is the price of silence about nightly backups: what goes no higher than yesterday at that time is not told.
	if got := follow(3, peak(10)); got != "full 1d12h" {
		t.Errorf("the same hour of yesterday: %q", got)
	}
	if got := follow(4, func(h float64) float64 { return max(peak(10)(min(h, 30)), upload(58, 2, 40)(h)) }); got != "20m0s +2d11h full 2d12h" {
		t.Errorf("the same hour, two days ago: %q", got)
	}
	if got := follow(3, peak(20)); got != "20m0s +1d11h full 1d12h" {
		t.Errorf("another hour of yesterday: %q", got)
	}
}

// With spans of a day, a backup that is deleted again takes its room all day, until somebody has really made some.
func TestTheRoomThatIsLeft(t *testing.T) {
	long, short := growthSpan{span: day}, growthSpan{span: 2 * time.Hour}
	for name, tt := range map[string]struct {
		used []float64 // of each hour
		want uint64
	}{
		"nothing happens":          {[]float64{60, 60, 60}, 40},
		"a leak":                   {[]float64{60, 62, 64}, 36},
		"after a backup":           {[]float64{60, 90, 90, 61}, 10},
		"during one":               {[]float64{60, 90, 61, 80}, 10},
		"room was made":            {[]float64{60, 90, 61, 50, 51}, 49},
		"room, and a backup since": {[]float64{60, 95, 61, 50, 70, 51}, 30},
		"a little less":            {[]float64{60, 90, 60.2, 59.5, 59.6}, 10},
		"a backup of 31 hours ago": {append([]float64{60, 95}, slices.Repeat([]float64{60}, 31)...), 40},
	} {
		samples := course(time.Hour, tt.used...)
		if got := roomIn(samples, long, false); (got+gb/2)/gb != tt.want {
			t.Errorf("%s: %.1f GB, want %d", name, float64(got)/gb, tt.want)
		}
		if got := roomIn(samples, short, false); got != samples[len(samples)-1].Free {
			t.Errorf("%s, with short spans: %.1f GB", name, float64(got)/gb)
		}
	}
}

func TestSamplesAreThinnedOut(t *testing.T) {
	var samples []diskSample
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for range 6 * 24 * 10 {
		now = now.Add(usageLook)
		samples = keepSamples(samples, diskSample{Time: now})
	}
	if n := len(samples); n < 280 || n > 300 {
		t.Errorf("%d samples", n)
	}
	for _, of := range growthSpans {
		for i := range time.Duration(growthRow + 1) {
			if _, ok := levelAt(samples, now.Add(-i*of.span), false); !ok {
				t.Errorf("none from %s ago", i*of.span)
			}
		}
	}
	if got := keepSamples(samples, diskSample{Time: now.Add(-48 * time.Hour)}); got[len(got)-1].Time.After(now.Add(-48 * time.Hour)) {
		t.Error("samples from the future stay")
	}
}

func TestWhoHasGrown(t *testing.T) {
	from := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	// counts are sizes in GB, by the hours since it began.
	type counts map[int]int64
	record := func(c counts) *usageRecord {
		r := &usageRecord{}
		for h := -24; h < 24; h++ {
			if size, ok := c[h]; ok {
				r.Counts = append(r.Counts, api.SiteCount{Time: from.Add(time.Duration(h) * time.Hour), Files: api.Amount{Bytes: size * gb, Files: size}, Databases: []api.DatabaseUse{{Amount: api.Amount{Bytes: 500 * size * gb}}}})
			}
		}
		return r
	}
	failed := func(c counts) *usageRecord { r := record(c); r.Failed = "x"; return r }
	partial := func(c counts, last bool) *usageRecord {
		r := record(c)
		if n := len(r.Counts) - 1; last {
			r.Counts[n].Unseen = 1
		} else {
			r.Counts[n-1].Late = true
		}
		return r
	}
	say := func(g *api.Growing) string {
		var text []string
		for _, one := range g.By {
			n := one.More / gb
			if g.Files {
				n = one.More
			}
			text = append(text, fmt.Sprintf("%s %d %s-%s", one.Name, n, one.From.Format("15"), one.To.Format("15")))
		}
		if g.MoreBy > 0 {
			text = append(text, fmt.Sprintf("and %d", g.MoreBy))
		}
		for _, d := range g.Unsure {
			text = append(text, "unsure "+d)
		}
		if g.MoreUnsure > 0 {
			text = append(text, fmt.Sprintf("and %d unsure", g.MoreUnsure))
		}
		if g.Open > 0 {
			text = append(text, fmt.Sprintf("open %d", g.Open))
		}
		for _, name := range g.OpenOthers {
			text = append(text, "open "+name)
		}
		return strings.Join(text, ", ")
	}
	files, both := []string{api.UseFiles}, []string{api.UseFiles, api.UseBackups}
	latest := func(before map[string][]api.OtherUse) (all []api.OtherUse) {
		for name, counts := range before {
			last := counts[len(counts)-1]
			last.Name = name
			all = append(all, last)
		}
		return all
	}
	others := map[string][]api.OtherUse{
		api.UseBackups: {{Time: from.Add(-7 * time.Hour), Amount: api.Amount{Bytes: 100 * gb}}, {Time: from.Add(-time.Hour), Amount: api.Amount{Bytes: 150 * gb}}},
		api.UseMariaDB: {{Time: from, Amount: api.Amount{Bytes: gb}}, {Time: from.Add(time.Hour), Amount: api.Amount{Bytes: 90 * gb}}},
	}
	later := map[string][]api.OtherUse{api.UseBackups: append(slices.Clone(others[api.UseBackups]), api.OtherUse{Time: from.Add(time.Hour), Amount: api.Amount{Bytes: 151 * gb}}, api.OtherUse{Time: from.Add(2 * time.Hour), Amount: api.Amount{Bytes: 161 * gb}})}
	for _, tt := range []struct {
		name    string
		grew    uint64
		holds   []string
		records map[string]*usageRecord
		others  map[string][]api.OtherUse
		want    string
	}{
		{"two within the time", 20, files, map[string]*usageRecord{"a.test": record(counts{-6: 1, 1: 3, 3: 10}), "b.test": record(counts{0: 1, 2: 13}), "c.test": record(counts{0: 5, 2: 5})}, nil, "b.test 12 12-14, a.test 7 13-15"},
		{"only one within the time", 20, files, map[string]*usageRecord{"a.test": record(counts{-1: 1, 1: 13})}, nil, "open 1"},
		{"a new site", 20, files, map[string]*usageRecord{"a.test": record(counts{1: 13}), "b.test": record(counts{})}, nil, "open 2"},
		{"less than a tenth", 20, files, map[string]*usageRecord{"a.test": record(counts{0: 1, 1: 2})}, nil, ""},
		{"a tenth", 20, files, map[string]*usageRecord{"a.test": record(counts{0: 1, 1: 3})}, nil, "a.test 2 12-13"},
		{"more than can be named", 40, files, map[string]*usageRecord{"a.test": record(counts{0: 1, 1: 6}), "b.test": record(counts{0: 1, 1: 7}), "c.test": record(counts{0: 1, 1: 8}), "d.test": record(counts{0: 1, 1: 9}), "e.test": record(counts{0: 1, 1: 10})}, nil, "e.test 9 12-13, d.test 8 12-13, c.test 7 12-13, and 2"},
		{"a count that has seen less before", 20, files, map[string]*usageRecord{"a.test": partial(counts{0: 1, 1: 13}, false)}, nil, "open 1"},
		{"one that is not whole now", 20, files, map[string]*usageRecord{"a.test": partial(counts{0: 1, 1: 13}, true)}, nil, "unsure a.test"},
		{"one that has failed", 20, files, map[string]*usageRecord{"a.test": failed(counts{0: 1, 1: 13}), "b.test": failed(nil)}, nil, "unsure a.test, unsure b.test"},
		{"those that failed first", 20, files, map[string]*usageRecord{"a.test": partial(counts{0: 1, 1: 1}, true), "b.test": partial(counts{0: 1, 1: 1}, true), "c.test": partial(counts{0: 1, 1: 1}, true), "d.test": partial(counts{0: 1, 1: 1}, true), "z.test": failed(nil)}, nil, "unsure z.test, unsure a.test, unsure b.test, and 2 unsure"},
		{"another disk", 20, []string{api.UseDatabases}, map[string]*usageRecord{"a.test": record(counts{0: 1, 1: 2}), "b.test": failed(nil), "c.test": failed(counts{0: 1})}, nil, "a.test 500 12-13, unsure b.test, unsure c.test"},
		{"a closed directory, and only databases here", 1000, []string{api.UseDatabases}, map[string]*usageRecord{"a.test": partial(counts{0: 1, 1: 2}, true)}, nil, "a.test 500 12-13"},
		{"backups that were never counted", 20, both, nil, nil, "open backups"},
		{"backups from before", 20, both, nil, others, "open backups"},
		{"backups since", 20, both, nil, later, "backups 10 13-14"},
		{"backups that failed last", 20, both, map[string]*usageRecord{"a.test": partial(counts{0: 1, 1: 1}, true)}, map[string][]api.OtherUse{api.UseBackups: {{}}}, "unsure backups, unsure a.test"},
		{"backups that took too long last", 20, both, nil, map[string][]api.OtherUse{api.UseBackups: append(slices.Clone(later[api.UseBackups]), api.OtherUse{Time: from.Add(3 * time.Hour), AtLeast: true})}, "unsure backups"},
	} {
		records := map[ident.Domain]*usageRecord{}
		for name, r := range tt.records {
			records[domain(t, name)] = r
		}
		g := &diskGrowth{Span: time.Hour, From: from, Used: 60 * gb}
		got := g.explain(api.DiskUse{Disk: api.Disk{Path: "/", Used: (60 + tt.grew) * gb}, Holds: tt.holds}, records, latest(tt.others), tt.others, from.Add(3*time.Hour))
		if say(got) != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, say(got), tt.want)
		}
	}
	// The count of the backups was once ended before it was over.
	cut := map[string][]api.OtherUse{api.UseBackups: {{Time: from, AtLeast: true, Amount: api.Amount{Bytes: gb}}, {Time: from.Add(time.Hour), Amount: api.Amount{Bytes: 90 * gb}}, {Time: from.Add(2 * time.Hour), Amount: api.Amount{Bytes: 95 * gb}}}}
	// It is not known how large the databases of a site are, not even that there are any.
	closed := &usageRecord{Counts: []api.SiteCount{{Time: from, Unknown: []string{api.UseDatabases}}}}
	// Less is used than when it began, so a tenth of the growth would be nothing at all.
	little := func(more int64) map[ident.Domain]*usageRecord {
		return map[ident.Domain]*usageRecord{domain(t, "a.test"): {Counts: []api.SiteCount{{Time: from, Files: api.Amount{Bytes: gb}}, {Time: from.Add(time.Hour), Files: api.Amount{Bytes: gb + more}}}}}
	}
	for name, tt := range map[string]struct {
		used    uint64
		holds   []string
		records map[ident.Domain]*usageRecord
		others  map[string][]api.OtherUse
		want    string
	}{
		"backups that were cut":  {80 * gb, both, nil, cut, "backups 5 13-14"},
		"databases of who knows": {80 * gb, []string{api.UseDatabases}, map[ident.Domain]*usageRecord{domain(t, "a.test"): closed}, nil, "unsure a.test"},
		"next to nothing":        {20 * gb, files, little(4096), nil, ""},
		"after room was made":    {20 * gb, files, little(gb), nil, "a.test 1 12-13"},
	} {
		if got := say((&diskGrowth{From: from, Used: 60 * gb}).explain(api.DiskUse{Disk: api.Disk{Used: tt.used}, Holds: tt.holds}, tt.records, latest(tt.others), tt.others, from.Add(3*time.Hour))); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
	// In files, nothing is about bytes.
	g := &diskGrowth{Files: true, From: from, Used: 100}
	backups := map[string][]api.OtherUse{api.UseBackups: {{Time: from, Amount: api.Amount{Files: 5}}, {Time: from.Add(time.Hour), Amount: api.Amount{Files: 9, Bytes: 7}}}}
	got := g.explain(api.DiskUse{Disk: api.Disk{Used: 1 << 60, Files: 120}, Holds: both}, map[ident.Domain]*usageRecord{domain(t, "a.test"): record(counts{0: 1, 1: 13})}, latest(backups), backups, from.Add(3*time.Hour))
	if say(got) != "a.test 12 12-13, backups 4 12-13" || !got.Files {
		t.Errorf("%q", say(got))
	}
}

// A warning only says something about what can be on its disk. The server has a site with everything, one without a
// database, one that has failed, one that is new and one with a disk of its own.
func TestWhoCanHaveGrownOnEachDisk(t *testing.T) {
	from := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := from.Add(5 * day)
	small := api.Amount{Bytes: gb, Files: 9}
	at := func(ago time.Duration, change func(c *api.SiteCount)) api.SiteCount {
		c := api.SiteCount{Time: now.Add(-ago), Files: small, Temporary: small, Logs: small, Redis: small, Databases: []api.DatabaseUse{{Amount: small}}}
		change(&c)
		return c
	}
	same := func(*api.SiteCount) {}
	bare := func(c *api.SiteCount) { c.Databases, c.Temporary, c.Redis = nil, api.Amount{}, api.Amount{} }
	own := func(c *api.SiteCount) { c.OwnDisk, c.Files.Bytes = true, 70*gb-int64(now.Sub(c.Time)/time.Hour)*gb }
	records := map[ident.Domain]*usageRecord{
		domain(t, "all.test"):    {Counts: []api.SiteCount{at(3*day, same), at(time.Hour, same)}},
		domain(t, "bare.test"):   {Counts: []api.SiteCount{at(3*day, bare), at(time.Hour, bare)}},
		domain(t, "failed.test"): {Counts: []api.SiteCount{at(3*day, same), at(time.Hour, same)}, Failed: "no"},
		domain(t, "new.test"):    {},
		domain(t, "own.test"):    {Counts: []api.SiteCount{at(3*day, own), at(time.Hour, own)}},
	}
	steady := func(name string) []api.OtherUse {
		return []api.OtherUse{{Name: name, Time: now.Add(-3 * day), Amount: small}, {Name: name, Time: now.Add(-time.Hour), Amount: small}}
	}
	before := map[string][]api.OtherUse{api.UseBackups: steady(api.UseBackups), api.UseMariaDB: steady(api.UseMariaDB)}
	others := []api.OtherUse{before[api.UseBackups][1], before[api.UseMariaDB][1]}
	for name, tt := range map[string]struct {
		holds        []string
		steady, open int
		unsure       []string
		openOthers   []string
	}{
		"everything":                {append(slices.Clone(siteParts), api.UseBackups, api.UseMariaDB), 3, 1, []string{"failed.test"}, nil},
		"only the backups":          {[]string{api.UseBackups}, 0, 0, nil, nil},
		"only MariaDB":              {[]string{api.UseDatabases, api.UseMariaDB}, 2, 1, []string{"failed.test"}, nil},
		"only temporary files":      {[]string{api.UseTemporary}, 2, 1, []string{"failed.test"}, nil},
		"only the logs":             {[]string{api.UseLogs}, 3, 1, []string{"failed.test"}, nil},
		"only the files":            {[]string{api.UseFiles}, 2, 1, []string{"failed.test"}, nil}, // not own.test
		"the system, and no more":   {[]string{}, 0, 0, nil, nil},
		"the backups, and the logs": {[]string{api.UseLogs, api.UseBackups}, 3, 1, []string{"failed.test"}, nil},
	} {
		got := (&diskGrowth{Span: day, From: from, Used: 60 * gb}).explain(api.DiskUse{Disk: api.Disk{Used: 80 * gb}, Holds: tt.holds}, records, others, before, now)
		if len(got.By) > 0 || got.Steady != tt.steady || got.Open != tt.open || !slices.Equal(got.Unsure, tt.unsure) || !slices.Equal(got.OpenOthers, tt.openOthers) {
			t.Errorf("%s: %+v", name, got)
		}
		// Whoever was counted two days ago for the last time can have grown since, or have something there now.
		later := (&diskGrowth{Span: day, From: from, Used: 60 * gb}).explain(api.DiskUse{Disk: api.Disk{Used: 80 * gb}, Holds: tt.holds}, records, others, before, now.Add(2*day))
		sites, rest := 0, 0
		if tt.steady > 0 {
			if sites = 4; slices.Equal(tt.holds, []string{api.UseFiles}) {
				sites = 3
			}
		}
		for _, part := range tt.holds {
			if part == api.UseBackups || part == api.UseMariaDB {
				rest++
			}
		}
		if later.Steady != 0 || later.Open != sites || len(later.OpenOthers) != rest {
			t.Errorf("%s, two days later: %+v", name, later)
		}
	}
}

// As soon as a disk begins to fill, the sites are counted, and once more an hour later. Then it is said who it is.
func TestTheAgentSaysWhoFillsTheDisk(t *testing.T) {
	d := newDiskServer(t, "b.test")
	d.used = 60 * gb
	d.count()
	asked := []time.Duration{}
	begin := d.clock
	look := func(grows uint64) {
		if d.asks() {
			asked = append(asked, d.clock.Sub(begin))
		}
		if since := d.usage.now().Asked; !since.IsZero() {
			d.passes(0)
			d.countOthers(t.Context())
		}
		d.clock, d.used = d.clock.Add(usageLook), d.used+grows
	}
	for range 14 {
		look(0) // so that the last count is long ago
	}
	size := 1
	for range 15 {
		d.files = fmt.Sprintf("%d 9 0", size*gb)
		size += 2
		look(2 * gb)
	}
	if len(asked) < 2 {
		t.Fatalf("asked after %s", asked)
	}
	g := d.says().Disks[0].Growing
	if g == nil || len(g.By) != 2 || g.By[0].Name != "a.test" || g.Open != 0 || g.Files || g.Left <= 0 || g.Room != d.says().Disks[0].Free || g.By[0].From.Before(begin) {
		t.Fatalf("%+v, asked after %s", g, asked)
	}
	// A restart of the agent changes nothing about it, and room ends it at once.
	d.usage.state, d.usage.loaded = diskState{}, false
	d.changeDiskState(func(*diskState) {})
	if again := d.says().Disks[0].Growing; again == nil || len(again.By) != 2 {
		t.Errorf("after a restart: %+v", again)
	}
	d.used = 10 * gb
	d.lookAtDisks()
	if g := d.says().Disks[0].Growing; g != nil {
		t.Errorf("after somebody has made room: %+v", g)
	}
	// What a disk has said that is gone for days is forgotten.
	d.changeDiskState(func(s *diskState) {
		s.Samples["/gone"], s.Samples["/empty"] = []diskSample{{Time: d.clock.Add(-diskKept)}}, nil
		s.Samples["/away"] = []diskSample{{Time: d.clock.Add(-time.Hour)}}
	})
	d.lookAtDisks()
	if of := d.usage.state.Samples; len(of) != 3 || of["/away"] == nil {
		t.Errorf("%d disks", len(of))
	}
}

// A disk that is full in some days or weeks is no reason to count everything each hour until then.
func TestASlowDiskIsNoHurry(t *testing.T) {
	for span, hurry := range map[time.Duration]bool{2 * time.Hour: true, 24 * time.Hour: false} {
		d := newDiskServer(t)
		d.used = 80 * gb
		d.changeDiskState(func(s *diskState) {
			s.Used = map[string]uint64{"/": d.used}
			for i := 5; i > 0; i-- {
				used := d.used - uint64(i)*2*gb
				s.Samples = map[string][]diskSample{"/": append(s.Samples["/"], diskSample{Time: d.clock.Add(-time.Duration(i) * span), Used: used, Free: 100*gb - used})}
			}
		})
		asked := d.asks()
		if g := d.says().Disks[0].Growing; g == nil || g.Span != span || asked != hurry {
			t.Errorf("spans of %s: %+v, asked %v", span, g, asked)
		}
	}
}
