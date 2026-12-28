package web

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	diskPath, diskLink = "/server/disk", "Show what is on it"

	// mostNamed is how many of the largest a text names.
	mostNamed = 3

	// oldLook is the age from which on it is said when the agent has looked at the disks, which it does every ten minutes.
	oldLook = time.Hour

	// hurryLeft is how soon a disk has to be full for a danger.
	hurryLeft = 6 * time.Hour

	// oldCount is the age from which on it is said with a number when it was counted. With many large sites that is
	// nothing unusual.
	oldCount = 7 * day

	// oldOther is that for the backups and MariaDB, which are counted every six hours, whatever the sites need.
	oldOther = 30 * time.Hour
)

var partTitles = map[string]string{api.UseFiles: "files", api.UseDatabases: "databases", api.UseLogs: "logs", api.UseRedis: "Redis", api.UseTemporary: "temporary files"}

// otherTitles are the names of what takes space besides the sites.
var otherTitles = map[string]string{api.UseBackups: "the backups on this server", api.UseMariaDB: "MariaDB itself"}

// everyPart is for a site as a whole, wherever its parts are.
var everyPart = []string{api.UseFiles, api.UseDatabases, api.UseLogs, api.UseRedis, api.UseTemporary}

// namedAmount is one part of what a site takes.
type namedAmount struct {
	Name string
	api.Amount
}

// siteSpace is what a site takes of a disk, or as a whole.
type siteSpace struct {
	api.SiteUse
	ID     int64 // 0 if the panel does not list it
	Amount api.Amount
	Parts  []namedAmount // without those that are empty
	// AtLeast: it can be more, on this disk.
	AtLeast bool
	Old     bool // see oldCount
	// Elsewhere: its directory is on a disk of its own, so its files are not in Amount.
	Elsewhere bool
	holds     []string
}

// spaceOf describes what of a site is on a disk that holds these parts.
func (h *health) spaceOf(use api.SiteUse, holds []string, now time.Time) siteSpace {
	of := siteSpace{SiteUse: use, holds: holds}
	of.AtLeast = use.Failed != "" && holdsSites(holds)
	if site := h.site(use.Domain); site != nil {
		of.ID = site.ID
	}
	c := use.Last
	if c == nil {
		return of
	}
	of.Old = now.Sub(c.Time) > oldCount
	for part, amount := range partsOf(c) {
		if !slices.Contains(holds, part) {
			continue
		}
		of.Amount.Bytes, of.Amount.Files = of.Amount.Bytes+amount.Bytes, of.Amount.Files+amount.Files
		if amount.Bytes > 0 {
			of.Parts = append(of.Parts, namedAmount{partTitles[part], amount})
		}
	}
	of.AtLeast = of.AtLeast || c.AtLeastOn(holds)
	slices.SortFunc(of.Parts, func(x, y namedAmount) int { return cmp.Or(cmp.Compare(y.Bytes, x.Bytes), cmp.Compare(x.Name, y.Name)) })
	return of
}

// holdsSites reports whether a disk that holds these parts can have something of a site.
func holdsSites(holds []string) bool {
	return slices.ContainsFunc(everyPart, func(part string) bool { return slices.Contains(holds, part) })
}

func partsOf(c *api.SiteCount) map[string]api.Amount {
	databases := api.Amount{}
	for _, db := range c.Databases {
		databases.Bytes, databases.Files = databases.Bytes+db.Bytes, databases.Files+db.Files
	}
	return map[string]api.Amount{api.UseFiles: c.Files, api.UseDatabases: databases, api.UseLogs: c.Logs, api.UseRedis: c.Redis, api.UseTemporary: c.Temporary}
}

// Size is the number in words, also if there is none.
func (s siteSpace) Size() string {
	switch {
	case s.Last == nil && s.Failed != "":
		return "not known"
	case s.Last == nil:
		return "not counted yet"
	case s.AtLeast:
		return "at least " + humanSize(s.Amount.Bytes)
	}
	return humanSize(s.Amount.Bytes)
}

