package web

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/store"
)

// Anybody can be refused as often as they like, and each refusal is worth an entry of
// the audit log, where it stays for a year at least. So the first ones of every hour get
// entries of their own, and those after them are counted and share one.
const (
	refusalPeriod = time.Hour
	sameRefusals  = 10  // entries for refusals that only differ in time
	allRefusals   = 100 // entries for refusals altogether
)

// refusals decides which of them get an entry. finish has to be called before the panel
// stops, or what was counted since the last sum is lost.
type refusals struct {
	period time.Duration
	write  func(store.AuditEntry)

	mu      sync.Mutex
	end     *time.Timer // ends the present period, nil if there is none
	seen    []*refused  // in the order in which they came, at most allRefusals
	entries int         // written in this period, without the sums
	others  int         // refusals that are not in seen
}

type refused struct {
	entry   store.AuditEntry // without a time
	entries int
	more    int // refusals without an entry
}

// add writes an entry about a refusal or counts it.
func (r *refusals) add(e store.AuditEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.end == nil {
		r.end = time.AfterFunc(r.period, r.finish)
	}
	kind := e
	kind.At = time.Time{}
	i := slices.IndexFunc(r.seen, func(known *refused) bool { return known.entry == kind })
	full := r.entries >= allRefusals
	switch {
	case i < 0 && full:
		r.others++
		return
	case i < 0:
		i = len(r.seen)
		r.seen = append(r.seen, &refused{entry: kind})
	}
	known := r.seen[i]
	if full || known.entries >= sameRefusals {
		known.more++
		return
	}
	known.entries++
	r.entries++
	r.write(e)
}

// flush writes the sums so far, so that they stand before what is recorded next.
func (r *refusals) flush(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sums(now)
}

// finish ends the period, if there is one.
func (r *refusals) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.end != nil {
		r.end.Stop()
	}
	r.sums(time.Now())
	r.end, r.seen, r.entries = nil, nil, 0
}

func (r *refusals) sums(now time.Time) {
	for _, known := range r.seen {
		if known.more > 0 {
			e := known.entry
			e.At, e.Result = now, fmt.Sprintf("%s, %d more times", e.Result, known.more)
			r.write(e)
			known.more = 0
		}
	}
	if r.others > 0 {
		r.write(store.AuditEntry{At: now, Actor: unknownActor, Action: "other refusals", Target: unknownActor, Result: fmt.Sprintf("%d more", r.others)})
		r.others = 0
	}
}
