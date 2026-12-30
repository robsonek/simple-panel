package web

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The dashboard is the first page after the login, and often the only one that somebody opens. On top is what is
// dangerous, with the button that solves it, then what nobody could look at, then what can wait, one row for each thing. It
// has the warnings of health, which are also those of "simple-panel status" and of the mails.

type dashboard struct {
	Bars       []bar
	Look       []bar        // of kindLook, orange
	MoreBars   []bar        // those beyond mostBars, folded into one that names each of them
	MoreNames  texts.Text   // their titles
	Pending    *updatesView // for the bar that finishes an installation
	Unknown    []unchecked
	Silent     bool       // the agent has answered nothing at all, which is one of the bars
	Calm       texts.Text // if there is nothing of all that, and nothing that can wait
	Waiting    []waitingRow
	Hidden     []warning  // by somebody
	HiddenLine texts.Text // how many these are
	Advice     *adviceLine
	Server     serverFacts
	Sites      sitesFacts
	Jobs       []store.Job
}

const (
	shownJobs = 5

	// mostBars is how many dangerous things have a bar of their own. Those of several sites are one each.
	mostBars = 8

	// namedSites is how many sites a bar or a row names. All of them are below it, folded.
	namedSites = 5
)

// waitingRow is something that can wait: its title, and the rest folded.
type waitingRow struct {
	Title, Text texts.Text
	Command     string
	Path        string // where it is solved, or "". Then the row is unfolded, because the text is all there is
	Link        texts.Text
	Many        *sameTrouble // in place of Text, Command and Path
	Hide        []string     // see hideable
}

// sameTrouble is one kind of trouble of several sites, or of several sources of updates.
type sameTrouble struct {
	Names  []namedPlace // of the first ones
	Others int          // how many more there are
	Each   []warning
}

type namedPlace struct{ Name, Path string }

// adviceLine leads to the recommendations on the page Server.
type adviceLine struct {
	N     int
	First texts.Text
	To    string // the ID of the only one, or of the section
}

// worstFirst are the keys of what is dangerous for the whole server, in the order of the bars. After them come single sites,
// and then the backups, whose loss is only noticed if something else happens as well.
var worstFirst = []string{
	"service-down", "service-missing", "agent-stopped", "nginx-config", "disk-full", "firewall-off", "firewall-open", "ssh-down",
	"packages-broken", "updates-failed", "updates-off",
}

// urgency is the place of a warning on the page. The lowest comes first.
func (h *health) urgency(w warning) int {
	switch at := slices.Index(worstFirst, w.Key); {
	case w.Key == "nginx-config" && h.nginxIsDown(): // it is why nginx does not run, and to start it helps only afterwards
		return -1
	case strings.HasPrefix(w.Key, "backup-") || w.Path == "/backups":
		return len(worstFirst) + 2
	case at < 0 || w.Site != "":
		return len(worstFirst) + 1
	default:
		return at
	}
}

func (s *server) home(w http.ResponseWriter, r *http.Request) error {
	s.importSites(r)
	h, err := s.pageHealth(r.Context())
	if err != nil {
		return err
	}
	rules, err := s.Store.Firewall(r.Context())
	if err != nil {
		return err
	}
	if h.Server != nil { // so the other pages need not wait until they ask again who can log in over SSH
		s.sshMu.Lock()
		s.sshAskAfter = time.Time{}
		s.sshMu.Unlock()
	}
	view := s.dashboardOf(r.Context(), h, rules)
	if view.Jobs, err = s.Store.RecentJobs(r.Context(), shownJobs); err != nil {
		return err
	}
	return s.render(w, r, http.StatusOK, "dashboard", texts.Of("dashboard.title"), view)
}

