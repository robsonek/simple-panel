package web

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The page Disk space: how full each disk is right now, and what takes how much, see usage.go.

type diskView struct {
	Bars      []warning
	Unknown   []unchecked
	Disks     []api.Disk
	Silent    []string   // the paths of those that do not answer
	Counted   time.Time  // see lastCount
	Rows      []diskRow  // the largest site first, then what is no site
	Databases texts.Text // how to make room in them, or nil if there are none
	Measuring bool
}

// diskRow is something that takes room.
type diskRow struct {
	ID     string // keeps the place of the keyboard in a list that is replaced
	Name   texts.Text
	Path   string // where it leads, or ""
	Known  bool   // there is a number
	Amount texts.Text
	Grown  texts.Text   // or nil
	About  []texts.Text // its parts, or what it is
	Time   time.Time    // of the number, if it is an older one than diskView.Counted
	Counts bool         // there will be another one soon
	Notes  []texts.Text // what is wrong with the number
}

// nearerToFiles reports whether a disk runs out of files before it runs out of space.
func nearerToFiles(d api.Disk) bool {
	share := func(part, left uint64) float64 { return float64(part) / float64(max(1, part+left)) }
	return share(d.Files, d.FreeFiles) > share(d.Used, d.Free)
}

// sameCount is how far apart numbers can be of which the page says the time once.
const sameCount = time.Hour

// lastCount returns the time of the last count of everything: the earliest within sameCount of the latest one.
func lastCount(uses []api.DiskUse) (at time.Time) {
	var latest time.Time
	for _, u := range uses {
		if u.Time.After(latest) {
			latest = u.Time
		}
	}
	at = latest
	for _, u := range uses {
		if u.Time.Before(at) && latest.Sub(u.Time) < sameCount {
			at = u.Time
		}
	}
	return at
}

func (h *health) diskRowOf(u api.DiskUse, counted time.Time) diskRow {
	row := diskRow{ID: u.Name, Known: !u.Time.IsZero(), Amount: sizeOf(u), Grown: grownBy(u), Counts: u.Measuring}
	if u.Time.Before(counted) {
		row.Time = u.Time
	}
	switch u.Name {
	case api.UseBackups:
		row.Name, row.Path = texts.Of("server_disk.backups"), "/backups"
	case api.UseMariaDB:
		row.Name, row.About = texts.Of("server_disk.mariadb"), []texts.Text{texts.Of("server_disk.without_databases")}
	default:
		row.Name = texts.Verbatim(u.Name)
		if i := slices.IndexFunc(h.Sites, func(site store.Site) bool { return site.Spec.Domain.String() == u.Name }); i >= 0 {
			row.Name, row.Path = texts.Verbatim(h.Sites[i].Spec.Name().String()), fmt.Sprintf("/sites/%d", h.Sites[i].ID)
		}
		parts := slices.Clone(everyPart)
		slices.SortStableFunc(parts, func(x, y string) int { return cmp.Compare(u.Parts[y], u.Parts[x]) })
		for _, part := range parts {
			if u.Parts[part] > 0 {
				row.About = append(row.About, texts.Of("server_disk.of_part", "part", partNames[part], "size", texts.Size(u.Parts[part])))
			}
		}
	}
	if u.AtLeast && row.Known {
		row.Notes = append(row.Notes, texts.Of("server_disk.not_all"))
	}
	if u.Failed != "" {
		row.Notes = append(row.Notes, texts.Of("server_disk.failed", "reason", oneReason(u.Failed)))
	}
	return row
}

// roomInDatabases says how the servers that are there give back what deleted rows have taken. Without an answer, it names both.
func (h *health) roomInDatabases() texts.Text {
	has := func(of func(api.DiskUse) bool) bool { return h.Usage == nil || slices.ContainsFunc(h.Usage.Uses, of) }
	how := []texts.Text{texts.Of("server_disk.room_rows")}
	if has(func(u api.DiskUse) bool { return u.Name == api.UseMariaDB }) {
		how = append(how, texts.Of("server_disk.room_mariadb"))
	}
	if has(func(u api.DiskUse) bool { return u.Parts[api.UsePostgreSQL] > 0 }) {
		how = append(how, texts.Of("server_disk.room_postgresql"))
	}
	if len(how) == 1 {
		return nil
	}
	return texts.Sentences(how...)
}

// diskRows are the rows of all that was measured, and of the rest if there is only one disk.
func (h *health) diskRows() (rows []diskRow) {
	uses := slices.Clone(h.Usage.Uses)
	slices.SortStableFunc(uses, func(x, y api.DiskUse) int {
		if x.IsSite() != y.IsSite() {
			return map[bool]int{true: -1, false: 1}[x.IsSite()]
		}
		return cmp.Compare(y.Bytes(), x.Bytes())
	})
	var all int64
	whole, counted := true, lastCount(uses)
	for _, u := range uses {
		rows = append(rows, h.diskRowOf(u, counted))
		all += u.Bytes()
		whole = whole && !u.Time.IsZero() && !u.Incomplete()
	}
	if h.Server == nil || len(h.Server.Disks) != 1 || len(h.Server.UnknownDisks) > 0 {
		return rows
	}
	rest := texts.Size(max(0, int64(min(h.Server.Disks[0].Used, 1<<62))-all))
	row := diskRow{Name: texts.Of("server_disk.rest"), Known: true, Amount: rest, About: []texts.Text{texts.Of("server_disk.rest_is")}}
	if !whole {
		row.Amount, row.About = texts.Of("server_disk.at_most", "size", rest), []texts.Text{texts.Of("server_disk.rest_and_more")}
	}
	return append(rows, row)
}

func (s *server) diskPage(w http.ResponseWriter, r *http.Request) error {
	h := new(health)
	var err error
	if h.Sites, err = s.Store.Sites(r.Context()); err != nil {
		return err
	}
	var all sync.WaitGroup
	var statusErr, usageErr error
	ask(r.Context(), s, &all, api.OpServerStatus, struct{}{}, &h.Server, &statusErr)
	ask(r.Context(), s, &all, api.OpDiskUsage, api.DiskUsageQuery{Measure: opened(r)}, &h.Usage, &usageErr)
	all.Wait()
	if !opened(r) && (statusErr != nil || usageErr != nil) { // what the page has stays, and it asks again
		w.WriteHeader(http.StatusNoContent)
		return nil //nolint:nilerr // see above
	}
	view := diskView{}
	switch {
	case statusErr != nil:
		h.cannotCheck(texts.Of("unchecked.how_full"), aboutAgent(statusErr))
	case len(h.Server.Disks)+len(h.Server.UnknownDisks) == 0:
		h.cannotCheck(texts.Of("unchecked.how_full"), inAgentLog)
	default:
		h.aboutFullDisks()
		view.Disks, view.Silent = h.Server.Disks, h.Server.UnknownDisks
	}
	if usageErr != nil {
		h.cannotCheck(texts.Of("unchecked.on_disks"), aboutAgent(usageErr))
	} else {
		view.Counted, view.Rows, view.Measuring = lastCount(h.Usage.Uses), h.diskRows(), h.Usage.Measuring()
	}
	view.Bars, view.Unknown, view.Databases = h.Warnings, h.Unchecked, h.roomInDatabases()
	return s.render(w, r, http.StatusOK, "server_disk", texts.Of("server_disk.title"), view)
}
