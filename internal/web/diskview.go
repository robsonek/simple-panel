package web

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The page Disk space: one section for each disk, with a row for each thing that takes room on it. What is known about them
// comes from usage.go.

// mostOnDisk is how many sites a disk shows, the largest first. The others are folded.
const mostOnDisk = 10

type diskView struct {
	Bars    []diskBar
	Unknown []unchecked
	Disks   []oneDisk
}

// diskBar is a warning of the dashboard about a disk.
type diskBar struct {
	Kind  string // danger or warning
	Title string
	Text  texts.Text // how much the list below explains, and the way to what makes room, or nil if another bar says it
	disk  string     // the path
	More  string     // the whole text of the warning, folded

	// Who fills the disk, as far as that is known. This is never folded: it need not be one of the largest.
	Grown       []grownOnDisk
	MoreGrown   int
	Disable     bool // one of them is a site
	Open        bool // it is not known yet of all
	Unsure      []texts.Text
	MoreUnsure  int
	BackupsHere bool // on a disk with too little room, those can make some at once
}

type grownOnDisk struct {
	Name texts.Text
	Path string // where the site is turned off, or ""
	By   texts.Text
}

// oneDisk is the section of a disk.
type oneDisk struct {
	usedDisk
	Asked  bool      // the agent has said what is on the disks
	Looked time.Time // when the disk was as full as the page says, if that is not right now

	Rows     []diskRow
	More     []diskRow  // the smaller sites, folded
	Together texts.Text // what these take, or nil if none has a number
	Missing  int        // so many of them have none
	Doubt    bool       // one of those that there are is not a whole one
	Besides  []diskRow  // what is no site
}

// diskRow is something that takes room.
type diskRow struct {
	Name    texts.Text
	Path    string     // where it leads, or ""
	About   texts.Text // more about what it is, or nil
	Known   bool       // there is a number
	Amount  texts.Text
	Parts   []texts.Text
	Counted time.Time
	Notes   []texts.Text // what is wrong with the number
}

// amount is what the disk runs out of first, and the size besides if that is something else.
func (d usedDisk) amount(a api.Amount, atLeast bool) (amount texts.Text, size []texts.Text) {
	switch {
	case !d.ByFiles:
		return sizeOf(a.Bytes, atLeast), nil
	case atLeast:
		amount = texts.Of("server_disk.at_least_files", "n", a.Files)
	default:
		amount = texts.Of("server_disk.number_of_files", "n", a.Files)
	}
	return amount, []texts.Text{sizeOf(a.Bytes, atLeast)}
}

func (d usedDisk) siteRow(of siteSpace) diskRow {
	row := diskRow{Name: texts.Verbatim(of.Domain.String()), Amount: of.Size(), Notes: of.Notes()}
	if of.ID != 0 {
		row.Path = fmt.Sprintf("/sites/%d", of.ID)
	}
	if of.Last == nil {
		return row
	}
	row.Known, row.Counted = true, of.Last.Time
	row.Amount, row.Parts = d.amount(of.Amount, of.AtLeast)
	for _, part := range of.Parts {
		row.Parts = append(row.Parts, part.Text())
	}
	return row
}

func (d usedDisk) otherRow(other otherSpace) diskRow {
	row := diskRow{Name: texts.Of("server_disk.mariadb"), About: texts.Of("server_disk.without_databases")}
	if other.Name == api.UseBackups {
		row = diskRow{Name: texts.Of("server_disk.backups"), Path: "/backups"}
	}
	switch {
	case other.Missing:
		row.Amount = texts.Of("server_disk.not_counted")
		return row
	case other.Time.IsZero():
		row.Amount, row.Notes = texts.Of("server_disk.not_known"), []texts.Text{texts.Of("server_disk.not_counted_why")}
		return row
	}
	row.Known, row.Counted = true, other.Time
	row.Amount, row.Parts = d.amount(other.Amount, other.AtLeast)
	if other.AtLeast {
		row.Notes = append(row.Notes, texts.Of("server_disk.too_much"))
	}
	if other.Old {
		row.Notes = append(row.Notes, texts.Of("server_disk.overdue"))
	}
	return row
}

// foldRest puts the smaller sites into the line that unfolds.
func (d *oneDisk) foldRest(sites []siteSpace) {
	var all api.Amount
	atLeast := false
	for _, site := range sites {
		d.More = append(d.More, d.siteRow(site))
		all.Bytes, all.Files = all.Bytes+site.Amount.Bytes, all.Files+site.Amount.Files
		atLeast = atLeast || site.Last == nil || site.AtLeast
		if site.Last == nil {
			d.Missing++
		} else if !site.whole() {
			d.Doubt = true
		}
	}
	if d.Missing < len(sites) {
		d.Together, _ = d.amount(all, atLeast)
	}
}

// inUse is an amount of what the disk runs out of first.
func (d usedDisk) inUse(n int64) texts.Text {
	if d.ByFiles {
		return texts.Of("server_disk.number_of_files", "n", n)
	}
	return texts.Verbatim(humanSize(n))
}

// findRest is where the documentation has the command that shows what is in no number.
var findRest = sync.OnceValue(func() string {
	address, err := documentation().Address("server.md#what-takes-space-on-the-disk")
	if err != nil {
		panic(err) // a test opens the page
	}
	return address
})

var seeRoom = texts.Of("server_disk.see_room", "room", "#room-title")

