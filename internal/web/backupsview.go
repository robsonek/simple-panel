package web

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Backups shows of the answer of the agent, and where. What is dangerous is on top. What can wait stands
// at its place or its site, with a line that is always visible.

// checksAreOld is the age of the last check of a place from which on nobody can say that it is in order. The agent
// checks each one every week.
const checksAreOld = 3 * 7 * 24 * time.Hour

// clockSkew is how far a time may be ahead of the clock here without a doubt about either.
const clockSkew = 10 * time.Minute

// firstDeleted is how many sites that are not on the server have a row at once. The others unfold.
const firstDeleted = 10

// backupsView is the data of the page about all backups.
type backupsView struct {
	NotKnown   texts.Text // why nothing is, or nil
	List       api.BackupList
	Bars       []backupBar
	Places     []backupPlace
	NoRemote   bool
	NoNext     statusLabel // in place of the time of the next one, or without a Label
	Next       texts.Text  // when it is, and how often everything is backed up
	Troubled   []troubledSite
	Unsaved    []unsavedPlace // places that have failed for every site
	Deleted    []deletedSite
	More       []deletedSite // the ones after the first
	Kept       []keptIn
	KeepNumber string // the days of all places, for the command that changes them, or N
	Intervals  []option
	Error      texts.Text // about the interval
}

// backupBar is something dangerous, on top of the page.
type backupBar struct {
	Title texts.Text
	Says  []texts.Text // sentences
	Timer bool         // it is about the one that starts the backups, which only root can turn on
	Sites bool         // it is about those that are listed below
	Help  bool         // the documentation says what can be done
}

// backupPlace is a repository as the page shows it.
type backupPlace struct {
	api.BackupPlace
	Title texts.Text
	statusLabel
	Last      texts.Text // when the last backup was, or nil. The single sites are said below the places
	CatchesUp bool
	Notes     []placeNote
	NotYet    int          // how many sites were never saved there
	Unsaved   []texts.Text // their names
}

// placeNote is a warning about a place that can wait, for the block "folded-warnings".
type placeNote struct {
	Title, Text texts.Text
	Command     string
}

// keptIn says how long backups are kept.
type keptIn struct {
	Place texts.Text // nil if it is the same in all of them
	For   texts.Text
	Asks  bool // nobody has said it yet
	All   bool // nothing is ever deleted
}

// troubledSite is a site of which not everything is saved in some place.
type troubledSite struct {
	Name string
	Path string // of its tab Backups, or "" if the panel does not list it
	statusLabel
	Danger bool // there is no recent backup of it anywhere
	Says   []texts.Text
}

// unsavedPlace has the sites of a place in which none could be saved. Why is on top of the page.
type unsavedPlace struct {
	Title texts.Text
	Sites []troubledSite
}

func (s *server) backupsPage(w http.ResponseWriter, r *http.Request) error {
	return s.renderBackups(w, r, http.StatusOK, nil)
}

func (s *server) renderBackups(w http.ResponseWriter, r *http.Request, status int, problem texts.Text) error {
	h := new(health)
	var err error
	if h.Sites, err = s.Store.Sites(r.Context()); err != nil {
		return err
	}
	var all sync.WaitGroup
	problems := make([]error, 2)
	ask(r.Context(), s, &all, api.OpBackupList, api.BackupQuery{}, &h.Backups, &problems[0])
	// Since when the server runs decides whether something is overdue. Without an answer the page warns too much and
	// not too little.
	ask(r.Context(), s, &all, api.OpServerStatus, struct{}{}, &h.Server, &problems[1])
	all.Wait()
	view := backupsView{Error: problem}
	if h.Backups == nil {
		view.NotKnown = texts.Of("backups.not_known", "why", aboutAgent(problems[0]))
	} else {
		h.describeBackups(&view, s.now())
	}
	return s.render(w, r, status, "backups", texts.Of("backups.title"), view)
}

