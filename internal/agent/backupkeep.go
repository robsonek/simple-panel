package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const timedatectl = "/usr/bin/timedatectl"

// clockSkew is how far the clocks of two servers may be apart, or that of one before and
// after it is synchronized, without anybody having to care.
const clockSkew = 10 * time.Minute

// keeping says how many backups of each site stay, see expired. It has at least minRetention days, and is the same for every
// place.
type keeping = api.BackupKeep

// usualRetention is what the first setup writes down. Later a missing file means that nobody knows what root has said.
var usualRetention = keeping{Days: 14, Weeks: 8, Months: 12}

var retentionText = regexp.MustCompile(`^(\d+) days (\d+) weeks (\d+) months\n$`)

// retention returns how many backups are kept. What cannot be read exactly is an error, and nothing expires.
func (a *Agent) retention() (keep keeping, err error) {
	data, err := os.ReadFile(a.at(retentionPath))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return keep, err
	}
	err = nil // without a file there are no numbers in it
	parts := retentionText.FindSubmatch(data)
	for i, number := range []*int{&keep.Days, &keep.Weeks, &keep.Months} {
		if parts != nil && err == nil {
			*number, err = strconv.Atoi(string(parts[i+1]))
		}
	}
	if parts == nil || err != nil || keep.Days < minRetention {
		return keeping{}, fmt.Errorf("%s is missing or damaged, so no old backup is deleted. To write it anew, say everything: sudo simple-panel backup retention --days N --weeks N --months N, with 0 for no weekly or monthly backups", retentionPath)
	}
	return keep, nil
}

func (a *Agent) saveRetention(keep keeping) error {
	return a.writeFile(file{path: retentionPath, data: fmt.Appendf(nil, "%d days %d weeks %d months\n", keep.Days, keep.Weeks, keep.Months), mode: 0o600})
}

// repositoryAt returns the ID of the repository that a place has, or "" if there is none.
func (a *Agent) repositoryAt(place string) (string, error) {
	state, err := a.loadBackupState()
	id := ""
	if err == nil {
		id = state.place(place).Repository
	}
	if place == api.BackupRemote {
		r := a.remoteRepository()
		if r == nil {
			return "", nil
		}
		id = r.id // the settings are changed first and the state after that
	}
	if id != "" {
		return id, nil
	}
	return "", errors.Join(errors.New("it is not known which repository is in this place now"), err)
}

// noteEarlier notes that a repository with backups is about to be connected, in place of the one with the ID before ("" if that says
// nothing): nothing
// expires there until root has said how many are to be kept. It comes before the place is changed, so that a power cut in
// between changes nothing about that.
func (a *Agent) noteEarlier(r *repository, before string, snaps []snapshot) error {
	if len(snaps) == 0 || r.id == before {
		return nil
	}
	return a.changeNotes(r, func(n *repositoryNotes) { n.Elsewhere, n.Answered = true, false })
}