// explained says whether the list of a disk names what takes the most, or how much of what is used it leaves open. Whoever
// has a full disk must not look at the wrong things because the largest one is in no number.
func (d oneDisk) explained() texts.Text {
	const room = "#room-title"
	if !d.Mapped {
		return seeRoom
	}
	used, rest := int64(min(d.Used, 1<<62)), d.Rest
	if d.ByFiles {
		used = int64(min(d.Files, 1<<62))
		rest = used
		for _, site := range d.Sites {
			rest -= site.Amount.Files
		}
		for _, other := range d.Others {
			rest -= other.Files
		}
		rest = max(0, rest)
	}
	switch {
	case !d.RestAtMost && rest <= used/2:
		return texts.Of("server_disk.takes_the_most", "room", room)
	case rest == 0:
		return texts.Of("server_disk.numbers_in_doubt", "room", room)
	}
	return texts.Of("server_disk.not_explained", "rest", d.inUse(rest), "used", d.inUse(used), "find", findRest(), "room", room)
}

// whoFills adds to a bar what the agent knows about who fills the disk.
func (h *health) whoFills(bar *diskBar, g *api.Growing) {
	name := func(name string) texts.Text {
		if part := partNames[name]; part != nil {
			return part
		}
		return texts.Verbatim(name)
	}
	for _, one := range g.By {
		grown := grownOnDisk{Name: name(one.Name), By: texts.Verbatim(humanSize(one.More))}
		if g.Files {
			grown.By = texts.Of("server_disk.number_of_files", "n", one.More)
		}
		if partNames[one.Name] == nil {
			bar.Disable = true
			if i := slices.IndexFunc(h.Sites, func(site store.Site) bool { return site.Spec.Domain.String() == one.Name }); i >= 0 {
				grown.Path = fmt.Sprintf("/sites/%d/settings", h.Sites[i].ID)
			}
		}
		bar.Grown = append(bar.Grown, grown)
	}
	for _, one := range g.Unsure {
		bar.Unsure = append(bar.Unsure, name(one))
	}
	bar.MoreGrown, bar.MoreUnsure, bar.Open = g.MoreBy, g.MoreUnsure, g.Open > 0 || len(g.OpenOthers) > 0
}

// barsAbout are the warnings about disks, the dangerous first.
func (h *health) barsAbout(disks []oneDisk) (bars []diskBar) {
	for _, w := range h.Warnings {
		bar := diskBar{Kind: w.Kind, Title: w.Title, More: w.Text, Text: seeRoom, disk: strings.Join(w.Names, " ")}
		at := slices.IndexFunc(disks, func(d oneDisk) bool { return slices.Contains(w.Names, d.Path) })
		if at >= 0 {
			bar.Text = disks[at].explained()
			bar.BackupsHere = slices.ContainsFunc(disks[at].Others, func(o otherSpace) bool { return o.Name == api.UseBackups && o.Bytes > 0 })
		}
		if at >= 0 && h.Usage != nil && w.Key == "disk-growing" {
			if i := slices.IndexFunc(h.Usage.Disks, func(d api.DiskUse) bool { return slices.Contains(w.Names, d.Path) }); i >= 0 && h.Usage.Disks[i].Growing != nil {
				g := h.Usage.Disks[i].Growing
				if h.whoFills(&bar, g); g.Files != disks[at].ByFiles { // the list has the other ones first
					bar.Text = seeRoom
				}
			}
		}
		bars = append(bars, bar)
	}
	slices.SortStableFunc(bars, func(x, y diskBar) int { return cmp.Compare(x.Kind, y.Kind) }) // danger, then warning
	for i, bar := range bars {
		if slices.ContainsFunc(bars[:i], func(before diskBar) bool { return before.disk == bar.disk }) { // one is full, and fills
			bars[i].Text, bars[i].BackupsHere = nil, false
		}
	}
	return bars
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
	ask(r.Context(), s, &all, api.OpDiskUsage, api.DiskUsageQuery{}, &h.Usage, &usageErr)
	all.Wait()
	switch {
	case statusErr != nil:
		h.cannotCheck("how full the disks are right now", agentProblem(statusErr))
	case len(h.Server.Disks)+len(h.Server.UnknownDisks) == 0:
		h.cannotCheck("how full the disks are right now", inAgentLog)
		h.Server = nil // what was known at the last look is better than nothing
	default:
		h.aboutFullDisks(s.now())
	}
	if usageErr != nil {
		h.cannotCheck("what is on the disks", agentProblem(usageErr))
	} else {
		h.aboutGrowth(s.now())
	}
	view := diskView{Unknown: h.Unchecked}
	now := s.now()
	for _, disk := range h.usedDisks(now) {
		of := oneDisk{usedDisk: disk, Asked: h.Usage != nil}
		if h.Server == nil && h.Usage != nil {
			of.Looked = h.Usage.Looked
		}
		most := min(len(disk.Sites), mostOnDisk)
		for _, site := range disk.Sites[:most] {
			of.Rows = append(of.Rows, disk.siteRow(site))
		}
		of.foldRest(disk.Sites[most:])
		for _, other := range disk.Others {
			of.Besides = append(of.Besides, disk.otherRow(other))
		}
		view.Disks = append(view.Disks, of)
	}
	view.Bars = h.barsAbout(view.Disks)
	return s.render(w, r, http.StatusOK, "server_disk", texts.Of("server_disk.title"), view)
}