// Notes says what is missing in the number, on this disk.
func (s siteSpace) Notes() (notes []string) {
	c := s.Last
	if c == nil {
		return nil
	}
	if s.Elsewhere {
		notes = append(notes, "The directory of this site is on a disk of its own. Its files are not on this one and not counted here, and the panel does not look at how full that disk is.")
	}
	here := func(part string) bool { return slices.Contains(s.holds, part) }
	seen := here(api.UseFiles) || here(api.UseRedis) || here(api.UseTemporary) // what these two are about
	if seen && c.Unseen > 0 {
		notes = append(notes, fmt.Sprintf("Directories or files that the site has closed or moved during the count, or that are on another disk or too deep to look at: %d.", c.Unseen))
	}
	if seen && c.Late {
		notes = append(notes, "The count took too long and was ended.")
	}
	var unknown, cut []string
	for _, part := range c.Unknown {
		if name := cmp.Or(partTitles[part], part); !here(part) {
			continue
		} else if partsOf(c)[part].Files > 0 {
			cut = append(cut, name)
		} else {
			unknown = append(unknown, name)
		}
	}
	if len(cut) > 0 {
		notes = append(notes, "Not counted as a whole: "+enumerate(cut)+".")
	}
	if len(unknown) > 0 {
		notes = append(notes, "Not known: "+enumerate(unknown)+".")
	}
	return notes
}

// otherSpace is what something else than a site takes.
type otherSpace struct {
	api.OtherUse
	Missing bool // it was not counted yet
	Old     bool // see oldOther
}

// usedDisk is a disk with what is on it.
type usedDisk struct {
	api.Disk
	Silent bool // it does not answer, and nothing else here is known
	Mapped bool // it is known what is on it
	// ByFiles: it runs out of files before it runs out of space, so those with the most files come first.
	ByFiles bool
	Sites   []siteSpace // the largest first, those without a number last
	Others  []otherSpace
	Lost    []string // what is on a disk, perhaps on this one, that did not answer at the last look
	Rest    int64    // in bytes, what is used and in nothing of these
	// RestAtMost: something of these was not counted, or not as a whole, so it is in Rest.
	RestAtMost bool
}

// MostFiles is how many there can be, or 0.
func (d usedDisk) MostFiles() uint64 { return d.Files + d.FreeFiles }

// usedDisks returns all disks. How full they are comes from right now, if the agent has told that.
func (h *health) usedDisks(now time.Time) (all []usedDisk) {
	holds := map[string][]string{}
	var disks []api.Disk
	var silent []string
	if h.Usage != nil {
		for _, d := range h.Usage.Disks {
			holds[d.Path], disks = d.Holds, append(disks, d.Disk)
		}
		silent = h.Usage.UnknownDisks
	}
	if h.Server != nil {
		disks, silent = h.Server.Disks, h.Server.UnknownDisks
	}
	lost := h.lost(silent)
	for _, d := range disks {
		here, mapped := holds[d.Path]
		disk := h.usedDisk(d, here, mapped, now)
		if mapped && len(lost) > 0 {
			disk.Lost, disk.RestAtMost = lost, true
		}
		all = append(all, disk)
	}
	for _, path := range silent {
		all = append(all, usedDisk{Disk: api.Disk{Path: path}, Silent: true})
	}
	return all
}

// lost names what is on no disk, because that did not answer at the last look and is not among those that are silent now.
func (h *health) lost(silent []string) (names []string) {
	if h.Usage == nil || !slices.ContainsFunc(h.Usage.UnknownDisks, func(path string) bool { return !slices.Contains(silent, path) }) {
		return nil
	}
	for _, part := range slices.Concat(everyPart, []string{api.UseBackups, api.UseMariaDB}) {
		if !slices.ContainsFunc(h.Usage.Disks, func(d api.DiskUse) bool { return slices.Contains(d.Holds, part) }) {
			names = append(names, cmp.Or(otherTitles[part], partTitles[part]))
		}
	}
	return names
}

