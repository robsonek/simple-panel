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
	NotKnown   texts.Text   // why nothing is, or nil
	Unsure     int          // the places of which something is not known, so nobody can say that they are in order
	WhyUnsure  []texts.Text // each reason once
	List       api.BackupList
	Bars       []backupBar
	Places     []backupPlace
	NoRemote   bool
	NoNext     statusLabel // see timetable
	Next       texts.Text
	Troubled   []troubledSite // what is worst first
	MoreSites  []troubledSite // the ones after the first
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
	Label statusLabel
	Last  texts.Text // when the last backup was, or nil. The single sites are said below the places
	Notes []warning  // that can wait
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
	Places []howSaved
}

// howSaved says how a site is saved in a place.
type howSaved struct {
	Place texts.Text
	Says  []texts.Text // sentences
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
	// know that, see stateOf.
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
	view.Troubled = h.troubledSites(now)
	view.Bars = h.backupBars(view.Troubled, now)
	first := min(len(view.Troubled), firstTroubled)
	view.Troubled, view.MoreSites = view.Troubled[:first], view.Troubled[first:]
	for _, p := range list.Places {
		view.Places = append(view.Places, h.describePlace(p, now))
		if why := h.stateOf(p, now).NotKnown; why != nil {
			if view.Unsure++; !isSaid(view.WhyUnsure, why) {
				view.WhyUnsure = append(view.WhyUnsure, why)
			}
		}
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
		for _, trouble := range h.stateOf(p, now).Troubles {
			bars = append(bars, backupBar{Title: trouble.Title, Says: []texts.Text{trouble.Text}, Help: true})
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
	place, last := backupPlace{BackupPlace: p, Title: placeTitle(p.Name), Label: h.stateOf(p, now).statusLabel}, itself(p).LastSuccess
	if sites, _ := h.unsavedIn(p, now); place.Label.Class == "status-green" && len(sites) > 0 {
		place.Label = statusLabel{texts.Of("backups.failed"), "status-orange"} // for these, which are listed below
	}
	switch {
	case last.IsZero():
	case itself(p).Error != "":
		place.Last = texts.Of("backups.last_good", "time", last)
	default:
		place.Last = texts.Of("backups.last_of_place", "time", last)
	}
	if p.ExpiryError != "" || p.AsksRetention {
		note := warning{Key: "backup-not-expiring", Title: texts.Of("backups.nothing_expires"), Text: texts.Of("backups.needs_more_space")}
		if p.ExpiryError != "" {
			note.Text = texts.Of("backups.needs_more_space_why", "why", oneReason(p.ExpiryError))
		}
		place.Notes = append(place.Notes, note)
	}
	return place
}

// troubledSites returns a row for each site of which not everything is saved in some place, those without a recent backup first.
func (h *health) troubledSites(now time.Time) (rows []troubledSite) {
	for _, p := range h.Backups.Places {
		place := h.stateOf(p, now)
		sites, _ := h.unsavedIn(p, now)
		for _, one := range sites {
			name := one.Domain.String()
			i := slices.IndexFunc(rows, func(row troubledSite) bool { return row.Name == name })
			label, says := h.siteState(p, place, one, one.Newest, now)
			if i < 0 {
				row := troubledSite{Name: name, statusLabel: label, Danger: h.failureKind(name, now) == "danger"}
				if row.Danger {
					row.statusLabel = statusLabel{texts.Of("backups.no_recent"), "status-red"}
				}
				if site := h.site(one.Domain); site != nil {
					row.Path = fmt.Sprintf("/sites/%d/backups", site.ID)
				}
				i, rows = len(rows), append(rows, row)
			}
			rows[i].Places = append(rows[i].Places, howSaved{placeTitle(p.Name), says})
		}
	}
	slices.SortStableFunc(rows, func(a, b troubledSite) int {
		if a.Danger != b.Danger {
			return map[bool]int{true: -1, false: 1}[a.Danger]
		}
		return strings.Compare(a.Name, b.Name)
	})
	return rows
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