func (s *server) dashboardOf(ctx context.Context, h *health, rules store.FirewallRules) dashboard {
	ctx, cancel := context.WithTimeout(ctx, s.agentTimeout/2) // it is only asked again if it has answered nothing in all of that time
	defer cancel()
	agent, now := s.agentState(ctx, h), s.now()
	h.withoutAgent(agent)
	firewall := h.firewallFact(rules)
	h.Warnings = slices.Concat(h.sshTroubles(), h.Warnings, h.notes(firewall, now))
	h.Unchecked = append(h.Unchecked, h.NotKnown...)
	slices.SortStableFunc(h.Warnings, func(x, y warning) int {
		return cmp.Or(cmp.Compare(severity(x), severity(y)), cmp.Compare(h.urgency(x), h.urgency(y)))
	})

	for i := range h.Warnings {
		h.leadsSomewhere(&h.Warnings[i])
	}
	var hidden []warning
	h.Warnings = slices.DeleteFunc(h.Warnings, func(w warning) bool {
		if h.hides(w) {
			hidden = append(hidden, w)
			return true
		}
		return false
	})

	view := dashboard{Hidden: hidden, HiddenLine: texts.Of("dashboard.hidden", "count", texts.Count(int64(len(hidden)))), Pending: h.updatesView(now), Unknown: h.Unchecked, Silent: h.silent()}
	rows, _ := h.serviceRows()
	said := map[string]bool{}
	for _, w := range h.Warnings {
		many := h.alike(w)
		if len(many) > 0 {
			kind := w.Key + " " + w.Kind
			if said[kind] {
				continue
			}
			said[kind] = true
		}
		switch {
		case w.Kind == kindLook:
			view.Look = append(view.Look, bar{Title: w.Title, Text: w.Text, Path: w.Path, Link: w.Link})
		case w.Kind != "danger":
			view.Waiting = append(view.Waiting, waitingRowOf(w, many))
		case len(many) > 0:
			view.Bars = append(view.Bars, bar{Title: titleOfMany(w.Key, many), Many: sameTroubleOf(many), Hide: hideable(many...)})
		default:
			if one, ok := h.barOf(w, rows, now); ok {
				one.Hide = hideable(w)
				view.Bars = append(view.Bars, one.fromElsewhere())
			}
		}
	}
	if len(view.Bars) > mostBars+1 { // or the line about the others would take as much room as the last one
		view.Bars, view.MoreBars = view.Bars[:mostBars], view.Bars[mostBars:]
		var titles []texts.Text
		for _, one := range view.MoreBars {
			titles = append(titles, one.Title)
		}
		view.MoreNames = texts.Semicolons(titles)
	}
	view.Advice = h.adviceLine()
	view.Server, view.Sites = h.serverFacts(now), h.sitesFacts()
	view.Server.Firewall = firewall
	switch {
	case len(h.Warnings) > 0 || len(h.Unchecked) > 0 || h.Server == nil:
	case view.Advice != nil || len(hidden) > 0 || len(h.Hidden) > 0 || len(h.Skipped) > 0 || view.Server.odd() || len(h.doubtsAboutAdvice()) > 0: // or something was not looked at, such as a site that is being changed
		view.Calm = texts.Of("dashboard.nothing_now")
	default:
		view.Calm = texts.Of("dashboard.in_order")
	}
	return view
}

// silent reports whether the agent has answered nothing at all.
func (h *health) silent() bool {
	return h.Server == nil && h.Services == nil && h.Updates == nil && h.Backups == nil && h.Certificates == nil && h.Files == nil &&
		h.Firewall == nil && h.Check == nil && h.Nginx == nil && h.Settings == nil && h.Notify == nil && h.Usage == nil
}

const (
	// noKey is the key of a warning that is only on the dashboard: a page to which it leads has it on top, or in orange, but it
	// is no problem for the report and the mails, because nobody has to be woken up for it.
	noKey = ""

	// kindLook is the kind of one that is no danger to the server, but keeps out those for whom it is there. It is a bar as well.
	kindLook = "look"
)

