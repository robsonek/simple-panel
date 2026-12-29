package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The overview of a site: how the site is on the server, and a row for each of its tabs. What a row says comes from what the
// tab itself shows, so the overview has the same words and is never calmer than a tab. TestTheOverviewIsNeverCalmerThanATab
// compares them.

// howBad says how much a row or a line of it needs somebody. The numbers grow with it.
type howBad int

const (
	isCalm    howBad = iota // it is as it should be, for certain
	isComing                // it is about to be so by itself
	isUnknown               // nobody can say
	isOdd                   // somebody should look at it
	isBad                   // something does not work
)

// howBadIs tells it from the color that a tab gives to a state. The gray ones are different things: quiet is what they are here.
func howBadIs(class string, quiet howBad) howBad {
	switch class {
	case "status-green":
		return isCalm
	case "status-blue":
		return isComing
	case "status-orange":
		return isOdd
	case "status-red":
		return isBad
	}
	return quiet
}

// overviewLine is something about a tab.
type overviewLine struct {
	statusLabel              // without one, a sign stands there if it needs somebody
	Bad         howBad       // the worst line of a row comes first
	Of          []texts.Text // what of several things it is about, such as the names of programs
	Commands    bool         // these are commands
	Says        []texts.Text // sentences
	List        []string     // what the agent says, each a line
}

// Warns and Broken are for a line without a label.
func (l overviewLine) Warns() bool { return l.Bad > isComing }

func (l overviewLine) Broken() bool { return l.Bad == isBad }

// overviewRow is a tab. Name is what the tab is called.
type overviewRow struct {
	Name  texts.Text
	Path  string
	Lines []overviewLine

	labelled bool // the first line has the word of the tab, and the others are about it
}

func (row *overviewRow) add(is bool, how howBad, says ...texts.Text) {
	if is {
		row.Lines = append(row.Lines, overviewLine{Bad: how, Says: says})
	}
}

func (row *overviewRow) label(how howBad, label statusLabel, says ...texts.Text) {
	row.Lines = append(row.Lines, overviewLine{statusLabel: label, Bad: how, Says: says})
}

// states adds what a tab says about one thing. A sentence that belongs to a calm word stays on the tab.
func (row *overviewRow) states(states []tabState, quiet howBad) {
	for _, state := range states {
		switch how := howBadIs(state.Class, quiet); {
		case state.Label == nil:
			row.add(true, isCalm, state.Text)
		case how == isCalm:
			row.label(isCalm, state.statusLabel)
		default:
			row.label(how, state.statusLabel, state.Text)
		}
	}
}

// among adds how one of several things is. All that are the same way have one line.
func (row *overviewRow) among(how howBad, label statusLabel, name texts.Text) {
	same := func(other texts.Text) bool { return texts.InEnglish(other) == texts.InEnglish(name) }
	for i, line := range row.Lines {
		if line.Bad == how && len(line.Of) > 0 && line.Label != nil && line.Class == label.Class && texts.InEnglish(line.Label) == texts.InEnglish(label.Label) {
			if !slices.ContainsFunc(line.Of, same) { // it is the word of its state already
				row.Lines[i].Of = append(line.Of, name)
			}
			return
		}
	}
	row.Lines = append(row.Lines, overviewLine{statusLabel: label, Bad: how, Of: []texts.Text{name}})
}

// lastJob says that the job which was to apply a list of the site has not succeeded, as the tab does.
func (row *overviewRow) lastJob(failed *store.Job) {
	if failed == nil {
		return
	}
	row.add(true, isBad, whatBecameOf(*failed)) // the tab has it in red
}

func whatBecameOf(job store.Job) texts.Text {
	if job.Status == store.JobInterrupted {
		return texts.Of("site_blocks.job_cut_off", "title", job.Title)
	}
	return texts.Of("site_blocks.job_failed", "title", job.Title)
}

// worst is how bad the worst line is.
func (row overviewRow) worst() (worst howBad) {
	for _, line := range row.Lines {
		worst = max(worst, line.Bad)
	}
	return worst
}

// finish puts the worst line first.
func (row overviewRow) finish() overviewRow {
	if !row.labelled {
		slices.SortStableFunc(row.Lines, func(a, b overviewLine) int { return cmp.Compare(b.Bad, a.Bad) })
	}
	for i := range row.Lines {
		row.Lines[i].Of = atMost(row.Lines[i].Of)
	}
	return row
}