func (h *health) usedDisk(d api.Disk, holds []string, mapped bool, now time.Time) usedDisk {
	disk := usedDisk{Disk: d, Mapped: mapped, Rest: int64(min(d.Used, 1<<62))}
	disk.ByFiles = share(d.Files, d.Files+d.FreeFiles) > share(d.Used, d.Used+d.Free)
	if !disk.Mapped {
		return disk
	}
	for _, use := range h.Usage.Sites {
		here, own := holds, use.Last != nil && use.Last.OwnDisk && slices.Contains(holds, api.UseFiles)
		if own {
			here = use.Last.Here(holds)
		}
		of := h.spaceOf(use, here, now)
		of.Elsewhere = own
		certain := of.Last != nil && !of.AtLeast && !of.Overdue && !of.Old || !holdsSites(holds)
		if of.Amount == (api.Amount{}) && certain && !own {
			continue // nothing of it is here
		}
		disk.Sites = append(disk.Sites, of)
		disk.Rest -= of.Amount.Bytes
		disk.RestAtMost = disk.RestAtMost || of.Last == nil || of.AtLeast || of.Overdue || of.Old
	}
	size := func(a api.Amount) int64 {
		if disk.ByFiles {
			return a.Files
		}
		return a.Bytes
	}
	slices.SortStableFunc(disk.Sites, func(x, y siteSpace) int { return cmp.Compare(size(y.Amount), size(x.Amount)) })
	for _, name := range []string{api.UseBackups, api.UseMariaDB} {
		if !slices.Contains(holds, name) {
			continue
		}
		at := slices.IndexFunc(h.Usage.Others, func(o api.OtherUse) bool { return o.Name == name })
		if at < 0 {
			disk.Others, disk.RestAtMost = append(disk.Others, otherSpace{OtherUse: api.OtherUse{Name: name}, Missing: true}), true
			continue
		}
		other := otherSpace{OtherUse: h.Usage.Others[at]}
		other.Old = !other.Time.IsZero() && now.Sub(other.Time) > oldOther
		disk.Others = append(disk.Others, other)
		disk.Rest -= other.Bytes
		disk.RestAtMost = disk.RestAtMost || other.Time.IsZero() || other.AtLeast || other.Old
	}
	disk.Rest = max(0, disk.Rest) // what was deleted since the count
	return disk
}

func share(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) / float64(whole)
}

// largestOn is a sentence for a warning about the largest things on a disk that the panel knows of, or "".
func (h *health) largestOn(d api.Disk, now time.Time) string {
	if h.Usage == nil {
		return ""
	}
	i := slices.IndexFunc(h.Usage.Disks, func(one api.DiskUse) bool { return one.Path == d.Path })
	if i < 0 {
		return ""
	}
	disk := h.usedDisk(d, h.Usage.Disks[i].Holds, true, now)
	type known struct {
		text string
		size int64
		at   time.Time
	}
	var all []known
	add := func(name string, a api.Amount, atLeast bool, at time.Time) {
		one := known{text: humanSize(a.Bytes), size: a.Bytes, at: at}
		if disk.ByFiles {
			one.text, one.size = groupedDigits(a.Files)+" files", a.Files
		}
		if atLeast {
			one.text = "at least " + one.text
		}
		if one.text = name + " (" + one.text + ")"; one.size > 0 {
			all = append(all, one)
		}
	}
	for _, site := range disk.Sites {
		if site.Last != nil {
			add(site.Domain.String(), site.Amount, site.AtLeast, site.Last.Time)
		}
	}
	for _, other := range disk.Others {
		if !other.Time.IsZero() {
			add(cmp.Or(otherTitles[other.Name], other.Name), other.Amount, other.AtLeast, other.Time)
		}
	}
	if len(all) == 0 {
		if slices.ContainsFunc(disk.Sites, func(s siteSpace) bool { return s.Last == nil }) || slices.ContainsFunc(disk.Others, func(o otherSpace) bool { return o.Missing }) {
			return " What takes the most there is not known yet: the panel is still counting."
		}
		return ""
	}
	slices.SortStableFunc(all, func(x, y known) int { return cmp.Compare(y.size, x.size) })
	all = all[:min(len(all), mostNamed)]
	var names []string
	oldest := all[0].at
	for _, one := range all {
		names = append(names, one.text)
		if one.at.Before(oldest) {
			oldest = one.at
		}
	}
	text := " The largest there that the panel has counted: " + strings.Join(names, ", ") + ". These numbers are from " + oldest.UTC().Format("2 Jan 2006, 15:04 UTC") + " or later."
	if !disk.ByFiles && disk.Rest > int64(min(d.Used, 1<<62))/2 {
		text += " Most of what is used is in nothing that was counted."
	}
	return text
}