// notes are the warnings without a key. The dashboard must not be calmer than the pages Firewall and Backups.
func (h *health) notes(firewall firewallFact, now time.Time) []warning {
	var notes []warning
	note := func(is bool, w warning) {
		if w.Key = noKey; is {
			notes = append(notes, w)
		}
	}
	toFirewall := texts.Of("warnings.go_to_firewall")
	note(firewall.Differs, warning{Key: noKey, Kind: "danger", Title: texts.Of("dashboard.firewall_differs"), Text: texts.Of("dashboard.firewall_differs_text"), Path: "/firewall", Link: toFirewall})
	title := texts.Of("dashboard.ports_closed", "n", len(firewall.Closed))
	if firewall.Partly {
		title = texts.Of("dashboard.ports_partly", "n", len(firewall.Closed))
	}
	note(len(firewall.Closed) > 0, warning{Key: noKey, Kind: kindLook, Title: title, Text: texts.Lines(firewall.Closed...), Path: "/firewall", Link: toFirewall})
	if h.Backups == nil || !h.Backups.Ready {
		return notes
	}
	if unsaved := h.unsavedSites(now); len(unsaved) > 0 {
		text := texts.Of("backups.saved_nowhere")
		if len(unsaved) > 1 { // the title has one of them
			text = texts.Sentences(text, texts.Of("warnings.about_sites", "names", andOthers(unsaved, namedSites)))
		}
		note(true, warning{Key: noKey, Kind: "danger", Names: unsaved, Title: texts.Of("backups.bar_sites", "n", len(unsaved), "site", unsaved[0]), Text: text, Path: "/backups", Link: goToBackups})
	}
	odd, sites := h.oddBackups(now)
	note(len(odd) > 0, warning{Key: noKey, Kind: "warning", Names: sites, Title: texts.Of("dashboard.backups_odd"), Text: texts.Lines(odd...), Path: "/backups", Link: goToBackups})
	return notes
}

// saidToFail reports whether a warning says that a site is not saved: that it has failed, that a whole place has, or that nothing
// of it is left to save.
func (h *health) saidToFail(domain ident.Domain) bool {
	return h.hasNothingToSave(domain) || h.worstAbout(func(w warning) bool {
		return w.Key != noKey && strings.HasPrefix(w.Key, "backup-") && slices.Contains(w.Names, domain.String())
	}) != ""
}

// unsavedSites are those of which no place has a recent backup, but for those of which a warning says just that. That something
// else is wrong with the site, or that a whole place has failed, is another thing.
func (h *health) unsavedSites(now time.Time) (names []string) {
	rows, _ := h.troubledSites(now)
	for _, row := range rows {
		said := h.worstAbout(func(w warning) bool {
			return w.Key == "backup-failed" && !h.aboutPlace(w) && slices.Contains(w.Names, row.Name)
		}) == "danger"
		if domain, err := ident.ParseDomain(row.Name); row.Danger && !said && !(err == nil && h.hasNothingToSave(domain)) {
			names = append(names, row.Name)
		}
	}
	return names
}

// oddBackups returns everything that is orange on the page Backups and that no warning says, a line for each place and each
// site, and the names of these sites.
func (h *health) oddBackups(now time.Time) (lines []texts.Text, sites []string) {
	about := map[string][]texts.Text{} // each site
	for _, p := range h.Backups.Places {
		var words []texts.Text
		for _, state := range h.placeStates(p, now) {
			said := state.Expiry && p.ExpiryError != "" // which is a warning
			if state.Class == "status-orange" && !state.ByItself && !state.OfSites && !said {
				words = append(words, state.Label.(texts.Text))
			}
		}
		if len(words) > 0 {
			lines = append(lines, texts.Of("dashboard.place_odd", "place", placeTitle(p.Name), "words", words))
		}
		for _, one := range knownSites(p) {
			name := one.Domain.String()
			words = nil
			for _, state := range h.ownStates(p, one, now) {
				if !(state.Failed && h.saidToFail(one.Domain)) && !state.CutOff { // the word of the place says that for all of them
					words = append(words, state.Label.(texts.Text))
				}
			}
			if len(words) > 0 {
				if about[name] == nil {
					sites = append(sites, name)
				}
				about[name] = append(about[name], texts.Of("dashboard.place_of_site", "place", placeTitle(p.Name), "words", words))
			}
		}
	}
	for _, name := range sites[:min(len(sites), namedSites)] {
		lines = append(lines, texts.Of("dashboard.site_odd", "site", name, "places", texts.Semicolons(about[name])))
	}
	if more := len(sites) - namedSites; more > 0 {
		lines = append(lines, texts.Of("dashboard.more_sites_odd", "n", more))
	}
	return lines, sites
}

