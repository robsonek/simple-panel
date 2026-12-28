package agent

import (
	"cmp"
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

// keeping says how many backups of each site stay in a place, see expired. It has at least
// minRetention days.
type keeping = api.BackupKeep

// retentions are what root has said about the backups that the places have now, by the names of the places. One
// that is missing has the usual number, or nothing expires there: see needsRetention.
type retentions map[string]keeping

func (all retentions) of(place string) keeping {
	if keep, said := all[place]; said {
		return keep
	}
	return keeping{Days: defaultRetention}
}

// answer is what the file has about a place. It belongs to the repository for which root has given it: another one can
// take its place, and the first one can come back.
type answer struct {
	keep keeping
	said bool
	// of is the ID of the repository that this is about, or noRepository. It is only there if the place has had
	// another one since; if it is empty, the answer is about the one that is there.
	of string
	// waits: nobody has said anything about the backups that are there, and they were there before.
	waits bool
}

// answers has both places, or is empty if there is no file.
type answers map[string]answer

// noRepository stands for an answer that was given while the place had none.
const noRepository = "none"

// counts reports whether root has said this about a repository.
func (x answer) counts(id string) bool { return x.said && (x.of == "" || x.of == id) }

// waitsIn reports whether nothing may expire in a repository, because what root has said is about another one.
func (x answer) waitsIn(id string) bool { return x.waits || x.said && !x.counts(id) }

// asks reports whether nothing may expire in a repository of a place until root has said for how long to keep the
// backups there. elsewhere is whether another server has made some of them.
func (all answers) asks(place, id string, elsewhere bool) bool {
	x := all[place]
	return x.waitsIn(id) || !x.said && elsewhere
}

// keptIn returns what is kept in a repository that does not ask.
func (all answers) keptIn(r *repository) keeping {
	if x := all[r.place]; x.counts(r.id) {
		return x.keep
	}
	return keeping{Days: defaultRetention}
}

var retentionLine = regexp.MustCompile(`^(local|remote) (?:(not said)|(waits)|(\d+) days(?: (\d+) weeks)?(?: (\d+) months)?(?: for ([0-9a-f]{64}|` + noRepository + `))?)$`)

// retentions returns what root has said about the backups that the places have now.
func (a *Agent) retentions() (retentions, error) {
	all, err := a.answers()
	if err != nil {
		return nil, err
	}
	keeps := retentions{}
	for place, x := range all {
		id := ""
		if x.of != "" {
			if id, err = a.repositoryAt(place); err != nil {
				return nil, unknownRepository(place, err)
			}
		}
		if x.counts(id) {
			keeps[place] = x.keep
		}
	}
	return keeps, nil
}

// damagedState is for root, who says for how long backups are kept while the records about them cannot be read.
func damagedState(err error) error {
	return fmt.Errorf("the records about the backups cannot be read, so nothing was changed. The setup makes new ones, so run it and try again: sudo simple-panel setup: %w", err)
}

// unknownRepository says what to do if an answer cannot be compared with what is in the place. Whoever then says the
// days alone would lose the weeks and months without a word.
func unknownRepository(place string, err error) error {
	return fmt.Errorf("the numbers that %s has for %s are about one repository, and it cannot be told whether it is the one that is there, because %s is damaged or new. Nothing was changed. The setup puts that right, so run it and try again: sudo simple-panel setup: %w", retentionPath, place, backupStatePath, err)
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

// answers reads the file. As long as both places keep backups for the same days and for nothing else, it has
// only that number, as in all versions up to 0.4. Otherwise it has a line for each place, also for one about
// which nothing was said: if a line is missing, the file is damaged, and the usual number is not what it had. Those
// versions refuse such lines. That is on purpose: after a step back to one of them, the first night would delete
// all weekly and monthly backups for good if it could read the days alone. So it deletes nothing, and says that
// it cannot read the file.
func (a *Agent) answers() (answers, error) {
	data, err := os.ReadFile(a.at(retentionPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	wrong := fmt.Errorf("%s is damaged: it has neither a number of days from %d on nor a whole line for each place, such as \"local 14 days\" and \"remote 14 days 8 weeks 12 months\". To write it anew, say everything: sudo simple-panel backup retention --days N --weeks N --months N, with 0 for no weekly or monthly backups", retentionPath, minRetention)
	text := strings.TrimSpace(string(data))
	if days, err := strconv.Atoi(text); err == nil {
		if days < minRetention {
			return nil, wrong
		}
		x := answer{said: true, keep: keeping{Days: days}}
		return answers{api.BackupLocal: x, api.BackupRemote: x}, nil
	}
	if !strings.HasSuffix(string(data), "\n") {
		return nil, wrong // its end may be missing, and with it the weeks or months
	}
	all := answers{}
	for line := range strings.Lines(text) {
		parts := retentionLine.FindStringSubmatch(strings.TrimSpace(line))
		if parts == nil {
			return nil, wrong
		}
		x := answer{said: parts[4] != "", waits: parts[3] != "", of: parts[7]}
		for i, number := range []*int{&x.keep.Days, &x.keep.Weeks, &x.keep.Months} {
			if digits := parts[4+i]; digits != "" {
				if *number, err = strconv.Atoi(digits); err != nil { // it is too large
					return nil, wrong
				}
			}
		}
		if _, twice := all[parts[1]]; twice || x.said && x.keep.Days < minRetention {
			return nil, wrong
		}
		all[parts[1]] = x
	}
	if len(all) != 2 {
		return nil, wrong
	}
	return all, nil
}

// format is what the file has.
func (all answers) format() []byte {
	local, remote := all[api.BackupLocal], all[api.BackupRemote]
	if local == remote && local.said && local.of == "" && local.keep.Beyond() == "" {
		return fmt.Appendf(nil, "%d\n", local.keep.Days)
	}
	var text []byte
	for _, place := range []string{api.BackupLocal, api.BackupRemote} {
		x := all[place]
		switch {
		case x.waits:
			text = fmt.Appendf(text, "%s waits\n", place)
			continue
		case !x.said:
			text = fmt.Appendf(text, "%s not said\n", place)
			continue
		}
		text = fmt.Appendf(text, "%s %d days", place, x.keep.Days)
		if x.keep.Weeks > 0 {
			text = fmt.Appendf(text, " %d weeks", x.keep.Weeks)
		}
		if x.keep.Months > 0 {
			text = fmt.Appendf(text, " %d months", x.keep.Months)
		}
		if x.of != "" {
			text = fmt.Appendf(text, " for %s", x.of)
		}
		text = append(text, '\n')
	}
	return text
}

// damagedRetention says that nothing is done with a file that cannot be read, whose error says how to write it anew.
// What it had is not taken for none, or all weekly and monthly backups would go.
func damagedRetention(err error) error {
	return fmt.Errorf("%w. Until it is right, no old backup is deleted and this changes nothing", err)
}

// changeAnswer changes what the file has about a place. The caller holds placesLock exclusively, so nobody expires
// anything or says something new meanwhile.
func (a *Agent) changeAnswer(place string, change func(answer) answer) error {
	all, err := a.answers()
	if err != nil {
		return fmt.Errorf("%w. Then run this again", damagedRetention(err))
	}
	before := all[place]
	after := change(before)
	if after == before {
		return nil
	}
	if all == nil {
		all = answers{}
	}
	all[place] = after
	return a.writeFile(file{path: retentionPath, data: all.format(), mode: 0o600})
}

// bindAnswer notes for which repository of a place root has given the present answer, because another one with
// these backups takes its place. That one then waits, unless the answer was about it. It comes before the place
// is changed: if the server loses power in between, the answer still counts for the one that is there. before is
// the ID of that one, or "".
func (a *Agent) bindAnswer(r *repository, before string, snaps []snapshot) error {
	if len(snaps) == 0 || r.id == before {
		return nil
	}
	return a.changeAnswer(r.place, func(x answer) answer {
		switch {
		case !x.said:
			x.waits = true
		case x.of == "":
			x.of = cmp.Or(before, noRepository)
		}
		return x
	})
}

// freeAnswer has the last answer count for a repository without any backups, which has nothing to lose. It comes
// after the place was changed, or the answer would count for the one before.
func (a *Agent) freeAnswer(r *repository, snaps []snapshot) error {
	if len(snaps) > 0 {
		return nil
	}
	return a.changeAnswer(r.place, func(x answer) answer { return answer{keep: x.keep, said: x.said} })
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
	// Most servers keep nothing for weeks and months, and then nothing is looked up for them.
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

// noRetention is why nothing expires in a place with the backups of another server.
const noRetention = "there are backups from before this place was connected, or of another server, and nobody has said for how many days those are to be kept. Nothing is deleted until you say so. Once all sites are back, run: sudo simple-panel backup retention --days N. What is older than N days is then deleted for good, so take a large number if you are not sure. If another server has kept weekly and monthly backups there, add --weeks N and --months N, or those are deleted too. If another server never deleted anything in the remote place, run \"sudo simple-panel backup setup\" again with --append-only"

// madeElsewhere reports whether another server has made backups in a place: they were there when it
// was connected, or have the ID of another one.
func (a *Agent) madeElsewhere(state *backupState, r *repository, snaps []snapshot) bool {
	own := a.serverID()
	return state.notes(r).Elsewhere || slices.ContainsFunc(snaps, func(snap snapshot) bool { return snap.Host == panelHost && snap.Server != "" && snap.Server != own })
}

// waitsForRetention reports whether this is noRetention, also in the words of the versions up to 0.4.
func waitsForRetention(why string) bool {
	return why == noRetention || strings.HasPrefix(why, "there are backups of another server, and this one does not know")
}

// elsewhereNote says for how long the backups are kept that a place had before, or returns "" if there are
// none.
func (a *Agent) elsewhereNote(r *repository, snaps []snapshot) (string, error) {
	state, err := a.loadBackupState()
	if err != nil {
		return "", err
	}
	if asks, err := a.needsRetention(state, r, snaps); err != nil || asks {
		return "About " + r.title() + ": " + noRetention, err
	}
	if !a.madeElsewhere(state, r, snaps) {
		return "", nil
	}
	keeps, err := a.retentions()
	return fmt.Sprintf("About %s: there are backups of another server. This one keeps backups for %s, which counts for them as well: the next backup of everything deletes older ones for good. To keep them for longer, run before that: sudo simple-panel backup retention --days N, with --weeks N and --months N for one of each of the last weeks and months", r.title(), keeps.of(r.place)), err
}

// needsRetention reports whether nothing may expire in a repository until root has said for how long to keep the
// backups there: they were there before the place was connected, or are of another server. The number of a lost
// server is on no other, and the usual one may be less. An answer about the repository that the place had before is
// none about this one.
func (a *Agent) needsRetention(state *backupState, r *repository, snaps []snapshot) (bool, error) {
	all, err := a.answers()
	if err != nil {
		return false, err
	}
	return all.asks(r.place, r.id, a.madeElsewhere(state, r, snaps)), nil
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
		return &notExpiring{fmt.Sprintf("the clock of this server is not synchronized with the internet, so its time (%s) may be wrong. Until that is solved, no old backup is deleted by itself. This solves it: sudo simple-panel server clock", backupTime(a.now()))}
	}
	keeps, err := a.retentions()
	if err != nil {
		return err
	}
	// The answer changes nothing about what is kept, also if the places differ.
	command := fmt.Sprintf("sudo simple-panel backup retention --days %d", keeps.of(r.place).Days)
	if _, said := keeps[r.place]; !said {
		// Whoever runs this decides for all places, and one of them may have older backups of another
		// server.
		command = "sudo simple-panel backup retention --days N, where N is for how many days backups are to be kept from then on, in every place"
	} else if len(keeps) < 2 || keeps[api.BackupLocal].Days != keeps[api.BackupRemote].Days {
		command = fmt.Sprintf("sudo simple-panel backup retention --days %d --only %s", keeps.of(r.place).Days, r.place)
	}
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
	all, err := a.answers()
	if err != nil {
		return err
	}
	days := all.keptIn(r).Days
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
	if asks, err := a.needsRetention(state, r, found.good); err != nil {
		return err
	} else if asks {
		return &notExpiring{noRetention}
	}
	if err := a.checkClock(ctx, r, found.good, place.Misdated); err != nil {
		return err
	}
	paused := afterPause(found.good, began, days) && !place.Paused
	if paused != place.Paused {
		if err := a.changePlace(r, func(_ *backupState, place *placeState) error {
			place.Paused = paused
			return nil
		}); err != nil {
			return err
		}
	}
	if paused {
		p("There was no backup in " + r.title() + " for more than " + strconv.Itoa(days) + " days, so nothing expires this time")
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

// forgetExpired deletes the snapshots that have expired, except those in keep.
func (a *Agent) forgetExpired(ctx context.Context, r *repository, found contents, keep []string, p rpc.Progress) error {
	if err := a.forgetIncomplete(ctx, r, found); err != nil {
		return err
	}
	// Root may have changed the number since this run has begun, because something is wrong.
	release, err := a.acquireWithin(ctx, expiryLock, repositoryLockWait)
	if err != nil {
		return fmt.Errorf("the time for which backups are kept is being changed: %w", err)
	}
	defer release()
	all, err := a.answers()
	if err != nil {
		return err
	}
	// Nothing is said by what the caller has seen: this decides what goes for good.
	state, err := a.loadBackupState()
	if err != nil {
		return err
	}
	if asks, err := a.needsRetention(state, r, found.good); err != nil {
		return err
	} else if asks {
		return &notExpiring{noRetention}
	}
	// From here to the end nobody reads a backup. A restore has the lock of its site before it looks for one,
	// so either it is seen here, or it finds what is left after this.
	unlock, err := a.lockRepository(ctx, r, syscall.LOCK_EX, repositoryLockWait)
	if err != nil {
		return err
	}
	defer unlock()
	at := all.keptIn(r)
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
		case !old[snap.ID] || slices.Contains(keep, snap.ID) || busy[snap.Host]:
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

// newestOfEach returns the newest backup of each site, which root never deletes by a number.
func newestOfEach(snaps []snapshot, now time.Time) (ids []string) {
	last := map[string]snapshot{}
	for _, snap := range snaps {
		if !snap.Time.After(now) && !snap.Time.Before(last[snap.Host].Time) {
			last[snap.Host] = snap
		}
	}
	for _, snap := range last {
		ids = append(ids, snap.ID)
	}
	return ids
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
			p("The expired backups of " + domain.String() + " stay for now, because it is being restored, backed up or deleted")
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
type RetentionChange struct {
	Days, Weeks, Months *int
	Only                string // api.BackupLocal, api.BackupRemote, or "" for both
}

// places are those that it is about.
func (c RetentionChange) places() []string {
	if c.Only != "" {
		return []string{c.Only}
	}
	return []string{api.BackupLocal, api.BackupRemote}
}

// after returns what is kept once root has said that.
func (c RetentionChange) after(before retentions) (retentions, error) {
	switch {
	case c.empty():
		return nil, errNothingSaid
	case c.Days != nil && *c.Days < minRetention:
		return nil, fmt.Errorf("backups must be kept for at least %d days", minRetention)
	case c.Days != nil && *c.Days > mostDays:
		return nil, fmt.Errorf("backups can be kept for at most %d days", mostDays)
	case c.Weeks != nil && *c.Weeks < 0, c.Months != nil && *c.Months < 0:
		return nil, errors.New("the weeks and months cannot be less than 0")
	}
	after := retentions{}
	maps.Copy(after, before)
	for _, place := range c.places() {
		if _, said := before[place]; !said && c.Days == nil {
			// The usual number may be less than what a lost server has kept.
			return nil, fmt.Errorf("nobody has said yet for how many days backups are kept %s, so say that as well, with --days N. On a server that has no backups of another one, it is %d until then", RetentionPlace{Name: place}.where(), defaultRetention)
		}
		keep := before.of(place)
		for number, said := range map[*int]*int{&keep.Days: c.Days, &keep.Weeks: c.Weeks, &keep.Months: c.Months} {
			if said != nil {
				*number = *said
			}
		}
		after[place] = keep
	}
	return after, nil
}

// SetRetention sets for how long backups are kept, and removes at once from this server
// what is older now. The backups of everything do that only after a new one has succeeded,
// which never happens on a disk that is too full. Here root asks for it, and the newest
// backup of every site stays in any case. Only the command of root calls it.
func (a *Agent) SetRetention(ctx context.Context, change RetentionChange, p rpc.Progress) error {
	if _, err := change.after(nil); err != nil && change.Days != nil {
		return err // before anything waits
	}
	release, err := a.usePlaces(ctx)
	if err != nil {
		return err
	}
	defer release()
	repos, err := a.repositoriesAt(change.Only)
	if err != nil {
		return err
	}
	if err := a.writeRetention(ctx, change, p); err != nil {
		return err
	}
	var errs []error
	for _, r := range repos {
		if err := a.applyRetention(ctx, r, p); err != nil {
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

// writeRetention waits until nothing is deleted any more by the previous numbers.
func (a *Agent) writeRetention(ctx context.Context, change RetentionChange, p rpc.Progress) error {
	release, err := a.acquireWithin(ctx, expiryLock, time.Second)
	if err != nil && ctx.Err() == nil {
		p("Waiting until a backup has deleted what is older than the present number of days")
		release, err = a.acquireWithin(ctx, expiryLock, siteLockWait)
	}
	if err != nil {
		return fmt.Errorf("nothing was changed, because a backup deletes old ones right now; run this again: %w", err)
	}
	defer release()
	all, err := a.answers()
	if err != nil {
		if !change.complete() {
			return damagedRetention(err)
		}
		all = nil
	}
	known := err == nil
	before := retentions{}
	if known {
		if before, err = a.retentions(); err != nil && !change.complete() {
			return err
		}
		known = err == nil
	}
	after, err := change.after(before)
	if err != nil {
		return err
	}
	asked, err := a.asking(all, change.places())
	if err != nil {
		return err
	}
	if all == nil {
		all = answers{}
	}
	for _, place := range change.places() {
		all[place] = answer{keep: after[place], said: true}
	}
	if err := a.writeFile(file{path: retentionPath, data: all.format(), mode: 0o600}); err != nil {
		return err
	}
	if !known {
		before = after
	}
	for _, line := range after.since(before, asked, change.Only) {
		p(line)
	}
	return nil
}

// asking returns in which of these places nothing expires until root has said something, by the records.
func (a *Agent) asking(all answers, places []string) (map[string]bool, error) {
	state, err := a.loadBackupState()
	if err != nil {
		return nil, damagedState(err)
	}
	asked := map[string]bool{}
	for _, place := range places {
		if a.asksByRecords(state, all, place) {
			asked[place] = true
		}
	}
	return asked, nil
}

// asksByRecords is needsRetention for somebody who has not read the repository, or cannot: what was in it when it was
// connected, and what the last run has said.
func (a *Agent) asksByRecords(state *backupState, all answers, place string) bool {
	id, err := a.repositoryAt(place)
	if err == nil && id == "" {
		return false // there is none
	}
	of := state.place(place)
	said := of.Repository == id && waitsForRetention(of.ExpiryError)
	return all.asks(place, id, said || state.notes(&repository{place: place, id: id}).Elsewhere)
}

// since says what is kept from now on, and what it was before.
// asked are the places in which nothing was deleted, because nobody had said it yet.
func (all retentions) since(before retentions, asked map[string]bool, only string) []string {
	line := func(where, place string) string {
		text := fmt.Sprintf("From now on, backups%s are kept for %s", where, all.of(place))
		if asked[place] {
			return text + ". Until now, none was deleted there"
		}
		if was := before.of(place); was != all.of(place) {
			text += fmt.Sprintf(". It was %s", was)
		}
		return text
	}
	local, remote := line(" on this server", api.BackupLocal), line(" in the remote place", api.BackupRemote)
	switch {
	case only == api.BackupLocal:
		return []string{local}
	case only == api.BackupRemote:
		return []string{remote}
	case len(asked) == 0 && all.of(api.BackupLocal) == all.of(api.BackupRemote) && before.of(api.BackupLocal) == before.of(api.BackupRemote):
		return []string{line("", api.BackupLocal)}
	}
	return []string{local, remote}
}

// applyRetention removes from the local repository what has expired. In all places it notes
// which snapshots are from the future: root has read that and says that the clock is right.
func (a *Agent) applyRetention(ctx context.Context, r *repository, p rpc.Progress) error {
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
				text += ". What has expired by the new numbers is deleted now nevertheless, because you have asked for it"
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
	if err := a.forgetExpired(ctx, r, found, newestOfEach(found.good, a.now()), p); err != nil {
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
		if keeps, err := a.retentions(); err == nil && keeps.of(r.place).Beyond() != "" {
			p("The weekly and monthly backups have stayed. To delete those on this server as well, run: sudo simple-panel backup retention --weeks 0 --months 0 --only local")
		}
	}
	return nil
}
