package web

import (
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// How a place does, and how a site is saved in it: in order, failed, too old, or there is none yet. What the agent cannot
// tell is "Not known", and never looks like "in order".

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

// placeState is how a place does, apart from single sites. Its word is about the last run of everything and the last check.
type placeState struct {
	statusLabel
	Troubles []placeTrouble // each of them is a warning, and a bar on the page Backups
	MakesUp  bool           // the last one is old because the server was off, and a new one runs or is about to
	NotKnown texts.Text     // why something about the place is not, whatever its word says, or nil
}

// placeTrouble is something that needs somebody.
type placeTrouble struct {
	Key         string // of the warning
	Title, Text texts.Text
}

func (h *health) stateOf(p api.BackupPlace, now time.Time) (state placeState) {
	own, limit, title := itself(p), backupAgeLimit(h.Backups.Hours), placeTitle(p.Name)
	trouble := func(key string, title, text texts.Text) {
		state.Troubles = append(state.Troubles, placeTrouble{key, title, text})
	}
	if own.Error != "" || own.Whole { // it can have no words for it
		trouble("backup-failed", texts.Of("backups.bar_failed", "place", title), oneReason(capital(own.Error)))
	}
	if p.CheckError != "" {
		trouble("backup-damaged", texts.Of("backups.bar_damaged", "place", title), texts.Of("backups.check_failed", "reason", oneReason(p.CheckError)))
	}
	if fromTheFuture(now, p.Since, p.LastRun, own.LastSuccess, p.Checked) {
		state.NotKnown = texts.Of("backups.clock_wrong")
	} else if p.NotKnown || p.Address == "" || len(state.Troubles) == 0 && !p.LastRun.IsZero() && now.Sub(p.Checked) > checksAreOld {
		state.NotKnown = inAgentLog
	}
	// The first one can take many hours, and nobody expects it before the place is there and the server runs.
	overdue := own.LastSuccess.IsZero() && !h.Backups.Running && now.Sub(p.Since) > limit
	switch {
	case len(state.Troubles) > 0:
		state.statusLabel = statusLabel{texts.Of("backups.failed"), "status-red"}
	case !own.LastSuccess.IsZero() && now.Sub(own.LastSuccess) > limit:
		state.statusLabel = statusLabel{texts.Of("backups.too_old"), "status-red"}
		if state.MakesUp = h.makesUp(p, now); state.MakesUp {
			state.Class = "status-orange"
		} else {
			trouble("backup-old", texts.Of("backups.bar_old", "place", title), texts.Of("backups.older_than", "n", int(limit/time.Hour)))
		}
	case overdue && h.Server != nil && !h.Server.Started.IsZero() && now.Sub(h.Server.Started) > limit:
		state.statusLabel = statusLabel{texts.Of("backups.too_old"), "status-red"}
		trouble("backup-old", texts.Of("backups.bar_none", "place", title), texts.Of("backups.never_made", "n", int(limit/time.Hour)))
	case overdue && (h.Server == nil || h.Server.Started.IsZero()):
		state.statusLabel, state.NotKnown = statusLabel{texts.Of("backups.state_not_known"), "status-orange"}, inAgentLog
	case state.NotKnown != nil:
		state.statusLabel = statusLabel{texts.Of("backups.state_not_known"), "status-orange"}
	case own.LastSuccess.IsZero():
		state.statusLabel = statusLabel{texts.Of("sites_backups.none_yet"), "status-secondary"}
	default:
		state.statusLabel = statusLabel{texts.Of("backups.in_order"), "status-green"}
	}
	return state
}

// lastSaved returns when a site was last saved, with everything or without what could not be saved.
func lastSaved(one api.BackupSite) time.Time {
	if one.LastSaved.After(one.LastSuccess) {
		return one.LastSaved
	}
	return one.LastSuccess
}

// isOld reports whether there are backups of a site, but no recent one.
func (h *health) isOld(one api.BackupSite, now time.Time) bool {
	last := lastSaved(one)
	return !last.IsZero() && now.Sub(last) > backupAgeLimit(h.Backups.Hours)
}

// siteState is how a site is saved in a place. newest is its newest backup there, or nil if there is none: it can be of a time
// that the place has recorded nothing about, for example from before the site was brought back.
func (h *health) siteState(p api.BackupPlace, one api.BackupSite, newest *api.BackupSnapshot, now time.Time) (label statusLabel, says []texts.Text) {
	place, last := h.stateOf(p, now), lastSaved(one)
	switch {
	case one.Error != "":
		label, says = statusLabel{texts.Of("backups.failed"), "status-orange"}, []texts.Text{oneReason(one.Error)}
	case p.CheckError != "" || itself(p).Whole:
		label = place.statusLabel
		for _, trouble := range place.Troubles {
			says = append(says, trouble.Text)
		}
	case h.isOld(one, now):
		label = statusLabel{texts.Of("backups.too_old"), "status-orange"}
	case place.NotKnown != nil || fromTheFuture(now, last):
		label = statusLabel{texts.Of("backups.state_not_known"), "status-orange"}
	case last.IsZero():
		label = statusLabel{texts.Of("sites_backups.none_yet"), "status-secondary"}
	default:
		label = statusLabel{texts.Of("sites_backups.saved"), "status-green"}
	}
	switch {
	case !last.IsZero():
		says = append(says, texts.Of("backups.site_last", "time", last))
	case newest != nil:
		says = append(says, texts.Of("backups.site_earlier", "time", newest.Time))
	case one.Error != "":
		says = append(says, texts.Of("backups.site_none"))
	}
	return label, says
}

// unsavedIn returns the sites that a place could not save, or not all of them, or of which it has no recent backup. If that is
// so for the whole place, it says so itself, and none of them is here.
func (h *health) unsavedIn(p api.BackupPlace, now time.Time) (sites []api.BackupSite) {
	if itself(p).Whole {
		return nil
	}
	sites = slices.Clone(p.Failing)
	if own := itself(p).LastSuccess; !own.IsZero() && now.Sub(own) <= backupAgeLimit(h.Backups.Hours) {
		for _, one := range p.Sites {
			if one.Error == "" && h.isOld(one, now) {
				sites = append(sites, one)
			}
		}
	}
	return sites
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

// fromTheFuture reports whether one of these times is still to come, so that nobody can say how old anything is.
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