// leadsSomewhere gives a warning that has neither a page nor a command the page that is nearest to it.
func (h *health) leadsSomewhere(w *warning) {
	switch {
	case w.Path != "" || w.Command != "":
	case w.Key == "ssh-sites":
		for _, site := range h.Sites { // the first one that is named and that the panel has
			if slices.Contains(w.Names, site.Spec.Domain.String()) {
				w.Path, w.Link = sitePathOf(site)+"/ssh", texts.Of("warnings.go_to_ssh")
				return
			}
		}
	case w.Site != "": // the panel does not have it, which the list of the sites says
		w.Path, w.Link = "/sites", texts.Of("server.go_to_sites")
	}
}

// waitingRowOf returns the row of a warning, or that of all that are alike.
func waitingRowOf(w warning, many []warning) waitingRow {
	row := waitingRow{Title: w.Title, Text: w.Text, Command: w.Command, Path: w.Path, Link: w.Link, Hide: hideable(w)}
	if len(many) > 0 {
		row = waitingRow{Title: titleOfMany(w.Key, many), Many: sameTroubleOf(many), Hide: hideable(many...)}
		if len(row.Many.Names) == 0 { // there is one place for all of them
			row.Path, row.Link = w.Path, w.Link
		}
	}
	if row.Path != "" && w.Section != "" {
		row.Path += "#" + w.Section
	}
	return row
}

// alike returns the warnings of the same kind as w, if they are about several sites, or about several sources of updates.
func (h *health) alike(w warning) (all []warning) {
	about := map[string]bool{}
	for _, other := range h.Warnings {
		if name := partOf(other); other.Key == w.Key && other.Kind == w.Kind && name != "" && partOf(w) != "" {
			all, about[name] = append(all, other), true
		}
	}
	if len(about) < 2 || titleOfMany(w.Key, all) == nil {
		return nil
	}
	return all
}

// partOf is the site or the source of updates that a warning is about, or "" if it is about the server.
func partOf(w warning) string {
	if (w.Key == "updates-off" || w.Key == "repository") && w.Kind != "danger" && len(w.Names) == 1 {
		return w.Names[0]
	}
	return w.Site
}

func sameTroubleOf(many []warning) *sameTrouble {
	same := &sameTrouble{Each: many}
	for _, w := range many {
		if w.Site == "" || slices.ContainsFunc(same.Names, func(one namedPlace) bool { return one.Name == w.Site }) {
			continue // the title names what is no site, and a site can have two of them
		}
		path := w.Path
		if path == "/server" { // where each has a row with its button
			path += "#" + servicesSection
		}
		same.Names = append(same.Names, namedPlace{w.Site, path})
	}
	if more := len(same.Names) - namedSites; more > 0 {
		same.Names, same.Others = same.Names[:namedSites], more
	}
	return same
}