// siteOverview is what the server has of a site, for the block "server-state".
type siteOverview struct {
	serverState
	Rows   []overviewRow
	Beside []texts.Text // which of the rows are not calm, in sentences
}

// siteOnServer asks the agent how a site is. The overview loads it separately, because the agent may take its time.
func (s *server) siteOnServer(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	view, err := s.overviewOf(r, site)
	if err != nil {
		return err
	}
	return s.renderBlock(w, "sites_show", "server-state", view)
}

func (s *server) overviewOf(r *http.Request, site store.Site) (view siteOverview, err error) {
	ctx := askingOnce(r.Context())
	r = r.WithContext(ctx)
	state, stateErr := callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	settled := siteSettled(site)
	view.serverState = s.describeState(ctx, site, state, stateErr)
	if !settled {
		view.Repair = nil // the header says what to do
	}
	view.ByHand, view.Warnings = view.Repair != nil && len(state.ByHand) > 0, state.Warnings
	if len(view.Warnings) > 0 && view.Class == "status-green" {
		view.statusLabel = statusLabel{texts.Of("sites_show.with_warning"), "status-orange"}
	}
	if stateErr == nil && state.Empty && state.Exists && state.Attention == "" && settled {
		view.Next = nextStepsOf(site)
	}
	var reported *rpc.Error
	switch {
	case stateErr != nil && !errors.As(stateErr, &reported): // no other question would have an answer
		view.Beside = []texts.Text{texts.Of("sites_show.nothing_known")}
		return view, nil
	case stateErr == nil && (!state.Exists || state.Busy): // nothing of the rest is there, or it is another one in a moment
		return view, nil
	}
	if view.Rows, err = s.overviewRows(r, site); err != nil {
		return view, err
	}
	view.judge(site)
	// The page of a site and the list go by another answer, which can be of another moment.
	if troubles, err := s.siteTroubles(ctx, site); err == nil && troubles[site.ID] != nil && view.Class != "status-orange" && view.Class != "status-red" {
		view.statusLabel, view.Text = troubles[site.ID].statusLabel, []texts.Text{texts.Of("sites_show.two_answers")}
	}
	return view, nil
}

// judge says beside the state of the site which tabs somebody has to look at. "In order" is only there if all of them are calm.
func (view *siteOverview) judge(site store.Site) {
	which := func(how ...howBad) (names []texts.Text) {
		for _, row := range view.Rows {
			if slices.Contains(how, row.worst()) {
				names = append(names, row.Name)
			}
		}
		return names
	}
	wrong, notKnown, coming := which(isOdd, isBad), which(isUnknown), which(isComing)
	if len(wrong) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.look_at", "tabs", wrong))
	}
	if len(notKnown) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.not_known_tabs", "tabs", notKnown))
	}
	if len(coming) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.not_yet", "tabs", coming))
	}
	if view.Class != "status-green" {
		return
	}
	switch {
	case len(which(isBad)) > 0:
		view.statusLabel = statusLabel{texts.Of("sites_show.wrong"), "status-red"}
	case len(wrong) > 0:
		view.statusLabel = statusLabel{texts.Of("sites_show.needs_look"), "status-orange"}
	case len(notKnown) > 0:
		view.statusLabel = statusLabel{texts.Of("sites_show.not_certain"), "status-orange"}
	case len(coming) > 0:
		view.statusLabel = statusLabel{texts.Of("sites_show.under_way"), "status-blue"}
	case !site.Spec.Enabled:
		view.statusLabel = statusLabel{texts.Of("sites_show.off"), "status-secondary"}
	}
}

