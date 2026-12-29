package web

import (
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// How a place does, and how a site is saved in it. The pages say it only with these words. Each function returns
// everything that is known, what is worst first and with its reason, so that nothing that is also true hides a failure. A
// calm word is what is left if there is nothing.

// checksAreOld is the age of the last check of a place from which on nobody can say that it is in order. The agent
// checks each one every week.
const checksAreOld = 3 * 7 * 24 * time.Hour

// clockSkew is how far a time may be ahead of the clock here without a doubt about either.
const clockSkew = 10 * time.Minute

// itself returns how a place does apart from single sites. If that is not known yet, everything counts as its own.
func itself(p api.BackupPlace) api.PlaceItself {
	if p.Own != nil {
		return *p.Own
	}
	return api.PlaceItself{LastSuccess: p.LastSuccess, Error: p.Error, Whole: p.Error != ""}
}

// placeCondition is how the runs of everything went in a place. The dashboard goes by it as well.
type placeCondition int

const (
	placeWell          placeCondition = iota
	placeNew                          // none has ended there, but none is overdue: it is new, or the first one runs
	placeNotKnown                     // none has ended there, and nobody can tell whether one is overdue
	placeCatchesUp                    // the last one is old, but nothing has failed, and a new one runs or is about to
	placeOld                          // the last one that succeeded is old
	placeNeverComplete                // none has succeeded
	placeNeverUsed                    // none has ended, although the server has been running for long enough
	placeFailed                       // the last one, and the one that succeeded before it is not old
)

func (h *health) conditionOf(p api.BackupPlace, now time.Time) placeCondition {
	own, limit := itself(p), backupAgeLimit(h.Backups.Hours)
	failed, old := own.Error != "" || own.Whole, !own.LastSuccess.IsZero() && now.Sub(own.LastSuccess) > limit
	switch {
	case old && !failed && h.makesUp(p, now):
		return placeCatchesUp
	case old && p.LastRun.Sub(own.LastSuccess) <= limit && h.makesUp(p, now):
		return placeFailed // it was not old yet when that happened, and the server was off since
	case old:
		return placeOld
	case !p.LastRun.IsZero() && own.LastSuccess.IsZero():
		return placeNeverComplete
	case failed:
		return placeFailed
	case !p.LastRun.IsZero():
		return placeWell
	case h.Backups.Running, !p.Since.IsZero() && !fromTheFuture(now, p.Since) && now.Sub(p.Since) <= limit: // the first one can take many hours
		return placeNew
	case h.Server == nil || h.Server.Started.IsZero():
		return placeNotKnown
	case now.Sub(h.Server.Started) > limit:
		return placeNeverUsed
	}
	return placeNew
}

// whatIsWrong says it for those that need somebody, or returns nil.
func (c placeCondition) whatIsWrong(limit time.Duration) texts.Text {
	switch c {
	case placeOld:
		return texts.Of("backups.older_than", "hours", int(limit/time.Hour))
	case placeNeverComplete:
		return texts.Of("backups.never_complete")
	case placeNeverUsed:
		return texts.Of("backups.never_made", "hours", int(limit/time.Hour))
	}
	return nil
}

// placeState is something that is not as it should be in a place. The page writes the word of each of them.
type placeState struct {
	statusLabel
	Bar    texts.Text   // its title on top of the page if it is dangerous, or nil
	Says   []texts.Text // sentences, if the word is not enough
	Damage bool         // it is about what is there, and not about new backups

	ByItself bool // it is over soon, because a new backup runs or is about to
	OfSites  bool // it is about single sites, which have words of their own
	Expiry   bool // old backups are not deleted
}

// placeStates returns why it is not certain that all is saved in a place and can be had back. "In order" is only true
// without any.
func (h *health) placeStates(p api.BackupPlace, now time.Time) (states []placeState) {
	own, condition, title := itself(p), h.conditionOf(p, now), placeTitle(p.Name)
	limit := backupAgeLimit(h.Backups.Hours)
	add := func(is bool, state placeState) {
		if is {
			states = append(states, state)
		}
	}

	last := placeState{statusLabel: statusLabel{texts.Of("backups.failed"), "status-red"}}
	switch condition {
	case placeOld:
		last.Bar = texts.Of("backups.bar_old", "place", title)
		if own.Error == "" && !own.Whole {
			last.Label = texts.Of("backups.too_old")
		}
	case placeNeverComplete:
		last.Bar = texts.Of("backups.bar_none", "place", title)
	case placeNeverUsed:
		last.Bar, last.Label = texts.Of("backups.bar_none", "place", title), texts.Of("backups.overdue")
	case placeFailed:
		last.Bar = texts.Of("backups.bar_failed", "place", title)
	case placeWell, placeNew, placeNotKnown, placeCatchesUp:
	}
	if says := condition.whatIsWrong(limit); says != nil {
		last.Says = append(last.Says, says)
	}
	if own.Error != "" && len(last.Says) > 0 {
		last.Says = append(last.Says, texts.Of("backups.last_attempt_failed", "reason", oneReason(own.Error)))
	} else if own.Error != "" {
		last.Says = append(last.Says, oneReason(capital(own.Error)))
	}
	add(last.Bar != nil, last)

	add(p.CheckError != "", placeState{statusLabel: statusLabel{texts.Of("backups.damaged"), "status-red"}, Bar: texts.Of("backups.bar_damaged", "place", title),
		Says: []texts.Text{texts.Of("backups.check_failed", "reason", oneReason(p.CheckError))}, Damage: true})
	soon := texts.Of("backups.new_one_soon")
	if h.Backups.Running {
		soon = texts.Of("backups.new_one_runs")
	}
	add(condition == placeCatchesUp, placeState{statusLabel: statusLabel{texts.Of("backups.too_old"), "status-orange"}, Says: []texts.Text{soon}, ByItself: true})
	add(!p.CutOff.IsZero(), placeState{statusLabel: statusLabel{texts.Of("backups.cut_off"), "status-orange"}, Says: []texts.Text{texts.Of("backups.was_cut_off", "time", p.CutOff)}})
	add(p.CutOffUnknown, placeState{statusLabel: statusLabel{texts.Of("backups.next_not_known"), "status-orange"}, Says: []texts.Text{texts.Of("backups.cut_off_not_known")}})
	add(condition == placeNotKnown, placeState{statusLabel: statusLabel{texts.Of("backups.next_not_known"), "status-orange"}, Says: []texts.Text{texts.Of("backups.overdue_not_known")}})
	waits := texts.Of("backups.not_used_yet")
	if len(knownSites(p)) > 0 || slices.ContainsFunc(h.Backups.Deleted, func(d api.DeletedSite) bool { return slices.Contains(d.Places, p.Name) }) {
		waits = texts.Of("backups.no_new_yet") // it has some of an earlier server, or of single sites
	}
	first := placeState{statusLabel: statusLabel{waits, "status-secondary"}}
	if h.Backups.Running {
		first.Says = []texts.Text{texts.Of("backups.new_one_runs")}
	}
	add(condition == placeNew, first)
	// p.Error can still name a site that was saved by itself since the last run, so only the sites count.
	add(h.someTroubled(p, now), placeState{statusLabel: statusLabel{texts.Of("backups.not_complete"), "status-orange"}, OfSites: true})
	add(clockIsWrong(p, now), placeState{statusLabel: statusLabel{texts.Of("backups.not_certain"), "status-orange"}})
	add(p.Address == "", placeState{statusLabel: statusLabel{texts.Of("backups.address_not_known"), "status-orange"}})
	add(p.ExpiryError != "" || p.AsksRetention, placeState{statusLabel: statusLabel{texts.Of("backups.old_ones_stay"), "status-orange"}, Expiry: true})
	add(!p.LastRun.IsZero() && now.Sub(p.Checked) > checksAreOld, placeState{statusLabel: statusLabel{texts.Of("backups.not_checked"), "status-orange"}})
	add(len(h.neverSaved(p)) > 0, placeState{statusLabel: statusLabel{texts.Of("backups.not_all_yet"), "status-secondary"}})
	return states
}

// knownSites returns all sites about which a place says something, by their names.
func knownSites(p api.BackupPlace) []api.BackupSite {
	sites := slices.Clone(p.Sites)
	for _, one := range p.Failing {
		if !slices.ContainsFunc(sites, func(other api.BackupSite) bool { return other.Domain == one.Domain }) {
			sites = append(sites, one)
		}
	}
	slices.SortFunc(sites, func(a, b api.BackupSite) int { return strings.Compare(a.Domain.String(), b.Domain.String()) })
	return sites
}

// neverSaved returns the sites that the panel lists and of which a place has recorded nothing, although others are saved
// there: they were created or brought back since the last run. One that the server certainly does not have is not among
// them, nor one whose creation has failed: no backup will have them, and their own pages say how they are.
func (h *health) neverSaved(p api.BackupPlace) (names []texts.Text) {
	if p.LastRun.IsZero() || itself(p).Whole {
		return nil
	}
	known := knownSites(p)
	for _, site := range h.Sites {
		domain := site.Spec.Domain
		if !site.New() && !h.lacks(domain) && !slices.ContainsFunc(known, func(one api.BackupSite) bool { return one.Domain == domain }) &&
			!slices.ContainsFunc(h.Backups.Deleted, func(d api.DeletedSite) bool { return d.Domain == domain }) {
			names = append(names, texts.Verbatim(domain.String()))
		}
	}
	return names
}

// lastSaved returns when a site was last saved, but for databases that MariaDB has lost.
func lastSaved(one api.BackupSite) time.Time {
	if one.LastSaved.After(one.LastSuccess) {
		return one.LastSaved
	}
	return one.LastSuccess
}

// siteState is why it is not certain that all of a site is saved in a place.
type siteState struct {
	statusLabel
	Rank    int        // the lowest is the worst, also of those of several places
	Says    texts.Text // what it means. Only the worst one has its word on the pages, so each has a sentence
	OfPlace bool       // it is so for all sites there, and the word of the place says it, so a list of sites does not
	Failed  bool       // it was not saved, or not a database that MariaDB has lost
	CutOff  bool       // the run was cut off before it came to the site
}

// siteStates returns all of them. A site is only saved without any: the last run of everything has saved it there, or
// somebody has since then.
func (h *health) siteStates(p api.BackupPlace, one api.BackupSite, now time.Time) (states []siteState) {
	own, condition, last := itself(p), h.conditionOf(p, now), lastSaved(one)
	rank := 0
	add := func(is bool, class string, label, says texts.Text, ofPlace bool) {
		if rank++; is {
			states = append(states, siteState{statusLabel: statusLabel{label, class}, Rank: rank, Says: says, OfPlace: ofPlace})
		}
	}
	next := func(is bool, label, says texts.Text, ofPlace bool) { add(is, "status-orange", label, says, ofPlace) }
	// mark is about the state right before it, if that is there.
	mark := func(set func(*siteState)) {
		if last := len(states) - 1; last >= 0 && states[last].Rank == rank {
			set(&states[last])
		}
	}
	alsoOfPlace := one.Error == "" || !strings.Contains(own.Error, one.Error)
	next(one.Error != "" && len(one.Lacks) == 0, texts.Of("backups.failed"), oneReason(one.Error), false)
	mark(func(s *siteState) { s.Failed = true })
	add(p.Own != nil && own.Whole && alsoOfPlace, "status-red", texts.Of("backups.failed"), texts.Of("backups.nothing_saved", "reason", oneReason(own.Error)), true)
	// A version before 0.5 did not tell whether the place had failed or other sites in it.
	next(p.Own == nil && own.Error != "" && alsoOfPlace, texts.Of("backups.next_not_known"), texts.Of("backups.run_failed", "reason", oneReason(own.Error)), true)
	add(p.CheckError != "", "status-red", texts.Of("backups.damaged"), texts.Of("backups.check_failed", "reason", oneReason(p.CheckError)), true)
	next(len(one.Lacks) > 0, texts.Of("backups.lacks_database"), oneReason(one.Error), false)
	mark(func(s *siteState) { s.Failed = len(one.Lacks) > 0 })
	next(!last.IsZero() && one.Error == "" && now.Sub(last) > backupAgeLimit(h.Backups.Hours), texts.Of("backups.too_old"), texts.Of("backups.site_too_old"),
		(condition == placeOld || condition == placeCatchesUp) && own.LastSuccess.Sub(last) <= backupAgeLimit(h.Backups.Hours))
	next(!p.CutOff.IsZero() && !last.IsZero() && last.Before(p.CutOff) && !p.CutOff.After(now), texts.Of("backups.cut_off"), texts.Of("backups.cut_off_before", "time", p.CutOff), false)
	mark(func(s *siteState) { s.CutOff = true })
	next(p.CutOffUnknown, texts.Of("backups.next_not_known"), texts.Of("backups.cut_off_not_known"), true)
	// If the clock was put back during the run, nobody can compare the two.
	next(!last.IsZero() && one.Error == "" && !own.Whole && last.Before(p.LastBegan) && !p.LastBegan.After(p.LastRun), texts.Of("backups.left_out"), texts.Of("backups.was_left_out"), false)
	next(fromTheFuture(now, one.LastSuccess, one.LastSaved), texts.Of("backups.not_certain"), texts.Of("backups.site_time_ahead"), false)
	next(p.CutOff.After(now), texts.Of("backups.not_certain"), texts.Of("backups.was_cut_off", "time", p.CutOff), true)
	next(one.Note != "", texts.Of("backups.lacks_files"), oneReason(one.Note), false)
	return states
}

// lastOfSite says when a site was last saved in a place. newest is its newest backup there, or nil if there is none: it
// can be of a time that the place has recorded nothing about, for example from before the site was brought back.
func lastOfSite(one api.BackupSite, newest *api.BackupSnapshot) texts.Text {
	switch last := lastSaved(one); {
	case !last.IsZero() && len(one.Lacks) > 0:
		return texts.Of("backups.site_last_but", "time", last)
	case !last.IsZero():
		return texts.Of("backups.site_last", "time", last)
	case newest != nil:
		return texts.Of("backups.site_earlier", "time", newest.Time)
	}
	return texts.Of("backups.site_none")
}

// ownStates are those of a site alone.
func (h *health) ownStates(p api.BackupPlace, one api.BackupSite, now time.Time) []siteState {
	return slices.DeleteFunc(h.siteStates(p, one, now), func(s siteState) bool { return s.OfPlace })
}

// someTroubled reports whether not everything of some site is saved in a place, apart from what is so for the whole place.
func (h *health) someTroubled(p api.BackupPlace, now time.Time) bool {
	return slices.ContainsFunc(knownSites(p), func(one api.BackupSite) bool { return len(h.ownStates(p, one, now)) > 0 })
}

// timetable says when the next backup of everything begins, and how often that is. The label is for what needs somebody.
func timetable(list api.BackupList) (label statusLabel, says texts.Text) {
	switch {
	case list.NextUnknown:
		return statusLabel{texts.Of("backups.next_not_known"), "status-orange"}, texts.Of("backups.next_in_log")
	case list.NextLater:
		return statusLabel{}, texts.Of("backups.next_later")
	case list.Next.IsZero():
		return statusLabel{texts.Of("backups.not_scheduled"), "status-red"}, nil
	}
	return statusLabel{}, texts.Of("backups.next_at", "time", list.Next, "every", intervalName(list.Hours))
}

// clockIsWrong reports whether something about a place has a time that is still to come.
func clockIsWrong(p api.BackupPlace, now time.Time) bool {
	return fromTheFuture(now, p.Since, p.LastBegan, p.CutOff, p.LastRun, itself(p).LastSuccess, p.Checked)
}

func fromTheFuture(now time.Time, times ...time.Time) bool {
	return slices.ContainsFunc(times, func(t time.Time) bool { return t.After(now.Add(clockSkew)) })
}

// oneReason is what the agent says, on one line and as sentences. A site can have chosen a part of it, such as the name
// of a file.
func oneReason(text string) texts.Text {
	var sentences []string
	for line := range strings.SplitSeq(text, "\n") {
		if line = sentenceEnd(status.Line(line)); line != "" {
			sentences = append(sentences, line)
		}
	}
	return texts.OnlyEnglish(strings.Join(sentences, " "))
}