func (h *health) describeBackups(view *backupsView, now time.Time) {
	list := *h.Backups
	view.List, view.Intervals = list, intervals(list.Hours)
	if !list.Ready {
		return
	}
	view.Troubled, view.Unsaved = h.troubledSites(now)
	view.Bars = h.backupBars(view.Troubled, now)
	for _, p := range list.Places {
		view.Places = append(view.Places, h.describePlace(p, now))
	}
	view.NoRemote = !slices.ContainsFunc(list.Places, func(p api.BackupPlace) bool { return p.Name == api.BackupRemote })
	switch {
	case list.NextUnknown:
		view.NoNext = statusLabel{texts.Of("backups.next_not_known"), "status-orange"}
	case list.NextLater:
		view.Next = texts.Of("backups.next_later")
	case list.Next.IsZero():
		view.NoNext = statusLabel{texts.Of("backups.not_scheduled"), "status-red"}
	default:
		view.Next = texts.Of("backups.next_at", "time", list.Next, "every", intervalName(list.Hours))
	}
	for _, d := range list.Deleted {
		site := describeDeleted(list, d)
		site.Over = !site.Until.IsZero() && site.Until.Before(now)
		view.Deleted = append(view.Deleted, site)
	}
	first := min(len(view.Deleted), firstDeleted)
	view.Deleted, view.More = view.Deleted[:first], view.Deleted[first:]
	view.Kept, view.KeepNumber = keptWhere(list.Places)
}

// backupBars returns what is dangerous. The dashboard has the same, but not which command helps.
func (h *health) backupBars(troubled []troubledSite, now time.Time) []backupBar {
	var bars []backupBar
	if list := h.Backups; !list.NextUnknown && !list.NextLater && list.Next.IsZero() {
		bars = append(bars, backupBar{Title: texts.Of("backups.bar_not_scheduled"), Says: []texts.Text{texts.Of("backups.timer_off")}, Timer: true})
	}
	for _, p := range h.Backups.Places {
		title, own, condition := placeTitle(p.Name), itself(p), h.conditionOf(p, now)
		wrong := backupBar{Help: true}
		switch condition {
		case placeOld:
			wrong.Title = texts.Of("backups.bar_old", "place", title)
		case placeNeverComplete, placeNeverUsed:
			wrong.Title = texts.Of("backups.bar_none", "place", title)
		case placeFailed:
			wrong.Title, wrong.Says = texts.Of("backups.bar_failed", "place", title), []texts.Text{oneReason(own.Error)}
		case placeWell, placeNew, placeCatchesUp:
		}
		if says := condition.whatIsWrong(backupAgeLimit(h.Backups.Hours)); says != nil {
			wrong.Says = append(wrong.Says, says)
			if own.Error != "" {
				wrong.Says = append(wrong.Says, texts.Of("backups.last_attempt_failed", "reason", oneReason(own.Error)))
			}
		}
		if wrong.Title != nil {
			bars = append(bars, wrong)
		}
		if p.CheckError != "" {
			bars = append(bars, backupBar{Title: texts.Of("backups.bar_damaged", "place", title), Says: []texts.Text{texts.Of("backups.check_failed", "reason", oneReason(p.CheckError))}, Help: true})
		}
	}
	var names []string
	for _, site := range troubled {
		if site.Danger {
			names = append(names, site.Name)
		}
	}
	if len(names) > 0 {
		bars = append(bars, backupBar{Title: texts.Of("backups.bar_sites", "n", len(names), "site", names[0]), Says: []texts.Text{texts.Of("backups.saved_nowhere")}, Sites: true})
	}
	return bars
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
	return texts.Verbatim(strings.Join(sentences, " "))
}

func (h *health) describePlace(p api.BackupPlace, now time.Time) backupPlace {
	place := backupPlace{BackupPlace: p, Title: placeTitle(p.Name), CatchesUp: h.conditionOf(p, now) == placeCatchesUp}
	unsaved := h.neverSaved(p)
	place.NotYet, place.Unsaved = len(unsaved), atMost(unsaved)
	place.statusLabel = statusLabel{texts.Of("backups.in_order"), "status-green"}
	if doubts := h.doubtsAboutPlace(p, now); len(doubts) > 0 {
		place.statusLabel = doubts[0]
	}
	own := itself(p).LastSuccess
	switch {
	case own.IsZero() && !p.LastRun.IsZero():
		place.Last = texts.Of("backups.none_complete")
	case own.IsZero():
	case place.NotYet > 0 || h.someTroubled(p, now):
		place.Last = texts.Of("backups.last_of_place", "time", own)
	default:
		place.Last = texts.Of("backups.last_complete", "time", own)
	}
	if p.ExpiryError != "" || p.AsksRetention {
		note := placeNote{Title: texts.Of("backups.nothing_expires"), Text: texts.Of("backups.needs_more_space")}
		if p.ExpiryError != "" {
			note.Text = texts.Of("backups.needs_more_space_why", "why", oneReason(p.ExpiryError))
		}
		place.Notes = append(place.Notes, note)
	}
	if fromTheFuture(now, p.LastRun, own, p.Checked) {
		place.Notes = append(place.Notes, placeNote{Title: texts.Of("backups.time_ahead"), Text: texts.Of("backups.clock_wrong"), Command: "sudo simple-panel server clock"})
	}
	return place
}

