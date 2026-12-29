package web

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	diskPath = "/server/disk"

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

// otherTitles are the names of what takes space besides the sites.
var otherTitles = map[string]texts.Text{api.UseBackups: texts.Of("server_disk.backups_in_text"), api.UseMariaDB: texts.Of("server_disk.mariadb_in_text")}

// partNames are the same for the page Disk space.
var partNames = map[string]texts.Text{api.UseFiles: texts.Of("server_disk.part_files"), api.UseDatabases: texts.Of("server_disk.part_databases"), api.UseLogs: texts.Of("server_disk.part_logs"),
	api.UseRedis: texts.Of("server_disk.part_redis"), api.UseTemporary: texts.Of("server_disk.part_temporary"), api.UseBackups: texts.Of("server_disk.backups_in_text"), api.UseMariaDB: texts.Of("server_disk.mariadb_in_text")}

// everyPart is for a site as a whole, wherever its parts are.
var everyPart = []string{api.UseFiles, api.UseDatabases, api.UseLogs, api.UseRedis, api.UseTemporary}

// namedAmount is one part of what a site takes.
type namedAmount struct {
	Part string
	api.Amount
}

// Text is the name and the size.
func (a namedAmount) Text() texts.Text {
	return texts.Of("server_disk.of_part", "part", partNames[a.Part], "size", texts.Size(a.Bytes))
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
			of.Parts = append(of.Parts, namedAmount{part, amount})
		}
	}
	of.AtLeast = of.AtLeast || c.AtLeastOn(holds)
	slices.SortFunc(of.Parts, func(x, y namedAmount) int { return cmp.Or(cmp.Compare(y.Bytes, x.Bytes), cmp.Compare(x.Part, y.Part)) })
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
func (s siteSpace) Size() texts.Text {
	switch {
	case s.Last == nil && s.Failed != "":
		return texts.Of("server_disk.not_known")
	case s.Last == nil:
		return texts.Of("server_disk.not_counted")
	}
	return sizeOf(s.Amount.Bytes, s.AtLeast)
}

func sizeOf(bytes int64, atLeast bool) texts.Text {
	if atLeast {
		return texts.Of("server_disk.at_least", "size", texts.Size(bytes))
	}
	return texts.Size(bytes)
}

// Notes says what is missing in the number on this disk, and why it is an old one: everything that is so.
func (s siteSpace) Notes() (notes []texts.Text) {
	add := func(is bool, note texts.Text) {
		if is {
			notes = append(notes, note)
		}
	}
	add(s.Elsewhere, texts.Of("server_disk.elsewhere"))
	if c := s.Last; c != nil {
		here := func(part string) bool { return slices.Contains(s.holds, part) }
		seen := here(api.UseFiles) || here(api.UseRedis) || here(api.UseTemporary) // what these two are about
		add(seen && c.Unseen > 0, texts.Of("server_disk.unseen", "n", c.Unseen))
		add(seen && c.Late, texts.Of("server_disk.late"))
		var unknown, cut []texts.Text
		for _, part := range c.Unknown {
			name := partNames[part]
			if name == nil {
				name = texts.Verbatim(part) // of a later agent
			}
			if !here(part) {
				continue
			} else if partsOf(c)[part].Files > 0 {
				cut = append(cut, name)
			} else {
				unknown = append(unknown, name)
			}
		}
		add(len(cut) > 0, texts.Of("server_disk.cut", "names", cut))
		add(len(unknown) > 0, texts.Of("server_disk.unknown_parts", "names", unknown))
	}
	if s.Tried.IsZero() {
		add(s.Failed != "", texts.Of("server_disk.failed", "reason", oneReason(s.Failed)))
	} else {
		add(s.Failed != "", texts.Of("server_disk.failed_at", "time", s.Tried, "reason", oneReason(s.Failed)))
	}
	add(s.Overdue, texts.Of("server_disk.overdue"))
	add(s.Old && !s.Overdue, texts.Of("server_disk.old"))
	return notes
}

// certain reports whether the number is a whole one, and not too old.
func (s siteSpace) certain() bool { return s.Last != nil && !s.AtLeast && !s.Overdue && !s.Old }

