package web

import (
	"cmp"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Backups shows of the answer of the agent, and where. What is dangerous is on top. What can wait stands
// at its place or its site, with a line that is always visible.

// firstDeleted is how many sites that are not on the server have a row at once, and firstTroubled how many with a problem.
// The others unfold.
const (
	firstDeleted  = 10
	firstTroubled = 20
)

// backupsView is the data of the page about all backups.
type backupsView struct {
	NotKnown   texts.Text // why nothing is, or nil
	List       api.BackupList
	Bars       []backupBar
	Places     []backupPlace
	NoRemote   bool
	NoNext     statusLabel // see timetable
	Next       texts.Text
	Troubled   []troubledSite // what is worst first
	MoreSites  []troubledSite // the ones after the first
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
	Title   texts.Text
	Labels  []statusLabel // all that are true, the worst first
	Last    texts.Text    // when the last backup was, or nil. The single sites are said below the places
	Says    []texts.Text  // sentences below that
	Notes   []placeNote
	NotYet  int          // how many sites were never saved there
	Unsaved []texts.Text // their names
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
	rank   int  // of its worst state
	Danger bool // there is no recent backup of it anywhere
	Places []howSaved
}

// howSaved says how a site is saved in a place.
type howSaved struct {
	Place texts.Text
	Says  []texts.Text // sentences
}

// unsavedPlace has the sites that have failed in a place in which nothing could be saved. Why is on top of the page.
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
	problems := make([]error, 3)
	ask(r.Context(), s, &all, api.OpBackupList, api.BackupQuery{}, &h.Backups, &problems[0])
	// Since when the server runs decides whether something is overdue. Without an answer the page says that it does not
	// know that, see conditionOf.
	ask(r.Context(), s, &all, api.OpServerStatus, struct{}{}, &h.Server, &problems[1])
	ask(r.Context(), s, &all, api.OpSiteCheck, struct{}{}, &h.Check, &problems[2]) // which sites it has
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
	first := min(len(view.Troubled), firstTroubled)
	view.Troubled, view.MoreSites = view.Troubled[:first], view.Troubled[first:]
	for _, p := range list.Places {
		view.Places = append(view.Places, h.describePlace(p, now))
	}
	view.NoRemote = !slices.ContainsFunc(list.Places, func(p api.BackupPlace) bool { return p.Name == api.BackupRemote })
	view.NoNext, view.Next = timetable(list)
	for _, d := range list.Deleted {
		site := describeDeleted(list, d)
		site.Over = !site.Until.IsZero() && site.Until.Before(now)
		view.Deleted = append(view.Deleted, site)
	}
	first = min(len(view.Deleted), firstDeleted)
	view.Deleted, view.More = view.Deleted[:first], view.Deleted[first:]
	view.Kept, view.KeepNumber = keptWhere(list.Places)
}

// backupBars returns what is dangerous. The dashboard has the same about the places, but not what helps.
func (h *health) backupBars(troubled []troubledSite, now time.Time) []backupBar {
	var bars []backupBar
	if label, _ := timetable(*h.Backups); label.Class == "status-red" {
		bars = append(bars, backupBar{Title: texts.Of("backups.bar_not_scheduled"), Says: []texts.Text{texts.Of("backups.timer_off")}, Timer: true})
	}
	for _, p := range h.Backups.Places {
		for _, state := range h.placeStates(p, now) {
			if state.Bar != nil {
				bars = append(bars, backupBar{Title: state.Bar, Says: state.Says, Help: true})
			}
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

func (h *health) describePlace(p api.BackupPlace, now time.Time) backupPlace {
	place := backupPlace{BackupPlace: p, Title: placeTitle(p.Name)}
	states, unsaved, own := h.placeStates(p, now), h.neverSaved(p), itself(p)
	if len(states) == 0 {
		place.Labels = []statusLabel{{texts.Of("backups.in_order"), "status-green"}}
	}
	for _, state := range states {
		word := texts.InEnglish(state.Label)
		if !slices.ContainsFunc(place.Labels, func(l statusLabel) bool { return texts.InEnglish(l.Label) == word }) { // or it is there with another sentence
			place.Labels = append(place.Labels, state.statusLabel)
		}
		if state.Bar == nil { // or it is on top
			place.Says = append(place.Says, state.Says...)
		}
	}
	place.NotYet, place.Unsaved = len(unsaved), atMost(unsaved)
	switch {
	case own.LastSuccess.IsZero() && !p.LastRun.IsZero():
		place.Last = texts.Of("backups.none_succeeded")
	case own.LastSuccess.IsZero():
	case own.Error != "" || own.Whole:
		place.Last = texts.Of("backups.last_good", "time", own.LastSuccess)
	case len(unsaved) > 0 || h.someTroubled(p, now) || p.Error != "": // a site was missing then, also if somebody has saved it since
		place.Last = texts.Of("backups.last_of_place", "time", own.LastSuccess)
	default:
		place.Last = texts.Of("backups.last_complete", "time", own.LastSuccess)
	}
	if p.ExpiryError != "" || p.AsksRetention {
		note := placeNote{Title: texts.Of("backups.nothing_expires"), Text: texts.Of("backups.needs_more_space")}
		if p.ExpiryError != "" {
			note.Text = texts.Of("backups.needs_more_space_why", "why", oneReason(p.ExpiryError))
		}
		place.Notes = append(place.Notes, note)
	}
	if clockIsWrong(p, now) {
		place.Notes = append(place.Notes, placeNote{Title: texts.Of("backups.time_ahead"), Text: texts.Of("backups.clock_wrong"), Command: "sudo simple-panel server clock"})
	}
	return place
}

// troubledSites returns a row for each site of which not everything is saved, and the places in which nothing could be
// saved with the sites that have failed there.
func (h *health) troubledSites(now time.Time) (rows []troubledSite, unsaved []unsavedPlace) {
	at := func(rows *[]troubledSite, domain ident.Domain) *troubledSite {
		name := domain.String()
		i := slices.IndexFunc(*rows, func(row troubledSite) bool { return row.Name == name })
		if i < 0 {
			row := troubledSite{Name: name, rank: math.MaxInt}
			if site := h.site(domain); site != nil {
				row.Path = fmt.Sprintf("/sites/%d/backups", site.ID)
			}
			i, *rows = len(*rows), append(*rows, row)
		}
		return &(*rows)[i]
	}
	for _, p := range h.Backups.Places {
		var failed []troubledSite
		for _, one := range knownSites(p) {
			states := h.ownStates(p, one, now)
			if len(states) == 0 {
				continue
			}
			into := &rows
			if p.Own != nil && p.Own.Whole && one.Error != "" {
				into = &failed
			}
			row := at(into, one.Domain)
			if states[0].Rank < row.rank {
				row.rank, row.statusLabel = states[0].Rank, states[0].statusLabel
			}
			row.Places = append(row.Places, sayHowSaved(placeTitle(p.Name), states, one, one.Newest))
		}
		if len(failed) > 0 {
			unsaved = append(unsaved, unsavedPlace{placeTitle(p.Name), failed})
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
		return cmp.Or(cmp.Compare(a.rank, b.rank), strings.Compare(a.Name, b.Name))
	})
	return rows, unsaved
}

// sayHowSaved has the reasons, and then when the last backup was.
func sayHowSaved(place texts.Text, states []siteState, one api.BackupSite, newest *api.BackupSnapshot) howSaved {
	saved := howSaved{Place: place}
	for _, state := range states {
		saved.Says = append(saved.Says, state.Says)
	}
	saved.Says = append(saved.Says, lastOfSite(one, newest))
	return saved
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
