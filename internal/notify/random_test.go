package notify

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/status"
)

// aspect is something of which one thing at most can be wrong at a time. All of its problems have the same name, and can
// take the place of each other.
type aspect struct {
	site, name string
	can        []status.Problem // without a name
	now        *status.Problem  // or nil if all is well
	left       int              // looks until something about it changes
	whole      bool             // it is a place, and no site can be saved there
}

// world makes the reports of a server in which things go wrong and right again at random.
type world struct {
	r       *rand.Rand
	aspects []*aspect
	steady  bool            // everything stays as it is, but that no place is broken and all sites can be looked at
	calm    bool            // nothing goes wrong any more
	hidden  map[string]bool // sites that are being changed; "" is the whole server
}

func newWorld(r *rand.Rand, sites, programs int) *world {
	w := &world{r: r, hidden: map[string]bool{}}
	is := func(key, level string) status.Problem { return status.Problem{Key: key, Level: level} }
	add := func(site, name string, can ...status.Problem) {
		w.aspects = append(w.aspects, &aspect{site: site, name: name, can: can})
	}
	for _, name := range []string{"mariadb", "nginx", "cron"} {
		add("", name, is("service-down", status.Danger), is("service-off", status.Warning), is("service-missing", status.Danger))
	}
	add("", "local", is("backup-failed", status.Danger), is("backup-old", status.Danger))
	add("", "/", is("disk-full", status.Warning), is("disk-full", status.Danger), is("disk-growing", status.Warning), is("disk-growing", status.Danger))
	add("", "", is("reboot-needed", status.Warning))
	for i := range sites {
		site := fmt.Sprintf("s%d.test", i)
		for j := range programs {
			add(site, fmt.Sprintf("p%d", j), is("program-broken", status.Danger), is("program-paused", status.Warning), is("program-stopped", status.Danger))
		}
		add(site, "main", is("redis-almost", status.Warning), is("redis-full", status.Danger), is("redis-down", status.Danger))
		add(site, "", is("certificate-ends", status.Warning), is("certificate-expired", status.Danger))
		add("", site, is("backup-failed", status.Warning), is("backup-failed", status.Danger), is("backup-lacks", status.Warning)) // which is about the server
	}
	return w
}

// newWorldOfBackups has many sites whose backups fail.
func newWorldOfBackups(r *rand.Rand, sites int) *world {
	w := newWorld(r, 0, 0)
	for i := range sites {
		w.aspects = append(w.aspects, &aspect{name: fmt.Sprintf("s%d.test", i), can: []status.Problem{{Key: "backup-failed", Level: status.Warning}, {Key: "backup-failed", Level: status.Danger}, {Key: "backup-lacks", Level: status.Warning}}})
	}
	return w
}

// newWorldOfSingles has many sites with a few different warnings each, so that no two of them are about the same.
func newWorldOfSingles(r *rand.Rand, sites int) *world {
	w := newWorld(r, 0, 0)
	for i := range sites {
		for _, key := range []string{"php-old", "certificate-ends", "redis-almost"} {
			can := []status.Problem{{Key: key, Level: status.Warning}}
			if i%3 == 0 { // more of them than there is room for dangers alone
				can = []status.Problem{{Key: "site-damaged", Level: status.Danger}}
			}
			w.aspects = append(w.aspects, &aspect{site: fmt.Sprintf("s%d.test", i), name: key, can: can})
		}
	}
	return w
}

// passes goes on by five minutes.
func (w *world) passes() {
	if w.steady {
		clear(w.hidden)
		w.place().now = nil
		return
	}
	for _, a := range w.aspects {
		if a.left--; a.left >= 0 && !w.calm {
			continue
		}
		// Moments, half hours, and days.
		a.left = []int{1, 3, 8, 40, 300}[w.r.IntN(5)]
		if a.now = nil; !w.calm && w.r.IntN(3) > 0 {
			a.now, a.whole = &a.can[w.r.IntN(len(a.can))], w.r.IntN(2) == 0
		}
	}
	if w.r.IntN(12) == 0 || w.calm {
		clear(w.hidden)
		if !w.calm && w.r.IntN(2) == 0 {
			w.hidden[w.aspects[w.r.IntN(len(w.aspects))].site] = true
		}
	}
}