// aboutGrowth warns of a disk before it is full.
func (h *health) aboutGrowth(now time.Time) {
	const what, key = "whether a disk will be full soon", "disk-growing"
	switch {
	case h.Usage == nil:
		return
	case h.Usage.Looked.IsZero():
		h.cannotCheck(what, "The agent has started and has not looked at the disks yet.", key)
		return
	case now.Sub(h.Usage.Looked) > oldLook:
		h.cannotCheck(what, "The agent has not looked at the disks since "+h.Usage.Looked.UTC().Format("2 Jan 2006, 15:04 UTC")+". "+inAgentLog, key)
		return
	}
	if h.Server != nil {
		for _, disk := range h.Server.Disks { // or one that did not answer at the last look would be taken for well
			if !slices.ContainsFunc(h.Usage.Disks, func(d api.DiskUse) bool { return d.Path == disk.Path }) {
				h.cannotCheck("whether the disk with "+disk.Path+" will be full soon", "It did not answer when the agent last looked, or it is new. The agent looks again within ten minutes.", key)
			}
		}
	}
	for _, disk := range h.Usage.Disks {
		g := disk.Growing
		if g == nil {
			continue
		}
		w := warning{Key: key, Names: []string{disk.Path}, Kind: "warning", Path: diskPath, Link: diskLink, Title: fmt.Sprintf("The disk with %s will be full in about %s", disk.Path, inAbout(g.Left)), Text: growthText(g, disk)}
		if g.Files {
			w.Title = fmt.Sprintf("The disk with %s will have no room for another file in about %s", disk.Path, inAbout(g.Left))
		}
		if g.Left < hurryLeft {
			w.Kind = "danger"
		}
		h.warn(w)
	}
}

// inAbout is a time to come, for people.
func inAbout(left time.Duration) string {
	count := func(n time.Duration, what string) string {
		if n == 1 {
			return "1 " + what
		}
		return fmt.Sprintf("%d %ss", n, what)
	}
	switch {
	case left < 90*time.Minute:
		return count(max(1, left.Round(10*time.Minute)/(10*time.Minute))*10, "minute")
	case left < 48*time.Hour:
		return count(left.Round(time.Hour)/time.Hour, "hour")
	}
	return count(left/(24*time.Hour), "day")
}