// titleOfMany is the title for the same trouble of several, or nil if each of them is said for itself.
func titleOfMany(key string, many []warning) texts.Text {
	n, sources := 0, []texts.Text(nil)
	seen := map[string]bool{}
	for _, w := range many {
		if name := partOf(w); !seen[name] {
			seen[name], n, sources = true, n+1, append(sources, sourceInWarning(name))
		}
	}
	switch key {
	case "updates-off":
		return texts.Of("dashboard.many_updates_off", "names", sources)
	case "repository":
		return texts.Of("dashboard.many_repository", "names", sources)
	case "service-down":
		return texts.Of("server.php_is_down", "n", n)
	case "service-off":
		return texts.Of("dashboard.many_service_off", "n", n)
	case "service-missing":
		return texts.Of("dashboard.many_service_missing", "n", n)
	case "service-old-program":
		return texts.Of("dashboard.many_service_old", "n", n)
	case "certificate-missing":
		return texts.Of("dashboard.many_certificate_missing", "n", n)
	case "certificate-expired":
		return texts.Of("dashboard.many_certificate_expired", "n", n)
	case "certificate-ends":
		return texts.Of("dashboard.many_certificate_ends", "n", n)
	case "certificate-not-real":
		return texts.Of("dashboard.many_certificate_not_real", "n", n)
	case "site-missing":
		return texts.Of("dashboard.many_site_missing", "n", n)
	case "site-damaged":
		return texts.Of("dashboard.many_site_damaged", "n", n)
	case "site-unfinished":
		return texts.Of("dashboard.many_site_unfinished", "n", n)
	case "site-unknown":
		return texts.Of("dashboard.many_site_unknown", "n", n)
	case "site-failed":
		return texts.Of("dashboard.many_site_failed", "n", n)
	case "php-old":
		return texts.Of("dashboard.many_php_old", "n", n)
	case "redis-down":
		return texts.Of("dashboard.many_redis_down", "n", n)
	case "redis-full":
		return texts.Of("dashboard.many_redis_full", "n", n)
	case "redis-almost":
		return texts.Of("dashboard.many_redis_almost", "n", n)
	case "redis-differs":
		return texts.Of("dashboard.many_redis_differ", "n", n)
	case "program-broken":
		return texts.Of("dashboard.many_program_broken", "n", n)
	case "program-stopped":
		return texts.Of("dashboard.many_program_stopped", "n", n)
	case "program-paused":
		return texts.Of("dashboard.many_program_paused", "n", n)
	case "program-differs":
		return texts.Of("dashboard.many_program_differ", "n", n)
	}
	return nil
}

// fromElsewhere has the links of a bar of the page Server lead there, and to that page if the bar has nothing to press.
func (b bar) fromElsewhere() bar {
	switch {
	case strings.HasPrefix(b.Path, "#"):
		b.Path = "/server" + b.Path
	case b.Path == "" && b.Service == nil && !b.Finish && b.OnServer:
		b.Path, b.Link = "/server", texts.Of("warnings.go_to_server")
	}
	return b
}

// adviceLine counts the recommendations that are no warnings, which are on the page already.
func (h *health) adviceLine() *adviceLine {
	var line *adviceLine
	for _, a := range h.Advice {
		switch {
		case a.warns():
		case line == nil:
			line = &adviceLine{1, a.Title, "advice-of-" + a.Key}
		default:
			line.N++
			line.To = adviceSection
		}
	}
	return line
}

// serverFacts is the server at a glance.
type serverFacts struct {
	*api.ServerStatus // nil if it is not known
	Disks             []diskFact
	Pending           int        // updates
	Updates           texts.Text // in place of that number
	Backup            time.Time  // the last one that is complete in every place
	NoBackup          texts.Text // in place of that time
	UpdatesOdd        string     // how bad the worst about them is: danger, warning or ""
	BackupOdd         string
	Firewall          firewallFact
}

// odd reports whether something about the server is not known, or not as usual, although it may be nothing that needs somebody.
func (f serverFacts) odd() bool {
	return f.ServerStatus == nil || f.Load[0] < 0 || f.MemoryMB == 0 || f.UpdatesOdd != "" || f.BackupOdd != "" || f.Firewall.Odd != ""
}

// firewallFact is what the page Firewall says about itself.
type firewallFact struct {
	State   texts.Text
	Odd     string       // the same
	Look    bool         // it is on, but something there is not as usual
	Differs bool         // it does not have the rules of the panel
	Closed  []texts.Text // the ports of the server that nobody reaches, or only one kind of address, with the reason
	Partly  bool         // one of these is open for one kind of address
}