func (w *world) place() *aspect {
	return w.aspects[slices.IndexFunc(w.aspects, func(a *aspect) bool { return a.name == "local" })]
}

func (w *world) report() status.Report {
	var r status.Report
	at := map[string]int{}
	for _, a := range w.aspects {
		if a.now == nil || w.hidden[a.site] || w.hidden[""] {
			continue
		}
		p, group := *a.now, ""
		if a.site == "" && strings.HasSuffix(a.name, ".test") {
			// If no site can be saved in a place, those that have failed there are only among the names of its warning.
			if place := w.place(); place.now != nil && place.whole {
				p = *place.now
			} else {
				group = "sites "
			}
		}
		p.Site = a.site
		group += p.Key + p.Level + p.Site
		i, known := at[group]
		if !known {
			i = len(r.Problems)
			at[group] = i
			r.Problems = append(r.Problems, p)
		}
		r.Problems[i].Names = append(slices.Clone(r.Problems[i].Names), a.name)
	}
	for i := range r.Problems {
		p := &r.Problems[i]
		if p.Title = fmt.Sprintf("%s %s: %s.", p.Key, p.Site, p.Names[0]); len(p.Names) > 1 { // as the panel writes them
			p.Title, p.Text = fmt.Sprintf("%s %s: %d of them", p.Key, p.Site, len(p.Names)), "These are "+strings.Join(p.Names, ", ")+"."
		}
	}
	for site := range w.hidden {
		r.Skipped = append(r.Skipped, status.Missing{Site: site, What: "x", Keys: slices.Collect(maps.Keys(status.Keys))})
	}
	return r
}

// now returns the IDs of all that is wrong right now, whether a report says so or not.
func (w *world) now() map[[3]string]bool {
	all := map[[3]string]bool{}
	for _, a := range w.aspects {
		if a.now != nil {
			all[[3]string{a.now.Key, a.site, mark(a.name)}] = true
		}
	}
	return all
}

// levels returns how bad each of them is.
func (w *world) levels() map[[3]string]string {
	all := map[[3]string]string{}
	for _, a := range w.aspects {
		if a.now != nil {
			all[[3]string{a.now.Key, a.site, mark(a.name)}] = a.now.Level
		}
	}
	return all
}

// Whatever happens in whatever order: all that somebody was told of is told as over in the end, once, and never while it
// is still there. Before that it is only told as new again if it was gone in between, or got worse. That also holds if
// the mail server refuses mails for a while, if the server restarts, if so many mails go out that a limit is reached, and
// if there is more than the memory takes. What stays is told, as bad as it is. And once the mail server takes mails again, nobody hears for long that none go
// out.
func TestRandomEverythingEnds(t *testing.T) {
	for name, tt := range map[string]struct {
		world        func(*rand.Rand) *world
		looks, usual int
		full         bool
	}{
		"only the server":        {func(r *rand.Rand) *world { return newWorld(r, 0, 0) }, 2000, 3, false},
		"one site":               {func(r *rand.Rand) *world { return newWorld(r, 1, 3) }, 2000, 3, false},
		"some sites":             {func(r *rand.Rand) *world { return newWorld(r, 6, 4) }, 2000, 3, false},
		"many backups":           {func(r *rand.Rand) *world { return newWorldOfBackups(r, 120) }, 2000, 2, false},
		"too many programs":      {func(r *rand.Rand) *world { return newWorld(r, 45, 28) }, 120, 1, true},
		"too many single things": {func(r *rand.Rand) *world { return newWorldOfSingles(r, 600) }, 150, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			randomtest.Each(t, tt.usual, 1, func(t *testing.T, seed uint64) {
				walkAtRandom(t, tt.world(rand.New(rand.NewPCG(seed, 0))), tt.looks, tt.full)
			})
		})
	}
}

// told is what somebody was told of, and not yet that it is over.
type told struct {
	level  string
	absent int  // looks without it, one after the other
	gone   bool // it was gone since, for long enough
}