// growthText says what to do, how fast it is, and who it is as far as that is certain. A mail has only its beginning.
// disk is as the agent has seen it: nothing is said about what is not on it.
func growthText(g *api.Growing, disk api.DiskUse) string {
	holds := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return slices.Contains(disk.Holds, part) })
	}
	amount := func(n int64) string {
		if g.Files {
			return groupedDigits(n) + " files"
		}
		return humanSize(n)
	}
	unsigned := func(n uint64) string { return amount(int64(min(n, 1<<62))) }
	in := map[time.Duration]string{20 * time.Minute: "20 minutes", 2 * time.Hour: "2 hours", 24 * time.Hour: "day"}
	text := "Make room before that, or get a larger disk: the page Disk space says what takes the most, and how to make room."
	if len(disk.Holds) == 0 {
		text = "Make room before that, or get a larger disk. The panel counts nothing that is on this one, so look on the server what takes the most."
	}
	text += fmt.Sprintf(" It grows by about %s every %s.", unsigned(g.Pace), cmp.Or(in[g.Span], g.Span.String()))
	named := func(names []string) (all []string) {
		for _, name := range names {
			all = append(all, cmp.Or(otherTitles[name], name))
		}
		return all
	}
	others := func(n int) string {
		switch n {
		case 0:
			return ""
		case 1:
			return " and 1 other"
		}
		return fmt.Sprintf(" and %d others", n)
	}
	site := false
	switch {
	case len(g.By) > 0:
		var grown []string
		for _, one := range g.By {
			site = site || otherTitles[one.Name] == ""
			grown = append(grown, fmt.Sprintf("%s by %s from %s to %s", cmp.Or(otherTitles[one.Name], one.Name), amount(one.More), one.From.UTC().Format("2 Jan, 15:04"), one.To.UTC().Format("2 Jan, 15:04 UTC")))
		}
		text += " This has grown: " + strings.Join(grown, "; ") + others(g.MoreBy) + "."
	case len(disk.Holds) == 0 || g.Open > 0:
	case g.Steady > 0 && len(g.Unsure) > 0:
		text += " None of the sites that could be counted has grown much."
	case g.Steady > 0 && len(g.OpenOthers) > 0:
		text += " None of the sites has grown much."
	case g.Steady > 0:
		text += " None of the sites has grown much: look at Everything else on the page Disk space."
	case len(g.Unsure)+len(g.OpenOthers) == 0:
		text += " Nothing that the panel counts there has grown much: look at Everything else on the page Disk space."
	}
	free := disk.Free
	if g.Files {
		free = disk.FreeFiles
	}
	left := unsigned(g.Room) + " were left"
	if g.Files {
		left = "room for " + unsigned(g.Room) + " was left"
	}
	if g.Room < free-free/10 { // or the time would not fit to what the page says is left
		text += " At the fullest moment of the last day, only " + left + ", and the time is counted from that."
	}
	open := named(g.OpenOthers)
	if g.Open == 1 {
		open = slices.Insert(open, 0, "1 site")
	} else if g.Open > 1 {
		open = slices.Insert(open, 0, fmt.Sprintf("%d sites", g.Open))
	}
	if len(open) > 0 {
		text += " It is not known yet how much " + enumerate(open) + " grew: that is being counted, which usually takes some hours."
	}
	if len(g.Unsure) > 0 {
		list := enumerate(named(g.Unsure))
		if g.MoreUnsure > 0 {
			list = strings.Join(named(g.Unsure), ", ") + others(g.MoreUnsure)
		}
		text += " Not counted as a whole, so nobody can tell for: " + list + "."
	}
	var ends []string
	if holds(api.UseDatabases, api.UseMariaDB) {
		ends = append(ends, "databases stop")
	}
	if holds(api.UseFiles, api.UseTemporary) {
		ends = append(ends, "uploads fail")
	}
	if holds(api.UseBackups) {
		ends = append(ends, "backups on this server stop")
	}
	if len(ends) == 0 {
		ends = []string{"nothing can be written to it any more"}
	}
	text += " Once the disk is full, " + enumerate(ends) + "."
	if site {
		text += " If nobody knows why a site grows, disable it until somebody does: its files stay, and its programs end."
	}
	return text
}

// aboutCounts says which sites were not counted for longer than they should.
func (h *health) aboutCounts() {
	if h.Usage == nil {
		return
	}
	for _, use := range h.Usage.Sites {
		site := h.site(use.Domain)
		if site == nil || !use.Overdue || h.troubles[site.ID] != nil { // which is said already
			continue
		}
		reason := "It was not counted for longer than it should be."
		if use.Failed != "" {
			reason = "The server could not count it. The page Disk space has the reason."
		}
		h.cannotCheckAt(use.Domain.String(), "how much disk "+use.Domain.String()+" takes", reason)
	}
}

