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
}

// world makes the reports of a server in which things go wrong and right again at random.
type world struct {
	r       *rand.Rand
	aspects []*aspect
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
	add("", "/", is("disk-full", status.Warning), is("disk-full", status.Danger))
	add("", "", is("reboot-needed", status.Warning))
	for i := range sites {
		site := fmt.Sprintf("s%d.test", i)
		for j := range programs {
			add(site, fmt.Sprintf("p%d", j), is("program-broken", status.Danger), is("program-paused", status.Warning), is("program-stopped", status.Danger))
		}
		add(site, "main", is("redis-almost", status.Warning), is("redis-full", status.Danger), is("redis-down", status.Danger))
		add(site, "", is("certificate-ends", status.Warning), is("certificate-expired", status.Danger))
	}
	return w
}

// passes goes on by five minutes.
func (w *world) passes() {
	for _, a := range w.aspects {
		if a.left--; a.left >= 0 && !w.calm {
			continue
		}
		// Moments, half hours, and days.
		a.left = []int{1, 3, 8, 40, 300}[w.r.IntN(5)]
		if a.now = nil; !w.calm && w.r.IntN(3) > 0 {
			a.now = &a.can[w.r.IntN(len(a.can))]
		}
	}
	if w.r.IntN(12) == 0 || w.calm {
		clear(w.hidden)
		if !w.calm && w.r.IntN(2) == 0 {
			w.hidden[w.aspects[w.r.IntN(len(w.aspects))].site] = true
		}
	}
}

func (w *world) report() status.Report {
	var r status.Report
	at := map[string]int{}
	for _, a := range w.aspects {
		if a.now == nil || w.hidden[a.site] || w.hidden[""] {
			continue
		}
		p := *a.now
		p.Site = a.site
		group := p.Key + p.Level + p.Site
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
		p.Title = fmt.Sprintf("%s %s: %s.", p.Key, p.Site, strings.Join(p.Names, ", "))
	}
	for site := range w.hidden {
		r.Skipped = append(r.Skipped, status.Missing{Site: site, What: "x", Keys: slices.Collect(maps.Keys(status.Keys))})
	}
	return r
}

// is reports whether the same is wrong right now, or something that takes its place, whether a report says so or not.
func (w *world) is(t *thing) bool {
	return slices.ContainsFunc(w.aspects, func(a *aspect) bool {
		return a.site == t.Site && a.name == t.Name && a.now != nil && (a.now.Key == t.Key || Becomes(t.Key, a.now.Key))
	})
}

// Whatever happens in whatever order: all that somebody was told of is told as over in the end, once, and never while it
// is still there. That also holds if the mail server refuses mails for a while, if the server restarts, if so many mails
// go out that a limit is reached, and if there is more than the memory takes. And once the mail server takes mails again,
// nobody hears for long that none go out.
func TestRandomEverythingEnds(t *testing.T) {
	for _, size := range []struct{ sites, programs int }{{0, 0}, {1, 3}, {6, 4}, {45, 28}} {
		t.Run(fmt.Sprintf("%d sites with %d programs", size.sites, size.programs), func(t *testing.T) {
			looks, usual := 2000, 3
			if size.sites > 10 { // each look takes long
				looks, usual = 200, 1
			}
			randomtest.Each(t, usual, 1, func(t *testing.T, seed uint64) {
				walkAtRandom(t, newWorld(rand.New(rand.NewPCG(seed, 0)), size.sites, size.programs), looks, size.sites > 10)
			})
		})
	}
}

// walkAtRandom goes through a world, with more in it than there is room for if full is set.
func walkAtRandom(t *testing.T, world *world, looks int, full bool) {
	t.Helper()
	w := newWalk(t)
	most := 0
	open := map[string]bool{} // what was told and not yet that it is over
	works, mails, ends := 0, 0, 0
	// So long that every limit has room again, for what is over at the same time as well.
	for look := range looks + 9*24*12 {
		if world.calm = look >= looks; world.calm {
			w.refuses = false
		} else if world.r.IntN(60) == 0 {
			w.refuses = world.r.IntN(2) == 0
		}
		if !world.calm && world.r.IntN(400) == 0 {
			w.at = Moment{fmt.Sprint("start ", look), time.Minute}
		}
		world.passes()
		w.last = news{}
		said := w.look(world.report())
		most = max(most, len(w.m.Things))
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
		// If a site has more than there is room for, one of several programs stands for the others.
		id := func(t *thing) string {
			if full {
				return t.Key + " " + t.Site
			}
			return t.Key + " " + t.Site + " " + t.Name
		}
		for _, thing := range w.last.told {
			open[id(thing)] = true
		}
		over := map[string]bool{}
		for _, thing := range w.last.told {
			if thing.Over { // told as over at the same time
				over[id(thing)] = true
			}
		}
		for _, thing := range w.last.gone {
			ends++
			if !open[id(thing)] {
				t.Fatalf("look %d: %s is told as over, and nobody was told of it: %s", look, id(thing), said)
			}
			if world.is(thing) {
				t.Fatalf("look %d: %s is told as over, and is there: %s", look, id(thing), said)
			}
			if !slices.ContainsFunc(w.last.Gone, func(e Entry) bool {
				return e.Site == thing.Site && strings.HasPrefix(e.Title, thing.Key+" ") && (thing.Name == "" || strings.Contains(e.Title, " "+thing.Name))
			}) {
				t.Fatalf("look %d: no line says that %s is over: %s", look, id(thing), said)
			}
			over[id(thing)] = true
		}
		for id := range over {
			if !full || !slices.ContainsFunc(w.m.Things, func(t thing) bool { return t.Open && t.Key+" "+t.Site == id }) {
				delete(open, id)
			}
		}
	}
	if len(open) > 0 {
		t.Errorf("nobody was told that this is over: %q", slices.Sorted(maps.Keys(open)))
	}
	if i := slices.IndexFunc(w.m.Things, func(t thing) bool { return t.Open || t.Here || t.Owed }); i >= 0 {
		t.Errorf("it still waits for %+v", w.m.Things[i])
	}
	if mails == 0 || ends == 0 || full != (most == mostThings) {
		t.Errorf("%d mails, %d ends, %d things", mails, ends, most)
	}
}