// expired returns the IDs of the snapshots that are not kept any longer. Of each site these
// stay:
//
//   - all from the last days before its newest snapshot, and
//   - the newest of each of the last days, weeks and months that have one.
//
// Days count from the newest snapshot, as with the option --keep-within of restic: if the
// backups of a site stop, for whatever reason, the old ones stay. Above all that is so for the
// sites of a server that was lost, on the one that replaces it. The second rule is for the
// moment in which they start again: the new one may have nothing but the damage, and must not
// push out all others at once.
//
// As with the options --keep-daily, --keep-weekly and --keep-monthly of restic, the present day,
// week and month count, and one without any backup does not. So each new one takes the place of at
// most one old one. The newest of a week that is over stays its newest, whatever comes after it: the
// next night there is only what this one has left, and it must come to the same. So an expiry that is
// cut off leaves the rest to the next one, as long as the backup that was made for the deletion of a site
// goes last, see forgetExpired: without it, what is left looks like the backups of a site that was lost,
// and stays for ever.
//
// Only a site that somebody has deleted gets no new ones on purpose, so there all go in the
// end, also those of weeks and months: once the backup that was made for the deletion is older
// than the days. Until then the same rules hold as for any other site, because the deletion may
// have been a mistake, or that of a site which somebody has created by hand on a new server, with
// nothing in it but the name of the lost one. The panel's own snapshots count for each server by
// itself.
//
// For a snapshot that has everything, only others that have everything are newer ones. So the
// last one with a database that MariaDB has lost stays until somebody restores or deletes it.
func expired(snaps []snapshot, present func(host string) bool, now time.Time, keep keeping) []string {
	if keep.Days < minRetention {
		return nil // no such number was ever said, so it is a mistake
	}
	type group struct {
		host, server string
		complete     bool // only those that have everything
	}
	type span struct {
		of   group
		unit int // of periods
	}
	type period struct {
		count int
		name  func(time.Time) string
	}
	periods := slices.DeleteFunc([]period{{keep.Days, dayOf}, {keep.Weeks, weekOf}, {keep.Months, monthOf}}, func(p period) bool { return p.count <= 0 })
	newest := map[group]snapshot{}
	best := map[span]map[string]snapshot{} // by the name of the period
	for _, snap := range snaps {
		// One from the future was made with a wrong clock. It would make all others look
		// old.
		if snap.Time.After(now) {
			continue
		}
		groups := []group{{snap.Host, snap.Server, false}}
		if !snap.Lacking {
			groups = append(groups, group{snap.Host, snap.Server, true})
		}
		for _, of := range groups {
			if !snap.Time.Before(newest[of].Time) {
				newest[of] = snap
			}
		}
		for unit, period := range periods {
			name := period.name(snap.Time)
			for _, of := range groups {
				in := span{of, unit}
				if best[in] == nil {
					best[in] = map[string]snapshot{}
				}
				if other, ok := best[in][name]; !ok || preferred(snap, other) {
					best[in][name] = snap
				}
			}
		}
	}
	days := min(keep.Days, mostDays)
	oldest := now.AddDate(0, 0, -days)
	gone := func(snap snapshot) bool { // together with all others of its site
		last := newest[group{snap.Host, snap.Server, false}]
		return last.deleted() && last.Time.Before(oldest) && !present(snap.Host)
	}
	kept := map[string]bool{}
	for in, byName := range best {
		last := slices.SortedFunc(maps.Values(byName), func(a, b snapshot) int { return b.Time.Compare(a.Time) })
		for _, snap := range last[:min(len(last), periods[in.unit].count)] {
			kept[snap.ID] = true
		}
	}
	var ids []string
	for _, snap := range snaps {
		end := newest[group{snap.Host, snap.Server, !snap.Lacking}].Time
		if gone(snap) && !snap.Time.After(now) || snap.Time.Before(end.AddDate(0, 0, -days)) && !kept[snap.ID] {
			ids = append(ids, snap.ID)
		}
	}
	return ids
}

// mostDays is for ever, and still a time that can be computed.
const mostDays = 100 * 366

// These name the day, week or month of a backup. All are those of UTC, so that a server that moves to
// another time zone does not count some twice. A week begins on Monday.
func dayOf(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func weekOf(t time.Time) string {
	year, week := t.UTC().ISOWeek()
	return fmt.Sprintf("%d-W%d", year, week)
}

func monthOf(t time.Time) string { return t.UTC().Format("2006-01") }

// preferred reports whether a snapshot is a better one to go back to than another. What a
// restore has saved before it began is the state that somebody wanted to get rid of.
func preferred(snap, other snapshot) bool {
	if a, b := snap.Reason == api.BackupBeforeRestore, other.Reason == api.BackupBeforeRestore; a != b {
		return b
	}
	return snap.Time.After(other.Time)
}

// notExpiring is why nothing expires at present. That is for the user, but no reason to call
// the backups bad.
type notExpiring struct{ why string }

func (e *notExpiring) Error() string { return e.why }

// noRetention is why nothing expires in a place that waits, see needsRetention.
const noRetention = "there are backups from before this place was connected, of another server, or from a time when nothing was to be deleted there. Nothing is deleted there until you say how many are to be kept. Once all sites are back, run: sudo simple-panel backup retention --days N --weeks N --months N. It says how many go before it deletes them. If another server never deleted anything in the remote place, run \"sudo simple-panel backup setup\" again with --append-only"

// waits reports whether nothing expires in a repository until root has said how many backups are to be kept: they were there
// before the place was connected or this server was allowed to delete there, or a run has found some of another server.
func (s *backupState) waits(place, id string) bool {
	return s.notes(&repository{place: place, id: id}).Elsewhere
}

// needsRetention is waits for somebody who has read the repository.
func (a *Agent) needsRetention(state *backupState, r *repository, snaps []snapshot) bool {
	own := a.serverID()
	return state.waits(r.place, r.id) || !state.notes(r).Answered && slices.ContainsFunc(snaps, func(snap snapshot) bool { return snap.Host == panelHost && snap.Server != "" && snap.Server != own })
}

// clockCertain reports whether the clock is synchronized. If nobody can tell, it is not certain. The error is only
// that of the context.
func (a *Agent) clockCertain(ctx context.Context) (bool, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: timedatectl, Args: []string{"show", "--property=NTPSynchronized", "--value"}})
	return err == nil && strings.TrimSpace(res.Stdout) == "yes", ctx.Err()
}