// overviewRows has a row for each tab about which the server knows something, in the order of the tabs.
func (s *server) overviewRows(r *http.Request, site store.Site) ([]overviewRow, error) {
	type ask func(r *http.Request, site store.Site, row *overviewRow) error
	asks := map[string]ask{
		"sites_tls": s.certificateRow, "sites_php": s.phpRow, "sites_access": s.accessRow, "sites_databases": s.databasesRow,
		"sites_redis": s.redisRow, "sites_cron": s.cronRow, "sites_programs": s.programsRow, "sites_ssh": s.sshRow,
		"sites_network": s.networkRow, "sites_backups": s.backupsRow,
	}
	var rows []overviewRow
	var all sync.WaitGroup
	errs := make([]error, len(siteTabs)+1)
	rows = make([]overviewRow, len(siteTabs)+1)
	for i, tab := range siteTabs {
		if ask := asks[tab.Page]; ask != nil && (!tab.OnlyPHP || site.Spec.PHP != nil) {
			rows[i] = overviewRow{Name: tab.Label, Path: sitePathOf(site) + tab.Path}
			all.Go(func() {
				defer func() { // in a goroutine of its own, it would end the panel and not only this request
					if problem := recover(); problem != nil {
						errs[i] = fmt.Errorf("the row %s: %v\n%s", tab.Page, problem, debug.Stack())
					}
				}()
				errs[i] = ask(r, site, &rows[i])
			})
		}
	}
	rows[len(siteTabs)] = overviewRow{Name: texts.Of("sites_show.disk"), Path: diskPath}
	all.Go(func() { s.diskRow(r.Context(), site, &rows[len(siteTabs)]) })
	all.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	rows = slices.DeleteFunc(rows, func(row overviewRow) bool { return row.Name == nil })
	for i := range rows {
		rows[i] = rows[i].finish()
	}
	return rows, nil
}

func (s *server) certificateRow(r *http.Request, site store.Site, row *overviewRow) error {
	tab := tlsTab{}
	s.askTLS(r.Context(), site, &tab)
	quiet := isCalm // self-signed, because somebody has chosen that
	if tab.State.Certificate == nil {
		quiet = isUnknown
	}
	row.states(tab.Now, quiet)
	for i := range row.Lines { // the tab has the reason in red, below the state
		if line := &row.Lines[i]; tab.CanOrder() && tab.State.Error != "" && line.Label != nil && texts.InEnglish(line.Label) == texts.InEnglish(texts.Of("sites_tls.failed")) {
			line.Class, line.Bad, line.Says = "status-red", isBad, []texts.Text{texts.Of("sites_tls.order_failed", "reason", tab.State.Error)}
		}
	}
	row.add(tab.Unstored, isOdd, texts.Of("sites_tls.unstored"))
	row.add(tab.CanOrder() && tab.Orders && tab.Stalled, isOdd, texts.Of("sites_tls.stalled"))
	return nil
}

func (s *server) phpRow(r *http.Request, site store.Site, row *overviewRow) error {
	facts := s.phpFactsOf(r.Context(), site, false)
	facts.Above = true
	quiet := isCalm // it is turned off
	if len(facts.Errors) > 0 {
		quiet = isUnknown
	}
	row.states(phpStates(facts), quiet)
	if support := phpSupport(site.Spec.PHP.Version, s.now()); support.Label != nil {
		row.states([]tabState{support}, isCalm)
	}
	return nil
}

func (s *server) accessRow(r *http.Request, site store.Site, row *overviewRow) error {
	now := s.accessOf(r, site, true)
	how, says := isCalm, []texts.Text(nil)
	switch {
	case now.Unknown:
		how, says = isUnknown, []texts.Text{now.Text}
	case now.Class == "status-orange":
		how, says = isOdd, []texts.Text{now.Text}
	case now.Off:
		says = []texts.Text{now.Text}
	}
	row.labelled = true
	row.label(how, now.statusLabel, says...)
	row.add(len(now.Files.Files) > 0, isOdd, texts.Of("site_blocks.by_hand"))
	for _, one := range slices.Concat(now.Doubts, now.Warnings) {
		row.add(true, isOdd, one)
	}
	row.add(len(now.Other) > 0, isOdd, texts.Of("sites_access.differs", "settings", now.Other))
	return nil
}

func (s *server) databasesRow(r *http.Request, site store.Site, row *overviewRow) error {
	tab := databasesTab{}
	if _, err := s.askDatabases(r.Context(), site, &tab); err != nil {
		return err
	}
	row.add(tab.Unlisted != nil, isUnknown, tab.Unlisted)
	row.add(tab.Silent, isOdd, texts.Of("sites_databases.silent"))
	for _, db := range tab.Rows {
		for _, state := range db.States() {
			row.among(howBadIs(state.Class, isUnknown), state, texts.Verbatim(db.Name.String()))
		}
	}
	if tab.Unlisted == nil {
		row.add(len(tab.Rows) > 0, isCalm, texts.Of("sites_show.databases", "n", len(tab.Rows)))
		row.add(len(tab.Rows) == 0, isCalm, texts.Of("sites_show.none"))
	}
	return nil
}

