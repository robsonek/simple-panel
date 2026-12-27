package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// What root is told before the time changes for which backups are kept: how many of them would go, and
// how much space more of them may need.

// RetentionPlace is what a change means in one place.
type RetentionPlace struct {
	Name      string
	Now, Then api.BackupKeep // Now has no days if the file cannot be read
	// Asks: there are backups of another server, and nothing expires until root has said for how long to
	// keep them. KeepsAll: this server never deletes anything there.
	Asks, KeepsAll bool
	Count          int // of backups
	Oldest         time.Time
	Gone           int // how many go because of the change
	GoneOldest     time.Time
	Growth         growth
	Free           uint64 // of the disk, only for the place on this server
	Err            error  // why nothing is known about what is there
}

// growth is how much a repository gets in a day, and how much one backup of everything has at most.
// Both are 0 if that is not known.
type growth struct{ daily, whole float64 }

// leastSpan is for how long there must have been backups until something can be said about it.
const leastSpan = 3 * 24 * time.Hour

// growthOf looks at the last days, of which all backups are there. What the first backup of a site has
// added says nothing about the next ones, and it cannot be told from the oldest one that is left.
func growthOf(snaps []snapshot, now time.Time, days int) growth {
	since := now.AddDate(0, 0, -min(days, 30))
	first, last := map[string]snapshot{}, map[string]snapshot{}
	oldest := now
	for _, snap := range snaps {
		if snap.Time.After(now) {
			continue
		}
		key := snap.Host + " " + snap.Server
		if before, ok := first[key]; !ok || snap.Time.Before(before.Time) {
			first[key] = snap
		}
		if before, ok := last[key]; !ok || snap.Time.After(before.Time) {
			last[key] = snap
		}
		if snap.Time.Before(oldest) {
			oldest = snap.Time
		}
	}
	if oldest.Before(since) {
		oldest = since
	}
	if now.Sub(oldest) < leastSpan {
		return growth{}
	}
	var added, whole float64
	for _, snap := range snaps {
		if !snap.Time.Before(since) && !snap.Time.After(now) && snap.ID != first[snap.Host+" "+snap.Server].ID {
			added += float64(snap.Added)
		}
	}
	for _, snap := range last {
		whole += float64(snap.Size)
	}
	if added == 0 {
		return growth{} // even a backup that finds nothing new adds something, so nobody has noted it
	}
	return growth{daily: added / (now.Sub(oldest).Hours() / 24), whole: whole}
}

// one is what keeping one more backup from so many days before the next one needs at most: what was
// added in between, or all of it.
func (g growth) one(days int) float64 { return min(g.daily*float64(days), g.whole) }

// most is what the weeks and months of a place need at most once there are as many.
func (g growth) most(keep keeping) float64 {
	all := float64(keep.Weeks)*g.one(7) + float64(keep.Months)*g.one(30)
	return min(all, g.daily*max(7*float64(keep.Weeks), 30*float64(keep.Months)))
}