// walkAtRandom goes through a world, with more in it than there is room for if full is set.
func walkAtRandom(t *testing.T, world *world, looks int, full bool) {
	t.Helper()
	w := newWalk(t)
	open := map[[3]string]*told{}
	alone := map[[3]string]bool{} // it was a problem of its own since it was last over, and not only one of a place
	works, mails, ends, most, later := 0, 0, 0, 0, 0
	// So long that every limit has room again, for what is over at the same time as well.
	steady := 3 * 24 * 12
	if full { // some of it waits for room then
		steady = 0
	}
	for look := range looks + steady + 9*24*12 {
		if world.steady, world.calm = look >= looks && look < looks+steady, look >= looks+steady; look == looks+steady && !full {
			// Nothing has changed for three days: somebody was told of all of it, and how bad it is.
			for id, level := range world.levels() {
				if one := open[id]; one == nil || level == status.Danger && one.level != level {
					t.Errorf("look %d: nobody was told of %q, a %s: %+v", look, id, level, one)
				}
			}
		}
		if world.steady || world.calm {
			w.refuses = false
		} else if world.r.IntN(60) == 0 {
			w.refuses = world.r.IntN(2) == 0
		}
		if look < looks && world.r.IntN(400) == 0 {
			w.at = Moment{fmt.Sprint("start ", look), time.Minute}
		}
		world.passes()
		now := world.now()
		whole := world.place().now != nil && world.place().whole
		for id := range now {
			alone[id] = alone[id] || !whole
		}
		for id, one := range open {
			if one.absent++; now[id] {
				one.absent = 0
			}
			one.gone = one.gone || one.absent >= 3
		}
		w.last, w.fresh, w.over = news{}, nil, nil
		said := w.look(world.report())
		ofSites := newRoom(w.m.Things).ofSites
		if most = max(most, ofSites); ofSites > mostOfSites || len(w.m.Things)-ofSites > mostOfServer {
			t.Fatalf("look %d: %d things of sites and %d others", look, ofSites, len(w.m.Things)-ofSites)
		}
		if works++; w.refuses {
			works = 0
		}
		if works > 14 && w.m.Failing != nil { // the longest pause is an hour
			t.Fatalf("look %d: it still says that no mails go out: %+v", look, w.m.Failing)
		}
		if said == "" || said == "refused" {
			continue
		}
		mails++
		later += w.last.moreNew + w.last.moreGone
		levels := map[[3]string]string{}
		for _, thing := range w.last.told {
			levels[thing.id()] = thing.Level
			if one := open[thing.id()]; one != nil && !slices.Contains(w.fresh, thing.id()) { // told once more with another name
				one.level = thing.Level
			}
		}
		for _, id := range w.fresh {
			if one := open[id]; one != nil && !one.gone && (one.level != status.Warning || levels[id] != status.Danger) {
				t.Fatalf("look %d: %q is told as new again: %s", look, id, said)
			}
			if whole && (id[0] == "backup-failed" || id[0] == "backup-lacks") && id[2] != mark("local") && !alone[id] {
				t.Fatalf("look %d: that no site can be saved in a place counts as told of the site %q: %s", look, id, said)
			}
			open[id] = &told{level: levels[id]}
		}
		for _, id := range w.over {
			ends++
			if open[id] == nil {
				t.Fatalf("look %d: %q is told as over, and nobody was told of it: %s", look, id, said)
			}
			if now[id] || slices.ContainsFunc(turnsInto[id[0]], func(key string) bool { return now[[3]string{key, id[1], id[2]}] }) {
				t.Fatalf("look %d: %q is told as over, and is there: %s", look, id, said)
			}
			delete(open, id)
			delete(alone, id)
		}
	}
	for id := range open {
		t.Errorf("nobody was told that this is over: %q", id)
	}
	if i := slices.IndexFunc(w.m.Things, func(t thing) bool { return t.Open || t.Here || t.Owed }); i >= 0 {
		t.Errorf("it still waits for %+v", w.m.Things[i])
	}
	if full && later == 0 {
		t.Error("each mail had room for everything")
	}
	if mails == 0 || ends == 0 || full != (most >= mostOfSites-forDangers) {
		t.Errorf("%d mails, %d ends, %d things of sites", mails, ends, most)
	}
}