// checkClock finds out whether the time of this server can be trusted. With a clock that is
// wrong, a backup looks like the newest or the oldest one and is neither.
func (a *Agent) checkClock(ctx context.Context, r *repository, snaps []snapshot, misdated []string) error {
	if certain, err := a.clockCertain(ctx); err != nil {
		return err
	} else if !certain {
		return &notExpiring{fmt.Sprintf("the clock of this server is not synchronized with the internet, so its time (%s) may be wrong. Until that is solved, no old backup is deleted by itself. To have a program set it, run: sudo simple-panel setup", backupTime(a.now()))}
	}
	keep, err := a.retention()
	if err != nil {
		return err
	}
	command := fmt.Sprintf("sudo simple-panel backup retention --days %d", keep.Days) // which changes nothing about what is kept
	if future := fromTheFuture(snaps, a.now(), misdated); len(future) > 0 {
		last := slices.MaxFunc(future, func(a, b snapshot) int { return a.Time.Compare(b.Time) })
		have := map[bool]string{true: "has", false: "have"}[len(future) == 1]
		return &notExpiring{fmt.Sprintf("%[1]s in %[2]s %[6]s a time in the future, the last one %[3]s. Either the clock of this server is wrong now, or it was wrong then. Until that is clear, no old backup is deleted by itself. If it is really %[4]s now, run: %[5]s", counted(len(future), "backup"), r.title(), backupTime(last.Time), backupTime(a.now()), command, have)}
	}
	return nil
}

func fromTheFuture(snaps []snapshot, now time.Time, except []string) []snapshot {
	return slices.DeleteFunc(slices.Clone(snaps), func(snap snapshot) bool {
		return !snap.Time.After(now.Add(clockSkew)) || slices.Contains(except, snap.ID)
	})
}

// afterPause reports whether the last backup before this run is older than backups are kept.
// Either the server was off for that long, or its clock is far ahead now. The next run knows:
// in the first case it comes soon after this one.
func afterPause(snaps []snapshot, began time.Time, days int) bool {
	var last time.Time
	for _, snap := range snaps {
		if snap.Time.Before(began) && snap.Time.After(last) {
			last = snap.Time
		}
	}
	return !last.IsZero() && last.Before(began.AddDate(0, 0, -min(days, mostDays)))
}

// expire removes the snapshots that are older than root wants to keep them, and once
// a day their data. began is when the run began that has just made new ones.
func (a *Agent) expire(ctx context.Context, r *repository, began time.Time, p rpc.Progress) error {
	// Somebody else at work there would make forget wait and then fail.
	if err := a.clearLocks(ctx, r); err != nil {
		return err
	}
	keep, err := a.retention()
	if err != nil {
		return err
	}
	state, err := a.loadBackupState()
	if err != nil {
		return err
	}
	place := state.place(r.place)
	found, err := a.contentsOf(ctx, r, "")
	if err != nil {
		return err
	}
	// This comes first: root solves the problem with the clock by giving the number of days.
	if a.needsRetention(state, r, found.good) {
		p("Nothing expires, about " + r.title() + ": " + noRetention)
		return a.changeNotes(r, func(n *repositoryNotes) { n.Elsewhere = !n.Answered }) // root can have answered just now
	}
	if err := a.checkClock(ctx, r, found.good, place.Misdated); err != nil {
		return err
	}
	paused := afterPause(found.good, began, keep.Days) && !place.Paused
	if paused != place.Paused {
		if err := a.changePlace(r, func(_ *backupState, place *placeState) error {
			place.Paused = paused
			return nil
		}); err != nil {
			return err
		}
	}
	if paused {
		p("There was no backup in " + r.title() + " for more than " + strconv.Itoa(keep.Days) + " days, so nothing expires this time")
		return nil
	}
	if err := a.forgetExpired(ctx, r, found, nil, p); err != nil {
		return err
	}
	since := pruneEvery
	for _, site := range place.Sites {
		if site.Slow && r.remote != nil {
			since = unfinishedPrune
		}
	}
	if since == unfinishedPrune && place.Pruned.IsZero() {
		// The place is new, so the time begins now.
		return a.changePlace(r, func(_ *backupState, place *placeState) error {
			place.Pruned = a.now()
			return nil
		})
	}
	if a.now().Sub(place.Pruned) < since {
		return nil
	}
	return a.prune(ctx, r, true)
}