// PlanRetention finds out what a change would do, and changes nothing. A change that says nothing only
// asks how it is now.
func (a *Agent) PlanRetention(ctx context.Context, change RetentionChange) ([]RetentionPlace, error) {
	if err := a.backupsReady(); err != nil {
		return nil, err
	}
	release, err := a.usePlaces(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	before, err := a.retentions()
	unreadable := err != nil
	if unreadable && !change.complete() {
		return nil, unreadableRetention(err)
	}
	after := before
	if !change.empty() {
		if after, err = change.after(before); err != nil {
			return nil, err
		}
	}
	repos, err := a.repositoriesAt(change.Only)
	if err != nil {
		return nil, err
	}
	present, err := a.presentSites()
	if err != nil {
		return nil, err
	}
	state, err := a.loadBackupState()
	if err != nil {
		return nil, err
	}
	var places []RetentionPlace
	for _, r := range repos {
		place := RetentionPlace{Name: r.place, Now: before.of(r.place), Then: after.of(r.place), KeepsAll: r.appendOnly()}
		if unreadable {
			place.Now = keeping{}
		}
		a.lookAtPlace(ctx, r, state, present, unreadable, &place)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		places = append(places, place)
	}
	return places, nil
}

func (a *Agent) lookAtPlace(ctx context.Context, r *repository, state *backupState, present func(string) bool, unreadable bool, place *RetentionPlace) {
	var found contents
	if _, place.Err = a.probe(ctx, r); place.Err != nil {
		return
	}
	if found, place.Err = a.contentsOf(ctx, r, ""); place.Err != nil {
		return
	}
	if r.remote == nil {
		if place.Free, _, place.Err = a.space(a.at(localRepository)); place.Err != nil {
			return
		}
	}
	now := a.now()
	place.Count, place.Growth = len(found.good), growthOf(found.good, now, place.Then.Days)
	if len(found.good) > 0 {
		place.Oldest = found.good[0].Time
	}
	if place.KeepsAll {
		return
	}
	if !unreadable {
		if place.Asks, place.Err = a.needsRetention(state, r, found.good); place.Err != nil {
			return
		}
	}
	var going []string // anyway, with the next backup
	if !place.Asks && !unreadable {
		going = expired(found.good, present, now, place.Now)
	}
	for _, id := range expired(found.good, present, now, place.Then) {
		if slices.Contains(going, id) {
			continue
		}
		place.Gone++
		i := slices.IndexFunc(found.good, func(s snapshot) bool { return s.ID == id })
		if at := found.good[i].Time; place.GoneOldest.IsZero() || at.Before(place.GoneOldest) {
			place.GoneOldest = at
		}
	}
}

// presentSites returns a function that reports whether a site is on this server.
func (a *Agent) presentSites() (func(host string) bool, error) {
	domains, err := a.siteDomains()
	return func(host string) bool {
		return slices.ContainsFunc(domains, func(d ident.Domain) bool { return d.String() == host })
	}, err
}

func (p RetentionPlace) where() string {
	if p.Name == api.BackupLocal {
		return "on this server"
	}
	return "in the remote place"
}

// Describe says how it is in a place now.
func (p RetentionPlace) Describe() []string {
	title := strings.ToUpper(p.where()[:1]) + p.where()[1:]
	lines := []string{title + ", backups are kept for " + p.Now.String()}
	switch {
	case p.KeepsAll:
		lines[0] = title + ", this server deletes no backup"
	case p.Asks:
		lines[0] = title + " are backups of another server, and nothing is deleted until you say for how long to keep them"
	}
	if p.Err != nil {
		return append(lines, "  What is there is not known: "+plain(p.Err))
	}
	if p.Count == 0 {
		lines = append(lines, "  There is none yet")
	} else {
		lines = append(lines, fmt.Sprintf("  There are %d, the oldest from %s", p.Count, p.Oldest.UTC().Format("2 Jan 2006")))
	}
	if p.KeepsAll {
		return lines
	}
	if p.Growth.daily == 0 {
		return append(lines, "  How much space weekly and monthly ones would need can be said once there are backups of some days")
	}
	need := fmt.Sprintf("  Each week to keep one of needs at most about %s, and each month %s", formatSize(uint64(p.Growth.one(7))), formatSize(uint64(p.Growth.one(30))))
	if p.Name == api.BackupLocal {
		need += fmt.Sprintf(". The disk has %s free", formatSize(p.Free))
	}
	return append(lines, need)
}

// More says what root should know before more weeks or months are kept.
func (p RetentionPlace) More() (lines []string) {
	if p.KeepsAll || p.Then.Weeks <= p.Now.Weeks && p.Then.Months <= p.Now.Months {
		return nil
	}
	if p.Growth.daily == 0 {
		return []string{"How much space the weekly and monthly backups " + p.where() + " will need is not known yet. Look again in some days: sudo simple-panel backup retention"}
	}
	need := p.Growth.most(p.Then)
	lines = []string{fmt.Sprintf("The weekly and monthly backups %s will need at most about %s once there are as many. What was deleted before does not come back", p.where(), formatSize(uint64(need)))}
	if p.Name == api.BackupLocal && need > float64(p.Free) {
		lines = append(lines, fmt.Sprintf("Warning: the disk has only %s free. Once it is full, no new backup is made on this server. Keep fewer there, with --only local", formatSize(p.Free)))
	}
	return lines
}

// RetentionQuestion is what root has to confirm before fewer weekly or monthly backups are kept, or "" if
// that is not so. For fewer days nobody is asked: scripts and those who need room at once say so.
func RetentionQuestion(places []RetentionPlace) string {
	var all []string
	for _, p := range places {
		if p.Now.Days > 0 && p.Then.Weeks >= p.Now.Weeks && p.Then.Months >= p.Now.Months || p.KeepsAll {
			continue
		}
		when := "at once"
		if p.Name != api.BackupLocal {
			when = "with the next backup of everything"
		}
		was := p.Now.String()
		if p.Now.Days == 0 {
			was = "a time that is not known, because the file with it cannot be read"
		}
		text := fmt.Sprintf("Backups %s are to be kept for %s. Until now it is %s. ", p.where(), p.Then, was)
		switch {
		case p.Err != nil:
			text += "How many are deleted because of that is not known: " + plain(p.Err)
		case p.Gone == 0:
			text += "None that is there now is deleted because of that."
		default:
			text += fmt.Sprintf("Because of that, %s, the oldest from %s, %s deleted %s, for good.", counted(p.Gone, "backup"), p.GoneOldest.UTC().Format("2 Jan 2006"), map[bool]string{true: "is", false: "are"}[p.Gone == 1], when)
		}
		all = append(all, text)
	}
	return strings.Join(all, "\n")
}

// unreadableRetention says how to write the file anew. What it had is not taken for none, or all
// weekly and monthly backups would go.
func unreadableRetention(err error) error {
	return fmt.Errorf("%w. To write it anew, say everything: sudo simple-panel backup retention --days N --weeks N --months N, with 0 for no weekly or monthly backups", err)
}

func (c RetentionChange) empty() bool { return c.Days == nil && c.Weeks == nil && c.Months == nil }

// complete reports whether nothing of what was said before matters any more.
func (c RetentionChange) complete() bool {
	return c.Days != nil && c.Weeks != nil && c.Months != nil && c.Only == ""
}

var errNothingSaid = errors.New("say how many days, weeks or months")
