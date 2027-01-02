package web

import (
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the page Server shows of a health, and where. What is dangerous is on top of it, with the button that
// solves it. What can wait is in its section, and what is as usual takes one line.

// bar is something dangerous, on top of the page.
type bar struct {
	Title, Text texts.Text // one line together
	More        texts.Text // what is folded below it, or nil
	Command     string     // for the server, or "". It is folded with More.
	Path        string     // where it is solved, or ""
	Link        texts.Text // what the way there is called

	Service *serviceRow // that can be started right here, or nil
	Finish  bool        // the installation that was cut off

	Many     *sameTrouble // in place of all but the title, if it is about several sites
	OnServer bool         // the page Server is about it
	Hide     string       // on the dashboard, see warning.Hide
}

// inShort is what a bar says in place of a text that is too long for one line, or nil.
func (h *health) inShort(w warning) texts.Text {
	switch w.Key {
	case "nginx-config":
		if !h.nginxIsDown() {
			return texts.Of("server.nginx_goes_on")
		}
	case "disk-full":
		return texts.Of("warnings.once_full")
	case databaseSilent:
		without, _ := withoutService(w.Names[0])
		return without
	}
	return nil
}

// nginxIsDown reports whether nginx certainly does not run. A state that this panel does not know says nothing.
func (h *health) nginxIsDown() bool {
	down := []string{api.ServiceStopped, api.ServiceFailed, api.ServiceOff, api.ServiceMissing, api.ServiceStarting}
	return h.Services != nil && slices.ContainsFunc(h.Services.Services, func(s api.ServiceState) bool { return s.Name == api.ServiceNginx && slices.Contains(down, s.State) })
}

// bars returns those of the page Server. rows are those of h.serviceRows.
func (h *health) bars(rows []serviceRow, now time.Time) []bar {
	var bars []bar
	type trouble struct{ key, service string }
	sites := map[trouble]int{} // whose service does not run or does not answer
	ofSite := func(w warning) bool { return (w.Key == "service-down" || w.Key == databaseSilent) && w.Site != "" }
	for _, w := range h.Warnings {
		if ofSite(w) {
			sites[trouble{w.Key, w.Names[0]}]++
		}
	}
	for _, w := range h.Warnings {
		if w.Kind != "danger" || w.Path != "/server" && w.Path != diskPath && w.Key != "service-missing" {
			continue
		}
		if ofSite(w) && sites[trouble{w.Key, w.Names[0]}] > 1 {
			continue // all of them are one bar, see below
		}
		if one, ok := h.barOf(w, rows, now); ok {
			bars = append(bars, one)
		}
	}
	if n := sites[trouble{"service-down", api.ServicePHP}]; n > 1 {
		bars = append(bars, bar{Title: texts.Of("server.php_is_down", "n", n), Text: texts.Of("server.php_shows_errors"), Path: "#" + servicesSection, Link: texts.Of("server.show_them")})
	}
	if n := sites[trouble{"service-down", api.ServicePostgreSQL}]; n > 1 {
		bars = append(bars, bar{Title: texts.Of("server.postgresql_is_down", "n", n), Text: texts.Of("server.postgresql_keeps_from"), Path: "#" + servicesSection, Link: texts.Of("server.show_them")})
	}
	if n := sites[trouble{databaseSilent, api.ServicePostgreSQL}]; n > 1 {
		bars = append(bars, bar{Title: texts.Of("server.postgresql_is_silent", "n", n), Text: texts.Of("server.postgresql_keeps_from"), Path: "#" + servicesSection, Link: texts.Of("server.show_them")})
	}
	return bars
}

// barOf returns the bar of a warning, also for the dashboard. ok is false if another one says as much.
func (h *health) barOf(w warning, rows []serviceRow, now time.Time) (one bar, ok bool) {
	one = bar{Title: w.Title, Text: w.Text, Command: w.Command, OnServer: w.Path == "/server"}
	if !one.OnServer {
		one.Path, one.Link = w.Path, w.Link
	}
	if short := h.inShort(w); short != nil {
		one.Text, one.More = short, w.Text
	}
	switch w.Key {
	case "service-down":
		for i := range rows {
			if rows[i].Name == w.Names[0] && siteOf(h.calledRef(rows[i].ServiceRef)) == w.Site {
				if rows[i].Without != nil {
					one.Text = rows[i].Without
				}
				if w.Names[0] == api.ServiceNginx && h.Nginx != nil && h.Nginx.Problem != "" { // see aboutNginx
					one.Text = texts.Sentences(one.Text, texts.Of("server.correct_first"))
				}
				if rows[i].Can {
					one.Service = &rows[i]
				} else { // only the server has this site
					one.More, one.Path, one.Link = nil, "/sites", texts.Of("server.go_to_sites")
					if one.Text = texts.Of("server.down_and_not_listed"); rows[i].Name == api.ServicePostgreSQL {
						one.Text = texts.Sentences(rows[i].Without, texts.Of("server.not_listed"))
					}
				}
			}
		}
	case databaseSilent:
		for i := range rows {
			if rows[i].Name != w.Names[0] || siteOf(h.calledRef(rows[i].ServiceRef)) != w.Site {
				continue
			}
			if one.Service = &rows[i]; !rows[i].Can { // only the server has this site
				one.Service, one.More, one.Path, one.Link = nil, nil, "/sites", texts.Of("server.go_to_sites")
				one.Text = texts.Sentences(one.Text, texts.Of("server.not_listed"))
			}
		}
	case "packages-broken":
		one.Finish, one.Text = true, texts.Of("server.versions_differ")
		if len(h.Updates.Unfinished) > 0 {
			one.Text = texts.Of("server.half_installed", "names", h.Updates.Unfinished)
		}
	case "updates-failed":
		if len(h.Updates.Unfinished) > 0 || h.Updates.Unmet {
			return one, false // the bar about that is about the same installation, and finishes it
		}
		if one.Path, one.Link = "#"+updatesSection, texts.Of("server.show_updates"); len(doubtsAboutUpdates(h.Updates, now)) == 1 { // which is this one
			one.Path, one.Text = "", texts.Of("server.cut_off_and_over", "time", h.Updates.Last.Began)
		}
	case "backup-old", "backup-failed", "backup-damaged":
		if !h.aboutPlace(w) { // but about sites
			one.Text, one.More = texts.Sentences(texts.Of("backups.saved_nowhere"), texts.Of("warnings.about_sites", "names", andOthers(w.Names, namedSites))), w.Text
		}
	}
	return one, true
}

// waiting returns the warnings of the page that are no bars, by the section that shows them.
func (h *health) waiting() map[string][]warning {
	about := map[string][]warning{}
	for _, w := range h.Warnings {
		if w.Kind == "danger" || w.Listed {
			continue
		}
		switch w.Path {
		case "/server":
			w.Path = "" // it leads here
			about[w.Section] = append(about[w.Section], w)
		case diskPath:
			w.Path = "" // each disk has a link there
			about[stateSection] = append(about[stateSection], w)
		}
	}
	return about
}

// doubtsAboutAdvice returns everything that is not known and that a recommendation could be about. "None right now." is
// only true without any.
func (h *health) doubtsAboutAdvice() []unchecked {
	doubts := new(health) // only for its list
	for _, answer := range []struct {
		missing bool
		what    texts.Text // as in dashboardQuestions, or where health notes it
	}{
		{h.Settings == nil, texts.Of("unchecked.settings")},
		{h.Notify == nil, texts.Of("unchecked.notify")},
		{h.Server == nil, texts.Of("unchecked.disks")},
	} {
		if answer.missing {
			doubts.cannotCheck(answer.what, h.whyNot(answer.what))
		}
	}
	return append(doubts.Unchecked, h.NotKnown...)
}

// whyNot returns the reason why something could not be checked.
func (h *health) whyNot(what texts.Text) texts.Text {
	name := texts.InEnglish(what)
	for _, unknown := range h.Unchecked {
		if slices.ContainsFunc(unknown.What, func(one texts.Text) bool { return texts.InEnglish(one) == name }) {
			return unknown.Reason
		}
	}
	return inAgentLog
}

// ofOtherPages are the warnings that other pages are about, so this one does not say what is not known about them. Those
// about sites are not here: the services of this page are also theirs.
var ofOtherPages = slices.Concat(aboutBackups, aboutCertificates, aboutRedis, aboutPrograms, aboutCron, []string{"firewall-off", "firewall-open", "database-access"})

// unknownHere returns what could not be checked of what this page is about, that about the recommendations included.
func (h *health) unknownHere() []unchecked {
	here, said := new(health), map[string]bool{} // only for its list
	add := func(what, reason texts.Text) {
		if name := texts.InEnglish(what); !said[name] {
			said[name] = true
			here.cannotCheck(what, reason)
		}
	}
	for _, unknown := range h.Unchecked {
		for i, what := range unknown.What {
			keys := unknown.Keys[i]
			others := len(keys) > 0 && !slices.ContainsFunc(keys, func(key string) bool { return !slices.Contains(ofOtherPages, key) })
			if unknown.Sites[i] == "" && !others {
				add(what, unknown.Reason)
			}
		}
	}
	if h.Server == nil { // the same answer has all of this
		for _, what := range []texts.Text{texts.Of("unchecked.load_and_memory")} {
			add(what, h.whyNot(texts.Of("unchecked.disks")))
		}
	}
	for _, unknown := range h.doubtsAboutAdvice() {
		for _, what := range unknown.What {
			add(what, unknown.Reason)
		}
	}
	return here.Unchecked
}

// updatesView is the section about updates.
type updatesView struct {
	*api.UpdatesList
	State      statusLabel // Label is nil if the list says it all
	Note       texts.Text  // beside it, or nil
	Groups     []updateGroup
	All        []string // the sources of all groups
	List       string   // see listOf
	RepairList string   // the same for what a repair needs
	HeldBack   texts.Text

	Automatic texts.Text   // what is installed by itself, in one line
	Limits    []texts.Text // what is not as usual about that, each for itself
}

// updateGroup are the pending updates of one source.
type updateGroup struct {
	Source     string
	Title      texts.Text
	Updates    []api.Update
	What       texts.Text // in one line
	Folded     bool       // that line is not all, so it unfolds the list
	Interrupts texts.Text // what their installation interrupts, or nil
	Alone      bool       // they can be installed, and not only together with what needs them
}

const shownHeld = 5 // packages that are held back, by their names

func (h *health) updatesView(now time.Time) *updatesView {
	u := h.Updates
	if u == nil {
		return nil
	}
	view := &updatesView{UpdatesList: u, Groups: updateGroups(u), List: listOf(u.Pending), RepairList: listOf(u.Repair)}
	for _, group := range view.Groups {
		view.All = append(view.All, group.Source)
	}
	if more := len(u.Kept) - shownHeld; more > 0 {
		view.HeldBack = texts.Of("server.held_back_and_more", "names", texts.Commas(asTheyAre(u.Kept[:shownHeld])), "n", more)
	} else if len(u.Kept) > 0 {
		view.HeldBack = texts.Of("server.held_back", "names", u.Kept)
	}
	unknown := statusLabel{texts.Of("server.not_known"), "status-orange"}
	switch {
	case u.Busy:
		view.State, view.Note = statusLabel{texts.Of("server.installing"), "status-blue"}, texts.Of("server.list_changes")
	case u.Unmet:
		view.State, view.Note = unknown, texts.Of("server.known_when_finished")
	case u.Unknown != "": // why is in the section already, or on top
		view.State = unknown
	case len(u.Pending) > 0:
	case u.Soon:
		view.State, view.Note = statusLabel{texts.Of("server.not_known_yet"), "status-secondary"}, texts.Of("server.looks_soon")
	case u.Refreshed.IsZero():
		view.State, view.Note = unknown, texts.Of("server.never_looked")
	case len(doubtsAboutUpdates(u, now)) == 0:
		view.State = statusLabel{texts.Of("server.up_to_date"), "status-green"}
	default:
		view.State = statusLabel{texts.Of("server.nothing_to_install"), "status-secondary"}
	}
	view.Automatic, view.Limits = automaticUpdates(u, now)
	return view
}

// doubtsAboutUpdates returns why it is not certain that nothing is pending and nothing left over. "Up to date" is only true
// without any. What the page says about each of them is somewhere else in the section, or on top.
func doubtsAboutUpdates(u *api.UpdatesList, now time.Time) (doubts []string) {
	for _, one := range []struct {
		doubt bool
		why   string
	}{
		{u.Unknown != "" || u.Looking, "nobody knows what is pending"},
		{len(u.Pending) > 0, "something is pending"},
		{u.Busy || u.Script != nil, "packages are at work"},
		{u.Unmet || len(u.Repair) > 0 || u.RepairProblem != "", "versions do not go together"},
		{len(u.Unfinished) > 0, "packages are half installed"},
		{len(u.Kept) > 0 || len(u.Held) > 0 || !u.KeptSince.IsZero(), "packages are held back"},
		{len(u.Overdue) > 0 || !u.OverdueSince.IsZero(), "security updates are waiting"},
		{u.Soon || u.Refreshed.IsZero() || u.Tried.IsZero(), "nobody has looked"},
		{now.Sub(u.Refreshed) > staleLists || now.Sub(u.Tried) > staleLists, "nobody has looked for days"},
		{len(u.Problems) > 0, "a list could not be read"},
		{u.Last != nil && (u.Last.Running || u.Last.Ended.IsZero() || u.Last.Error != ""), "the last installation did not succeed"},
		{slices.ContainsFunc(u.Sources, func(s api.UpdateSource) bool { return s.Host == "" || s.Altered != "" }), "a repository was changed"},
	} {
		if one.doubt {
			doubts = append(doubts, one.why)
		}
	}
	return doubts
}

// automaticUpdates says in one line what the server installs by itself. The limits stand beside it, each for itself.
// "On for everything" is only said if there is none, and if nothing else keeps an update from coming by itself: that is
// what unsure is for, about which the page says more in another place.
func automaticUpdates(u *api.UpdatesList, now time.Time) (line texts.Text, limits []texts.Text) {
	switch {
	case len(u.Off) > 0:
		return texts.Of("server.auto_blocked"), nil
	case u.Unmet:
		return texts.Of("server.auto_blocked_until"), nil
	}
	var not, unknown, ending []texts.Text
	unsure := u.Unknown != "" || u.Looking || u.Busy || u.Script != nil || u.Soon || u.Refreshed.IsZero() || u.Tried.IsZero() || now.Sub(u.Tried) > staleLists ||
		u.Last != nil && (u.Last.Running || u.Last.Error != "")
	if !u.Security {
		not = append(not, texts.Of("server.security_in_text"))
	}
	for _, source := range u.Sources {
		name := sourceInText(source.Name)
		switch {
		case source.Host == "":
			unknown = append(unknown, name)
		case !source.Really:
			not = append(not, name)
		case !source.KeyEnds.IsZero() || source.KeyProblem != "":
			ending = append(ending, name)
		}
		// It goes on although somebody has turned it off, or nobody can tell what a changed file leads to.
		unsure = unsure || !source.Auto || source.Altered != ""
	}
	if slices.ContainsFunc(u.Pending, func(one api.Update) bool { return one.Source == api.SourceOther }) {
		not = append(not, texts.Of("server.other_in_text"))
	}
	add := func(is bool, limit texts.Text) {
		if is {
			limits = append(limits, limit)
		}
	}
	add(len(unknown) > 0, texts.Of("server.auto_unknown", "names", unknown))
	add(len(ending) > 0, texts.Of("server.auto_ending", "names", ending))
	add(len(u.Problems) > 0, texts.Of("server.auto_unread"))
	add(len(u.Days) > 0, texts.Of("server.auto_days", "days", texts.Commas(asTheyAre(u.Days))))
	add(len(u.Only) > 0, texts.Of("server.auto_only"))
	add(len(u.Left) > 0, texts.Of("server.auto_left"))
	add(len(u.Kept) > 0 || len(u.Held) > 0 || !u.KeptSince.IsZero(), texts.Of("server.auto_held"))
	add(len(u.Overdue) > 0 || !u.OverdueSince.IsZero(), texts.Of("server.auto_overdue"))
	add(len(u.Unfinished) > 0 || u.Last != nil && !u.Last.Running && u.Last.Ended.IsZero(), texts.Of("server.auto_cut_off"))
	switch {
	case len(not) > 0:
		return texts.Of("server.auto_but", "names", not), limits
	case len(limits) > 0 || unsure:
		return texts.Of("server.auto_on"), limits
	}
	return texts.Of("server.auto_all"), nil
}

// sourceTitle is what the page calls a source of updates, and sourceInText the same within a sentence.
func sourceTitle(name string) texts.Text {
	switch name {
	case api.SourceSecurity:
		return texts.Of("server.source_security")
	case api.SourcePanel:
		return texts.Of("server.source_panel")
	case api.SourceOther:
		return texts.Of("server.source_other")
	}
	return texts.Verbatim(originName(name)) // a name in any language
}

func sourceInText(name string) texts.Text {
	if name == api.SourcePanel {
		return texts.Of("server.panel_in_text")
	}
	return sourceTitle(name)
}

func updateGroups(u *api.UpdatesList) []updateGroup {
	var groups []updateGroup
	for _, source := range updateSources {
		group := updateGroup{Source: source.name, Title: sourceTitle(source.name)}
		for _, update := range u.Pending {
			if update.Source == source.name {
				group.Updates = append(group.Updates, update)
				group.Alone = group.Alone || update.From != ""
			}
		}
		if len(group.Updates) == 0 {
			continue
		}
		program := true // that all of its packages belong to
		switch source.name {
		case api.SourceNginx:
			group.Interrupts = texts.Of("server.update_nginx")
		case api.SourceMariaDB:
			group.Interrupts = texts.Of("server.update_mariadb")
		case api.SourcePostgreSQL:
			group.Interrupts = texts.Of("server.update_postgresql")
		case api.SourceSury:
			group.Interrupts = texts.Of("server.update_php")
		case api.SourceRedis:
			group.Interrupts = texts.Of("server.update_redis")
		case api.SourcePanel:
			group.Interrupts = texts.Of("server.update_panel")
		default:
			program = false
		}
		first, one := group.Updates[0], len(group.Updates) == 1
		same := first.From != "" && !slices.ContainsFunc(group.Updates, func(u api.Update) bool { return u.From != first.From || u.To != first.To })
		switch {
		case program && same:
			group.What, group.Folded = texts.Of("server.versions", "from", first.From, "to", first.To), !one
		case one:
			group.What = updateLine(first)
		default:
			group.What, group.Folded = texts.Of("server.packages", "n", len(group.Updates)), true
		}
		groups = append(groups, group)
	}
	return groups
}

// updateLine is one update of a list.
func updateLine(u api.Update) texts.Text {
	if u.From == "" {
		return texts.Of("server.package_new", "name", u.Name, "to", u.To)
	}
	return texts.Of("server.package", "name", u.Name, "from", u.From, "to", u.To)
}

// usedOf writes "3.0 of 7.8 GB".
func usedOf(used, total uint64) texts.Text {
	some, all := texts.SizeOf(int64(min(used, 1<<62)), int64(min(total, 1<<62)))
	return texts.Of("server.used_of", "used", some, "total", all)
}

// namedUnknown is how many things the line about what could not be checked names. All of them are below it, folded.
const namedUnknown = 8

// allUnchecked names the first things in a list, without the reasons, and says how many more there are.
func allUnchecked(list []unchecked) (what []texts.Text) {
	for _, unknown := range list {
		what = append(what, unknown.What...)
	}
	if more := len(what) - namedUnknown; more > 0 {
		return append(what[:namedUnknown:namedUnknown], texts.Of("warnings.others", "n", more))
	}
	return what
}

// inOneLine reports whether everything that could not be checked has the same reason, and is not too much for one line.
func inOneLine(list []unchecked) bool { return len(list) == 1 && len(list[0].What) <= namedUnknown }