// forgetExpired deletes the snapshots that have expired.
func (a *Agent) forgetExpired(ctx context.Context, r *repository, found contents, once *keeping, p rpc.Progress) error {
	if err := a.forgetIncomplete(ctx, r, found); err != nil {
		return err
	}
	// Root may have changed the number since this run has begun, because something is wrong.
	release, err := a.acquireWithin(ctx, expiryLock, repositoryLockWait)
	if err != nil {
		return fmt.Errorf("the time for which backups are kept is being changed: %w", err)
	}
	defer release()
	at, err := a.retention()
	if once != nil {
		at, err = *once, nil
	}
	if err != nil {
		return err
	}
	// From here to the end nobody reads a backup. A restore has the lock of its site before it looks for one,
	// so either it is seen here, or it finds what is left after this.
	unlock, err := a.lockRepository(ctx, r, syscall.LOCK_EX, repositoryLockWait)
	if err != nil {
		return err
	}
	defer unlock()
	never := func(string) bool { return false }
	busy := a.busySites(found.good, expired(found.good, never, a.now(), at), p)
	// Only now: a restore that has ended before that look has brought its site back.
	present, err := a.presentSites()
	if err != nil {
		return err
	}
	// Those of deletions go last, in a call of their own. If restic is ended in the middle, what is
	// left must not look like the backups of a site that was lost, which stay for ever.
	old := setOf(expired(found.good, present, a.now(), at))
	var rest, deletions []string
	for _, snap := range found.good {
		switch {
		case !old[snap.ID] || busy[snap.Host]:
		case snap.deleted():
			deletions = append(deletions, snap.ID)
		default:
			rest = append(rest, snap.ID)
		}
	}
	if len(rest)+len(deletions) == 0 {
		return nil
	}
	p("Removing " + counted(len(rest)+len(deletions), "expired backup") + " from " + r.title())
	if err := a.forgetLocked(ctx, r, rest); err != nil {
		return err
	}
	return a.forgetLocked(ctx, r, deletions)
}

