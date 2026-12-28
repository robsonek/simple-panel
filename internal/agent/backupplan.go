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
	// Unsaid: root has never said anything about these backups.
	Unsaid     bool
	Count      int // of backups
	Oldest     time.Time
	Gone       int // how many go because of the change
	GoneOldest time.Time
	Due        int // how many have expired already, and go as well
	Growth     growth
	Free, Room uint64 // of the disk, and what backups may use of that; only for the place on this server
	Doubt      bool   // it is not certain that the clock of this server is right
	Err        error  // why nothing is known about what is there
}

// growth is how much a repository gets in a day, how much one backup of everything has at most, and of
// how many of the days that are kept until now there is a backup. The first two are 0 if that is not known.
type growth struct {
	daily, whole float64
	days         int
}

// leastSpan is for how long there must have been backups until something can be said about it. A server
// that keeps them for minRetention days always has as many: two nights apart, and those of a night do
// not begin at the same minute.
const leastSpan = 40 * time.Hour

// growthOf looks at the backups of the last days. What the first backup of a site has
// added says nothing about the next ones, and it cannot be told from the oldest one that is left.
func growthOf(snaps []snapshot, now time.Time, days int) growth {
	since := now.AddDate(0, 0, -min(days, 30))
	first, whole := map[string]snapshot{}, map[string]int64{}
	key := func(snap snapshot) string { return snap.Host + " " + snap.Server }
	var recent []snapshot
	dates := map[string]bool{}
	for _, snap := range snaps {
		if snap.Time.After(now) {
			continue
		}
		if before, ok := first[key(snap)]; !ok || snap.Time.Before(before.Time) {
			first[key(snap)] = snap
		}
		if !snap.Time.Before(since) {
			recent = append(recent, snap)
			dates[dayOf(snap.Time)] = true
			whole[key(snap)] = max(whole[key(snap)], snap.Size)
		}
	}
	if len(recent) == 0 {
		return growth{}
	}
	byTime := func(a, b snapshot) int { return a.Time.Compare(b.Time) }
	span := slices.MaxFunc(recent, byTime).Time.Sub(slices.MinFunc(recent, byTime).Time)
	if span < leastSpan {
		return growth{}
	}
	var added float64
	for _, snap := range recent {
		if snap.ID != first[key(snap)].ID {
			added += float64(snap.Added)
		}
	}
	if added == 0 {
		return growth{} // even a backup that finds nothing new adds something, so nobody has noted it
	}
	// A day of which there is no backup any more says nothing.
	found := growth{daily: added / min(span.Hours()/24, float64(len(dates)))}
	for _, size := range whole {
		found.whole += float64(size)
	}
	return found
}

// growthFor is growthOf before the days change. Of the last days there are all backups, however long they were
// kept, but they are few. Of the present and the new days, only some may be there, such as the last one of a
// day or a week, and with them it looks like less than it is. So the number counts that needs more.
func growthFor(snaps []snapshot, now time.Time, before, after int) growth {
	found := growth{}
	for _, days := range []int{minRetention, before, after} {
		if more := growthOf(snaps, now, days); more.daily > found.daily {
			found = more
		}
	}
	days := map[string]bool{}
	since := now.AddDate(0, 0, -min(before, mostDays))
	for _, snap := range snaps {
		if !snap.Time.Before(since) && !snap.Time.After(now) {
			days[dayOf(snap.Time)] = true
		}
	}
	found.days = len(days)
	return found
}

const daysOfWeek, daysOfMonth = 7, 31

// one is what keeping one more backup from so many days before the next one needs at most: what was
// added in between, or all of it.
func (g growth) one(days int) float64 { return min(g.daily*float64(days), g.whole) }