func fromTheFuture(now time.Time, times ...time.Time) bool {
	return slices.ContainsFunc(times, func(t time.Time) bool { return t.After(now.Add(clockSkew)) })
}

// doubtsAboutPlace returns why it is not certain that all is saved in a place and can be had back, what is worst first.
// "In order" is only true without any. What the page says about each of them is on top of it, beside the place, or in the
// list of the sites.
func (h *health) doubtsAboutPlace(p api.BackupPlace, now time.Time) (doubts []statusLabel) {
	condition, own := h.conditionOf(p, now), itself(p)
	for _, one := range []struct {
		doubt bool
		label statusLabel
	}{
		{condition == placeCatchesUp, statusLabel{texts.Of("backups.too_old"), "status-orange"}},
		{own.Error != "" || own.Whole || condition == placeNeverComplete, statusLabel{texts.Of("backups.failed"), "status-red"}},
		{p.CheckError != "", statusLabel{texts.Of("backups.damaged"), "status-red"}},
		{condition == placeNeverUsed, statusLabel{texts.Of("backups.no_backup"), "status-red"}},
		{condition == placeOld, statusLabel{texts.Of("backups.too_old"), "status-red"}},
		{condition == placeNew, statusLabel{texts.Of("backups.not_used_yet"), "status-secondary"}},
		// p.Error can still name a site that was saved by itself since the last run, so only the sites count.
		{h.someTroubled(p, now), statusLabel{texts.Of("backups.not_complete"), "status-orange"}},
		{fromTheFuture(now, p.LastRun, own.LastSuccess, p.Checked), statusLabel{texts.Of("backups.not_certain"), "status-orange"}},
		{p.Address == "", statusLabel{texts.Of("backups.address_not_known"), "status-orange"}},
		{p.ExpiryError != "" || p.AsksRetention, statusLabel{texts.Of("backups.old_ones_stay"), "status-orange"}},
		{now.Sub(p.Checked) > checksAreOld, statusLabel{texts.Of("backups.not_checked"), "status-orange"}},
		{len(h.neverSaved(p)) > 0, statusLabel{texts.Of("backups.not_all_yet"), "status-secondary"}},
	} {
		if one.doubt {
			doubts = append(doubts, one.label)
		}
	}
	return doubts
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

// neverSaved returns the sites that the panel lists and of which a place has nothing, although others are saved there. One
// that is not on the server has a list of its own if there is a backup of it, and one whose creation has failed is none.
func (h *health) neverSaved(p api.BackupPlace) (names []texts.Text) {
	if p.LastRun.IsZero() || itself(p).Whole {
		return nil
	}
	known := knownSites(p)
	for _, site := range h.Sites {
		domain := site.Spec.Domain
		if !site.New() && !slices.ContainsFunc(known, func(one api.BackupSite) bool { return one.Domain == domain }) &&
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

// oldSite reports whether the last backup of a site is too old although nothing has failed. If that is so for the whole
// place, the page says it once.
func (h *health) oldSite(p api.BackupPlace, one api.BackupSite, now time.Time) bool {
	condition := h.conditionOf(p, now)
	return one.Error == "" && now.Sub(lastSaved(one)) > backupAgeLimit(h.Backups.Hours) && condition != placeOld && condition != placeNeverComplete && condition != placeCatchesUp
}

// siteTroubles returns why it is not certain that all of a site is saved in a place, what is worst first.
func siteTroubles(one api.BackupSite, old bool, now time.Time) (troubles []statusLabel) {
	for _, about := range []struct {
		trouble bool
		label   statusLabel
	}{
		{one.Error != "" && len(one.Lacks) == 0, statusLabel{texts.Of("backups.failed"), "status-orange"}},
		{len(one.Lacks) > 0, statusLabel{texts.Of("backups.lacks_database"), "status-orange"}},
		{old, statusLabel{texts.Of("backups.too_old"), "status-orange"}},
		{fromTheFuture(now, one.LastSuccess, one.LastSaved), statusLabel{texts.Of("backups.not_certain"), "status-orange"}},
		{one.Note != "", statusLabel{texts.Of("backups.lacks_files"), "status-orange"}},
	} {
		if about.trouble {
			troubles = append(troubles, about.label)
		}
	}
	return troubles
}

// someTroubled reports whether not everything of some site is saved in a place.
func (h *health) someTroubled(p api.BackupPlace, now time.Time) bool {
	return slices.ContainsFunc(knownSites(p), func(one api.BackupSite) bool { return len(siteTroubles(one, h.oldSite(p, one, now), now)) > 0 })
}

// troubledSites returns a row for each site of which not everything is saved, and the places in which that is so for all.
func (h *health) troubledSites(now time.Time) (rows []troubledSite, unsaved []unsavedPlace) {
	at := func(rows []troubledSite, domain ident.Domain) ([]troubledSite, int) {
		name := domain.String()
		if i := slices.IndexFunc(rows, func(row troubledSite) bool { return row.Name == name }); i >= 0 {
			return rows, i
		}
		row := troubledSite{Name: name}
		if site := h.site(domain); site != nil {
			row.Path = fmt.Sprintf("/sites/%d/backups", site.ID)
		}
		return append(rows, row), len(rows)
	}
	for _, p := range h.Backups.Places {
		whole, title := p.Own != nil && p.Own.Whole, placeTitle(p.Name)
		var here []troubledSite
		for _, one := range knownSites(p) {
			troubles := siteTroubles(one, h.oldSite(p, one, now), now)
			if len(troubles) == 0 {
				continue
			}
			into := &rows
			if whole {
				into = &here
			}
			filled, i := at(*into, one.Domain)
			*into = filled
			row := &filled[i]
			if row.Label == nil {
				row.statusLabel = troubles[0]
			}
			row.Says = append(row.Says, howSaved(title, one))
		}
		if len(here) > 0 {
			unsaved = append(unsaved, unsavedPlace{title, here})
		}
	}
	for i := range rows {
		if rows[i].Danger = h.failureKind(rows[i].Name, now) == "danger"; rows[i].Danger {
			rows[i].statusLabel = statusLabel{texts.Of("backups.no_recent"), "status-red"}
		}
	}
	slices.SortStableFunc(rows, func(a, b troubledSite) int {
		if a.Danger != b.Danger {
			return map[bool]int{true: -1, false: 1}[a.Danger]
		}
		return strings.Compare(a.Name, b.Name)
	})
	return rows, unsaved
}

// howSaved says how a site is saved in a place.
func howSaved(place texts.Text, one api.BackupSite) texts.Text {
	reason, last := oneReason(one.Error+"\n"+one.Note), lastSaved(one)
	switch {
	case last.IsZero():
		return texts.Of("backups.site_none", "place", place, "reason", reason)
	case one.Error == "" && one.Note == "":
		return texts.Of("backups.site_old", "place", place, "time", last)
	case len(one.Lacks) > 0:
		return texts.Of("backups.site_last_but", "place", place, "reason", reason, "time", last)
	}
	return texts.Of("backups.site_last", "place", place, "reason", reason, "time", last)
}

// keptWhere says for how long backups are kept, once if that is the same everywhere, and which number of days the command
// that changes it can begin with.
func keptWhere(places []api.BackupPlace) (kept []keptIn, number string) {
	number = "N"
	same := !slices.ContainsFunc(places, func(p api.BackupPlace) bool {
		return p.AsksRetention || p.KeepsAll || p.Keep != places[0].Keep
	})
	if len(places) > 0 && !slices.ContainsFunc(places, func(p api.BackupPlace) bool { return p.AsksRetention || p.Keep.Days != places[0].Keep.Days }) {
		number = strconv.Itoa(places[0].Keep.Days)
	}
	for _, p := range places {
		one := keptIn{Place: placeTitle(p.Name), For: texts.Of("backups.days", "n", p.Keep.Days), Asks: p.AsksRetention, All: p.KeepsAll}
		var beyond []texts.Text
		if p.Keep.Weeks > 0 {
			beyond = append(beyond, texts.Of("backups.weeks", "n", p.Keep.Weeks))
		}
		if p.Keep.Months > 0 {
			beyond = append(beyond, texts.Of("backups.months", "n", p.Keep.Months))
		}
		if len(beyond) > 0 {
			one.For = texts.Of("backups.kept_beyond", "days", one.For, "times", beyond)
		}
		if same {
			one.Place = nil
			return []keptIn{one}, number
		}
		kept = append(kept, one)
	}
	return kept, number
}

func intervals(now int) []option {
	var options []option
	for _, hours := range api.BackupHours {
		options = append(options, option{strconv.Itoa(hours), intervalName(hours), hours == now})
	}
	return options
}

func intervalName(hours int) texts.Text {
	if hours == 24 {
		return texts.Of("backups.every_day")
	}
	return texts.Of("backups.every_hours", "n", hours)
}