func setOf(ids []string) map[string]bool {
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// busySites returns the sites, of those that these backups are from, with which something is going on, such as
// a restore from one of them: it reads the settings, the databases and the files one after the other, and fails
// if the backup goes in between. The next expiry comes to the same about them.
func (a *Agent) busySites(snaps []snapshot, ids []string, p rpc.Progress) map[string]bool {
	busy, of := map[string]bool{}, setOf(ids)
	for _, snap := range snaps {
		if _, known := busy[snap.Host]; known || !of[snap.ID] {
			continue
		}
		busy[snap.Host] = false
		domain, err := ident.ParseDomain(snap.Host)
		if err != nil {
			continue // that of the panel, and nothing else works with it
		}
		held, err := a.isHeld(siteLock(domain))
		if err != nil {
			slog.Warn("cannot tell whether a site is being restored, so its backups stay for now", "site", domain.String(), "error", err)
		} else if held {
			p("The expired backups of " + a.called(domain) + " stay for now, because it is being restored, backed up or deleted")
		}
		busy[snap.Host] = held || err != nil
	}
	return busy
}

// leastRepack is what has to be free above the reserve for a prune to copy anything.
const leastRepack = 100 << 20

// roomToRepack returns how much a prune may copy in the local repository.
func (a *Agent) roomToRepack() (uint64, error) {
	free, total, err := a.space(a.at(localRepository))
	if err != nil {
		return 0, err
	}
	room := free - min(free, reserve(total))
	if room < leastRepack {
		return 0, nil
	}
	return room, nil
}

// prune deletes the data that no snapshot needs any more. Some of it is in one file with data
// that is needed. If thorough is set, restic copies that into new files, until no more than a
// tenth is unused. It deletes the old files only at the end, so on this server it may copy
// only as much as there is room above the reserve; the next prune goes on with the rest.
func (a *Agent) prune(ctx context.Context, r *repository, thorough bool) error {
	release, err := a.lockRepository(ctx, r, syscall.LOCK_EX, repositoryLockWait)
	if err != nil {
		return err
	}
	defer release()
	args := []string{"prune", "--max-unused", "10%"}
	if r.remote == nil {
		room, err := a.roomToRepack()
		if err != nil {
			return err
		}
		if thorough && room > 0 {
			args = append(args, "--max-repack-size", strconv.FormatUint(room, 10))
		} else {
			args[2] = "unlimited"
		}
	}
	if _, err := a.restic(ctx, r, checkTimeout, args...); err != nil {
		return err
	}
	return a.changePlace(r, func(_ *backupState, place *placeState) error {
		place.Pruned = a.now()
		return nil
	})
}

// RetentionChange says what is to be kept from now on. What is nil stays as it is, so nobody who
// changes the days, for example because of a full disk or a wrong clock, ends the weeks and months by
// that.
//
// Once is for a full disk: what these numbers do not keep goes now, from this server alone. The numbers for the nights, and what
// is in the remote place, stay as they are.
type RetentionChange struct {
	Days, Weeks, Months *int
	Once                bool
}

func (c RetentionChange) empty() bool { return c.Days == nil && c.Weeks == nil && c.Months == nil }

// after returns what is kept once root has said that.
func (c RetentionChange) after(keep keeping) (keeping, error) {
	switch {
	case c.empty():
		return keep, errors.New("say how many days, weeks or months")
	case c.Days != nil && *c.Days < minRetention:
		return keep, fmt.Errorf("backups must be kept for at least %d days", minRetention)
	case c.Days != nil && *c.Days > mostDays:
		return keep, fmt.Errorf("backups can be kept for at most %d days", mostDays)
	case c.Weeks != nil && *c.Weeks < 0, c.Months != nil && *c.Months < 0:
		return keep, errors.New("the weeks and months cannot be less than 0")
	}
	for number, said := range map[*int]*int{&keep.Days: c.Days, &keep.Weeks: c.Weeks, &keep.Months: c.Months} {
		if said != nil {
			*number = *said
		}
	}
	return keep, nil
}

// change returns what is kept now and after a change. If the file cannot be read, before is empty, and all has to be said,
// and for good.
func (a *Agent) change(c RetentionChange) (before, after keeping, err error) {
	if before, err = a.retention(); err != nil && (c.Once || c.Days == nil || c.Weeks == nil || c.Months == nil) {
		return before, after, err
	}
	after, err = c.after(before)
	return before, after, err
}

// damagedState is for root, who says how many backups are kept while the records about them cannot be read.
func damagedState(err error) error {
	return fmt.Errorf("the records about the backups cannot be read, so nothing was changed. The setup makes new ones, so run it and try again: sudo simple-panel setup: %w", err)
}

// SetRetention sets for how long backups are kept, and removes at once from this server
// what is older now. The backups of everything do that only after a new one has succeeded,
// which never happens on a disk that is too full. Here root asks for it. Only the command
// of root calls it.
func (a *Agent) SetRetention(ctx context.Context, change RetentionChange, p rpc.Progress) error {
	if _, err := change.after(usualRetention); err != nil {
		return err // before anything waits
	}
	release, err := a.usePlaces(ctx)
	if err != nil {
		return err
	}
	defer release()
	repos, err := a.repositories()
	if err != nil {
		return err
	}
	var once *keeping
	if change.Once {
		_, keep, err := a.change(change)
		if err != nil {
			return err
		}
		once, repos = &keep, onThisServer(repos)
		p("For how long backups are kept stays as it is, and so does what is in a remote place")
	} else if err := a.writeRetention(ctx, change, repos, p); err != nil {
		return err
	}
	var errs []error
	for _, r := range repos {
		if err := a.applyRetention(ctx, r, once, p); err != nil {
			if r.remote != nil {
				// The next backup of everything does the same.
				p("Warning: what is in the remote repository was not looked at: " + plain(err))
				continue
			}
			errs = append(errs, fmt.Errorf("older backups on this server could not be removed: %w", err))
		}
	}
	return errors.Join(errs...)
}

func onThisServer(repos []*repository) []*repository {
	return slices.DeleteFunc(repos, func(r *repository) bool { return r.remote != nil })
}

// writeRetention waits until nothing is deleted any more by the previous numbers.
func (a *Agent) writeRetention(ctx context.Context, change RetentionChange, repos []*repository, p rpc.Progress) error {
	release, err := a.acquireWithin(ctx, expiryLock, time.Second)
	if err != nil && ctx.Err() == nil {
		p("Waiting until a backup has deleted what is older than the present number of days")
		release, err = a.acquireWithin(ctx, expiryLock, siteLockWait)
	}
	if err != nil {
		return fmt.Errorf("nothing was changed, because a backup deletes old ones right now; run this again: %w", err)
	}
	defer release()
	before, after, err := a.change(change)
	if err != nil {
		return err
	}
	if _, err := a.loadBackupState(); err != nil {
		return damagedState(err)
	}
	if err := a.saveRetention(after); err != nil {
		return err
	}
	for _, r := range repos {
		if r.id == "" || r.appendOnly() {
			continue // nothing was ever saved there, or root was not asked about it because nothing goes
		}
		if err := a.changeNotes(r, func(n *repositoryNotes) { n.Elsewhere, n.Answered = false, true }); err != nil {
			return err
		}
	}
	text := "From now on, backups are kept for " + after.String()
	if before.Days > 0 && before != after {
		text += ". It was " + before.String()
	}
	p(text)
	return nil
}

// applyRetention removes from the local repository what has expired. In all places it notes
// which snapshots are from the future: root has read that and says that the clock is right.
func (a *Agent) applyRetention(ctx context.Context, r *repository, once *keeping, p rpc.Progress) error {
	if _, err := a.probe(ctx, r); err != nil {
		return err
	}
	found, err := a.contentsOf(ctx, r, "")
	if err != nil {
		return err
	}
	var misdated []string
	for _, snap := range fromTheFuture(found.good, a.now(), nil) {
		misdated = append(misdated, snap.ID)
	}
	if len(misdated) > 0 {
		p(fmt.Sprintf("Backups in %s with a time in the future: %d. They stay until then and do not count for the others", r.title(), len(misdated)))
	}
	why := ""
	if !r.appendOnly() {
		err := a.checkClock(ctx, r, found.good, misdated)
		if _, ok := errors.AsType[*notExpiring](err); err != nil && !ok {
			return err
		} else if ok {
			why = err.Error()
			text := "Warning, about " + r.title() + ": " + why
			if r.remote == nil {
				text += ". What has expired by these numbers is deleted now nevertheless, because you have asked for it"
			}
			p(text)
		}
	}
	if err := a.changePlace(r, func(_ *backupState, place *placeState) error {
		place.Misdated, place.ExpiryError = misdated, why
		return nil
	}); err != nil {
		return err
	}
	if r.remote != nil {
		if !r.appendOnly() && why == "" {
			p("What is older in the remote repository goes after the next backup of everything that succeeds")
		}
		return nil
	}

	if err := a.clearLocks(ctx, r); err != nil {
		return err
	}
	before, _, err := a.space(a.at(localRepository))
	if err != nil {
		return err
	}
	if err := a.forgetExpired(ctx, r, found, once, p); err != nil {
		return err
	}
	p("Removing the data that no backup needs any more")
	// This writes next to nothing. Then there may be room for the thorough way.
	if err := a.prune(ctx, r, false); err != nil {
		return err
	}
	if room, err := a.roomToRepack(); err != nil {
		return err
	} else if room > 0 {
		if err := a.prune(ctx, r, true); err != nil {
			return err
		}
	}
	if err := a.refreshSnapshots(ctx, r); err != nil {
		return err
	}
	after, _, err := a.space(a.at(localRepository))
	if err != nil {
		return err
	}
	p(fmt.Sprintf("That has freed %s. The disk with the backups has %s free now", formatSize(after-min(before, after)), formatSize(after)))
	if err := a.roomFor(r); err != nil {
		p("Warning: that is still too little for a new backup on this server. " + strings.ToUpper(err.Error()[:1]) + err.Error()[1:])
		keep, err := a.retention()
		if once != nil {
			keep, err = *once, nil
		}
		if err == nil && keep.Beyond() != "" {
			// With the days of this run: without them, those that it has not stored would count.
			p(fmt.Sprintf("The weekly and monthly backups have stayed. To delete those as well, run: sudo simple-panel backup retention --days %d --weeks 0 --months 0 --once", keep.Days))
		}
	}
	return nil
}