func (h *health) firewallFact(rules store.FirewallRules) firewallFact {
	if h.Firewall == nil {
		return firewallFact{State: texts.Of("server.not_known")}
	}
	view := newFirewallView(*h.Firewall, nil, rules)
	var closed []texts.Text
	partly := false
	if view.On() {
		for _, port := range h.Firewall.Fixed {
			// That only some addresses reach a port can be on purpose, and nobody needs HTTP/3: without it, browsers take HTTP/2.
			if port.Open || port.Limited != "" || port.Purpose == "Websites with HTTP/3" {
				continue
			}
			partly = partly || port.Only != ""
			row := fixedRow(*h.Firewall, port)
			line := texts.Of("dashboard.port_closed", "port", row.Name, "purpose", purposeInText(port), "state", row.State.Label.(texts.Text))
			closed = append(closed, texts.Sentences(slices.Concat([]texts.Text{line}, row.Says)...))
		}
	}
	underWay := view.Pending != nil && len(view.Doubts) == 1 // which is all that is not as usual
	fact := firewallFact{State: view.Now.Label.(texts.Text), Look: view.On() && !view.Calm && !underWay, Differs: view.On() && (view.Failed != nil || view.Lacking), Closed: closed, Partly: partly}
	switch {
	case view.Now.Class == "status-red" || fact.Differs:
		fact.Odd = "danger"
	case view.Now.Class != "status-green" || fact.Look:
		fact.Odd = "warning"
	}
	return fact
}

type diskFact struct {
	api.Disk
	Odd string
}

func (h *health) serverFacts(now time.Time) serverFacts {
	f := serverFacts{ServerStatus: h.Server, Updates: texts.Of("server.not_known"), NoBackup: texts.Of("server.not_known")}
	if h.Server != nil {
		for _, disk := range h.Server.Disks {
			f.Disks = append(f.Disks, diskFact{disk, h.worstAbout(func(w warning) bool { return strings.HasPrefix(w.Key, "disk-") && slices.Contains(w.Names, disk.Path) })})
		}
	}
	if view := h.updatesView(now); view != nil {
		if view.State.Label != nil {
			f.Updates = view.State.Label.(texts.Text)
		} else { // the list on the page Server says it all
			f.Pending = len(view.Pending)
		}
		if view.State.Class == "status-orange" {
			f.UpdatesOdd = "warning"
		}
	}
	f.UpdatesOdd = cmp.Or(h.worstAbout(func(w warning) bool {
		return strings.HasPrefix(w.Key, "updates-") || strings.HasPrefix(w.Key, "packages-") || w.Key == "repository"
	}), f.UpdatesOdd)
	f.BackupOdd = h.worstAbout(func(w warning) bool { return w.Path == "/backups" })
	switch {
	case h.Backups == nil:
	case !h.Backups.Ready:
		f.NoBackup = texts.Of("dashboard.no_backups")
	default:
		f.Backup, f.NoBackup = lastEverywhere(h.Backups.Places)
		orange := func(state placeState) bool { return state.Class == "status-orange" }
		if f.BackupOdd == "" && slices.ContainsFunc(h.Backups.Places, func(p api.BackupPlace) bool { return slices.ContainsFunc(h.placeStates(p, now), orange) }) {
			f.BackupOdd = "warning" // which can be over soon by itself
		}
	}
	return f
}

// lastEverywhere returns when the last complete backup was made, by the place in which it is the oldest, or says that there
// is none.
func lastEverywhere(places []api.BackupPlace) (last time.Time, none texts.Text) {
	missing := 0
	for _, place := range places {
		switch at := itself(place).LastSuccess; {
		case at.IsZero():
			missing++
		case last.IsZero() || at.Before(last):
			last = at
		}
	}
	switch {
	case last.IsZero():
		return last, texts.Of("dashboard.no_backup_yet")
	case missing > 0:
		return last, texts.Of("dashboard.not_everywhere", "time", last)
	}
	return last, nil
}