// whole reports whether the number is certain and all of the site is in it, also what is on another disk.
func (s siteSpace) whole() bool { return s.certain() && !s.Elsewhere }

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
	Lost    []texts.Text // what is on a disk, perhaps on this one, that did not answer at the last look
	Rest    int64        // in bytes, what is used and in nothing of these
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
func (h *health) lost(silent []string) (names []texts.Text) {
	if h.Usage == nil || !slices.ContainsFunc(h.Usage.UnknownDisks, func(path string) bool { return !slices.Contains(silent, path) }) {
		return nil
	}
	for _, part := range slices.Concat(everyPart, []string{api.UseBackups, api.UseMariaDB}) {
		if !slices.ContainsFunc(h.Usage.Disks, func(d api.DiskUse) bool { return slices.Contains(d.Holds, part) }) {
			names = append(names, partNames[part])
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
		certain := of.certain() || !holdsSites(holds)
		if of.Amount == (api.Amount{}) && certain && !own {
			continue // nothing of it is here
		}
		disk.Sites = append(disk.Sites, of)
		disk.Rest -= of.Amount.Bytes
		disk.RestAtMost = disk.RestAtMost || !of.certain()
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

// largestOn has the largest things on a disk that the panel knows of, for a warning, or is nil.
func (h *health) largestOn(d api.Disk, now time.Time) texts.Text {
	if h.Usage == nil {
		return nil
	}
	i := slices.IndexFunc(h.Usage.Disks, func(one api.DiskUse) bool { return one.Path == d.Path })
	if i < 0 {
		return nil
	}
	disk := h.usedDisk(d, h.Usage.Disks[i].Holds, true, now)
	type known struct {
		text texts.Text
		size int64
		at   time.Time
	}
	var all []known
	add := func(name texts.Text, a api.Amount, atLeast bool, at time.Time) {
		one := known{size: a.Bytes, at: at}
		if disk.ByFiles {
			one.size = a.Files
		}
		amount := amountOf(one.size, disk.ByFiles)
		if one.text = texts.Of("warnings.one_of_largest", "name", name, "size", amount); atLeast {
			one.text = texts.Of("warnings.one_of_largest_at_least", "name", name, "size", amount)
		}
		if one.size > 0 {
			all = append(all, one)
		}
	}
	for _, site := range disk.Sites {
		if site.Last != nil {
			add(texts.Verbatim(site.Domain.String()), site.Amount, site.AtLeast, site.Last.Time)
		}
	}
	for _, other := range disk.Others {
		if !other.Time.IsZero() {
			add(nameOnDisk(other.Name), other.Amount, other.AtLeast, other.Time)
		}
	}
	if len(all) == 0 {
		if slices.ContainsFunc(disk.Sites, func(s siteSpace) bool { return s.Last == nil }) || slices.ContainsFunc(disk.Others, func(o otherSpace) bool { return o.Missing }) {
			return texts.Of("warnings.largest_not_counted")
		}
		return nil
	}
	slices.SortStableFunc(all, func(x, y known) int { return cmp.Compare(y.size, x.size) })
	all = all[:min(len(all), mostNamed)]
	var names []texts.Text
	oldest := all[0].at
	for _, one := range all {
		names = append(names, one.text)
		if one.at.Before(oldest) {
			oldest = one.at
		}
	}
	text := texts.Of("warnings.largest", "names", texts.Commas(names), "time", oldest)
	if !disk.ByFiles && disk.Rest > int64(min(d.Used, 1<<62))/2 {
		text = texts.Sentences(text, texts.Of("warnings.largest_is_elsewhere"))
	}
	return text
}

// nameOnDisk is what something is called that takes room: a site, or one of partNames.
func nameOnDisk(name string) texts.Text {
	if other := otherTitles[name]; other != nil {
		return other
	}
	return texts.Verbatim(name)
}

// amountOf is a number of bytes or of files.
func amountOf(n int64, files bool) texts.Text {
	if files {
		return texts.Of("warnings.files", "n", n)
	}
	return texts.Size(n)
}

// stopsOn says what stops once a disk is full, by what is on it.
func stopsOn(holds []string) (all []texts.Text) {
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return slices.Contains(holds, part) })
	}
	if has(api.UseDatabases, api.UseMariaDB) {
		all = append(all, texts.Of("warnings.databases_stop"))
	}
	if has(api.UseFiles, api.UseTemporary) {
		all = append(all, texts.Of("warnings.uploads_fail"))
	}
	if has(api.UseBackups) {
		all = append(all, texts.Of("warnings.backups_stop"))
	}
	return all
}