// most is what a place needs at most, on top of what it has, until there are as many days, weeks and
// months.
func (g growth) most(keep keeping) float64 {
	weeks, months := float64(keep.Weeks), float64(keep.Months)
	missing := float64(max(0, keep.Days-g.days)) * g.daily
	each := missing + weeks*g.one(daysOfWeek) + months*g.one(daysOfMonth)
	return min(each, g.daily*max(float64(keep.Days), daysOfWeek*weeks, daysOfMonth*months))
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
	all, err := a.answers()
	unreadable := err != nil
	if unreadable && !change.complete() {
		return nil, damagedRetention(err)
	}
	before := retentions{}
	if !unreadable {
		if before, err = a.retentions(); err != nil && !change.complete() {
			return nil, err
		}
		unreadable = err != nil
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
		return nil, damagedState(err)
	}
	var places []RetentionPlace
	for _, r := range repos {
		place := RetentionPlace{Name: r.place, Now: before.of(r.place), Then: after.of(r.place), KeepsAll: r.appendOnly()}
		if unreadable {
			place.Now = keeping{}
		} else {
			// This comes from the records, before anybody asks the place. If it does not answer, it is the
			// more important that root is asked.
			_, said := before[r.place]
			place.Unsaid, place.Asks = !said, !r.appendOnly() && a.asksByRecords(state, all, r.place)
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
		var total uint64
		if place.Free, total, place.Err = a.space(a.at(localRepository)); place.Err != nil {
			return
		}
		place.Room = place.Free - min(place.Free, reserve(total))
	}
	now := a.now()
	place.Count, place.Growth = len(found.good), growthFor(found.good, now, place.Now.Days, place.Then.Days)
	if len(found.good) > 0 {
		place.Oldest = found.good[0].Time
	}
	if place.KeepsAll {
		return
	}
	if !unreadable {
		var asks bool
		if asks, place.Err = a.needsRetention(state, r, found.good); place.Err != nil {
			return
		}
		place.Asks = place.Asks || asks // the backups tell of other servers, too
	}
	certain, err := a.clockCertain(ctx)
	if err != nil {
		place.Err = err
		return
	}
	place.Doubt = !certain
	due := map[string]bool{} // what goes anyway
	if !place.Asks && !unreadable {
		due = setOf(expired(found.good, present, now, place.Now))
	}
	going := setOf(expired(found.good, present, now, place.Then))
	if r.remote == nil { // the command itself deletes there, and keeps these
		for _, id := range newestOfEach(found.good, now) {
			delete(going, id)
		}
	}
	for _, snap := range found.good { // the oldest first
		switch {
		case !going[snap.ID]:
		case due[snap.ID]:
			place.Due++
		default:
			if place.Gone++; place.Gone == 1 {
				place.GoneOldest = snap.Time
			}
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

func capital(text string) string { return strings.ToUpper(text[:1]) + text[1:] }

func (p RetentionPlace) where() string {
	if p.Name == api.BackupLocal {
		return "on this server"
	}
	return "in the remote place"
}

// Describe says how it is in a place now.
func (p RetentionPlace) Describe() []string {
	title := capital(p.where())
	lines := []string{title + ", backups are kept for " + p.Now.String()}
	switch {
	case p.KeepsAll:
		lines[0] = title + ", this server deletes no backup"
	case p.Asks:
		lines[0] = title + " are backups from before the place was connected, or of another server, and nothing is deleted until you say for how long to keep them"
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
	need := fmt.Sprintf("  Each week to keep one of needs at most about %s, each month %s, and each day more %s", formatSize(uint64(p.Growth.one(daysOfWeek))), formatSize(uint64(p.Growth.one(daysOfMonth))), formatSize(uint64(p.Growth.daily)))
	if p.Name == api.BackupLocal {
		need += fmt.Sprintf(". Backups can use %s more of the disk, which has %s free", formatSize(p.Room), formatSize(p.Free))
	}
	return append(lines, need)
}

// More says what root should know before more days, weeks or months are kept.
func (p RetentionPlace) More() (lines []string) {
	if p.KeepsAll || p.Asks || p.Err != nil || p.Now.Days > 0 && p.Then.Days <= p.Now.Days && p.Then.Weeks <= p.Now.Weeks && p.Then.Months <= p.Now.Months {
		return nil
	}
	if p.Growth.daily == 0 {
		return []string{"How much more space the backups " + p.where() + " will need is not known yet. Look again in some days: sudo simple-panel backup retention"}
	}
	need := p.Growth.most(p.Then)
	lines = []string{fmt.Sprintf("The backups %s will need at most about %s more until there are as many. What was deleted before does not come back", p.where(), formatSize(uint64(need)))}
	if p.Name == api.BackupLocal && need > float64(p.Room) {
		lines = append(lines, fmt.Sprintf("Warning: that may be more than there is. Backups can use %s more of this disk, and then no new one is made on this server. Keep fewer there, with --only local", formatSize(p.Room)))
	}
	return lines
}

// Going says what is deleted in a place because of the change, or returns "" if nothing is.
func (p RetentionPlace) Going() string {
	switch {
	case p.KeepsAll:
		return ""
	case p.Err != nil:
		return "How many backups are deleted " + p.where() + " because of that is not known: " + plain(p.Err)
	case p.Gone+p.Due == 0:
		return ""
	}
	// Until the next backup of everything, there can be new ones that take the place of others.
	least, when := "", "at once"
	if p.Name != api.BackupLocal {
		least, when = "at least ", "with the next backup of everything that succeeds"
		if p.Doubt {
			when += " once the clock of this server is synchronized"
		}
	}
	are := func(n int) string { return map[bool]string{true: "is", false: "are"}[n == 1] }
	if p.Gone == 0 {
		return capital(fmt.Sprintf("%s%s %s %s deleted %s, because of what was kept until now", least, counted(p.Due, "backup"), p.where(), are(p.Due), when)) + p.doubt()
	}
	text := fmt.Sprintf("Because of that, %s%s %s, the oldest from %s, %s deleted %s, for good", least, counted(p.Gone, "backup"), p.where(), p.GoneOldest.UTC().Format("2 Jan 2006"), are(p.Gone), when)
	if p.Due > 0 {
		text += fmt.Sprintf(", and %s more that %s expired already", map[bool]string{true: "one", false: fmt.Sprint(p.Due)}[p.Due == 1], map[bool]string{true: "has", false: "have"}[p.Due == 1])
	}
	return text + p.doubt()
}

// doubt is for the place on this server, where root can delete also while nobody knows whether the clock is right:
// that is needed on a full disk.
func (p RetentionPlace) doubt() string {
	if !p.Doubt || p.Name != api.BackupLocal {
		return ""
	}
	return ". It is not certain that the clock of this server is right, and they are deleted nevertheless"
}

// NeedsAnswer reports whether root has to confirm the change: fewer weeks or months, or the first answer for
// the backups of another server, of which nothing was deleted until now. If a place does not answer and nobody has
// ever said anything about it, that may be such a one. For fewer days nobody is asked: scripts and those who need
// room at once say so.
func (p RetentionPlace) NeedsAnswer() bool {
	fewer := p.Then.Weeks < p.Now.Weeks || p.Then.Months < p.Now.Months || p.Now.Days == 0
	return !p.KeepsAll && (p.Asks || fewer || p.Err != nil && p.Unsaid)
}

// Question is what root has to confirm about this place.
func (p RetentionPlace) Question() string {
	text := fmt.Sprintf("Backups %s are to be kept for %s. ", p.where(), p.Then)
	switch {
	case p.Asks:
		text += "There are backups from before this place was connected, or of another server, and until now none of them was deleted."
		if p.Then.Beyond() == "" {
			text += " If there are weekly or monthly ones among them that are to stay, say so with --weeks N and --months N, or those go too."
		}
	case p.Err != nil && p.Unsaid:
		text += "Nobody has said that before, and it is not known whether there are backups of another server."
	case p.Now.Days == 0:
		text += "What was kept until now is not known, because the file with it cannot be read."
	default:
		text += "Until now it is " + p.Now.String() + "."
	}
	if going := p.Going(); going != "" {
		return text + " " + going + "."
	}
	return text + " None that is there now is deleted because of that."
}

func (c RetentionChange) empty() bool { return c.Days == nil && c.Weeks == nil && c.Months == nil }

// complete reports whether nothing of what was said before matters any more.
func (c RetentionChange) complete() bool {
	return c.Days != nil && c.Weeks != nil && c.Months != nil && c.Only == ""
}

var errNothingSaid = errors.New("say how many days, weeks or months")