// worstAbout returns the kind of the worst of these warnings, or "".
func (h *health) worstAbout(is func(warning) bool) (kind string) {
	for _, w := range h.Warnings {
		if is(w) && kind != "danger" {
			kind = w.Kind
		}
	}
	return kind
}

// sitesFacts are the sites by how they are, the worst first.
type sitesFacts struct {
	N   int
	Are []statusLabel
}

func (h *health) sitesFacts() sitesFacts {
	facts := sitesFacts{N: len(h.Sites)}
	var bad, odd, unknown, working, active, off int
	for _, site := range h.Sites {
		name := site.Spec.Domain.String()
		switch kind := h.worstAbout(func(w warning) bool { return h.concerns(w, site) }); {
		case kind == "danger":
			bad++
		case kind != "":
			odd++
		case site.Status() == store.SiteWorking || h.isWorkedOn(site.Spec.Domain):
			working++
		case h.uncertain(name):
			unknown++
		case !site.Spec.Enabled:
			off++
		default:
			active++
		}
	}
	add := func(n int, class string, label texts.Text) {
		if n > 0 {
			facts.Are = append(facts.Are, statusLabel{label, class})
		}
	}
	add(bad, "status-red", texts.Of("dashboard.sites_bad", "n", bad))
	add(odd, "status-orange", texts.Of("dashboard.sites_odd", "n", odd))
	add(unknown, "status-orange", texts.Of("dashboard.sites_unknown", "n", unknown))
	add(working, "status-blue", texts.Of("dashboard.sites_working", "n", working))
	// A bar about the server is about all of them: no word here may be calmer than that.
	if slices.ContainsFunc(h.Warnings, func(w warning) bool {
		return w.Kind == kindLook || w.Kind == "danger" && w.Site == "" && !h.namesSites(w)
	}) {
		add(active, "status-secondary", texts.Of("dashboard.sites_not_alone", "n", active))
	} else {
		add(active, "status-green", texts.Of("dashboard.sites_active", "n", active))
	}
	add(off, "status-secondary", texts.Of("dashboard.sites_disabled", "n", off))
	return facts
}

// namesSites reports whether a warning without a site names those that it is about.
func (h *health) namesSites(w warning) bool {
	return w.Key == noKey && len(w.Names) > 0 || w.Key == "ssh-sites" || w.Key == "backup-lacks" || w.Key == "backup-failed" && !h.aboutPlace(w)
}

// aboutPlace reports whether a warning about backups is about a whole place, whatever sites it names as well.
func (h *health) aboutPlace(w warning) bool {
	return h.Backups != nil && len(w.Names) > 0 && slices.ContainsFunc(h.Backups.Places, func(p api.BackupPlace) bool { return p.Name == w.Names[0] })
}

// concerns reports whether a warning is about a site.
func (h *health) concerns(w warning, site store.Site) bool {
	name := site.Spec.Domain.String()
	switch {
	case w.Site != "":
		return w.Site == name
	case w.Key == "network-rules": // which only says in its text which closed sites these are
		return h.Check != nil && slices.ContainsFunc(h.Check.Sites, func(one api.CheckedSite) bool {
			return one.Domain == site.Spec.Domain && one.Network != nil && one.Network.Closed
		})
	}
	return h.namesSites(w) && slices.Contains(w.Names, name)
}

// aboutAnySite are the keys of all warnings that a site can have.
var aboutAnySite = slices.Concat(aboutOneSite, aboutSavedSites, []string{"ssh-sites"})

// uncertain reports whether something about a site could not be checked.
func (h *health) uncertain(name string) bool {
	for _, unknown := range h.Unchecked {
		for i, site := range unknown.Sites {
			if site == name || site == "" && slices.ContainsFunc(unknown.Keys[i], func(key string) bool { return slices.Contains(aboutAnySite, key) }) {
				return true
			}
		}
	}
	return false
}