// whenFull says it in a sentence, also if it is not known what is on the disk.
func (h *health) whenFull(path string) texts.Text {
	holds, known := h.holdsOf(path)
	stops := stopsOn(holds)
	switch {
	case !known:
		return texts.Of("warnings.once_full_unknown")
	case len(stops) == 0:
		return texts.Of("warnings.once_full_nothing")
	}
	return texts.Of("warnings.once_full", "what", stops)
}

func (h *health) holdsOf(path string) (holds []string, known bool) {
	if h.Usage == nil {
		return nil, false
	}
	i := slices.IndexFunc(h.Usage.Disks, func(d api.DiskUse) bool { return d.Path == path })
	if i < 0 {
		return nil, false
	}
	return h.Usage.Disks[i].Holds, true
}

// fullText is what a disk that is almost full leads to, and what to do.
func (h *health) fullText(path string) texts.Text {
	holds, _ := h.holdsOf(path)
	if len(stopsOn(holds)) == 3 {
		return texts.Of("warnings.disk_full_text")
	}
	text := []texts.Text{h.whenFull(path), texts.Of("warnings.make_room_on_disk")}
	if slices.Contains(holds, api.UseBackups) {
		text = append(text, texts.Of("warnings.keep_backups_shorter"))
	}
	return texts.Sentences(text...)
}

// aboutGrowth warns of a disk before it is full.
func (h *health) aboutGrowth(now time.Time) {
	const key = "disk-growing"
	what := texts.Of("unchecked.disk_full_soon")
	switch {
	case h.Usage == nil:
		return
	case h.Usage.Looked.IsZero():
		h.cannotCheck(what, texts.Of("unchecked.disks_not_yet"), key)
		return
	case now.Sub(h.Usage.Looked) > oldLook:
		h.cannotCheck(what, texts.Sentences(texts.Of("unchecked.disks_not_since", "time", h.Usage.Looked), inAgentLog), key)
		return
	}
	if h.Server != nil {
		for _, disk := range h.Server.Disks { // or one that did not answer at the last look would be taken for well
			if !slices.ContainsFunc(h.Usage.Disks, func(d api.DiskUse) bool { return d.Path == disk.Path }) {
				h.cannotCheck(texts.Of("unchecked.this_disk_full_soon", "path", disk.Path), texts.Of("unchecked.disk_was_silent"), key)
			}
		}
	}
	for _, disk := range h.Usage.Disks {
		g := disk.Growing
		if g == nil {
			continue
		}
		w := warning{Key: key, Names: []string{disk.Path}, Kind: "warning", Path: diskPath, Link: texts.Of("warnings.show_disk"), Title: texts.Of("warnings.disk_growing", "path", disk.Path, "in", inAbout(g.Left)), Text: growthText(g, disk)}
		if g.Files {
			w.Title = texts.Of("warnings.disk_growing_files", "path", disk.Path, "in", inAbout(g.Left))
		}
		if g.Left < hurryLeft {
			w.Kind = "danger"
		}
		h.warn(w)
	}
}

// inAbout is a time to come, for people.
func inAbout(left time.Duration) texts.Text {
	minutes, hours, days := roughly(left)
	switch {
	case minutes > 0:
		return texts.Of("warnings.minutes", "n", minutes)
	case hours > 0:
		return texts.Of("warnings.hours", "n", hours)
	}
	return texts.Of("warnings.days", "n", days)
}

// growsEvery says how fast a disk fills up.
func growsEvery(size texts.Text, span time.Duration) texts.Text {
	minutes, hours, days := roughly(span)
	switch {
	case minutes > 0:
		return texts.Of("warnings.grows_every_minutes", "size", size, "n", minutes)
	case hours > 0:
		return texts.Of("warnings.grows_every_hours", "size", size, "n", hours)
	}
	return texts.Of("warnings.grows_every_days", "size", size, "n", days)
}

// roughly returns a time in the unit that people would take for it, and 0 for the others.
func roughly(d time.Duration) (minutes, hours, days int) {
	switch {
	case d < 90*time.Minute:
		return int(max(1, d.Round(10*time.Minute)/(10*time.Minute)) * 10), 0, 0
	case d < 48*time.Hour:
		return 0, int(d.Round(time.Hour) / time.Hour), 0
	}
	return 0, 0, int(d / (24 * time.Hour))
}