func (s *server) redisRow(r *http.Request, site store.Site, row *overviewRow) error {
	list, err := s.Store.Redis(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab := newRedisTab(list)
	state, silent := s.redisStatusOf(r.Context(), site.Spec.Domain)
	leaving, _, _ := tab.learn(site, list, state, silent)
	if silent != nil {
		row.add(true, isUnknown, texts.Of("sites_redis.unknown", "reason", aboutAgent(silent)))
	}
	row.lastJob(tab.Failed)
	row.add(tab.Failed == nil && tab.Reapply, isBad, texts.Of("sites_redis.not_as_listed"))
	row.add(tab.Pending != nil, isComing, tab.Waits)
	for _, one := range slices.Concat(tab.Instances, leaving, tab.Unlisted) {
		row.among(howBadIs(one.State.Class, isComing), one.State, texts.Verbatim(one.Name.String()))
	}
	for _, one := range tab.Unlisted {
		label := texts.Of("sites_redis.only_on_server")
		if one.Going {
			label = texts.Of("sites_redis.not_removed")
		}
		row.among(isOdd, statusLabel{label, "status-orange"}, texts.Verbatim(one.Name.String()))
	}
	row.add(len(row.Lines) == 0, isCalm, texts.Of("sites_show.none"))
	return nil
}

func (s *server) cronRow(r *http.Request, site store.Site, row *overviewRow) error {
	list, err := s.Store.CronJobs(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab := newCronTab(site, list, cronForm{})
	tab.ask(r.Context(), s, site)
	switch {
	case tab.Off == nil:
	case tab.Rests && !site.Spec.Enabled:
		row.add(true, isCalm, tab.Off)
	default:
		row.add(true, isBad, tab.Off)
	}
	if tab.Problem != "" {
		row.add(true, isBad, texts.Verbatim(sentenceEnd(oneLine(tab.Problem))))
	}
	row.add(tab.Unknown != nil, isUnknown, tab.Unknown)
	row.lastJob(tab.Failed)
	row.add(tab.Failed == nil && tab.Lacking, isBad, texts.Of("sites_cron.lacking"))
	if len(tab.Drift) > 0 {
		row.Lines = append(row.Lines, overviewLine{Bad: isBad, Says: []texts.Text{texts.Of("sites_cron.drift")}, List: tab.Drift})
	}
	if len(tab.Shared) > 0 {
		row.Lines = append(row.Lines, overviewLine{Bad: isOdd, Says: []texts.Text{texts.Of("sites_cron.drift_shared")}, List: tab.Shared})
	}
	row.add(tab.Pending != nil, isComing, texts.Of("sites_cron.waits"))
	for _, job := range slices.Concat(tab.Jobs, tab.Unlisted) {
		row.cronJob(job)
	}
	for _, job := range tab.Unlisted {
		row.among(isOdd, statusLabel{texts.Of("sites_cron.only_on_server"), "status-orange"}, texts.Verbatim(job.Shown))
	}
	for i := range row.Lines {
		row.Lines[i].Commands = true
	}
	n := len(tab.Jobs) + len(tab.Unlisted)
	row.add(n > 0, isCalm, texts.Of("sites_show.cron_jobs", "n", n))
	row.add(tab.None, isCalm, texts.Of("sites_show.none"))
	row.add(len(row.Lines) == 0, isUnknown, texts.Of("sites_cron.none_listed"))
	return nil
}

// cronJob adds what is not as usual about a job. That one runs, or has not run yet, is.
func (row *overviewRow) cronJob(job cronRow) {
	if job.Run == nil {
		return
	}
	switch how := howBadIs(job.Run.Outcome.Class, isCalm); {
	case how > isComing:
		row.among(how, job.Run.Outcome, texts.Verbatim(job.Shown))
	case job.Run.Outcome.Class == "status-secondary" && len(job.Run.Notes) > 0: // it is not known whether it should have run since
		line := overviewLine{statusLabel: job.Run.Outcome, Bad: isUnknown, Of: []texts.Text{texts.Verbatim(job.Shown)}}
		for _, note := range job.Run.Notes {
			line.Says = append(line.Says, note.Text)
		}
		row.Lines = append(row.Lines, line)
	}
	for _, note := range job.Run.Now {
		if note.Warn {
			row.Lines = append(row.Lines, overviewLine{Bad: isOdd, Of: []texts.Text{texts.Verbatim(job.Shown)}, Says: []texts.Text{note.Text}})
		}
	}
}

func (s *server) programsRow(r *http.Request, site store.Site, row *overviewRow) error {
	all := sitePrograms{site: site}
	if err := s.readPrograms(r.Context(), &all); err != nil {
		return err
	}
	cron, err := s.Store.CronJobs(r.Context(), site.ID)
	if err != nil {
		return err
	}
	if all.silent != nil {
		row.add(true, isUnknown, texts.Of("sites_programs.unknown", "reason", aboutAgent(all.silent)))
	}
	pending, failed := splitApply(all.list.Applied)
	row.lastJob(failed)
	row.add(failed == nil && all.lacking(), isBad, texts.Of("sites_programs.not_as_listed"))
	row.add(pending != nil, isComing, texts.Of("sites_programs.waits"))
	listed, unlisted := s.programRows(all)
	for _, one := range slices.Concat(listed, unlisted) {
		row.among(howBadIs(one.Facts.State.Class, isCalm), one.Facts.State, texts.Verbatim(one.Name.String()))
	}
	for _, one := range unlisted {
		label := texts.Of("sites_programs.only_on_server")
		if one.Going {
			label = texts.Of("sites_programs.word_not_deleted")
		}
		row.among(isOdd, statusLabel{label, "status-orange"}, texts.Verbatim(one.Name.String()))
	}
	if queue := sameQueue(all, programForm{}, cron.Jobs); len(queue) > 0 {
		row.add(true, isOdd, texts.Of("sites_programs.same_queue", "n", len(queue), "cron", sitePathOf(site)+"/cron"))
	}
	row.add(len(row.Lines) == 0, isCalm, texts.Of("sites_show.none"))
	return nil
}

func (s *server) sshRow(r *http.Request, site store.Site, row *overviewRow) error {
	list, err := s.Store.SSHKeys(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab := sshTab{}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	tab.fill(site, list, s.askSSH(r.Context(), site, list))
	if tab.Unknown != nil {
		row.add(true, isUnknown, texts.Of("sites_ssh.unknown", "reason", tab.Unknown))
	}
	row.lastJob(tab.Failed)
	if tab.Problem != "" {
		row.add(true, isBad, texts.Verbatim(tab.Problem))
	}
	row.add(tab.Missing, isBad, texts.Of("sites_ssh.missing"))
	row.add(tab.Disabled, isOdd, texts.Of("sites_ssh.disabled"))
	row.add(tab.Pending != nil, isComing, texts.Of("sites_ssh.applying"))
	for _, key := range tab.Keys {
		if key.Missing {
			row.among(isOdd, statusLabel{texts.Of("sites_ssh.not_on_server"), "status-orange"}, texts.Verbatim(key.Name))
		}
	}
	for _, key := range tab.Unlisted {
		row.among(isOdd, statusLabel{texts.Of("sites_ssh.only_server"), "status-orange"}, key.Name)
	}
	n := len(tab.Keys) + len(tab.Unlisted)
	row.add(n > 0, isCalm, texts.Of("sites_show.ssh_keys", "n", n))
	row.add(n == 0, isCalm, tab.Who)
	return nil
}

func (s *server) networkRow(r *http.Request, site store.Site, row *overviewRow) error {
	// The tab waits for half a minute if it has to. Here everything else would wait with it.
	_, _ = s.askNetworkWithin(r.Context(), 2*s.agentTimeout, site.Spec.Domain, site.Spec.Network) // networkOf has the error as well
	now, answer := s.networkOf(r.Context(), site)
	how, says := howBadIs(now.Class, isUnknown), []texts.Text(nil)
	if how != isCalm {
		says = append(says, now.Text)
	} else if n := len(now.Network.Texts()); n > 0 {
		says = append(says, texts.Of("sites_show.exceptions", "n", n))
	}
	row.labelled = true
	row.label(how, now.statusLabel, says...)
	for _, reason := range []string{now.Reason, now.Warning} {
		if reason != "" {
			row.add(true, isOdd, texts.Verbatim(reason))
		}
	}
	if answer != nil && now.Differs {
		row.add(now.Waits, isComing, texts.Of("sites_network.differs_waits"))
		row.add(!now.Waits, isOdd, texts.Of("sites_network.differs_stays"))
	}
	if refused := newestRefusal(answer); refused != nil {
		row.add(true, isCalm, texts.Of("sites_show.refused", "what", refused.Name, "time", refused.First))
	}
	return nil
}

func (s *server) backupsRow(r *http.Request, site store.Site, row *overviewRow) error {
	tab := backupsTab{}
	list, _ := s.askBackups(r.Context(), site, &tab) // tab.Unknown says it
	switch {
	case tab.Unknown != nil:
		row.add(true, isUnknown, tab.Unknown)
		return nil
	case !list.Ready:
		row.add(true, isBad, texts.Of("backups.bar_no_backups"))
		return nil
	}
	for _, place := range tab.Places {
		line := overviewLine{statusLabel: place.statusLabel, Bad: howBadIs(place.Class, isComing), Of: []texts.Text{place.Title}}
		if line.Says = place.Beside; line.Bad > isComing {
			line.Says = place.Says
		}
		row.Lines = append(row.Lines, line)
	}
	row.add(len(tab.Places) == 0, isUnknown, texts.Of("sites_backups.none_yet"))
	if tab.NoNext.Label != nil {
		var says []texts.Text
		if tab.Next != nil {
			says = append(says, tab.Next)
		}
		row.label(howBadIs(tab.NoNext.Class, isUnknown), tab.NoNext, says...)
	}
	for _, kept := range tab.Kept {
		if kept.Asks {
			row.label(isOdd, statusLabel{texts.Of("backups.nobody_said"), "status-orange"}, texts.Of("backups.nothing_deleted_there"))
		}
	}
	if last := tab.Restored; last != nil && howBadIs(last.Class, isUnknown) > isComing {
		says := []texts.Text{texts.Of("sites_show.last_restore", "time", last.Began)}
		if last.Error != "" {
			says = append(says, oneReason(last.Error))
		}
		row.label(isOdd, last.statusLabel, says...)
	}
	row.add(runsFor(list, false), isComing, texts.Of("sites_backups.running"))
	return nil
}

// diskRow says how much the site takes. The page Disk space has the parts, and why a number is only "at least".
func (s *server) diskRow(ctx context.Context, site store.Site, row *overviewRow) {
	usage, err := s.diskUse(ctx, &site.Spec.Domain)
	i := slices.IndexFunc(usage.Sites, func(use api.SiteUse) bool { return use.Domain == site.Spec.Domain })
	switch {
	case err != nil:
		row.add(true, isCalm, texts.Of("sites_show.size_not_known", "reason", aboutAgent(err)))
	case i < 0:
		row.add(true, isCalm, texts.Of("sites_show.size_not_there"))
	default:
		row.add(true, isCalm, sizeOnOverview((&health{}).spaceOf(usage.Sites[i], everyPart, s.now())))
	}
}

// sizeOnOverview is Size with the day of the count.
func sizeOnOverview(of siteSpace) texts.Text {
	switch {
	case of.Last == nil && of.Failed != "":
		return texts.Of("sites_show.size_failed")
	case of.Last == nil:
		return texts.Of("sites_show.size_uncounted")
	case of.AtLeast:
		return texts.Of("sites_show.size_at_least", "size", humanSize(of.Amount.Bytes), "time", of.Last.Time)
	}
	return texts.Of("sites_show.size", "size", humanSize(of.Amount.Bytes), "time", of.Last.Time)
}

// overviewTab is what the overview has without the agent.
type overviewTab struct {
	Dir, Public, Logs string
	Now               *siteOverview // what the page loads afterwards otherwise
	AtOnce            string        // the address of the page with it, for a browser without a script
}

func (s *server) sitePage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderOverview(w, r, http.StatusOK, site, nil)
}

func (s *server) renderOverview(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text) error {
	domain := site.Spec.Domain.String()
	tab := overviewTab{
		Dir: path.Join(api.WebDir, domain), Public: path.Join(api.WebDir, domain, site.Spec.PublicDir.String()), Logs: path.Join(api.SiteLogDir, domain),
		AtOnce: sitePathOf(site) + "?now=1",
	}
	if r.Method == http.MethodGet && r.Form.Has("now") && site.Status() != store.SiteWorking {
		now, err := s.overviewOf(r, site)
		if err != nil {
			return err
		}
		tab.Now = &now
	}
	return s.renderSite(w, r, status, "sites_show", site, notice, tab)
}
