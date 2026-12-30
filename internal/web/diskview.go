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
	Silent    []string  // the paths of those that do not answer
	Rows      []diskRow // the largest site first, then what is no site
	Measuring bool
}

// diskRow is something that takes room.
type diskRow struct {
	Name   texts.Text
	Path   string // where it leads, or ""
	Known  bool   // there is a number
	Amount texts.Text
	Grown  texts.Text   // or nil
	About  []texts.Text // its parts, or what it is
	Time   time.Time
	Notes  []texts.Text // what is wrong with the number
}

// nearerToFiles reports whether a disk runs out of files before it runs out of space.
func nearerToFiles(d api.Disk) bool {
	share := func(part, left uint64) float64 { return float64(part) / float64(max(1, part+left)) }
	return share(d.Files, d.FreeFiles) > share(d.Used, d.Free)
}

func (h *health) diskRowOf(u api.DiskUse) diskRow {
	row := diskRow{Known: !u.Time.IsZero(), Amount: sizeOf(u), Grown: grownBy(u), Time: u.Time}
	switch u.Name {
	case api.UseBackups:
		row.Name, row.Path = texts.Of("server_disk.backups"), "/backups"
	case api.UseMariaDB:
		row.Name, row.About = texts.Of("server_disk.mariadb"), []texts.Text{texts.Of("server_disk.without_databases")}
	default:
		row.Name = texts.Verbatim(u.Name)
		if i := slices.IndexFunc(h.Sites, func(site store.Site) bool { return site.Spec.Domain.String() == u.Name }); i >= 0 {
			row.Path = fmt.Sprintf("/sites/%d", h.Sites[i].ID)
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
	whole := true
	for _, u := range uses {
		rows = append(rows, h.diskRowOf(u))
		all += u.Bytes()
		whole = whole && !u.Time.IsZero() && !u.AtLeast && u.Failed == ""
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
	ask(r.Context(), s, &all, api.OpDiskUsage, api.DiskUsageQuery{Measure: true}, &h.Usage, &usageErr)
	all.Wait()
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
		view.Rows, view.Measuring = h.diskRows(), h.Usage.Measuring
	}
	view.Bars, view.Unknown = h.Warnings, h.Unchecked
	return s.render(w, r, http.StatusOK, "server_disk", texts.Of("server_disk.title"), view)
}