// growthText says what to do, how fast it is, and who it is as far as that is certain. A mail has only its beginning.
// disk is as the agent has seen it: nothing is said about what is not on it.
func growthText(g *api.Growing, disk api.DiskUse) texts.Text {
	unsigned := func(n uint64) texts.Text { return amountOf(int64(min(n, 1<<62)), g.Files) }
	var text []texts.Text
	add := func(is bool, sentence texts.Text) {
		if is {
			text = append(text, sentence)
		}
	}
	add(len(disk.Holds) > 0, texts.Of("warnings.make_room"))
	add(len(disk.Holds) == 0, texts.Of("warnings.make_room_uncounted"))
	pace := unsigned(g.Pace)
	add(g.Span == 24*time.Hour, texts.Of("warnings.grows_every_day", "size", pace))
	add(g.Span != 24*time.Hour, growsEvery(pace, g.Span))
	named := func(names []string) (all []texts.Text) {
		for _, name := range names {
			all = append(all, nameOnDisk(name))
		}
		return all
	}
	site := false
	switch {
	case len(g.By) > 0:
		var grown []texts.Text
		for _, one := range g.By {
			site = site || otherTitles[one.Name] == nil
			grown = append(grown, texts.Of("warnings.grown_by", "name", nameOnDisk(one.Name), "size", amountOf(one.More, g.Files), "from", texts.Lately(one.From), "to", texts.Lately(one.To)))
		}
		add(g.MoreBy <= 0, texts.Of("warnings.grown", "names", texts.Semicolons(grown)))
		add(g.MoreBy > 0, texts.Of("warnings.grown_and_others", "names", texts.Semicolons(grown), "n", g.MoreBy))
	case len(disk.Holds) == 0 || g.Open > 0:
	case g.Steady > 0 && len(g.Unsure) > 0:
		text = append(text, texts.Of("warnings.none_of_counted_grown"))
	case g.Steady > 0 && len(g.OpenOthers) > 0:
		text = append(text, texts.Of("warnings.no_site_grown"))
	case g.Steady > 0:
		text = append(text, texts.Of("warnings.no_site_grown_look"))
	case len(g.Unsure)+len(g.OpenOthers) == 0:
		text = append(text, texts.Of("warnings.nothing_grown_look"))
	}
	free := disk.Free
	if g.Files {
		free = disk.FreeFiles
	}
	if g.Room < free-free/10 { // or the time would not fit to what the page says is left
		add(!g.Files, texts.Of("warnings.fullest", "size", unsigned(g.Room)))
		add(g.Files, texts.Of("warnings.fullest_files", "size", unsigned(g.Room)))
	}
	open := named(g.OpenOthers)
	if g.Open > 0 {
		open = slices.Insert(open, 0, texts.Of("warnings.number_of_sites", "n", g.Open))
	}
	add(len(open) > 0, texts.Of("warnings.still_counted", "names", open))
	if len(g.Unsure) > 0 {
		add(g.MoreUnsure <= 0, texts.Of("warnings.unsure", "names", named(g.Unsure)))
		add(g.MoreUnsure > 0, texts.Of("warnings.unsure_and_others", "names", texts.Commas(named(g.Unsure)), "n", g.MoreUnsure))
	}
	ends := stopsOn(disk.Holds)
	add(len(ends) > 0, texts.Of("warnings.once_full", "what", ends))
	add(len(ends) == 0, texts.Of("warnings.once_full_nothing"))
	add(site, texts.Of("warnings.disable_growing"))
	return texts.Sentences(text...)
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
		reason := texts.Of("server_disk.overdue")
		if use.Failed != "" {
			reason = texts.Of("unchecked.count_failed")
		}
		h.cannotCheckAt(use.Domain.String(), texts.Of("unchecked.disk_of", "site", use.Domain), reason)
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
	size, day, late := texts.Size(of.Amount.Bytes), texts.Day(of.Last.Time), of.Overdue || of.Old
	switch {
	case of.AtLeast && late:
		return texts.Of("sites_list.size_at_least_on", "size", size, "day", day)
	case of.AtLeast:
		return texts.Of("sites_list.size_at_least", "size", size)
	case late:
		return texts.Of("sites_list.size_on", "size", size, "day", day)
	}
	return size
}