// diskOf returns what a site takes, or nil if that is not known.
func (h *health) diskOf(domain ident.Domain, now time.Time) *status.SiteDisk {
	if h.Usage == nil {
		return nil
	}
	i := slices.IndexFunc(h.Usage.Sites, func(s api.SiteUse) bool { return s.Domain == domain })
	if i < 0 || h.Usage.Sites[i].Last == nil {
		return nil
	}
	use := h.Usage.Sites[i]
	of, parts := h.spaceOf(use, everyPart, now), partsOf(use.Last)
	return &status.SiteDisk{Counted: use.Last.Time.UTC().Truncate(time.Second), Bytes: of.Amount.Bytes, Files: of.Amount.Files, AtLeast: of.AtLeast, Old: of.Old,
		FileBytes: parts[api.UseFiles].Bytes, DatabaseBytes: parts[api.UseDatabases].Bytes, LogBytes: parts[api.UseLogs].Bytes, RedisBytes: parts[api.UseRedis].Bytes, TemporaryBytes: parts[api.UseTemporary].Bytes}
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
	for i := range h.Warnings {
		h.Warnings[i].Path = "" // it leads here
	}
	view := struct {
		*health
		Used   []usedDisk
		Looked time.Time // when the disks were as full as the page says, if that is not right now
	}{health: h, Used: h.usedDisks(s.now())}
	if h.Server == nil && h.Usage != nil {
		view.Looked = h.Usage.Looked
	}
	return s.render(w, r, http.StatusOK, "server_disk", "Disk space", view)
}

// siteOnDisk is the part of the overview of a site about its size.
func (s *server) siteOnDisk(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	view := struct {
		Space   siteSpace
		Problem string
	}{}
	usage, err := s.diskUse(r.Context(), &site.Spec.Domain)
	if err != nil {
		view.Problem = agentProblem(err)
	}
	i := slices.IndexFunc(usage.Sites, func(use api.SiteUse) bool { return use.Domain == site.Spec.Domain })
	if i >= 0 {
		view.Space = (&health{}).spaceOf(usage.Sites[i], everyPart, s.now())
	} else if err == nil {
		view.Problem = "The server does not have this site, or not yet."
	}
	return s.renderBlock(w, "sites_show", "site-disk", view)
}

// diskUse asks what one site takes, or what all of them do if site is nil.
func (s *server) diskUse(ctx context.Context, site *ident.Domain) (api.DiskUsage, error) {
	return callAgent[api.DiskUsage](ctx, s, api.OpDiskUsage, api.DiskUsageQuery{Site: site})
}

// sizesOf returns what the list says about the size of each site.
func (s *server) sizesOf(ctx context.Context, sites []store.Site) map[int64]texts.Text {
	sizes := map[int64]texts.Text{}
	usage, err := s.diskUse(ctx, nil)
	for _, site := range sites {
		i := slices.IndexFunc(usage.Sites, func(use api.SiteUse) bool { return use.Domain == site.Spec.Domain })
		switch {
		case err != nil, i < 0: // or the server does not have it
			sizes[site.ID] = texts.Of("sites_list.size_unknown")
		default:
			sizes[site.ID] = sizeInList((&health{}).spaceOf(usage.Sites[i], everyPart, s.now()))
		}
	}
	return sizes
}

// sizeInList is Size for the list of sites, with the day of the count if that is long ago.
func sizeInList(of siteSpace) texts.Text {
	if of.Last == nil && of.Failed != "" {
		return texts.Of("sites_list.size_unknown")
	} else if of.Last == nil {
		return texts.Of("sites_list.size_uncounted")
	}
	size, day, late := humanSize(of.Amount.Bytes), texts.Day(of.Last.Time), of.Overdue || of.Old
	switch {
	case of.AtLeast && late:
		return texts.Of("sites_list.size_at_least_on", "size", size, "day", day)
	case of.AtLeast:
		return texts.Of("sites_list.size_at_least", "size", size)
	case late:
		return texts.Of("sites_list.size_on", "size", size, "day", day)
	}
	return texts.Verbatim(size)
}
